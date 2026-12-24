package ingest

import (
	"bytes"
	"encoding/binary"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestSBFPositionReplay(t *testing.T) {
	le := binary.LittleEndian
	body := make([]byte, 88)
	le.PutUint32(body, 123000)
	le.PutUint16(body[4:], 2400)
	body[6], body[66] = 4, 12
	le.PutUint64(body[8:], math.Float64bits(0.5))
	le.PutUint64(body[16:], math.Float64bits(-1.0))
	le.PutUint64(body[24:], math.Float64bits(11.25))
	le.PutUint32(body[44:], math.Float32bits(1.5))
	le.PutUint16(body[82:], 123)
	le.PutUint16(body[84:], 234)
	block := sbfWrap(2<<13|SBFPVTGeodeticBlock, body)
	f, err := StoredFrame(StoredInput{Origin: "rf", Kind: "solution", Raw: block, Local: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	p := f.Solution.PVT
	if p.LatE7 != 286478898 || p.LonE7 != -572957795 || p.HeightMM != 11250 || p.VelDMMS != -1500 || p.HAccMM != 1230 || p.VAccMM != 2340 || p.FixType != 3 || p.NumSV != 12 || p.FixFlags != FixFlagOK|FixFlagDifferential|FixFlagCarrierFixed {
		t.Fatalf("normalized position %+v", p)
	}
	wire, err := f.SBFWire()
	if err != nil || !bytes.Equal(wire, block) {
		t.Fatal("lost original block", err)
	}
	live := &RawFrame{MsgType: f.MsgType, Bytes: f.Bytes, SBFHeader: f.SBFHeader}
	if attachSBFTelemetry(live) != "" || !reflect.DeepEqual(live.Solution, f.Solution) {
		t.Fatal("different live and replay solutions")
	}
	for _, tc := range []struct {
		offset int
		value  byte
	}{{6, 3}, {7, 1}, {65, 19}} {
		b := bytes.Clone(body)
		b[tc.offset] = tc.value
		sol, err := decodeSBFPosition(b, 2)
		if err != nil || sol.PVT.FixFlags&FixFlagOK != 0 {
			t.Errorf("accepted invalid fix %+v", tc)
		}
	}
	body[6] = 0x81
	sol, err := decodeSBFPosition(body[:80], 0)
	if err != nil || sol.PVT.FixType != 2 || sol.PVT.HAccMM != 0 {
		t.Fatal("revision 0 2D", err)
	}
	if _, err = decodeSBFPosition(body[:80], 2); err == nil {
		t.Fatal("truncated revision 2")
	}
	le.PutUint64(body[8:], math.Float64bits(math.NaN()))
	if sol, _ := decodeSBFPosition(body, 2); sol.PVT.FixFlags&FixFlagOK != 0 {
		t.Fatal("accepted NaN")
	}
}

func TestSBFPositionRevision3(t *testing.T) {
	body := make([]byte, 88)
	binary.LittleEndian.PutUint32(body, 1000)
	binary.LittleEndian.PutUint16(body[4:], 2400)
	body[6], body[66], body[76] = 1, 19, 0x60 // Stand-alone, NrSV, both authentication flags.
	binary.LittleEndian.PutUint16(body[82:], 45)
	for _, tc := range []struct {
		revision uint16
		size     int
		accept   bool
	}{{3, 88, true}, {3, 80, false}, {4, 88, false}} {
		raw := sbfWrap(tc.revision<<13|SBFPVTGeodeticBlock, body[:tc.size])
		f, err := StoredFrame(StoredInput{Origin: "rf", Kind: "solution", Raw: raw})
		if !tc.accept {
			if err == nil {
				t.Errorf("unexpected solution for %+v", tc)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		p := f.Solution.PVT
		if p.NumSV != 19 || p.HAccMM != 450 || p.FixType != 3 || p.FixFlags != FixFlagOK {
			t.Fatalf("wrong revision 3 position: %+v", p)
		}
		if wire, err := f.SBFWire(); err != nil || !bytes.Equal(wire, raw) {
			t.Fatal("lost revision 3 alert flags", err)
		}
	}
}
