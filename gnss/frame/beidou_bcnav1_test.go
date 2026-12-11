package frame

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/ptudor/gnss"
)

// Frames of C30 and C39 as one ZED-X20P delivered them on 2026-12-11: each
// satellite's subframe 1, the subframe 2 that followed it, the subframe 3 pages
// after that, and the B2a message types 10, 11 and 30 of the same satellite and
// issue of data. Every expected value below was computed from these words by a
// separate program written from the ICD's figures and tables.
var (
	bcnav1C30Subframe1 = []uint32{0x7b574493, 0x95eff5d3, 0x1f000000}
	bcnav1C30Subframe2 = []uint32{
		0x2223e81a, 0x1b773009, 0x80540092, 0xd456d9ff, 0xe0e246b4, 0xf13c0045, 0x272f8d3e,
		0x9a3f26ed, 0x2867c4cd, 0xc312fed7, 0x5804ec00, 0x68003002, 0x1eb40323, 0xcc03f380,
		0x1c1bbb89, 0x86345007, 0x8cc007a6, 0xff87c600, 0x2ae55243,
	}
	bcnav1C30Page1 = []uint32{
		0x04020bc9, 0xefc9be43, 0x9263a02f, 0xd0d05000, 0x10020004, 0x6d472220, 0x8f702000,
		0x0000cc7d, 0xd34ff10e,
	}
	bcnav1C30Page2 = []uint32{
		0x0803793d, 0xf9110b9d, 0xc0273d00, 0x7b009d34, 0x01fc0271, 0xd008300f, 0x50000000,
		0x0000dbaa, 0xb16a266d,
	}
	bcnav1C30Page3 = []uint32{
		0x0c020697, 0x80c0fff7, 0x592ba4f8, 0x4eaffcc7, 0xc2ff0b00, 0x9111b51f, 0xfbd7fea7,
		0x0000c079, 0x3fff80e5,
	}
	bcnav1C30Page4 = []uint32{
		0x1003793d, 0xfaf9110b, 0x80b004a5, 0x14a4217e, 0xd21c10dd, 0x6c11ff80, 0x00000000,
		0x0000993f, 0x34053071,
	}
	bcnav1C30Page60 = []uint32{
		0xf002c269, 0xacb46c79, 0xda2893ee, 0xde2e79d8, 0x34859c79, 0x8b0bea95, 0x5eaa9d7c,
		0x79bcb16b, 0xb1783f87,
	}
	bcnav2C30Type10 = []uint32{
		0x78a93580, 0x8880406d, 0xdcc02601, 0x50024b51, 0x5b67ff83, 0x891ad3c4, 0xf001149c,
		0xbe34fa68, 0xfc2aa180,
	}
	bcnav2C30Type11 = []uint32{
		0x78b93584, 0x0226ed28, 0x67c4cdc3, 0x12fed758, 0x04ec0068, 0x0030021e, 0xb40323cc,
		0x03f3801c, 0x1bc52b2c,
	}
	bcnav2C30Type30 = []uint32{
		0x79e93588, 0x022ee261, 0x8d1401e3, 0x300006fa, 0x6fe9137c, 0x8724c740, 0x5fa1a0bf,
		0x18000000, 0x00aa4cdd,
	}

	bcnav1C39Subframe1 = []uint32{0x9c46fc93, 0x95eff5d3, 0x1f000000}
	bcnav1C39Subframe2 = []uint32{
		0x2223e81a, 0x1b773008, 0xa357fffc, 0xa25fb200, 0x019065cd, 0xdb6f0068, 0xfdb01015,
		0x4575921f, 0xd21584d4, 0xeefd4ed2, 0x4407dfff, 0x74011c00, 0x10840402, 0xb8029500,
		0x00cfbb91, 0xdb912007, 0x284007b1, 0x7fa8e480, 0xaf35fd5f,
	}
	bcnav2C39Type10 = []uint32{
		0x9ca93580, 0x8880406d, 0xdcc0228d, 0x5ffff289, 0x7ec80006, 0x4197376d, 0xbc01a3f6,
		0xc0405515, 0xd695c14a,
	}
	bcnav2C39Type11 = []uint32{
		0x9cb93584, 0x02121fd2, 0x1584d4ee, 0xfd4ed244, 0x07dfff74, 0x011c0010, 0x840402b8,
		0x02950000, 0xcf2b9482,
	}
	bcnav2C39Type30 = []uint32{
		0x9de93588, 0x022ee476, 0xe44801ca, 0x100006fb, 0x17ea937c, 0x8724c740, 0x5fa1a0a3,
		0x92000000, 0x00174abb,
	}
)

