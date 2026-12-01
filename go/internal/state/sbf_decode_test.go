package state

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
	"github.com/ptudor/navlistener/internal/ingest"
)

// mosaicCaptureFrames replays the mosaic-G5 P3 navigation capture
// (ingest/testdata/README.md) and stamps each block with its own time of
// transmission: the block's GPS week and time of week, less the 18 leap seconds.
func mosaicCaptureFrames(t *testing.T) (frames []*ingest.RawFrame, end time.Time) {
	t.Helper()
	file, err := os.Open("../ingest/testdata/mosaic_g5_navigation.sbf")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gpsEpoch := time.Date(1980, 1, 6, 0, 0, 0, 0, time.UTC)
	err = ingest.ReplaySBF(file, "p3", time.Now, func(f *ingest.RawFrame) {
		tow := time.Duration(binary.LittleEndian.Uint32(f.Bytes[0:])) * time.Millisecond
		week := time.Duration(binary.LittleEndian.Uint16(f.Bytes[4:])) * 7 * 24 * time.Hour
		f.Recv = gpsEpoch.Add(week + tow - 18*time.Second)
		if f.Recv.After(end) {
			end = f.Recv
		}
		frames = append(frames, f)
	}, func(kind string) { t.Errorf("scan: %s", kind) })
	if err != nil {
		t.Fatal(err)
	}
	return frames, end.Add(time.Second)
}

// mosaicPage returns the first verified page of the capture that want accepts.
func mosaicPage(t *testing.T, want func(f *ingest.RawFrame, page ingest.SBFNavigationPage) bool) *ingest.RawFrame {
	t.Helper()
	frames, _ := mosaicCaptureFrames(t)
	for _, f := range frames {
		if page, ok := f.SBFNavigation(); ok && want(f, page) {
			return f
		}
	}
	t.Fatal("the capture has no such page")
	return nil
}

// rewrapSBF returns f's page with its body changed and its block CRC recomputed,
// as a receiver would have framed that body.
func rewrapSBF(t *testing.T, f *ingest.RawFrame, change func(body []byte)) *ingest.RawFrame {
	t.Helper()
	body := append([]byte(nil), f.Bytes...)
	change(body)
	block := sbfBlock(uint16(f.MsgType), body)
	out, err := ingest.RestoreSBF(f.MsgType, body, block[:8])
	if err != nil {
		t.Fatal(err)
	}
	out.Source, out.Recv = f.Source, f.Recv
	return out
}

func rowDistance(t *testing.T, a, b FeedSV) float64 {
	t.Helper()
	if a.XM == nil || b.XM == nil || a.PosAtUnixNs != b.PosAtUnixNs {
		t.Fatalf("rows %s@%d and %s@%d have no position at one epoch", a.Name, a.SigID, b.Name, b.SigID)
	}
	return math.Sqrt(math.Pow(*a.XM-*b.XM, 2) + math.Pow(*a.YM-*b.YM, 2) + math.Pow(*a.ZM-*b.ZM, 2))
}

