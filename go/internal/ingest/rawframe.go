// Package ingest reads raw broadcast nav frames from receivers we control and
// forwards them, undecoded, to the central decode+state stage. Each source is a
// thin connector (docs/DESIGN.md §1): read a local feed → frame → emit. Navigation
// decoding and orbit math are central; an ESP observer separately evaluates the
// authenticated reception forecasts documented in docs/RECEPTION.md.
//
// Dial connectors open receiver/caster TCP streams, while PushServer accepts
// authenticated GNF1 feeder streams. Both normalize their input into RawFrame
// so the downstream decoder and state store do not depend on transport mode.
package ingest

import (
	"encoding/binary"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/reception"
)

// RawFrame is one receiver record, tagged with enough context to dispatch a
// broadcast navigation frame or route private receiver telemetry. Word-oriented frames (GPS/QZSS/
// BeiDou/GLONASS/SBAS/NavIC from UBX) carry Words; byte-oriented content (RTCM messages
// and SBF blocks) carries Bytes. SBF navigation pages are decoded from their
// bits (SBFNavigationWords), MeasEpoch supplies measurement time, and
// ReceiverStatus supplies RF.
// The original byte frames go to the historian. Word-oriented navigation
// dispatch is selected by (GnssID, SigID).
type RawFrame struct {
	Recv    time.Time   // reception time (receiver/host clock; push path: the FEEDER's stamp)
	Source  string      // ingest source name
	GnssID  gnss.GNSSID // constellation (u-blox numbering)
	SvID    int         // PRN/slot within constellation
	SigID   int         // signal id (0 = primary civil signal)
	FreqID  int         // GLONASS FDMA channel carrier (k = FreqID − 7)
	MsgType int         // SBF block number / RTCM message number (byte-oriented sources)
	Words   []uint32    // 30-bit (or native) nav words, right-aligned
	Bytes   []byte      // raw frame bytes (for byte-oriented sources)
	// SBFHeader retains the original eight wire-header bytes, including revision
	// and CRC. Nil means legacy/unknown framing; Bytes remains the block body.
	SBFHeader           []byte
	Obs                 *RawObs               // raw observables (RXM-RAWX telemetry), nil for nav frames
	Details             *ObserverDetails      // board/environment telemetry; never a nav frame
	ReceptionCheck      *reception.Check      // independent collector verdict; never accepted from wire
	ReceptionPowerCheck *reception.PowerCheck // independently recomputed server power verdict
	BoardSampleStamped  bool                  // original envelope carried an accepted wall-clock stamp
	RF                  *RawRF                // RF-environment telemetry (MON-RF/MON-HW/NAV-SAT), nil for nav frames
	Solution            *ReceiverSolution     // the receiver's own solution for one epoch (telemetry 0x03), nil for nav frames
	// RecvStamped reports that a push frame's Recv is the observer's own
	// accepted wall-clock stamp rather than the collector's arrival time. Dial frames
	// leave it false; their Recv is already this host's clock.
	RecvStamped bool

	// Seq is the feeder's GNF1 global sequence, set only for push-path frames
	// (HasSeq true). On feeder reconnect, DATA frames past the last ack are
	// replayed — decode/live-state tolerate the duplicate, but the historian must
	// not : Seq is the dedup key store.Store uses to drop replayed rows.
	// Dial-mode frames have no such sequence and always persist.
	Seq    uint64
	HasSeq bool

	// Session is the feeder's GNF1 boot/session identity,
	// stamped from the authenticated HELLO on push-path frames only. Together
	// with Source and Seq it forms the historian's replay-dedup key: a feeder
	// whose sequence space restarts (reboot without spool recovery; every
	// ESP32 boot) presents a fresh session, so its new seq 0.. can never
	// collide with the durable ledger's old rows. Dial-mode frames leave it
	// empty (they carry no sequence either).
	Session string

	// RecvLocal is the collector-local receipt instant, stamped from THIS host's
	// clock (carrying Go's monotonic reading) at the push ingest boundary
	//. On that path Recv is the feeder's wall-clock stamp — the
	// forensic reception time, preserved for the historian and accepted with up
	// to RecvTimestampSlack of skew or recvReplayHorizon of spool-replay age —
	// so subtracting it from this host's time.Now() compares two machines'
	// clocks: a feeder lagging near the 5 min slack would sit permanently at the
	// equally-sized liveness/RF staleness windows, and a spool replay would
	// rewind lastSeen/ephAt days backward mid-stream. Collector housekeeping
	// uses LocalRecv. Live admission separately requires a recent observation
	// stamp; witness windows use ObservationTime, and broadcast frame-coherence
	// windows retain Recv. Dial connectors stamp Recv from this host's clock
	// already and leave RecvLocal zero.
	RecvLocal time.Time

	// Observer is the server-resolved administrative/publication context stamped
	// at the authenticated push boundary or dial-source config boundary. DATA
	// records cannot populate it. A zero value is legacy/test input and is treated
	// as private local-unassigned by audience code.
	Observer identity.ObserverContext

	// QuarantineReason marks a receipt that must be stored as raw evidence without
	// applying its decoded projection. It never resolves durability by itself.
	QuarantineReason string

	Admission *Admission // current-policy fence; never changes forensic provenance

	// ScopeRevocation is an ordered control-plane barrier, not a GNSS frame.
	// All old sessions are fenced before it is enqueued, and all new-policy
	// sessions wait for its admission. Late old DATA preserves raw evidence but
	// fails the Admission generation check before audience projection.
	ScopeRevocation *ScopeRevocation
}

