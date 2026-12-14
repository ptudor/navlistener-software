package state

import (
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
)

// satList is one satellite list: n satellites locked at a healthy C/N₀ and the rest of
// eight listed with none, as a receiver lists what it is still searching for.
func satList(source string, at time.Time, locked int) *ingest.RawFrame {
	sats := make([]ingest.SatCN0, 8)
	for i := range sats {
		sats[i] = ingest.SatCN0{GnssID: 0, SvID: i + 1, ElevDeg: 20 + 8*i, Extended: true, Quality: 1}
		if i < locked {
			sats[i].Cn0, sats[i].Quality, sats[i].Used = 40, 7, true
		}
	}
	return &ingest.RawFrame{Source: source, Recv: at, MsgType: ingest.TelemReceptionData, RF: &ingest.RawRF{Sats: sats}}
}

func TestLockedSatellites(t *testing.T) {
	sats := []ingest.SatCN0{
		{Cn0: 40, Extended: true, Quality: 7, Used: true}, // carrier locked
		{Cn0: 30, Extended: true, Quality: 4},             // code locked, not yet used
		{Cn0: 18, Extended: true, Quality: 3, Used: true}, // detected but unusable
		{Cn0: 0, Extended: true, Quality: 7},              // no signal measured
		{Cn0: 35, Used: true},                             // no quality indicator: used stands in
		{Cn0: 35},                                         // and unused does not count
	}
	if n := lockedSatellites(sats); n != 3 {
		t.Fatalf("locked %d, want 3", n)
	}
	if n := lockedSatellites(nil); n != 0 {
		t.Fatalf("an empty list locked %d", n)
	}
}

func TestReplayedListCannotCreateOrClearALoss(t *testing.T) {
	s := New(1)
	now := time.Unix(1_800_000_000, 0)
	push := func(age int, locked int) StationRF {
		f := satList("roof", now.Add(-time.Duration(age)*time.Second), locked)
		if locked == 0 {
			f.RF.Sats = nil
		}
		f.RecvLocal, f.RecvStamped = now, true
		s.Apply(f)
		return s.FeedStationRF(now)["roof"]
	}
	push(10, 8)
	if rf := push(20, 0); rf.SignalsLost || rf.Cn0Mean == nil {
		t.Fatal("a delayed empty snapshot created a loss", rf)
	}
	if rf := push(5, 0); !rf.SignalsLost || rf.Cn0Mean != nil {
		t.Fatal("a current empty snapshot retained a previous fit", rf)
	}
	if rf := push(10, 8); !rf.SignalsLost || rf.Cn0Mean != nil {
		t.Fatal("a delayed snapshot cleared a loss", rf)
	}
}

// TestSignalsLostNeedsSignalsToLose: the collapse is claimed only of a station that has
// been seen tracking, while its receiver keeps sending satellite lists with none locked.
func TestSignalsLostNeedsSignalsToLose(t *testing.T) {
	const id = "roof"
	t0 := time.Unix(1_800_000_000, 0)
	lost := func(s *Store, at time.Time) bool { return s.FeedStationRF(at)[id].SignalsLost }

	// Never seen tracking: an antenna that was never connected is not a loss.
	s := New(1)
	s.Apply(rfSample(id, 0, 3000, 0, 2, t0))
	s.Apply(satList(id, t0, 0))
	if lost(s, t0) {
		t.Fatal("a station never seen tracking was called a loss")
	}
	// Four locked are short of the count that shows a working antenna.
	s.Apply(satList(id, t0.Add(time.Second), cn0MinSats-1))
	s.Apply(satList(id, t0.Add(2*time.Second), 0))
	if lost(s, t0.Add(2*time.Second)) {
		t.Fatal("a station seen with four satellites was called a loss")
	}
	// Seen tracking, then nothing: a loss, for as long as the lists say so.
	s.Apply(satList(id, t0.Add(3*time.Second), cn0MinSats))
	if lost(s, t0.Add(3*time.Second)) {
		t.Fatal("a tracking station was called a loss")
	}
	s.Apply(satList(id, t0.Add(4*time.Second), 0))
	if !lost(s, t0.Add(4*time.Second)) {
		t.Fatal("every signal lost, and no loss reported")
	}
	// A list of no satellites at all is as empty as one of unlocked ones.
	s.Apply(&ingest.RawFrame{Source: id, Recv: t0.Add(5 * time.Second), MsgType: ingest.TelemReceptionData, RF: &ingest.RawRF{}})
	if !lost(s, t0.Add(5*time.Second)) {
		t.Fatal("an empty satellite list ended the loss")
	}
	// One satellite locked again is not a collapse.
	s.Apply(satList(id, t0.Add(6*time.Second), 1))
	if lost(s, t0.Add(6*time.Second)) {
		t.Fatal("a station with a satellite locked was called a loss")
	}
}

// TestSignalsLostStopsSpeakingWithTheLists: when the satellite lists stop while the
// receiver's RF reports go on, the last list does not speak for ever.
func TestSignalsLostStopsSpeakingWithTheLists(t *testing.T) {
	const id = "roof"
	t0 := time.Unix(1_800_000_000, 0)
	s := New(1)
	s.Apply(satList(id, t0, 8))
	s.Apply(satList(id, t0.Add(time.Second), 0))
	later := t0.Add(time.Second + rfStaleAfter)
	s.Apply(rfSample(id, 0, 3000, 0, 2, later))
	if !s.FeedStationRF(later)[id].SignalsLost {
		t.Fatal("the loss lapsed inside the staleness bound")
	}
	later = later.Add(time.Second)
	s.Apply(rfSample(id, 0, 3000, 0, 2, later))
	rf, ok := s.FeedStationRF(later)[id]
	if !ok || rf.SignalsLost {
		t.Fatalf("a stale satellite list still speaks: %+v (listed=%v)", rf, ok)
	}
}
