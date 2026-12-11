package frame

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"

	"github.com/ptudor/gnss"
)

// Messages of QZS-2 (J02) as one ZED-X20P delivered them on 2026-12-11. Every
// expected value below was computed from these words by a separate program
// written from the ICD's figures and tables.
var (
	l1sDCReport = []uint32{0x53adf62c, 0x51800547, 0xe4a97855, 0x2f32abc7, 0x00000000, 0x00000000, 0x00000013, 0x94582440}
	l1sDCX      = []uint32{0x9ab0600d, 0xe0000000, 0x00000000, 0x00000000, 0x00000000, 0x00000000, 0x00000002, 0x5cf4fbc0}
	// The first, second and third of the three type 47 messages that list the
	// thirteen stations.
	l1sStations0  = []uint32{0x53bc0436, 0xc51f0304, 0xef3141c1, 0x8339284f, 0xd8514e38, 0x10ba0c63, 0x63c3ea06, 0x3b265140}
	l1sStations7  = []uint32{0x53bc735a, 0xc3688320, 0xd270c060, 0xc92fbc31, 0xd0428b1a, 0x0b7a0cb2, 0x8dc27a84, 0x12c15cc0}
	l1sStations12 = []uint32{0x53bcc26a, 0x42058434, 0x98507221, 0x0e2a5454, 0xf84fc000, 0x000003f0, 0x00000000, 0x0ea04d80}
	l1sMask       = []uint32{0x9ac25381, 0x40720000, 0x00006200, 0x00000000, 0x00000000, 0x00000000, 0x00000000, 0x377a9800}
	l1sIssue      = []uint32{0x53c6fffc, 0x00ad5c62, 0x665c8bb8, 0x1874324e, 0x6a6a6a00, 0x00000000, 0x00000001, 0x2030cf80}
	// Corrections of Sapporo (station 0) and Tanegashima (station 9).
	l1sCorrection0 = []uint32{0xc6ca802b, 0xde00fb6f, 0xca040ff9, 0x02d049fe, 0x2064f7c0, 0x10000000, 0x00000000, 0x15ddb580}
	l1sCorrection9 = []uint32{0x9aca892f, 0xde00ffd0, 0x03fc803f, 0xf6301605, 0xefdf070f, 0x9d035000, 0x00000000, 0x15901bc0}
)

