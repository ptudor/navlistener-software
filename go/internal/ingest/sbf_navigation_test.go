package ingest

import (
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/metrics"
)

func TestSBFNavigationPages(t *testing.T) {
	for _, tc := range []struct {
		name         string
		block, words int
		svid, source byte
		system       gnss.GNSSID
		signal, sv   int
	}{
		{"GPS L1", 4017, 10, 1, 0, gnss.GPS, 0, 1}, {"GPS L2", 4018, 10, 2, 3, gnss.GPS, 4, 2},
		{"GPS L5", 4019, 10, 32, 4, gnss.GPS, 6, 32}, {"GLONASS L1", 4026, 3, 38, 8, gnss.GLONASS, 0, 1},
		{"GLONASS L2", 4026, 3, 68, 11, gnss.GLONASS, 2, 30}, {"Galileo E1", 4023, 8, 71, 17, gnss.Galileo, 0, 1},
		{"Galileo E5b", 4023, 8, 106, 21, gnss.Galileo, 5, 36}, {"Galileo mixed", 4023, 8, 74, 49, gnss.Galileo, 0, 4},
		{"Galileo E5a", 4022, 8, 80, 20, gnss.Galileo, 3, 10}, {"SBAS L1", 4020, 8, 215, 24, gnss.SBAS, 0, 158},
		{"BeiDou B1I", 4047, 10, 141, 28, gnss.BeiDou, 0, 1}, {"BeiDou B2I", 4047, 10, 180, 29, gnss.BeiDou, 2, 40},
		{"BeiDou B3I", 4047, 10, 223, 30, gnss.BeiDou, 4, 41}, {"BeiDou B2a", 4219, 18, 245, 14, gnss.BeiDou, 8, 63},
		{"BeiDou B1C", 4218, 57, 170, 13, gnss.BeiDou, 6, 30}, {"QZSS L1S", 4228, 8, 182, 33, gnss.QZSS, 1, 2},
		{"QZSS L1CA", 4066, 10, 181, 6, gnss.QZSS, 0, 1}, {"QZSS L1CB", 4066, 10, 183, 38, gnss.QZSS, 12, 3},
		{"NavIC I01", 4093, 10, 191, 15, gnss.NavIC, 0, 1}, {"NavIC I14", 4093, 10, 222, 15, gnss.NavIC, 0, 14},
		{"L6D", 4270, 63, 181, 1, gnss.QZSS, SignalL6D, 1}, {"L6E", 4271, 63, 184, 2, gnss.QZSS, SignalL6E, 4},
		{"QZSS L2", 4067, 10, 187, 7, gnss.QZSS, 4, 7}, {"QZSS L5", 4068, 10, 190, 26, gnss.QZSS, 8, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := make([]byte, 12+4*tc.words)
			body[6], body[7], body[9] = tc.svid, 1, tc.source
			block := sbfWrap(uint16(tc.block), body)
			f, err := RestoreSBF(tc.block, body, block[:8])
			if err != nil {
				t.Fatal(err)
			}
			p, ok := f.SBFNavigation()
			if !ok || p.System != tc.system || p.SvID != tc.sv || p.Signal != tc.signal || p.MixedINAV != (tc.source == 49) {
				t.Fatalf("page %+v ok=%v", p, ok)
			}
		})
	}
}