type ScopeRevocation struct {
	Previous  identity.ObserverContext
	ChangedAt time.Time
}

// WallClockStamp returns an independent wall-clock stamp of the frame's reception:
// this host's clock on a dial connection, or the observer's own accepted stamp on a
// push one. A push frame the observer did not stamp has none, because its arrival
// time may include spool backlog.
func (f *RawFrame) WallClockStamp() (time.Time, bool) {
	if f.RecvLocal.IsZero() || f.RecvStamped || f.BoardSampleStamped {
		return f.Recv, true
	}
	return time.Time{}, false
}

// LiveMaxAge is the live observation window. A transport arrival does not
// establish a recent observation: a push stream may be draining old evidence.
const LiveMaxAge = time.Minute

// LiveRejection checks freshness before a receipt enters any live projection.
// Unknown/invalid push stamps remain eligible for history, never for a claim
// of current reception. A one-second future tolerance covers timestamp rounding;
// accepted future stamps are capped at arrival by ObservationTime.
func (f *RawFrame) LiveRejection(now time.Time) string {
	stamp, ok := f.WallClockStamp()
	if !ok || stamp.IsZero() {
		return "unstamped"
	}
	if stamp.After(now.Add(time.Second)) || stamp.After(f.LocalRecv().Add(time.Second)) {
		return "future"
	}
	if now.Sub(stamp) > LiveMaxAge || now.Sub(f.LocalRecv()) > LiveMaxAge {
		return "stale"
	}
	return ""
}

// ObservationTime preserves the observation's age across retries, capped at
// collector arrival so a slightly fast feeder cannot extend a witness window.
func (f *RawFrame) ObservationTime() time.Time {
	stamp, ok := f.WallClockStamp()
	if !ok {
		return time.Time{}
	}
	if stamp.After(f.LocalRecv()) {
		return f.LocalRecv()
	}
	return stamp
}

// LocalRecv returns the collector-local receipt time for elapsed-time math
// (staleness, expiry, trust windows — regression fix). A zero RecvLocal means the
// frame came from a dial-mode connector (or a test) whose Recv was already
// stamped from this host's clock, so Recv is the correct local instant there.
func (f *RawFrame) LocalRecv() time.Time {
	if !f.RecvLocal.IsZero() {
		return f.RecvLocal
	}
	return f.Recv
}

