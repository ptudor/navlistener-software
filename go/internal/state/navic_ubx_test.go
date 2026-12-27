package state

import (
	"bytes"
	"encoding/hex"
	"reflect"
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/ingest"
)

// Synthetic RXM-SFRBX v2 for I14, subframes 1–4. Packed independently of
// the SBF fixture with polynomial division by 0x1864cfb, six zero tail
// bits and nonzero 28-bit padding (0xabcdef0). These are not RF captures.
var navicUBX = []string{
	"b56202133000070e00000a0002008098080000000000030000000000003c20001100000000000000000000000000e49b2303f0debc0a2fa3",
	"b56202133000070e00000a00020008990800000000000000c033402b030000000000000000000000000000000000ac839900f0debc0accc3",
	"b56202133000070e00000a0002009199080000000020000000000000000000000000000000000000000000000000a8e54138f0debc0a52c3",
	"b56202133000070e00000a000200199a0800000000200000000000000000000000000000000000000000000000002887c03bf0debc0a7fa1",
}

func readNavICUBX(t *testing.T, sf int, at time.Time) *ingest.RawFrame {
	t.Helper()
	packet, err := hex.DecodeString(navicUBX[sf-1])
	if err != nil {
		t.Fatal(err)
	}
	var f *ingest.RawFrame
	err = ingest.ReplayUBX(bytes.NewReader(packet), "x20", func() time.Time { return at },
		func(r *ingest.RawFrame) { f = r }, func(reason string) { t.Fatal(reason) })
	if err != nil || f == nil || len(f.Words) != 10 || f.GnssID != gnss.NavIC || f.SvID != 14 || f.SigID != 0 {
		t.Fatalf("subframe %d: %v %+v", sf, err, f)
	}
	return f
}

func TestNavICReceiverParity(t *testing.T) {
	x20, p3 := New(2), New(2)
	for sf := 1; sf <= 4; sf++ {
		at := bcnav1TestTime.Add(time.Duration(sf-1) * 12 * time.Second)
		f := readNavICUBX(t, sf, at)
		original := bytes.Clone(f.RawBytes())
		x20.Apply(f)
		if !bytes.Equal(original, f.RawBytes()) {
			t.Fatal("changed historian words")
		}
		p3.Apply(regionalNav(t, sf, at, "p3", 3312))
		got, want := x20.FeedSVs(at)["I14@0"], p3.FeedSVs(at)["I14@0"]
		if got.NavICL5 == nil || got.NavICL5.Subframe != sf || !reflect.DeepEqual(got.NavICL5, want.NavICL5) ||
			!reflect.DeepEqual(got.NavICPair, want.NavICPair) || (sf >= 2 && got.NavICPair == nil) {
			t.Fatalf("SF%d: mismatched UBX and SBF reception: %+v / %+v", sf, got, want)
		}
		if got.HealthCode != 0 || len(x20.DecodedSVs(at)) != 0 {
			t.Fatal("entered integrity evidence")
		}
		if caps := x20.FeedStationCapabilities(at)["x20"]; len(caps) != 1 || caps[0].Gnss != 7 || int(caps[0].Count) != sf {
			t.Fatalf("capabilities %+v", caps)
		}
	}
}

func TestNavICWordRejection(t *testing.T) {
	now := bcnav1TestTime
	for name, damage := range map[string]func(*ingest.RawFrame){
		"CRC":          func(f *ingest.RawFrame) { f.Words[3] ^= 1 },
		"tail":         func(f *ingest.RawFrame) { f.Words[9] ^= 1 << 28 },
		"short":        func(f *ingest.RawFrame) { f.Words = f.Words[:9] },
		"extra":        func(f *ingest.RawFrame) { f.Words = append(f.Words, 0) },
		"other signal": func(f *ingest.RawFrame) { f.SigID = 1 },
		"other PRN":    func(f *ingest.RawFrame) { f.SvID = 13 },
		"out of range": func(f *ingest.RawFrame) { f.SvID = 15 },
		"no source":    func(f *ingest.RawFrame) { f.Source = "" },
		"no time":      func(f *ingest.RawFrame) { f.Recv = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			s := New(1)
			f := readNavICUBX(t, 3, now)
			damage(f)
			s.Apply(f)
			if len(s.FeedSVs(now)) != 0 || len(s.FeedStationCapabilities(now)[f.Source]) != 0 {
				t.Fatal("invalid frame counted")
			}
		})
	}
	s := New(2)
	s.Apply(readNavICUBX(t, 1, now))
	at := now.Add(12 * time.Second)
	s.Apply(regionalNav(t, 2, at, "p3", 3312))
	if row := s.FeedSVs(at)["I14@0"]; row.NavICL5 == nil || row.NavICPair != nil {
		t.Fatal("paired different receivers")
	}
}
