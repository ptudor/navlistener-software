package state

import (
	"sort"
	"time"

	"github.com/ptudor/navlistener/internal/boardid"
	"github.com/ptudor/navlistener/internal/fleetreport"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/reception"
)

// BoardSample separates receipt time from a feeder wall clock. A nil SampleTime
// means no accepted wall-clock stamp; uptime still orders samples within a boot.
//
// HardwareTrust is what the collector verified from the hardware evidence of the
// session that delivered the sample (docs/COMMISSIONING.md). It sits beside
// Details, never inside it: Details — including update.trust_profile — is the
// device's own account, and this is the only field here that is not.
type BoardSample struct {
	ReceivedAt          time.Time              `json:"received_at"`
	SampleTime          *time.Time             `json:"sample_time"`
	Session             string                 `json:"session"`
	Sequence            uint64                 `json:"sequence"`
	HardwareTrust       identity.HardwareTrust `json:"hardware_trust"`
	Details             ingest.ObserverDetails `json:"details"`
	ReceptionCheck      *reception.Check       `json:"collector_reception,omitempty"`
	ReceptionPowerCheck *reception.PowerCheck  `json:"collector_reception_power,omitempty"`
}
type BoardEventContext struct {
	Before   *BoardSample `json:"before,omitempty"`
	Snapshot BoardSample  `json:"snapshot"`
}
type StationBoard struct {
	Latest               *BoardSample       `json:"latest,omitempty"`
	Stale                bool               `json:"stale"`
	LastInterference     *BoardEventContext `json:"last_interference,omitempty"`
	Timing               *BoardSample       `json:"timing,omitempty"`
	Network              *BoardSample       `json:"network,omitempty"`
	NetworkStale         bool               `json:"network_stale"`
	Update               *BoardSample       `json:"update,omitempty"`
	UpdateStale          bool               `json:"update_stale"`
	TimingStale          bool               `json:"timing_stale"`
	Reception            *BoardSample       `json:"reception,omitempty"`
	ReceptionStale       bool               `json:"reception_stale"`
	ReceptionPower       *BoardSample       `json:"reception_power,omitempty"`
	ReceptionPowerStale  bool               `json:"reception_power_stale"`
	ReceptionEvents      []BoardSample      `json:"reception_events,omitempty"`
	ReceptionPowerEvents []BoardSample      `json:"reception_power_events,omitempty"`
	Snapshot             *BoardSample       `json:"snapshot,omitempty"`
}
type boardStation struct {
	// enrolled is the authenticated context of the latest accepted frame: the
	// manufacturer authority the board was enrolled under and the commissioning
	// record the collector verified for its session. Never served.
	enrolled             boardEnrollment
	latest               *BoardSample
	last                 BoardSample // ordering across independently paced board/timing records
	update               *BoardSample
	timing               *BoardSample
	network              *BoardSample
	event                *BoardEventContext
	reception            *BoardSample
	receptionPower       *BoardSample
	receptionEvents      []BoardSample
	receptionPowerEvents []BoardSample
	snapshot             *BoardSample
}

type boardEnrollment struct {
	manufacturerAuthorityID  string
	commissioningFingerprint string
	// firmware is the latest version the board reported in this session; a
	// report without the tag does not erase it, a new session does.
	firmware string
}