// bcnav1Patched returns a copy of a subframe 2 or 3 after edit has changed its
// message bits, with the CRC-24Q made to match again.
func bcnav1Patched(words []uint32, edit func(buf []byte)) []uint32 {
	bits := bcnav1Subframe3Bits
	if len(words) == bcnav1Subframe2Words {
		bits = bcnav1Subframe2Bits
	}
	buf := make([]byte, len(words)*4)
	for i, w := range words {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	edit(buf)
	setBits(buf, bits-24, 24, uint64(CRC24QBits(buf, 0, bits-24)))
	out := make([]uint32, len(words))
	for i := range out {
		out[i] = binary.BigEndian.Uint32(buf[i*4:])
	}
	return out
}

func relNear(got, want float64) bool {
	return math.Abs(got-want) <= 1e-12*math.Max(1, math.Abs(want))
}

func TestBCNAV1Subframe1(t *testing.T) {
	for _, tc := range []struct {
		words []uint32
		prn   int
	}{{bcnav1C30Subframe1, 30}, {bcnav1C39Subframe1, 39}} {
		m, err := DecodeBeiDouBCNAV1(tc.words)
		if err != nil {
			t.Fatalf("C%d subframe 1: %v", tc.prn, err)
		}
		if m.Subframe != 1 || m.PRN != tc.prn || m.SOH != 2628 {
			t.Errorf("C%d subframe 1 = subframe %d, PRN %d, SOH %d; want 1, %d, 2628", tc.prn, m.Subframe, m.PRN, m.SOH, tc.prn)
		}
		if got := EncodeBeiDouBCNAV1Subframe1(tc.prn, 2628/18); !equalWords(got, tc.words) {
			t.Errorf("C%d subframe 1 encodes to %08x, the satellite sent %08x", tc.prn, got, tc.words)
		}
	}
}

// One wrong symbol anywhere in the 72 leaves no codeword, so the subframe is
// refused and its PRN and seconds of hour are never read.
func TestBCNAV1Subframe1RejectsEveryFlippedSymbol(t *testing.T) {
	for bit := 0; bit < 72; bit++ {
		words := append([]uint32(nil), bcnav1C30Subframe1...)
		words[bit/32] ^= 1 << (31 - bit%32)
		if _, err := DecodeBeiDouBCNAV1(words); !errors.Is(err, ErrBadBCH) {
			t.Fatalf("symbol %d flipped: err = %v, want ErrBadBCH", bit, err)
		}
	}
}

func TestBCNAV1Subframe1SecondsOfHourRange(t *testing.T) {
	m, err := DecodeBeiDouBCNAV1(EncodeBeiDouBCNAV1Subframe1(63, 199))
	if err != nil || m.PRN != 63 || m.SOH != 3582 {
		t.Fatalf("last count of the hour = %+v, %v; want PRN 63 at 3582 s", m, err)
	}
	if _, err := DecodeBeiDouBCNAV1(EncodeBeiDouBCNAV1Subframe1(30, 200)); !errors.Is(err, errBadEpoch) {
		t.Fatalf("count 200 (3600 s): err = %v, want the epoch error", err)
	}
}

func TestBCNAV1Subframe2(t *testing.T) {
	m, err := DecodeBeiDouBCNAV1(bcnav1C30Subframe2)
	if err != nil {
		t.Fatal(err)
	}
	if m.Subframe != 2 || m.WN != 1092 || m.HOW != 125 || m.IODC != 13 || m.IODE != 13 || m.SatType != 3 {
		t.Errorf("header = subframe %d WN %d HOW %d IODC %d IODE %d SatType %d", m.Subframe, m.WN, m.HOW, m.IODC, m.IODE, m.SatType)
	}
	const p2m34 = 1.0 / (1 << 34)
	if m.TGDB2ap != -179*p2m34 || m.ISCB1Cd != -16*p2m34 || m.TGDB1Cp != -116*p2m34 {
		t.Errorf("group delays = %g, %g, %g", m.TGDB2ap, m.ISCB1Cd, m.TGDB1Cp)
	}
	eph, clk, err := m.Ephemeris(30)
	if err != nil {
		t.Fatal(err)
	}
	if eph.ID != gnss.BeiDou || eph.SVID != 30 || clk.ID != gnss.BeiDou {
		t.Errorf("identity = %v %d, clock %v", eph.ID, eph.SVID, clk.ID)
	}
	for _, f := range []struct {
		name      string
		got, want float64
	}{
		{"toe", eph.Toe, 450000},
		{"sqrtA", eph.SqrtA, 5282.651232195404},
		{"Adot", eph.ADot, 0.008961677551269531},
		{"deltaN", eph.DeltaN, 3.970343952190775e-09},
		{"deltaNDot", eph.DeltaNDot, -8.682612642230257e-14},
		{"M0", eph.M0, 0.8677030551322693},
		{"ecc", eph.Ecc, 0.0005275960429571569},
		{"omega", eph.Omega, 0.6501398913589339},
		{"Omega0", eph.Omega0, -2.4615951411239587},
		{"i0", eph.I0, 0.9432156467519538},
		{"OmegaDot", eph.OmegaDot, -6.780996741446864e-09},
		{"iDot", eph.IDot, 5.625234313588334e-11},
		{"Cis", eph.Cis, 2.421438694000244e-08},
		{"Cic", eph.Cic, 1.1175870895385742e-08},
		{"Crs", eph.Crs, 135.67578125},
		{"Crc", eph.Crc, 200.94921875},
		{"Cus", eph.Cus, 7.536262273788452e-06},
		{"Cuc", eph.Cuc, 6.700865924358368e-06},
		{"toc", clk.Toc, 450000},
		{"a0", clk.Af0, 0.000581313215661794},
		{"a1", clk.Af1, 6.866507362701668e-12},
		{"a2", clk.Af2, 0},
		// The data component's correction, eq. 7-5: TGD_B1Cp + ISC_B1Cd.
		{"TGD", clk.TGD, (-116 - 16) * p2m34},
	} {
		if !relNear(f.got, f.want) {
			t.Errorf("%s = %.17g, want %.17g", f.name, f.got, f.want)
		}
	}
}

// The eight bits after the message are the receiver's, not the satellite's:
// they change nothing. A changed message bit fails the CRC.
func TestBCNAV1Subframe2CRCAndTrailingBits(t *testing.T) {
	want, err := DecodeBeiDouBCNAV1(bcnav1C30Subframe2)
	if err != nil {
		t.Fatal(err)
	}
	words := append([]uint32(nil), bcnav1C30Subframe2...)
	words[18] ^= 0xFF
	got, err := DecodeBeiDouBCNAV1(words)
	if err != nil || *got != *want {
		t.Fatalf("trailing bits changed the result: %v", err)
	}
	for _, bit := range []int{0, 13, 300, 575, 576, 599} {
		words := append([]uint32(nil), bcnav1C30Subframe2...)
		words[bit/32] ^= 1 << (31 - bit%32)
		if _, err := DecodeBeiDouBCNAV1(words); !errors.Is(err, ErrBadCRC) {
			t.Errorf("message bit %d flipped: err = %v, want ErrBadCRC", bit, err)
		}
	}
}

// A satellite sends one ephemeris, clock and group-delay set in both messages.
// The B-CNAV1 subframe 2 must give exactly what the B-CNAV2 decoder assembles
// from types 10, 11 and 30 of the same issue of data.
func TestBCNAV1AgreesWithBCNAV2(t *testing.T) {
	for _, tc := range []struct {
		sv            int
		subframe2     []uint32
		t10, t11, t30 []uint32
	}{
		{30, bcnav1C30Subframe2, bcnav2C30Type10, bcnav2C30Type11, bcnav2C30Type30},
		{39, bcnav1C39Subframe2, bcnav2C39Type10, bcnav2C39Type11, bcnav2C39Type30},
	} {
		b1, err := DecodeBeiDouBCNAV1(tc.subframe2)
		if err != nil {
			t.Fatalf("C%d B-CNAV1: %v", tc.sv, err)
		}
		var b2 [3]*BeiDouBCNAV2
		for i, words := range [][]uint32{tc.t10, tc.t11, tc.t30} {
			if b2[i], err = DecodeBeiDouBCNAV2(words); err != nil {
				t.Fatalf("C%d B-CNAV2 message %d: %v", tc.sv, i, err)
			}
		}
		eph1, clk1, err := b1.Ephemeris(tc.sv)
		if err != nil {
			t.Fatal(err)
		}
		eph2, clk2, clkOK, err := AssembleBeiDouBCNAV2(tc.sv, b2[0], b2[1], b2[2])
		if err != nil || !clkOK {
			t.Fatalf("C%d B-CNAV2 assembly: %v, clock %v", tc.sv, err, clkOK)
		}
		if b1.IODE != b2[0].IODE || b1.IODC != b2[2].IODC || b1.WN != b2[0].WN || b1.SatType != b2[0].SatType {
			t.Errorf("C%d issue of data: B-CNAV1 IODE %d IODC %d WN %d, B-CNAV2 IODE %d IODC %d WN %d",
				tc.sv, b1.IODE, b1.IODC, b1.WN, b2[0].IODE, b2[2].IODC, b2[0].WN)
		}
		if eph1 != eph2 {
			t.Errorf("C%d ephemeris differs:\nB-CNAV1 %+v\nB-CNAV2 %+v", tc.sv, eph1, eph2)
		}
		// The polynomial is one set; the group delay each decoder attaches is its
		// own signal's.
		clk1.TGD, clk2.TGD = 0, 0
		if clk1 != clk2 {
			t.Errorf("C%d clock differs:\nB-CNAV1 %+v\nB-CNAV2 %+v", tc.sv, clk1, clk2)
		}
		if b1.TGDB2ap != b2[2].TGDB2ap || b1.TGDB1Cp != b2[2].TGDB1Cp {
			t.Errorf("C%d group delays differ: B-CNAV1 %g %g, B-CNAV2 %g %g", tc.sv, b1.TGDB2ap, b1.TGDB1Cp, b2[2].TGDB2ap, b2[2].TGDB1Cp)
		}
	}
}

func TestBCNAV1Subframe2Rejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(buf []byte)
		want error
	}{
		{"reserved satellite type", func(buf []byte) { setBits(buf, 50, 2, 0) }, errBadSatType},
		{"toe past the week", func(buf []byte) { setBits(buf, 39, 11, 2016) }, errBadEpoch},
		{"toc past the week", func(buf []byte) { setBits(buf, 464, 11, 2016) }, errBadEpoch},
		{"hour past the week", func(buf []byte) { setBits(buf, 13, 8, 168) }, errBadEpoch},
	} {
		if _, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Subframe2, tc.edit)); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if _, _, err := (&BeiDouBCNAV1{Subframe: 3}).Ephemeris(30); !errors.Is(err, ErrWrongMsgType) {
		t.Errorf("ephemeris of a subframe 3: err = %v", err)
	}
}

