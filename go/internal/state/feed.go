package state

import (
	"fmt"
	"math"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/accuracy"
	"github.com/ptudor/gnss/geo"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/gnss/physconst"
)

// The read-model that backs the native v2 feeds (docs/OUTPUT.md §1). These types
// are built from the live SV state under the shard locks and handed to the serve
// package, which wraps them in the response envelope. Optional fields are pointers
// so an unknown/not-yet-computable value is absent from the JSON rather than a
// sentinel (the "absent = unknown" contract, §1.1) — never a magic number.

// FeedSV is one satellite×signal entry in the svs feed (docs/OUTPUT.md §1.1).
type FeedSV struct {
	FullName         string `json:"full_name"`
	Name             string `json:"name"`
	GnssID           int    `json:"gnssid"`
	SvID             int    `json:"svid"`
	SigID            int    `json:"sigid"`
	HealthCode       int    `json:"health_code"`
	HealthIssueLevel int    `json:"health_issue_level"`
	HealthSubcode    int    `json:"health_subcode"`
	// GalileoSHS/DVS preserve the exact signal-specific broadcast inputs. The
	// derived GalileoSISStatus applies GAL-OS-SDD-1.3 Table 6 across
	// dummy-message state, SHS, DVS and SISA: healthy, marginal, unhealthy,
	// extended_operations or inconsistent. It is absent until the required
	// inputs have actually decoded. A dummy page is immediately unhealthy.
	GalileoSHS       *int   `json:"galileo_shs,omitempty"`
	GalileoDVS       *int   `json:"galileo_dvs,omitempty"`
	GalileoSISStatus string `json:"galileo_sis_status,omitempty"`
	GalileoDummy     *bool  `json:"galileo_dummy,omitempty"`
	// GalileoAlertPage reports a CRC-valid I/NAV alert page independently of SIS
	// health because the alert payload is reserved. False means one was observed
	// previously but is no longer live; absent means none has been observed.
	GalileoAlertPage     *bool    `json:"galileo_alert_page,omitempty"`
	GalileoAlertPageAgeS *int     `json:"galileo_alert_page_age_s,omitempty"`
	EphAgeM              *float64 `json:"eph_age_m,omitempty"`
	SISAValid            bool     `json:"sisa_valid"`
	SISAM                *float64 `json:"sisa_m,omitempty"`
	// AccIndex is the raw broadcast accuracy index (URA / URA_ED / SISA per the
	// constellation's table), present whenever an accuracy field has been decoded
	// — including the "no accuracy prediction" sentinels (GPS/QZSS URA 15, CNAV
	// URA_ED 15/−16, Galileo SISA 255), which map to no sisa_m value. 	// without the raw index, "index says do-not-trust" (IS-GPS-200N
	// §20.3.3.3.1.3: use at own risk) was indistinguishable from "no accuracy
	// field decoded yet", and the sentinel produced zero integrity signal.
	AccIndex *int `json:"acc_index,omitempty"`
	// AccIndexRawOnly (regression fix, detector-facing — not part of the JSON
	// contract): true when AccIndex is a raw index for which NO metres table
	// exists at all (BeiDou B-CNAV2 SISAI, packed oe<<11|ocb<<6|oc1<<3|oc2 —
	// the accSISAIRaw doc), as opposed to a table-backed index currently at a
	// "no accuracy prediction" sentinel. The sisa classifier uses it to track
	// raw-index CHANGES instead of collapsing every value into one
	// "no_accuracy" state.
	AccIndexRawOnly bool `json:"-"`
	// Alert is the GPS/QZSS broadcast URA-alert flag (regression fix/regression fix, IS-GPS-200N
	// §20.3.3.2 HOW bit 18 / §6.4.6.3 CNAV bit 38): true = the SV itself declares
	// its URA may be worse than broadcast — use at own risk. Absent until decoded
	// (and for constellations without the flag).
	Alert *bool `json:"alert,omitempty"`
	// WnMismatch : the broadcast week number (LNAV 10-bit / CNAV 13-bit,
	// rollover-disambiguated) disagrees with the collector wall-clock week — an
	// upload error, SV time fault, or replayed/spoofed signal. Absent until a
	// broadcast WN has been decoded for this entry.
	WnMismatch *bool `json:"wn_mismatch,omitempty"`
	// GpsOffsetNs and the a0g/a1g/t0g/wn0g quartet are the broadcast
	// system→GPS time offset (regression fix; Galileo GGTO today, docs/OUTPUT.md §1.1
	// reserves the same fields for the other constellations' offsets).
	// GpsOffsetNs is Eq. 24's Δt_systems = t_system − t_GPS evaluated at the
	// feed instant (GAL-OS-SIS-ICD-2.2 §5.1.8 — note the sign: positive means
	// the system's time scale is AHEAD of GPS); the quartet is the raw
	// broadcast polynomial (a0g s, a1g s/s, t0g s, wn0g truncated week) so a
	// consumer can re-evaluate at its own epoch. All absent until decoded, and
	// absent again after the §5.1.8 all-ones broadcast withdrawal — "absent =
	// unknown", never a stale offset.
	GpsOffsetNs *float64 `json:"gps_offset_ns,omitempty"`
	A0G         *float64 `json:"a0g,omitempty"`
	A1G         *float64 `json:"a1g,omitempty"`
	T0G         *int     `json:"t0g,omitempty"`
	WN0G        *int     `json:"wn0g,omitempty"`
	// KlobAlpha/KlobBeta and Bdgim are the SV's raw broadcast
	// ionosphere coefficient sets, served so they are queryable and (via the
	// gnss_snapshots feed dumps) replayable — a broadcast iono-coefficient
	// anomaly is a known spoofing tell, and evaluator will need
	// them. Today: BeiDou D1 subframe-1 α/β (B1I §5.2.4.7 Table 5-5 — the
	// BDS model, NOT interchangeable with GPS's Klobuchar) on C##@0 entries
	// and, from the same subframe on B3I, on C##@4 entries,
	// and B-CNAV2 MT30's BDGIM α1..α9 (B2a Table 7-10, TECu) on C##@8
	// entries. No evaluated delay is served from these yet — model evaluation
	// is regression fix, and iono_model_m stays absent until it lands.
	KlobAlpha *[4]float64 `json:"klob_alpha,omitempty"`
	KlobBeta  *[4]float64 `json:"klob_beta,omitempty"`
	Bdgim     *[9]float64 `json:"bdgim,omitempty"`
	// Dif/Sif/Aif and Sismai (regression fix, BeiDou B-CNAV2 entries) are the B2a
	// signal's broadcast real-time integrity flags, refreshed ~every 3 s
	// (BDS-SIS-B2a-1.0 Table 7-23): dif=true — the broadcast message
	// parameters exceed their predictive accuracy; sif=true — the signal is
	// abnormal; aif=true — the SISMAI value is invalid. Sismai is the raw
	// 4-bit monitoring-accuracy index (§7.17 — numeric semantics deferred by
	// the ICD, served raw). Absent until the flag block has decoded.
	Dif    *bool `json:"dif,omitempty"`
	Sif    *bool `json:"sif,omitempty"`
	Aif    *bool `json:"aif,omitempty"`
	Sismai *int  `json:"sismai,omitempty"`
	// UtcOffsetNs and the leap-schedule quartet are the SV's broadcast
	// system→UTC offset (regression fix; BeiDou B-CNAV2 MT34's BDT-UTC set today,
	// docs/OUTPUT.md §1.1 reserves the same fields for the other
	// constellations' UTC sets). UtcOffsetNs is BDS-SIS-B2a-1.0 Eq. 7-25's
	// ΔtUTC = ΔtLS + A0UTC + A1UTC·dt + A2UTC·dt² evaluated at the feed
	// instant (positive = the system's time scale is AHEAD of UTC), with the
	// Eq. 7-29 arm's ΔtLSF substituted once the WNLSF/DN leap event is in the
	// past. DtLS/DtLSF/WnLSF/Dn are the raw broadcast leap schedule so a
	// consumer can handle a pending leap itself. LeapMismatch is the regression fix
	// cross-check: the broadcast current leap count disagrees with this
	// collector's configured GPS−UTC count — a stale config (or a leap event
	// the config missed) that would silently shift every UTC conversion.
	// All absent until an SV's UTC set has decoded — "absent = unknown".
	UtcOffsetNs  *float64 `json:"utc_offset_ns,omitempty"`
	DtLS         *int     `json:"dt_ls,omitempty"`
	DtLSF        *int     `json:"dt_lsf,omitempty"`
	WnLSF        *int     `json:"wn_lsf,omitempty"`
	Dn           *int     `json:"dn,omitempty"`
	LeapMismatch *bool    `json:"leap_mismatch,omitempty"`
	// Osnma is the legacy presence boolean. OsnmaDataStatus removes its false
	// ambiguity: distributing = recent nonzero protocol data, not_distributing =
	// a recent all-zero field from this SV, stale = no recent field. None means
	// never observed/not E1-B. No value means cryptographic authentication;
	// NavListen does not yet verify the TESLA chain and tags.
	Osnma           *bool    `json:"osnma,omitempty"`
	OsnmaDataStatus string   `json:"osnma_data_status,omitempty"`
	IOD             *int     `json:"iod,omitempty"`
	OrbitDiscoM     *float64 `json:"orbit_disco_m,omitempty"`
	OrbitDiscoAgeS  *float64 `json:"orbit_disco_age_s,omitempty"`
	TimeDiscoNs     *float64 `json:"time_disco_ns,omitempty"`
	AODC            *int     `json:"aodc,omitempty"`
	AODE            *int     `json:"aode,omitempty"`
	Af0             *float64 `json:"af0,omitempty"`
	Af1             *float64 `json:"af1,omitempty"`
	Af2             *float64 `json:"af2,omitempty"`
	// FreqCh (regression fix, GLONASS-only) is the FDMA frequency channel k ∈ [−7, +6]
	// the tracked signal was received on (receiver freqId − 7, validated at the
	// boundary per regression fix). docs/CONSTELLATIONS.md §5 calls the channel "the"
	// identifier for FDMA satellites; serving it lets consumers cross-check a
	// tracked signal's channel against the broadcast almanac's HnA-derived
	// channel for the slot (docs/OUTPUT.md §1.4 freq_ch) — a mismatch means
	// mis-identification or spoofing (the DEFENSE-PNT cross-check family).
	FreqCh *int     `json:"freq_ch,omitempty"`
	XM     *float64 `json:"x_m,omitempty"`
	YM     *float64 `json:"y_m,omitempty"`
	ZM     *float64 `json:"z_m,omitempty"`
	// PosAtUnixNs (regression fix, detector-facing — not part of the JSON contract) is
	// the exact propagation epoch (svState.posAt) that produced x_m/y_m/z_m.
	// The cross-signal agreement check must compare two signals' positions ONLY
	// when both were propagated at the identical instant: Propagate uses one
	// `now` per tick, but an entry whose propagation failed a tick retains its
	// previous epoch, and an SV moves ~3–4 km/s — a sub-second epoch skew reads
	// as kilometres of fake divergence. The served integer tow cannot make that
	// distinction under a sub-second propagate_interval; this can. Zero = no
	// fresh position.
	PosAtUnixNs int64 `json:"-"`
	// PosIOD (regression fix verification follow-up, detector-facing) is the
	// issue-of-data of the ephemeris that produced x_m/y_m/z_m — stamped with
	// the position in Propagate, unlike the served `iod` (the CURRENT data
	// set). The cross-signal check keys its same-data-set precondition on THIS,
	// so a feed built between a changeover apply and the next Propagate tick
	// cannot pair an old position with a new IOD label and read the genuine
	// changeover delta as divergence. Nil when no fresh Kepler position.
	PosIOD    *int `json:"-"`
	Tow       *int `json:"tow,omitempty"`
	Wn        *int `json:"wn,omitempty"`
	LastSeenS int  `json:"last_seen_s"`
	// Conf (regression fix, docs/OUTPUT.md §1.1 / INTEGRITY §6) is the corroboration
	// count: distinct sources that delivered a structurally-decoded nav frame
	// for THIS satellite×signal within the fresh-receiver window. Always
	// present — 0 is a known value ("no current nav corroboration", e.g. an
	// iono-only RAWX entry), not an unknown. It measures observation recency,
	// not bit-for-bit agreement: per-source element hashes are not retained.
	// The Galileo cross-signal detector is a separate comparison between two
	// decoded signal paths. Consumers can use conf to distinguish multiple
	// recent witnesses from a single receiver's testimony without treating it
	// as proof that those witnesses delivered identical broadcast bits.
	Conf int `json:"conf"`
	// ConfWeighted counts the same sources by their vote weight
	// (Store.sourceVoteWeights): a station whose front end is jammed, or whose
	// assessment is inconsistent, counts for less, and one that is unassured or
	// indicates spoofing counts for nothing, since a spoofed receiver's decoded
	// navigation data is the attacker's. 0 ≤ conf_weighted ≤ conf.
	ConfWeighted float64 `json:"conf_weighted"`

	Perrecv map[string]*FeedPerRecv `json:"perrecv,omitempty"`
}

