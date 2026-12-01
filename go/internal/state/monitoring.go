package state

import (
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

type monitoringKey struct {
	system gnss.GNSSID
	sv     int
}

// recordReception notes that source received one signal of one satellite at a
// time, from a frame or page that passed its parity or CRC. For a signal with
// no decoder here, from either receiver family, that is all the frame gives: a
// reception-only row and a coverage witness. A decoded Septentrio page records
// it too, so its signal has a row before an ephemeris assembles. Keep it separate
// from centrally decoded words, which also feed orbit, health and integrity checks.
func (s *Store) recordReception(system gnss.GNSSID, sv, signal int, source string, at time.Time) {
	if at.IsZero() || sv < 1 || !svIDInRange(system, sv) || system == gnss.SBAS ||
		system == gnss.NavIC || (system == gnss.GLONASS && sv > 24) {
		return
	}
	key := monitoringKey{system, sv}
	s.monitoringMu.Lock()
	defer s.monitoringMu.Unlock()
	row := Key{G: system, Sv: sv, Sig: signal}
	if at.After(s.receivedSignals[row]) {
		s.receivedSignals[row] = at
	}
	seen := s.monitoringRoster[key]
	if seen == nil {
		seen = make(map[string]time.Time)
		s.monitoringRoster[key] = seen
	}
	if at.After(seen[source]) {
		seen[source] = at
	}
}

func (s *Store) receivedSignalTimes() map[Key]time.Time {
	s.monitoringMu.Lock()
	defer s.monitoringMu.Unlock()
	return maps.Clone(s.receivedSignals)
}

// applyReception serves a u-blox frame of a signal the collector does not decode
// as what it still proves: this station received that signal from that satellite.
// checked is the frame's own parity or CRC verdict, taken here; it is the
// collector's counterpart of the verdict a Septentrio receiver attaches to a raw
// page, so both receiver families are counted by one rule. A verified frame adds
// the station's capability, a reception-only satellite row and a coverage
// witness. It adds no health, orbit or detector input: those wait for a decoder.
// label keeps counting the undecoded traffic either way.
func (s *Store) applyReception(f *ingest.RawFrame, label string, kind decodeKind, checked error) {
	if !s.projection {
		metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), label).Inc()
	}
	if checked != nil {
		s.countDecodeFailure(f, kind, checked)
		return
	}
	if f.Source == "" {
		return
	}
	s.recordCapability(f, f.GnssID, f.SigID, f.LocalRecv())
	// The row is named in the canonical signal space, where a Septentrio page of the
	// same signal is: E5b-Q with E5b-I, a GEO's D2 message with the D1 signal it rides.
	s.recordReception(f.GnssID, f.SvID, identity.CanonicalSigID(int(f.GnssID), f.SigID), f.Source, f.ObservationTime())
}

func beidouParity(words []uint32) error {
	if len(words) < 10 {
		return frame.ErrShortFrame
	}
	if !frame.BeiDouParityValid(words) {
		return frame.ErrBadBCH
	}
	return nil
}

// MonitoringSatellite reports observation evidence even before a complete
// ephemeris is assembled. Witnesses are distinct sources across all signals,
// never reference-file records. Source identities remain inside this audience.
// A position comes from a fresh broadcast ephemeris when one exists, otherwise
// from a decoded almanac, which also places satellites no station hears.
type MonitoringSatellite struct {
	Name           string      `json:"name"`
	GNSS           int         `json:"gnssid"`
	WitnessTimes   []int64     `json:"witness_times"`
	Position       *[3]float64 `json:"ecef_m,omitempty"`
	PositionSource string      `json:"position_source,omitempty"` // "ephemeris" or "almanac"
}

