// Package state holds the live per-SV navigation state: the ephemeris store
// (current + previous set per SV), the assembled clock model, health/accuracy, the
// propagated ECEF position, and the derived integrity signals orbit-disco and
// time-disco (docs/DESIGN.md §1 stage 3, docs/INTEGRITY.md §3). It is the
// "propagate + integrity" stage — the part that is really ours.
//
// The store is sharded and each shard is mutex-guarded, so ingest goroutines
// update state concurrently and the serve/propagate side reads it race-free (the
// C1–C11 discipline: no unlocked shared map).
package state

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/clock"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/gnss/glonass"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/gnss/kepler"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/metrics"
)

var gnssIDLabels = [...]string{"0", "1", "2", "3", "4", "5", "6", "7"}

type decodeKind uint8

const (
	kindCNAV decodeKind = iota
	kindSBAS
	kindLNAV
	kindINAV
	kindFNAV
	kindD1
	kindBCNAV2
	kindGLO
	kindHAS
	kindBCNAV1
	kindL1S
)

var decodeKindLabels = [...]struct{ name, alert string }{
	{"cnav", "cnav_alert"}, {"sbas", "sbas_alert"}, {"lnav", "lnav_alert"}, {"inav", "inav_alert"},
	{"fnav", "fnav_alert"}, {"d1", "d1_alert"}, {"bcnav2", "bcnav2_alert"}, {"glo", "glo_alert"},
	{"has", "has_alert"}, {"bcnav1", "bcnav1_alert"}, {"l1s", "l1s_alert"},
}

func gnssIDLabel(id gnss.GNSSID) string {
	if int(id) < len(gnssIDLabels) {
		return gnssIDLabels[id]
	}
	return fmt.Sprint(int(id))
}

func (s *Store) countDecodeFailure(f *ingest.RawFrame, kind decodeKind, err error) {
	if errors.Is(err, frame.ErrBadCRC) || errors.Is(err, frame.ErrBadPreamble) ||
		errors.Is(err, frame.ErrBadTLMPreamble) || errors.Is(err, frame.ErrBadBCH) ||
		errors.Is(err, frame.ErrGLONASSHamming) || errors.Is(err, frame.ErrParity) {
		if !s.projection {
			metrics.NavCRCFailTotal.WithLabelValues(gnssIDLabel(f.GnssID), fmt.Sprint(f.SigID), f.Source).Inc()
		}
		return
	}
	// A Galileo I/NAV alert page (Page Type 1) is a deliberate, CRC'd
	// transmission mode whose content the ICD reserves (GAL-OS-SIS-ICD-2.2
	// §4.3.2 Table 39) — regression fix rightly refuses to decode it as a nav word, but
	// lumping it into the generic decode-error bucket collapsed "the
	// constellation is transmitting its attention-worthy page type" into "my
	// input is garbage". Its own label makes an alert-mode SV visible as a
	// metric signature (an inav_alert uptick with a quiet inav/CRC counter)
	// instead of anonymous bit-rot. The state layer also records its live window
	// and event, but the ICD reserves the payload, so no health is invented here.
	if errors.Is(err, frame.ErrGalileoAlertPage) {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), decodeKindLabels[kind].alert).Inc()
		}
		return
	}
	if !s.projection {
		metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), decodeKindLabels[kind].name).Inc()
	}
}

// staleReplay reports whether f is too old, by forensic reception time, to
// replace the data set received at appliedRecv — and counts it under the
// stale_replay decode-error label when it is. Data-set replacement is ordered
// by reception time, not arrival order: a reconnecting station drains up to
// recvReplayHorizon of spool through the same decode channel other stations
// stream live on, and every changeover test is an inequality, so an older set
// delivered later would otherwise be applied as "new", regress the served
// ephemeris, difference the discos with the sides reversed, and flap them for
// the length of the drain. A frame received more than ingest.RecvTimestampSlack
// (the live clock-skew tolerance between feeders) before the applied set is a
// replay of history, never a newer broadcast; within the slack two live
// stations' stamps are not ordered and the existing freshest-wins rule stands.
// The caller still folds the per-broadcast scalars (health, alert, flags) and
// liveness from the frame; only the set replacement is skipped. The historian
// keeps the raw frame regardless (it dedups by sequence), so nothing forensic
// is lost. A zero appliedRecv (no set yet) never blocks.
func (s *Store) staleReplay(f *ingest.RawFrame, appliedRecv time.Time) bool {
	if appliedRecv.IsZero() || appliedRecv.Sub(f.Recv) <= ingest.RecvTimestampSlack {
		return false
	}
	if !s.projection {
		metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "stale_replay").Inc()
	}
	return true
}

// gpsEpochUnix is 1980-01-06T00:00:00Z. every production epoch FOLD
// (wall-clock → GPS/BDT week/TOW) now routes through gnsstime's single
// epochGPSSeconds table; this local constant remains only for the tests'
// independent re-derivations and weekSeconds for plain interval arithmetic
// (leap-arm boundaries, RAWX epoch flattening) — never re-introduce a local
// `gps − 14`/`− 1356·week`-style epoch reduction here.
const (
	gpsEpochUnix  = 315964800
	weekSeconds   = 604800
	discoTrustAge = 4 * time.Hour // ephemerides older than this aren't trusted for disco

	// glonassFrameWindow bounds how far apart strings 1/2/3's reception times may be
	// and still be treated as one coherent frame, and how
	// far an odd almanac string may trail its even mate. GLO-ICD-5.1 §4.3.1: each
	// string lasts 2 s, a frame is 15 strings / 30 s, and one satellite's almanac
	// occupies two adjacent strings — so real spacing is ~2 s per string (~4 s for
	// strings 1–3) and the next same-numbered string is 30 s away. 8 s is generous
	// margin over normal jitter while comfortably rejecting a stale string left
	// over from a previous frame.
	glonassFrameWindow = 8 * time.Second

	// propagateMaxEphAge (regression fix, the documented regression fix remainder; margin
	// re-derived by regression fix) caps how long past its wall-clock apply time
	// (svState.ephAt) a Kepler-family ephemeris may keep being propagated into
	// served positions. The propagation age tk is derived from gnsstime.EphAge,
	// which wraps to ±half-week (302400 s = 84 h): past ~3.5 days every derived
	// signal self-defeats simultaneously — the propagated position is thousands
	// of km wrong but finite (so posAt keeps advancing and posStaleBound never
	// fires), eph_age_m wraps back toward zero, and the eph_aged detector
	// consumes that wrapped near-zero value — silent wrong output stamped
	// fresh. Reachable via the regression fix window: RAWX observables keep an SV
	// lastSeen-fresh for days while its nav decode is dead.
	//
	// regression fix — the margin arithmetic: the gate measures now − ephAt, but the
	// quantity the wrap cares about is the true SOW age, (now − ephAt) +
	// offsetAtApply, where offsetAtApply is the set's SOW age at its FIRST
	// decode. Normal ops broadcast toe ~2 h ahead (offset ≈ −2 h, margin
	// grows). Extended ops (IS-GPS-200N Table 20-XII: 26 h curve fit, 24 h
	// transmission interval; Table 20-XIII's matching row places toc/toe 13 h
	// after first valid transmission) can hand a
	// collector whose first decode lands late in the window an offset up to
	// ≈ +11 h nominal — the old 72 h cap left ≤ ~1 h of real slack there, and
	// the CS-outage regime (an SV rebroadcasting one set past its window —
	// precisely this monitor's target anomaly) could push it negative.
	// 71 h = 84 h − 13 h budgets a full 13 h of at-apply SOW age: the +11 h
	// nominal worst case plus 2 h of off-nominal rebroadcast slack. Beyond
	// +13 h at-apply offset (deep off-nominal) the guarantee degrades; the
	// regression fix fit-interval-aware ceiling remains the tracked refinement, and
	// forensic-stamp gate bounds the replay vector independently.
	//
	// Routine hours-past-fit extrapolation (surfaced via eph_age_m/eph_aged)
	// is untouched by design. Past the cap, Propagate skips the SV, posAt
	// stops advancing, and posStaleBound expires the served position
	// naturally (position_unknown then fires). The GLONASS twin of this cap
	// is gloPropagateMaxEphAge.
	propagateMaxEphAge = 71 * time.Hour

	// gloPropagateMaxEphAge (regression fix, the GLONASS twin of propagateMaxEphAge) caps
	// how old a GLONASS immediate ephemeris may be and still be propagated into
	// served positions. Since the regression fix the serving gate keys this cap on the
	// broadcast-CONTENT age (now − svState.gloTbAt, the forensic instant the tb
	// value last changed — regression fix) rather than the apply time gloEphAt it
	// originally gated; the tb gate subsumes the apply-time gate because
	// gloEphAt ≥ gloTbAt always. GLONASS is
	// categorically sharper than the Kepler family here: the broadcast state
	// vector is referred to the MIDDLE of its tb interval and updated every
	// 30/45/60 min (GLO-ICD-5.1 §4.4, Table 4.3), the simplified J₂+constant-
	// luni-solar model is characterized by the ICD only over that ±15-min span,
	// and the RK4's error COMPOUNDS with distance instead of staying a closed-form
	// conic. Worse, the propagation interval tk comes from gnsstime.EphAgeDay,
	// which wraps at ±half a DAY (GLONASS has no week/TOW): past +12 h the served
	// eph_age_m flips negative (un-firing eph_aged on a worsening SV) and the RK4
	// integrates the frozen state ~12 h BACKWARD — a position on the wrong side of
	// the orbit, stamped fresh. 60 min = the maximum broadcast tb update interval
	// (Table 4.3): for the 30/45-min cadence classes that leaves a missed
	// changeover of margin; a healthy 60-min-cadence SV grazes the strict > cap
	// by only reassembly-latency seconds, and posStaleBound carries the served
	// position across such a boundary tick (regression fix verification note). Far
	// below the 12 h wrap horizon, and deliberately NOT the 4 h discoTrustAge
	// (that gate bounds disco comparisons, not position validity). Past the cap,
	// Propagate skips the SV (posAt stops advancing, posStaleBound retires the
	// served position, position_unknown fires) while the entry keeps serving
	// health/metadata, and feedSV switches eph_age_m to the un-wrappable
	// wall-clock age so eph_aged latches and stays latched.
	gloPropagateMaxEphAge = 60 * time.Minute

	// gloServeMaxTk / gloServeMinTk (regression fix validation follow-up):
	// bounds on the BROADCAST-TIME propagation interval tk = EphAgeDay(gloTOD,
	// tb) a served GLONASS position may use. The frozen-tb door this window was
	// built for (a satellite/CS failure transmitting valid-Hamming strings with
	// a frozen tb, keeping gloEphAt seconds-fresh forever) is now closed
	// directly by the gloTbAt content-age gate; the window's
	// remaining role is the FIRST-APPLY mis-epoch case — a first-seen set whose
	// bogus tb sits far from the wall TOD mints a fresh gloTbAt, and only tk
	// can see it (regression fix keying note). Legitimate tk while serving is tightly
	// bounded: at
	// apply, tb is the MIDDLE of an interval no longer than 60 min (GLO-ICD-5.1
	// §4.4, Table 4.3), so |tk| ≤ 30 min at apply, and the wall cap adds at
	// most 60 min forward — tk ∈ [−30, +90] min. Gate at [−45, +90] (15 min
	// margin on the negative side): no legitimate current set can leave the
	// window, a frozen-tb set leaves it about an hour into the failure, and a
	// wrap alias (tk rewrapped negative past +12 h) is far outside it.
	gloServeMaxTk = 90 * time.Minute
	gloServeMinTk = -45 * time.Minute

	// posStaleBound is how old a stored propagation epoch (svState.posAt)
	// may be before the feed omits the position/tow/wn entirely rather than serve a
	// solution frozen at a repeatedly-failing propagate tick. Generous over any
	// sane [state].propagate_interval (default 1s) while still catching "this SV's
	// propagation has been silently failing for a couple of minutes" (each failure
	// leaves havePos/pos untouched, so without this bound a stale-but-finite
	// position would otherwise be served forever with an ever-fresher-looking tow).
	posStaleBound = 120 * time.Second

	// osnmaLiveWindow is how recently a Galileo SV's 40-bit OSNMA
	// field must have been nonzero for the served osnma flag to read true. The
	// OSNMA stream is framed per 30 s I/NAV subframe (15 pages × 40 bits =
	// one 120-bit HKROOT + one 480-bit MACK message, GAL-OSNMA-SIS-ICD §2), and
	// a satellite that stops distributing transmits all-zeros in every page —
	// so two full subframes of zeros (60 s) is a deliberate off, while an
	// occasional all-zero page inside a live stream (zero-padding regions of a
	// DSM/MACK block) is absorbed rather than flapping the flag. The detector's
	// debounce then confirms the transition on top of this.
	osnmaLiveWindow = 60 * time.Second
	// Alert pages are a live transmission mode, not a sticky satellite health
	// bit. Keep their explicit flag for two I/NAV subframes; the last-seen age
	// remains available after that while the SV state itself is retained.
	galileoPageLiveWindow = 60 * time.Second
)

// gpsUTCOffset is the current GPS−UTC (ΔtLS), the leap-second count applied to
// every wall-clock→GPS/BDT time-of-week conversion (gpsTOW, towFor, weekFor)
// and served as the global feed's leap_seconds. the design mandates
// "transcribe, don't invent." The BeiDou B-CNAV2 path decodes a satellite's
// BDT-UTC parameters and cross-checks their leap count against this value, but
// does not promote any one SV's broadcast into a process-wide setting. A real
// leap event would otherwise shift every conversion by 1s (~3.9 km) until a
// rebuild; SetLeapSeconds lets [state].leap_seconds override the default. It
// must be called during startup config wiring, before any ingest/propagate
// goroutines start (this is a plain package var, not synchronized for
// concurrent use).
var gpsUTCOffset int64 = 18

// SetLeapSeconds overrides gpsUTCOffset. n <= 0 is a no-op (keeps the
// compiled-in default); config.go's Validate bounds any nonzero override to the
// ICD-plausible 10..30s range before this is ever called.
func SetLeapSeconds(n int) {
	if n > 0 {
		gpsUTCOffset = int64(n)
	}
}

// Key identifies a satellite×signal, the feed's name@sigid space.
type Key struct {
	G   gnss.GNSSID
	Sv  int
	Sig int
}

// Name renders the RINEX-letter SV name with signal, e.g. "G05@0", "J03@0".
func (k Key) Name() string {
	return fmt.Sprintf("%c%02d@%d", k.G.Letter(), k.Sv, k.Sig)
}

// productReceipt keeps collector arrival and original feeder reception separate.
type productReceipt struct{ local, feeder time.Time }

