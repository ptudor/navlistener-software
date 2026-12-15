package state

import (
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
	"github.com/ptudor/navlistener/internal/metrics"
)

// ReceiverReport separates a receiver's own indications from the collector's
// independent integrity assessment. Empty means unobserved or disabled.
type ReceiverReport struct{ Interference, Authenticity string }

// NAVStatusIndication is independent of SEC-SIG. A receiver may send both
// at very different rates. State zero reports no usable assessment.
func NAVStatusIndication(status *ingest.SolutionStatus) string {
	if status != nil {
		switch status.SpoofState {
		case integrity.SpoofNone:
			return "clear"
		case integrity.SpoofIndicated, integrity.SpoofMultiple:
			return "signal_suspect"
		}
	}
	return ""
}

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
	edges           []ReceiverTransition
}

// Capture edges before the detector tick. Group repeated warnings separated
// by less than 25 seconds of quiet. Authenticity changes always stand alone.
func (st *rfStation) observeReceiver(f *ingest.RawFrame) {
	report := ReadReceiver(f.RF)
	st.interference.observeAt(f, "receiver_interference", report.Interference, len(f.RF.Bands) > 0)
	st.authenticity.observe(f, "receiver_authenticity", report.Authenticity)
}

func (track *receiverTrack) observe(f *ingest.RawFrame, kind, next string) {
	track.observeAt(f, kind, next, false)
}
func (track *receiverTrack) observeAt(f *ingest.RawFrame, kind, next string, sameEpoch bool) {
	at, ok := f.WallClockStamp()
	if next == "" || !ok || at.IsZero() || at.Before(track.at) || (!sameEpoch && at.Equal(track.at)) {
		return
	}
	track.at = at
	if next != "clear" {
		track.lastWarning = at
	} else if track.value == "warning" && at.Sub(track.lastWarning) < 25*time.Second {
		return
	}
	if track.value == next {
		return
	}
	prev := track.value
	track.value = next
	if prev == "" && next == "clear" {
		return
	}
	if prev == "" {
		prev = "unknown"
	}
	edge := ReceiverTransition{f.Source, kind, prev, next, f.LocalRecv()}
	// Keep the first 15 edges and the net change since that prefix.
	// Returning to the prefix's final value removes the tail entirely.
	if len(track.edges) == 16 {
		edge.Before = track.edges[14].After
		if edge.After == edge.Before {
			track.edges = track.edges[:15]
			metrics.ReceiverEdgesLost.WithLabelValues(kind).Add(2)
		} else {
			track.edges[15] = edge
			metrics.ReceiverEdgesLost.WithLabelValues(kind).Inc()
		}
	} else {
		track.edges = append(track.edges, edge)
	}
}

func (track *receiverTrack) drain(out []ReceiverTransition) []ReceiverTransition {
	out = append(out, track.edges...)
	track.edges = nil
	return out
}

func (s *Store) DrainReceiverEvents() []ReceiverTransition {
	return s.DrainReceiverEventsAt(s.Generation())
}

// DrainReceiverEventsAt leaves a newer generation's transitions for its own sample.
func (s *Store) DrainReceiverEventsAt(generation uint64) []ReceiverTransition {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if s.Generation() != generation {
		return nil
	}
	var out []ReceiverTransition
	for _, st := range s.rf {
		out = st.interference.drain(out)
		out = st.authenticity.drain(out)
	}
	for _, st := range s.integrity {
		out = st.navStatus.drain(out)
	}
	return out
}
