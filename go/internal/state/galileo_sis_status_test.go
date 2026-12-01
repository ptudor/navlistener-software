package state

import (
	"testing"
	"time"

	"github.com/ptudor/gnss"
)

func TestGalileoSISDecisionTable(t *testing.T) {
	cases := []struct {
		name       string
		shs        int
		haveDVS    bool
		dvs        int
		haveSISA   bool
		sisa       int
		dummy      bool
		wantStatus string
		wantCode   int
		wantLevel  int
	}{
		{"incomplete", 0, false, 0, true, 0, false, "", 0, 0},
		{"healthy", 0, true, 0, true, 0, false, GalileoSISHealthy, 1, 0},
		{"spare SISA is not NAPA", 0, true, 0, true, 200, false, GalileoSISHealthy, 1, 0},
		{"out of service", 1, false, 0, false, 0, false, GalileoSISUnhealthy, 3, 2},
		{"in test", 3, false, 0, false, 0, false, GalileoSISUnhealthy, 3, 2},
		{"working without guarantee", 0, true, 1, true, 0, false, GalileoSISMarginal, 2, 1},
		{"NAPA", 0, true, 0, true, 255, false, GalileoSISMarginal, 2, 1},
		{"extended operations", 2, true, 0, true, 125, false, GalileoSISExtendedOperations, 2, 1},
		{"invalid EOM signature", 2, true, 0, true, 124, false, GalileoSISInconsistent, 2, 2},
		{"dummy overrides prior healthy flags", 0, true, 0, true, 0, true, GalileoSISUnhealthy, 3, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &svState{
				key:    Key{G: gnss.Galileo, Sv: 12, Sig: 0},
				health: tc.shs, haveHealth: true,
				galileoDVS: tc.dvs, haveGalileoDVS: tc.haveDVS,
				galileoDummy: tc.dummy,
			}
			if tc.haveSISA {
				st.accKind, st.accIdx = accSISA, tc.sisa
			}
			status, code, level := st.galileoSIS()
			if status != tc.wantStatus || code != tc.wantCode || level != tc.wantLevel {
				t.Fatalf("galileoSIS() = %q/%d/%d, want %q/%d/%d", status, code, level, tc.wantStatus, tc.wantCode, tc.wantLevel)
			}
		})
	}
}

func TestGalileoDummyRequiresFreshStatusInputsToClear(t *testing.T) {
	st := &svState{key: Key{G: gnss.Galileo, Sv: 22, Sig: 3}}
	st.markGalileoDummy(time.Unix(1_700_000_000, 0))
	st.setGalileoHealth(0, 0)
	if !st.galileoDummy {
		t.Fatal("SHS/DVS alone cleared dummy before a fresh SISA")
	}
	st.setGalileoSISA(0)
	if st.galileoDummy {
		t.Fatal("complete post-dummy SHS/DVS/SISA did not clear dummy")
	}
	if status, code, _ := st.galileoSIS(); status != GalileoSISHealthy || code != 1 {
		t.Fatalf("post-dummy status = %q/%d, want healthy/1", status, code)
	}
}

func TestGalileoEOMDoesNotServeModeMarkerAsAccuracy(t *testing.T) {
	st := &svState{
		key:    Key{G: gnss.Galileo, Sv: 12, Sig: 0},
		health: 2, haveHealth: true,
		galileoDVS: 0, haveGalileoDVS: true,
		accKind: accSISA, accIdx: 125,
	}
	row := st.feedSV(time.Unix(1_700_000_000, 0), nil)
	if row.GalileoSISStatus != GalileoSISExtendedOperations || row.AccIndex == nil || *row.AccIndex != 125 {
		t.Fatalf("EOM identity = %q/%v, want extended_operations/125", row.GalileoSISStatus, row.AccIndex)
	}
	if row.SISAValid || row.SISAM != nil {
		t.Fatalf("EOM SISA 125 served as accuracy: valid=%v metres=%v", row.SISAValid, row.SISAM)
	}
}