type svState struct {
	order    navOrder
	key      Key
	lastSeen time.Time
	// seenBy is the per-source recency of structurally-decoded nav frames for
	// this satellite×signal : the corroboration input behind the served
	// conf count (INTEGRITY §6 — "number of independent authenticated chains
	// corroborating"). Before this, live state was one merged freshest-wins
	// blob, so every integrity event was the testimony of whichever receiver
	// wrote last, presented with the same authority a fleet-corroborated event
	// would have — and the single-source status was invisible. Keyed by ingest
	// source / observer id; bounded by fleet size; pruned at feed build. The §6
	// A same-SV/IOD broadcast-agreement comparison between receivers would also
	// need per-source element hashes; this map intentionally does not retain
	// them. conf therefore means "recently witnessed by N sources," not "N
	// sources supplied identical bits."
	seenBy map[string]time.Time

	// LNAV subframe assembly buffers (GPS/QZSS).
	sf1, sf2, sf3 *frame.GPSSubframe
	// GPS/QZSS L2C/L5 CNAV message assembly buffers, keyed like BeiDou
	// B-CNAV2's bc10/bc11/bcClk: gcClk is the last clock-bearing MT30–37.
	gc10, gc11, gcClk *frame.GPSCNAV
	gc30              *frame.GPSCNAV // last SV-specific TGD/ISC set; MT31–37 carry no replacement
	// Galileo I/NAV word assembly buffers, indexed by word type 1–5 (word 5 carries
	// BGD/health, not part of the ephemeris set; index 0 unused).
	galW [6]*frame.GalileoINAV
	// Galileo E5a F/NAV page assembly buffers, indexed by page type 1–4 (index 0 unused).
	// Kept separate from galW because F/NAV is a distinct signal (E5a, u-blox sigId 3/4) with
	// its own svState entry, mirroring BeiDou B-CNAV2 (sigId 8) rather than overwriting the
	// E1-B I/NAV set. regression fix; see applyGalileoFNAV (lightly tested on real hardware 2026-07-12).
	fnav [5]*frame.GalileoFNAV
	// BeiDou D1 subframe assembly buffers.
	bd1, bd2, bd3 *frame.BeiDouSubframe
	// BeiDou B2a B-CNAV2 message assembly buffers. bcClk is the last clock-bearing
	// MT30/34; the MT30-only group-delay pair rides st.bcTGD/haveBcTGD,
	// so no separate MT30 buffer is kept (regression fix removed the write-only bc30).
	bc10, bc11, bcClk *frame.BeiDouBCNAV2
	// Measured-iono tracks per ingest source (dual-frequency observables).
	ionoBySource map[string]*ionoTrack
	// GLONASS immediate-data string buffers + Cartesian ephemeris (RK4, not
	// kepler). Strings 1/2/3 carry x/y/z of one PZ-90 state valid only within one
	// ~30 s frame, string 4 its clock, and unlike GPS/Galileo/BeiDou they carry
	// no per-changeover tag, so reception adjacency is the only coherence guard
	// — assembly is gated on the strings having arrived within one frame window
	// of each other. The buffers are keyed per RELAY (receiver source, session,
	// signal), exactly as gloAlmPending is: the window compares feeder stamps,
	// and only one relay's stamps are mutually comparable. With one slot per SV
	// shared by every station hearing it, two feeders whose clocks differed by
	// 20–34 s could leave station A's new-frame string 1 beside station B's
	// old-frame strings 2/3 inside the 8 s window and assemble a chimera (X
	// from the new set, Y/Z and tb from the old) that replaced the served set
	// as a same-tb reassembly, and the genuine set two seconds later then
	// differenced against it as a multi-thousand-km orbit-disco; a station
	// draining a days-old spool likewise flip-flopped the shared slots and
	// blocked live assembly for the SV. The per-SV outputs below (gloEph,
	// gloTbAt, discos) stay shared and freshest-wins.
	gloFrames  map[gloAlmRelay]*gloFrameBuf
	gloEph     glonass.Ephemeris
	gloFreqID  int
	haveGloEph bool
	// gloBn/gloLn are GLONASS's two broadcast per-SV malfunction flags, tracked
	// separately because they ride different strings (Bn: string 2; ℓn: strings
	// 3/5/7/9/11/13/15 — regression fix) and either arriving must rebuild the packed
	// st.health = Bn | ℓn<<gloLnShift that healthFor consumes. ℓn is the ICD's
	// deliberate low-latency flag (≤10 s vs Bn's ≤1 min, GLO-ICD-5.1 §5.3 note);
	// gating health on Bn alone conceded that latency and lost the Bn-vs-ℓn
	// disagreement signal entirely.
	gloBn, gloLn int
	// gloEphAt is the wall-clock apply time of the current GLONASS ephemeris,
	// the analog of ephAt: the GLONASS disco staleness gate uses it.
	gloEphAt time.Time
	// gloTbAt is the FORENSIC reception instant (f.Recv, regression fix) the
	// broadcast tb VALUE last changed. Unlike gloEphAt it is NOT re-stamped by
	// same-tb reassemblies, so it measures broadcast-CONTENT staleness where
	// gloEphAt measures reception staleness. A healthy SV updates tb every
	// 30/45/60 min (GLO-ICD-5.1 §4.4, Table 4.3), so now−gloTbAt ≤ 60 min in
	// normal live ops (f.Recv ≈ collector time when reception is live); a
	// frozen-tb fault (DEFENSE-PNT's stale-broadcast class) grows it without
	// bound. The serving gate keys on it — subsuming the regression fix reception-wall
	// gate, since gloEphAt ≥ gloTbAt always — and past the cap feedSV serves
	// now−gloTbAt as eph_age_m: monotone in every regime (frozen-tb live,
	// frozen-tb-then-dark, plain reception loss, spool drain), no day-wrap, no
	// step-down. The previous wall-switch + 720-clamp pair was day-PERIODIC: at
	// +24 h a frozen tb's day-wrapped tk re-entered the legitimate window,
	// re-serving day-old positions as fresh for ~2¼ h every day while eph_aged
	// false-recovered. The forensic stamp closes the drain seam: a
	// replayed ≥24 h frozen-tb episode re-creating an expired SV entry used to
	// get a collector-time gloTbAt ≈ drain start, and — with gloEphRecvAt
	// marching to ≈now as the drain reached recent frames — served day-old
	// positions for up to 60 min until the latch armed.
	gloTbAt time.Time
	// gloEphRecvAt is the forensic reception stamp (f.Recv) of the
	// current GLONASS set — the replay-aware twin of ephRecvAt: a spool drain
	// applies days-old sets with gloTbAt/gloEphAt ≈ now, and a replayed tb
	// whose time-of-day happens to land inside the tk window (~9 % of a day's
	// sets) would otherwise serve a days-old state vector as fresh.
	gloEphRecvAt time.Time
	// GLONASS time-disco is deferred : the tb changeover is detected at the string-3
	// (clockless) assembly, but the incoming clock (τn/γn) rides string 4, which completes
	// the same-tb set ~2 s later. At the changeover we retain the OUTGOING clock and the
	// awaited tb, then complete the time-disco when string 4 supplies the new clock.
	discoPendClk                           bool
	discoPendTb                            float64
	discoOldTau, discoOldGamma, discoOldTb float64
	// gloAlmPending buffers the first string of an almanac pair (6/8/10/12/14),
	// awaiting its second (7/9/11/13/15) from the same transmitting satellite —
	// keyed per RELAY (receiver source, session, signal), not one slot per SV.
	// regression fix pairs an odd string only with an even string from the same relay
	// (a foreign relay's feeder stamps cannot establish broadcast adjacency), and
	// this SV state is shared by every station hearing the SV and by L1OF+L2OF of
	// one dual-band receiver (regression fix keys GLONASS at Sig:0). With a single slot the
	// natural interleaving A6,B6,A7,B7 let B6 overwrite A6, A7 mismatch and clear
	// the slot, and B7 find nothing — the almanac never paired on any multi-station
	// deployment (the astra-6 verification pass reproduced exactly that). Each
	// relay now pairs its own halves; a relay's odd string never disturbs another
	// relay's buffered even string. Bounded by gloAlmPendingMax/gloAlmPendingStale.
	gloAlmPending map[gloAlmRelay]gloAlmPendingPair
	// galAlmLast is each relay's most recent Galileo almanac word (I/NAV word
	// types 7–10). A satellite's almanac spans two consecutive almanac words, so
	// each new word is joined only with its own relay's previous one
	// (applyGalileoINAV). Bounded by gloAlmPendingMax/gloAlmPendingStale.
	galAlmLast map[gloAlmRelay]galAlmWord
	// bdsAmEpID is the expanded-almanac identification this BeiDou satellite
	// last broadcast on a D1 basic almanac page under bdsAmEpIDRef; it decides
	// whether its expanded pages carry almanacs.
	bdsAmEpID int
	// bdsAmEpIDRef is the exact page-8 almanac-set reference under which
	// bdsAmEpID was observed. Expanded pages are accepted only while that set
	// is still current, avoiding an arbitrary wall-clock freshness window.
	bdsAmEpIDRef time.Time
	// gloFrameBaseSlot is the subject slot of the current frame's first almanac pair
	// (strings 6/7), used to detect frame 5. Frame 5 carries almanac only for slots
	// 21–24 (strings 6–13); its strings 14/15 are B1/B2/KP UT1/leap data, NOT almanac, so a
	// base slot ≥ 21 means strings 14/15 must not be paired as an almanac. Reset to 0 when a
	// new frame's string 6 is buffered so a stale frame-5 base can't linger.
	gloFrameBaseSlot int

	eph     kepler.Ephemeris
	clk     clock.Model
	haveEph bool
	// haveClk (regression fix, the regression fix/regression fix discipline applied to the clock): st.clk
	// is meaningful only when true. The LNAV/I-NAV/F-NAV/D1 paths always decode a
	// clock with the ephemeris, but the CNAV and B-CNAV2 message families carry
	// the clock in separate messages — an ephemeris can assemble clockless, and
	// serving the zero model's af0=0 as if decoded would be a fabricated sentinel.
	haveClk bool
	iod     int
	// lnavIODC (regression fix, the GPS twin of bcIODC) is the full 10-bit IODC
	// of the last applied LNAV data set. The 8-bit IODE equals the IODC's low 8
	// bits (IS-GPS-200N §20.3.4.4), so an IODE-keyed gate alone drops a data set
	// whose IODC changed only in its two high bits — reachable after a >6 h
	// decode gap, since §20.3.4.4's no-repeat rule only spans six hours — and
	// its refreshed af0/af1/af2/Toc/TGD with it. Clock refresh keys on the full
	// IODC; disco stays keyed on IODE (a changeover is what disco measures).
	lnavIODC     int
	haveLnavIODC bool
	// ephAt is the wall-clock instant this ephemeris was applied. computeDisco's
	// staleness gate must use it, not gnsstime.EphAge(tstar, Toe): EphAge wraps its result
	// to ±half-week, so an outgoing ephemeris ~1 week stale reads as fresh and produces the
	// exact phantom critical disco the regression fix gate exists to prevent. Wall-clock cannot wrap.
	ephAt time.Time
	// ephRecvAt is the FORENSIC reception stamp (f.Recv) of the same
	// applied ephemeris — the feeder's wall clock, not this collector's. ephAt
	// alone is replay-blind: a push spool drain applies days-old sets with
	// ephAt ≈ now, so the regression fix serving cap and the feed's eph_aged fallback
	// pass while EphAge half-week-wraps and Propagate serves phase-aliased
	// positions stamped fresh. Both gates therefore ALSO require this stamp to
	// be within the cap. The feeder stamp's ±5 min ingest slack is negligible
	// against the multi-hour caps, and a broken feeder clock fails conservative
	// (position absent, other stations corroborate) instead of serving aliases.
	// Elapsed-time math (lastSeen/expiry) must never read this — regression fix.
	ephRecvAt time.Time
	// bcIODC is BeiDou B-CNAV2's type-30/34 clock IODC, tracked separately
	// from iod (the type-10/11 ephemeris IODE) so a clock-only refresh (same
	// ephemeris, new af0/af1/af2) is not silently dropped by the ephemeris IODE
	// gate below — the two message families change independently.
	bcIODC    int
	haveBcIOD bool
	// B-CNAV2 buffered and applied clock/correction provenance.
	bcClkReceipt, bcTGDReceipt      productReceipt
	clockReceipt, groupDelayReceipt productReceipt
	// bcTGD is the tracked B2a data component's group delay TGD_B2ap + ISC_B2ad
	// (regression fix, BDS-SIS-B2a-1.0 §7.6.2 eq. 7-5), a quasi-static data-set
	// property sourced only from MT30. Track its provenance separately so MT34
	// clocks never turn an unknown TGD into a decoded zero or create a false
	// time discontinuity.
	bcTGD                  float64
	haveBcTGD, clkHasBcTGD bool
	health                 int
	// gloL2Health reports that an L2OF string carrying Bn or ℓn has been decoded
	// into this GLONASS entry, so the satellite's health is also the L2OF row's
	// own decoded broadcast (feedSVs).
	gloL2Health bool
	// haveHealth is health_code 0 ("unknown") is the correct answer until
	// this SV's own health bits have actually been decoded (e.g. a Galileo SV
	// with only word types 1-4 assembled -- health arrives on word 5) or an
	// iono-only SV nothing is known about at all. Without this flag,
	// st.health's zero value is indistinguishable from a genuinely decoded
	// "healthy" and healthFor silently (and wrongly) reports OK.
	haveHealth bool
	// Galileo SIS status is not SHS alone. GAL-OS-SDD-1.3 Table 6 combines the
	// per-signal SHS with DVS, SISA and dummy-message state. SHS remains in
	// health for the frozen generic health_subcode contract; these fields retain
	// the other independently refreshed inputs and their receipt ordering so a
	// post-dummy status set can safely re-enable classification.
	galileoDVS                                int
	haveGalileoDVS                            bool
	galileoDummy                              bool
	galileoPostDummySHS, galileoPostDummySISA bool
	galileoDummyAt, galileoAlertAt            time.Time
	ura                                       int
	// alert is the GPS/QZSS broadcast URA-alert flag : LNAV HOW
	// bit 18 / CNAV header bit 38 — the SV's own "URA may be worse than indicated,
	// use at own risk" declaration (IS-GPS-200N §20.3.3.2, §6.4.6.3). Freshest-wins
	// like health (it rides every subframe/message, outside any IOD-gated set);
	// haveAlert follows the regression fix unknown-until-decoded discipline.
	alert     bool
	haveAlert bool
	// wnMismatch : the decoded broadcast week number (LNAV 10-bit /
	// CNAV 13-bit), rollover-disambiguated, disagrees with the collector
	// wall-clock GPS week — see checkBroadcastWN. haveWN follows regression fix.
	wnMismatch bool
	haveWN     bool

	// Broadcast accuracy index and the table it decodes with (accNone/accURA/
	// accSISA) — backs the sisa_valid/sisa_m feed fields. BeiDou also carries an
	// age-of-clock / age-of-ephemeris pair, surfaced for that constellation only.
	accIdx     int
	accKind    uint8
	aodc, aode int
	haveAOD    bool

	// ggto is this SV's last-broadcast GST-GPS conversion set (regression fix, Galileo
	// only): nil = never decoded OR explicitly withdrawn by the §5.1.8 all-ones
	// sentinel — the feed serves nothing in either case, so a stale offset can
	// never outlive its broadcast withdrawal. Stored per-SV rather than
	// store-global deliberately: every SV broadcasts its own copy, and one SV
	// diverging from the constellation's consensus GGTO is itself an anomaly
	// the P6 cross-constellation clock-coherence detector (docs/INTEGRITY.md
	// §"Cross-constellation clock coherence", docs/MATH.md §8) will consume —
	// that detector is tracked P6 work, not yet built (the regression fix signposted
	// remainder, like the NavIC deferral).
	ggto *ggtoParams

	// bdsKlobAlpha/bdsKlobBeta are the B1I D1 subframe-1 broadcast
	// ionosphere coefficients (BDS-SIS-B1I-3.0 §5.2.4.7, Table 5-5 —
	// NOTE: a materially different model from GPS's Klobuchar: geographic not
	// geomagnetic latitude, its own ionospheric height and night behavior, so
	// the GPS evaluator in gnss/iono must never be fed these; the BDS
	// evaluator is tracked follow-up). bdgim is B-CNAV2 MT30's
	// BDGIM α1..α9 (B2a Table 7-10, TECu). Both are stored freshest-wins and
	// served raw so the broadcast sets are queryable/replayable (a broadcast
	// iono-coefficient anomaly is a known spoofing tell) instead of dying in
	// the frame structs; have* flags follow regression fix.
	bdsKlobAlpha, bdsKlobBeta [4]float64
	haveBdsKlob               bool
	bdgim                     [9]float64
	haveBDGIM                 bool

	// bdsDIF/bdsSIF/bdsAIF/bdsSISMAI are the B2a signal's broadcast
	// per-signal integrity flags (BDS-SIS-B2a-1.0 Table 7-23: DIF=1 "the
	// error of message parameters broadcasted in this signal exceeds the
	// predictive accuracy", SIF=1 "this signal is abnormal", AIF=1 "SISMAI
	// value of this signal is invalid") and the SISMAI monitoring-accuracy
	// index (§7.17 — numeric semantics deferred to a future ICD update, so
	// SISMAI is served raw and never converted). The block rides every decoded
	// B-CNAV2 message (~every 3 s — far faster than any HS or ephemeris
	// changeover), so it is folded freshest-wins like health; haveBdsFlags
	// follows the regression fix unknown-until-decoded discipline.
	bdsDIF, bdsSIF, bdsAIF bool
	bdsSISMAI              int
	haveBdsFlags           bool

	// bdtUTC is this SV's last-broadcast BDT-UTC time offset parameter set
	// (regression fix, BeiDou B-CNAV2 MT34 — BDS-SIS-B2a-1.0 §7.12, Table 7-20),
	// already scaled to SI. nil = never decoded. Freshest-wins per MT34 arrival
	// (like health and the Galileo GGTO: the set is quasi-static and outside
	// the IODE-gated ephemeris data set), and stored per-SV deliberately — every
	// SV broadcasts its own copy, and one SV diverging from the constellation's
	// consensus is itself an anomaly for the P6 cross-constellation
	// clock-coherence detector (the regression fix precedent). D1 subframe 5's §5.2.4.18
	// B1I copy is NOT decoded (subframes 4/5 are dropped); MT34 alone closes
	// the BDS-3 gap — recorded, not hidden.
	bdtUTC *clock.UTCParams

	// OSNMA protocol-data observation (Galileo E1-B @0 only). This is deliberately
	// NOT an authentication result: full TESLA-root/key/tag verification is not
	// implemented. lastObserved separates a recently observed all-zero field (this
	// SV is not in the distributing subset) from reception going stale; lastLive
	// is the most recent nonzero 40-bit field.
	haveOSNMA                        bool
	osnmaLastObserved, osnmaLastLive time.Time

	pos     gnss.ECEF
	havePos bool
	// posOrbitAt identifies the orbit content that produced pos: ephAt for the
	// Kepler family and gloTbAt for GLONASS. Monitoring uses it to withhold the
	// previous data set's coordinates between a changeover and the next
	// propagation tick. posIOD alone cannot do that when an issue number is
	// reused, and GLONASS has no issue number.
	posOrbitAt time.Time
	// posIOD is the issue-of-data of the ephemeris that PRODUCED pos, stamped
	// atomically with it in Propagate (regression fix verification follow-up): st.iod
	// is the CURRENT data set, which can change between a changeover apply and
	// the next Propagate tick — a feed built in that window would label a
	// still-old position with the new IOD, and the cross-signal agreement check
	// would compare two signals' positions from different data sets under one
	// IOD label, reading a genuine changeover delta as divergence. Only
	// meaningful for the Kepler family (GLONASS has no issue-of-data and the
	// check is Galileo-only).
	posIOD int
	// posAt is the propagation epoch that produced pos : the exact instant
	// Propagate passed to kepler.Propagate/glonass.Propagate, not "now" at feed
	// build time. tow/wn must be served from this epoch, not recomputed later, or
	// the (tow, position) pair served can disagree by the SV's orbital motion over
	// the skew between the tick and the feed build (up to km). It is a whole
	// second (positionEpoch), never the tick's sub-second instant.
	posAt time.Time

	orbitDisco      float64
	orbitDiscoValid bool
	timeDiscoNs     float64
	timeDiscoValid  bool
	discoAt         time.Time
}

// ggtoParams is one broadcast GST-GPS conversion parameter set (GAL-OS-SIS-ICD-2.2
// §5.1.8 Eq. 24: Δt_systems = t_Galileo − t_GPS = A0G + A1G·[TOW − t0G +
// 604800·(WN − WN0G)]), decoded from I/NAV word 10 or F/NAV page 4.
// Fields are already scaled to SI (Table 76); wn0g stays the raw 6-bit
// truncated week — §5.1.8 bounds |untruncated WN − WN0G| ≤ 31, so the feed's
// nearest-cycle (mod-64) disambiguation against wall clock is exact.
type ggtoParams struct {
	a0g  float64 // s
	a1g  float64 // s/s
	t0g  float64 // s
	wn0g int     // 6-bit truncated GST week
}

// foldGGTO applies one decoded GGTO set freshest-wins (it is outside the
// IODnav-covered data set, like health): a valid set replaces the stored one; a
// §5.1.8 all-ones withdrawal clears it. Caller holds the shard lock.
func (st *svState) foldGGTO(valid bool, a0g, a1g, t0g float64, wn0g int) {
	if valid {
		st.ggto = &ggtoParams{a0g: a0g, a1g: a1g, t0g: t0g, wn0g: wn0g}
	} else {
		st.ggto = nil
	}
}

// markSeenBy records source as having delivered a structurally-decoded nav frame
// for this satellite×signal at its original observation time. Called next to every nav-path
// `st.lastSeen = recv` with the shard lock held, so it inherits each decoder's
// structural gates (CRC/parity, PRN-mismatch, svId envelope) — a frame those
// gates reject corroborates nothing. RAWX observables deliberately do NOT mark:
// they carry no nav bits, so they cannot corroborate broadcast *content*
// (their per-source evidence is already served as perrecv iono).
func (st *svState) markSeenBy(source string, recv time.Time) {
	if source == "" || recv.IsZero() {
		return
	}
	if st.seenBy == nil {
		st.seenBy = map[string]time.Time{}
	}
	if recv.After(st.seenBy[source]) {
		st.seenBy[source] = recv
	}
}

// accuracy-table selectors for accKind (docs/MATH.md §6).
const (
	accNone  uint8 = 0 // no accuracy captured for this constellation/signal
	accURA   uint8 = 1 // GPS/QZSS/NavIC/BeiDou-B1I URA step table (NavIC: same nominal formula + N=15 sentinel, NAVIC-SPS-L5S §6.2.1.4 Table 23 — regression fix)
	accSISA  uint8 = 2 // Galileo SISA linear bands
	accURAED uint8 = 3 // GPS/QZSS CNAV signed URA_ED (IS-GPS-200N §30.3.3.1.1.4), regression fix
	// accSISAIRaw is BeiDou B-CNAV2's SISAI, served as a RAW packed
	// index: SISAIoe(5)<<11 | SISAIocb(5)<<6 | SISAIoc1(3)<<3 | SISAIoc2(3).
	// The B2a ICD v1.0 defines only the bit layout — the index→metres tables
	// are "published in a future update" (§7.16) — so sisaFor NEVER converts
	// this kind (sisa_valid stays false; inventing a table is forbidden). The
	// oe component is sticky across MT34 updates (MT40-only field); SISAItop
	// (the prediction ToW) is deliberately excluded so routine prediction-epoch
	// updates don't read as accuracy changes.
	accSISAIRaw uint8 = 4
)

type shard struct {
	mu sync.Mutex
	m  map[Key]*svState
}

// sbasState is the per-GEO SBAS augmentation health tracked for the sbas feed
// (docs/OUTPUT.md §1.5): the last message type seen, the last type-0 (do-not-use)
// timestamp, and the provider derived from the PRN. There is deliberately NO
// "current message was MT0" bool here : do-not-use is a *latched*
// condition derived from lastType0 recency at feed-build time (feed.go
// sbasType0Hold), never a per-message value — a test-mode provider interleaves
// MT0 with its normal stream (the DO-229 "MT0/2" pattern, EGNOS-SDD-OS §4.1
// WARNING), so keying health on the last message flapped OK↔do-not-use on
// every message and made the critical sbas_health event unconfirmable through
// the detector's 60 s debounce.
type sbasState struct {
	order     navOrder
	prn       int
	provider  string
	lastType  int
	lastSeen  time.Time
	lastType0 time.Time
	haveType0 bool
}

