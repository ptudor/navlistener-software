package ingest

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/frame"
)

// The mosaic-G5 P3 capture (testdata/README.md): three minutes of the
// navigation-page blocks a P3 station forwarded on 2026-12-01, byte for byte,
// pages that failed the receiver's own check included.
const mosaicCapture = "testdata/mosaic_g5_navigation.sbf"

// mosaicPages replays the capture through the SBF scanner, so every block has
// passed the block CRC, and returns the verified navigation pages.
func mosaicPages(t *testing.T) (pages []*RawFrame, blocks int) {
	t.Helper()
	file, err := os.Open(mosaicCapture)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	now := time.Date(2026, 12, 1, 22, 25, 0, 0, time.UTC)
	err = ReplaySBF(file, "mosaic", func() time.Time { return now }, func(f *RawFrame) {
		blocks++
		if _, ok := f.SBFNavigation(); ok {
			pages = append(pages, f)
		}
	}, func(kind string) { t.Errorf("scan: %s", kind) })
	if err != nil {
		t.Fatal(err)
	}
	return pages, blocks
}

// sbfDecoderCheck runs the collector's own integrity check for a page's message.
func sbfDecoderCheck(f *RawFrame, page SBFNavigationPage, words []uint32) error {
	var err error
	switch f.MsgType {
	case 4017:
		_, err = frame.DecodeGPSLNAV(words)
	case 4018, 4019:
		_, err = frame.DecodeGPSCNAV(page.System, words)
	case 4026:
		_, err = frame.DecodeGLONASSString(words)
	case 4022:
		_, err = frame.DecodeGalileoFNAV(words)
	case 4023:
		if _, err = frame.DecodeGalileoINAV(words); errors.Is(err, frame.ErrGalileoAlertPage) {
			err = nil
		}
	case 4047:
		if !frame.BeiDouParityValid(words) {
			err = frame.ErrBadBCH
		}
	case 4219:
		var m *frame.BeiDouBCNAV2
		if m, err = frame.DecodeBeiDouBCNAV2(words); err == nil && m.PRN != page.SvID {
			err = errors.New("B-CNAV2 PRN differs from the block's satellite")
		}
	default:
		err = errors.New("no decoder")
	}
	return err
}

// broadcastBits reduces a message to the bits both receiver families deliver: the
// whole message through its check bits, without tail bits, padding or receiver
// bookkeeping. kind is the SBF block number of the message family.
func broadcastBits(kind int, words []uint32) string {
	var ranges [][2]int // [first bit, bit count) over 32-bit words
	switch kind {
	case 4017, 4047: // ten 30-bit words, right-aligned
		out := make([]byte, 40)
		for i := 0; i < 10; i++ {
			binary.BigEndian.PutUint32(out[4*i:], words[i]&0x3FFFFFFF)
		}
		return string(out)
	case 4018, 4019:
		ranges = [][2]int{{0, 300}}
	case 4026:
		ranges = [][2]int{{0, 85}}
	case 4022:
		ranges = [][2]int{{0, 238}}
	case 4023:
		ranges = [][2]int{{0, 114}, {128, 106}}
	case 4219:
		ranges = [][2]int{{0, 288}}
	}
	out := make([]byte, 4*len(words))
	for _, r := range ranges {
		for i := r[0]; i < r[0]+r[1]; i++ {
			if words[i/32]>>(31-i%32)&1 != 0 {
				out[i/8] |= 1 << (7 - i%8)
			}
		}
	}
	return string(out)
}