// FeedPerRecv is one observer's per-SV reception entry (docs/OUTPUT.md §1.1
// perrecv). It carries fresh receiver reception, derived look angles, and the
// measured-iono fields described by docs/MATH.md §7.4.
type FeedPerRecv struct {
	observedAt    time.Time // exact observation time, used only while assembling the feed
	AziDeg        *float64  `json:"azi_deg,omitempty"`
	ElevDeg       *float64  `json:"elev_deg,omitempty"`
	Cn0DBHz       *int      `json:"cn0_db_hz,omitempty"`
	QI            *int      `json:"qi,omitempty"`
	PrResM        *float64  `json:"prres_m,omitempty"`
	Used          *bool     `json:"used,omitempty"`
	LastSeenS     *int      `json:"last_seen_s,omitempty"`
	IonoDelayM    *float64  `json:"iono_delay_m,omitempty"`
	IonoPairSigID *int      `json:"iono_pair_sigid,omitempty"`
	IonoCal       *int      `json:"iono_cal,omitempty"` // 0 = uncalibrated (receiver DCB not separated)
}

// GlobalFeed is the system-wide counters view (docs/OUTPUT.md §1.2). Per-
// constellation SV/signal counts plus live totals and the leap-second count. The
// broadcast time-system offsets (gps_utc_offset_ns, …) are transcribed values, not
// computed by us. Those offsets are satellite-scoped in FeedSV (currently
// BeiDou B-CNAV2); no constellation-wide consensus is projected into this
// global object, so unknown offsets remain absent rather than guessed as zero.
type GlobalFeed struct {
	LastSeen           int64          `json:"last_seen"`
	LeapSeconds        int            `json:"leap_seconds"`
	TotalLiveSVs       int            `json:"total_live_svs"`
	TotalLiveSignals   int            `json:"total_live_signals"`
	TotalLiveReceivers int            `json:"total_live_receivers"`
	Counts             map[string]int `json:"-"` // flattened into <c>_svs / <c>_sigs by the marshaller
}

// AlmanacEntry is one coarse-orbit entry (docs/OUTPUT.md §1.4). This build fills it
// from the precise broadcast ephemeris for every currently-observed SV
// (position_source "ephemeris", eph_source 0, observed true). Decoded GLONASS,
// GPS, Galileo, QZSS and BeiDou almanacs also contribute coarse, potentially
// out-of-view entries with position_source "almanac". There is no TLE fill.
type AlmanacEntry struct {
	Name           string  `json:"name"`
	GnssID         int     `json:"gnssid"`
	Observed       bool    `json:"observed"`
	EcefXM         float64 `json:"ecef_x_m"`
	EcefYM         float64 `json:"ecef_y_m"`
	EcefZM         float64 `json:"ecef_z_m"`
	LatDeg         float64 `json:"lat_deg"`
	LonDeg         float64 `json:"lon_deg"`
	InclinationRad float64 `json:"inclination_rad"`
	T0e            int     `json:"t0e"`
	T              int     `json:"t"`
	EphSource      int     `json:"eph_source"`
	PositionSource string  `json:"position_source"`

	// GLONASS-only ascending-node longitude and its epoch (docs/OUTPUT.md §1.4),
	// absent for other constellations.
	LambdaNA  *float64 `json:"lambda_na,omitempty"`
	TLambdaNA *float64 `json:"t_lambda_na,omitempty"`

	// Operable (regression fix, GLONASS-only) is the almanac CnA ground-segment health
	// flag, re-normalized so true = operable. The broadcast polarity is INVERTED
	// vs Bn/ℓn: Cn = 0 indicates malfunction, Cn = 1 operable (GLO-ICD-5.1
	// §5.3), and ICD Table 5.1 requires Cn analyzed jointly with Bn(ℓn) for the
	// usability decision. For a slot out of ephemeris view the almanac is its
	// only presence in the feeds and Cn its only broadcast health indicator —
	// before this field, a slot ground control had already flagged inoperable
	// (the flag reaches every SV's almanac within ~16 h, §5.3) served as a
	// normal coarse-orbit entry, indistinguishable from a healthy one. An
	// inoperable slot's entry is deliberately still served: consumers want the
	// position of an unhealthy SV; it is the flag that was missing.
	Operable *bool `json:"operable,omitempty"`

	// FreqCh (regression fix, GLONASS-only): the slot's FDMA channel k from the
	// broadcast almanac word HnA (Table 4.10 mapping, validated per regression fix) —
	// the almanac side of the eph-vs-almanac channel cross-check (see
	// FeedSV.FreqCh).
	FreqCh *int `json:"freq_ch,omitempty"`
}

// SBASEntry is one augmentation-system health entry (docs/OUTPUT.md §1.5).
type SBASEntry struct {
	Provider   string `json:"provider"`
	HealthCode int    `json:"health_code"`
	LastSeen   int64  `json:"last_seen"`
	LastSeenS  int    `json:"last_seen_s"`
	LastType   int    `json:"last_type"`
	LastType0  *int64 `json:"last_type_0,omitempty"`
	LastType0S *int   `json:"last_type_0_s,omitempty"`
}

// FeedSVs builds the svs feed as of now (docs/OUTPUT.md §1.1).
func (s *Store) FeedSVs(now time.Time) map[string]FeedSV {
	out := s.feedSVs(now, s.receivedSignalTimes())
	s.mergeStationReception(out, now)
	return out
}