// An IGSO or GEO satellite's ΔA is relative to 42 162 200 m, not the MEO
// reference (Table 7-8). No such satellite is in the capture.
func TestBCNAV1SemiMajorAxisReference(t *testing.T) {
	m, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Subframe2, func(buf []byte) {
		setBits(buf, 50, 2, 2)
		setBits(buf, 52, 26, 512) // ΔA = +1 m
	}))
	if err != nil {
		t.Fatal(err)
	}
	eph, _, _ := m.Ephemeris(38)
	if m.SatType != 2 || !relNear(eph.SqrtA*eph.SqrtA, 42162201) {
		t.Errorf("SatType %d, A = %.6f m; want 2 and 42162201", m.SatType, eph.SqrtA*eph.SqrtA)
	}
}

func TestBCNAV1Subframe3Pages(t *testing.T) {
	page := func(words []uint32) *BeiDouBCNAV1 {
		t.Helper()
		m, err := DecodeBeiDouBCNAV1(words)
		if err != nil {
			t.Fatal(err)
		}
		if m.Subframe != 3 {
			t.Fatalf("subframe = %d", m.Subframe)
		}
		return m
	}
	common := func(m *BeiDouBCNAV1) {
		t.Helper()
		if !m.Defined() || m.HS != 0 || m.DIF || m.SIF || m.AIF || m.SISMAI != 1 {
			t.Errorf("page %d flags = HS %d DIF %v SIF %v AIF %v SISMAI %d", m.PageID, m.HS, m.DIF, m.SIF, m.AIF, m.SISMAI)
		}
	}
	oc := func(m *BeiDouBCNAV1) {
		t.Helper()
		if !m.HasSISAIoc || m.SISAItop != 1508 || m.SISAIocb != 30 || m.SISAIoc1 != 7 || m.SISAIoc2 != 7 {
			t.Errorf("page %d SISAIoc = %v top %d ocb %d oc1 %d oc2 %d", m.PageID, m.HasSISAIoc, m.SISAItop, m.SISAIocb, m.SISAIoc1, m.SISAIoc2)
		}
	}

	p1 := page(bcnav1C30Page1)
	common(p1)
	oc(p1)
	if p1.PageID != 1 || !p1.HasSISAIoe || p1.SISAIoe != 0 {
		t.Errorf("page 1 = type %d, SISAIoe %v %d", p1.PageID, p1.HasSISAIoe, p1.SISAIoe)
	}
	if want := [9]float64{19.375, -3.5, 7.125, 4.75, -7.25, 0.25, -0.375, 1.625, 0.625}; p1.BDGIM != want {
		t.Errorf("BDGIM = %v, want %v", p1.BDGIM, want)
	}
	u := p1.UTC
	if !relNear(u.A0, 2.9103830456733704e-11) || !relNear(u.A1, 1.7763568394002505e-15) || u.A2 != 0 ||
		u.DtLS != 4 || u.Tot != 447600 || u.WNot != 1092 || u.WNLSF != 573 || u.DN != 6 || u.DtLSF != 4 {
		t.Errorf("BDT-UTC = %+v", u)
	}

	p2 := page(bcnav1C30Page2)
	common(p2)
	oc(p2)
	if p2.PageID != 2 || p2.HasSISAIoe || p2.Almanac != nil {
		t.Errorf("page 2 = type %d, SISAIoe %v, almanac %v", p2.PageID, p2.HasSISAIoe, p2.Almanac)
	}

	p3 := page(bcnav1C30Page3)
	common(p3)
	if p3.PageID != 3 || !p3.HasSISAIoe || p3.SISAIoe != 0 || p3.HasSISAIoc {
		t.Errorf("page 3 = type %d, SISAIoe %v %d, SISAIoc %v", p3.PageID, p3.HasSISAIoe, p3.SISAIoe, p3.HasSISAIoc)
	}

	p4 := page(bcnav1C30Page4)
	common(p4)
	oc(p4)
	a := p4.Almanac
	if p4.PageID != 4 || p4.HasSISAIoe || a == nil {
		t.Fatalf("page 4 = type %d, SISAIoe %v, almanac %v", p4.PageID, p4.HasSISAIoe, a)
	}
	if a.PRN != 23 || a.SatType != 3 || a.WN != 1092 || a.Toa != 188416 || a.Ecc != 0.000335693359375 || a.SqrtA != 5282.5625 || a.Health != 0 {
		t.Errorf("midi almanac = %+v", a)
	}
}

