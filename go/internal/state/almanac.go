package state

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/gnss/glonass"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/gnss/kepler"
	"github.com/ptudor/gnss/physconst"
)

// Kepler-family broadcast almanacs (GPS and QZSS LNAV pages, Galileo I/NAV
// word types 7–10, BeiDou B-CNAV2 midi almanacs and D1 almanac pages). Every
// satellite
// broadcasts its whole constellation's almanac, so one station hearing any
// satellite learns where all of them are, including those no station can
// hear. Entries are keyed by the satellite an almanac describes, not the one
// that broadcast it, and give coarse positions to the almanac feed and the
// coverage map wherever no fresh ephemeris position exists.

// almanacKey identifies the satellite an almanac describes.
type almanacKey struct {
	G  gnss.GNSSID
	Sv int
}

// keplerAlmanac is one satellite's newest accepted almanac.
type keplerAlmanac struct {
	eph   kepler.Ephemeris // Toe is toa, in the constellation's seconds of week
	toa   time.Time        // toa resolved to an absolute instant
	stamp time.Time        // reception stamp of the page that delivered it
	// exact marks a toa fixed by a broadcast week number (BeiDou midi
	// almanacs and D1 page 8) rather than resolved from its time of week.
	exact bool
}

// almanacRecordKey keeps independently useful message families for the same
// subject satellite. BeiDou, for example, can supply both a D1 and a B-CNAV2
// almanac for one PRN; collapsing those to the propagated winner would make a
// source-format export impossible.
type almanacRecordKey struct {
	almanacKey
	source string
}

// almanacSourceRecord is the complete normalized decoder result retained for
// interchange. Exactly one message-family payload is non-nil. The records are
// immutable after insertion, so feed readers can copy the struct under almMu
// and encode it after releasing the lock.
type almanacSourceRecord struct {
	g                    gnss.GNSSID
	subject, transmitter int
	source               string
	toa, stamp           time.Time
	exact                bool
	weekRaw, weekBits    int
	lnav                 *frame.LNAVAlmanac
	galileo              *frame.GalileoAlmanac
	beidouMidi           *frame.BeiDouMidiAlmanac
	beidouD1             *frame.BeiDouD1Almanac
}

const (
	almanacSourceGPSLNAV      = "gps_lnav"
	almanacSourceQZSSLNAV     = "qzss_lnav"
	almanacSourceGalileoINAV  = "galileo_inav"
	almanacSourceBeiDouBCNAV1 = "beidou_bcnav1"
	almanacSourceBeiDouBCNAV2 = "beidou_bcnav2"
	almanacSourceBeiDouD1     = "beidou_d1"
	almanacSourceGLONASSFDMA  = "glonass_fdma"
)

// keplerAlmanacValidity bounds |t − toa| for accepting and serving an almanac.
// GPS keeps t within 3.5 days of toa while a set is transmitted
// (IS-GPS-200N §20.3.3.5.2.2). QZSS's validity period of 144 h is twice
// |t − toa| (QZSS-PNT-006 Table 4.1.1-2). The BeiDou almanac algorithm wraps
// t − toa at half a week (BDS-SIS-B2a-1.0 Table 7-15), but almanacs are only
// updated in less than 7 days (BDS-SIS-B1I-3.0 Table 5-1); the midi almanac's
// full week or D1 page 8's truncated week fixes toa, so almanacAt propagates
// across the wrap and BeiDou is served for 7 days. GAL-OS-SIS-ICD-2.2 states
// no almanac validity period, so Galileo uses half a week as an engineering
// bound. Where toa is resolved from a time of week, inside half a week the
// resolution is unambiguous, so those bounds are strict.
func keplerAlmanacValidity(g gnss.GNSSID) time.Duration {
	switch g {
	case gnss.QZSS:
		return 72 * time.Hour
	case gnss.BeiDou:
		return 7 * 24 * time.Hour
	}
	return 84 * time.Hour
}