func (s *Store) applyBoard(f *ingest.RawFrame) {
	if f.Source == "" {
		return
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	old := s.boards[f.Source]
	if old != nil {
		if f.Session == old.last.Session &&
			((f.HasSeq && f.Seq <= old.last.Sequence) || f.Details.UptimeMS < old.last.Details.UptimeMS) {
			return
		}
		if f.LocalRecv().Before(old.last.ReceivedAt) {
			return
		}
	}
	// Authenticated station identifiers are bounded independently of report size.
	if old == nil && len(s.boards) >= 10000 {
		return
	}
	sample := BoardSample{ReceivedAt: f.LocalRecv(), Session: f.Session, Sequence: f.Seq, Details: *f.Details,
		HardwareTrust: f.Observer.HardwareTrust, ReceptionCheck: f.ReceptionCheck, ReceptionPowerCheck: f.ReceptionPowerCheck}
	if sample.HardwareTrust == "" { // dial and programmatic frames carry no session evidence
		sample.HardwareTrust = identity.HardwareTrustNone
	}
	if f.BoardSampleStamped {
		stamp := f.Recv
		sample.SampleTime = &stamp
	}
	if old == nil {
		old = &boardStation{}
		s.boards[f.Source] = old
	}
	if old.last.Session != f.Session {
		old.latest = nil
		old.timing = nil
		old.network = nil
		old.update = nil
		old.event = nil
		old.reception = nil
		old.receptionPower = nil
		old.snapshot = nil
	}
	firmware := ""
	if old.last.Session == f.Session {
		firmware = old.enrolled.firmware
	}
	if f.Details.Firmware != "" {
		firmware = f.Details.Firmware
	}
	old.last = sample
	old.enrolled = boardEnrollment{f.Observer.ManufacturerAuthorityID, f.Observer.CommissioningFingerprint, firmware}
	if f.Details.Network != nil {
		copy := sample
		old.network = &copy
		if f.Details.Environment == nil && f.Details.Timing == nil && f.Details.Resources == nil && f.Details.Receiver == nil && f.Details.Update == nil {
			return
		}
	}
	s.integrityBoard(f, sample.ReceivedAt)
	if f.Details.Reception != nil {
		copy := sample
		old.reception = &copy
	}
	if f.Details.ReceptionPower != nil {
		copy := sample
		old.receptionPower = &copy
	}
	if f.Details.Snapshot != nil {
		copy := sample
		old.snapshot = &copy
	}
	if event := f.Details.ReceptionEvent; event != nil {
		duplicate := false
		for _, row := range old.receptionEvents {
			if previous := row.Details.ReceptionEvent; previous.Boot == event.Boot && previous.Event == event.Event {
				duplicate = true
				break
			}
		}
		if !duplicate {
			old.receptionEvents = append(old.receptionEvents, sample)
			sort.Slice(old.receptionEvents, func(i, j int) bool {
				return old.receptionEvents[i].Details.ReceptionEvent.Event < old.receptionEvents[j].Details.ReceptionEvent.Event
			})
			if len(old.receptionEvents) > 32 {
				old.receptionEvents = old.receptionEvents[1:]
			}
		}
	}
	if event := f.Details.ReceptionPowerEvent; event != nil {
		duplicate := false
		for _, row := range old.receptionPowerEvents {
			if previous := row.Details.ReceptionPowerEvent; previous.Boot == event.Boot && previous.Event == event.Event {
				duplicate = true
				break
			}
		}
		if !duplicate {
			old.receptionPowerEvents = append(old.receptionPowerEvents, sample)
			sort.Slice(old.receptionPowerEvents, func(i, j int) bool {
				return old.receptionPowerEvents[i].Details.ReceptionPowerEvent.Event < old.receptionPowerEvents[j].Details.ReceptionPowerEvent.Event
			})
			if len(old.receptionPowerEvents) > 32 {
				old.receptionPowerEvents = old.receptionPowerEvents[1:]
			}
		}
	}
	if f.Details.Reception != nil || f.Details.ReceptionEvent != nil || f.Details.ReceptionPower != nil || f.Details.ReceptionPowerEvent != nil || f.Details.Snapshot != nil {
		if f.Details.Environment == nil && f.Details.Timing == nil && f.Details.Receiver == nil {
			return
		}
	}
	if f.Details.Update != nil {
		update := sample
		old.update = &update
	}
	if f.Details.Timing != nil {
		timing := sample
		old.timing = &timing
		if f.Details.Environment == nil && f.Details.Heater == nil && f.Details.RTC == nil && f.Details.ATECC == nil && f.Details.EEPROM == nil && f.Details.Resources == nil && f.Details.Receiver == nil && f.Details.Firmware == "" {
			return
		}
	}
	if f.Details.EventCount != 0 && (old.latest == nil || old.latest.Details.EventCount != f.Details.EventCount) {
		event := &BoardEventContext{Snapshot: sample}
		if old.latest != nil && old.latest.Session == f.Session && !old.latest.ReceivedAt.IsZero() {
			previous := *old.latest
			event.Before = &previous
		}
		old.event = event
	}
	old.latest = &sample
}

// boardStaleAfter is how long a board report speaks for its board: its check-in is five
// minutes, so two may be missed.
const boardStaleAfter = 11 * time.Minute

// StationBoardHealth is what a station's latest board report says of hardware that no GNSS
// input covers, for the board-health classifier (detect.TickBoards).
type StationBoardHealth struct {
	Boot     *ingest.BoardBoot
	Session  string
	UptimeMS uint64
	// RTCBackup is the RTC's own evidence about its backup supply; nil from a board
	// whose firmware does not report it.
	RTCBackup *ingest.BoardRTCBackup
}

// FeedBoardHealth returns the board health of every station with a fresh board report.
// A station whose reports have stopped is not listed, so its classifier holds: a board
// that has gone quiet has not recovered.
func (s *Store) FeedBoardHealth(now time.Time) map[string]StationBoardHealth {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := make(map[string]StationBoardHealth, len(s.boards))
	for id, st := range s.boards {
		if st.latest == nil || now.Sub(st.latest.ReceivedAt) > boardStaleAfter ||
			(st.latest.SampleTime != nil && now.Sub(*st.latest.SampleTime) > boardStaleAfter) {
			continue
		}
		health := StationBoardHealth{Session: st.latest.Session, UptimeMS: st.latest.Details.UptimeMS}
		if boot := st.latest.Details.Boot; boot != nil {
			b := *boot
			if boot.FaultStreak != nil {
				count := *boot.FaultStreak
				b.FaultStreak = &count
			}
			health.Boot = &b
		}
		if backup := st.latest.Details.RTCBackup; backup != nil {
			copy := *backup
			health.RTCBackup = &copy
		}
		out[id] = health
	}
	return out
}

// FeedStationBoards returns private board context. It does not influence GNSS
// liveness, satellite counts, constellation confidence, or detector thresholds;
// only its pulse timing and receiver spoofing state feed the station integrity
// checks (integrity.go).
// These are bounded live snapshots, with the preceding report retained for the
// latest receiver interference transition; they are not a durable archive.
func (s *Store) FeedStationBoards(now time.Time) map[string]StationBoard {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := make(map[string]StationBoard, len(s.boards))
	for id, st := range s.boards {
		stale := func(sample *BoardSample, after time.Duration) bool {
			return sample == nil || now.Sub(sample.ReceivedAt) > after || (sample.SampleTime != nil && now.Sub(*sample.SampleTime) > after)
		}
		out[id] = StationBoard{Latest: st.latest, Stale: stale(st.latest, boardStaleAfter), LastInterference: st.event,
			Network: st.network, NetworkStale: stale(st.network, boardStaleAfter),
			Reception: st.reception, ReceptionStale: stale(st.reception, 15*time.Second), ReceptionEvents: append([]BoardSample(nil), st.receptionEvents...), Snapshot: st.snapshot,
			ReceptionPower: st.receptionPower, ReceptionPowerStale: stale(st.receptionPower, 15*time.Second),
			ReceptionPowerEvents: append([]BoardSample(nil), st.receptionPowerEvents...),
			Update:               st.update, UpdateStale: stale(st.update, 5*time.Second), Timing: st.timing, TimingStale: stale(st.timing, 5*time.Second)}
	}
	return out
}

// FleetBoards is what an opt-in field report may carry (docs/FLEET-REPORTS.md):
// each board enrolled under manufacturerAuthorityID that this collector has
// received from since it started, with its latest session's verified evidence,
// the firmware and update status it reported in that session, and its latest
// receipt. Software stations and other manufacturers' boards are never listed.
func (s *Store) FleetBoards(manufacturerAuthorityID string) []fleetreport.Board {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := make([]fleetreport.Board, 0, len(s.boards))
	for id, st := range s.boards {
		if st.enrolled.manufacturerAuthorityID != manufacturerAuthorityID || !boardid.ReservedObserverID(id) {
			continue
		}
		b := fleetreport.Board{ObserverID: id, HardwareTrust: st.last.HardwareTrust,
			CommissioningFingerprint: st.enrolled.commissioningFingerprint, LastReceived: st.last.ReceivedAt,
			Firmware: st.enrolled.firmware}
		if st.update != nil && st.update.Details.Update != nil {
			update := *st.update.Details.Update
			b.Update = &update
		}
		out = append(out, b)
	}
	return out
}