// Store is the sharded live SV state plus the SBAS health map and the GLONASS almanac
// (the broadcast almanac names every slot, so it carries out-of-view SVs the ephemeris
// store cannot — docs/OUTPUT.md §1.4).
type Store struct {
	projection bool // immutable; only the physical/operator store reports receiver metrics
	shards     []*shard

	generation       storeGeneration
	monitoringMu     sync.Mutex
	monitoringRoster map[monitoringKey]map[string]time.Time // retained satellite IDs and recent reception-only frames by source
	receivedSignals  map[Key]time.Time                      // newest verified, undecoded frame or page per signal, retained for the SV TTL

	sbasMu sync.Mutex
	sbas   map[int]*sbasState

	// The Galileo High Accuracy Service: one stream of messages relayed by many
	// satellites, so it is store-global like SBAS health (has.go). hasMu is a
	// leaf lock.
	hasMu sync.Mutex
	has   hasService

	// QZSS L1S: the augmentation messages and the disaster reports each
	// satellite relays (l1s.go). l1sMu is a leaf lock.
	l1sMu sync.Mutex
	l1s   l1sService

	// GLONASS almanac, keyed by subject slot (nA), plus the frame day-number NA. Any
	// satellite's frame carries the whole constellation's almanac (strings 6–15), so
	// this is a store-global map, separate from the per-SV ephemeris shards.
	gloAlmMu   sync.Mutex
	gloAlmanac map[int]gloAlmSlot
	gloNA      int

	// GPS, Galileo, QZSS and BeiDou almanacs, keyed by the satellite each describes (almanac.go).
	almMu    sync.Mutex
	almanacs map[almanacKey]keplerAlmanac
	// almanacRecords retains every decoded message family's complete normalized
	// source record for native interchange and standard-format exporters.
	almanacRecords map[almanacRecordKey]almanacSourceRecord
	// BeiDou D1 page 8 names the constellation-wide almanac set. Keep its
	// absolute reference globally: any satellite may supply page 8 and another
	// may supply the following basic/expanded pages.
	bdsAlmRef    time.Time
	bdsAlmRefTOW float64
	bdsAlmRefWN  int
	bdsAlmRefAt  time.Time

	// Per-station RF-environment state for the PNT-defense layer (docs/DEFENSE-PNT.md):
	// station-scoped (keyed by ingest source / observer id), not per-SV.
	rfMu           sync.Mutex
	rf             map[string]*rfStation
	boards         map[string]*boardStation // also guarded by rfMu
	publicStations publicStationStore       // optional country, model and sensor publication for this view
	// Checkpointed AGC baselines awaiting their band's first report (rf.go), also
	// guarded by rfMu; gainRestore holds a Septentrio station's front-end gain
	// baselines the same way, by FrontEndID.
	agcRestore  map[string]map[int]agcBaseline
	gainRestore map[string]map[uint8]agcBaseline
	// Per-station integrity assurance (integrity.go), also guarded by rfMu.
	integrity    map[string]*integrityStation
	integrityCfg *IntegrityConfig // nil: default profile, no installations
	// neighbours is the cached neighbour-corroboration candidate set (rf.go),
	// also guarded by rfMu.
	neighbours neighbourEvidence

	// Per-station capability fingerprint (docs/CONSTELLATIONS.md §7, INTEGRITY §6): the set
	// of (gnssId, sigId) each observer has actually produced nav frames on, so the integrity
	// layer knows what a node *should* be reporting. declared is the tudorgps-declared set
	// (what the silicon *can* produce), set once at startup; both are guarded by capMu.
	capMu    sync.Mutex
	caps     map[string]*capStation
	declared map[string][]CapSignal
	// Latest measured SBF epoch per station, guarded by capMu.
	sbfLastMeasured map[string]time.Time

	// Each station's sampled satellite counts over the past day (station_satellites.go).
	skyMu      sync.Mutex
	sky        map[string]*stationSky
	skySampled time.Time
}

// New builds a Store with n shards (n >= 1).
func New(n int) *Store {
	if n < 1 {
		n = 1
	}
	s := &Store{
		shards:           make([]*shard, n),
		monitoringRoster: make(map[monitoringKey]map[string]time.Time),
		receivedSignals:  make(map[Key]time.Time),
		sbas:             make(map[int]*sbasState),
		has:              newHASService(),
		l1s:              newL1SService(),
		gloAlmanac:       make(map[int]gloAlmSlot),
		almanacs:         make(map[almanacKey]keplerAlmanac),
		almanacRecords:   make(map[almanacRecordKey]almanacSourceRecord),
		rf:               make(map[string]*rfStation),
		boards:           make(map[string]*boardStation),
		integrity:        make(map[string]*integrityStation),
		agcRestore:       make(map[string]map[int]agcBaseline),
		gainRestore:      make(map[string]map[uint8]agcBaseline),
		caps:             make(map[string]*capStation),
		sbfLastMeasured:  make(map[string]time.Time),
		sky:              make(map[string]*stationSky),
	}
	for i := range s.shards {
		s.shards[i] = &shard{m: make(map[Key]*svState)}
	}
	return s
}

// NewProjection keeps independently disclosed state without reporting the same
// physical input again to receiver-level metrics. Set once, before publication.
func NewProjection(n int) *Store {
	s := New(n)
	s.projection = true
	return s
}

func (s *Store) shardFor(k Key) *shard {
	h := uint(k.G)*131 + uint(k.Sv)*17 + uint(k.Sig)
	return s.shards[h%uint(len(s.shards))]
}

// Apply decodes a raw frame and folds it into live state. Unsupported frame types
// are counted and dropped from live state; decodeLoop has already offered nav
// frames to the optional historian before calling Apply. It never panics on
// malformed input — decode errors are returned as metrics, not crashes.
func (s *Store) Apply(f *ingest.RawFrame) {
	if f == nil {
		return
	}
	if f.Details != nil {
		s.applyBoard(f)
		return
	}
	if f != nil && len(f.Observer.DeclaredCapabilities) > 0 {
		declared := make([]CapSignal, 0, len(f.Observer.DeclaredCapabilities))
		for _, capability := range f.Observer.DeclaredCapabilities {
			declared = append(declared, CapSignal{Gnss: capability.GnssID, Sig: capability.SigID})
		}
		s.SetDeclaredCapabilitiesFor(f.Source, declared)
	}
	if f.Solution != nil {
		s.applySolution(f) // station-scoped, like RF below
		return
	}
	if f.RF != nil {
		// Station-scoped telemetry: the frame header carries no svId to
		// validate. (The NAV-SAT Sats[] elements inside do carry per-SV ids,
		// but those feed only the station-scoped C/N₀/RF gates, never a
		// per-SV feed row — no fabrication path, so no envelope gate here.)
		s.applyRF(f)
		return
	}
	// regression fix defense in depth: both ingest boundaries (scanUBX/parseRAWX for
	// dial, the GNF1 push handler) already reject out-of-domain gnssIds before
	// a frame can reach FramesTotal or the historian, so this gate is for any
	// FUTURE ingest path (e.g. central SBF decode) — it keeps the metric label
	// domain honest by never printing the raw byte (the metrics.go contract:
	// "numeric gnssId (0..7)"), using a clamped label instead. Placed before
	// svIDInRange so an invalid constellation never consults the envelope table.
	if !f.GnssID.Valid() {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues("out_of_range", "gnssid_range").Inc()
		}
		return
	}
	// byte-oriented frames (RTCM messages, SBF blocks) carry Bytes only
	// and no word-oriented Words -- but they also carry the RawFrame zero values
	// for GnssID/SvID/SigID (GPS/0/0), which matches the LNAV dispatch case below.
	// Without this guard, DecodeGPSLNAV(nil) fails on every single RTCM/SBF
	// message (e.g. once per second on a typical MSM stream), burying real LNAV
	// decode errors under a permanently-red counter. It sits before the svId
	// envelope so a byte frame's zero svId is counted as what it is (a captured
	// byte frame), not as an out-of-envelope GPS header.
	if f.Obs == nil && f.Words == nil {
		if page, ok := f.SBFNavigation(); ok {
			s.applySBFNavigation(f, page)
			return
		}
		if f.MsgType == ingest.SBFMeasEpochBlock || f.MsgType == ingest.SBFSatVisibilityBlock {
			if sky, ok := f.SBFSky(); ok {
				s.recordSBFSky(f, sky)
				if f.Source != "" && sky.Measured {
					at := f.ObservationTime()
					s.capMu.Lock()
					if last, exists := s.sbfLastMeasured[f.Source]; (exists || len(s.sbfLastMeasured) < maxStationSkies) && at.After(last) {
						s.sbfLastMeasured[f.Source] = at
					}
					s.capMu.Unlock()
				}
			}
		}
		if !s.projection {
			metrics.CapturedOnlyTotal.WithLabelValues(f.Source, "byte_frame").Inc()
		}
		return
	}
	if !svIDInRange(f.GnssID, f.SvID) {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "svid_range").Inc()
		}
		return
	}
	if f.Obs != nil {
		s.applyObservation(f)
		return
	}
	switch {
	case (f.GnssID == gnss.GPS || f.GnssID == gnss.QZSS) && f.SigID == 0:
		s.applyGPSLNAV(f)
	case f.GnssID == gnss.Galileo && (f.SigID == 0 || f.SigID == 1): // E1-B I/NAV
		s.applyGalileoINAV(f)
	case f.GnssID == gnss.Galileo && (f.SigID == 3 || f.SigID == 4): // E5a F/NAV (regression fix; validated 2026-07-12 vs I/NAV — see applyGalileoFNAV)
		s.applyGalileoFNAV(f)
	case f.GnssID == gnss.Galileo && (f.SigID == 5 || f.SigID == 6):
		// E5b carries I/NAV's layout but its own SHS/DVS pair, no OSNMA, and a
		// different single-frequency group-delay application. Decode the status
		// subset on its own @5 row; ephemeris/clock application remains deferred
		// until that E5b-specific clock path is capture-validated.
		s.applyGalileoE5b(f)
	case f.GnssID == gnss.Galileo && f.SigID == hasSignal: // E6-B C/NAV, the High Accuracy Service
		s.applyGalileoHAS(f)
	case f.GnssID == gnss.BeiDou && (f.SigID == 0 || f.SigID == 4): // B1I and B3I D1 NAV
		s.applyBeiDouD1(f)
	case f.GnssID == gnss.BeiDou && f.SigID == 8: // B2a data component, B-CNAV2
		s.applyBeiDouBCNAV2(f)
	case f.GnssID == gnss.BeiDou && (f.SigID == 1 || f.SigID == 3):
		// B1I/B2I D2 — the GEO belt's message (no D2 decoder exists, so
		// the BDS GEOs are entirely undecoded; the sigId keying is what
		// guarantees a D2 frame can never be fed through the D1 field layout).
		// counted under its own label (the NavIC-deferral idiom) so an
		// operator can see "this station now sees N GEO D2 frames/s" — the
		// signal that prioritizes building the D2 decoder — instead of the
		// frames vanishing into the label-free "unsupported" bucket.
		// docs/CONSTELLATIONS.md §2.1: u-blox (3,1)=B1I D2, (3,3)=B2I D2.
		// A subframe that passes its BCH parity still shows the GEO was received.
		s.applyReception(f, "bds_d2_deferred", kindD1, beidouParity(f.Words))
	case f.GnssID == gnss.BeiDou && f.SigID == 2:
		// B2I D1 (u-blox (3,2), CONSTELLATIONS.md §2.1) — deferred like D2
		//; the legacy BDS-2 B2I ICD is vendored (BDS-SIS-B2I-2.1) but
		// no capture-verified ID mapping exists yet.
		s.applyReception(f, "bds_b2i_deferred", kindD1, beidouParity(f.Words))
	case f.GnssID == gnss.BeiDou && f.SigID == 10:
		// B3I D2 (u-blox (3,10)): the GEO belt's message on the third band,
		// deferred with the other D2 signals above.
		s.applyReception(f, "bds_d2_deferred", kindD1, beidouParity(f.Words))
	case f.GnssID == gnss.BeiDou && f.SigID == bcnav1Signal: // B1C data component, B-CNAV1
		s.applyBeiDouBCNAV1(f)
	case f.GnssID == gnss.BeiDou && f.SigID == 5:
		// B1C pilot component (u-blox (3,5)). B-CNAV1 arrives on the data
		// component (sigId 6, decoded above); a pilot-tagged frame is counted
		// separately, as the B2a pilot's is below.
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "bds_b1c_pilot_deferred").Inc()
		}
	case f.GnssID == gnss.BeiDou && f.SigID == 7:
		// B2a pilot component (u-blox (3,7)). B-CNAV2 arrives on the data
		// component (sigId 8, decoded above); pilot-tagged frames are counted
		// separately so a receiver-config change is visible.
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "bds_b2a_pilot_deferred").Inc()
		}
	case f.GnssID == gnss.GLONASS && (f.SigID == 0 || f.SigID == 2): // L1OF/L2OF strings
		// L2OF (6,2) carries the byte-identical 85-bit string format to L1OF and is
		// contract-shipped (0x40 GloNav in all three frame tables). applyGLONASS keys GLONASS
		// state at Sig:0, so L1OF and L2OF strings for one SV merge into one state entry —
		// they carry the same navigation data. Without this, every L2OF string on an
		// L2-tracking receiver was dropped as "unsupported".
		s.applyGLONASS(f)
	case (f.GnssID == gnss.GPS || f.GnssID == gnss.QZSS) && isCNAVSignal(f.GnssID, f.SigID):
		s.applyGPSCNAV(f)
	case f.GnssID == gnss.SBAS && f.SigID == 0: // L1 C/A message stream
		s.applySBAS(f)
	case f.GnssID == gnss.QZSS && f.SigID == l1sSignal: // L1S: SLAS and the disaster reports
		s.applyQZSSL1S(f)
	case f.GnssID == gnss.NavIC:
		// NavIC (IRNSS SPS) — STUB / TRACKED DEFERRAL, not decoded.
		// Unlike Galileo F/NAV (already decoded, this pass just wired dispatch), NavIC's L5 SPS
		// frame is a from-scratch ICD format AND we have no live NavIC stream to validate a
		// decoder against — NavIC is below the horizon from our stations, so a real feed must be
		// sourced in Asia (see navlistener.toml.example). Wiring a decoder we cannot test would
		// be untestable guesswork, so it stays a stub (gnss/frame/navic.go) until such a source
		// exists. Counted under its own label so the deferral is visible in /metrics instead of
		// being hidden in the generic "unsupported" bucket.
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "navic_deferred").Inc()
		}
	default:
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "unsupported").Inc()
		}
	}
}

// svIDInRange reports whether the svId carried OUTSIDE a nav message — in the
// SFRBX header / GNF1 record, unauthenticated by the message's own CRC/parity —
// is inside the constellation's defined satellite-ID envelope. The
// SBAS case is the load-bearing one: DecodeSBASL1 validates only the message's
// internal consistency, so before this gate a frame with an intact payload but
// a corrupted/mis-set svId (receiver firmware bug, buggy feeder, replayed
// garbage) fabricated a fully-served sbas-feed row keyed on the bogus PRN.
// Envelopes, each from a vendored primary text:
//   - SBAS: PRN 120–158 (EGNOS-SDD-OS §5: "Track SBAS satellites (PRNs from
//     120 to 158)"; u-blox delivers the PRN directly as svId for gnssId 1).
//   - QZSS: svId 1–10 — the u-blox svId is PRN−192 (documented at the LNAV
//     decoder, gnss/frame/gps_lnav.go) and the QZSS PRN allocation is 193–202.
//     Canonical authority is QZSS-PNT-006 Table 3.2.1-1 "Assignment of the PRN
//     Numbers by Satellite Categories", whose SV ID column literally equals
//     PRN−192 on every assigned row (194→2, 195→3, 196→4, 197→5, 199→7, 200→8,
//     201→9), independently proving the offset this envelope relies on;
//     Table 4.2.2-5 (a CNAV2 message parameter table) states the same span as
//
// PRN "Effective Range 193-202". Table 3.2.1-1 also records the
//
//	  alternate L1C/B PRNs 203–206 — outside this svId envelope, and relevant
//	  only if raw L1C/B PRNs ever become consumable.
//	- NavIC: svId 1–14 per the IRNSS SPS ICD's code-phase assignment
//	  (NAVIC-SPS-L5S §4.1 Table 7: PRN IDs 1–14).
//	- GPS: svId 1–32 — u-blox delivers the PRN as svId, and IS-GPS-200N §3.2.2
//	  defines the lower set of PRN numbers as 1–32 (Appendix II LNAV). The
//	  upper set 33–63 (§6.4.1, Appendix IV) is an enhancement for modernized
//	  receivers that no fleet receiver has delivered; admitting it would be a
//	  deliberate widening to 1..63 once such SVs broadcast, not a default.
//	- Galileo: svId 1–36 (GAL-OS-SIS-ICD-2.2 §3.6.1: codes are assigned to
//	  SVID n with n = 1 to 36; the word-4/page-1 SVID fields are 6 bits).
//	- BeiDou: svId 1–63 (BDS-SIS-B2a-1.0 §7.1: PRN is a 6-bit unsigned integer
//	  with effective range 1–63; the D1 PRNs lie within it).
//
// The GPS, Galileo and BeiDou messages that assemble live state (LNAV, I/NAV
// words 1–5, D1) carry no PRN of their own, so without this gate a single
// corrupted header byte — or a hostile feeder — with an intact payload minted a
// served `G00@0`/`G200@0`/`E99@0` entry carrying another SV's ephemeris, which
// every per-SV classifier then evaluated for a satellite that does not exist.
// GLONASS keeps its own slot envelope at the string decoder (applyGLONASS).
// Rejects are counted under the svid_range decode-error label so a receiver
// that starts emitting out-of-envelope svIds is visible in /metrics.
func svIDInRange(g gnss.GNSSID, sv int) bool {
	switch g {
	case gnss.GPS:
		return sv >= 1 && sv <= 32
	case gnss.SBAS:
		return sv >= 120 && sv <= 158
	case gnss.Galileo:
		return sv >= 1 && sv <= 36
	case gnss.BeiDou:
		return sv >= 1 && sv <= 63
	case gnss.QZSS:
		return sv >= 1 && sv <= 10
	case gnss.NavIC:
		return sv >= 1 && sv <= 14
	default:
		return true
	}
}

// isCNAVSignal reports whether an (id, sigId) is a GPS/QZSS L2C or L5 CNAV signal
// (docs/CONSTELLATIONS.md §2.1): GPS L2C 3/4, L5 6/7; QZSS L2C 4/5, L5 8/9.
func isCNAVSignal(id gnss.GNSSID, sig int) bool {
	if id == gnss.GPS {
		return sig == 3 || sig == 4 || sig == 6 || sig == 7
	}
	return sig == 4 || sig == 5 || sig == 8 || sig == 9 // QZSS
}

// cnavCarrierHealth extracts the tracked carrier's own 1-bit health from the
// CNAV MT10 3-bit L1/L2/L5 field (bits 52–54 in broadcast order L1, L2, L5 —
// IS-GPS-200N §30.3.3.1.1.2; QZSS-PNT-006 §4.3.2 mirrors the layout): the
// dispatch map (isCNAVSignal, docs/CONSTELLATIONS.md §2.1) says GPS sigId 3/4
// and QZSS sigId 4/5 are L2C, GPS 6/7 and QZSS 8/9 are L5. Storing only the
// tracked carrier's bit keeps healthFor's per-signal arm a plain 0/1 test.
//
// regression fix — the L1 bit (the MSB of the 3-bit field) is DELIBERATELY dropped
// here, not overlooked. This function feeds a per-signal svState keyed on the
// L2C/L5 sigId; the L1 entry (`@0`) carries its own, independently decoded
// subframe-1 health word, so nothing downstream currently has a place to put a
// second opinion of L1. MT10's L1 bit is nevertheless the natural input to the
// LNAV-vs-CNAV cross-signal health comparison the INTEGRITY doc gestures at —
// surface it onto the physical SV's CNAV evidence when such a detector lands
// (cross-signal scope was position/clock only). Until then this is a
// recorded scope decision: do not re-flag the unused bit.
func cnavCarrierHealth(id gnss.GNSSID, sig, h3 int) int {
	l2, l5 := (h3>>1)&1, h3&1
	if id == gnss.GPS {
		if sig == 3 || sig == 4 {
			return l2
		}
		return l5
	}
	if sig == 4 || sig == 5 { // QZSS
		return l2
	}
	return l5
}

// cnavGroupDelay combines MT30 TGD and the tracked signal's ISC into the
// clock.Model delay: subtracting TGD - ISC applies -TGD + ISC to the clock.
func cnavGroupDelay(id gnss.GNSSID, sig int, m *frame.GPSCNAV) float64 {
	if id == gnss.GPS {
		switch sig {
		case 3, 4:
			return m.TGD - m.ISCL2C
		case 6:
			return m.TGD - m.ISCL5I5
		case 7:
			return m.TGD - m.ISCL5Q5
		}
	} else if id == gnss.QZSS {
		switch sig {
		case 4, 5:
			return m.TGD - m.ISCL2C
		case 8:
			return m.TGD - m.ISCL5I5
		case 9:
			return m.TGD - m.ISCL5Q5
		}
	}
	return m.TGD
}

// applyGPSCNAV decodes a GPS/QZSS L2C/L5 CNAV message and folds it
// into a SEPARATE per-signal SV state keyed on the frame's own sigId — the same
// secondary-signal pattern as Galileo E5a F/NAV (Sig:3) and BeiDou B-CNAV2
// (Sig:8) — so L2C/L5 surface as their own name@sigid feed entries carrying the
// ONLY per-signal health GPS broadcasts (MT10's L1/L2/L5 bits, §30.3.3.1.1.2),
// the signed URA_ED, the header alert flag, the 13-bit WN cross-check
// , and an independently-assembled CNAV ephemeris/clock. This replaces
// the decode-and-drop stub whose "consumed in the integrity pass (P6)" comment
// had been overtaken by P6 landing without it: the LNAV-vs-CNAV cross-signal
// comparison consumes these entries exactly the way the E1-B-vs-E5a pair
// already does — two independently decoded positions/clocks for one SV.
func (s *Store) applyGPSCNAV(f *ingest.RawFrame) {
	m := s.decodeGPSCNAV(f)
	if m == nil {
		return
	}
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, f.LocalRecv())
	}
	s.foldGPSCNAV(f, m, f.LocalRecv())
}