// almanacAt re-references eph by whole weeks so that now lies within half a
// week of its toe, where the propagator's time-of-week wrap is the true
// elapsed time. An almanac carries no rate or harmonic terms, so the shift is
// exact: over k weeks the mean anomaly advances by n0·kW and, because Ω0 is
// referenced to the start of toa's week, the node by (Ω̇ − Ω̇e)·kW
// (IS-GPS-200N Table 20-IV; BDS-SIS-B2a-1.0 Table 7-15).
func almanacAt(eph kepler.Ephemeris, toa, now time.Time) (kepler.Ephemeris, bool) {
	weeks := math.Round(now.Sub(toa).Seconds() / gnsstime.WeekSeconds)
	if weeks == 0 {
		return eph, true
	}
	p, ok := physconst.For(eph.ID)
	a := eph.SqrtA * eph.SqrtA
	if !ok || !(a > 0) {
		return eph, false
	}
	dt := weeks * gnsstime.WeekSeconds
	eph.M0 = math.Remainder(eph.M0+math.Sqrt(p.Mu/(a*a*a))*dt, 2*math.Pi)
	eph.Omega0 = math.Remainder(eph.Omega0+(eph.OmegaDot-p.OmegaE)*dt, 2*math.Pi)
	return eph, true
}

// applyKeplerAlmanac stores an LNAV almanac page received at stamp (the
// receiver's clock). toa is resolved to the instant nearest stamp with that
// time of week. A page outside its validity window, or one rejected by the ICD
// range checks, is ignored. An older set never replaces a newer one; a page
// for the same toa replaces the stored one unless it was received earlier, so
// a re-upload that keeps toa still takes effect. Called with the transmitting
// SV's shard lock held (ordering shard→alm).
func (s *Store) applyKeplerAlmanac(g gnss.GNSSID, transmitter int, a *frame.LNAVAlmanac, stamp time.Time) {
	eph, err := a.Ephemeris(g)
	if err != nil {
		return
	}
	toa, ok := s.storeAlmanac(eph, stamp, -1)
	if !ok {
		return
	}
	copy := *a
	source := almanacSourceGPSLNAV
	if g == gnss.QZSS {
		source = almanacSourceQZSSLNAV
	}
	s.storeAlmanacRecord(almanacSourceRecord{
		g: g, subject: a.SVID, transmitter: transmitter, source: source,
		toa: toa, stamp: stamp, lnav: &copy,
	})
}

// applyGalileoAlmanac stores a completed Galileo almanac like applyKeplerAlmanac.
// The broadcast WNa, the two least significant bits of t0a's GST week
// (GAL-OS-SIS-ICD-2.2 §5.1.10), must agree with the week t0a resolves to.
func (s *Store) applyGalileoAlmanac(transmitter int, a frame.GalileoAlmanac, stamp time.Time) {
	toa, ok := s.storeAlmanac(a.Ephemeris(), stamp, a.WNa)
	if !ok {
		return
	}
	copy := a
	s.storeAlmanacRecord(almanacSourceRecord{
		g: gnss.Galileo, subject: a.SVID, transmitter: transmitter, source: almanacSourceGalileoINAV,
		toa: toa, stamp: stamp, weekRaw: a.WNa, weekBits: 2, galileo: &copy,
	})
}

// applyBeiDouAlmanac stores a midi almanac from the message family source:
// B-CNAV2 type 40 or B-CNAV1 subframe 3 page 4, which carry the same block. Its
// 13-bit BDT week fixes toa exactly (BDS-SIS-B2a-1.0 and BDS-SIS-B1C-1.0
// §7.9.2: toa counts from the start of WNa).
func (s *Store) applyBeiDouAlmanac(source string, transmitter int, a *frame.BeiDouMidiAlmanac, stamp time.Time) {
	eph, err := a.Ephemeris()
	if err != nil {
		return
	}
	unix, ok := gnsstime.GNSSTime{Sys: gnsstime.SysBeiDou, Week: a.WN, TOW: a.Toa}.ToUnix(float64(gpsUTCOffset))
	if !ok {
		return
	}
	toa := time.Unix(int64(math.Round(unix)), 0) // toa is whole seconds
	s.storeAlmanacAt(eph, toa, stamp, true)
	copy := *a
	s.storeAlmanacRecord(almanacSourceRecord{
		g: gnss.BeiDou, subject: a.PRN, transmitter: transmitter, source: source,
		toa: toa, stamp: stamp, exact: true, weekRaw: a.WN, weekBits: 13, beidouMidi: &copy,
	})
}

