package state

import (
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
)

func TestNAVStatusTransitionsIndependentOfSEC(t *testing.T) {
	s := New(1)
	status := func(sec int64, value byte) {
		s.Apply(&ingest.RawFrame{Source: "sample", Recv: time.Unix(sec, 0), Solution: &ingest.ReceiverSolution{
			Status: &ingest.SolutionStatus{SpoofState: value},
		}})
	}
	status(1, 2)
	status(2, 3)
	status(3, 0)
	status(1, 1)
	s.Apply(&ingest.RawFrame{Source: "sample", Recv: time.Unix(4, 0), RF: &ingest.RawRF{
		SignalSecurity: &ingest.SignalSecurity{SpoofEnabled: true, SpoofState: 1},
	}})
	edges := s.DrainReceiverEvents()
	if len(edges) != 1 || edges[0].Kind != "receiver_nav_status" || edges[0].After != "signal_suspect" {
		t.Fatal(edges)
	}
	status(5, 1)
	if edges := s.DrainReceiverEvents(); len(edges) != 1 || edges[0].After != "clear" || edges[0].Before != "signal_suspect" {
		t.Fatal(edges)
	}
	status(6, 2)
	s.Reset()
	if edges := s.DrainReceiverEvents(); len(edges) != 0 {
		t.Fatal("pending event survived audience reset", edges)
	}
}

func TestReceiverTransitions(t *testing.T) {
	s := New(16)
	apply := func(sec int64, r *ingest.RawRF) {
		s.Apply(&ingest.RawFrame{Source: "sample", RF: r, Recv: time.Unix(sec, 0)})
	}
	status := func(sec int64, mode, flags byte) {
		apply(sec, &ingest.RawRF{RFStatus: &ingest.SBFRFStatus{Flags: flags, Bands: []ingest.SBFRFBand{{Mode: mode}}}})
	}
	status(10, 1, 0)
	status(11, 2, 1)
	status(12, 2, 0)
	status(11, 1, 0)
	edges := s.DrainReceiverEvents()
	if len(edges) != 3 || edges[0].After != "canceled" || edges[1].After != "signal_suspect" || edges[2].After != "clear" {
		t.Fatal(edges)
	}
	status(13, 8, 2)
	status(14, 0, 2)
	if e := s.DrainReceiverEvents(); len(e) != 2 || e[0].After != "unmitigated" || e[1].After != "message_failed" {
		t.Fatal(e)
	}
	band := func(sec int64, j int) { apply(sec, &ingest.RawRF{Bands: []ingest.RFBand{{JamState: j}}}) }
	band(20, 2)
	band(21, 1)
	band(32, 2)
	band(33, 1)
	band(62, 0)
	if e := s.DrainReceiverEvents(); len(e) != 1 || e[0].After != "warning" {
		t.Fatal(e)
	}
	band(63, 1)
	if e := s.DrainReceiverEvents(); len(e) != 1 || e[0].After != "clear" {
		t.Fatal(e)
	}
}