// applySBFNavigation routes verified SBF pages through the same broadcast
// decoders as u-blox. BDSRawB1C carries all three subframes in one receiver
// record. Each surviving subframe can contribute data after the identity check.
// Other recognized signals without a broadcast decoder provide reception only.
func (s *Store) applySBFNavigation(f *ingest.RawFrame, page ingest.SBFNavigationPage) {
	at := f.ObservationTime()
	if f.Source == "" || at.IsZero() {
		return
	}
	nav := *f
	nav.GnssID, nav.SvID, nav.SigID, nav.FreqID = page.System, page.SvID, page.Signal, page.FreqID
	var decode func(*ingest.RawFrame) bool
	switch f.MsgType {
	case 4018, 4019, 4067, 4068: // GPSRawL2C, GPSRawL5, QZSRawL2C, QZSRawL5
		decode = func(nav *ingest.RawFrame) bool {
			m := s.decodeGPSCNAV(nav)
			if m == nil {
				return false
			}
			s.foldGPSCNAV(nav, m, at)
			s.recordCapability(f, page.System, page.Signal, at)
			return true
		}
	case 4017: // GPSRawCA
		decode = s.applyGPSLNAV
	case 4066: // QZSRawL1CA: L1 C/A. L1 C/B has no decoder, as from a u-blox receiver.
		if page.Signal == 0 {
			decode = s.applyGPSLNAV
		}
	case 4026: // GLORawCA, L1 and L2
		decode = s.applyGLONASS
	case 4022: // GALRawFNAV
		decode = s.applyGalileoFNAV
	case 4023: // GALRawINAV
		switch {
		case page.MixedINAV:
			// One sub-page from each band at one epoch, attributed to E1. Only an
			// alert page is transmitted that way, with its CRC across both bands
			// (GAL-OS-SIS-ICD-2.2 Table 39); a nominal page and its CRC belong to
			// one band (Table 38). Any other verified pair stays reception only.
			if s.applyGalileoAlertPair(f, page) {
				return
			}
		case page.Signal == 0:
			decode = s.applyGalileoINAV
		default:
			decode = s.applyGalileoE5b
		}
	case 4047: // BDSRaw
		// The block does not mark D1 or D2. The ICD assigns each ranging code a
		// satellite type and gives the GEO satellites D2 (BDS-SIS-B3I-1.0 Table
		// 4-1, §5.1.1), which has no decoder here. B2I is deferred as from a
		// u-blox receiver.
		if (page.Signal == 0 || page.Signal == 4) && !kepler.IsBeiDouGEO(page.System, page.SvID) {
			decode = s.applyBeiDouD1
		}
	case 4218: // BDSRawB1C
		sf := f.SBFBCNAV1Subframes()
		nav.Words = sf[0]
		// SF1 is the identity check for the entire block. The other two
		// subframes can then independently contribute orbit or health.
		if !s.foldBeiDouBCNAV1(&nav) {
			return
		}
		for _, words := range sf[1:] {
			if words != nil {
				nav.Words = words
				s.foldBeiDouBCNAV1(&nav)
			}
		}
	case 4228: // QZSRawL1S
		nav.Words, _ = f.SBFNavigationWords()
		s.applyQZSSL1S(&nav) // records reception after the broadcast CRC check
		return
	case 4219: // BDSRawB2a
		decode = s.applyBeiDouBCNAV2
	}
	if decode == nil {
		s.recordCapability(f, page.System, page.Signal, at)
	} else {
		words, ok := f.SBFNavigationWords()
		if !ok || !svIDInRange(page.System, page.SvID) {
			return
		}
		nav.Words = words
		if !decode(&nav) {
			return
		}
	}
	s.recordReception(page.System, page.SvID, page.Signal, f.Source, at)
}

func (s *Store) decodeGPSCNAV(f *ingest.RawFrame) *frame.GPSCNAV {
	m, err := frame.DecodeGPSCNAV(f.GnssID, f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindCNAV, err)
		return nil
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "cnav").Inc()
	}
	// validation follow-up to regression fix/AssembleGPSCNAV's PRN gate
	// protects only assembly, but the freshest-wins scalars below (alert,
	// health, URA_ED, WN) apply before any assembly. A frame whose header PRN
	// disagrees with the receiver's svId label is mislabeled or corrupt (GPS:
	// PRN == svId; QZSS: the 6-LSB PRN ID 1–10 == svId, QZSS-PNT-006
	// §4.3.1.2(2)) — reject it for state purposes so another SV's broadcast can
	// never stamp this entry's health or alert. Every CNAV message type carries
	// the PRN in its CRC-protected header, so the gate runs before the
	// capability fingerprint is recorded (identity is part of structural
	// validity, as on the B-CNAV2 path): a mislabelled frame is not evidence
	// that this station produces the signal.
	if m.PRN != f.SvID {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "cnav_prn").Inc()
		}
		return nil
	}
	return m
}

func (s *Store) foldGPSCNAV(f *ingest.RawFrame, m *frame.GPSCNAV, observed time.Time) {
	// Only the ephemeris (10/11) and clock (30–37) messages build SV state; the
	// almanac/EOP/UTC types are capability evidence only — the B-CNAV2
	// types-31/32/33/40 precedent.
	if m.MsgType != 10 && m.MsgType != 11 && (m.MsgType < 30 || m.MsgType > 37) {
		return
	}

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if observed.After(st.lastSeen) {
		st.lastSeen = observed
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(m.MsgType)) {
		return
	}
	// the alert flag rides every applied message's header (types
	// outside 10/11/30–37 returned above) — freshest-wins, as LNAV. Alert is
	// NOTE1 "CEI refinement" in IS-GPS-200N Table 6-I-1: it may change without a
	// toe change, so it must never wait for a cutover.
	if st.order.accept(f, navAlert) {
		st.alert, st.haveAlert = m.Alert, true
	}

	switch {
	case m.MsgType == 10:
		st.gc10 = m
		// regression fix freshest-wins, BEFORE the toe-changeover gate below: per-carrier
		// health, signed URA_ED, and the broadcast-WN cross-check reach live
		// state on every MT10, not only at data-set cutovers — a re-broadcast
		// MT10 under an unchanged toe must not have refreshed indications
		// dropped by the changeover gate (the regression fix defense in depth; unlike
		// Alert above, these are not Table 6-I-1 NOTE1 fields, so this guards
		// missed cutovers rather than spec-sanctioned mid-set changes).
		st.health, st.haveHealth = cnavCarrierHealth(f.GnssID, f.SigID, m.Health), true
		st.accKind, st.accIdx = accURAED, m.URAED
		st.checkBroadcastWN(f.Recv, gnsstime.SysGPS, m.WN, 13) // regression fix (QZSS shares GPS week numbering); f.Recv per regression fix
	case m.MsgType == 11:
		st.gc11 = m
	default: // MT30–37 all carry the common clock block
		if st.order.accept(f, navClock) {
			st.gcClk = m
		}
		if m.MsgType == 30 {
			st.gc30 = m
		}
	}
	if st.gc10 == nil || st.gc11 == nil {
		return
	}
	eph, clk, clkOK, err := frame.AssembleGPSCNAV(f.GnssID, f.SvID, st.gc10, st.gc11, st.gcClk)
	if err != nil {
		return // MT10/MT11 from different data sets (toe mismatch); wait for a coherent pair
	}
	// Orbital TOE and clock content are independent update gates.
	// MT30 group-delay/ISC values are SV hardware corrections (IS-GPS-200N
	// §30.3.3.3.1.1.1), retained across clock-only MT31–37 messages. The
	// PRN gate above keeps this correction cache in its own SV/signal family.
	if clkOK && st.gc30 != nil {
		// The cached MT30's TGD is reused across CEI cutovers and even from an
		// MT30 whose toc the assembler rejected: TGD is an SV-level quasi-static
		// hardware correction (IS-GPS-200N §30.3.3.3.1.1), not part of the
		// per-data-set clock, so the freshest broadcast value is the right one.
		clk.TGD = cnavGroupDelay(f.GnssID, f.SigID, st.gc30)
	}
	ephChanged := !st.haveEph || int(eph.Toe) != st.iod
	clkChanged := clkOK && (!st.haveClk || clk != st.clk)
	if !ephChanged && !clkChanged {
		return
	}
	// A replayed older set (forensic reception before the applied set by more
	// than the live skew) never replaces the live ephemeris or clock; the
	// per-broadcast scalars above already folded freshest-wins.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	if ephChanged {
		recv := f.LocalRecv()
		if st.haveEph {
			s.computeDisco(st, eph, clk, recv)
			// Time-disco needs a coherent decoded clock on BOTH sides (the regression fix
			// absent-not-zero rule); computeDisco differenced the zero model
			// otherwise. Orbit-disco stands either way.
			if !clkOK || !st.haveClk {
				st.timeDiscoValid = false
			}
		}
		// regression fix apply-time stamp (collector-local, regression fix), confined to a REAL
		// ephemeris changeover — validation finding: stamping it on the
		// clock-attach-only path too would restart wall-clock serving
		// cap for an unchanged (possibly days-old, extended-ops) ephemeris when
		// a late MT30 finally decodes, re-opening a sliver of the half-week-wrap
		// window the cap exists to close. Mirrors the LNAV path's regression fix split.
		st.ephAt = recv
		st.ephRecvAt = f.Recv // forensic stamp for the replay-aware serving cap
		st.eph, st.iod, st.haveEph = eph, int(eph.Toe), true
	}
	if clkOK {
		st.clk, st.haveClk = clk, true
	} else if ephChanged {
		// A clock for the previous TOE cannot describe this new orbit.
		st.clk, st.haveClk = clock.Model{}, false
	}
}

// applySBAS decodes an SBAS L1 message and folds it into the per-PRN augmentation
// health map that backs the sbas feed (docs/OUTPUT.md §1.5): the last message type,
// the provider from the PRN, and the last type-0 (do-not-use) transition.
func (s *Store) applySBAS(f *ingest.RawFrame) {
	m, err := frame.DecodeSBASL1(f.SvID, f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindSBAS, err)
		return
	}
	// PreambleOK previously gated nothing — even a message whose preamble
	// didn't match one of the three ICD-mandated SBAS values (0x53/0x9A/0xC6) still
	// updated doNotUse/lastType. Now (with CRC-24Q check in DecodeSBASL1
	// already ruling out most corruption) this is defense in depth: a structurally
	// self-consistent but non-standard-preamble message is still not trusted for
	// the do-not-use alarm.
	// checked BEFORE the success metric and the capability fingerprint —
	// a rejected message must not count as a successful decode, and above all
	// must not install the durable (1,0) station capability (capStation never
	// forgets a signal, trust-only-verified-decodes rule). Counted under
	// its own label so the defense-in-depth gate is visible working in /metrics.
	if !m.PreambleOK {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "sbas_preamble").Inc()
		}
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "sbas").Inc()
	}
	// all recency below is the collector-local clock — staleness ages
	// (sbasStaleAfter, capability windows) must never absorb feeder clock skew.
	recv := f.LocalRecv()
	// the capability fingerprint is decoded-nav-frame evidence and durable
	// by design; record it only once decode has actually succeeded, never before.
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
	}

	s.sbasMu.Lock()
	defer s.sbasMu.Unlock()
	st := s.sbas[f.SvID]
	if st == nil {
		st = &sbasState{prn: f.SvID, provider: m.Provider}
		s.sbas[f.SvID] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	if st.order.accept(f, navAlert) {
		st.lastType = m.Type
	}
	if m.DoNotUse && st.order.accept(f, 0) {
		// only the MT0 timestamp is recorded; the served health_code
		// latches on its recency (feed.go), not on whether the *latest* message
		// happened to be MT0.
		st.lastType0, st.haveType0 = recv, true
	}
}

func (s *Store) applyGPSLNAV(f *ingest.RawFrame) (accepted bool) {
	sf, err := frame.DecodeGPSLNAV(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindLNAV, err)
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "lnav").Inc()
	}
	recv := f.LocalRecv() // collector-local clock for all staleness/expiry/disco-age math
	accepted = true
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
	}

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(sf.SubframeID)) {
		if sf.SubframeID == 3 && st.haveEph {
			s.staleReplay(f, st.ephRecvAt)
		}
		return
	}
	// the HOW alert flag rides EVERY subframe (1–5) and belongs to no
	// IODC-gated data set — apply freshest-wins before the subframe switch, so
	// even an almanac page's HOW keeps it current (the regression fix discipline).
	if st.order.accept(f, navAlert) {
		st.alert, st.haveAlert = sf.Alert, true
	}

	switch sf.SubframeID {
	case 1:
		st.sf1 = sf
		// cross-check the broadcast 10-bit WN against the wall-clock week
		// of the frame's RECEPTION time (f.Recv, not the collector-local stamp —
		// regression fix; see checkBroadcastWN).
		st.checkBroadcastWN(f.Recv, gnsstime.SysGPS, sf.WN, 10)
		// apply health/URA at subframe-1 arrival, BEFORE the IOD gate below, so a
		// health-bit flip that arrives under an unchanged IODC (a re-broadcast subframe 1,
		// or an IODC bump confined to its two high bits that leaves the low-8 IODE
		// unchanged) reaches live state, the feeds, and the detector promptly instead of
		// waiting for the next full ephemeris cutover. Trust comes from receiver-validated,
		// D30*-resolved SFRBX data plus DecodeGPSLNAV's fixed-preamble structural check;
		// freshest-wins health semantics do not wait for a full set. The eph-gated assignment below stays
		// (it is now a no-op for these scalars) so the ephemeris/clock IOD gating is
		// untouched.
		st.health, st.haveHealth, st.ura = sf.Health, true, sf.URAIndex
		st.accKind, st.accIdx = accURA, sf.URAIndex
	case 2:
		st.sf2 = sf
	case 3:
		st.sf3 = sf
	default:
		// Subframes 4/5: an almanac page describes any satellite of the
		// constellation; iono/UTC, health and message pages are not consumed.
		if sf.Almanac != nil {
			s.applyKeplerAlmanac(f.GnssID, st.key.Sv, sf.Almanac, f.Recv)
		}
		return
	}
	if st.sf1 == nil || st.sf2 == nil || st.sf3 == nil {
		return
	}

	eph, clk, err := frame.AssembleGPS(f.GnssID, f.SvID, st.sf1, st.sf2, st.sf3)
	if err != nil {
		return // inconsistent triple; wait for a matching set
	}
	// regression fix (the GPS twin of regression fix, finishing what regression fix started for the
	// non-clock scalars): an ephemeris changeover keys on the 8-bit IODE, but the
	// clock scalars live in subframe 1 under the full 10-bit IODC — a data set
	// whose IODC changes only in its two high bits (same low-8 IODE, legal after
	// the §20.3.4.4 six-hour no-repeat horizon) must still refresh the served
	// af0/af1/af2/Toc/TGD instead of being dropped by the IODE gate forever.
	// The changeover also keys on the elements themselves: after the §20.3.4.4
	// six-hour no-repeat horizon a new upload may legally reuse an IODE, and an
	// entry kept alive past that (a long sv_ttl, or RAWX keeping lastSeen fresh)
	// would otherwise serve the stale orbit until the next IODE change.
	newIOD := st.sf2.IODE
	ephChanged := !st.haveEph || newIOD != st.iod || eph != st.eph
	clkChanged := !st.haveLnavIODC || st.sf1.IODC != st.lnavIODC
	if !ephChanged && !clkChanged {
		return // same data set, nothing new
	}
	// A replayed older set never replaces the live ephemeris or clock
	// (staleReplay); health/URA/alert above already folded freshest-wins.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	if ephChanged {
		// A new ephemeris (new IODE): compute the changeover discontinuities
		// against the outgoing set before replacing it (docs/INTEGRITY.md §3).
		// A clock-only IODC refresh is not a changeover and computes no disco.
		if st.haveEph {
			s.computeDisco(st, eph, clk, recv)
		}
		st.eph, st.iod, st.haveEph = eph, newIOD, true
		st.ephAt = recv       // collector-local apply time for the disco staleness gate
		st.ephRecvAt = f.Recv // forensic stamp for the replay-aware serving cap
	}
	// The clock comes wholly from subframe 1 (af0/af1/af2/Toc/TGD), so it is
	// self-coherent even on a clock-only refresh; residual (recorded): after a
	// >6 h gap an IODE-repeating data set's *ephemeris* still waits for the next
	// IODE change — a distinct, narrower staleness window than the clock one
	// this fixes.
	st.clk, st.haveClk = clk, true
	st.lnavIODC, st.haveLnavIODC = st.sf1.IODC, true
	st.health, st.haveHealth, st.ura = st.sf1.Health, true, st.sf1.URAIndex
	st.accKind, st.accIdx = accURA, st.sf1.URAIndex
	return accepted
}

func (st *svState) markGalileoDummy(at time.Time) {
	st.galileoDummy = true
	st.galileoDummyAt = at
	st.galileoPostDummySHS = false
	st.galileoPostDummySISA = false
}

func (st *svState) setGalileoHealth(shs, dvs int) {
	st.health, st.haveHealth = shs, true
	st.galileoDVS, st.haveGalileoDVS = dvs, true
	if st.galileoDummy {
		st.galileoPostDummySHS = true
		st.clearGalileoDummyAfterStatus()
	}
}

func (st *svState) setGalileoSISA(index int) {
	st.accKind, st.accIdx = accSISA, index
	if st.galileoDummy {
		st.galileoPostDummySISA = true
		st.clearGalileoDummyAfterStatus()
	}
}

func (st *svState) clearGalileoDummyAfterStatus() {
	if st.galileoPostDummySHS && st.galileoPostDummySISA {
		st.galileoDummy = false
	}
}

// markGalileoAlertPage records only a CRC-valid alert page. Its payload is
// reserved, so it is reception and operational-mode evidence, never invented
// health or ephemeris data.
func (s *Store) markGalileoAlertPage(f *ingest.RawFrame) {
	recv := f.LocalRecv()
	sig := 0
	if f.SigID == 5 || f.SigID == 6 {
		sig = 5
	}
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
		s.recordReception(f.GnssID, f.SvID, sig, f.Source, f.ObservationTime())
	}
	key := Key{G: f.GnssID, Sv: f.SvID, Sig: sig}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime())
	if !st.order.accept(f, navAlert) {
		return
	}
	st.galileoAlertAt = recv
}

// applyGalileoAlertPair records a Septentrio page built from the two bands'
// sub-pages as the I/NAV alert page it is, when the collector's own CRC over
// the pair says so, and reports whether it did. It is the same evidence a
// u-blox frame of an alert page gives (applyGalileoINAV): reception and the
// alert, never health, because the payload is reserved.
func (s *Store) applyGalileoAlertPair(f *ingest.RawFrame, page ingest.SBFNavigationPage) bool {
	words, ok := f.SBFNavigationWords()
	if !ok || !svIDInRange(page.System, page.SvID) {
		return false
	}
	_, err := frame.DecodeGalileoINAV(words)
	if !errors.Is(err, frame.ErrGalileoAlertPage) {
		return false
	}
	nav := *f
	nav.GnssID, nav.SvID, nav.SigID, nav.Words = page.System, page.SvID, page.Signal, words
	s.markGalileoAlertPage(&nav)
	s.countDecodeFailure(&nav, kindINAV, err)
	return true
}