// Every page the receiver verified also passes the collector's own check after
// conversion, and wherever a u-blox receiver delivered the same broadcast the
// two are bit for bit the same message. The u-blox frames are the historian's
// rows for the same satellites and minutes, from u-blox receivers elsewhere.
func TestSBFNavigationWordsMatchUblox(t *testing.T) {
	type signal struct {
		system gnss.GNSSID
		sv     int
		kind   int // SBF block of the message family
		sig    int // canonical signal
		sow    int // BeiDou D1 only: the subframe's second of week
	}
	// A D1 subframe names its own second of week (BDS-SIS-B1I-3.0 §5.2.4.3), which
	// tells a subframe no u-blox receiver delivered from one it delivered differently.
	d1SOW := func(words []uint32) int { return int(words[0]>>4&0xFF)<<12 | int(words[1]>>18&0xFFF) }
	ublox := map[signal]map[string]bool{}
	file, err := os.Open("testdata/mosaic_g5_navigation_ublox.csv")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		fields := strings.Split(lines.Text(), ",")
		if len(fields) != 5 {
			t.Fatalf("u-blox row: %q", lines.Text())
		}
		var n [4]int
		for i := range n {
			if n[i], err = strconv.Atoi(fields[i]); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := hex.DecodeString(fields[4])
		if err != nil || len(raw)%4 != 0 {
			t.Fatalf("u-blox words: %q", fields[4])
		}
		words := make([]uint32, len(raw)/4)
		for i := range words {
			words[i] = binary.BigEndian.Uint32(raw[4*i:])
		}
		system, sig := gnss.GNSSID(n[0]), n[2]
		var kind int
		switch {
		case system == gnss.GPS && sig == 0:
			kind = 4017
		case system == gnss.GPS && sig == 6:
			kind = 4019
		case system == gnss.GLONASS:
			kind = 4026
		case system == gnss.Galileo && sig == 3:
			kind = 4022
		case system == gnss.Galileo && sig == 1:
			kind, sig = 4023, 0 // E1-B, the row's canonical E1
		case system == gnss.BeiDou && sig == 0:
			kind = 4047
		case system == gnss.BeiDou && sig == 8:
			kind = 4219
		default:
			t.Fatalf("u-blox row of an unexpected signal: %q", lines.Text())
		}
		key := signal{system: system, sv: n[1], kind: kind, sig: sig}
		if kind == 4047 {
			key.sow = d1SOW(words)
		}
		if ublox[key] == nil {
			ublox[key] = map[string]bool{}
		}
		ublox[key][broadcastBits(kind, words)] = true
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}

	type tally struct{ pages, withUblox, same int }
	got := map[string]*tally{}
	count := func(name string) *tally {
		if got[name] == nil {
			got[name] = &tally{}
		}
		return got[name]
	}
	pages, blocks := mosaicPages(t)
	for _, f := range pages {
		page, _ := f.SBFNavigation()
		words, ok := f.SBFNavigationWords()
		if !ok {
			t.Fatalf("block %d has no conversion", f.MsgType)
		}
		if err := sbfDecoderCheck(f, page, words); err != nil {
			t.Fatalf("block %d of %c%02d signal %d, verified by the receiver, fails the collector's check: %v",
				f.MsgType, page.System.Letter(), page.SvID, page.Signal, err)
		}
		name := map[int]string{4017: "GPS L1 C/A", 4019: "GPS L5", 4022: "Galileo E5a", 4219: "BeiDou B2a"}[f.MsgType]
		switch {
		case f.MsgType == 4026:
			name = map[int]string{0: "GLONASS L1OF", 2: "GLONASS L2OF"}[page.Signal]
		case f.MsgType == 4023:
			name = map[int]string{0: "Galileo E1", 5: "Galileo E5b"}[page.Signal]
		case f.MsgType == 4047:
			name = map[int]string{0: "BeiDou B1I", 4: "BeiDou B3I"}[page.Signal]
		}
		if name == "" {
			t.Fatalf("unexpected page: block %d signal %d", f.MsgType, page.Signal)
		}
		c := count(name)
		c.pages++
		key := signal{system: page.System, sv: page.SvID, kind: f.MsgType, sig: page.Signal}
		if f.MsgType == 4047 {
			key.sow = d1SOW(words)
		}
		switch name {
		case "GLONASS L2OF":
			key.sig = 0 // held to the satellite's L1OF frames: both bands carry one string
		case "BeiDou B3I":
			// Subframes 1 to 3 are the B1I subframes of the same second of week;
			// subframes 4 and 5 are not compared (some B3I pages differ).
			if fra := words[0] >> 12 & 7; fra > 3 {
				continue
			}
			key.sig = 0
		}
		if seen := ublox[key]; seen != nil {
			c.withUblox++
			if seen[broadcastBits(f.MsgType, words)] {
				c.same++
			}
		}
	}

	// The capture's own counts: pages, pages a u-blox receiver also delivered, and
	// pages identical to it. No page differs. The rest are satellites or subframes
	// no u-blox receiver delivered, and every E5b page, which none of them tracks.
	want := map[string]tally{
		"GPS L1 C/A": {52, 52, 52}, "GPS L5": {57, 57, 57},
		"GLONASS L1OF": {70, 70, 70}, "GLONASS L2OF": {90, 90, 90},
		"Galileo E1": {96, 96, 96}, "Galileo E5a": {18, 18, 18}, "Galileo E5b": {245, 0, 0},
		"BeiDou B1I": {100, 27, 27}, "BeiDou B3I": {90, 54, 54}, "BeiDou B2a": {148, 134, 134},
	}
	if blocks != 1744 || len(pages) != 966 {
		t.Fatalf("capture changed: %d blocks, %d verified pages", blocks, len(pages))
	}
	for name, w := range want {
		if g := got[name]; g == nil || *g != w {
			t.Errorf("%s: pages, with a u-blox frame, identical = %+v, want %+v", name, g, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("message families: %d, want %d", len(got), len(want))
	}
}

// A GLONASS page carries its frequency channel as a u-blox receiver numbers it.
func TestSBFNavigationGLONASSChannel(t *testing.T) {
	body := make([]byte, 24)
	body[6], body[7], body[9], body[10] = 43, 1, 8, 5 // slot 6, L1, FreqNr 5: channel -3
	wire := sbfWrap(4026, body)
	f, err := RestoreSBF(4026, body, wire[:8])
	if err != nil {
		t.Fatal(err)
	}
	if page, ok := f.SBFNavigation(); !ok || page.SvID != 6 || page.FreqID != 4 {
		t.Fatalf("page %+v ok=%v, want slot 6 on u-blox freqId 4", page, ok)
	}
}
