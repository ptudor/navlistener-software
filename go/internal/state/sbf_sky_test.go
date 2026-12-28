package state

import (
	"encoding/binary"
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

func TestSBFSatVisibilityRevision1(t *testing.T) {
	now := time.Unix(1700000000, 0)
	frame := func(block, revision int, body []byte) *ingest.RawFrame {
		header := make([]byte, 8)
		binary.LittleEndian.PutUint16(header[4:], uint16(revision<<13|block))
		return &ingest.RawFrame{Recv: now, Source: "roof", Session: "a", MsgType: block, SBFHeader: header, Bytes: body}
	}
	// Only C13 is measured. Its direction follows a visibility-only GPS
	// satellite, so finding it requires advancing by the full SatInfo size.
	m := make([]byte, 32)
	m[6], m[7], m[8], m[14], m[16], m[27] = 1, 20, 12, 153, 1, 100
	v := []byte{
		0, 0, 0, 0, 0, 0, 2, 12,
		5, 0, 0, 0, 0, 0, 1, 2, 5, 0, 0, 0,
		153, 0, 0x34, 0x30, 0xb8, 0x0b, 1, 2, 153, 0, 0, 0,
	}
	for _, tc := range []struct {
		name     string
		revision int
		body     []byte
		angles   bool
	}{
		{"extended SatInfo", 1, v, true},
		{"truncated second record", 1, v[:28], false},
		{"short stride", 1, []byte{0, 0, 0, 0, 0, 0, 1, 8, 153, 0, 0, 0, 0, 0, 0, 0}, false},
		{"unknown revision", 2, v, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(1)
			s.Apply(frame(ingest.SBFMeasEpochBlock, 1, m))
			s.Apply(frame(ingest.SBFSatVisibilityBlock, tc.revision, tc.body))
			out := map[string]FeedSV{"G05@0": {}, "C13@0": {}}
			s.mergeStationReception(out, now)
			r := out["C13@0"].Perrecv["roof"]
			if len(out["G05@0"].Perrecv) != 0 || r == nil || r.Cn0DBHz == nil || *r.Cn0DBHz != 35 {
				t.Fatal("visibility changed which measurements were reported")
			}
			if tc.angles {
				if r.AziDeg == nil || *r.AziDeg != 123.4 || r.ElevDeg == nil || *r.ElevDeg != 30 {
					t.Fatalf("missing or incorrect direction: %+v", r)
				}
			} else if r.AziDeg != nil || r.ElevDeg != nil {
				t.Fatal("invalid visibility supplied angles")
			}
		})
	}
}

func TestSBFTrackingSnapshotAndMeasuredClock(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tt := range []struct {
		name            string
		change          func(*ingest.RawFrame)
		empty, measured bool
	}{
		{"zero groups", func(f *ingest.RawFrame) { f.Bytes = make([]byte, 12) }, true, false},
		{"no code", func(f *ingest.RawFrame) { f.Bytes[16] = 0 }, true, false},
		{"unknown SV", func(f *ingest.RawFrame) { f.Bytes[14] = 110 }, true, false},
		{"truncated secondary", func(f *ingest.RawFrame) { f.Bytes[31] = 1 }, false, false},
		{"revision", func(f *ingest.RawFrame) { f.SBFHeader[5] = 64 }, false, false},
		{"week", func(f *ingest.RawFrame) { f.Bytes[4], f.Bytes[5] = 255, 255 }, false, false},
		{"tow", func(f *ingest.RawFrame) { binary.LittleEndian.PutUint32(f.Bytes, 604800000) }, false, false},
		{"scrambled", func(f *ingest.RawFrame) { f.Bytes[9] = 128 }, false, false},
		{"range without strength", func(f *ingest.RawFrame) { f.Bytes[27] = 255 }, true, true},
		{"valid", func(f *ingest.RawFrame) { f.SBFHeader[5] = 32 }, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := New(1)
			f := ingest.RawFrame{Recv: now, Source: "roof", MsgType: ingest.SBFMeasEpochBlock, SBFHeader: make([]byte, 8), Bytes: make([]byte, 32)}
			f.Bytes[6], f.Bytes[7], f.Bytes[8], f.Bytes[14], f.Bytes[16], f.Bytes[27] = 1, 20, 12, 5, 1, 100
			s.Apply(&f)
			f.Recv = now.Add(time.Second)
			tt.change(&f)
			s.Apply(&f)
			out := map[string]FeedSV{"G05@0": {}}
			s.mergeStationReception(out, f.Recv)
			if (out["G05@0"].Perrecv["roof"] == nil) != tt.empty {
				t.Fatal("wrong tracking")
			}
			want := now
			if tt.measured {
				want = f.Recv
			}
			if got := s.sbfLastMeasured["roof"]; !got.Equal(want) || f.HasSBFCodeMeasurement() != tt.measured {
				t.Fatalf("measured at %v, want %v", got, want)
			}
		})
	}
}