func (s *Store) applyGalileoINAV(f *ingest.RawFrame) (accepted bool) {
	w, err := frame.DecodeGalileoINAV(f.Words)
	if err != nil {
		if errors.Is(err, frame.ErrGalileoAlertPage) {
			s.markGalileoAlertPage(f)
		}
		s.countDecodeFailure(f, kindINAV, err)
		return
	}
	// Word type 4 is the only ephemeris word that names its transmitter: the
	// 6-bit SVID (GAL-OS-SIS-ICD-2.2 Table 45) sits inside the CRC-protected
	// nav word, while the SFRBX/GNF1 svId is receiver metadata outside it. A
	// disagreement means the page is internally valid but mis-attributed
	// (header corruption upstream of the CRC'd payload, a firmware quirk, or a
	// hostile feeder under FEDERATION.md's trust model); buffering it would
	// assemble SV A's Cic/Cis/clock into SV B's state. Dropped before any
	// capability or state effect, as the B-CNAV2 PRN gate does. Words 1–3
	// carry no SVID and are matched to word 4 by IODnav at assembly.
	if w.Type == 4 && w.SVID != f.SvID {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "prn_mismatch").Inc()
		}
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "inav").Inc()
	}
	recv := f.LocalRecv() // regression fix
	accepted = true
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
	}

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: 0} // Galileo SV keyed on primary signal
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(w.Type)) {
		return
	}

	// OSNMA presence rides every nominal non-dummy page, whatever the
	// word type — fold it before the per-word-type dispatch below so pages
	// whose word types are otherwise ignored (0, 6-9, spare…) still feed it.
	if w.HasOSNMA && st.order.accept(f, navOSNMA) {
		st.haveOSNMA = true
		st.osnmaLastObserved = recv
		if w.OSNMA != 0 {
			st.osnmaLastLive = recv
		}
	}
	if w.Type == 63 {
		st.markGalileoDummy(recv)
		return
	}
	if w.Type == 3 {
		st.setGalileoSISA(w.SISA)
	}

	// Word types 7–10 carry almanacs for other satellites. A satellite's
	// almanac is the second half of one almanac word joined with the first
	// half of the next, so only this relay's previous almanac word, of the
	// preceding type and within galAlmanacPairWindow on the feeder clock, can
	// complete it.
	if w.Almanac != nil && st.order.accept(f, navAlmanac) {
		relay := gloAlmRelay{f.Source, f.Session, f.SigID}
		prev, ok := st.swapGalAlmanacWord(relay, galAlmWord{w: w, at: f.Recv, local: recv})
		if delta := f.Recv.Sub(prev.at); ok && prev.w.Type+1 == w.Type && delta >= 0 && delta <= galAlmanacPairWindow {
			if a, err := frame.CompleteGalileoAlmanac(prev.w, w); err == nil {
				s.applyGalileoAlmanac(st.key.Sv, a, f.Recv)
			}
		}
	}

	// Word type 5 carries E1B health and BGD (not part of the IODnav-matched
	// ephemeris set); fold its health in as it arrives (docs/CONSTELLATIONS.md
	// §2.2) and refresh the already-assembled clock's TGD without treating this as
	// a new ephemeris (no IODnav change, so no disco recompute). st.galW[5]
	// retains the full decoded word. The E1B DVS is folded beside SHS so the
	// public status can apply GAL-OS-SDD-1.3 Table 6 rather than treating SHS
	// alone as complete health; the E5b pair is consumed by the E5b partial
	// decoder on that signal's own row.
	if w.Type == 5 {
		st.setGalileoHealth(w.Health, w.E1BDVS)
		st.galW[5] = w
		// word 5's GST WN/TOW is the SV's live broadcast time (Table
		// 69), decoded since regression fix but consumed by nothing — cross-check the
		// broadcast GST week against the collector wall clock (the regression fix
		// gate, on the GST axis), so a satellite or spoofer transmitting a
		// wrong GST week surfaces as wn_mismatch instead of being invisible.
		// f.Recv per the WN corresponds to reception time, not drain time.
		st.checkBroadcastWN(f.Recv, gnsstime.SysGalileo, w.WN, 12)
		if st.haveEph && st.galW[1] != nil && st.galW[2] != nil && st.galW[3] != nil && st.galW[4] != nil {
			if _, clk, err := frame.AssembleGalileo(f.SvID, st.galW[1], st.galW[2], st.galW[3], st.galW[4], st.galW[5]); err == nil {
				st.clk.TGD = clk.TGD
			}
		}
		return
	}
	// Word type 10 carries the GST-GPS conversion parameters —
	// outside the IODnav-matched set, folded freshest-wins like word 5's
	// health. (Its almanac fields describe the SVID3 almanac subject, not this
	// transmitter, and are ignored at the decoder.)
	if w.Type == 10 {
		st.foldGGTO(w.GGTOValid, w.A0G, w.A1G, w.T0G, w.WN0G)
		return
	}
	if w.Type < 1 || w.Type > 4 {
		return // only word types 1–4 assemble the ephemeris
	}
	st.galW[w.Type] = w
	if st.galW[1] == nil || st.galW[2] == nil || st.galW[3] == nil || st.galW[4] == nil {
		return
	}

	eph, clk, err := frame.AssembleGalileo(f.SvID, st.galW[1], st.galW[2], st.galW[3], st.galW[4], st.galW[5])
	if err != nil {
		return // words from different IODnav; wait for a consistent set
	}
	newIOD := st.galW[1].IODnav
	if st.haveEph && newIOD == st.iod && eph == st.eph {
		return // same data set, same elements
	}
	// A replayed older set never replaces the live one (staleReplay); word 5's
	// health and the OSNMA/GGTO folds above are per-broadcast and already applied.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	if st.haveEph {
		s.computeDisco(st, eph, clk, recv)
	}
	st.eph, st.clk, st.iod, st.haveEph = eph, clk, newIOD, true
	st.haveClk = true     // this format's ephemeris set always carries the clock
	st.ephAt = recv       // regression fix (collector-local, regression fix)
	st.ephRecvAt = f.Recv // forensic stamp for the replay-aware serving cap
	st.setGalileoSISA(st.galW[3].SISA)
	return accepted
}

// applyGalileoE5b decodes the signal-specific SIS-status subset of E5b I/NAV.
// E5b shares I/NAV page/word framing with E1-B, but word 5 carries separate
// E5b SHS/DVS bits and the OSNMA-shaped field is reserved on E5b. Ephemeris and
// clock application stay deferred because their group-delay semantics require a
// separately capture-validated E5b clock path; status does not need that path.
func (s *Store) applyGalileoE5b(f *ingest.RawFrame) (accepted bool) {
	w, err := frame.DecodeGalileoINAV(f.Words)
	if err != nil {
		if errors.Is(err, frame.ErrGalileoAlertPage) {
			s.markGalileoAlertPage(f)
		}
		s.countDecodeFailure(f, kindINAV, err)
		return
	}
	if w.Type == 4 && w.SVID != f.SvID {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "prn_mismatch").Inc()
		}
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "inav_e5b_status").Inc()
	}
	recv := f.LocalRecv()
	accepted = true
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
		s.recordReception(f.GnssID, f.SvID, 5, f.Source, f.ObservationTime())
	}
	key := Key{G: f.GnssID, Sv: f.SvID, Sig: 5}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime())
	if !st.order.accept(f, int(w.Type)) {
		return
	}
	switch w.Type {
	case 63:
		st.markGalileoDummy(recv)
	case 3:
		st.setGalileoSISA(w.SISA)
	case 5:
		st.setGalileoHealth(w.E5bSHS, w.E5bDVS)
		st.checkBroadcastWN(f.Recv, gnsstime.SysGalileo, w.WN, 12)
	}
	return accepted
}

// applyGalileoFNAV decodes a Galileo E5a F/NAV page and folds it into a SEPARATE per-signal SV
// state keyed on the FRAME'S OWN sigId (Key{Sig: f.SigID}) — the same secondary-signal pattern as
// BeiDou B-CNAV2 (Sig:8), so E5a surfaces as its own name@sigid feed entry instead of overwriting
// the E1-B I/NAV (Sig:0) set. NB: E5b-I (sigId 5) also carries I/NAV, not F/NAV — do not route
// it here. F/NAV carries the same ephemeris as I/NAV on the E5a signal;
// decoding it here is "wire F/NAV" half and produces the cross-signal (I/NAV-vs-F/NAV)
// evidence the P6 integrity pass consumes (docs/CONSTELLATIONS.md §2.2).
//
// regression fix — what "keyed on E5a" actually means, since this header used to claim a fixed Sig:3.
// The dispatch (see the sigId 3||4 arm above) routes BOTH u-blox E5a sigIds here, and the key
// carries whichever arrived: sigId 3 = E5a-I, the data component, is the real-traffic case and
// mints E##@3; sigId 4 = E5a-Q, the PILOT component, would mint a parallel E##@4 entry with its
// own GGTO, broadcast-WN gate and TGD fold. That path is unreachable in practice — E5a-Q is
// dataless, u-blox emits no RXM-SFRBX for it, and a frame mislabelled onto it would have to
// survive the F/NAV CRC-24Q check to get this far — so the sigId-4 arm exists only for
// rawframe-parity with NavType, and choice to keep it stands: a fix pass does not change
// runtime dispatch. If a non-u-blox source ever does deliver sigId 4, the resulting @4 entry is
// a real (if phantom) served entry, which is the tradeoff being accepted here, not an oversight.
// Do not re-litigate this without a live E5a-Q capture — reconciling the comment to the code was
// the decision.
//
// ⚠️ LIGHTLY TESTED ON REAL HARDWARE. First validated 2026-07-12 against a live E5a-I
// stream from a u-blox on capture-station → this collector on collector-host: 136 F/NAV pages decoded with
// ZERO decode errors, and the assembled @3 ephemerides matched the independently-decoded E1-B
// I/NAV (@0) positions bit-for-bit for every SV (E07/E13/…: identical x,y,z, same IODnav) — the
// cross-signal agreement the design wants. Caveats still open: a single receiver over a single
// session (not soaked across many IODnav changeovers / health flips); E5a-Q (sigId 4) is a
// dataless pilot never exercised; the served wn still derives from system time per the regression fix
// week convention (the page-1 GST WN is now decoded and cross-checked → wn_mismatch, regression fix,
// but is not what wn serves); and E5b-I I/NAV (sigId 5) currently serves only
// its status subset, not an independently applied ephemeris/clock.
func (s *Store) applyGalileoFNAV(f *ingest.RawFrame) (accepted bool) {
	w, err := frame.DecodeGalileoFNAV(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindFNAV, err)
		return
	}
	if w.PageType == 63 {
		if !s.projection {
			metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "fnav_dummy").Inc()
		}
		recv := f.LocalRecv()
		accepted = true
		if f.Source != "" {
			s.recordCapability(f, f.GnssID, f.SigID, recv)
		}
		key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
		sh := s.shardFor(key)
		sh.mu.Lock()
		st := sh.m[key]
		if st == nil {
			st = &svState{key: key}
			sh.m[key] = st
		}
		if recv.After(st.lastSeen) {
			st.lastSeen = recv
		}
		st.markSeenBy(f.Source, f.ObservationTime())
		if !st.order.accept(f, int(w.PageType)) {
			return
		}
		st.markGalileoDummy(recv)
		sh.mu.Unlock()
		return
	}
	// regression fix (IODnav-completeness): a right-length frame whose page type is outside the F/NAV
	// nominal set (1..6) is not decode evidence — count it as an error, mirroring the
	// structural-id gate the other decoders use, so a mis-tagged or corrupt E5a frame never
	// installs the durable capability fingerprint or counts as a healthy decode.
	if w.PageType < 1 || w.PageType > 6 {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "fnav").Inc()
		}
		return
	}
	// Page 1 names its transmitter: the 6-bit SVID (GAL-OS-SIS-ICD-2.2 Table
	// 30) is inside the CRC-24Q boundary, the SFRBX/GNF1 svId is not. A page 1
	// whose SVID disagrees with the header is mis-attributed (corrupt header,
	// firmware quirk, hostile feeder) and would stamp another SV's clock,
	// SISA and health onto this @3 entry — dropped before any capability or
	// state effect, mirroring the I/NAV word-4 and B-CNAV2 PRN gates. Pages
	// 2–4 carry no SVID and are matched to page 1 by IODnav at assembly.
	if w.PageType == 1 && w.SVID != f.SvID {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "prn_mismatch").Inc()
		}
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "fnav").Inc()
	}
	recv := f.LocalRecv() // regression fix
	accepted = true
	// record the capability fingerprint only after a structurally valid decode.
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
	}

	// Only the ephemeris/clock pages (1..4) assemble a nav set; almanac pages 5/6 are
	// capability evidence only (like the BeiDou/GLONASS almanac message types, which the
	// dispatch above also decodes-and-drops without folding into the ephemeris).
	if w.PageType > 4 {
		return
	}

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID} // E5a keyed on its own sigId (3 = E5a-I; 4 = E5a-Q, regression fix)
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(w.PageType)) {
		return
	}

	st.fnav[w.PageType] = w
	// Page 1 carries the complete E5a status input: SISA, SHS and DVS. Fold all
	// three together so a maintenance-window DVS=1 cannot appear healthy merely
	// because SHS remains zero.
	if w.PageType == 1 {
		st.setGalileoHealth(w.E5aHS, w.E5aDVS)
		st.setGalileoSISA(w.SISA)
		// regression fix (closing the regression fix F/NAV residual): page 1's live GST WN
		// cross-checks against wall clock on this @3 entry, independently of
		// the I/NAV @0 check — two signals, two broadcast time channels.
		// f.Recv per the WN corresponds to reception time, not drain time.
		st.checkBroadcastWN(f.Recv, gnsstime.SysGalileo, w.WN, 12)
		// BGD(E1,E5a) also rides page 1, but — like I/NAV's word-5 BGD —
		// it is NOT in the IODnav-covered data set (GAL-OS-SIS-ICD-2.2 §5.1.9.2
		// scopes the IODnav to ephemeris, clock correction and SISA), and the
		// same-IODnav assembly below early-returns, so a BGD revision within a
		// data set must fold into the already-assembled clock here, freshest-wins
		// (the I/NAV word-5 TGD-refresh pattern; disco stays immune per 		// TGD-zeroing).
		if st.haveClk {
			st.clk.TGD = w.ClockTGD()
		}
	}
	// Page 4 also carries the GST-GPS conversion parameters, the
	// F/NAV twin of I/NAV word 10 — folded freshest-wins on this @3 entry
	// before (and independent of) assembly, since GGTO is outside the
	// IODnav-covered set.
	if w.PageType == 4 && w.HasGGTO {
		st.foldGGTO(w.GGTOValid, w.A0G, w.A1G, w.T0G, w.WN0G)
	}
	if st.fnav[1] == nil || st.fnav[2] == nil || st.fnav[3] == nil || st.fnav[4] == nil {
		return
	}
	eph, clk, err := frame.AssembleGalileoFNAV(f.SvID, st.fnav[1], st.fnav[2], st.fnav[3], st.fnav[4])
	if err != nil {
		return // pages from different IODnav; wait for a mutually consistent set
	}
	newIOD := st.fnav[1].IODnav
	if st.haveEph && newIOD == st.iod && eph == st.eph {
		return // same data set, same elements, nothing new
	}
	// A replayed older set never replaces the live one (staleReplay); page 1's
	// health/SISA and the GGTO fold above are per-broadcast and already applied.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	if st.haveEph {
		s.computeDisco(st, eph, clk, recv)
	}
	st.eph, st.clk, st.iod, st.haveEph = eph, clk, newIOD, true
	st.haveClk = true     // this format's ephemeris set always carries the clock
	st.ephAt = recv       // regression fix (collector-local, regression fix)
	st.ephRecvAt = f.Recv // forensic stamp for the replay-aware serving cap
	st.accKind, st.accIdx = accSISA, st.fnav[1].SISA
	return accepted
}

// beidouD1GroupDelay is the group delay a single-frequency user of a D1 signal
// applies to the broadcast clock. The clock is referenced to B3I: a B1I user
// subtracts TGD1, and "there is no need to make a further correction for the
// single-frequency B3I user" (BDS-SIS-B3I-1.0 §5.2.4.10).
func beidouD1GroupDelay(sig int, sf1 *frame.BeiDouSubframe) float64 {
	if sig == 4 {
		return 0
	}
	return sf1.TGD1
}

func (s *Store) applyBeiDouD1(f *ingest.RawFrame) (accepted bool) {
	sf, err := frame.DecodeBeiDouD1(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindD1, err)
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "d1").Inc()
	}
	recv := f.LocalRecv() // regression fix
	accepted = true
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
	}

	// B1I is row @0 and B3I row @4. Their D1 subframes 1 to 3 are one message:
	// in the mosaic-G5 capture every B3I subframe 1 to 3 is bit for bit the B1I
	// subframe of the same satellite and second of week (ingest's
	// TestSBFNavigationWordsMatchUblox).
	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(sf.FraID)) {
		return
	}

	switch sf.FraID {
	case 1:
		st.bd1 = sf
		st.checkBroadcastWN(f.Recv, gnsstime.SysBeiDou, sf.WN, 13)
		// apply health/URA/AOD at subframe-1 arrival, BEFORE the toe-changeover
		// gate below, so a SatH1 flip in a re-broadcast subframe 1 (unchanged toe) reaches
		// live state instead of being dropped for up to an hour. DecodeBeiDouD1 verifies
		// every delivered BCH(15,11,1) block before this freshest-wins update. The
		// eph-gated assignment below stays (now a no-op for these).
		st.health, st.haveHealth = sf.Health, true
		st.accKind, st.accIdx = accURA, sf.URAI
		st.aodc, st.aode, st.haveAOD = sf.AODC, sf.AODE, true
		// the broadcast iono set rides subframe 1 (unlike GPS's
		// subframe 4), so it folds freshest-wins here with the other
		// subframe-1 state.
		st.bdsKlobAlpha, st.bdsKlobBeta, st.haveBdsKlob = sf.Alpha, sf.Beta, true
	case 2:
		st.bd2 = sf
	case 3:
		st.bd3 = sf
	default:
		// Subframes 4/5: almanac pages describe other satellites (almanac.go).
		// The almanac is taken from B1I alone. Some subframe 5 pages that B1I
		// sends as reserved filler carry other content on B3I in the same
		// capture, and that content has not been checked against the page layouts.
		if f.SigID == 0 {
			s.applyBeiDouD1Almanac(st, sf, f.Recv, recv)
		}
		return
	}
	if st.bd1 == nil || st.bd2 == nil || st.bd3 == nil {
		return
	}
	eph, clk, err := frame.AssembleBeiDou(f.SvID, st.bd1, st.bd2, st.bd3)
	if err != nil {
		return
	}
	clk.TGD = beidouD1GroupDelay(f.SigID, st.bd1)
	// BeiDou has no single issue-of-data across subframes; key the changeover on
	// the ephemeris reference time toe.
	newIOD := int(eph.Toe)
	if st.haveEph && newIOD == st.iod {
		// the adjacent triplet can carry a revised clock epoch,
		// polynomial, or group delay without changing the orbital TOE.
		// Assembly has already checked +6/+6 SOW coherence (including rollover).
		// Leave orbital freshness and discontinuities attached to the orbit.
		if (!st.haveClk || clk != st.clk) && s.acceptSet(st, f, st.ephRecvAt) {
			st.clk, st.haveClk = clk, true
		}
		return
	}
	// A replayed older set never replaces the live one (staleReplay); subframe
	// 1's health/URA/AOD above are per-broadcast and already applied.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	if st.haveEph {
		s.computeDisco(st, eph, clk, recv)
	}
	st.eph, st.clk, st.iod, st.haveEph = eph, clk, newIOD, true
	st.haveClk = true     // this format's ephemeris set always carries the clock
	st.ephAt = recv       // regression fix (collector-local, regression fix)
	st.ephRecvAt = f.Recv // forensic stamp for the replay-aware serving cap
	st.health, st.haveHealth = st.bd1.Health, true
	st.accKind, st.accIdx = accURA, st.bd1.URAI
	st.aodc, st.aode, st.haveAOD = st.bd1.AODC, st.bd1.AODE, true
	return accepted
}