// Three minutes of a mosaic-G5's verified navigation pages, decoded centrally:
// every message family the collector decodes from a u-blox receiver gives the
// same health, orbit and detector input from a Septentrio page.
func TestSeptentrioPagesDecodeLikeUbloxFrames(t *testing.T) {
	frames, now := mosaicCaptureFrames(t)
	s := New(4)
	verified := map[CapSignal]uint64{}
	for _, f := range frames {
		if page, ok := f.SBFNavigation(); ok {
			verified[CapSignal{Gnss: int(page.System), Sig: page.Signal}]++
		}
		s.Apply(f)
	}
	s.Propagate(now)
	rows, detector := s.FeedSVs(now), s.DecodedSVs(now)

	type row struct {
		health int  // health_code
		orbit  bool // an assembled ephemeris with a propagated position
	}
	want := map[string]row{
		// GPS L1 C/A from GPSRawCA; G19 delivered no subframe 1 in the window.
		"G19@0": {0, false}, "G20@0": {1, true}, "G22@0": {1, true},
		// GPS L5 CNAV: the pre-operational carrier flag.
		"G06@6": {3, true}, "G30@6": {3, true},
		// GLONASS strings from either band build the one @0 entry.
		"R19@0": {1, true}, "R20@0": {1, true}, "R20@2": {1, false},
		// Galileo E1 I/NAV, E5a F/NAV, and the E5b status subset.
		"E23@0": {0, false}, "E28@0": {1, true}, "E29@3": {1, true},
		"E21@5": {1, false}, "E23@5": {0, false}, "E28@5": {1, false}, "E29@5": {1, false},
		// BeiDou B1I and B3I D1, and B2a B-CNAV2.
		"C11@0": {1, true}, "C28@0": {1, true}, "C30@0": {1, true}, "C36@0": {1, true},
		"C12@4": {1, true}, "C19@4": {1, true}, "C36@4": {1, true},
		"C11@8": {1, true}, "C12@8": {1, true}, "C19@8": {1, true}, "C22@8": {1, true}, "C27@8": {1, true},
	}
	names := make([]string, 0, len(rows))
	for name := range rows {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		got, w, known := rows[name], want[name], false
		if _, known = want[name]; !known {
			t.Errorf("unexpected row %s: %+v", name, got)
			continue
		}
		orbit := got.EphAgeM != nil && got.XM != nil
		if got.HealthCode != w.health || orbit != w.orbit {
			t.Errorf("%s: health_code %d, orbit %v; want %d, %v", name, got.HealthCode, orbit, w.health, w.orbit)
		}
		// A row with decoded health or an orbit is detector input; a bare receipt is not.
		_, input := detector[name]
		if decoded := got.HealthCode != 0 && name != "R20@2"; input != decoded {
			t.Errorf("%s: detector input %v, want %v", name, input, decoded)
		}
		if got.WnMismatch != nil && *got.WnMismatch {
			t.Errorf("%s: broadcast week disagrees with the capture's own time", name)
		}
	}
	if len(rows) != len(want) {
		t.Errorf("%d rows, want %d: %v", len(rows), len(want), names)
	}
	for _, name := range []string{"E21@5", "E28@5", "E29@5", "E28@0", "E29@3"} {
		if rows[name].GalileoSISStatus != GalileoSISHealthy {
			t.Errorf("%s: SIS status %q", name, rows[name].GalileoSISStatus)
		}
	}

	// Each verified page counts once toward the station's capability.
	caps := s.FeedStationCapabilities(now)["p3"]
	for _, c := range caps {
		if c.Count != verified[CapSignal{Gnss: c.Gnss, Sig: c.Sig}] {
			t.Errorf("capability %d:%d counted %d of %d verified pages", c.Gnss, c.Sig, c.Count, verified[CapSignal{Gnss: c.Gnss, Sig: c.Sig}])
		}
	}
	if len(caps) != len(verified) || len(caps) != 10 {
		t.Errorf("capabilities %+v, verified %v", caps, verified)
	}

	// B1I and B3I carry one ephemeris, so one position; the clock differs only in
	// the group delay, which a B3I user does not apply (BDS-SIS-B3I-1.0 §5.2.4.10).
	if d := rowDistance(t, rows["C36@0"], rows["C36@4"]); d != 0 {
		t.Errorf("C36 B1I and B3I positions differ by %g m", d)
	}
	clock := func(sig int) (tgd, af0 float64, tgd1 float64) {
		key := Key{G: gnss.BeiDou, Sv: 36, Sig: sig}
		sh := s.shardFor(key)
		sh.mu.Lock()
		defer sh.mu.Unlock()
		st := sh.m[key]
		return st.clk.TGD, st.clk.Af0, st.bd1.TGD1
	}
	b1TGD, b1Af0, tgd1 := clock(0)
	b3TGD, b3Af0, _ := clock(4)
	if tgd1 == 0 || b1TGD != tgd1 || b3TGD != 0 || b1Af0 != b3Af0 {
		t.Errorf("C36 clocks: B1I TGD %g (broadcast TGD1 %g), B3I TGD %g, af0 %g and %g", b1TGD, tgd1, b3TGD, b1Af0, b3Af0)
	}
	// D1 and B-CNAV2 are separate fits of one orbit: metres apart, not kilometres.
	for _, pair := range [][2]string{{"C11@0", "C11@8"}, {"C12@4", "C12@8"}, {"C19@4", "C19@8"}} {
		d := rowDistance(t, rows[pair[0]], rows[pair[1]])
		t.Logf("%s and %s: %.2f m apart", pair[0], pair[1], d)
		if d > 5 {
			t.Errorf("%s and %s are %.1f m apart", pair[0], pair[1], d)
		}
	}
	// The L2OF row serves the health its own strings carried.
	if l1, l2 := rows["R20@0"], rows["R20@2"]; l2.HealthCode != l1.HealthCode || l2.HealthSubcode != l1.HealthSubcode || l2.EphAgeM != nil {
		t.Errorf("R20 L2OF row %+v beside L1OF health %d", l2, l1.HealthCode)
	}
}