// applyBeiDouD1Almanac stores the almanac on a D1 subframe 4/5 page. Subframe
// 5 page 8 carries the truncated BDT week and toa that anchor the
// constellation-wide set. Basic pages 1–30 are almanacs for every AmEpID;
// AmEpID "11" is required only for expanded pages (Table 5-13). No D1 page is
// accepted until page 8 fixes its exact week, and an expanded page additionally
// requires AmEpID "11" observed from the same transmitter under that exact
// set. Caller holds the SV's shard lock.
func (s *Store) applyBeiDouD1Almanac(st *svState, sf *frame.BeiDouSubframe, stamp, local time.Time) {
	if sf.HasAlmanacRef {
		week := gnsstime.DisambiguateWeek(gnsstime.SysBeiDou, sf.AlmanacWN, 8,
			float64(stamp.Unix()), float64(gpsUTCOffset))
		unix, ok := gnsstime.GNSSTime{
			Sys: gnsstime.SysBeiDou, Week: week, TOW: sf.AlmanacToa,
		}.ToUnix(float64(gpsUTCOffset))
		if ok {
			ref := time.Unix(int64(math.Round(unix)), 0)
			age := stamp.Sub(ref)
			if age > -keplerAlmanacValidity(gnss.BeiDou) && age < keplerAlmanacValidity(gnss.BeiDou) {
				s.almMu.Lock()
				if s.bdsAlmRef.IsZero() || ref.After(s.bdsAlmRef) ||
					(ref.Equal(s.bdsAlmRef) && local.After(s.bdsAlmRefAt)) {
					s.bdsAlmRef, s.bdsAlmRefTOW, s.bdsAlmRefAt = ref, sf.AlmanacToa, local
					s.bdsAlmRefWN = sf.AlmanacWN
				}
				s.almMu.Unlock()
			}
		}
	}
	a := sf.Almanac
	if a == nil {
		return
	}
	resolved := *a
	s.almMu.Lock()
	ref, refTOW, refWN := s.bdsAlmRef, s.bdsAlmRefTOW, s.bdsAlmRefWN
	s.almMu.Unlock()
	if ref.IsZero() || resolved.Toa != refTOW {
		return // page 8 has not arrived, has expired, or names another set
	}
	if age := stamp.Sub(ref); age <= -keplerAlmanacValidity(gnss.BeiDou) || age >= keplerAlmanacValidity(gnss.BeiDou) {
		return
	}
	if sf.HasAmEpID {
		st.bdsAmEpID, st.bdsAmEpIDRef = sf.AmEpID, ref
	}
	if resolved.Expanded {
		if st.bdsAmEpID != 3 || !st.bdsAmEpIDRef.Equal(ref) || !resolved.ResolveExpanded(st.bdsAmEpID) {
			return
		}
	}
	eph, err := resolved.Ephemeris()
	if err != nil {
		return
	}
	s.storeAlmanacAt(eph, ref, stamp, true)
	copy := resolved
	s.storeAlmanacRecord(almanacSourceRecord{
		g: gnss.BeiDou, subject: resolved.SVID, transmitter: st.key.Sv, source: almanacSourceBeiDouD1,
		toa: ref, stamp: stamp, exact: true,
		weekRaw: refWN, weekBits: 8, beidouD1: &copy,
	})
}

// storeAlmanac resolves eph's toa (its Toe) to the instant nearest stamp with
// that time of week and stores it under its subject satellite. wna, when not
// -1, is the broadcast two-bit week of toa, which the resolved week must match.
func (s *Store) storeAlmanac(eph kepler.Ephemeris, stamp time.Time, wna int) (time.Time, bool) {
	g := eph.ID
	age := gnsstime.EphAge(towFor(g, stamp), eph.Toe)
	toa := stamp.Add(-time.Duration(age * float64(time.Second)))
	if wna >= 0 {
		week, ok := gnsstime.WeekAt(gnsstime.SysGalileo, float64(toa.Unix()), float64(gpsUTCOffset))
		if !ok || week&3 != wna {
			return time.Time{}, false
		}
	}
	s.storeAlmanacAt(eph, toa, stamp, false)
	return toa, true
}

// storeAlmanacRecord retains a decoder record independently of the propagated
// winner. Freshest-wins ordering is per subject and message family; an exactly
// week-anchored record cannot be displaced by a time-of-week-only fallback.
func (s *Store) storeAlmanacRecord(record almanacSourceRecord) {
	if age := record.stamp.Sub(record.toa); age <= -keplerAlmanacValidity(record.g) || age >= keplerAlmanacValidity(record.g) {
		return
	}
	key := almanacRecordKey{almanacKey: almanacKey{G: record.g, Sv: record.subject}, source: record.source}
	s.almMu.Lock()
	defer s.almMu.Unlock()
	if prev, ok := s.almanacRecords[key]; ok {
		if prev.exact && !record.exact {
			return
		}
		if prev.exact == record.exact && (prev.toa.After(record.toa) ||
			(prev.toa.Equal(record.toa) && prev.stamp.After(record.stamp))) {
			return
		}
	}
	s.almanacRecords[key] = record
}