func (s *Store) applyBeiDouBCNAV2(f *ingest.RawFrame) (accepted bool) {
	m, err := frame.DecodeBeiDouBCNAV2(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindBCNAV2, err)
		return
	}
	// regression fix/every B-CNAV2 message carries the satellite's own PRN
	// inside the CRC-24Q boundary — BDS-SIS-B2a-1.0 Figure 6-1 (frame
	// structure: PRN is the leading 6 bits, and "PRN, MesType, SOW, and
	// message data participate in the CRC calculation") — while the SFRBX
	// svId is receiver metadata outside it. §7.1 defines PRN as a 6-bit
	// unsigned integer with effective value 1–63. A disagreement means the
	// frame is internally valid but mis-attributed (header corruption
	// upstream of the CRC'd payload, a firmware quirk, or a hostile feeder
	// under FEDERATION.md's trust model) — accepting it would attach SV A's
	// ephemeris/clock/health to SV B's state, a silent wrong answer that
	// fires false discos on the victim SV. Dropped before any
	// capability/state effect. PRN 0 is outside §7.1's effective range and
	// never a legitimate broadcast, so the degenerate PRN == svId == 0
	// crafted-frame match is rejected under the same label (regression fix —
	// BeiDou has no svId ingest envelope, so equality alone would pass it).
	// (GPS CNAV's PRN field deserves the same guard — cross-referenced for
	// the next GPS pass.)
	if m.PRN == 0 || m.PRN != f.SvID {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "prn_mismatch").Inc()
		}
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "bcnav2").Inc()
	}
	recv := f.LocalRecv() // regression fix
	accepted = true
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
	}

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: f.SigID}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(m.MesType)) {
		return
	}

	// the per-signal integrity flag block (DIF/SIF/AIF(B2a) + SISMAI)
	// rides every message type this decoder parses (Figures 6-3…6-10), and HS
	// rides every type but 10 — fold both freshest-wins at arrival, BEFORE any
	// assembly gating (the regression fix discipline: these are per-broadcast state,
	// outside every IODE/IODC-scoped data set). Restricted to the decoded
	// types: an unparsed MesType leaves m's flag fields zero, and folding
	// those would fabricate a "flags clear" observation.
	//
	// regression fix — recorded so future passes stop re-flagging it: MT31/32/33
	// (almanac/EOP/BGTO, Figures 6-6/6-7/6-8) carry the SAME DIF/SIF/AIF/SISMAI
	// block, and this switch deliberately does NOT fold from them. That is the
	// regression fix rule, not an oversight: those types are not structurally decoded
	// here, so folding them would mean either fabricating zeros or growing new
	// decode scope. The cost is bounded to seconds — §6.2.3 guarantees types 10
	// and 11 "shall be broadcast continuously together" (each carrying this
	// flag block; the broadcast order of everything else may be dynamically
	// adjusted, and no MT30 cadence is specified anywhere in the ICD — regression fix),
	// so a flag flip is picked up on the next 10/11. Fold 31/32/33 in only
	// if/when their bodies are decoded (almanac support).
	switch m.MesType {
	case 10, 11, 30, 34, 40:
		if st.order.accept(f, navFlags) {
			st.bdsDIF, st.bdsSIF, st.bdsAIF, st.bdsSISMAI, st.haveBdsFlags = m.DIF, m.SIF, m.AIF, m.SISMAI, true
		}
	}
	switch m.MesType {
	case 11, 30, 34, 40:
		// The MT30/34/40 fold closes the regression fix rider: previously only MT11's
		// HS reached st.health, so an HS flip was invisible until the next
		// MT11 (a seconds-scale window, §6.2.3 — but a free fix while here).
		if st.order.accept(f, navHealth) {
			st.health, st.haveHealth = m.HS, true
		}
	}

	switch m.MesType {
	case 10:
		st.bc10 = m
		st.checkBroadcastWN(f.Recv, gnsstime.SysBeiDou, m.WN, 13)
	case 11:
		st.bc11 = m
	case 30:
		if st.order.accept(f, navClock) {
			st.bcClk = m
			st.bcClkReceipt = productReceipt{local: recv, feeder: f.Recv}
		}
		// the carried data-set property is the TRACKED signal's (B2a
		// data component, sigId 8) full group delay, eq. 7-5's TGD_B2ap +
		// ISC_B2ad (BDS-SIS-B2a-1.0 §7.6.2, Table 7-6) — TGD_B2ap alone is
		// the pilot component's eq. 7-4 correction. both addends are
		// MT30 fields broadcast ALONGSIDE the IODC-scoped clock set, not
		// themselves IODC-scoped — §7.4.2 binds IODC to "a set of clock
		// correction parameters", and that set is Table 7-5's toc/a0/a1/a2
		// block; Table 7-6 (TGD_B1Cp/TGD_B2ap/ISC_B2ad) carries no
		// issue-of-data statement at all. The carry below therefore keys on the
		// VALUE changing, not on IODC — so an ISC-only revision is still a
		// legitimate tgdRefresh, and nothing here may be cached against IODC.
		st.bcTGD, st.haveBcTGD = m.TGDB2ap+m.ISCB2ad, true
		st.bcTGDReceipt = productReceipt{local: recv, feeder: f.Recv}
		// MT30 is the BDGIM carrier; fold the coefficient set
		// freshest-wins so it is served/persisted rather than dropped.
		st.bdgim, st.haveBDGIM = m.BDGIM, true
	case 34:
		if st.order.accept(f, navClock) {
			st.bcClk = m
			st.bcClkReceipt = productReceipt{local: recv, feeder: f.Recv}
		}
		// fold the BDT-UTC set at MT34 arrival (freshest-wins, before
		// the pair-completion gate below — the set is valid whether or not a
		// 10/11 ephemeris ever assembles). Copied so the stored set does not
		// alias the assembly buffer.
		u := m.UTC
		st.bdtUTC = &u
		// fold the SISAIoc raw indices freshest-wins. MT34 carries no
		// SISAIoe, so the packed index keeps the last-known oe component (the
		// accSISAIRaw packing doc) rather than zeroing it on every MT34.
		oe := 0
		if st.accKind == accSISAIRaw {
			oe = st.accIdx >> 11
		}
		if st.order.accept(f, navAccuracy) {
			st.accKind, st.accIdx = accSISAIRaw, oe<<11|m.SISAIocb<<6|m.SISAIoc1<<3|m.SISAIoc2
		}
	case 40:
		// MT40 builds no ephemeris/clock state for the transmitter, but its
		// SISAI block is the only carrier of SISAIoe; its midi almanac
		// describes the satellite PRNa.
		oc := st.accIdx & 0x7ff
		if st.order.accept(f, navAccuracy) {
			oc = m.SISAIocb<<6 | m.SISAIoc1<<3 | m.SISAIoc2
		}
		st.accKind, st.accIdx = accSISAIRaw, m.SISAIoe<<11|oc
		if m.Almanac != nil {
			s.applyBeiDouAlmanac(almanacSourceBeiDouBCNAV2, st.key.Sv, m.Almanac, f.Recv)
		}
		return
	default:
		return // types 31/32/33 (almanac/EOP/BGTO) not consumed here
	}
	if st.bc10 == nil || st.bc11 == nil {
		return
	}
	eph, clk, clkOK, err := frame.AssembleBeiDouBCNAV2(f.SvID, st.bc10, st.bc11, st.bcClk)
	if err != nil {
		return // types 10/11 not broadcast-adjacent (a stale clock no longer fails assembly)
	}
	// an MT34 clock has no TGD_B2ap field. Carry the most recently
	// decoded MT30 value as the quasi-static data-set property; until MT30 has
	// ever arrived, keep its provenance unknown rather than treating zero as
	// decoded. A later same-IODC MT30 is therefore an actionable TGD refresh.
	nextClkHasTGD := st.clkHasBcTGD
	if clkOK {
		nextClkHasTGD = st.bcClk.MesType == 30 || st.haveBcTGD
		if nextClkHasTGD {
			clk.TGD = st.bcTGD
		}
	}
	// an ephemeris changeover (IODE) and a clock changeover (IODC) are
	// independent events. Gating the whole update on IODE (as before) silently
	// dropped legitimate same-IODE clock refreshes (a new af0/af1/af2 under the
	// same ephemeris) forever, since the function returned before ever reaching
	// the st.clk assignment below. disco stays keyed on IODE alone (an ephemeris
	// changeover is what "disco" measures); a clock-only refresh must still
	// update st.clk so served af0/af1/af2 don't run stale between IODE changes.
	//
	// When the assembler dropped the cached type-30/34 as stale (clkOK false),
	// the returned clock is the zero model, not a decoded one: keep serving the
	// previously applied clock (BeiDou clock and ephemeris changeovers are
	// independent, so the old af0/af1/af2 remain the best estimate until a fresh
	// type-30/34 decodes), skip the time-disco (there is no fresh clock to
	// difference against — absent, not zero), and do not latch the stale
	// message's IODC as applied (a later fresh type-30 carrying that IODC must
	// still be recognized as a change).
	ephChanged := !st.haveEph || st.bc10.IODE != st.iod || eph != st.eph
	clkChanged := clkOK && (!st.haveBcIOD || st.bcClk.IODC != st.bcIODC)
	tgdRefresh := clkOK && nextClkHasTGD && (!st.clkHasBcTGD || clk.TGD != st.clk.TGD)
	if !ephChanged && !clkChanged && !tgdRefresh {
		return
	}
	// A replayed older set never replaces the live ephemeris, clock or group
	// delay (staleReplay); the per-message flags above are already folded.
	if !s.acceptSet(st, f, st.ephRecvAt) {
		return
	}
	if !clkOK {
		clk = st.clk
	}
	if ephChanged && st.haveEph {
		// The orbit half of the discontinuity is measured at every ephemeris
		// changeover; only the time half needs a coherent decoded clock on both
		// sides with the same group-delay provenance. Gating the whole call on
		// the clock left the previous changeover's orbit_disco_m served, with a
		// growing age, through every changeover whose cached type-30/34 had gone
		// stale — exactly the GPS CNAV path's split (applyGPSCNAV).
		s.computeDisco(st, eph, clk, recv)
		if !clkOK || !st.haveClk || st.clkHasBcTGD != nextClkHasTGD {
			// A clock comparison across a stale or absent clock, or differing TGD
			// provenance, would turn an unknown group delay into a false clock jump.
			st.timeDiscoValid = false
		}
	}
	if ephChanged {
		st.eph, st.iod, st.haveEph = eph, st.bc10.IODE, true
		st.ephAt = recv       // regression fix (collector-local, regression fix)
		st.ephRecvAt = f.Recv // replay-aware orbital serving cap
	}
	st.clk = clk
	if clkOK {
		if clkChanged {
			st.clockReceipt = st.bcClkReceipt
		}
		if tgdRefresh {
			st.groupDelayReceipt = st.bcTGDReceipt
		}
		st.bcIODC, st.haveBcIOD = st.bcClk.IODC, true
		st.clkHasBcTGD = nextClkHasTGD
		st.haveClk = true // regression fix family: af0/af1/af2 serve only once a type-30/34 has decoded
	}
	// Health is NOT re-folded from st.bc11 here : the arrival-time
	// freshest-wins fold above already applied this frame's HS, and re-applying
	// the buffered type-11's HS at pair completion could overwrite a fresher
	// HS from an intervening type-30/34/40 with a stale value.
	return accepted
}

func (s *Store) applyGLONASS(f *ingest.RawFrame) (accepted bool) {
	// the frame's svId must be a real GLONASS slot number 1..24
	// (GLO-ICD-5.1 §5.1: three planes of 8, slots 1…24). u-blox delivers SFRBX
	// for a GLONASS satellite whose slot is NOT yet identified with svId 255
	// (UBX-PROTOCOL — slot resolution requires decoding the very strings being
	// forwarded), and nothing downstream re-checks identity: accepting it
	// fabricates SV "R255", and because EVERY unknown-slot satellite aliases
	// into that one key, two such satellites tracked simultaneously (a
	// cold-start norm) interleave strings 1/2/3 within the 8 s frame window and
	// can assemble a cross-SV chimera state vector that the regression fix guard cannot
	// catch (it bounds time, not identity — and identity is exactly what svId
	// 255 has erased). Park such frames under their own metric label (the
	// regression fix/navic_deferred idiom); recovering them by decoding string 4's
	// broadcast slot `n` (Table 4.6 bits 11–15) is a possible future
	// enhancement, not attempted here.
	if f.SvID < 1 || f.SvID > 24 {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "glo_unknown_slot").Inc()
		}
		return
	}
	// freqId must encode a real FDMA channel k = freqId − 7 ∈ [−7, +6]
	// (GLO-ICD-5.1 §3.3.1.1). It is receiver metadata, not Hamming-protected
	// string content, so a corrupt SFRBX byte or crafted push frame otherwise
	// stores an impossible channel as ephemeris identity with no error. Same
	// boundary rule as the slot guard above.
	if f.FreqID < 0 || f.FreqID > 13 {
		if !s.projection {
			metrics.DecodeErrorsTotal.WithLabelValues(gnssIDLabel(f.GnssID), "glo_bad_freq").Inc()
		}
		return
	}
	str, err := frame.DecodeGLONASSString(f.Words)
	if err != nil {
		s.countDecodeFailure(f, kindGLO, err)
		return
	}
	if !s.projection {
		metrics.DecodeTotal.WithLabelValues(gnssIDLabel(f.GnssID), "glo").Inc()
	}
	// regression fix — TWO clock domains in this function, deliberately:
	//   recv (collector-local) — staleness/expiry/disco-age math (lastSeen,
	//   gloEphAt, discoAt, almanac-slot recency): elapsed time against this
	//   host's own clock, immune to feeder skew and spool-replay rewinds.
	// f.Recv (feeder stamp) — the regression fix/regression fix frame-coherence windows
	//   (gloS1At..gloS4At, gloAlmPending.at): those guard BROADCAST adjacency of
	//   tag-less strings, and only the feeder's stamp preserves the on-air
	//   spacing. A spool replay (or a feeder draining a backlog burst) delivers
	//   strings milliseconds apart on the collector clock, so a local-clock
	//   window would pass strings from DIFFERENT frames across a tb changeover
	//   and assemble a chimera (X new, Y/Z old — AssembleGLONASS has no
	//   cross-string tb tag to catch it), firing a phantom multi-thousand-km
	//   orbit-disco. Feeder stamps from one station are self-consistent, which
	//   is all adjacency needs; the cross-station-skew wrong-REJECT this keeps
	//   is the conservative failure for an integrity monitor, the wrong-ACCEPT
	//   is not.
	recv := f.LocalRecv()
	accepted = true
	if f.Source != "" {
		s.recordCapability(f, f.GnssID, f.SigID, recv)
		if f.SigID == 2 {
			// An L2OF string folds into the satellite's one decoded entry below.
			// The band keeps a reception row of its own, as a Septentrio's L2
			// page gives it, so the signals counted do not depend on the receiver.
			s.recordReception(f.GnssID, f.SvID, 2, f.Source, f.ObservationTime())
		}
	}

	key := Key{G: f.GnssID, Sv: f.SvID, Sig: 0}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	st := sh.m[key]
	if st == nil {
		st = &svState{key: key}
		sh.m[key] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	st.markSeenBy(f.Source, f.ObservationTime()) // observation age survives replay
	if !st.order.accept(f, int(str.Number)) {
		return
	}

	// fold the ℓn fast malfunction flag from whichever string carried it
	// (3/5/7/9/11/13/15 — 7 of 15, so it refreshes about every other string, the
	// ICD's intended ≤10 s path, ahead of the 30 s Bn cadence). Health is claimed
	// (haveHealth) from ℓn alone only when it FLAGS a malfunction: ℓn=1 is a
	// definite broadcast statement worth serving immediately even before string 2
	// decodes, while ℓn=0 before any Bn would claim "health OK" off half the
	// Table 5.1 evidence — wait for Bn there (regression fix discipline). Once health is
	// claimed, every ℓn refresh rebuilds the packed value so a cleared flag
	// propagates too.
	if str.LnKnown && st.order.accept(f, navHealth) {
		st.gloLn = str.Ln
		if st.haveHealth || str.Ln != 0 {
			st.health = st.gloBn | st.gloLn<<gloLnShift
			st.haveHealth = true
		}
	}
	if f.SigID == 2 && (str.Number == 2 || str.LnKnown && st.haveHealth) {
		st.gloL2Health = true // this band has delivered Bn or a counted ℓn
	}

	// Immediate-data strings 1–4 are buffered per relay (svState.gloFrames):
	// the frame-window check below compares feeder stamps, which are only
	// mutually comparable within one (source, session, signal).
	relay := gloAlmRelay{f.Source, f.Session, f.SigID}
	var buf *gloFrameBuf
	switch {
	case str.Number >= 1 && str.Number <= 4:
		buf = st.gloFrameBuffer(relay, recv)
		buf.s[str.Number], buf.at[str.Number], buf.local = str, f.Recv, recv // feeder stamp: broadcast adjacency (regression fix, above)
		if str.Number == 2 {
			st.gloBn = str.Health // raw 3-bit Bn; only the MSB is the malfunction flag
			st.health, st.haveHealth = st.gloBn|st.gloLn<<gloLnShift, true
		}
	case str.Number == 5: // time string: carries the frame day-number NA
		if na, err := frame.DecodeGLONASSFrameNA(f.Words); err == nil {
			s.setGloNA(na)
		}
		return
	case str.Number >= 6 && str.Number <= 14 && str.Number%2 == 0: // first of an almanac pair
		// Buffered per relay (see svState.gloAlmPending); f.Recv is the feeder
		// stamp for broadcast adjacency (regression fix, above), recv the collector
		// clock for aging out a relay whose mate never arrives.
		st.bufferGloAlmFirst(relay, str.Number, f.Words, f.Recv, recv)
		if str.Number == 6 {
			st.gloFrameBaseSlot = 0 // new frame's first almanac; base slot set on pairing
		}
		return
	case str.Number >= 7 && str.Number <= 15 && str.Number%2 == 1: // second of an almanac pair
		// require the odd string within one frame window of its even mate. Without
		// it, a stale even string (from a fade a frame or more ago) pairs with a later
		// frame's odd string — but strings 6/7 of different frames describe DIFFERENT
		// subject satellites, so the merge is a chimera almanac stored under the wrong slot.
		// Require ordered broadcast receipts from the same receiver session
		// and signal : only this relay's own buffered even string is
		// a candidate, so another station's (or the other band's) pending pair
		// is left untouched. Replay queue time cannot establish adjacency;
		// negative feeder-time deltas are not reordered or paired. The entry is
		// consumed either way — a mismatched odd string from the SAME relay
		// means its even mate is stale (a lost string), exactly as before.
		first, pending := st.gloAlmPending[relay]
		if !pending {
			return
		}
		delete(st.gloAlmPending, relay)
		delta := f.Recv.Sub(first.at)
		if str.Number == first.number+1 && delta >= 0 && delta <= glonassFrameWindow {
			// in frame 5 (base slot ≥ 21), strings 14/15 carry B1/B2/KP UT1/leap
			// data, not almanac — decoding them as an almanac pair stores garbage (a stable
			// misread of B1's bits) under a wrong slot, flip-flopping that slot every
			// superframe. Skip the pair there; frames 1–4 (base 1..16) pair normally, and an
			// unknown base (string 6 lost) conservatively still pairs (the slot-range guard
			// in applyGloAlmanac remains the backstop).
			if !(first.number == 14 && st.gloFrameBaseSlot >= 21) {
				slot := s.applyGloAlmanac(st.key.Sv, first.words, f.Words, f.Recv, recv)
				if first.number == 6 && slot > 0 {
					st.gloFrameBaseSlot = slot
				}
			}
		}
		return
	default:
		return
	}
	if buf.s[1] == nil || buf.s[2] == nil || buf.s[3] == nil {
		return
	}
	// strings 1/2/3 are coherent only within one ~30s frame (broadcast order
	// 1,2,3, each ~2s apart); reassembling on every arrival with no temporal guard
	// mixes epochs at every tb changeover (a fresh string arriving pairs with the
	// other two still-cached, up-to-30-minutes-old strings). Gate on all three
	// having arrived within one frame window of each other — this relay's own
	// three, whose feeder stamps are mutually comparable.
	oldest, newest := buf.at[1], buf.at[1]
	for _, t := range []time.Time{buf.at[2], buf.at[3]} {
		if t.Before(oldest) {
			oldest = t
		}
		if t.After(newest) {
			newest = t
		}
	}
	if newest.Sub(oldest) > glonassFrameWindow {
		return
	}
	// string 4 (τn/Δτn) belongs to the same immediate-data frame as
	// strings 1–3 (broadcast order 1,2,3,4, ~2 s apart). Include it only when it
	// falls inside the same frame window — a stale string 4 from a previous
	// frame must not pair with fresh strings 1–3, exactly the regression fix rule. When
	// excluded the set assembles clockless (ClockKnown false) and the clock
	// arrives ~2 s later when string 4 completes the frame and reassembles.
	s4 := buf.s[4]
	if s4 != nil {
		lo, hi := oldest, newest
		if buf.at[4].Before(lo) {
			lo = buf.at[4]
		}
		if buf.at[4].After(hi) {
			hi = buf.at[4]
		}
		if hi.Sub(lo) > glonassFrameWindow {
			s4 = nil
		}
	}
	// The FDMA channel is the assembling relay's own tag, like its strings.
	eph, err := frame.AssembleGLONASS(f.SvID, f.FreqID, buf.s[1], buf.s[2], buf.s[3], s4)
	if err != nil {
		return
	}
	// Data-set replacement is ordered by forensic reception time (staleReplay):
	// a set received more than the live skew tolerance before the applied one
	// is a spool replay and must not regress the served set, re-stamp gloTbAt
	// or gloEphRecvAt, difference a disco with the sides reversed, or complete a
	// deferred time-disco with a day-old clock whose tb index happens to match.
	if !s.acceptSet(st, f, st.gloEphRecvAt) {
		return
	}
	// A same-tb reassembly without string 4 (every frame's string 3 arrives
	// ~28 s after the previous frame's string 4) describes the same broadcast
	// set as the clocked one it replaces: same tb ⇒ same τn/Δτn, so carry the
	// known clock forward instead of degrading the set to clockless. A string 4
	// lost right before a changeover then still leaves the outgoing set clocked,
	// and the time-disco for that changeover stays computable. Never carried
	// across a tb change — the new tb's clock is unknown until its string 4.
	if st.haveGloEph && eph.Tb == st.gloEph.Tb && !eph.ClockKnown && st.gloEph.ClockKnown {
		eph.TauN, eph.DeltaTauN, eph.ClockKnown = st.gloEph.TauN, st.gloEph.DeltaTauN, true
	}
	// compute the orbit/time discontinuity across a tb changeover before replacing
	// the outgoing set — the same integrity metric the Kepler family gets from computeDisco.
	// An identical tb (e.g. an L2OF string re-assembling the same set, regression fix) is not a
	// changeover and does no disco work.
	if st.haveGloEph && eph.Tb != st.gloEph.Tb {
		s.computeGloDisco(st, eph, recv)
	}
	// complete a deferred time-disco once the incoming set's clock (string 4)
	// arrives for the tb we recorded at the changeover.
	if st.discoPendClk && eph.ClockKnown && eph.Tb == st.discoPendTb {
		tkOld := gnsstime.EphAgeDay(eph.Tb, st.discoOldTb)
		oldOff := st.discoOldTau - st.discoOldGamma*tkOld
		if d := math.Abs(eph.TauN-oldOff) * 1e9; finite(d) {
			st.timeDiscoNs = d
			st.timeDiscoValid = true
			st.discoAt = recv
		}
		st.discoPendClk = false
	}
	// stamp gloTbAt only when the tb VALUE changes (or on the first
	// set) — a same-tb reassembly refreshes gloEphAt (reception is live) but
	// must NOT refresh gloTbAt, which is exactly what lets it see through a
	// frozen-tb fault. The IsZero arm only backfills a state that somehow has
	// an ephemeris without a stamp (defensive; Apply always sets both).
	// the stamp is the FORENSIC f.Recv, not the collector clock — a
	// spool drain replaying a frozen-tb episode into an expired (re-created) SV
	// entry would otherwise mint a fresh collector-time gloTbAt for a tb that
	// actually changed a day ago, and serve day-old positions for up to 60 min
	// while gloEphRecvAt (refreshed by the drain's recent same-tb frames)
	// passes the regression fix gate. Live reception is unaffected: f.Recv ≈ the
	// collector clock when frames arrive as broadcast.
	if !st.haveGloEph || eph.Tb != st.gloEph.Tb || st.gloTbAt.IsZero() {
		st.gloTbAt = f.Recv
	}
	st.gloEph, st.haveGloEph = eph, true
	st.gloFreqID = f.FreqID  // the relay whose strings assembled
	st.gloEphAt = recv       // collector-local, as ephAt
	st.gloEphRecvAt = f.Recv // forensic stamp for the replay-aware serving gate
	return accepted
}