// DecodedSVs supplies the integrity detector with independently decoded
// navigation and observables. A page receipt alone cannot refresh that evidence.
func (s *Store) DecodedSVs(now time.Time) map[string]FeedSV {
	return s.feedSVs(now, nil)
}

func (st *svState) hasFeedData() bool {
	galileoStatus, _, _ := st.galileoSIS()
	return st.haveEph || st.haveGloEph || len(st.ionoBySource) != 0 ||
		(st.key.G == gnss.Galileo && (galileoStatus != "" ||
			!st.galileoAlertAt.IsZero()))
}

func (s *Store) feedSVs(now time.Time, receipts map[Key]time.Time) map[string]FeedSV {
	out := make(map[string]FeedSV)
	weights := s.sourceVoteWeights(now)
	// A GLONASS satellite broadcasts one string on both bands and its strings
	// are decoded into the one @0 entry. Once an L2OF string has carried the
	// health words, that health is the L2OF row's own decoded broadcast too.
	l2Health := map[Key]int{}
	for _, sh := range s.shards {
		sh.mu.Lock()
		for key, st := range sh.m {
			if key.G == gnss.GLONASS && key.Sig == 0 && st.gloL2Health && st.haveHealth {
				l2Health[Key{G: key.G, Sv: key.Sv, Sig: 2}] = st.health
			}
			at, received := receipts[key]
			if !received && !st.hasFeedData() {
				continue
			}
			row := st.feedSV(now, weights)
			if at.After(st.lastSeen) {
				row.LastSeenS = int(now.Sub(at).Seconds())
			}
			out[key.Name()] = row
			delete(receipts, key)
		}
		sh.mu.Unlock()
	}
	for key, at := range receipts {
		row := signalRow(key, at, now)
		if health, ok := l2Health[key]; ok {
			row.HealthCode, row.HealthIssueLevel = healthFor(key.G, key.Sig, health)
			row.HealthSubcode = health
		}
		out[key.Name()] = row
	}
	return out
}

func signalRow(key Key, seen, now time.Time) FeedSV {
	return FeedSV{
		FullName: fullName(key.G, key.Sv, key.Sig),
		Name:     fmt.Sprintf("%c%02d", key.G.Letter(), key.Sv),
		GnssID:   int(key.G), SvID: key.Sv, SigID: key.Sig,
		LastSeenS: int(now.Sub(seen).Seconds()),
	}
}

// freshReceiverWindow bounds how recently a source must have observed a decoded
// nav frame for its corroboration vote to count toward conf. Mirrors
// detect.FreshReceiverThreshold ("a receiver's vote only counts if it saw the SV
// this recently", docs/INTEGRITY.md §2) — duplicated as a local constant because
// detect depends on state, not the reverse (the liveReceiverWindow precedent);
// keep the two in sync if the operating point moves.
const freshReceiverWindow = 60 * time.Second

const (
	GalileoSISHealthy            = "healthy"
	GalileoSISMarginal           = "marginal"
	GalileoSISUnhealthy          = "unhealthy"
	GalileoSISExtendedOperations = "extended_operations"
	GalileoSISInconsistent       = "inconsistent"
)

// galileoSIS applies GAL-OS-SDD-1.3 Table 6. SHS alone is not a complete
// SIS status: DVS and SISA have higher precedence than Extended Operations
// Mode, while an out-of-service/in-test SHS or dummy message is immediately
// unhealthy. EOM's defined signature is SHS=2, DVS=0, SISA=125; another
// non-NAPA SISA with SHS=2 is internally inconsistent, not silently promoted.
func (st *svState) galileoSIS() (status string, code, level int) {
	if st.galileoDummy {
		return GalileoSISUnhealthy, 3, 2
	}
	if !st.haveHealth {
		return "", 0, 0
	}
	switch st.health {
	case 1, 3:
		return GalileoSISUnhealthy, 3, 2
	case 0, 2:
		// These states need both remaining SIS inputs before classification.
	default:
		return GalileoSISInconsistent, 2, 2
	}
	if !st.haveGalileoDVS || st.accKind != accSISA {
		return "", 0, 0
	}
	if st.galileoDVS == 1 || st.accIdx == 255 {
		return GalileoSISMarginal, 2, 1
	}
	if st.galileoDVS != 0 {
		return GalileoSISInconsistent, 2, 2
	}
	if st.health == 2 {
		if st.accIdx == 125 {
			return GalileoSISExtendedOperations, 2, 1
		}
		return GalileoSISInconsistent, 2, 2
	}
	return GalileoSISHealthy, 1, 0
}