func TestSBFNavigationRejectsUnverifiedPages(t *testing.T) {
	for _, tc := range []struct {
		name               string
		block, rev, size   int
		svid, pass, source byte
	}{
		{"L6D channel", 4270, 0, 264, 181, 1, 2}, {"L6E channel", 4271, 0, 264, 181, 1, 1},
		{"L6D short", 4270, 0, 260, 181, 1, 1}, {"L6E flags", 4271, 0, 264, 181, 1, 34},
		{"L6D parity", 4270, 0, 264, 181, 0, 1}, {"L6E wrong SV", 4271, 0, 264, 191, 1, 2},
		{"NavIC length", 4093, 0, 48, 191, 1, 15}, {"NavIC flags", 4093, 0, 52, 191, 1, 47},
		{"NavIC invalid PRN gap", 4093, 0, 52, 198, 1, 15}, {"NavIC CRC", 4093, 0, 52, 191, 0, 15},
		{"B1C truncated", 4218, 0, 236, 170, 1, 13}, {"B1C reserved source bits", 4218, 0, 240, 170, 1, 45},
		{"B1C wrong constellation", 4218, 0, 240, 182, 1, 13}, {"B1C unsupported revision", 4218, 1, 240, 170, 1, 13},
		{"L1S CRC flag", 4228, 0, 44, 182, 0, 33}, {"L1S reserved source bits", 4228, 0, 44, 182, 1, 65},
		{"L1S wrong size", 4228, 0, 40, 182, 1, 33}, {"L1S wrong constellation", 4228, 0, 44, 170, 1, 33},
		{"parity failed", 4023, 0, 44, 71, 0, 17}, {"reserved parity status", 4023, 0, 44, 71, 2, 17},
		{"truncated", 4023, 0, 40, 71, 1, 17}, {"missing header fields", 4023, 0, 8, 71, 1, 17},
		{"unexpected size", 4026, 0, 28, 38, 1, 8}, {"unsupported revision", 4023, 1, 44, 71, 1, 17},
		{"foreign satellite", 4017, 0, 52, 71, 1, 0}, {"unknown slot", 4026, 0, 24, 62, 1, 8},
		{"wrong source for block", 4023, 0, 44, 71, 1, 20}, {"undefined source", 4023, 0, 44, 71, 1, 23},
		{"incorrect mixed source", 4023, 0, 44, 71, 1, 53}, {"full byte source", 4047, 0, 52, 141, 1, 60},
		{"ranging block", 4027, 0, 44, 71, 1, 17}, {"status block", 4014, 0, 44, 71, 1, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := make([]byte, tc.size)
			body[6], body[7] = tc.svid, tc.pass
			if len(body) > 9 {
				body[9] = tc.source
			}
			b := sbfWrap(uint16(tc.block|tc.rev<<13), body)
			f, err := RestoreSBF(tc.block, body, b[:8])
			if err != nil {
				t.Fatal(err)
			}
			if p, ok := f.SBFNavigation(); ok {
				t.Fatalf("unexpected navigation evidence: %+v", p)
			}
		})
	}
	body := make([]byte, 52)
	body[6], body[7] = 1, 1
	if _, ok := (&RawFrame{MsgType: 4017, Bytes: body}).SBFNavigation(); ok {
		t.Fatal("published legacy body without verified SBF header")
	}
}

// A Septentrio station's navigation pages belong in the per-source frame counter
// beside a u-blox station's word frames, under the page's own constellation.
func TestNavigationFrameCounterIncludesSBFPages(t *testing.T) {
	const source = "frame-counter-test"
	count := func(system gnss.GNSSID) float64 {
		return testutil.ToFloat64(metrics.FramesTotal.WithLabelValues(source, strconv.Itoa(int(system))))
	}
	page := func(block, words int, svid, passed, signal byte) *RawFrame {
		body := make([]byte, 12+4*words)
		body[6], body[7], body[9] = svid, passed, signal
		wire := sbfWrap(uint16(block), body)
		f, err := RestoreSBF(block, body, wire[:8])
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	countNavigationFrame(source, page(4017, 10, 5, 1, 0))                                     // GPS L1 C/A
	countNavigationFrame(source, page(4023, 8, 77, 1, 17))                                    // Galileo E1
	countNavigationFrame(source, page(4023, 8, 77, 1, 21))                                    // Galileo E5b
	countNavigationFrame(source, page(4023, 8, 77, 0, 17))                                    // failed the receiver's CRC
	countNavigationFrame(source, page(SBFMeasEpochBlock, 10, 5, 1, 0))                        // not a navigation page
	countNavigationFrame(source, &RawFrame{GnssID: gnss.BeiDou, SvID: 7, Words: []uint32{0}}) // a u-blox word frame
	if gps, gal, bds := count(gnss.GPS), count(gnss.Galileo), count(gnss.BeiDou); gps != 1 || gal != 2 || bds != 1 {
		t.Fatalf("frames counted: GPS %v, Galileo %v, BeiDou %v; want 1, 2, 1", gps, gal, bds)
	}
}
