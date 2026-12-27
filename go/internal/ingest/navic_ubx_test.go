package ingest

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/wire"
)

// Firmware through 35 sends type zero and big-endian words. Exercise the
// push boundary with the synthetic I14 clock subframe from the state tests.
func TestNavICTypeZeroGNF1(t *testing.T) {
	data, err := hex.DecodeString("0008988000000000000000033c0000000011002000000000000000000000000003239be40abcdef0")
	if err != nil {
		t.Fatal(err)
	}
	rec := wire.RawRecord{GnssID: gnss.NavIC, SvID: 14, SigID: 0, FrameType: 0, Raw: data}
	_, got, err := wire.DecodeData(wire.EncodeData(1, rec))
	if err != nil || !wordRecordWellFormed(got, "ubx") || !navRecordBounded(got, "ubx") {
		t.Fatal(err)
	}
	f := recordToFrame(got, "ubx", "x20")
	if f == nil || f.NavType() != 0 || len(f.Words) != 10 || !bytes.Equal(f.RawBytes(), data) {
		t.Fatal("lost type-zero NavIC words")
	}
	nav, err := frame.DecodeNavICL5(f.Words)
	if err != nil || nav.Clock == nil || nav.Clock.IODEC != 17 || nav.NextTOW != 52812 {
		t.Fatalf("clock %+v: %v", nav, err)
	}
}
