package state

import (
	"github.com/ptudor/navlistener/internal/ingest"
	"time"
)

// ReceiverReport separates a receiver's own indications from the collector's
// independent integrity assessment. Empty means unobserved or disabled.
type ReceiverReport struct{ Interference, Authenticity string }

func ReadReceiver(r *ingest.RawRF) ReceiverReport {
	var v ReceiverReport
	if s := r.RFStatus; s != nil {
		v.Interference = "clear"
		for _, b := range s.Bands {
			switch b.Mode {
			case 8:
				v.Interference = "unmitigated"
			case 2:
				if v.Interference != "unmitigated" {
					v.Interference = "canceled"
				}
			case 1: // manual notch
			default:
				if v.Interference == "clear" {
					v.Interference = ""
				}
			}
		}
		v.Authenticity = []string{"clear", "signal_suspect", "message_failed", "signal_and_message"}[s.Flags&3]
		return v
	}
	jam := 0
	for _, b := range r.Bands {
		jam = max(jam, b.JamState)
	}
	if s := r.SignalSecurity; s != nil {
		if s.JamEnabled {
			jam = int(s.JamState)
		}
		if s.SpoofEnabled && s.SpoofState > 0 {
			v.Authenticity = "clear"
			if s.SpoofState >= 2 {
				v.Authenticity = "signal_suspect"
			}
		}
	}
	if jam > 0 && jam <= 3 {
		v.Interference = []string{"", "clear", "warning", "critical"}[jam]
	}
	return v
}

type ReceiverTransition struct {
	Station, Kind, Before, After string
	Time                         time.Time
}
type receiverTrack struct {
	at, lastWarning time.Time
	value           string
}

// Capture edges before the detector tick. Group repeated warnings separated
// by less than 25 seconds of quiet. Authenticity changes always stand alone.
func (st *rfStation) observeReceiver(f *ingest.RawFrame) {
	at, ok := f.WallClockStamp()
	if !ok {
		return
	}
	report := ReadReceiver(f.RF)
	for i, next := range []string{report.Interference, report.Authenticity} {
		track := &st.receiver[i]
		if next == "" || !at.After(track.at) {
			continue
		}
		track.at = at
		if next != "clear" {
			track.lastWarning = at
		} else if i == 0 && track.value == "warning" && at.Sub(track.lastWarning) < 25*time.Second {
			continue
		}
		if track.value == next {
			continue
		}
		prev := track.value
		track.value = next
		if prev == "" && next == "clear" {
			continue
		}
		if prev == "" {
			prev = "unknown"
		}
		kind := []string{"receiver_interference", "receiver_authenticity"}[i]
		edge := ReceiverTransition{st.id, kind, prev, next, f.LocalRecv()}
		// Bound a flapping receiver between drain ticks, preserving the latest state.
		if len(st.edges[i]) == 16 {
			st.edges[i][15] = edge
		} else {
			st.edges[i] = append(st.edges[i], edge)
		}
	}
}

func (s *Store) DrainReceiverEvents() []ReceiverTransition {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	var out []ReceiverTransition
	for _, st := range s.rf {
		for i, edges := range st.edges {
			out = append(out, edges...)
			st.edges[i] = nil
		}
	}
	return out
}