// feedSV projects one svState to a FeedSV. weights are the sources' vote weights;
// an absent source weighs 1. The caller holds the shard lock.
func (st *svState) feedSV(now time.Time, weights map[string]float64) FeedSV {
	g := st.key.G
	// health_code 0 ("unknown") until this SV's own health bits have
	// actually been decoded -- an iono-only SV, or a Galileo SV whose
	// word 5 hasn't arrived yet, otherwise served a false "OK" from st.health's
	// zero value.
	var code, level int
	var galileoStatus string
	if g == gnss.Galileo {
		galileoStatus, code, level = st.galileoSIS()
	} else if st.haveHealth {
		code, level = healthFor(g, st.key.Sig, st.health)
	}
	e := signalRow(st.key, st.lastSeen, now)
	e.HealthCode, e.HealthIssueLevel, e.HealthSubcode = code, level, st.health
	if g == gnss.Galileo {
		e.GalileoSISStatus = galileoStatus
		if st.haveHealth {
			v := st.health
			e.GalileoSHS = &v
		}
		if st.haveGalileoDVS {
			v := st.galileoDVS
			e.GalileoDVS = &v
		}
		if !st.galileoDummyAt.IsZero() {
			v := st.galileoDummy
			e.GalileoDummy = &v
		}
		if !st.galileoAlertAt.IsZero() {
			age := int(now.Sub(st.galileoAlertAt).Seconds())
			if age < 0 {
				age = 0
			}
			live := now.Sub(st.galileoAlertAt) <= galileoPageLiveWindow
			e.GalileoAlertPage, e.GalileoAlertPageAgeS = &live, &age
		}
	}
	// count the sources corroborating this entry within the fresh
	// window; prune the rest so the map stays bounded by the CURRENT fleet (a
	// renamed source ages out here rather than lingering). Mutating under the
	// shard lock the caller holds.
	var weighted float64
	for src, at := range st.seenBy {
		if now.Sub(at) <= freshReceiverWindow {
			e.Conf++
			w, ok := weights[src]
			if !ok {
				w = 1
			}
			weighted += w
		} else {
			delete(st.seenBy, src)
			for key := range st.order {
				if key.source == src {
					delete(st.order, key)
				}
			}
		}
	}
	// Hundredths: the weights are tenths and halves, so this removes only the
	// float summation residue, deterministically whatever the map order.
	e.ConfWeighted = math.Round(weighted*100) / 100
	// posFresh gates both the position and (for Kepler-family below) its
	// paired tow/wn on the same stored propagation epoch, so the two can never
	// disagree the way "position from the last tick, tow recomputed at feed-build
	// time" did -- and a position frozen by a repeatedly-failing propagate tick
	// (havePos stays true; posAt stops advancing) is dropped once it's stale,
	// rather than served forever alongside an ever-fresher-looking tow.
	posFresh := st.havePos && finiteECEF(st.pos) && !st.posAt.IsZero() && now.Sub(st.posAt) <= posStaleBound
	if posFresh {
		x, y, z := st.pos.X, st.pos.Y, st.pos.Z
		e.XM, e.YM, e.ZM = &x, &y, &z
		e.PosAtUnixNs = st.posAt.UnixNano() // exact epoch for the cross-signal compare
	}
	if st.orbitDiscoValid && finite(st.orbitDisco) {
		v := st.orbitDisco
		e.OrbitDiscoM = &v
		age := now.Sub(st.discoAt).Seconds()
		e.OrbitDiscoAgeS = &age
	}
	if st.timeDiscoValid && finite(st.timeDiscoNs) {
		v := st.timeDiscoNs
		e.TimeDiscoNs = &v
	}
	if st.accKind != accNone {
		idx := st.accIdx
		e.AccIndex = &idx // serve the raw index even when it maps to no metres value
		e.AccIndexRawOnly = st.accKind == accSISAIRaw
	}
	if st.haveAlert {
		a := st.alert
		e.Alert = &a
	}
	if st.haveWN {
		w := st.wnMismatch
		e.WnMismatch = &w
	}
	// SISA 125 ordinarily maps to 6 m, but in Galileo EOM it is a fixed mode
	// marker explicitly not representative of ranging accuracy (GAL-OS-SDD-1.3
	// §2.3.1.3). Keep acc_index=125 while withholding a false sisa_m claim.
	galileoEOMIndicator := g == gnss.Galileo && galileoStatus == GalileoSISExtendedOperations && st.accIdx == 125
	if m, ok := sisaFor(st.accKind, st.accIdx); ok && finite(m) && !galileoEOMIndicator {
		e.SISAValid, e.SISAM = true, &m
	}
	if st.haveAOD {
		aodc, aode := st.aodc, st.aode
		e.AODC, e.AODE = &aodc, &aode
	}
	if st.haveOSNMA {
		status := "stale"
		if !st.osnmaLastObserved.IsZero() && now.Sub(st.osnmaLastObserved) <= osnmaLiveWindow {
			status = "not_distributing"
			if !st.osnmaLastLive.IsZero() && now.Sub(st.osnmaLastLive) <= osnmaLiveWindow {
				status = "distributing"
			}
		}
		on := status == "distributing"
		e.Osnma = &on
		e.OsnmaDataStatus = status
	}
	if st.ggto != nil {
		a0, a1 := st.ggto.a0g, st.ggto.a1g
		t0, w0 := int(st.ggto.t0g), st.ggto.wn0g
		e.A0G, e.A1G, e.T0G, e.WN0G = &a0, &a1, &t0, &w0
		// Evaluate Eq. 24 at the feed instant on the continuous GPS-seconds
		// axis: dt = t_now − t_ref is axis-invariant, and the ±31-week §5.1.8
		// broadcast bound makes the mod-64 nearest-cycle disambiguation of the
		// 6-bit WN0G exact. Worst case |dt| ≈ 31 weeks with A1G
		// bounded by its 12-bit ×2⁻⁵¹ coding keeps the rate term ≤ ~17 µs —
		// no wrap handling needed beyond the week disambiguation.
		ref := gnsstime.GNSSTime{
			Sys:  gnsstime.SysGalileo,
			Week: gnsstime.DisambiguateWeek(gnsstime.SysGalileo, st.ggto.wn0g, 6, float64(now.Unix()), float64(gpsUTCOffset)),
			TOW:  st.ggto.t0g,
		}
		if refGPS, ok := ref.GPSSeconds(); ok {
			// the wall-clock side of dt reduces through the same
			// epoch table as the reference (SysGPS offset is 0 by definition).
			gpsNow, _ := gnsstime.SystemSeconds(gnsstime.SysGPS, float64(now.Unix()), float64(gpsUTCOffset))
			dt := gpsNow - refGPS
			if off := (a0 + a1*dt) * 1e9; finite(off) {
				e.GpsOffsetNs = &off
			}
		}
	}
	if st.haveBdsFlags {
		dif, sif, aif, sismai := st.bdsDIF, st.bdsSIF, st.bdsAIF, st.bdsSISMAI
		e.Dif, e.Sif, e.Aif, e.Sismai = &dif, &sif, &aif, &sismai
	}
	if st.haveBdsKlob {
		a, b := st.bdsKlobAlpha, st.bdsKlobBeta
		e.KlobAlpha, e.KlobBeta = &a, &b
	}
	if st.haveBDGIM {
		g := st.bdgim
		e.Bdgim = &g
	}
	if st.bdtUTC != nil {
		u := st.bdtUTC
		// evaluate Eq. 7-25 (BDS-SIS-B2a-1.0 §7.12.2) at the feed
		// instant on the continuous BDT axis. BDT = GPST − 14 s exactly (both
		// leap-free scales; BDT epoch 2006-01-01 is 1356 GPS weeks after the
		// GPS epoch), so BDT seconds since the BDT epoch come from gnsstime's
		// SystemSeconds — the same audited epoch constant weekFor/towFor now
		// reduce through, not a third local (gps−14)−1356·604800
		// fold. WNot is the full 13-bit BDT week (no truncation to
		// disambiguate, unlike the GGTO's 6-bit WN0G). The reference
		// (WNot, tot) makes dt exact across week boundaries — no half-week
		// wrap involved (the regression fix deviation does not apply here).
		bdt, _ := gnsstime.SystemSeconds(gnsstime.SysBeiDou, float64(now.Unix()), float64(gpsUTCOffset)) // SysBeiDou cannot fail
		dt := bdt - (float64(u.WNot)*gnsstime.WeekSeconds + u.Tot)
		// Leap-arm choice (§7.12.2 cases 1/3, mirroring B1I §5.2.4.18 and
		// IS-GPS-200N §20.3.3.5.2.4): ΔtLS before the WNLSF/DN event, ΔtLSF
		// after. The event instant is the END of day DN of week WNLSF — DN is
		// 0–6 (Table 7-20, ruling out GPS's 1-based 1–7 reading), so day DN
		// spans [DN·86400, (DN+1)·86400) of the week; B2a §7.12.2 defines the
		// case-2 accommodation span as "six hours prior to the leap second
		// time ... six hours after", whose upper edge B1I prints as "DN+5/4"
		// (days) — together fixing the event at (DN+1)·86400. (B1I's printed
		// LOWER edge is the asymmetric "DN+2/3"; older IS-GPS-200N revisions
		// (pre-N; not vendored here) printed the corresponding pair as DN+3/4 —
		// the vendored IS-GPS-200N uses no day-fraction notation at all,
		// phrasing §20.3.3.5.2.4's case-b window as "six hours prior to the
		// effectivity time to six hours after the effectivity time".
		// Either way the B1I asymmetry is an apparent ICD typo and does not
		// move the event instant this boundary hangs on.) Within ±6 h of a real
		// leap the served value follows this instant rather than the case-2 day-wrap
		// presentation, which affects tUTC's modulo form, not the offset
		// magnitude served here.
		leap := u.DtLS
		if bdt >= float64(u.WNLSF)*weekSeconds+float64(u.DN+1)*86400 {
			leap = u.DtLSF
		}
		if off := (leap + u.A0 + u.A1*dt + u.A2*dt*dt) * 1e9; finite(off) {
			e.UtcOffsetNs = &off
		}
		dtLS, dtLSF, wnlsf, dn := int(u.DtLS), int(u.DtLSF), u.WNLSF, u.DN
		e.DtLS, e.DtLSF, e.WnLSF, e.Dn = &dtLS, &dtLSF, &wnlsf, &dn
		// regression fix cross-check: the broadcast BDT-UTC leap count and this
		// collector's configured GPS−UTC count describe the same physical leap
		// history, offset by the fixed 14 s BDT-GPST alignment (BDT epoch
		// 2006-01-01, when GPS−UTC was 14 s) — so broadcast + 14 must equal
		// gpsUTCOffset. Compare the currently-applicable arm so the check
		// doesn't false-fire in the window where ΔtLS is already the past
		// count of a superseded event.
		mm := int64(leap)+14 != gpsUTCOffset
		e.LeapMismatch = &mm
	}
	for src, tr := range st.ionoBySource {
		if !tr.pri.recvAt.IsZero() {
			age := now.Sub(tr.pri.recvAt)
			if age >= 0 && age <= rfStaleAfter {
				if e.Perrecv == nil {
					e.Perrecv = map[string]*FeedPerRecv{}
				}
				per := e.Perrecv[src]
				if per == nil {
					per = &FeedPerRecv{}
					e.Perrecv[src] = per
				}
				seen := int(age.Seconds())
				per.LastSeenS, per.observedAt = &seen, tr.pri.recvAt
				if tr.pri.cn0 > 0 {
					cn0 := tr.pri.cn0
					per.Cn0DBHz = &cn0
				}
			}
		}
		// a receiver may carry several matured secondary arcs (e.g. both
		// L2C and L5); the feed still serves one iono_pair_sigid per receiver, so
		// pick whichever secondary paired most recently.
		var best *secTrack
		var bestSig int
		for sigID, secT := range tr.secs {
			if !secT.hasDelay || !finite(secT.delayM) || secT.delayAt.IsZero() || now.Sub(secT.delayAt) > ionoDelayTTL {
				continue
			}
			// Ties happen in the realistic shape: two secondaries maturing in the
			// same RAWX epoch share both delayAt (one Recv per RXM-RAWX message)
			// and lastEpochS (both equal the primary's epoch), so break the last
			// tie on sigID (lower = more primary) to keep the pick deterministic.
			if best == nil || secT.delayAt.After(best.delayAt) ||
				(secT.delayAt.Equal(best.delayAt) && (secT.lastEpochS > best.lastEpochS ||
					(secT.lastEpochS == best.lastEpochS && sigID < bestSig))) {
				best, bestSig = secT, sigID
			}
		}
		if best == nil {
			continue
		}
		if e.Perrecv == nil {
			e.Perrecv = map[string]*FeedPerRecv{}
		}
		d, ps, cal := best.delayM, bestSig, 0
		per := e.Perrecv[src]
		if per == nil {
			per = &FeedPerRecv{}
			e.Perrecv[src] = per
		}
		per.IonoDelayM, per.IonoPairSigID, per.IonoCal = &d, &ps, &cal
	}

	if g == gnss.GLONASS {
		if st.haveGloEph {
			k := st.gloEph.FreqCh // boundary-validated, k = freqId − 7
			e.FreqCh = &k
			// Inside the serving cap the ICD-defined day-wrapped age is served
			// unchanged; it is legitimately NEGATIVE for roughly the first half of
			// each tb interval, because the immediate data are referred to the
			// MIDDLE of the interval (GLO-ICD-5.1 §4.4) — documented in
			// docs/OUTPUT.md §1.1, not a bug.
			age := gnsstime.EphAgeDay(gloTOD(now), st.gloEph.Tb) / 60.0
			// regression fix (replacing the regression fix wall-switch + 720-clamp pair, which
			// was day-PERIODIC — at +24 h a frozen tb's wrapped age re-read ≈ 0
			// and eph_aged debounce-confirmed a false recovery daily, and a
			// reception loss mid-episode stepped the served age DOWN from 720 to
			// 60): past the serving bound, serve the wall-clock time since the tb
			// VALUE last changed (gloTbAt) — monotone in every regime, no wrap,
			// no step-down. It can LEAD the broadcast-epoch age by up to half a
			// tb interval (tb is the interval MIDDLE, GLO-ICD-5.1 §4.4, so its
			// strings begin ≤ 30 min before tb's own epoch) — a conservative
			// bias, acceptable in a fault regime far past the 140 min eph_aged
			// threshold. a replayed stale set has gloTbAt ≈ now but a
			// days-old forensic stamp — take the larger of the two ages.
			tbAge := now.Sub(st.gloTbAt)
			if fr := now.Sub(st.gloEphRecvAt); !st.gloEphRecvAt.IsZero() && fr > tbAge {
				tbAge = fr
			}
			if !st.gloTbAt.IsZero() && tbAge > gloPropagateMaxEphAge {
				age = tbAge.Minutes()
			} else if age < gloServeMinTk.Minutes() {
				// First-apply mis-epoch residual (regression fix follow-up, narrowed by
				// regression fix — the frozen-tb re-wrap case is handled above): a
				// freshly-received, bogus-but-Hamming-valid tb far from the wall
				// TOD reads wrapped-negative here while gloTbAt is fresh. The true
				// broadcast age is unknowable; clamp to the +720 wrap ceiling so a
				// negative alias can never read "fresher than fresh".
				age = 720
			}
			if finite(age) {
				e.EphAgeM = &age
			}
		}
		return e
	}

	// Kepler-family: clock polynomial, time-of-week/week, ephemeris age. an
	// SV present only via RAWX observables (st.haveEph == false) has no clock/toe
	// to report -- af0/af1/af2 = 0 and eph_age_m computed against Toe = 0 are
	// fabricated sentinels, not measurements, and the half-week-wrapped age against
	// a zero Toe can debounce-confirm a false eph_aged event. Gate the whole block
	// on haveEph; the entry itself (and its per-receiver iono, above) is still
	// published either way.
	if st.haveEph {
		// iod is a decoded issue-of-data; for an eph-less SV (iono-only RAWX) a
		// served iod:0 is a fabricated value indistinguishable from a genuine IODE 0, so
		// gate it on haveEph like the clock fields ("absent = unknown"). GLONASS (haveGloEph,
		// no issue-of-data) correctly never reaches this block.
		iod := st.iod
		e.IOD = &iod
		// regression fix (regression fix/regression fix discipline for the clock): the CNAV and B-CNAV2
		// families can assemble an ephemeris before any clock message has decoded
		// — st.clk's zero af0/af1/af2 would serve as fabricated sentinels without
		// the haveClk gate ("absent = unknown", docs/OUTPUT.md §1.1).
		if st.haveClk && finite(st.clk.Af0) && finite(st.clk.Af1) && finite(st.clk.Af2) {
			af0, af1, af2 := st.clk.Af0, st.clk.Af1, st.clk.Af2
			e.Af0, e.Af1, e.Af2 = &af0, &af1, &af2
		}
		// tow/wn are "time-of-week of the solution" (docs/OUTPUT.md §1.1) --
		// the solution is x_m/y_m/z_m, so tow/wn must be the epoch that produced
		// that position (st.posAt), not "now" at feed-build time. Gated on posFresh
		// (not just haveEph) so tow/wn are never served without the position they
		// describe.
		if posFresh {
			tow := int(towFor(g, st.posAt))
			e.Tow = &tow
			if wn, ok := weekFor(g, st.posAt); ok {
				e.Wn = &wn
			}
			pi := st.posIOD // the position's own data set, not the current one
			e.PosIOD = &pi
		}
		age := gnsstime.EphAgeMinutes(towFor(g, now), st.eph.Toe)
		// the SOW-based age wraps to ±half-week, so past the serving cap a
		// week-stale ephemeris would read near-zero here and the eph_aged detector
		// would consume that lie even though Propagate has stopped serving its
		// position. Beyond propagateMaxEphAge switch to the wall-clock age since
		// apply (a lower bound on the true broadcast age — it omits the sub-fit-
		// interval toe→apply offset), which is monotonic, cannot wrap, and keeps
		// eph_aged latched. Inside the cap the ICD-defined SOW age (which can be
		// legitimately negative before toe) is served unchanged, per the §1.1
		// contract.
		// the apply-time age alone is replay-blind — a spool drain
		// applies a days-old set with ephAt ≈ now while the SOW age wraps small,
		// exactly the lie this fallback exists to prevent. Take the larger of the
		// apply-time and forensic-reception ages (they agree to ±5 min live;
		// replay makes the forensic age the honest one) and switch on the cap.
		wall := now.Sub(st.ephAt)
		if wr := now.Sub(st.ephRecvAt); !st.ephRecvAt.IsZero() && wr > wall {
			wall = wr
		}
		if !st.ephAt.IsZero() && wall > propagateMaxEphAge {
			age = wall.Minutes()
		}
		if finite(age) {
			e.EphAgeM = &age
		}
	}
	return e
}