// Page type 60 is on the air and not in the ICD. Its CRC still proves it was
// received, and nothing in it is read as a flag or a parameter.
func TestBCNAV1UndefinedPage(t *testing.T) {
	m, err := DecodeBeiDouBCNAV1(bcnav1C30Page60)
	if err != nil {
		t.Fatal(err)
	}
	if want := (BeiDouBCNAV1{Subframe: 3, PageID: 60}); *m != want {
		t.Errorf("undefined page decoded to %+v", m)
	}
	if m.Defined() {
		t.Error("page type 60 reported as defined")
	}
	for _, id := range []uint64{0, 5, 63} {
		got, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Page1, func(buf []byte) { setBits(buf, 0, 6, id) }))
		if err != nil || got.Defined() || got.PageID != int(id) || got.HS != 0 || got.HasSISAIoc {
			t.Errorf("page type %d = %+v, %v", id, got, err)
		}
	}
}

func TestBCNAV1Subframe3Flags(t *testing.T) {
	m, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Page3, func(buf []byte) {
		setBits(buf, 6, 2, 1)   // HS: unhealthy or in test
		setBits(buf, 8, 1, 1)   // DIF
		setBits(buf, 10, 1, 1)  // AIF
		setBits(buf, 11, 4, 15) // SISMAI
		setBits(buf, 15, 5, 21) // SISAIoe
	}))
	if err != nil {
		t.Fatal(err)
	}
	if m.HS != 1 || !m.DIF || m.SIF || !m.AIF || m.SISMAI != 15 || m.SISAIoe != 21 {
		t.Errorf("flags = HS %d DIF %v SIF %v AIF %v SISMAI %d SISAIoe %d", m.HS, m.DIF, m.SIF, m.AIF, m.SISMAI, m.SISAIoe)
	}
	sif, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Page2, func(buf []byte) { setBits(buf, 9, 1, 1) }))
	if err != nil || !sif.SIF || sif.DIF || sif.AIF {
		t.Errorf("SIF alone = %+v, %v", sif, err)
	}
}