// gloDiscoMaxTk bounds the broadcast-time distance |tb_new − tb_old|
// over which a GLONASS disco is computed at all: 60 min is the maximum routine
// tb update interval (GLO-ICD-5.1 Table 4.3 — P1 announces 30/45/60 min), so a
// larger gap means changeovers were MISSED (a reception gap), and the outgoing
// model would be extrapolated far past its validity with error charged to
// orbit_disco_m as a phantom jump. Past the bound the disco is absent (never a
// sentinel) — the staleness detectors (eph_aged / position_unknown) already
// cover gaps; disco measures broadcast continuity, which is only defined
// between ADJACENT sets.
const gloDiscoMaxTk = 60 * time.Minute

// computeGloDisco records the orbit/time discontinuity across a GLONASS tb changeover
// , mirroring computeDisco for the Kepler family. the position
// difference is taken at the changeover MIDPOINT (tb_old + tk/2 = tb_new − tk/2),
// not at the incoming tb — the GLONASS immediate set is characterized by the ICD
// only ~±15 min around its own tb (§4.4), so differencing at the new tb propagated
// the outgoing set to twice its validity and charged the simplified model's
// extrapolation error (J₂-only gravity, constant luni-solar) to orbit_disco_m
// against the same 1.45 m warn band the sub-metre-continuity Kepler family uses.
// At the midpoint each side extrapolates only half the update interval — within
// the span each set is the current set for — while a genuine upload discontinuity
// still dominates the difference at any common epoch. The clock difference stays
// at the incoming tb (both clock models are linear; τn_new is exact there), and
// both metrics share the gloDiscoMaxTk adjacency gate. Clock-gate mechanism,
// stated precisely (validation correction): the γn·tk drift term itself
// is the CORRECT evaluation and cancels against the new model's drift to first
// order — what grows with tk is the drift ERROR δγ·tk, and γn's quantization
// alone (LSB 2⁻⁴⁰, Table 4.5 ≈ 9.1e-13) contributes ≈3.3 ns per hour, at the
// 2.5 ns warn band within one hour — so unbounded tk would still pollute the
// jump metric even with perfect broadcast values. Remaining calibration
// (whether routine changeovers still cross 1.45 m at the midpoint) needs a live
// multi-hour GLONASS capture — none exists in-tree; recorded in the fix log.
// Other guards match computeDisco: the outgoing set must be fresher than
// discoTrustAge by wall clock (which cannot wrap, regression fix), and both propagations
// must be finite; time-disco is skipped (only) when either side lacks a decoded
// clock (ClockKnown false), mirroring the regression fix B-CNAV2 handling. Called before
// st.gloEph is replaced, with the shard lock held. Reuses
// st.orbitDisco*/timeDisco*/discoAt so the feed and detector consume it unchanged.
func (s *Store) computeGloDisco(st *svState, newEph glonass.Ephemeris, now time.Time) {
	// regression fix (as computeDisco): compute into locals; publish in one trailing
	// block of plain assignments. A panic in glonass.Propagate (the RK4 is the
	// GLONASS apply path's panic-capable code) then leaves the record exactly
	// as the previous changeover published it — never half-written.
	var (
		orbitDisco, timeDiscoNs         float64
		orbitDiscoOK, timeDiscoOK       bool
		pendClk                         bool
		pendTb, oldTau, oldGamma, oldTb float64
	)
	// publish is the ONLY writer to st. A deferred time-disco pending from an
	// OLDER changeover is obsolete at any new one (its old-clock snapshot
	// describes a set two generations back) — every path clears it unless this
	// changeover itself defers (regression fix hygiene; the tb match alone already
	// made a wrong completion unlikely, this makes it structural).
	publish := func() {
		st.discoAt = now
		st.orbitDisco, st.orbitDiscoValid = orbitDisco, orbitDiscoOK
		st.timeDiscoNs, st.timeDiscoValid = timeDiscoNs, timeDiscoOK
		st.discoPendClk = pendClk
		if pendClk {
			st.discoPendTb = pendTb
			st.discoOldTau, st.discoOldGamma, st.discoOldTb = oldTau, oldGamma, oldTb
		}
	}
	if st.gloEphAt.IsZero() || now.Sub(st.gloEphAt) >= discoTrustAge {
		publish()
		return
	}
	// The day-wrapped broadcast-time distance from the outgoing tb to the incoming tb.
	tkOld := gnsstime.EphAgeDay(newEph.Tb, st.gloEph.Tb)
	if math.Abs(tkOld) > gloDiscoMaxTk.Seconds() {
		publish() // non-adjacent sets (missed changeovers): disco undefined, absent
		return
	}
	// difference at the midpoint — outgoing forward tk/2, incoming backward tk/2.
	oldPos, e1 := glonass.Propagate(st.gloEph, tkOld/2)
	newPos, e2 := glonass.Propagate(newEph, -tkOld/2)
	if e1 == nil && e2 == nil {
		if d := newPos.Sub(oldPos).Norm(); finite(d) {
			orbitDisco, orbitDiscoOK = d, true
		}
	}
	// Time-disco: difference the two SV clock corrections at the common epoch (the new tb).
	// The old model evaluated at the new tb is τn − γn·(tb_new − tb_old); the new model at
	// its own tb is τn (the γ term vanishes). The outgoing set must carry a clock to compare
	// against; otherwise time-disco is genuinely unknowable and skipped (the regression fix rule).
	if st.gloEph.ClockKnown {
		if newEph.ClockKnown {
			oldOff := st.gloEph.TauN - st.gloEph.GammaN*tkOld
			if d := math.Abs(newEph.TauN-oldOff) * 1e9; finite(d) {
				timeDiscoNs, timeDiscoOK = d, true
			}
		} else {
			// The incoming set is clockless at the changeover (string 4 not yet in
			// this frame): retain the outgoing clock and defer the time-disco until
			// string 4 completes the same-tb set.
			pendClk = true
			pendTb = newEph.Tb
			oldTau, oldGamma, oldTb = st.gloEph.TauN, st.gloEph.GammaN, st.gloEph.Tb
		}
	}
	publish()
}

// setGloNA records the frame day-number NA (the day the almanac elements refer to),
// validated against its ICD range (1..1461 days within the four-year interval).
func (s *Store) setGloNA(na int) {
	if na < 1 || na > 1461 {
		return
	}
	s.gloAlmMu.Lock()
	s.gloNA = na
	s.gloAlmMu.Unlock()
}

// gloAlmRelay identifies one receiver stream whose feeder stamps are mutually
// comparable: the regression fix broadcast-adjacency windows only hold within one
// (source, session, signal) — a different station, a rebooted feeder, or the
// other band of one receiver is a separate relay for pairing purposes.
type gloAlmRelay struct {
	source, session string
	sig             int
}

// gloAlmPendingPair is a buffered even almanac string awaiting its odd mate.
type gloAlmPendingPair struct {
	words  []uint32
	number int
	// at is the feeder stamp (broadcast adjacency, regression fix/regression fix); local is the
	// collector clock, used only to age out relays that never sent the mate.
	at, local time.Time
}

// gloAlmPendingMax caps buffered even strings per SV so a feeder that mints a
// new session every reconnect (or an adversarial one) cannot grow the map
// without bound: a real deployment has a handful of stations × ≤2 bands hearing
// one SV, so 16 relays is generous; beyond it the oldest (collector clock)
// entry is evicted, which only costs that relay one almanac pair. Engineering
// bound, not a spec value.
const gloAlmPendingMax = 16

// gloAlmPendingStale ages out a buffered even string whose odd mate never came
// on the COLLECTOR clock: on air the mate follows 2 s later (GLO-ICD-5.1 §4.3.1)
// and even a spool-replay burst delivers both within milliseconds, so a minute
// of local silence means the mate was lost. Deliberately far wider than the
// feeder-time glonassFrameWindow so a network stall between the two strings
// (feeder stamps still adjacent) does not lose the pair. Engineering bound.
const gloAlmPendingStale = time.Minute

// gloFrameBuf is one relay's immediate-data string buffer: strings 1–4 of the
// frame it is currently hearing, each with the feeder stamp that establishes
// broadcast adjacency (the frame-window check runs over these alone), and the
// collector clock of the last write, used only to age out a relay that went
// quiet. Bounded per SV like gloAlmPending (gloAlmPendingMax/gloAlmPendingStale).
type gloFrameBuf struct {
	s     [5]*frame.GLONASSString // indexed by string number 1..4; [0] unused
	at    [5]time.Time            // feeder stamps, same indexing
	local time.Time
}

// gloFrameBuffer returns relay's immediate-data buffer, creating it on first
// use and applying the same eviction policy as bufferGloAlmFirst: relays silent
// for gloAlmPendingStale on the collector clock are dropped, and at capacity the
// oldest relay is evicted. Caller holds the SV's shard lock.
func (st *svState) gloFrameBuffer(relay gloAlmRelay, local time.Time) *gloFrameBuf {
	if st.gloFrames == nil {
		st.gloFrames = make(map[gloAlmRelay]*gloFrameBuf, 2)
	}
	for k, b := range st.gloFrames {
		if k != relay && local.Sub(b.local) > gloAlmPendingStale {
			delete(st.gloFrames, k)
		}
	}
	buf, present := st.gloFrames[relay]
	if present {
		return buf
	}
	if len(st.gloFrames) >= gloAlmPendingMax {
		var oldest gloAlmRelay
		var oldestAt time.Time
		first := true
		for k, b := range st.gloFrames {
			if first || b.local.Before(oldestAt) {
				oldest, oldestAt, first = k, b.local, false
			}
		}
		delete(st.gloFrames, oldest)
	}
	buf = &gloFrameBuf{}
	st.gloFrames[relay] = buf
	return buf
}

// bufferGloAlmFirst stores relay's even almanac string, evicting stale relays
// and, at capacity, the oldest one. Caller holds the SV's shard lock.
func (st *svState) bufferGloAlmFirst(relay gloAlmRelay, number int, words []uint32, at, local time.Time) {
	if st.gloAlmPending == nil {
		st.gloAlmPending = make(map[gloAlmRelay]gloAlmPendingPair, 2)
	}
	for k, p := range st.gloAlmPending {
		if k != relay && local.Sub(p.local) > gloAlmPendingStale {
			delete(st.gloAlmPending, k)
		}
	}
	if _, present := st.gloAlmPending[relay]; !present && len(st.gloAlmPending) >= gloAlmPendingMax {
		var oldest gloAlmRelay
		var oldestAt time.Time
		first := true
		for k, p := range st.gloAlmPending {
			if first || p.local.Before(oldestAt) {
				oldest, oldestAt, first = k, p.local, false
			}
		}
		delete(st.gloAlmPending, oldest)
	}
	prev := st.gloAlmPending[relay]
	st.gloAlmPending[relay] = gloAlmPendingPair{words: append(prev.words[:0], words...), number: number, at: at, local: local}
}

// IsProjection reports whether this store is an audience projection (no
// receiver-level metrics or process gauges; regression fix). Immutable.
func (s *Store) IsProjection() bool { return s.projection }

// gloAlmSlot is one GLONASS almanac subject slot's decoded entry plus the wall-clock
// time it was last (re)broadcast. the entry itself carries no wall-clock recency
// (Alm.NA is a broadcast day-number, not a receive timestamp), so without lastSeen a
// decommissioned slot's last-ever almanac would be served forever, propagated out to an
// ever-more-speculative position at the current day number.
type gloAlmSlot struct {
	entry       frame.GLONASSAlmanacEntry
	lastSeen    time.Time
	receivedAt  time.Time
	transmitter int
}

// gloAlmanacStaleAfter bounds how long a GLONASS almanac slot may go un-rebroadcast
// before it is dropped from the feed. Every operating satellite retransmits the
// whole constellation's almanac roughly every ~2.5h broadcast cycle, so this is generous
// margin over normal operation while still catching a slot the constellation's ground
// control has actually retired (which stops appearing in any satellite's broadcast
// almanac table within a few cycles, not indefinitely).
const gloAlmanacStaleAfter = 3 * 24 * time.Hour

// applyGloAlmanac decodes one satellite's almanac from its two-string pair and stores it
// by subject slot, alongside the feeder stamp and collector-local last-seen time. Decoding
// is pure and done outside the lock; only the map write is guarded. Called with the transmitting
// SV's shard lock held (ordering shard→gloAlm). Returns the stored subject slot (1..24), or
// 0 if nothing was stored (used by frame-5 detection).
func (s *Store) applyGloAlmanac(transmitter int, first, second []uint32, stamp, local time.Time) int {
	s.gloAlmMu.Lock()
	na := s.gloNA
	s.gloAlmMu.Unlock()
	// gloNA starts at its zero value until string 5 has actually been
	// decoded (setGloNA only ever writes a validated 1..1461); storing an
	// almanac pair against na==0 (outside that range) mis-epochs
	// PropagateAlmanacECEF for every entry decoded before the first string 5.
	if na == 0 {
		return 0
	}

	a, err := frame.DecodeGLONASSAlmanac(first, second, na)
	if err != nil || a.Alm.Slot < 1 || a.Alm.Slot > 24 {
		return 0
	}
	s.gloAlmMu.Lock()
	s.gloAlmanac[a.Alm.Slot] = gloAlmSlot{entry: a, lastSeen: local, receivedAt: stamp, transmitter: transmitter}
	s.gloAlmMu.Unlock()
	return a.Alm.Slot
}

// finite reports whether v is neither NaN nor ±Inf — encoding/json.Marshal fails
// the whole envelope on either, so a non-finite float must never reach a feed
// (the "absent = unknown, never a sentinel" contract: treat it as unset, not 0).
func finite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// finiteECEF reports whether every component of an ECEF position is finite.
func finiteECEF(p gnss.ECEF) bool {
	return finite(p.X) && finite(p.Y) && finite(p.Z)
}

// computeDisco propagates the outgoing and incoming ephemerides to the new
// reference epoch and records orbit-disco (metres) and time-disco (ns). Guards
// require both propagations to succeed; this is not the first ephemeris
// (guaranteed by the caller). A violated guard leaves the field invalid (absent in
// the feed), never a sentinel.
//
// regression fix (the regression fix partial-state deferral, minimum variant): this function
// runs MID-apply, before the caller's eph/clk/iod swap, and contains the
// apply path's only panic-capable code (kepler.Propagate / clock.OffsetFor
// slice indexing). It therefore computes into LOCALS and publishes to st in
// one trailing block of plain assignments — a panic caught by
// recoverDecodePanic can no longer leave half-written disco fields alongside
// the still-old ephemeris. The callers' own writes after this call are all
// plain, contiguous assignments (verified per apply* path), so the fields
// readers trust together (eph+clk+iod+have*) change effectively atomically
// under the shard lock. The full build-then-swap of every apply* remains the
// recorded constellation-pass refactor.
func (s *Store) computeDisco(st *svState, newEph kepler.Ephemeris, newClk clock.Model, now time.Time) {
	tstar := newEph.Toe

	// don't trust a disco computed against an outgoing ephemeris that's gone
	// stale. docs/INTEGRITY.md §3 requires "both ephemerides are ephAge < 4h old" at
	// the changeover epoch tstar; newEph's age there is 0 by construction (tstar ==
	// newEph.Toe), so this reduces to checking the outgoing set's age. An SV unseen
	// for hours and then refreshed would otherwise propagate an arbitrarily stale
	// outgoing ephemeris out to tstar, producing a physically meaningless (but
	// detector-triggering) discontinuity.
	//
	//
	// EphAge alone is insufficient — it wraps to ±half-week, so an outgoing set
	// whose Toe is ~1 week older than tstar reads as < 4 h and passes this gate, is then
	// propagated at tk ≈ 0 (its position a week ago, thousands of km off), banded crit, and
	// confirmed as a phantom disco. regression fix newly enables that window (RAWX observables keep
	// lastSeen fresh with no nav decode for a week). Add a wall-clock age gate (now − ephAt,
	// which cannot wrap) alongside the EphAge propagation-distance gate: skip the disco if
	// EITHER says the outgoing set is stale.
	//
	// regression fix residual (known, accepted): ephAt is the COLLECTOR-local apply time, so a
	// spool replay applies old sets seconds apart and this wall gate passes — correct in
	// general (the replayed changeover is real and should be measured), but if two
	// consecutive replayed sets for one SV are 7 d ± 4 h apart in Toe, EphAge aliases
	// under 4 h too and one phantom disco can slip through. That needs a ≥6 d 20 h gap
	// between consecutive ephemerides inside one ≤7 d spool — a razor-thin tail of an
	// already-degenerate capture; not worth a third gate.
	if math.Abs(gnsstime.EphAge(tstar, st.eph.Toe)) >= discoTrustAge.Seconds() ||
		st.ephAt.IsZero() || now.Sub(st.ephAt) >= discoTrustAge {
		st.orbitDiscoValid = false
		st.timeDiscoValid = false
		st.discoAt = now
		return
	}

	// all panic-capable math happens here, on locals only.
	var (
		orbitDisco, timeDiscoNs   float64
		orbitDiscoOK, timeDiscoOK bool
	)
	oldPos, e1 := kepler.Propagate(st.eph, tstar)
	newPos, e2 := kepler.Propagate(newEph, tstar)
	if e1 == nil && e2 == nil {
		if d := newPos.Sub(oldPos).Norm(); !math.IsNaN(d) && !math.IsInf(d, 0) {
			orbitDisco, orbitDiscoOK = d, true
		}
	}
	// regression fix / docs/INTEGRITY.md §3: a changeover discontinuity compares the
	// satellite clock polynomial plus relativity. Group delay is a signal bias,
	// not the SV clock, so a routine TGD/BGD revision must not appear as a jump.
	oldDiscoClk, newDiscoClk := st.clk, newClk
	oldDiscoClk.TGD, newDiscoClk.TGD = 0, 0
	oOff, e3 := clock.OffsetFor(oldDiscoClk, st.eph, tstar)
	nOff, e4 := clock.OffsetFor(newDiscoClk, newEph, tstar)
	if e3 == nil && e4 == nil {
		if d := math.Abs(nOff-oOff) * 1e9; !math.IsNaN(d) && !math.IsInf(d, 0) {
			timeDiscoNs, timeDiscoOK = d, true
		}
	}
	// publish — plain assignments only past this point.
	st.orbitDisco, st.orbitDiscoValid = orbitDisco, orbitDiscoOK
	st.timeDiscoNs, st.timeDiscoValid = timeDiscoNs, timeDiscoOK
	st.discoAt = now
}