// l1sBuilt returns an L1S message of a type whose data field edit fills, with
// a valid preamble and CRC. Bit positions are those of the whole message.
func l1sBuilt(messageType int, edit func(buf []byte)) []uint32 {
	buf := make([]byte, 32)
	setBits(buf, 0, 8, 0x53)
	setBits(buf, 8, 6, uint64(messageType))
	if edit != nil {
		edit(buf)
	}
	setBits(buf, 226, 24, uint64(CRC24QBits(buf, 0, 226)))
	words := make([]uint32, 8)
	for i := range words {
		words[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return words
}

// l1sPatched returns a captured message after edit has changed it, with the
// CRC made to match again.
func l1sPatched(words []uint32, edit func(buf []byte)) []uint32 {
	buf := make([]byte, 32)
	for i, w := range words {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	edit(buf)
	for bit := 226; bit < 250; bit++ {
		buf[bit/8] &^= 0x80 >> (bit % 8)
	}
	setBits(buf, 226, 24, uint64(CRC24QBits(buf, 0, 226)))
	out := make([]uint32, 8)
	for i := range out {
		out[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return out
}

// clearBits zeroes n bits of buf from start, so setBits can write a new value.
func clearBits(buf []byte, start, n int) {
	for bit := start; bit < start+n; bit++ {
		buf[bit/8] &^= 0x80 >> (bit % 8)
	}
}

func l1sDecode(t *testing.T, words []uint32) *QZSSL1S {
	t.Helper()
	m, err := DecodeQZSSL1S(words)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestQZSSL1SDCReport(t *testing.T) {
	m := l1sDecode(t, l1sDCReport)
	want := QZSSDCReport{Classification: 3, Category: 14, Month: 12, Day: 11, Hour: 2, Minute: 35, InfoType: 0, Version: 1}
	if m.Type != L1STypeDCReport || m.Report == nil || *m.Report != want {
		t.Fatalf("type %d report %+v, want %+v", m.Type, m.Report, want)
	}
	if got := m.Report.ClassificationName() + " " + m.Report.CategoryName() + " " + m.Report.InfoTypeName(); got != "regular marine issue" {
		t.Errorf("names = %q", got)
	}
	if got := hex.EncodeToString(m.Data[:]); got != "7d8b14600151f92a5e154bccaaf1c00000000000000000000004e0" {
		t.Errorf("data field = %s", got)
	}
	// The six reserved bits before the CRC count the transmissions of one
	// report (14 here). They are not part of what identifies it.
	content := m.DCReportContent()
	if got := hex.EncodeToString(content[:]); got != "7d8b14600151f92a5e154bccaaf1c0000000000000000000000400" {
		t.Errorf("content = %s", got)
	}
	again := l1sDecode(t, l1sPatched(l1sDCReport, func(buf []byte) {
		clearBits(buf, 220, 6)
		setBits(buf, 220, 6, 3)
	}))
	if again.DCReportContent() != content || again.Data == m.Data {
		t.Error("a retransmission with another reserved count did not keep its content")
	}
	other := l1sDecode(t, l1sPatched(l1sDCReport, func(buf []byte) { buf[12] ^= 0x08 }))
	if other.DCReportContent() == content {
		t.Error("a changed report kept the same content")
	}
}

func TestQZSSDCReportNames(t *testing.T) {
	classes := map[int]string{0: "reserved", 1: "maximum_priority", 2: "priority", 3: "regular", 4: "reserved", 7: "training_test"}
	for code, want := range classes {
		if got := (QZSSDCReport{Classification: code}).ClassificationName(); got != want {
			t.Errorf("classification %d = %q, want %q", code, got, want)
		}
	}
	categories := map[int]string{0: "unused", 1: "earthquake_early_warning", 2: "hypocenter", 3: "seismic_intensity",
		4: "nankai_trough_earthquake", 5: "tsunami", 6: "northwest_pacific_tsunami", 7: "unused", 8: "volcano",
		9: "ash_fall", 10: "weather", 11: "flood", 12: "typhoon", 13: "unused", 14: "marine", 15: "unused"}
	for code, want := range categories {
		if got := (QZSSDCReport{Category: code}).CategoryName(); got != want {
			t.Errorf("category %d = %q, want %q", code, got, want)
		}
	}
	types := map[int]string{0: "issue", 1: "correction", 2: "cancellation", 3: "reserved"}
	for code, want := range types {
		if got := (QZSSDCReport{InfoType: code}).InfoTypeName(); got != want {
			t.Errorf("information type %d = %q, want %q", code, got, want)
		}
	}
}

// A DCX message is defined by a document this project does not hold: it
// decodes to its type and its data field and nothing is read from it.
func TestQZSSL1SDCXIsNotInterpreted(t *testing.T) {
	m := l1sDecode(t, l1sDCX)
	if m.Type != L1STypeDCX || m.Report != nil || m.Mask != nil || m.Issue != nil || m.Correction != nil || m.Stations != nil || m.Unhealthy != nil {
		t.Fatalf("DCX message decoded to %+v", m)
	}
	if got := hex.EncodeToString(m.Data[:]); got != "180378000000000000000000000000000000000000000000000090" {
		t.Errorf("data field = %s", got)
	}
}

// The three type 47 messages give the thirteen monitoring stations, and their
// coordinates are those of IS-QZSS-L1S Table 4.1.2-4.
func TestQZSSL1SMonitoringStations(t *testing.T) {
	want := []SLASStation{
		{0, 43.15, 141.22, 50}, {1, 38.27, 140.74, 200}, {3, 36.58, 140.55, 150}, {5, 36.40, 136.41, 50},
		{6, 34.71, 135.04, 200}, {7, 34.35, 132.45, 50}, {8, 33.67, 130.39, 50}, {9, 30.55, 130.94, 100},
		{10, 28.42, 129.69, 50}, {11, 26.15, 127.69, 100}, {12, 24.73, 125.35, 100}, {13, 24.37, 124.13, 100},
		{14, 27.09, 142.19, 100},
	}
	var got []SLASStation
	for _, words := range [][]uint32{l1sStations0, l1sStations7, l1sStations12} {
		m := l1sDecode(t, words)
		if m.Type != L1STypeStations {
			t.Fatalf("type = %d", m.Type)
		}
		got = append(got, m.Stations...)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stations = %+v\nwant %+v", got, want)
	}
	// The last message has two empty slots, code 63, which are not stations.
	if n := len(l1sDecode(t, l1sStations12).Stations); n != 3 {
		t.Errorf("stations in the last message = %d, want 3", n)
	}
}

func TestQZSSL1SStationRange(t *testing.T) {
	m := l1sDecode(t, l1sBuilt(L1STypeStations, func(buf []byte) {
		for slot := 1; slot < 5; slot++ {
			setBits(buf, 14+42*slot, 6, SLASNoStation)
		}
		setBits(buf, 14, 6, 62)
		setBits(buf, 20, 15, 0x7FFF&uint64(0x8000-16000)) // -80.000° in two's complement
		setBits(buf, 35, 15, 13000)                       // 115° + 65.000°
		setBits(buf, 50, 6, 63)                           // 3050 m
	}))
	want := []SLASStation{{62, -80, 180, 3050}}
	if !reflect.DeepEqual(m.Stations, want) {
		t.Errorf("stations = %+v, want %+v", m.Stations, want)
	}
}

func TestQZSSL1SMask(t *testing.T) {
	m := l1sDecode(t, l1sMask)
	if m.Type != L1STypeMask || m.Mask == nil || m.Mask.IODP != 2 {
		t.Fatalf("mask = %+v", m.Mask)
	}
	var want []SLASSatellite
	for _, prn := range []int{2, 4, 7, 8, 9, 16, 18, 26, 27, 28, 31} {
		want = append(want, SLASSatellite{gnss.GPS, prn})
	}
	// QZSS PRN 194, 195 and 199 are the receiver's J02, J03 and J07.
	for _, sv := range []int{2, 3, 7} {
		want = append(want, SLASSatellite{gnss.QZSS, sv})
	}
	if !reflect.DeepEqual(m.Mask.Satellites, want) {
		t.Errorf("mask satellites = %+v\nwant %+v", m.Mask.Satellites, want)
	}
}

// The mask numbers of each constellation's first and last satellite (Table
// 4.1.2-6), in a mask and in a health message, which share the layout.
func TestQZSSL1SMaskNumbering(t *testing.T) {
	ends := []struct {
		number int // the ICD's mask number, 17 to 197
		want   SLASSatellite
	}{
		{17, SLASSatellite{gnss.GPS, 1}}, {80, SLASSatellite{gnss.GPS, 64}},
		{81, SLASSatellite{gnss.QZSS, 1}}, {89, SLASSatellite{gnss.QZSS, 9}},
		{90, SLASSatellite{gnss.GLONASS, 1}}, {125, SLASSatellite{gnss.GLONASS, 36}},
		{126, SLASSatellite{gnss.Galileo, 1}}, {161, SLASSatellite{gnss.Galileo, 36}},
		{162, SLASSatellite{gnss.BeiDou, 1}}, {197, SLASSatellite{gnss.BeiDou, 36}},
	}
	fill := func(buf []byte) {
		for _, e := range ends {
			setBits(buf, e.number-1, 1, 1)
		}
	}
	var want []SLASSatellite
	for _, e := range ends {
		want = append(want, e.want)
	}
	mask := l1sDecode(t, l1sBuilt(L1STypeMask, func(buf []byte) { setBits(buf, 14, 2, 3); fill(buf) }))
	if mask.Mask.IODP != 3 || !reflect.DeepEqual(mask.Mask.Satellites, want) {
		t.Errorf("mask = %+v", mask.Mask)
	}
	health := l1sDecode(t, l1sBuilt(L1STypeHealth, fill))
	if health.Type != L1STypeHealth || !reflect.DeepEqual(health.Unhealthy, want) {
		t.Errorf("unhealthy = %+v", health.Unhealthy)
	}
	// A health message with every satellite healthy lists none.
	if clear := l1sDecode(t, l1sBuilt(L1STypeHealth, nil)); clear.Type != L1STypeHealth || len(clear.Unhealthy) != 0 {
		t.Errorf("all healthy = %+v", clear.Unhealthy)
	}
}

func TestQZSSL1SMaskOfTooManySatellites(t *testing.T) {
	ok := l1sBuilt(L1STypeMask, func(buf []byte) {
		for i := 0; i < SLASMaxSatellites; i++ {
			setBits(buf, 16+i, 1, 1)
		}
	})
	if m := l1sDecode(t, ok); len(m.Mask.Satellites) != SLASMaxSatellites {
		t.Fatalf("%d satellites", len(m.Mask.Satellites))
	}
	over := l1sBuilt(L1STypeMask, func(buf []byte) {
		for i := 0; i <= SLASMaxSatellites; i++ {
			setBits(buf, 16+i, 1, 1)
		}
	})
	if _, err := DecodeQZSSL1S(over); !errors.Is(err, ErrL1SMessage) {
		t.Errorf("24 satellites: err = %v, want ErrL1SMessage", err)
	}
}

func TestQZSSL1SIssue(t *testing.T) {
	m := l1sDecode(t, l1sIssue)
	issue := m.Issue
	if m.Type != L1STypeIssue || issue == nil || issue.IODI != 2 || issue.IODP != 2 || issue.Count != 14 {
		t.Fatalf("issue = %+v", issue)
	}
	for i, selected := range issue.Selected {
		if selected != (i < 14) {
			t.Errorf("selected[%d] = %v", i, selected)
		}
	}
	want := []int{86, 174, 49, 51, 46, 69, 220, 12, 58, 25, 39, 53, 53, 53}
	if got := issue.IOD[:issue.Count]; !reflect.DeepEqual(got, want) {
		t.Errorf("issue numbers = %v, want %v", got, want)
	}
}

// The issue numbers are those of the set bits in order: with the second
// satellite deselected, the second number belongs to the third satellite.
func TestQZSSL1SIssueNumbersFollowSetBits(t *testing.T) {
	m := l1sDecode(t, l1sBuilt(L1STypeIssue, func(buf []byte) {
		setBits(buf, 14, 2, 1)   // IODI
		setBits(buf, 16, 1, 1)   // first satellite
		setBits(buf, 18, 1, 1)   // third satellite
		setBits(buf, 38, 1, 1)   // twenty-third satellite
		setBits(buf, 39, 8, 11)  // first number
		setBits(buf, 47, 8, 22)  // second number
		setBits(buf, 55, 8, 255) // third number
		setBits(buf, 223, 2, 3)  // IODP
	}))
	issue := m.Issue
	if issue.IODI != 1 || issue.IODP != 3 || issue.Count != 3 || !issue.Selected[0] || issue.Selected[1] || !issue.Selected[2] || !issue.Selected[22] {
		t.Fatalf("issue = %+v", issue)
	}
	if issue.IOD[0] != 11 || issue.IOD[1] != 22 || issue.IOD[2] != 255 {
		t.Errorf("issue numbers = %v", issue.IOD[:3])
	}
}

func TestQZSSL1SCorrection(t *testing.T) {
	for _, tc := range []struct {
		words    []uint32
		station  int
		selected string
		prc      []float64
	}{
		{l1sCorrection0, 0, "01010111101111000000000", []float64{-2.96, -2.16, 2.56, -0.28, 1.8, 2.92, -1.2, 4.0, -5.28, 0.64}},
		{l1sCorrection9, 9, "01011111101111000000000", []float64{-0.12, 0.12, -2.24, 2.52, -6.28, 0.88, 3.76, -1.32, 4.48, -3.96, 2.12}},
	} {
		m := l1sDecode(t, tc.words)
		c := m.Correction
		if m.Type != L1STypeCorrection || c == nil || c.IODP != 2 || c.IODI != 2 || c.Station != tc.station || c.StationUnhealthy || c.Count != len(tc.prc) {
			t.Fatalf("station %d correction = %+v", tc.station, c)
		}
		for i, bit := range tc.selected {
			if c.Selected[i] != (bit == '1') {
				t.Errorf("station %d selected[%d] = %v", tc.station, i, c.Selected[i])
			}
		}
		for i, want := range tc.prc {
			if c.PRC[i] != want || c.DoNotUse[i] {
				t.Errorf("station %d correction %d = %v (do not use %v), want %v", tc.station, i, c.PRC[i], c.DoNotUse[i], want)
			}
		}
	}
}

func TestQZSSL1SCorrectionLimits(t *testing.T) {
	m := l1sDecode(t, l1sBuilt(L1STypeCorrection, func(buf []byte) {
		setBits(buf, 18, 6, 14)     // station
		setBits(buf, 24, 1, 1)      // the station is unhealthy
		setBits(buf, 25, 3, 0b111)  // three satellites
		setBits(buf, 48, 12, 0x800) // -81.92 m: do not use
		setBits(buf, 60, 12, 0x7FF) // +81.88 m
		setBits(buf, 72, 12, 0x801) // -81.88 m
		setBits(buf, 84, 12, 0x123) // past the three: not a correction
	}))
	c := m.Correction
	if c.Station != 14 || !c.StationUnhealthy || c.Count != 3 {
		t.Fatalf("correction = %+v", c)
	}
	if c.PRC[0] != -81.92 || !c.DoNotUse[0] || c.PRC[1] != 81.88 || c.DoNotUse[1] || c.PRC[2] != -81.88 || c.DoNotUse[2] || c.PRC[3] != 0 {
		t.Errorf("corrections = %v, do not use %v", c.PRC[:4], c.DoNotUse[:4])
	}
	// Fourteen is all one message holds; fifteen selected satellites is malformed.
	select15 := func(n int) []uint32 {
		return l1sBuilt(L1STypeCorrection, func(buf []byte) {
			for i := 0; i < n; i++ {
				setBits(buf, 25+i, 1, 1)
			}
		})
	}
	if full := l1sDecode(t, select15(SLASMaxCorrections)); full.Correction.Count != SLASMaxCorrections {
		t.Errorf("fourteen selected: count %d", full.Correction.Count)
	}
	if _, err := DecodeQZSSL1S(select15(SLASMaxCorrections + 1)); !errors.Is(err, ErrL1SMessage) {
		t.Errorf("fifteen selected: err = %v, want ErrL1SMessage", err)
	}
}

func TestQZSSL1SOtherTypes(t *testing.T) {
	for _, messageType := range []int{L1STypeTest, L1STypeNull, 1, 42, 45, 46, 52, 62} {
		m := l1sDecode(t, l1sBuilt(messageType, nil))
		if m.Type != messageType || m.Report != nil || m.Mask != nil || m.Issue != nil || m.Correction != nil || m.Stations != nil || m.Unhealthy != nil {
			t.Errorf("type %d decoded to %+v", messageType, m)
		}
	}
}

func TestQZSSL1SRejects(t *testing.T) {
	if _, err := DecodeQZSSL1S(l1sMask[:7]); !errors.Is(err, ErrShortFrame) {
		t.Errorf("seven words: err = %v", err)
	}
	for _, bit := range []int{0, 9, 100, 225, 226, 249} {
		words := append([]uint32(nil), l1sMask...)
		words[bit/32] ^= 1 << (31 - bit%32)
		if _, err := DecodeQZSSL1S(words); !errors.Is(err, ErrBadCRC) {
			t.Errorf("bit %d flipped: err = %v, want ErrBadCRC", bit, err)
		}
	}
	// A message that is sound but does not start with a preamble pattern.
	wrong := l1sPatched(l1sMask, func(buf []byte) { buf[0] = 0x8B })
	if _, err := DecodeQZSSL1S(wrong); !errors.Is(err, ErrBadPreamble) {
		t.Errorf("wrong preamble: err = %v, want ErrBadPreamble", err)
	}
	for _, preamble := range []byte{0x53, 0x9A, 0xC6} {
		if _, err := DecodeQZSSL1S(l1sPatched(l1sMask, func(buf []byte) { buf[0] = preamble })); err != nil {
			t.Errorf("preamble %#x: %v", preamble, err)
		}
	}
}

func TestSLASStationName(t *testing.T) {
	if SLASStationName(0) != "Sapporo" || SLASStationName(14) != "Chichijima" || SLASStationName(2) != "" || SLASStationName(63) != "" {
		t.Errorf("names = %q %q %q %q", SLASStationName(0), SLASStationName(14), SLASStationName(2), SLASStationName(63))
	}
	named := 0
	for code := 0; code < 64; code++ {
		if SLASStationName(code) != "" {
			named++
		}
	}
	if named != 13 {
		t.Errorf("%d named stations, want 13", named)
	}
}
