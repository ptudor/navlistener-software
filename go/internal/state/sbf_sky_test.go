package state

import (
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
)

func TestSBFSkyTracksOnlyMeasuredSatellites(t *testing.T) {
	now := time.Unix(1700000000, 0)
	f := ingest.RawFrame{Recv: now, Source: "roof", Session: "a", MsgType: ingest.SBFMeasEpochBlock, SBFHeader: make([]byte, 8), Bytes: make([]byte, 44)}
	f.SBFHeader[5] = 32
	b := f.Bytes
	b[6], b[7], b[8] = 1, 20, 12
	b[14], b[16], b[27], b[31] = 5, 10, 100, 1
	b[32], b[34] = 3, 140
	v := ingest.RawFrame{Recv: now, Source: "roof", Session: "a", MsgType: ingest.SBFSatVisibilityBlock, SBFHeader: make([]byte, 8), Bytes: make([]byte, 24)}
	v.Bytes[6], v.Bytes[7], v.Bytes[8], v.Bytes[16] = 2, 8, 5, 7
	v.Bytes[10], v.Bytes[11], v.Bytes[12], v.Bytes[13] = 0x34, 0x30, 0xb8, 0x0b
	s := New(4)
	read := func(at time.Time) *FeedPerRecv {
		out := map[string]FeedSV{"G05@0": {}, "G07@0": {}}
		s.mergeStationReception(out, at)
		if len(out) != 2 || len(out["G07@0"].Perrecv) != 0 {
			t.Fatal("predicted satellite treated as received")
		}
		return out["G05@0"].Perrecv["roof"]
	}
	s.Apply(&v)
	if read(now) != nil {
		t.Fatal("visibility alone is not tracking")
	}
	s.Apply(&f)
	r := read(now)
	if r == nil || r.Cn0DBHz == nil || *r.Cn0DBHz != 45 || r.AziDeg == nil || *r.AziDeg != 123.4 || r.ElevDeg == nil || *r.ElevDeg != 30 || r.Used != nil || r.QI != nil || r.PrResM != nil {
		t.Fatalf("bad sky: %+v", r)
	}
	if read(now.Add(rfStaleAfter+time.Second)) != nil {
		t.Fatal("expired measurement retained")
	}
	for _, change := range []func(*ingest.RawFrame){
		func(x *ingest.RawFrame) { x.Source = "other" },
		func(x *ingest.RawFrame) { x.Session = "other" },
		func(x *ingest.RawFrame) { x.Bytes[4] = 1 },
		func(x *ingest.RawFrame) { x.Recv = now.Add(-6 * time.Second) },
		func(x *ingest.RawFrame) { x.Bytes = x.Bytes[:16] },
		func(x *ingest.RawFrame) { x.Bytes[10], x.Bytes[11] = 255, 255 },
	} {
		s.Reset()
		x := v
		x.Bytes = append([]byte{}, v.Bytes...)
		change(&x)
		s.Apply(&x)
		s.Apply(&f)
		if r := read(now); r == nil || r.AziDeg != nil || r.ElevDeg != nil {
			t.Fatalf("unmatched geometry: %+v", r)
		}
	}
	s.Reset()
	for _, change := range []func([]byte){
		func(b []byte) { b[9] = 128 },
		func(b []byte) { b[31] = 2 },
		func(b []byte) { b[16] = 0 },
		func(b []byte) { b[27], b[34] = 255, 255 },
		func(b []byte) { b[13], b[32] = 32, 32 },
	} {
		x := f
		x.Bytes = append([]byte{}, b...)
		change(x.Bytes)
		s.Apply(&x)
		if read(now) != nil {
			t.Fatal("unusable measurement reported")
		}
	}
}