// RawRF is one RF-environment telemetry sample from a receiver: the jamming/AGC
// front-end state (UBX-MON-RF on F9+, UBX-MON-HW legacy), the per-SV C/N₀ + elevation
// the spoofing gates need (UBX-NAV-SAT), or a Septentrio receiver's status with each
// front end's AGC gain (SBF ReceiverStatus). It is station-scoped (keyed by the
// ingest source), not per-SV, and feeds the PNT-defense layer (docs/DEFENSE-PNT.md §1).
// The collector derives fleet and elevation metrics; stationary ESP observers also
// compare C/N₀ with local and delivered sidereal references.
type RawRF struct {
	Bands []RFBand // per-RF-path AGC/noise/CW/jamming/antenna (MON-RF/MON-HW)
	Sats  []SatCN0 // per-SV C/N₀ and elevation (NAV-SAT), for the C/N₀-vs-elevation gate
	// Status is a Septentrio ReceiverStatus block (SBF 4014): each front end's AGC gain
	// in dB with the receiver's own temperature, load and state. A u-blox band's AGC is
	// a count on another scale, so the two are never mixed; nil on every other sample.
	RFStatus        *SBFRFStatus       `json:"rf_status,omitempty"`
	Status          *SBFReceiverStatus `json:",omitempty"`
	SignalSecurity  *SignalSecurity    `json:"signal_security,omitempty"`
	HighSensitivity *bool              `json:"jamming_high_sensitivity,omitempty"`
	SecurityLog     *[]SecurityEvent   `json:"security_log,omitempty"`
	Spectrum        *RFSpectrum        `json:"spectrum,omitempty"`
}

// RFBand is one RF path's front-end state (UBX-MON-RF block, or the single MON-HW
// path). Fields are the raw receiver numbers; the collector learns the per-station
// baseline and derives departures (docs/DEFENSE-PNT.md §2) — we do not threshold here.
type RFBand struct {
	Block      int // RF block index (0 = L1, 1 = L2/L5, …); MON-HW is always 0
	AGC        int // AGC monitor (0..8191); lower ⇒ the front-end cut gain (broadband energy)
	NoiseLevel int // noise level indicator
	CWSuppress int // CW-suppression / jamming indicator (0..255); high ⇒ a narrowband tone
	JamState   int // receiver's own jamming state (0 unknown/disabled, 1 ok, 2 warning, 3 critical)
	AntStatus  int // antenna status: 0 init, 1 unknown, 2 ok, 3 short, 4 open
}

// SatCN0 is one satellite's carrier-to-noise density and elevation as the receiver
// reports it (UBX-NAV-SAT), the input to the C/N₀-vs-elevation spoofing gate
// (docs/DEFENSE-PNT.md §3): a constellation of identical, elevation-independent C/N₀ is
// the classic single-transmitter spoofer signature.
type SatCN0 struct {
	GnssID  int
	SvID    int
	Cn0     int // dB-Hz
	ElevDeg int // −90..+90; degrees
	Used    bool
	// ReceptionData v3 may omit columns. Its projected SBF rows carry no
	// NAV-SAT flags. Only tracked rows are sent when C/N0 is withheld.
	NoStrength   bool `json:",omitempty"`
	NoGeometry   bool `json:",omitempty"`
	NoResidual   bool `json:",omitempty"`
	ProjectedSBF bool `json:",omitempty"`
	// Extended indicates a NAV-SAT quality, health and used-in-solution byte.
	Extended bool
	AziDeg   int // degrees, as the receiver reports it
	PrResDM  int // pseudorange residual, 0.1 m
	Quality  int // receiver quality indicator, u-blox scale 0–7
	Health   int // 0 unknown, 1 healthy, 2 unhealthy
}

// RawObs is one raw observable measurement (UBX-RXM-RAWX / SBF MeasEpoch): the
// pseudorange/carrier/Doppler tuple for one SV signal at one receiver epoch.
// Dual-frequency pairs of these feed the geometry-free measured ionosphere
// (docs/MATH.md §7.4); Doppler feeds the delta-Hz integrity signal.
type RawObs struct {
	RcvTow              float64 // receiver time of week, seconds (receiver clock)
	Week                int     // week number of RcvTow
	PrM                 float64 // pseudorange, metres
	CpCyc               float64 // carrier phase, cycles
	DoHz                float64 // Doppler, Hz (positive approaching)
	LockTimeMs          int     // carrier lock time, ms — a reset signals a cycle slip
	Cn0                 int     // dB-Hz
	CpValid             bool    // carrier-phase measurement valid (trkStat bit 1)
	HalfCycleValid      bool    // half-cycle ambiguity resolved; zero means unknown/unusable
	HalfCycleSubtracted bool    // receiver applied the half-cycle correction, not a slip
	ClockReset          bool    // receiver clock reset in this measurement epoch
	CycleSlip           bool    // receiver explicitly reported a phase discontinuity
	ArcBreak            bool    // parser rejected carrier data; estimator must reset continuity
}

