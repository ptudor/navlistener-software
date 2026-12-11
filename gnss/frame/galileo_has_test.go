package frame

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"testing"

	"github.com/ptudor/gnss"
)

func hasTestPage(pageID int, octets string) HASEncodedPage {
	page := HASEncodedPage{PageID: pageID}
	raw, err := hex.DecodeString(octets)
	if err != nil || len(raw) != HASPageOctets {
		panic("bad HAS test page")
	}
	copy(page.Octets[:], raw)
	return page
}

func hasTestWords(t *testing.T, page string) []uint32 {
	t.Helper()
	raw, err := hex.DecodeString(page)
	if err != nil || len(raw) != galileoCNAVWords*4 {
		t.Fatalf("bad C/NAV test page %q", page)
	}
	words := make([]uint32, galileoCNAVWords)
	for i := range words {
		words[i] = binary.BigEndian.Uint32(raw[i*4:])
	}
	return words
}

func hasTestMessage(t *testing.T, message string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(message)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The generator matrix is computed, not vendored. It must be the matrix the ICD
// attaches as Annex B, from a generator polynomial with the coefficients of
// Table 42.
func TestHASGeneratorMatchesICD(t *testing.T) {
	const parity = HASMaxPageID - HASMaxPages
	// Row 32+i of the last column holds the remainder of x^223 divided by g(x),
	// which is g(x) without its leading term, highest coefficient first.
	for j := 0; j < parity; j++ {
		if got := hasRS.generator[HASMaxPageID-1-j][HASMaxPages-1]; got != icdHASGeneratorPolynomial[j] {
			t.Fatalf("g[%d] = %d, Table 42 has %d", j, got, icdHASGeneratorPolynomial[j])
		}
	}
	if icdHASGeneratorPolynomial[parity] != 1 {
		t.Fatal("Table 42 is not monic")
	}
	sum := sha256.New()
	for row := range hasRS.generator {
		sum.Write(hasRS.generator[row][:])
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != icdHASGeneratorDigest {
		t.Fatalf("generator matrix digest %s, Annex B is %s", got, icdHASGeneratorDigest)
	}
	// The first row of the decoding matrix Annex C prints for page ID 55.
	want := []byte{31, 50, 155, 253, 213, 220, 84, 174, 239, 85, 87, 105, 214, 81, 160}
	if got := hasRS.generator[54][:15]; !bytes.Equal(got, want) {
		t.Fatalf("row of page 55 = %v, Annex C has %v", got, want)
	}
}

// The sample page of Annex C, in the sixteen words a receiver delivers.
const icdCNAVPage = "fffc17b8de11ef1d27adf5c5d0911e23ed151a4630009cabaf05524b31bad569" +
	"62038986eb8c5c688f742f958bf235bf623988a70a79f632677d0c4690000000"

func TestDecodeGalileoCNAVICDPage(t *testing.T) {
	page, err := DecodeGalileoCNAV(hasTestWords(t, icdCNAVPage))
	if err != nil {
		t.Fatal(err)
	}
	if page.Dummy || page.Status != HASStatusTest || page.MessageType != 1 || page.MessageID != 15 ||
		page.MessageSize != 15 || page.PageID != 55 {
		t.Fatalf("header = %+v", page)
	}
	if page.Encoded != icdHASExample1.pages[0].Octets {
		t.Fatalf("encoded page = %v", page.Encoded)
	}
	words, ok := EncodeGalileoCNAV(*page)
	if !ok || !equalWords(words, hasTestWords(t, icdCNAVPage)) {
		t.Fatalf("EncodeGalileoCNAV does not reproduce the ICD page: %08x", words)
	}
}

func equalWords(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestDecodeGalileoCNAVRejects(t *testing.T) {
	good := hasTestWords(t, icdCNAVPage)
	if _, err := DecodeGalileoCNAV(good[:15]); !errors.Is(err, ErrShortFrame) {
		t.Fatalf("fifteen words: %v", err)
	}
	// Every protected bit is covered: the reserved field, header, page and CRC.
	for _, bit := range []int{0, 13, 14, 37, 38, 461, 462, 485} {
		words := append([]uint32(nil), good...)
		words[bit/32] ^= 1 << uint(31-bit%32)
		if _, err := DecodeGalileoCNAV(words); !errors.Is(err, ErrBadCRC) {
			t.Fatalf("bit %d flipped: %v", bit, err)
		}
	}
	// The tail and the word padding are outside the checksum.
	words := append([]uint32(nil), good...)
	words[15] ^= 1
	if _, err := DecodeGalileoCNAV(words); err != nil {
		t.Fatalf("padding bit flipped: %v", err)
	}
	reserved, ok := EncodeGalileoCNAV(GalileoCNAV{Status: HASStatusOperational, MessageType: 1, MessageSize: 2, PageID: 1})
	if !ok {
		t.Fatal("encode")
	}
	reserved[1] &^= 0x04000000 // page ID 1 → 0; restamp the checksum below
	buf := make([]byte, galileoCNAVWords*4)
	for i, w := range reserved {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	crc := CRC24QBits(buf, 0, galileoCNAVProtectedBits-24)
	for i := 0; i < 24; i++ {
		p := galileoCNAVProtectedBits - 24 + i
		buf[p>>3] &^= 1 << uint(7-p&7)
		if crc>>uint(23-i)&1 != 0 {
			buf[p>>3] |= 1 << uint(7-p&7)
		}
	}
	for i := range reserved {
		reserved[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	if _, err := DecodeGalileoCNAV(reserved); !errors.Is(err, ErrHASReserved) {
		t.Fatalf("page ID 0: %v", err)
	}
	for _, bad := range []GalileoCNAV{
		{MessageType: 1, MessageSize: 0, PageID: 1}, {MessageType: 1, MessageSize: 33, PageID: 1},
		{MessageType: 1, MessageSize: 1, PageID: 0}, {MessageType: 1, MessageSize: 1, PageID: 256},
		{MessageType: 4, MessageSize: 1, PageID: 1}, {MessageType: 1, MessageID: 32, MessageSize: 1, PageID: 1},
		{Status: 4, MessageType: 1, MessageSize: 1, PageID: 1},
	} {
		if _, ok := EncodeGalileoCNAV(bad); ok {
			t.Fatalf("EncodeGalileoCNAV accepted %+v", bad)
		}
	}
}

func TestGalileoCNAVDummyPage(t *testing.T) {
	words, ok := EncodeGalileoCNAV(GalileoCNAV{Dummy: true})
	if !ok {
		t.Fatal("encode")
	}
	page, err := DecodeGalileoCNAV(words)
	if err != nil || !page.Dummy || page.PageID != 0 || page.MessageSize != 0 {
		t.Fatalf("dummy page = %+v, %v", page, err)
	}
}

func TestRecoverHASMessageICDExamples(t *testing.T) {
	for name, example := range map[string]icdHASExample{"example 1": icdHASExample1, "example 2": icdHASExample2} {
		want := hasTestMessage(t, example.message)
		size := len(example.pages)
		got, err := RecoverHASMessage(size, example.pages)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: RecoverHASMessage = %x, %v", name, got, err)
		}
		// The order the pages arrive in does not matter.
		reversed := make([]HASEncodedPage, size)
		for i, page := range example.pages {
			reversed[size-1-i] = page
		}
		if got, err := RecoverHASMessage(size, reversed); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s reversed: %v", name, err)
		}
		// Each received page is the row the encoder gives for the message, and
		// the first rows of the encoding are the message itself.
		for _, page := range example.pages {
			if octets, err := EncodeHASPage(want, page.PageID); err != nil || octets != page.Octets {
				t.Fatalf("%s: EncodeHASPage(%d) differs from the ICD page (%v)", name, page.PageID, err)
			}
		}
		for row := 1; row <= size; row++ {
			octets, err := EncodeHASPage(want, row)
			if err != nil || !bytes.Equal(octets[:], want[(row-1)*HASPageOctets:row*HASPageOctets]) {
				t.Fatalf("%s: encoded page %d is not message page %d", name, row, row)
			}
		}
	}
}

func TestRecoverHASMessageAnyPages(t *testing.T) {
	message := hasTestMessage(t, icdHASExample1.message)
	const size = 15
	// Fifteen rows chosen across the whole code, systematic rows included.
	for _, ids := range [][]int{
		{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		{15, 33, 34, 99, 100, 128, 129, 200, 201, 202, 250, 251, 253, 254, 255},
		{1, 14, 33, 47, 61, 75, 89, 103, 117, 131, 145, 159, 173, 187, 255},
	} {
		pages := make([]HASEncodedPage, size)
		for i, id := range ids {
			octets, err := EncodeHASPage(message, id)
			if err != nil {
				t.Fatal(err)
			}
			pages[i] = HASEncodedPage{PageID: id, Octets: octets}
		}
		if got, err := RecoverHASMessage(size, pages); err != nil || !bytes.Equal(got, message) {
			t.Fatalf("pages %v: %v", ids, err)
		}
	}
}

func TestRecoverHASMessageRejects(t *testing.T) {
	pages := icdHASExample2.pages
	if _, err := RecoverHASMessage(2, pages[:1]); !errors.Is(err, ErrHASPages) {
		t.Fatalf("one page of two: %v", err)
	}
	if _, err := RecoverHASMessage(1, pages); !errors.Is(err, ErrHASPages) {
		t.Fatalf("two pages of one: %v", err)
	}
	for _, size := range []int{0, 33} {
		if _, err := RecoverHASMessage(size, make([]HASEncodedPage, size)); !errors.Is(err, ErrHASPages) {
			t.Fatalf("size %d: %v", size, err)
		}
	}
	if _, err := RecoverHASMessage(2, []HASEncodedPage{pages[0], pages[0]}); !errors.Is(err, ErrHASPages) {
		t.Fatalf("repeated page: %v", err)
	}
	// Rows 3..32 of a two-page message are the zero fill and are never sent.
	for _, id := range []int{0, 3, 32, 256, -1} {
		if _, err := RecoverHASMessage(2, []HASEncodedPage{pages[0], {PageID: id}}); !errors.Is(err, ErrHASPages) {
			t.Fatalf("page ID %d: %v", id, err)
		}
		if _, err := EncodeHASPage(make([]byte, 2*HASPageOctets), id); !errors.Is(err, ErrHASPages) {
			t.Fatalf("EncodeHASPage(%d): %v", id, err)
		}
	}
	for _, length := range []int{0, 52, 54, 33 * HASPageOctets} {
		if _, err := EncodeHASPage(make([]byte, length), 40); !errors.Is(err, ErrHASPages) {
			t.Fatalf("EncodeHASPage of %d octets: %v", length, err)
		}
	}
}

// Annex D, example 1: mask, orbit corrections, code biases and phase biases.
func TestParseHASMessageICDExample1(t *testing.T) {
	m, err := ParseHASMessage(hasTestMessage(t, icdHASExample1.message), nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.TOH != 0 || !m.Mask || !m.Orbit || m.ClockFull || m.ClockSubset || !m.CodeBias || !m.PhaseBias ||
		m.ReservedFlags != 0 || m.MaskID != 0 || m.IODSetID != 11 {
		t.Fatalf("header = %+v", m.HASHeader)
	}
	if m.MaskBlock == nil || len(m.MaskBlock.Systems) != 2 {
		t.Fatalf("mask = %+v", m.MaskBlock)
	}
	gps, gal := m.MaskBlock.Systems[0], m.MaskBlock.Systems[1]
	wantGPS := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}
	wantGal := []int{1, 2, 3, 4, 5, 7, 8, 9, 11, 12, 13, 15, 19, 21, 24, 25, 26, 27, 30, 31, 33, 36}
	if gps.GNSS != gnss.GPS || !equalInts(gps.Satellites, wantGPS) || !equalInts(gps.Signals, []int{0, 7}) || gps.NavMessage != 0 {
		t.Fatalf("GPS mask = %+v", gps)
	}
	if gal.GNSS != gnss.Galileo || !equalInts(gal.Satellites, wantGal) || !equalInts(gal.Signals, []int{1, 4, 7, 13}) ||
		gal.Cells != nil || gal.NavMessage != 0 {
		t.Fatalf("Galileo mask = %+v", gal)
	}
	// The cell mask gives G02, G13, G16, G19 to G22 and G28 the first signal only.
	single := map[int]bool{2: true, 13: true, 16: true, 19: true, 20: true, 21: true, 22: true, 28: true}
	for i, sv := range gps.Satellites {
		if !gps.Cells[i][0] || gps.Cells[i][1] == single[sv] {
			t.Fatalf("cell mask of G%02d = %v", sv, gps.Cells[i])
		}
	}

	if m.OrbitValidity != 300 || len(m.Orbits) != 53 {
		t.Fatalf("orbit block: validity %d, %d satellites", m.OrbitValidity, len(m.Orbits))
	}
	orbits := map[[2]int]HASOrbitCorrection{}
	for _, o := range m.Orbits {
		orbits[[2]int{int(o.GNSS), o.SV}] = o
	}
	for _, want := range []HASOrbitCorrection{
		{GNSS: gnss.GPS, SV: 1, IODRef: 96, Radial: 0.05, InTrack: 0.416, CrossTrack: 0.296, Available: true},
		{GNSS: gnss.GPS, SV: 2, IODRef: 0},
		{GNSS: gnss.GPS, SV: 4, IODRef: 223},
		{GNSS: gnss.GPS, SV: 24, IODRef: 57, Radial: -0.365, InTrack: 3.152, CrossTrack: 0.112, Available: true},
		{GNSS: gnss.GPS, SV: 32, IODRef: 16, Radial: -0.015, InTrack: -0.592, CrossTrack: 0.136, Available: true},
		{GNSS: gnss.Galileo, SV: 1, IODRef: 18, Radial: -0.0825, InTrack: 0.448, CrossTrack: -0.376, Available: true},
		{GNSS: gnss.Galileo, SV: 12, IODRef: 15, Radial: 0.055, InTrack: 0.184, CrossTrack: 0.168, Available: true},
		{GNSS: gnss.Galileo, SV: 36, IODRef: 18, Radial: -0.15, InTrack: -0.024, CrossTrack: -0.072, Available: true},
	} {
		got := orbits[[2]int{int(want.GNSS), want.SV}]
		if got.IODRef != want.IODRef || got.Available != want.Available || !near(got.Radial, want.Radial) ||
			!near(got.InTrack, want.InTrack) || !near(got.CrossTrack, want.CrossTrack) {
			t.Errorf("orbit = %+v, Annex D has %+v", got, want)
		}
	}

	// 23 GPS satellites with two signals, eight with one, 22 Galileo with four.
	if m.CodeBiasValidity != 3600 || len(m.CodeBiases) != 23*2+8+22*4 {
		t.Fatalf("code bias block: validity %d, %d biases", m.CodeBiasValidity, len(m.CodeBiases))
	}
	codes := map[[3]int]HASCodeBias{}
	for _, b := range m.CodeBiases {
		codes[[3]int{int(b.GNSS), b.SV, b.Signal}] = b
	}
	for key, want := range map[[3]int]float64{
		{0, 1, 0}: 3.74, {0, 1, 7}: 5.72, {0, 2, 0}: -4.38, {0, 32, 7}: 4.02,
		{2, 1, 1}: 0.08, {2, 1, 4}: 0.14, {2, 1, 7}: 0.14, {2, 1, 13}: 1.04, {2, 11, 4}: -7.66, {2, 36, 13}: 2.20,
	} {
		if got, ok := codes[key]; !ok || !got.Available || !near(got.Bias, want) {
			t.Errorf("code bias %v = %+v, Annex D has %.2f", key, got, want)
		}
	}
	if _, ok := codes[[3]int{0, 2, 7}]; ok {
		t.Error("G02 has a bias for a signal its cell mask excludes")
	}

	// Every phase bias of the example is "data not available".
	if m.PhaseBiasValidity != 60 || len(m.PhaseBiases) != len(m.CodeBiases) {
		t.Fatalf("phase bias block: validity %d, %d biases", m.PhaseBiasValidity, len(m.PhaseBiases))
	}
	for _, b := range m.PhaseBiases {
		if b.Available || b.Bias != 0 || b.Discontinuity != 0 {
			t.Fatalf("phase bias = %+v", b)
		}
	}
}

// Annex D, example 2: a clock message that relies on the mask of example 1.
func TestParseHASMessageICDExample2(t *testing.T) {
	message := hasTestMessage(t, icdHASExample2.message)
	header, err := ParseHASHeader(message)
	if err != nil || header.TOH != 7 || header.Mask || !header.ClockFull || header.MaskID != 0 || header.IODSetID != 11 {
		t.Fatalf("header = %+v, %v", header, err)
	}
	if _, err := ParseHASMessage(message, nil); !errors.Is(err, ErrHASMaskUnknown) {
		t.Fatalf("without the mask: %v", err)
	}
	first, err := ParseHASMessage(hasTestMessage(t, icdHASExample1.message), nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseHASMessage(message, first.MaskBlock)
	if err != nil {
		t.Fatal(err)
	}
	if m.MaskBlock != nil || m.Orbits != nil || m.ClockValidity != 60 || len(m.Clocks) != 53 {
		t.Fatalf("clock block: %+v", m)
	}
	clocks := map[[2]int]HASClockCorrection{}
	for _, c := range m.Clocks {
		clocks[[2]int{int(c.GNSS), c.SV}] = c
	}
	// Annex D lists the corrections before the multiplier. The GPS multiplier
	// field is 2, which Table 29 defines as ×3; Galileo's is 0, ×1.
	for _, want := range []HASClockCorrection{
		{GNSS: gnss.GPS, SV: 1, Correction: 3 * -6.41},
		{GNSS: gnss.GPS, SV: 2, State: HASClockNotAvailable},
		{GNSS: gnss.GPS, SV: 3, Correction: 3 * -6.0775},
		{GNSS: gnss.GPS, SV: 32, Correction: 3 * -6.39},
		{GNSS: gnss.Galileo, SV: 1, Correction: 0.08},
		{GNSS: gnss.Galileo, SV: 2, Correction: -0.2075},
		{GNSS: gnss.Galileo, SV: 36, Correction: -0.1025},
	} {
		got := clocks[[2]int{int(want.GNSS), want.SV}]
		if got.State != want.State || !near(got.Correction, want.Correction) {
			t.Errorf("clock = %+v, Annex D has %+v", got, want)
		}
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// hasBits builds a message field by field for the cases no published example covers.
type hasBits struct {
	data []byte
	n    int
}

func (b *hasBits) put(n int, value int) *hasBits {
	for i := n - 1; i >= 0; i-- {
		if b.n%8 == 0 {
			b.data = append(b.data, 0)
		}
		if value>>uint(i)&1 != 0 {
			b.data[b.n/8] |= 1 << uint(7-b.n%8)
		}
		b.n++
	}
	return b
}

// message pads to whole pages with the ICD's alternating fill.
func (b *hasBits) message() []byte {
	for bit := 0; b.n%(8*HASPageOctets) != 0; bit ^= 1 {
		b.put(1, bit)
	}
	return b.data
}

func hasTestHeader(toh, flags, reserved, maskID, iodSet int) *hasBits {
	return (&hasBits{}).put(12, toh).put(6, flags).put(4, reserved).put(5, maskID).put(5, iodSet)
}

// A mask of GPS 3, 5 and 30 with one signal and Galileo 2 and 36 with two.
func hasTestMaskBlock(b *hasBits) *hasBits {
	b.put(4, 2)
	b.put(4, 0).put(3, 1).put(2, 1).put(24, 0).put(1, 1).put(10, 0) // satellites 3, 5 and 30
	b.put(16, 0x8000).put(1, 0).put(3, 0)                           // L1 C/A for all three
	b.put(4, 2).put(2, 1).put(33, 0).put(1, 1).put(4, 0)            // satellites 2 and 36
	b.put(16, 0x4800).put(1, 1).put(4, 0b1001).put(3, 0)            // E1-C for 2, E5a-Q for 36
	return b.put(6, 0)
}

func TestParseHASMessageClockSubsetAndSpecialValues(t *testing.T) {
	maskMessage := hasTestMaskBlock(hasTestHeader(100, 0b100000, 0, 9, 3)).message()
	definition, err := ParseHASMessage(maskMessage, nil)
	if err != nil {
		t.Fatal(err)
	}
	mask := definition.MaskBlock
	if got := mask.Systems[0].Satellites; !equalInts(got, []int{3, 5, 30}) {
		t.Fatalf("GPS satellites = %v", got)
	}
	galileo := mask.Systems[1]
	if !equalInts(galileo.Satellites, []int{2, 36}) || !equalInts(galileo.Signals, []int{1, 4}) ||
		!galileo.Cells[0][0] || galileo.Cells[0][1] || galileo.Cells[1][0] || !galileo.Cells[1][1] {
		t.Fatalf("Galileo mask = %+v", galileo)
	}
	if mask.SatelliteCount() != 5 {
		t.Fatalf("SatelliteCount = %d", mask.SatelliteCount())
	}

	// A full clock set with the do-not-use value, then a subset naming only
	// Galileo 36, at twice the unit.
	b := hasTestHeader(3599, 0b001100, 0, 9, 3)
	b.put(4, 15).put(2, 0).put(2, 3)
	b.put(13, 400).put(13, 4095).put(13, 0x1000).put(13, 0x1FFF).put(13, 1)
	b.put(4, 2).put(4, 1)
	b.put(4, 2).put(2, 1).put(2, 0b01).put(13, 0x1FFE)
	m, err := ParseHASMessage(b.message(), mask)
	if err != nil {
		t.Fatal(err)
	}
	if m.TOH != 3599 || m.ClockValidity != 0 || m.SubsetClockValidity != 15 {
		t.Fatalf("validities: %+v", m)
	}
	want := []HASClockCorrection{
		{GNSS: gnss.GPS, SV: 3, Correction: 1.0},
		{GNSS: gnss.GPS, SV: 5, State: HASClockDoNotUse},
		{GNSS: gnss.GPS, SV: 30, State: HASClockNotAvailable},
		{GNSS: gnss.Galileo, SV: 2, Correction: 4 * -0.0025},
		{GNSS: gnss.Galileo, SV: 36, Correction: 4 * 0.0025},
	}
	if len(m.Clocks) != len(want) {
		t.Fatalf("clocks = %+v", m.Clocks)
	}
	for i, c := range m.Clocks {
		if c.GNSS != want[i].GNSS || c.SV != want[i].SV || c.State != want[i].State || !near(c.Correction, want[i].Correction) {
			t.Errorf("clock %d = %+v, want %+v", i, c, want[i])
		}
	}
	if len(m.SubsetClocks) != 1 || m.SubsetClocks[0].GNSS != gnss.Galileo || m.SubsetClocks[0].SV != 36 ||
		!near(m.SubsetClocks[0].Correction, 2*-2*0.0025) {
		t.Fatalf("clock subset = %+v", m.SubsetClocks)
	}

	// Biases follow the cell mask, and the not-available value is not a bias.
	b = hasTestHeader(0, 0b000011, 0, 9, 3)
	b.put(4, 0).put(11, 5).put(11, -3).put(11, 0x400).put(11, 100).put(11, -100)
	b.put(4, 5).put(11, 1).put(2, 1).put(11, 0x400).put(2, 2).put(11, -1).put(2, 3).put(11, 2).put(2, 0).put(11, 3).put(2, 0)
	m, err = ParseHASMessage(b.message(), mask)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.CodeBiases) != 5 || len(m.PhaseBiases) != 5 || m.CodeBiasValidity != 5 || m.PhaseBiasValidity != 60 {
		t.Fatalf("bias blocks: %+v", m)
	}
	if c := m.CodeBiases[2]; c.SV != 30 || c.Available || c.Bias != 0 {
		t.Fatalf("unavailable code bias = %+v", c)
	}
	if c := m.CodeBiases[3]; c.GNSS != gnss.Galileo || c.SV != 2 || c.Signal != 1 || !near(c.Bias, 2.0) {
		t.Fatalf("E02 code bias = %+v", c)
	}
	if c := m.CodeBiases[4]; c.SV != 36 || c.Signal != 4 || !near(c.Bias, -2.0) {
		t.Fatalf("E36 code bias = %+v", c)
	}
	if p := m.PhaseBiases[1]; p.SV != 5 || p.Available || p.Discontinuity != 2 {
		t.Fatalf("unavailable phase bias = %+v", p)
	}
	if p := m.PhaseBiases[2]; p.SV != 30 || !near(p.Bias, -0.01) || p.Discontinuity != 3 {
		t.Fatalf("G30 phase bias = %+v", p)
	}
}

func TestParseHASMessageRejects(t *testing.T) {
	good := hasTestMessage(t, icdHASExample1.message)
	mask, err := ParseHASMessage(good, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, message := range map[string][]byte{
		"empty":          nil,
		"not whole":      good[:len(good)-1],
		"too long":       make([]byte, 33*HASPageOctets),
		"hour overrun":   hasTestHeader(3600, 0, 0, 0, 0).message(),
		"no systems":     hasTestHeader(0, 0b100000, 0, 0, 0).put(4, 0).put(6, 0).message(),
		"reserved GNSS":  hasTestHeader(0, 0b100000, 0, 0, 0).put(4, 1).put(4, 1).put(40, 0).put(16, 0).put(1, 0).put(3, 0).put(6, 0).message(),
		"repeated GNSS":  hasTestHeader(0, 0b100000, 0, 0, 0).put(4, 2).put(4, 2).put(40, 0).put(16, 0).put(1, 0).put(3, 0).put(4, 2).put(40, 0).put(16, 0).put(1, 0).put(3, 0).put(6, 0).message(),
		"bad padding":    append(hasTestHeader(0, 0, 0, 0, 0).message()[:HASPageOctets-1], 0xFF),
		"truncated body": good[:HASPageOctets],
	} {
		if _, err := ParseHASMessage(message, nil); !errors.Is(err, ErrHASMessage) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParseHASHeader(good[:3]); !errors.Is(err, ErrHASMessage) {
		t.Errorf("short header: %v", err)
	}
	if _, err := ParseHASHeader(hasTestHeader(3600, 0, 0, 0, 0).message()); !errors.Is(err, ErrHASMessage) {
		t.Errorf("header hour overrun: %v", err)
	}

	// A clock message read against a mask of another size ends in the wrong
	// place: the closing bits are then not padding.
	clock := hasTestMessage(t, icdHASExample2.message)
	smaller := &HASMask{Systems: []HASSystemMask{mask.MaskBlock.Systems[0], mask.MaskBlock.Systems[1]}}
	smaller.Systems[1].Satellites = smaller.Systems[1].Satellites[:21]
	if _, err := ParseHASMessage(clock, smaller); !errors.Is(err, ErrHASMessage) {
		t.Errorf("clock message against a smaller mask: %v", err)
	}
	// A subset for a constellation outside the mask cannot be located.
	subset := hasTestHeader(0, 0b000100, 0, 0, 0).put(4, 0).put(4, 1).put(4, 0).put(2, 0).message()
	onlyGalileo := &HASMask{Systems: mask.MaskBlock.Systems[1:]}
	if _, err := ParseHASMessage(subset, onlyGalileo); !errors.Is(err, ErrHASMessage) {
		t.Errorf("subset outside the mask: %v", err)
	}

	// A reserved flag announces content this decoder cannot read, so the bits
	// after the known blocks are not required to be padding.
	future := hasTestHeader(5, 0, 0b0001, 0, 0).put(32, 0x7FFFFFFF).message()
	if m, err := ParseHASMessage(future, nil); err != nil || m.ReservedFlags != 1 {
		t.Errorf("reserved flag: %+v, %v", m, err)
	}
}

// Pages received off the air: a mask, orbit and code-bias message of eleven
// pages relayed by two satellites, and the two-page clock messages around it.
func TestHASCapturedPages(t *testing.T) {
	type key struct{ id, size int }
	collected := map[key][]HASEncodedPage{}
	messages := map[key][]byte{}
	var dummy, surplus, clocksBeforeMask int
	var mask *HASMask
	var slow, clock *HASMessage
	for _, capture := range capturedHASPages {
		page, err := DecodeGalileoCNAV(hasTestWords(t, capture.words))
		if err != nil {
			t.Fatalf("E%02d: %v", capture.sv, err)
		}
		if page.Dummy {
			dummy++
			continue
		}
		if page.Status != HASStatusOperational || page.MessageType != 1 {
			t.Fatalf("page header = %+v", page)
		}
		k := key{page.MessageID, page.MessageSize}
		if message, done := messages[k]; done {
			// Every further page must be the row the recovered message encodes to.
			octets, err := EncodeHASPage(message, page.PageID)
			if err != nil || octets != page.Encoded {
				t.Fatalf("message %d page %d disagrees with the recovered message (%v)", k.id, page.PageID, err)
			}
			surplus++
			continue
		}
		repeated := false
		for _, have := range collected[k] {
			repeated = repeated || have.PageID == page.PageID
		}
		if repeated {
			continue
		}
		collected[k] = append(collected[k], HASEncodedPage{PageID: page.PageID, Octets: page.Encoded})
		if len(collected[k]) < k.size {
			continue
		}
		message, err := RecoverHASMessage(k.size, collected[k])
		if err != nil {
			t.Fatal(err)
		}
		messages[k] = message
		m, err := ParseHASMessage(message, mask)
		switch {
		case errors.Is(err, ErrHASMaskUnknown):
			clocksBeforeMask++
		case err != nil:
			t.Fatalf("message %d: %v", k.id, err)
		case m.Mask:
			mask, slow = m.MaskBlock, m
		default:
			clock = m
		}
	}
	if dummy != 35 || surplus != 9 || clocksBeforeMask != 2 || slow == nil || clock == nil {
		t.Fatalf("dummy %d, surplus %d, clocks before the mask %d, slow %v, clock %v", dummy, surplus, clocksBeforeMask, slow != nil, clock != nil)
	}
	if slow.TOH != 350 || !slow.Orbit || !slow.CodeBias || slow.PhaseBias || slow.MaskID != 20 || slow.IODSetID != 1 ||
		slow.OrbitValidity != 300 || len(slow.MaskBlock.Systems) != 2 {
		t.Fatalf("slow message = %+v", slow.HASHeader)
	}
	gps, galileo := slow.MaskBlock.Systems[0], slow.MaskBlock.Systems[1]
	if gps.GNSS != gnss.GPS || len(gps.Satellites) != 25 || !equalInts(gps.Signals, []int{0, 7, 9}) ||
		galileo.GNSS != gnss.Galileo || len(galileo.Satellites) != 24 || !equalInts(galileo.Signals, []int{1, 4, 7, 13}) {
		t.Fatalf("masks = %+v / %+v", gps, galileo)
	}
	if len(slow.Orbits) != 49 {
		t.Fatalf("%d orbit corrections", len(slow.Orbits))
	}
	if clock.TOH != 377 || !clock.ClockFull || clock.MaskID != 20 || clock.IODSetID != 1 || clock.ClockValidity != 60 || len(clock.Clocks) != 49 {
		t.Fatalf("clock message = %+v", clock.HASHeader)
	}
	// A correction of metres, not of kilometres or of nothing: every satellite
	// with data is within the field's ±10.2375 m and most are within a metre.
	small := 0
	for _, c := range clock.Clocks {
		if c.State == HASClockOK && math.Abs(c.Correction) < 1 {
			small++
		}
	}
	if small < 30 {
		t.Fatalf("only %d of %d clock corrections are under a metre", small, len(clock.Clocks))
	}
}

func TestHASSignalName(t *testing.T) {
	for _, c := range []struct {
		id    gnss.GNSSID
		index int
		want  string
	}{
		{gnss.Galileo, 0, "E1-B"}, {gnss.Galileo, 12, "E6-B"}, {gnss.Galileo, 14, "E6-B+C"}, {gnss.Galileo, 15, ""},
		{gnss.GPS, 0, "L1 C/A"}, {gnss.GPS, 1, ""}, {gnss.GPS, 9, "L2 P"}, {gnss.GPS, 13, "L5 I+Q"},
		{gnss.BeiDou, 0, ""}, {gnss.GPS, -1, ""}, {gnss.GPS, 16, ""},
	} {
		if got := HASSignalName(c.id, c.index); got != c.want {
			t.Errorf("HASSignalName(%v, %d) = %q, want %q", c.id, c.index, got, c.want)
		}
	}
	if HASStatusOperational.String() != "operational" || HASStatusTest.String() != "test" ||
		HASStatusDoNotUse.String() != "do_not_use" || HASStatusReserved.String() != "reserved" {
		t.Error("HASStatus names")
	}
}