// liveSVConstellations is the closed set of LiveSVs gauge labels: exactly the
// constellations with a wired position-serving decoder (docs/CONSTELLATIONS.md
// §2 — GLONASS via the RK4 branch, the rest via kepler). Propagate
// zero-fills ALL of them every tick, because a gauge label that is only
// written on the code path that serves a position LATCHES at its last nonzero
// value when every SV of that constellation is cap-skipped, tk-skipped, or
// Expire'd away — a dashboard then shows a constellation "live" after it has
// gone dark. Extend this list when a new constellation's decoder lands
// (NavIC), or its gauge will silently never exist — and never latch either
// (SBAS/IMES/NavIC deliberately absent today: no position path, no series).
var liveSVConstellations = []string{"gps", "qzss", "galileo", "beidou", "glonass"}

// Propagate re-propagates every SV with a current ephemeris to the wall-clock time
// now, updating its ECEF position, and refreshes the live-SV gauge. Called on the
// state tick.
func (s *Store) Propagate(now time.Time) {
	counts := map[string]int{}
	for _, c := range liveSVConstellations {
		counts[c] = 0 // see liveSVConstellations — no skip path may latch the gauge
	}
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, st := range sh.m {
			if st.key.G == gnss.GLONASS {
				if !st.haveGloEph {
					continue
				}
				// regression fix (refining regression fix): gate serving on broadcast-CONTENT
				// staleness — the wall-clock time since the tb VALUE last changed.
				// tb updates every 30/45/60 min on a healthy SV (GLO-ICD-5.1 §4.4,
				// Table 4.3), so now−gloTbAt ≤ gloPropagateMaxEphAge in normal ops.
				// This subsumes the regression fix reception-staleness wall gate (gloEphAt ≥
				// gloTbAt always, so the tb gate fires no later) and — unlike the tk
				// window alone — is NOT day-periodic: the previous guard pair
				// re-admitted a frozen-tb set at +24 h (and every 24 h after) when
				// its day-wrapped tk re-entered the legitimate window, re-serving
				// day-old positions as fresh for ~2¼ h daily. Wall clock cannot
				// wrap. Skipping (not zeroing) lets posStaleBound expire the
				// previously-served position naturally.
				if st.gloTbAt.IsZero() || now.Sub(st.gloTbAt) > gloPropagateMaxEphAge {
					continue
				}
				// replay guard — a spool drain applies days-old sets with
				// gloTbAt ≈ now; the FORENSIC reception stamp must also be fresh.
				if !st.gloEphRecvAt.IsZero() && now.Sub(st.gloEphRecvAt) > gloPropagateMaxEphAge {
					continue
				}
				tk := gnsstime.EphAgeDay(gloTOD(now), st.gloEph.Tb)
				// Broadcast-time window (see gloServeMaxTk), kept alongside the
				// gloTbAt gate: it still guards the FIRST-APPLY mis-epoch case —
				// a bogus-but-Hamming-valid tb far from the wall TOD arrives with
				// a fresh gloTbAt, and only tk can see it.
				if tk > gloServeMaxTk.Seconds() || tk < gloServeMinTk.Seconds() {
					continue
				}
				if pos, err := glonass.Propagate(st.gloEph, tk); err == nil && finiteECEF(pos) {
					st.pos, st.havePos, st.posAt = pos, true, positionEpoch(now)
					st.posOrbitAt = st.gloTbAt
					counts["glonass"]++
				}
				continue
			}
			if !st.haveEph {
				continue
			}
			// refuse to serve positions from an ephemeris past the wall-clock
			// cap (see propagateMaxEphAge) — beyond it the half-week EphAge wrap turns
			// the propagation into garbage-but-finite output while blinding every
			// staleness signal at once. Wall clock (now − ephAt) cannot wrap, the same
			// reasoning as computeDisco's regression fix gate. Skipping (not zeroing) lets
			// posStaleBound expire the previously-served position naturally.
			// the apply-time gate alone is replay-blind — a spool drain
			// applies days-old sets with ephAt ≈ now — so the FORENSIC reception
			// stamp must also be inside the cap (see svState.ephRecvAt).
			if st.ephAt.IsZero() || now.Sub(st.ephAt) > propagateMaxEphAge ||
				(!st.ephRecvAt.IsZero() && now.Sub(st.ephRecvAt) > propagateMaxEphAge) {
				// no per-path `+= 0` needed — the zero-fill at the top
				// covers every skip path (this one, the GLONASS gates, and
				// fully-expired constellations) uniformly.
				continue
			}
			tow := towFor(st.key.G, now)
			if pos, err := kepler.Propagate(st.eph, tow); err == nil && finiteECEF(pos) {
				st.pos, st.havePos, st.posAt = pos, true, positionEpoch(now)
				st.posOrbitAt = st.ephAt
				st.posIOD = st.iod // the data set this position came from
				counts[st.key.G.String()]++
			}
		}
		sh.mu.Unlock()
	}
	for c, n := range counts {
		if !s.projection {
			metrics.LiveSVs.WithLabelValues(c).Set(float64(n))
		}
	}
}

// Expire drops SVs unseen for longer than ttl.
func (s *Store) Expire(now time.Time, ttl time.Duration) {
	for _, sh := range s.shards {
		sh.mu.Lock()
		for k, st := range sh.m {
			if now.Sub(st.lastSeen) > ttl {
				if st.seenBy != nil {
					s.monitoringMu.Lock()
					id := monitoringKey{k.G, k.Sv}
					if _, retained := s.monitoringRoster[id]; !retained {
						s.monitoringRoster[id] = nil
					}
					s.monitoringMu.Unlock()
				}
				delete(sh.m, k)
				if !s.projection {
					metrics.SVsExpiredTotal.Inc()
				}
			}
		}
		sh.mu.Unlock()
	}
	s.monitoringMu.Lock()
	for key, at := range s.receivedSignals {
		if now.Sub(at) > ttl {
			delete(s.receivedSignals, key)
		}
	}
	for _, seen := range s.monitoringRoster {
		for source, at := range seen {
			if now.Sub(at) > freshReceiverWindow {
				delete(seen, source)
			}
		}
	}
	s.monitoringMu.Unlock()
}

// stationEvictAfter is how long a filtered-stale sbas/rf entry stays in RAM
// before ExpireStations deletes it : a generous 12× the 5 min
// serving-staleness window, so a briefly-dark station re-appearing keeps its
// learned AGC baselines, while a renamed/mistyped source or a decommissioned
// GEO eventually leaves RAM entirely instead of parking a filtered entry
// forever. GLONASS almanac slots use their own (already multi-day) bound.
//
// regression fix — KEEP IN SYNC with the detect thresholds (the feed.go
// liveReceiverWindow precedent): this constant is an unenforced UPPER BOUND on
// the silence detectors that must outlast it. sbas_lost and station_offline can
// only CONFIRM while the sbas/rf RAM entry still exists, so the operating point
// must satisfy
//
//	max(detect.SBASSilentThreshold, detect.ObserverOfflineThreshold) +
//		detect.DebounceDuration  <  stationEvictAfter
//
// Today that is 300 s + 60 s = 360 s vs 3600 s (~10× margin). The inequality
// cannot be compile-checked — detect depends on state, not the reverse, and this
// constant is unexported — so raising a detect threshold past
// (stationEvictAfter − DebounceDuration) would silently DISARM the very darkness
// detector eviction was designed to keep armed. TestStationEvictOutlastsDetect
// duplicates the detect operating point so such a change trips a test instead.
const stationEvictAfter = 12 * rfStaleAfter

// ExpireStations deletes sbas, rf, and GLONASS-almanac entries whose last
// sample is far past their serving-staleness windows, and Kepler-family
// almanacs/source records past their validity window. The feeds already FILTER
// stale entries
// (rfStaleAfter / sbasStaleAfter / gloAlmanacStaleAfter /
// keplerAlmanacValidity) — this makes the "dropped" language true in RAM too.
// The maps are bounded in practice (SBAS PRNs, 24 GLONASS slots, fleet-sized
// station ids), so this is residue hygiene, not a leak fix. The capability
// fingerprint (s.caps) is deliberately NOT evicted: durability is its design
// (capability.go) — a demonstrated signal gone silent must stay detectable.
// Runs on the same tick as Expire.
func (s *Store) ExpireStations(now time.Time) {
	s.sbasMu.Lock()
	for prn, st := range s.sbas {
		if now.Sub(st.lastSeen) > stationEvictAfter {
			delete(s.sbas, prn)
		}
	}
	s.sbasMu.Unlock()

	s.rfMu.Lock()
	for id, st := range s.rf {
		if now.Sub(st.lastSeen) > stationEvictAfter {
			delete(s.rf, id)
		}
	}
	for id, st := range s.boards {
		if now.Sub(st.last.ReceivedAt) > stationEvictAfter {
			delete(s.boards, id)
		}
	}
	// A reception-only station need never enter the RF roster. The two
	// independently updated SBF blocks may arrive in either order.
	for id, r := range s.publicStations.receptions {
		if now.Sub(r.at) > rfStaleAfter {
			delete(s.publicStations.receptions, id)
		}
	}
	for id, pair := range s.publicStations.sbf {
		if now.Sub(pair.measurement.at) > rfStaleAfter && now.Sub(pair.visibility.at) > rfStaleAfter {
			delete(s.publicStations.sbf, id)
		}
	}
	if len(s.publicStations.receptions) == 0 {
		s.publicStations.receptions = nil
	}
	if len(s.publicStations.sbf) == 0 {
		s.publicStations.sbf = nil
	}
	s.rfMu.Unlock()

	// Retain measured liveness through offline detection and debounce.
	s.capMu.Lock()
	for id, at := range s.sbfLastMeasured {
		if now.Sub(at) > stationEvictAfter {
			delete(s.sbfLastMeasured, id)
		}
	}
	s.capMu.Unlock()

	s.gloAlmMu.Lock()
	for slot, a := range s.gloAlmanac {
		if now.Sub(a.lastSeen) > gloAlmanacStaleAfter {
			delete(s.gloAlmanac, slot)
		}
	}
	s.gloAlmMu.Unlock()

	s.expireKeplerAlmanacs(now)
	s.expireHAS(now)
	s.expireL1S(now)
}

// wnRolloverGraceS tolerates the legitimate broadcast-WN lag across the weekly
// rollover : the transmitted WN is that of the START of the data set's
// transmission interval (IS-GPS-200N §30.3.3.1.1.1; the LNAV WN is likewise
// data-set-scoped — it can only change with an IODC cutover, §20.3.4.4), so a
// set cut over shortly before Saturday-midnight GPS time keeps broadcasting the
// previous week into the new one for up to its transmission interval —
// nominally 2 h (Table 20-XII normal operations); 4 h here for margin. An
// extended-operations set (the CS unable to upload for a day+) can exceed the
// grace and fire wn_mismatch — accepted: extended ops is itself monitor-worthy,
// and silently widening the window would blunt the replay-detection value.
const wnRolloverGraceS = 4 * 3600

// checkBroadcastWN (regression fix; sys parameter regression fix) compares a decoded
// broadcast week number (truncated to the field's width) against the collector
// wall-clock week ON THE SAME SYSTEM'S NUMBERING — the cheapest time-domain
// integrity check there is, and DisambiguateWeek's intended production caller
// (it previously had none: both WN fields were decoded and never read). A
// mismatch means an upload error, an SV time fault, or a replayed/spoofed
// signal carrying a plausible TOW under a wrong week (docs/DEFENSE-PNT.md's
// time-plausibility gate). GPS and QZSS share GPS week numbering (pass
// SysGPS); Galileo's 12-bit GST week counts from the 1999-08-22 GST epoch
// (SysGalileo — GST week = GPS week − 1024, regression fix), so comparing it on the
// GPS axis would flag every healthy SV. BeiDou uses its BDT epoch and
// time-of-week, shifted 14 s from GPS, including for rollover grace.
// Called with the shard lock held;
// the result feeds wn_mismatch → the detector's debounced wn_mismatch event.
//
// regression fix — recv is the FORENSIC reception stamp (f.Recv), NOT LocalRecv():
// the broadcast WN corresponds to the instant the frame was received off the
// air, and this check is an absolute wall-clock comparison, not elapsed-time
// math, so monotonic-domain rule does not apply. With the
// collector-local stamp, a push spool drain crossing a week rollover
// (recvReplayHorizon admits up to 7 d of replay) evaluated week-W frames
// against the collector's week W+1 — and the grace window's gpsTOW(now)
// ran on drain time, not reception time — firing false SevCritical
// wn_mismatch across the whole replayed sky. f.Recv is already
// plausibility-bounded at ingest (±RecvTimestampSlack live / −recvReplayHorizon
// replay), ±5 min cannot span a week outside the existing 4 h grace, and a
// spoofed live replay is still caught because the feeder stamps its true
// reception time. Dial frames are unaffected (Recv == local clock).
func (st *svState) checkBroadcastWN(recv time.Time, sys gnsstime.System, wn, bits int) {
	full := gnsstime.DisambiguateWeek(sys, wn, bits, float64(recv.Unix()), float64(gpsUTCOffset))
	expect, ok := gnsstime.WeekAt(sys, float64(recv.Unix()), float64(gpsUTCOffset))
	if !ok {
		return // no week numbering for this system; leave haveWN untouched
	}
	mismatch := full != expect
	tow, _ := gnsstime.TOWAt(sys, float64(recv.Unix()), float64(gpsUTCOffset))
	if mismatch && full == expect-1 && tow < wnRolloverGraceS {
		mismatch = false // data-set WN lagging across the rollover: designed behavior
	}
	st.wnMismatch, st.haveWN = mismatch, true
}

// timeSysFor maps a constellation to the gnsstime.System its wall-clock week/TOW
// reductions run on. BeiDou is the only one on a shifted axis (BDT =
// GPST − 14 s, folded once into gnsstime's epoch table). GPS/QZSS share GPST by
// definition; Galileo and NavIC map to SysGPS DELIBERATELY, not to their own
// systems: their TOW is second-identical to GPS TOW (the epoch offsets are whole
// weeks, regression fix), so propagation is unaffected, while the served wn stays
// GPS-numbered — the regression fix serving convention weekFor's callers rely on (the
// broadcast-side GST-week cross-check runs on SysGalileo in checkBroadcastWN,
// which takes its System explicitly). GLONASS maps to SysGPS only to keep towFor
// total — it never reaches the TOW path (gloTOD owns its time-of-day axis, and
// weekFor early-returns before consulting this).
func timeSysFor(g gnss.GNSSID) gnsstime.System {
	if g == gnss.BeiDou {
		return gnsstime.SysBeiDou
	}
	return gnsstime.SysGPS
}

// positionEpoch is the instant a position propagated "at now" belongs to.
// gpsTOW, towFor and gloTOD reduce an instant from its whole Unix second, and
// the feed serves that second beside the position as the integer `tow`, so the
// position is that second's and not the tick's sub-second instant. A stamp that
// keeps the fraction names an instant up to a second after the position. The
// independent-reference check evaluates its orbit at the stamp: on one run the
// tick fell 0.79 s into the second, and every satellite then read 2.0 to 2.5 km
// from its reference, over the 1 km bound, with nothing wrong in either orbit.
func positionEpoch(now time.Time) time.Time { return time.Unix(now.Unix(), 0) }

// gpsTOW returns the GPS/QZSS time-of-week (seconds) for a wall-clock instant.
// GST (Galileo) shares this time-of-week to nanoseconds. reduced via
// gnsstime's single epoch table rather than a local re-implementation.
func gpsTOW(now time.Time) float64 {
	tow, _ := gnsstime.TOWAt(gnsstime.SysGPS, float64(now.Unix()), float64(gpsUTCOffset)) // SysGPS cannot fail
	return tow
}

// towFor returns the constellation's own time-of-week for propagation. GPS/QZSS/
// Galileo share GPS SOW; BeiDou runs 14 s behind (BDT = GPST − 14 s), so its toe
// is on a shifted scale and it must be propagated at the shifted SOW. // the shift lives in gnsstime's epochGPSSeconds table (the audited regression fix/regression fix
// constant), not in a second local literal.
func towFor(g gnss.GNSSID, now time.Time) float64 {
	tow, _ := gnsstime.TOWAt(timeSysFor(g), float64(now.Unix()), float64(gpsUTCOffset)) // mapped sys cannot fail
	return tow
}

// gloTOD returns the GLONASS time-of-day (seconds) for a wall-clock instant.
// GLONASS time is UTC(SU)+3h, and the broadcast tb is on that scale, so the RK4
// propagation target is (UTC + 3 h) modulo the day. No ΔtLS belongs in this
// conversion: Unix and GLONASS time are both UTC-anchored (unlike the GPS path).
//
// regression fix — known, accepted limitation: GLONASS time STEPS with UTC leap seconds
// (GLO-ICD-5.1 §3.3.3, inserted at 00:00 UTC = 03:00 MT), but POSIX time cannot
// represent 23:59:60 — it collapses the leap second onto a neighbor. For the
// second spanning an insertion (and until the host clock re-syncs/smears), this
// TOD is 1 s off true GLONASS TOD ≈ 3.9 km of along-track motion in the RK4
// target epoch, served without error indication. Accepted because: no leap has
// occurred since 2017 and none is scheduled; the transient is bounded and brief;
// and fixing it honestly needs a leap-event table (the regression fix follow-up) or the
// broadcast KP flag (string 5, currently undecoded — the regression fix-adjacent B1/B2/KP
// words), either of which should feed this function when it lands. Do not
// "fix" this with a hardcoded offset — that is exactly the regression fix class of error.
func gloTOD(now time.Time) float64 {
	tod := (now.Unix() + 3*3600) % 86400
	if tod < 0 {
		tod += 86400
	}
	return float64(tod)
}

// gloNTDay returns the current GLONASS day number NT within the four-year interval
// (1..1461), derived from wall clock on the GLONASS time scale (MT = UTC+3h). The
// four-year intervals begin at the leap years 1996, 2000, 2004, …; NT = 1 on 1 Jan of
// that leap year.
//
// the almanac feed must propagate every out-of-view slot to *today*, not to the
// broadcast NA. NA is only the day the almanac ELEMENTS are referenced to; the CS
// re-references the almanac roughly daily but not at 00:00 MT sharp, so NA lags the
// calendar. Using NA as the propagation target day evaluates the position for
// (NA-day, current-tod) — up to tens of thousands of km off along-track when NA ≠ today.
// The current day needs no broadcast: it is the wall-clock MT calendar day, computed here.
func gloNTDay(now time.Time) int {
	mt := now.UTC().Add(3 * time.Hour) // civil MT fields (Year/YearDay) read off a UTC time
	year := mt.Year()
	cycleStart := year - ((year - 1996) % 4) // most recent four-year-interval start (leap year 1996+4k)
	start := time.Date(cycleStart, 1, 1, 0, 0, 0, 0, time.UTC)
	days := int(mt.Sub(start) / (24 * time.Hour))
	return days + 1 // NT is 1-based
}