// RawBytes returns the frame's untouched bytes for the forensic record: the words
// serialized big-endian, or the byte payload for byte-oriented sources.
func (f *RawFrame) RawBytes() []byte {
	if len(f.Bytes) > 0 {
		return f.Bytes
	}
	b := make([]byte, len(f.Words)*4)
	for i, w := range f.Words {
		binary.BigEndian.PutUint32(b[i*4:], w)
	}
	return b
}

// NavType returns the GNF1 nav message type byte for this frame's (gnssId, sigId)
// (docs/CONSTELLATIONS.md §6), or 0 if unmapped.
func (f *RawFrame) NavType() int {
	switch f.GnssID {
	case gnss.GPS:
		switch f.SigID {
		case 0:
			return 0x10 // GpsLnav
		case 3, 4, 6, 7:
			return 0x11 // GpsCnav
		default:
			return 0
		}
	case gnss.QZSS:
		switch f.SigID {
		case 0:
			return 0x50 // QzsLnav
		case 1:
			// L1S: the 250-bit SLAS and disaster-report messages
			// (frame.DecodeQZSSL1S, checked against a ZED-X20P capture).
			return 0x53 // QzsL1s
		case 4, 5, 8, 9:
			return 0x51 // QzsCnav
		default:
			return 0 // L1C CNAV-2 and L6 are planned, not supported mappings
		}
	case gnss.Galileo:
		switch f.SigID {
		case 0, 1, 5, 6:
			// GalInav is the I/NAV page-LAYOUT label: E1-B and E5b-I carry the
			// same 240-bit nominal pages (OS-SIS-ICD Table 38/40), so E5b raw
			// history is re-decodable under it. Dispatch is on (gnssId, sigId);
			// E5b (5/6) decodes its signal-specific status subset while full
			// ephemeris/clock application remains deferred (state.go).
			return 0x20 // GalInav
		case 3, 4:
			return 0x21 // GalFnav
		case 8:
			// E6-B, the data component: the C/NAV pages of the High Accuracy
			// Service (frame.DecodeGalileoCNAV, checked against a ZED-X20P
			// capture). E6-C (9) is a pilot and E6-A (10) is not public.
			return 0x22 // GalCnav
		default:
			return 0
		}
	case gnss.BeiDou:
		switch f.SigID {
		case 0:
			return 0x30 // BdsD1 (B1I — the shipped, capture-verified decoder)
		case 6:
			// B1C data component: the three B-CNAV1 subframes, told apart by
			// length (frame.DecodeBeiDouBCNAV1, checked against a ZED-X20P
			// capture). The pilot component (5) carries no message.
			return 0x32 // BdsCnav1
		case 8:
			return 0x33 // BdsCnav2 (B2a data — shipped, capture-verified)
		default:
			// D2 (1/3), B2I D1 (2), the B1C pilot (5), and the B2a companion
			// (7) have no shipped decoder and no capture-verified ID mapping —
			// do not label them as supported families (the same deferral
			// contract as NavIC; BdsD2 stays reserved).
			return 0
		}
	case gnss.GLONASS:
		if f.SigID == 0 || f.SigID == 2 {
			return 0x40 // GloNav
		}
		return 0
	case gnss.NavIC:
		return 0 // deployed GNF1 senders use type zero for NavIC L5 (7,0)
	case gnss.SBAS:
		if f.SigID == 0 {
			return 0x70 // SbasL1
		}
		// 0x71 SbasL5 (DFMC, a different 250-bit layout with its own
		// message types — docs/CONSTELLATIONS.md §6.1) is doc-reserved, not
		// shipped. Mirror the regression fix rule: never advertise a nav type that
		// wasn't verified, or a future L5-capable receiver's frames would be
		// persisted as L1 messages and re-decoded through the wrong header
		// layout on replay.
		return 0
	default:
		return 0
	}
}