// storeAlmanacAt stores eph, whose toa is the absolute instant toa, under its
// subject satellite, unless the page that delivered it (received at stamp) lies
// outside the validity window around toa. exact marks a toa fixed by a full
// week number; such an almanac is never replaced by one resolved from a time
// of week, which could be a week off.
func (s *Store) storeAlmanacAt(eph kepler.Ephemeris, toa, stamp time.Time, exact bool) {
	g := eph.ID
	if age := stamp.Sub(toa); age <= -keplerAlmanacValidity(g) || age >= keplerAlmanacValidity(g) {
		return
	}
	key := almanacKey{G: g, Sv: eph.SVID}
	s.almMu.Lock()
	defer s.almMu.Unlock()
	if prev, ok := s.almanacs[key]; ok {
		if prev.exact && !exact {
			return
		}
		if prev.exact == exact && (prev.toa.After(toa) || (prev.toa.Equal(toa) && prev.stamp.After(stamp))) {
			return
		}
	}
	s.almanacs[key] = keplerAlmanac{eph: eph, toa: toa, stamp: stamp, exact: exact}
}

// almanacPosition is one satellite's almanac-propagated position.
type almanacPosition struct {
	name        string
	g           gnss.GNSSID
	pos         gnss.ECEF
	inclination float64 // rad
	t0e         int     // the almanac's own reference: toa (s of week) or GLONASS t_λ (s of day)
}

// AlmanacReferencePosition is one decoded broadcast almanac propagated to an
// exact epoch for the independent-reference integrity comparison. It is a
// detector input, not part of the public almanac wire format. Unlike
// FeedAlmanac, it includes an almanac position even when a fresh ephemeris for
// the same satellite is also available.
type AlmanacReferencePosition struct {
	Name     string
	GNSSID   int
	Position [3]float64
	At       time.Time
}

// AlmanacReferencePositions returns every valid decoded almanac at now. The
// caller must compare it with a reference propagated to this identical epoch;
// even a sub-second skew is kilometres of apparent along-track error. At is
// therefore the whole second the positions were propagated for (positionEpoch).
func (s *Store) AlmanacReferencePositions(now time.Time) []AlmanacReferencePosition {
	positions := s.almanacPositions(now)
	out := make([]AlmanacReferencePosition, 0, len(positions))
	for _, p := range positions {
		out = append(out, AlmanacReferencePosition{
			Name: p.name, GNSSID: int(p.g),
			Position: [3]float64{p.pos.X, p.pos.Y, p.pos.Z}, At: positionEpoch(now),
		})
	}
	return out
}