// FeedGlobal builds the global counters feed as of now (docs/OUTPUT.md §1.2).
func (s *Store) FeedGlobal(now time.Time) GlobalFeed {
	g := GlobalFeed{LeapSeconds: int(gpsUTCOffset), Counts: map[string]int{}}
	svs := map[gnss.GNSSID]map[int]bool{} // distinct SVIDs per constellation
	var last time.Time
	signals := s.receivedSignalTimes()
	for _, sh := range s.shards {
		sh.mu.Lock()
		for key, st := range sh.m {
			at, received := signals[key]
			if !received && !st.hasFeedData() {
				continue
			}
			if !received || st.lastSeen.After(at) {
				signals[key] = st.lastSeen
			}
		}
		sh.mu.Unlock()
	}
	g.TotalLiveSignals = len(signals)
	for key, at := range signals {
		g.Counts[key.G.String()+"_sigs"]++
		if svs[key.G] == nil {
			svs[key.G] = map[int]bool{}
		}
		svs[key.G][key.Sv] = true
		if at.After(last) {
			last = at
		}
	}
	for id, set := range svs {
		g.Counts[id.String()+"_svs"] = len(set)
		g.TotalLiveSVs += len(set)
	}
	// SBAS nav state lives in s.sbas (never the shards), so its counts were
	// structurally absent even with live WAAS/EGNOS reception. Count fresh PRNs — one SV and
	// one signal each. The navigation totals above cover the rows in the svs feed.
	s.sbasMu.Lock()
	sbasN := 0
	for _, st := range s.sbas {
		if now.Sub(st.lastSeen) <= sbasStaleAfter {
			sbasN++
			if st.lastSeen.After(last) {
				last = st.lastSeen
			}
		}
	}
	s.sbasMu.Unlock()
	g.Counts[gnss.SBAS.String()+"_svs"] = sbasN
	g.Counts[gnss.SBAS.String()+"_sigs"] = sbasN
	// zero-fill every constellation pair so a count of 0 is an explicit value, not an
	// absent-vs-0 ambiguity for a count (IMES=4 is never emitted, docs/CONSTELLATIONS §0).
	for _, id := range []gnss.GNSSID{gnss.GPS, gnss.SBAS, gnss.Galileo, gnss.BeiDou, gnss.QZSS, gnss.GLONASS, gnss.NavIC} {
		if _, ok := g.Counts[id.String()+"_svs"]; !ok {
			g.Counts[id.String()+"_svs"] = 0
		}
		if _, ok := g.Counts[id.String()+"_sigs"]; !ok {
			g.Counts[id.String()+"_sigs"] = 0
		}
	}
	if !last.IsZero() {
		g.LastSeen = last.Unix()
	}
	g.TotalLiveReceivers = s.countLiveReceivers(now)
	return g
}

// liveReceiverWindow bounds how recently a station must have produced a nav frame,
// an SBF range measurement or an RF-telemetry sample to count toward
// total_live_receivers. Mirrors
// detect.ObserverOfflineThreshold ("an observer unseen this long is offline",
// docs/INTEGRITY.md §2) — duplicated as a local constant rather than imported
// because detect depends on state, not the reverse; keep the two in sync if the
// operating point moves.
const liveReceiverWindow = 300 * time.Second

// LiveReceivers is the exported live-station count for the detector's
// fleet-footprint gate (regression fix, detect.SilenceMinReceivers): the same number
// FeedGlobal serves as total_live_receivers, so the events channel and the
// global feed can never disagree about the fleet size a suppression decision
// was based on.
func (s *Store) LiveReceivers(now time.Time) int { return s.countLiveReceivers(now) }

// StationLastSeen gives the station_offline classifier the age of the most recent
// navigation, RF, SBF measurement, board or solution sample for each station.
// Stored timestamps continue to age after the stream goes silent.
func (s *Store) StationLastSeen(now time.Time) map[string]int {
	return s.lastSeenAges(now, true)
}

// ReceiverLastSeen combines navigation, RF and SBF measurement timestamps from
// this audience's projection. Private board reports and solutions contribute only
// to StationLastSeen.
func (s *Store) ReceiverLastSeen(now time.Time) map[string]int {
	return s.lastSeenAges(now, false)
}