func TestBCNAV1Subframe3Rejects(t *testing.T) {
	for _, bit := range []int{0, 7, 120, 239, 240, 263} {
		words := append([]uint32(nil), bcnav1C30Page1...)
		words[bit/32] ^= 1 << (31 - bit%32)
		if _, err := DecodeBeiDouBCNAV1(words); !errors.Is(err, ErrBadCRC) {
			t.Errorf("message bit %d flipped: err = %v, want ErrBadCRC", bit, err)
		}
	}
	// An almanac for no satellite is not an almanac; one past the week is an error.
	none, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Page4, func(buf []byte) { setBits(buf, 37, 6, 0) }))
	if err != nil || none.Almanac != nil {
		t.Errorf("PRNa 0: almanac %v, err %v", none.Almanac, err)
	}
	if _, err := DecodeBeiDouBCNAV1(bcnav1Patched(bcnav1C30Page4, func(buf []byte) { setBits(buf, 58, 8, 148) })); !errors.Is(err, errBadEpoch) {
		t.Errorf("toa past the week: err = %v", err)
	}
}

func TestBCNAV1Length(t *testing.T) {
	for _, n := range []int{0, 1, 2, 4, 8, 10, 18, 20} {
		if _, err := DecodeBeiDouBCNAV1(make([]uint32, n)); !errors.Is(err, ErrBCNAV1Length) {
			t.Errorf("%d words: err = %v, want ErrBCNAV1Length", n, err)
		}
	}
}