// keplerAlmanacPositions propagates every GPS, Galileo, QZSS and BeiDou almanac still inside its
// validity window to now, sorted by name.
func (s *Store) keplerAlmanacPositions(now time.Time) []almanacPosition {
	s.almMu.Lock()
	entries := make([]keplerAlmanac, 0, len(s.almanacs))
	for _, a := range s.almanacs {
		if age := now.Sub(a.toa); age > -keplerAlmanacValidity(a.eph.ID) && age < keplerAlmanacValidity(a.eph.ID) {
			entries = append(entries, a)
		}
	}
	s.almMu.Unlock()
	out := make([]almanacPosition, 0, len(entries))
	for _, a := range entries {
		eph, ok := almanacAt(a.eph, a.toa, now)
		if !ok {
			continue
		}
		pos, err := kepler.Propagate(eph, towFor(a.eph.ID, now))
		if err != nil || !finiteECEF(pos) {
			continue
		}
		out = append(out, almanacPosition{
			name:        fmt.Sprintf("%c%02d", a.eph.ID.Letter(), a.eph.SVID),
			g:           a.eph.ID,
			pos:         pos,
			inclination: a.eph.I0,
			t0e:         int(a.eph.Toe),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// expireKeplerAlmanacs drops almanacs that have left their validity window.
func (s *Store) expireKeplerAlmanacs(now time.Time) {
	s.almMu.Lock()
	defer s.almMu.Unlock()
	for key, a := range s.almanacs {
		if age := now.Sub(a.toa); age <= -keplerAlmanacValidity(key.G) || age >= keplerAlmanacValidity(key.G) {
			delete(s.almanacs, key)
		}
	}
	for key, a := range s.almanacRecords {
		if age := now.Sub(a.toa); age <= -keplerAlmanacValidity(key.G) || age >= keplerAlmanacValidity(key.G) {
			delete(s.almanacRecords, key)
		}
	}
}

// glonassAlmanacEntries returns the GLONASS almanac slots still being
// rebroadcast, and whether the frame day number NA that anchors their time base
// is known yet.
func (s *Store) glonassAlmanacEntries(now time.Time) ([]frame.GLONASSAlmanacEntry, bool) {
	s.gloAlmMu.Lock()
	defer s.gloAlmMu.Unlock()
	alms := make([]frame.GLONASSAlmanacEntry, 0, len(s.gloAlmanac))
	for _, slot := range s.gloAlmanac {
		// a slot the constellation's ground control has actually retired
		// stops being rebroadcast by any satellite within a few ~2.5h cycles; without
		// this cutoff a decommissioned slot's last-ever almanac would be propagated
		// out to an ever-more-speculative "ghost" position at the current day number
		// forever. (Feed filter; the RAM entry is evicted by ExpireStations, regression fix.)
		if now.Sub(slot.lastSeen) > gloAlmanacStaleAfter {
			continue
		}
		alms = append(alms, slot.entry)
	}
	sort.Slice(alms, func(i, j int) bool { return alms[i].Alm.Slot < alms[j].Alm.Slot })
	return alms, s.gloNA != 0
}

// glonassAlmanacPosition propagates one GLONASS almanac slot to now. The
// propagation day is the actual current MT calendar day (gloNTDay), not the
// broadcast NA: NA is only the day each almanac's elements are referenced to
// (stored per-entry in Alm.NA), and it lags the calendar, so propagating at NA
// would evaluate every out-of-view SV's position a day (or more) in the past,
// off by tens of thousands of km along-track.
func glonassAlmanacPosition(a frame.GLONASSAlmanacEntry, now time.Time) (gnss.ECEF, bool) {
	pos, err := glonass.PropagateAlmanacECEF(a.Alm, gloNTDay(now), gloTOD(now))
	return pos, err == nil && finiteECEF(pos)
}

// almanacPositions returns every satellite the decoded almanacs can place at
// now: GPS and QZSS from LNAV pages, Galileo from I/NAV word types 7–10,
// BeiDou from B-CNAV2 midi almanacs and D1 pages, GLONASS from strings 6–15.
func (s *Store) almanacPositions(now time.Time) []almanacPosition {
	out := s.keplerAlmanacPositions(now)
	alms, anchored := s.glonassAlmanacEntries(now)
	if !anchored {
		return out // no day-number anchor yet; the GLONASS almanac time base is unknown
	}
	for _, a := range alms {
		pos, ok := glonassAlmanacPosition(a, now)
		if !ok {
			continue
		}
		out = append(out, almanacPosition{
			name:        fmt.Sprintf("R%02d", a.Alm.Slot),
			g:           gnss.GLONASS,
			pos:         pos,
			inclination: gloMeanInclination + a.Alm.DeltaI,
			t0e:         int(a.Alm.Tlambda),
		})
	}
	return out
}

// galAlmWord is one relay's most recent Galileo almanac word, with its feeder
// stamp (broadcast adjacency) and collector clock (aging out a silent relay).
type galAlmWord struct {
	w         *frame.GalileoINAV
	at, local time.Time
}

// galAlmanacPairWindow bounds the feeder-clock gap between the two words that
// carry one satellite's almanac. GAL-OS-SIS-ICD-2.2 Table 41 sequences them in
// the same or the next 30 s sub-frame; a gap past two sub-frames means a word
// was lost in between. Engineering bound from that sequencing.
const galAlmanacPairWindow = time.Minute

// swapGalAlmanacWord records word as relay's latest almanac word and returns
// the one it replaces. Relays silent for gloAlmPendingStale are dropped and, at
// gloAlmPendingMax, the oldest relay is evicted. Caller holds the SV's shard lock.
func (st *svState) swapGalAlmanacWord(relay gloAlmRelay, word galAlmWord) (galAlmWord, bool) {
	if st.galAlmLast == nil {
		st.galAlmLast = make(map[gloAlmRelay]galAlmWord, 2)
	}
	for k, p := range st.galAlmLast {
		if k != relay && word.local.Sub(p.local) > gloAlmPendingStale {
			delete(st.galAlmLast, k)
		}
	}
	prev, ok := st.galAlmLast[relay]
	if !ok && len(st.galAlmLast) >= gloAlmPendingMax {
		var oldest gloAlmRelay
		var oldestAt time.Time
		first := true
		for k, p := range st.galAlmLast {
			if first || p.local.Before(oldestAt) {
				oldest, oldestAt, first = k, p.local, false
			}
		}
		delete(st.galAlmLast, oldest)
	}
	st.galAlmLast[relay] = word
	return prev, ok
}