func (s *Store) lastSeenAges(now time.Time, includePrivate bool) map[string]int {
	last := map[string]time.Time{}
	s.capMu.Lock()
	for id, st := range s.caps {
		if t, ok := last[id]; !ok || st.lastSeen.After(t) {
			last[id] = st.lastSeen
		}
	}
	for id, at := range s.sbfLastMeasured {
		if at.After(last[id]) {
			last[id] = at
		}
	}
	s.capMu.Unlock()
	s.rfMu.Lock()
	for id, st := range s.rf {
		if t, ok := last[id]; !ok || st.lastSeen.After(t) {
			last[id] = st.lastSeen
		}
	}
	// A station that delivers only board telemetry or receiver solutions
	// never enters caps or rf, so without these two the offline classifier had
	// nothing to hold or raise for it: an enrolled observer that lost its
	// receiver stream but kept reporting was invisible to station_offline.
	// Liveness is the union of every input a station produces; the live
	// receiver count (countLiveReceivers) deliberately stays with the receiver
	// inputs above and never counts these two.
	if includePrivate {
		for id, st := range s.boards {
			if t, ok := last[id]; !ok || st.last.ReceivedAt.After(t) {
				last[id] = st.last.ReceivedAt
			}
		}
		for id, st := range s.integrity {
			if t, ok := last[id]; !ok || st.lastInput.After(t) {
				last[id] = st.lastInput
			}
		}
	}
	s.rfMu.Unlock()
	out := make(map[string]int, len(last))
	for id, t := range last {
		out[id] = int(now.Sub(t).Seconds())
	}
	return out
}

// countLiveReceivers counts distinct stations seen within liveReceiverWindow of
// now through a navigation frame, an SBF range measurement or RF telemetry: the
// receiver inputs ReceiverLastSeen reads, since a station can report any of
// them. The count and a station's own last-seen age therefore agree about
// whether that station is reporting.
func (s *Store) countLiveReceivers(now time.Time) int {
	live := map[string]bool{}
	s.capMu.Lock()
	for id, st := range s.caps {
		if now.Sub(st.lastSeen) <= liveReceiverWindow {
			live[id] = true
		}
	}
	for id, at := range s.sbfLastMeasured {
		if now.Sub(at) <= liveReceiverWindow {
			live[id] = true
		}
	}
	s.capMu.Unlock()
	s.rfMu.Lock()
	for id, st := range s.rf {
		if now.Sub(st.lastSeen) <= liveReceiverWindow {
			live[id] = true
		}
	}
	s.rfMu.Unlock()
	return len(live)
}

// FeedAlmanac builds the almanac feed as of now (docs/OUTPUT.md §1.4), one coarse
// entry per currently-observed SV derived from its precise broadcast ephemeris.
func (s *Store) FeedAlmanac(now time.Time) map[string]AlmanacEntry {
	out := make(map[string]AlmanacEntry)
	// bestSig tracks the winning signal's SigID per SV name : one entry per
	// SV, and the pick must be deterministic (lowest SigID — the primary signal)
	// rather than dependent on Go's randomized map/shard iteration order, so
	// replays/backfills reproduce the same almanac.
	bestSig := map[string]int{}
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, st := range sh.m {
			if !st.havePos || !finiteECEF(st.pos) || st.posAt.IsZero() || now.Sub(st.posAt) > posStaleBound {
				continue
			}
			name := fmt.Sprintf("%c%02d", st.key.G.Letter(), st.key.Sv)
			if prev, seen := bestSig[name]; seen && st.key.Sig >= prev {
				continue // a lower-SigID (more primary) signal already won this SV
			}
			bestSig[name] = st.key.Sig
			ent := AlmanacEntry{
				Name:           name,
				GnssID:         int(st.key.G),
				Observed:       true,
				EcefXM:         st.pos.X,
				EcefYM:         st.pos.Y,
				EcefZM:         st.pos.Z,
				T:              int(st.posAt.Unix()),
				EphSource:      0,
				PositionSource: "ephemeris",
			}
			ell := physconst.WGS84
			if p, ok := physconst.For(st.key.G); ok {
				ell = p.Datum
			}
			gd := geo.ECEFToGeodetic(st.pos, ell)
			ent.LatDeg, ent.LonDeg = geo.Deg(gd.Lat), geo.Deg(gd.Lon)
			if st.haveEph {
				ent.InclinationRad = st.eph.I0
				ent.T0e = int(st.eph.Toe)
			}
			out[name] = ent
		}
		sh.mu.Unlock()
	}
	s.addGlonassAlmanac(out, now)
	s.addKeplerAlmanac(out, now)
	return out
}

// gloMeanInclination is the GLONASS mean orbital inclination (63°, ICD Ed. 5.1
// §A.3.2.1); the almanac broadcasts Δi as a correction to it.
var gloMeanInclination = 63.0 * physconst.Pi / 180.0

// addGlonassAlmanac adds an almanac entry for every GLONASS slot that is not already
// observed (out-of-view SVs the ephemeris store cannot carry). Each is propagated to now
// with the analytic almanac propagator (docs/MATH.md §3.1) at the actual current MT
// day (glonassAlmanacPosition).
func (s *Store) addGlonassAlmanac(out map[string]AlmanacEntry, now time.Time) {
	alms, anchored := s.glonassAlmanacEntries(now)
	if !anchored {
		return // no day-number anchor yet; the almanac time base is unknown
	}
	ell := physconst.WGS84
	if p, ok := physconst.For(gnss.GLONASS); ok {
		ell = p.Datum
	}
	for _, a := range alms {
		name := fmt.Sprintf("R%02d", a.Alm.Slot)
		// surface the CnA ground-segment health flag (see the Operable
		// field doc — broadcast polarity inverted, Cn=1 operable) on every GLONASS
		// entry the almanac covers, observed ones included: Cn is ground-segment
		// truth about the slot regardless of local visibility.
		operable := a.Cn == 1
		freqCh := a.Alm.FreqCh // HnA-derived, validated per regression fix
		if ent, seen := out[name]; seen {
			// the observed entry keeps its precise ECEF/epoch, but its
			// always-present inclination/t0e metadata comes from the fresh
			// broadcast almanac instead of fabricated zeros. lambda_na remains
			// intentionally absent on observed entries.
			if ent.Observed {
				ent.InclinationRad = gloMeanInclination + a.Alm.DeltaI
				ent.T0e = int(a.Alm.Tlambda)
				ent.Operable = &operable
				ent.FreqCh = &freqCh
				out[name] = ent
			}
			continue // observed → its precise broadcast-ephemeris entry wins
		}
		pos, ok := glonassAlmanacPosition(a, now)
		if !ok {
			continue
		}
		gd := geo.ECEFToGeodetic(pos, ell)
		lambda, tLambda := a.Alm.Lambda, a.Alm.Tlambda
		out[name] = AlmanacEntry{
			Name:           name,
			GnssID:         int(gnss.GLONASS),
			Observed:       false,
			EcefXM:         pos.X,
			EcefYM:         pos.Y,
			EcefZM:         pos.Z,
			LatDeg:         geo.Deg(gd.Lat),
			LonDeg:         geo.Deg(gd.Lon),
			InclinationRad: gloMeanInclination + a.Alm.DeltaI,
			T0e:            int(a.Alm.Tlambda),
			T:              int(now.Unix()),
			EphSource:      0,
			PositionSource: "almanac",
			LambdaNA:       &lambda,
			TLambdaNA:      &tLambda,
			Operable:       &operable,
			FreqCh:         &freqCh,
		}
	}
}

// addKeplerAlmanac adds a coarse entry for every GPS, Galileo, QZSS and BeiDou satellite whose
// decoded almanac is valid but which no receiver currently observes.
func (s *Store) addKeplerAlmanac(out map[string]AlmanacEntry, now time.Time) {
	for _, a := range s.keplerAlmanacPositions(now) {
		if ent, seen := out[a.name]; seen && ent.Observed {
			continue // observed → its precise broadcast-ephemeris entry wins
		}
		ell := physconst.WGS84
		if p, ok := physconst.For(a.g); ok {
			ell = p.Datum
		}
		gd := geo.ECEFToGeodetic(a.pos, ell)
		out[a.name] = AlmanacEntry{
			Name:           a.name,
			GnssID:         int(a.g),
			Observed:       false,
			EcefXM:         a.pos.X,
			EcefYM:         a.pos.Y,
			EcefZM:         a.pos.Z,
			LatDeg:         geo.Deg(gd.Lat),
			LonDeg:         geo.Deg(gd.Lon),
			InclinationRad: a.inclination,
			T0e:            a.t0e,
			T:              int(now.Unix()),
			EphSource:      0,
			PositionSource: "almanac",
		}
	}
}

// sbasStaleAfter bounds how long an SBAS PRN may go unseen before it is dropped from the
// feed, mirroring rfStaleAfter: a live SBAS GEO broadcasts continuously (message
// type 1 every few seconds), so this is generous margin over normal operation while still
// catching a PRN whose station has gone dark or been decommissioned rather than serving
// its last-known health with an ever-growing last_seen_s forever. This is the FEED
// filter; the RAM entry itself is evicted later by ExpireStations.
const sbasStaleAfter = rfStaleAfter

