package ingest

import (
	"encoding/binary"
	"reflect"
	"testing"
	"time"
)

func TestRFStatusCaptureReplay(t *testing.T) {
	b := make([]byte, 12+3*8)
	b[6], b[7], b[8] = 3, 8, 3
	for i, mode := range []byte{1, 2, 8} {
		a := b[12+8*i:]
		binary.LittleEndian.PutUint32(a, 1175010000)
		a[4], a[6] = 180, mode|64
		if i == 2 {
			a[7] = 196
		}
	}
	wire := sbfWrap(SBFRFStatusBlock, b)
	f := recordToFrame(sbfRecord(wire), "sbf", "p3")
	s := f.RF.RFStatus
	if !s.SignalSuspect || !s.MessageFailed || len(s.Bands) != 3 || s.Bands[1].PowerDBM != nil || s.Bands[1].Mode != 2 || s.Bands[1].CenterHz != 1175010000 || s.Bands[2].Antenna != 1 || *s.Bands[2].PowerDBM != -60 {
		t.Fatal(s)
	}
	in := StoredInput{Origin: "rf", Kind: "jamming", Raw: wire, Local: time.Now()}
	got, err := StoredFrame(in)
	if err != nil || !reflect.DeepEqual(got.RF, f.RF) {
		t.Fatal(err, got)
	}
	wire[len(wire)-1] ^= 1
	if _, err = StoredFrame(in); err == nil {
		t.Fatal("CRC corruption accepted")
	}
	for _, bad := range [][]byte{b[:11], b[:20], append(b, 0, 0, 0, 0)} {
		if _, err := DecodeSBFRFStatus(bad); err == nil {
			t.Fatal("invalid band layout accepted")
		}
	}
	b[7] = 7
	if _, err := DecodeSBFRFStatus(b); err == nil {
		t.Fatal("short stride")
	}
	b[6], b[8] = 0, 1
	s, err = DecodeSBFRFStatus(b[:12])
	if err != nil || !s.SignalSuspect || s.MessageFailed || s.Bands == nil || len(s.Bands) > 0 {
		t.Fatal(s, err)
	}
	if u := recordToFrame(sbfRecord(sbfWrap(1<<13|SBFRFStatusBlock, b[:12])), "sbf", "p3"); u == nil || u.RF != nil {
		t.Fatal("unknown revision must stay raw")
	}
}