// A u-blox receiver tags B3I D1 subframes sigId 4. They decode onto their own
// row, and take no almanac from B3I.
func TestUbloxB3ISubframesDecode(t *testing.T) {
	frames, now := mosaicCaptureFrames(t)
	s := New(2)
	delivered := uint64(0)
	for _, f := range frames {
		page, ok := f.SBFNavigation()
		if !ok || page.System != gnss.BeiDou || page.Signal != 4 {
			continue
		}
		words, _ := f.SBFNavigationWords()
		delivered++
		s.Apply(&ingest.RawFrame{Recv: f.Recv, Source: "x20", GnssID: gnss.BeiDou, SvID: page.SvID, SigID: 4, Words: words})
	}
	s.Propagate(now)
	rows := s.FeedSVs(now)
	for _, name := range []string{"C12@4", "C19@4", "C36@4"} {
		if r := rows[name]; r.HealthCode != 1 || r.EphAgeM == nil || r.XM == nil || r.KlobAlpha == nil {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if len(rows) != 3 {
		t.Errorf("rows: %d", len(rows))
	}
	caps := s.FeedStationCapabilities(now)["x20"]
	if len(caps) != 1 || caps[0].Gnss != 3 || caps[0].Sig != 4 || caps[0].Count != delivered || delivered != 90 {
		t.Errorf("capability %+v for %d subframes", caps, delivered)
	}
	s.almMu.Lock()
	defer s.almMu.Unlock()
	if !s.bdsAlmRef.IsZero() {
		t.Error("B3I subframes set the BeiDou almanac reference")
	}
}

// A page the receiver verified still has to pass the collector's own check and
// name the satellite its block does. One that does not gives nothing at all.
func TestSeptentrioPageMustPassCollectorCheck(t *testing.T) {
	b2a := mosaicPage(t, func(f *ingest.RawFrame, page ingest.SBFNavigationPage) bool { return f.MsgType == 4219 })
	page, _ := b2a.SBFNavigation()
	for name, tc := range map[string]struct {
		change func(body []byte)
		rows   int
	}{
		"as captured":                 {func([]byte) {}, 1},
		"a flipped message bit":       {func(body []byte) { body[12+8] ^= 0x10 }, 0},
		"another satellite's block":   {func(body []byte) { body[6]++ }, 0},
		"a flipped LDPC parity bit":   {func(body []byte) { body[12+60] ^= 0x10 }, 1}, // outside the message
		"failed the receiver's check": {func(body []byte) { body[7] = 0 }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(1)
			s.Apply(rewrapSBF(t, b2a, tc.change))
			rows := s.FeedSVs(b2a.Recv)
			caps := s.FeedStationCapabilities(b2a.Recv)["p3"]
			if len(rows) != tc.rows || len(caps) != tc.rows {
				t.Fatalf("rows %+v, capabilities %+v, want %d of each", rows, caps, tc.rows)
			}
			if tc.rows == 1 && rows[Key{G: page.System, Sv: page.SvID, Sig: 8}.Name()].Name == "" {
				t.Fatalf("rows %+v", rows)
			}
		})
	}
}

// The block does not say whether a BeiDou subframe is D1 or D2. A GEO's is D2,
// which has no decoder: its page stays reception only, like a mixed I/NAV page.
func TestSeptentrioUndecodedPagesStayReceptionOnly(t *testing.T) {
	d1 := mosaicPage(t, func(f *ingest.RawFrame, page ingest.SBFNavigationPage) bool {
		return f.MsgType == 4047 && page.Signal == 0
	})
	s := New(1)
	s.Apply(rewrapSBF(t, d1, func(body []byte) { body[6] = 141 })) // the same bits, labelled C01
	s.Apply(rewrapSBF(t, d1, func(body []byte) { body[9] = 29 }))  // labelled B2I
	rows := s.FeedSVs(d1.Recv)
	page, _ := d1.SBFNavigation()
	b2i := Key{G: gnss.BeiDou, Sv: page.SvID, Sig: 2}.Name()
	for _, name := range []string{"C01@0", b2i} {
		if r, ok := rows[name]; !ok || r.HealthCode != 0 || r.KlobAlpha != nil {
			t.Fatalf("%s: %+v (%v)", name, r, ok)
		}
	}
	if len(rows) != 2 || len(s.DecodedSVs(d1.Recv)) != 0 {
		t.Fatalf("rows %+v", rows)
	}
	if caps := s.FeedStationCapabilities(d1.Recv)["p3"]; len(caps) != 2 || caps[0].Count != 1 || caps[1].Count != 1 {
		t.Fatalf("capabilities %+v", caps)
	}
}

// A Galileo alert page is sent as one sub-page on each band at the same epoch,
// so a Septentrio receiver delivers it as a page built from both bands. The
// collector records that as the alert page it is. Any other pair of the two
// bands stays reception only. The pages are built here: no alert page has been
// captured.
func TestSeptentrioGalileoAlertPair(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	// pair frames an I/NAV page in the decoder's layout as a GALRawINAV block for
	// E27 that the receiver built from both bands and verified.
	pair := func(words []uint32) *ingest.RawFrame {
		navBits := make([]uint32, 8)
		copyBits := func(from, to, n int) {
			for i := 0; i < n; i++ {
				if words[(from+i)/32]>>(31-(from+i)%32)&1 != 0 {
					navBits[(to+i)/32] |= 1 << (31 - (to+i)%32)
				}
			}
		}
		copyBits(0, 0, 114)     // the even part without its tail
		copyBits(128, 114, 120) // the odd part
		block, err := hex.DecodeString(sbfNavigationPage(4023, 70+27, 17|0x20, navBits))
		if err != nil {
			t.Fatal(err)
		}
		f, err := ingest.RestoreSBF(4023, block[8:], block[:8])
		if err != nil {
			t.Fatal(err)
		}
		f.Source, f.Recv = "p3", now
		return f
	}
	nominal := inavWordN(1, 27, 3, nil)
	frame.StampGalileoINAVCRC(nominal)
	alert := inavWordN(1, 27, 3, nil)
	alert[0] |= 1 << 30 // page bit 1: the even part's Page Type, 1 for an alert page
	alert[4] |= 1 << 30 // page bit 129: the odd part's
	frame.StampGalileoINAVCRC(alert)

	for name, tc := range map[string]struct {
		words []uint32
		alert bool
	}{"an alert page": {alert, true}, "a nominal word from two bands": {nominal, false}} {
		t.Run(name, func(t *testing.T) {
			s := New(1)
			s.Apply(pair(tc.words))
			rows := s.FeedSVs(now)
			row, ok := rows["E27@0"]
			if !ok || len(rows) != 1 || row.HealthCode != 0 || row.GalileoSISStatus != "" || row.IOD != nil {
				t.Fatalf("rows: %+v", rows)
			}
			if got := row.GalileoAlertPage != nil && *row.GalileoAlertPage; got != tc.alert {
				t.Fatalf("alert page served = %v, want %v: %+v", got, tc.alert, row)
			}
			caps := s.FeedStationCapabilities(now)["p3"]
			if len(caps) != 1 || caps[0].Gnss != 2 || caps[0].Sig != 0 || caps[0].Count != 1 {
				t.Fatalf("capabilities: %+v", caps)
			}
		})
	}
}