// sbasType0Hold is how long one received MT0 ("do not use for safety
// applications") keeps the served health_code latched at 3. MT0 is a
// condition, not a message-by-message state: a system under test interleaves
// MT0 with its normal correction stream — since 2003 typically as "MT0/2", an
// MT2 body broadcast in the MT0 frame slot (EGNOS-SDD-OS §4.1.2 "EGNOS SIS
// Message Characteristics", the WARNING that follows Table 4; the SDD's own
// cross-reference style is "Refer to WARNING in section 4.1.2" — regression fix) — and a
// DO-229 receiver excludes the GEO on any MT0 sighting rather than re-admitting
// it one message later. Deriving health from the *last* message therefore read
// "OK" for almost every feed build on a test-mode GEO (the exact wrong answer
// this feed exists to report) and, sampled every 15 s under a 60 s debounce,
// made the critical sbas_health event structurally unconfirmable.
//
// 60 s is the DO-229-family MT0 exclusion interval as stated by the vendored
// QZSS-L1S §4.1.2.3: "When receiving MT 0, the receiver should delete all SLAS
// messages of the QZS in the past, and SLAS messages of the QZS for the
// subsequent 60 seconds must also not be used." RTCA DO-229 itself is paywalled
// and not vendored (reference/REFERENCES.md "RTCA-DO-229"); re-verify this
// constant against DO-229's own MT0 rule if that reference is ever acquired.
// In steady test mode MT0 recurs well inside 60 s, so the latch holds
// continuously; a single isolated MT0 ages out after its 60 s exclusion.
//
// regression fix (the reverse note): detect.SBASHealthCurrentWindow (60.0) mirrors this
// horizon as a duplicated literal — it is how the detector knows a served
// health_code is a current observation rather than a latch that decayed for lack
// of input, and it cannot import this constant (detect depends on state, not the
// reverse). Retuning the exclusion interval here without moving it there either
// classifies stale health as current, or holds the health machine while the
// latch is still live. Move both.
const sbasType0Hold = 60 * time.Second

// FeedSBAS builds the sbas augmentation-health feed as of now (docs/OUTPUT.md §1.5).
func (s *Store) FeedSBAS(now time.Time) map[string]SBASEntry {
	return s.buildSBAS(now, false)
}

// SBASDetect is the DETECTOR's view of the SBAS store : identical
// entries to FeedSBAS, but with the sbasStaleAfter filter off, so a PRN that
// has gone dark stays observable (with a climbing last_seen_s) until RAM
// eviction (ExpireStations, regression fix) instead of silently vanishing. The silence
// classifier must run over THIS view: classifying from the already-filtered
// FeedSBAS meant a dark GEO simply disappeared from the map, its sbas_health
// machine froze at the last confirmed state, and no event of any type fired —
// the one constellation whose silence is unambiguous (geostationary, ~1 Hz
// broadcast, no rise/set) was the one without a silence event.
func (s *Store) SBASDetect(now time.Time) map[string]SBASEntry {
	return s.buildSBAS(now, true)
}

// buildSBAS projects the per-PRN SBAS state to entries; includeStale keeps
// entries past sbasStaleAfter (the detector view) instead of dropping them
// (the served feed).
func (s *Store) buildSBAS(now time.Time, includeStale bool) map[string]SBASEntry {
	out := make(map[string]SBASEntry)
	s.sbasMu.Lock()
	defer s.sbasMu.Unlock()
	for prn, st := range s.sbas {
		if !includeStale && now.Sub(st.lastSeen) > sbasStaleAfter {
			continue
		}
		code := 1 // OK
		if st.haveType0 && now.Sub(st.lastType0) < sbasType0Hold {
			code = 3 // do-not-use, latched on MT0 recency
		}
		ent := SBASEntry{
			Provider:   st.provider,
			HealthCode: code,
			LastSeen:   st.lastSeen.Unix(),
			LastSeenS:  int(now.Sub(st.lastSeen).Seconds()),
			LastType:   st.lastType,
		}
		if st.haveType0 {
			t0 := st.lastType0.Unix()
			t0s := int(now.Sub(st.lastType0).Seconds())
			ent.LastType0, ent.LastType0S = &t0, &t0s
		}
		out[fmt.Sprintf("%d", prn)] = ent
	}
	return out
}

// gloBnMalfunctionBit is the GLONASS Bn health word's MSB (bit 2 of the 3-bit
// field): 1 = malfunctioning, 0 = operable (GLO-ICD-5.1). The two
// low-order bits carry other status, not overall SV health.
const gloBnMalfunctionBit = 0x4

// gloLnShift/gloLnMalfunctionBit : the GLONASS health_subcode is OUR
// packed encoding Bn | ℓn<<3 — the raw 3-bit Bn word in the low bits plus the
// GLONASS-M ℓn fast malfunction flag (GLO-ICD-5.1 §4.4; ≤10 s latency vs Bn's
// ≤1 min, §5.3 note) one bit above it, so the served subcode preserves both
// flags and a Bn-vs-ℓn disagreement window is visible to consumers (the
// health_subcode row of docs/OUTPUT.md §1.1's svs field table — NOT
// §2.2, which is the frozen-enums table and has no health_subcode row).
// Either malfunction bit gates usability: ICD Table 5.1
// defines operability over Bn(ℓn) jointly.
const (
	gloLnShift          = 3
	gloLnMalfunctionBit = 1 << gloLnShift
)

// GPS subframe-1 health-word structure (IS-GPS-200N §20.3.3.3.1.4): the MSB is
// the LNAV-data health summary; the 5 LSBs are the signal-component code of
// Table 20-VIII. Two component codes are singled out by §6.4.6.3 as NOT merely
// "marginal" for the C/A signal: 00010 (all signals dead) and 11100 (SV
// temporarily out — "do not use this SV during current pass").
const (
	gpsHealthNavDataBad = 0x20 // MSB set: "some or all LNAV data are bad"
	gpsHealthCompMask   = 0x1F // 5-bit signal-component code (Table 20-VIII)
	gpsCompAllDead      = 0x02 // Table 20-VIII 00010: all signals dead
	gpsCompTempOut      = 0x1C // Table 20-VIII 11100: SV is temporarily out
)

// QZSS subframe-1 health-word structure — deliberately DIFFERENT from GPS
// (QZSS-PNT-006 §4.1.2.3(4), Tables 4.1.2-5-1/-2): the MSB is the health of the
// transmitted L1 signal (L1C/A or L1C/B); the 5 LSBs are per-signal bits
// L1C/A · L2C · L5 · L1C · L1C/B (MSB→LSB). Because L1C/A and L1C/B are
// exclusively transmitted, the UNTRANSMITTED one's bit is 1 in normal
// operation — a QZSS SV broadcasting health 000001 is healthy, not faulty.
const (
	qzssHealthL1   = 0x20 // MSB: transmitted-L1-signal (L1C/A or L1C/B) health
	qzssHealthL1CA = 0x10
	qzssHealthL2C  = 0x08
	qzssHealthL5   = 0x04
	qzssHealthL1C  = 0x02
	qzssHealthL1CB = 0x01
)

