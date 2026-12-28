package ingest

import (
	"reflect"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/wire"
)

// Same synthetic satellite, angles, strength and residual as the ESP32
// spool tests. Exercise both the push decoder and private history replay.
func TestProjectedReception(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		raw         []byte
		want        SatCN0
		displayOnly bool
	}{
		{[]byte{3, 4, 0, 1, 0, 5, 13, 47, 30, 0, 123},
			SatCN0{SvID: 5, Extended: true, Used: true, Quality: 6, Cn0: 47, ElevDeg: 30, AziDeg: 123, NoResidual: true}, false},
		{[]byte{3, 2, 0, 1, 0, 5, 13, 47, 0xff, 0xe1},
			SatCN0{SvID: 5, Extended: true, Used: true, Quality: 6, Cn0: 47, ElevDeg: 127, AziDeg: -1, NoGeometry: true, PrResDM: -31}, false},
		{[]byte{3, 32, 0, 1, 0, 5, 13, 30, 0, 123, 0xff, 0xe1},
			SatCN0{SvID: 5, Extended: true, Used: true, Quality: 6, NoStrength: true, ElevDeg: 30, AziDeg: 123, PrResDM: -31}, true},
		{[]byte{3, 0x84, 0, 1, 0, 5, 47, 30, 0, 123},
			SatCN0{SvID: 5, Cn0: 47, ElevDeg: 30, AziDeg: 123, NoResidual: true, ProjectedSBF: true}, true},
		{[]byte{3, 0x86, 0, 1, 0, 5, 47},
			SatCN0{SvID: 5, Cn0: 47, ElevDeg: 127, AziDeg: -1, NoGeometry: true, NoResidual: true, ProjectedSBF: true}, true},
	} {
		f := telemetryToFrame(wire.RawRecord{FrameType: TelemReceptionData, Raw: tc.raw}, "test", now, now)
		if f == nil || !reflect.DeepEqual(f.RF.Sats, []SatCN0{tc.want}) || f.DisplayOnlyReception() != tc.displayOnly {
			t.Fatalf("unexpected projection for %x: %+v", tc.raw, f)
		}
		if encoded := EncodeReceptionData(f.RF.Sats); !reflect.DeepEqual(encoded, tc.raw) {
			t.Fatalf("re-encoded %x as %x", tc.raw, encoded)
		}
		history, err := StoredFrame(StoredInput{Origin: "rf", Kind: "reception", Raw: tc.raw, Local: now})
		if err != nil || !reflect.DeepEqual(history.RF.Sats, f.RF.Sats) || history.DisplayOnlyReception() != tc.displayOnly {
			t.Fatalf("replay of %x: %+v, %v", tc.raw, history, err)
		}
		for n := range tc.raw {
			if _, err := decodeReceptionData(tc.raw[:n]); err == nil {
				t.Fatalf("accepted truncated %x", tc.raw[:n])
			}
		}
	}
	for _, bad := range [][]byte{{3, 0, 0, 0}, {3, 1, 0, 0}, {3, 0x80, 0, 0}, {3, 0x26, 0, 0},
		{3, 4, 0, 114}, {3, 4, 0, 0, 0}, {3, 6, 0, 1, 0, 5, 0xff, 47}} {
		if _, err := decodeReceptionData(bad); err == nil {
			t.Fatalf("accepted %x", bad)
		}
	}
}

func TestObserverUploadSettings(t *testing.T) {
	for _, mask := range []byte{0, 25, 127, 128} {
		body := append(observerGolden(t), 30, 0, 2, 1, mask)
		got, err := decodeObserverDetails(body)
		if err != nil {
			t.Fatal(err)
		}
		if mask > 127 {
			if got.UploadWithheld != nil {
				t.Fatal("recognized unknown sharing bits")
			}
		} else if got.UploadWithheld == nil || *got.UploadWithheld != mask {
			t.Fatalf("did not preserve mask %02x", mask)
		}
	}
}
