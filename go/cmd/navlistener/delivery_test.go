package main

import (
	"math"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/wire"
)

func TestSequenceSpan(t *testing.T) {
	var s sequenceSpan
	for _, n := range []uint64{101, 109, 105, 108, 104, 107, 102, 103, 106} {
		if !s.add(n) || s.add(n) {
			t.Fatalf("dedup failed on %d", n)
		}
	}
	if s.add(99) || s.first != 101 || s.high != 109 || s.received != 9 || len(s.gaps) != 0 {
		t.Fatalf("bad span %+v", s)
	}
	for i := uint64(111); i < 300; i += 2 {
		s.add(i)
	}
	if !s.unknown || len(s.gaps) > 64 {
		t.Fatal("did not bound gaps")
	}
	s.add(math.MaxUint64)
	if s.add(math.MaxUint64) {
		t.Fatal("duplicate near wrap")
	}
}

func TestDeliveryAcrossBacklog(t *testing.T) {
	var b deliveryBook
	start := time.Unix(1720000000, 0)
	send := func(n uint64, stamp, recv int) *ingest.RawFrame {
		return &ingest.RawFrame{Source: "test", Session: "one", Seq: n, HasSeq: true, RecvStamped: true,
			Recv: start.Add(time.Duration(stamp) * time.Second), RecvLocal: start.Add(time.Duration(recv) * time.Second)}
	}
	b.observe(send(1, 0, 0))
	b.observe(send(2, 1, 69))
	b.report("test", "one", wire.DeliveryReport{Queued: 9000, Frames: 65536, Used: 1500000, Bytes: 6291456, Oldest: 1224, ProbeAge: 33, Replies: 1, ACKAge: 1225, EndAge: math.MaxUint32}, start.Add(1226*time.Second))
	b.observe(send(4, 2, 1226))
	d := b.stations["test"]
	if d.span.received != 3 || d.span.high != 4 || d.peak != 1224 || d.observed != start.Add(2*time.Second) || !d.end.IsZero() {
		t.Fatalf("replay %+v", d)
	}
	q := send(3, 1, 1227)
	q.Details = &ingest.ObserverDetails{Network: &ingest.BoardNetwork{SpoolRecords: 10140}}
	b.observe(q)
	b.observe(send(2, 1227, 1227)) // duplicate with different timestamp
	if d.span.received != 4 || d.maxQueue != 10140 || d.observed != start.Add(2*time.Second) {
		t.Fatal("board or duplicate changed freshest observation")
	}
	for i := 5; i <= 12655; i++ {
		b.observe(send(uint64(i), 2+(i-4)*1532/12651, 1227+(i-5)*307/12650))
	}
	values := map[string]float64{}
	d.fields(func(k string, v float64) { values[k] = v })
	if values["expected"] != 12655 || values["received"] != 12655 || values["peak_delay"] != 1224 || values["delay"] != 0 || values["peak_records"] != 10140 || values["records"] != 9000 || values["replies"] != 1 || d.end.IsZero() {
		t.Fatalf("recovery %+v", values)
	}
	b.observe(send(12656, 2000, 1535))
	u := send(12657, 1536, 1536)
	u.RecvStamped = false
	b.observe(u)
	if d.observed != start.Add(1534*time.Second) {
		t.Fatal("invalid stamp advanced observation")
	}
	next := send(1, 1540, 1540)
	next.Session = "two"
	b.observe(next)
	b.observe(send(12658, 1535, 1541))
	d = b.stations["test"]
	if d.session != "two" || d.span.received != 1 || !d.reported.IsZero() {
		t.Fatal("old session leaked across boot")
	}
	if len(b.snapshot(start.Add(26*time.Hour))) > 0 || len(b.stations) > 0 {
		t.Fatal("stale station")
	}
}