// healthFor maps a constellation's raw broadcast health bits to the frozen
// health_code / health_issue_level enums (docs/OUTPUT.md §2.2): health_code 0
// unknown · 1 OK · 2 not-ok · 3 do-not-use; issue level 0 none · 1 warning · 2
// error. The bit semantics differ per constellation AND per signal
// (docs/CONSTELLATIONS.md §2); sig is the entry's u-blox sigId (0 = the
// constellation's primary civil signal).
func healthFor(g gnss.GNSSID, sig, raw int) (code, level int) {
	switch g {
	case gnss.Galileo:
		// SHS (Signal Health Status), 2 bits — GAL-OS-SIS-ICD-2.2 Table 84:
		// 0 = Signal OK, 1 = Signal out of service, 2 = Signal in Extended
		// Operations Mode (EOM), 3 = Signal Component currently in Test.
		// SHS=2 was REDEFINED by Issue 2, Revision 1 (Issue 2.1,
		// October 2023) — its change history reads "EOM introduced in section
		// 5.1.9.3 and Table 84 updated with new interpretation for SHS=2
		// status" — and is carried unchanged in the vendored Issue 2.2
		// (November 2025), whose own change entry is errata/typos/formatting
		// plus the E5a-QP signal. (this comment previously credited
		// the redefinition to 2.2 itself; the mapping below is unaffected, only
		// the provenance.) The pre-redefinition gloss was "will be out of
		// service", and mapping from that memory would mark every EOM
		// satellite (a usable, published operational mode) dead on the map. Do
		// NOT promote SHS=2 to do-not-use. SHS=3, however, is Unhealthy in the
		// GAL-OS-SDD-1.3 Table 6 decision table and therefore maps to do-not-use.
		// feedSV applies the fuller SHS+DVS+SISA+dummy decision; this helper keeps
		// the raw-SHS mapping correct for tests and non-composite callers.
		switch raw {
		case 0:
			return 1, 0
		case 1:
			return 3, 2
		case 2:
			return 2, 1
		case 3:
			return 3, 2
		default:
			return 2, 2
		}
	case gnss.BeiDou:
		// D1 SatH1 / B-CNAV2 HS. HS=1 is BDS-SIS-B2a-1.0 Table
		// 7-22 — "The satellite is unhealthy or in the test / The satellite
		// does not provide services" — the same do-not-use semantic as GPS's
		// nav-data-bad word and Galileo's SHS=1 ("out of service"), both mapped
		// to 3 above/below; leaving BeiDou at 2 rendered the single most
		// operationally important BDS health state as merely "not-ok" on the
		// map. SatH1 shares the raw==1 arm: it is 1 bit ("0 means broadcasting
		// satellite is good and 1 means not", BDS-SIS-B1I-3.0 §5.2.4.6 —
		// no explicit "shall not be used" phrasing, but treating a B1I
		// "not good" satellite as do-not-use matches BDS operational practice
		// and keeps the two message families' shared st.health unambiguous).
		// HS=2/3 are Table 7-22 "Reserved": undefined ≠ known-dead, so they
		// stay at not-ok rather than being promoted.
		switch raw {
		case 0:
			return 1, 0
		case 1:
			return 3, 2
		default:
			return 2, 2
		}
	case gnss.GLONASS:
		// raw's low 3 bits are the RAW Bn field (r.Bits(5,3)), not just its
		// MSB -- the two low-order bits carry other GLO-ICD-5.1 flags, not
		// overall SV health. Only bit 2 (value 4, the MSB) is the malfunction
		// indicator, so mask to it before the zero test: without the mask, a
		// benign low bit alone (raw 1 or 2) would flag a healthy SV as not-ok and
		// fire a spurious health_change/critical event. bit 3 is the
		// packed GLONASS-M ℓn fast flag (see gloLnMalfunctionBit) — ICD Table 5.1
		// defines operability over Bn(ℓn) jointly, so EITHER malfunction bit set
		// is not-ok.
		if raw&(gloBnMalfunctionBit|gloLnMalfunctionBit) == 0 {
			return 1, 0
		}
		return 2, 2
	case gnss.GPS:
		if sig != 0 {
			// L2C/L5 per-signal entry: raw is the tracked carrier's own 1-bit CNAV
			// health (extracted by cnavCarrierHealth from MT10's 3-bit L1/L2/L5
			// field). IS-GPS-200N §30.3.3.1.1.2: 1 = "all codes and data on this
			// carrier are bad or unavailable" — do-not-use for this entry's signal.
			if raw == 0 {
				return 1, 0
			}
			return 3, 2
		}
		// the subframe-1 word is MSB + component code, not an opaque
		// number. The previous "any nonzero → not-ok/error" conflated the two and
		// fired a critical health_change for e.g. an L2-only component issue on an
		// SV whose L1 C/A (the signal this entry tracks) is fine.
		switch {
		case raw == 0:
			return 1, 0 // "all LNAV data are OK" + "all signals OK"
		case raw&gpsHealthNavDataBad != 0:
			// The LNAV data summary says the CEI data this daemon decodes and
			// serves is bad; IS-GPS-200N §6.4.6.1 item 4 — such signals "should be
			// ignored". (0x3F, the old special case, is subsumed here.)
			return 3, 2
		case raw&gpsHealthCompMask == gpsCompAllDead, raw&gpsHealthCompMask == gpsCompTempOut:
			return 3, 2 // all signals dead / SV temporarily out (§6.4.6.3 carve-outs)
		default:
			// IS-GPS-200N §6.4.6.3: MSB 0 with any other nonzero component code is
			// the ICD's own "marginal" — the C/A signal "may be ignored", not
			// must-not-use. Not-ok at WARNING level, so the detector no longer
			// manufactures criticals for routine component codes.
			return 2, 1
		}
	case gnss.QZSS:
		if sig != 0 {
			// Same CNAV per-carrier bit as GPS (QZSS-PNT-006 §4.3.2 mirrors
			// IS-GPS-200N's MT10 health field).
			if raw == 0 {
				return 1, 0
			}
			return 3, 2
		}
		// QZSS-PNT-006 §4.1.2.3(4): see the qzssHealth* constants — this word is
		// NOT GPS-shaped. In particular the exclusive L1C/A / L1C/B pair means
		// exactly one of those two bits is 1 in NORMAL operation, so the previous
		// GPS-style "nonzero → not-ok/critical" misclassified every healthy QZSS
		// SV that broadcast the designed 000001/010000 pattern.
		switch {
		case raw&qzssHealthL1 != 0:
			// The transmitted L1 signal (what this sig-0 entry tracks) is
			// unhealthy: do-not-use.
			return 3, 2
		case raw&(qzssHealthL2C|qzssHealthL5|qzssHealthL1C) != 0:
			return 2, 1 // another PNT signal is flagged; tracked L1 is fine — marginal
		case raw&(qzssHealthL1CA|qzssHealthL1CB) == qzssHealthL1CA|qzssHealthL1CB:
			// Both of the exclusively-transmitted pair flagged while the L1
			// summary reads healthy: inconsistent broadcast — surface as marginal.
			return 2, 1
		default:
			// regression fix — what the spec actually designs, and what we do with the
			// rest. QZSS-PNT-006 Table 5.4.1-2 states the pair is exclusive AND
			// that the UNTRANSMITTED member's health bit is pinned high: L1C/A
			// Health is "Fixed to '1' when the L1C/B signal is transmitted",
			// L1C/B Health is "Fixed to '1' when the L1C/A signal is
			// transmitted". So with everything else clear there are exactly TWO
			// designed normal-operation words — 000001 (L1C/A transmitted,
			// L1C/B's bit pinned) and 010000 (the mirror). All-zeros is
			// therefore off-nominal, not "designed": a conforming SV cannot
			// broadcast it, because one of the pair is always pinned to 1.
			//
			// We nonetheless fail OPEN on it (healthy), deliberately: no signal
			// is *indicated* unhealthy in an all-zero word, so escalating it
			// would manufacture a health_change out of a receiver/decoder
			// artifact rather than a broadcast fault. Adding the symmetric
			// inconsistent arm (raw&(L1CA|L1CB)==0 → marginal, mirroring the
			// both-set case above) is a defensible future change; it is a
			// behavior change and was judged out of scope for a comment-level
			// finding — see regression fix before re-litigating.
			return 1, 0
		}
	default:
		// NavIC — UNREACHABLE placeholder : the decoder is a tracked
		// stub (regression fix, gnss/frame/navic.go), nothing ever creates a NavIC
		// svState, and this GPS-flavored opaque mapping was never ICD-derived.
		// The IRNSS SPS ICD does NOT define a 6-bit health word: NavIC health
		// is two ONE-BIT flags — "L5 flag" and "S flag", 1 = "Some or all
		// navigation data on [that] SPS signal are bad" (NAVIC-SPS-L5S
		// §6.2.1.6 Table 24). When the decoder lands, replace this arm with a
		// per-signal Table 24 mapping (the CNAV per-carrier arms above are the
		// shape to follow); do not let this placeholder go live as-is.
		if raw == 0 {
			return 1, 0
		}
		if raw == 0x3F {
			return 3, 2
		}
		return 2, 2
	}
}

// sisaFor decodes a stored accuracy index to metres via the constellation's table.
func sisaFor(kind uint8, idx int) (float64, bool) {
	switch kind {
	case accURA:
		return accuracy.URAMeters(idx)
	case accSISA:
		return accuracy.GalileoSISA(idx)
	case accURAED:
		return accuracy.URAEDMeters(idx) // CNAV signed URA_ED
	default:
		// accSISAIRaw lands here BY DESIGN : the B2a ICD v1.0 defers
		// the SISAI index→metres tables to "a future update", so there is
		// nothing lawful to convert with — the raw packed index is served via
		// acc_index and sisa_valid stays false. Do not add a table here
		// without a published ICD revision to cite.
		return 0, false
	}
}

// weekFor returns the full (rollover-disambiguated) week number for the SV's time
// system at now: GPS week for GPS/Galileo/QZSS (the regression fix serving convention —
// see timeSysFor), BDT week (GPS week − 1356) for BeiDou. GLONASS has no week
// number. reduced via gnsstime's single epoch table, so the regression fix
// guarantee — the BDT week and towFor's BDT tow derive from the SAME shifted
// seconds, never disagreeing across the 14 s window each week where GPS tow ∈
// [0, 14) — now holds structurally: both go through SystemSeconds(SysBeiDou)
// and the one audited epoch constant, instead of two hand-kept literals.
func weekFor(g gnss.GNSSID, now time.Time) (int, bool) {
	if g == gnss.GLONASS {
		return 0, false
	}
	return gnsstime.WeekAt(timeSysFor(g), float64(now.Unix()), float64(gpsUTCOffset))
}

// fullName renders a human label like "GPS-5" or "QZSS-3", with a signal suffix for
// non-primary signals (docs/OUTPUT.md §1.1).
func fullName(g gnss.GNSSID, svid, sig int) string {
	var name string
	switch g {
	case gnss.GPS:
		name = "GPS"
	case gnss.Galileo:
		name = "Galileo"
	case gnss.BeiDou:
		name = "BeiDou"
	case gnss.QZSS:
		name = "QZSS"
	case gnss.NavIC:
		name = "NavIC"
	case gnss.GLONASS:
		name = "GLONASS"
	case gnss.SBAS:
		name = "SBAS"
	default:
		name = "SV"
	}
	if sig != 0 {
		return fmt.Sprintf("%s-%d (sig %d)", name, svid, sig)
	}
	return fmt.Sprintf("%s-%d", name, svid)
}