func (s *Store) MonitoringSatellites(now time.Time) []MonitoringSatellite {
	byName := map[string]*MonitoringSatellite{}
	witnesses := map[string]map[string]time.Time{}
	mergeWitnesses := func(name string, seen map[string]time.Time) {
		for id, at := range seen {
			if at.After(now) || now.Sub(at) > freshReceiverWindow || !at.After(witnesses[name][id]) {
				continue
			}
			if witnesses[name] == nil {
				witnesses[name] = make(map[string]time.Time)
			}
			witnesses[name][id] = at
		}
	}
	bestSig := map[string]int{}
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, st := range sh.m {
			if st.seenBy == nil {
				continue
			}
			name := fmt.Sprintf("%c%02d", st.key.G.Letter(), st.key.Sv)
			sv := byName[name]
			if sv == nil {
				sv = &MonitoringSatellite{Name: name, GNSS: int(st.key.G), WitnessTimes: []int64{}}
				byName[name] = sv
			}
			mergeWitnesses(name, st.seenBy)
			if sig, ok := bestSig[name]; !ok || st.key.Sig < sig {
				if st.havePos && !st.posAt.IsZero() && !st.posAt.After(now) && now.Sub(st.posAt) <= posStaleBound && finiteECEF(st.pos) && st.monitoringOrbitCurrent(now) {
					sv.Position = &[3]float64{st.pos.X, st.pos.Y, st.pos.Z}
					sv.PositionSource = "ephemeris"
					bestSig[name] = st.key.Sig
				}
			}
		}
		sh.mu.Unlock()
	}
	for _, a := range s.almanacPositions(now) {
		sv := byName[a.name]
		if sv == nil {
			sv = &MonitoringSatellite{Name: a.name, GNSS: int(a.g), WitnessTimes: []int64{}}
			byName[a.name] = sv
		}
		if sv.Position == nil {
			sv.Position = &[3]float64{a.pos.X, a.pos.Y, a.pos.Z}
			sv.PositionSource = "almanac"
		}
	}
	s.monitoringMu.Lock()
	for key, seen := range s.monitoringRoster {
		name := fmt.Sprintf("%c%02d", key.system.Letter(), key.sv)
		if byName[name] == nil {
			byName[name] = &MonitoringSatellite{Name: name, GNSS: int(key.system), WitnessTimes: []int64{}}
		}
		mergeWitnesses(name, seen)
	}
	s.monitoringMu.Unlock()
	out := make([]MonitoringSatellite, 0, len(byName))
	for name, sv := range byName {
		for _, at := range witnesses[name] {
			sv.WitnessTimes = append(sv.WitnessTimes, at.Unix())
		}
		sort.Slice(sv.WitnessTimes, func(i, j int) bool { return sv.WitnessTimes[i] > sv.WitnessTimes[j] })
		out = append(out, *sv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// monitoringOrbitCurrent checks orbital content, not its latest reception or
// propagation time. An unhealthy satellite can keep broadcasting an old set.
// Use the reference catalogue's conservative fit windows for local geometry;
// the diagnostic feeds retain the old set and its health/age evidence. Missing
// local geometry can still fall back to an almanac or the independent reference.
func (st *svState) monitoringOrbitCurrent(now time.Time) bool {
	if st.haveGloEph {
		if st.gloTbAt.IsZero() || st.gloTbAt.After(now) || !st.posOrbitAt.Equal(st.gloTbAt) {
			return false
		}
		age := gnsstime.EphAgeDay(gloTOD(st.gloTbAt), st.gloEph.Tb) + now.Sub(st.gloTbAt).Seconds()
		return finite(age) && age >= -15*60 && age <= 30*60
	}
	// Toe is week-relative. Without a validated broadcast week, a set from a
	// different week can alias into the current fit window.
	if !st.haveEph || st.ephAt.IsZero() || st.ephAt.After(now) || !st.haveWN || st.wnMismatch ||
		!st.posOrbitAt.Equal(st.ephAt) || st.posIOD != st.iod {
		return false
	}
	// Unwrap once at assembly, then advance monotonically. Reducing against
	// now would make a week-old orbit appear current again at the next rollover.
	age := gnsstime.EphAge(towFor(st.key.G, st.ephAt), st.eph.Toe) + now.Sub(st.ephAt).Seconds()
	return finite(age) && age >= -2*60*60 && age <= 4*60*60
}
