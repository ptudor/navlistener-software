package state

import (
	"github.com/ptudor/navlistener/internal/ingest"
	"testing"
	"time"
)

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
