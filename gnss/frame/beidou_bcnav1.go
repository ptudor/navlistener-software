package frame

import (
	"encoding/binary"
	"errors"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/clock"
	"github.com/ptudor/gnss/kepler"
)

// BeiDou B1C B-CNAV1 decoding (BDS-SIS-B1C-1.0 §6.2 and §7). A frame lasts 18 s
// and has three subframes (Figure 6-1). A u-blox receiver delivers each as its
// own SFRBX message on the data component (sigId 6), told apart by length alone:
//
//   - Subframe 1, three words: the 72 symbols as broadcast, BCH(21,6) of the PRN
//     then BCH(51,8) of the seconds of hour, then 24 zero bits.
//   - Subframe 2, nineteen words: the 600 bits left after the receiver's LDPC
//     decoding, which are the week, the hour of week, one complete ephemeris and
//     clock set with its group delays, and a CRC-24Q.
//   - Subframe 3, nine words: the 264 bits of one page, which are a page type,
//     the health and integrity flags, the page's data and a CRC-24Q.
//
// The bits after the last message bit of subframes 2 and 3 are not part of the
// message and are not zero; they are ignored. Subframes 2 and 3 carry no
// satellite identity of their own, so the caller attributes them by the
// receiver's satellite number, as it does a GPS LNAV subframe.
//
// Checked on 40 minutes of a ZED-X20P's output, 3,237 frames from 14
// satellites: every subframe 1 is an exact codeword carrying the receiver's
// satellite number, and every subframe 2 and 3 passes its CRC. The same blocks
// are in B-CNAV2 (beidou_bcnav_blocks.go). Page types 1 to 4 are defined. That
// capture also holds a page type 60, which this ICD does not define: it is
// returned with its page type and nothing else.

const (
	bcnav1Subframe1Words = 3
	bcnav1Subframe2Words = 19
	bcnav1Subframe3Words = 9

	bcnav1Subframe2Bits = 600
	bcnav1Subframe3Bits = 264

	// bcnav1MaxSOH is the last seconds-of-hour count: it has an 18 s unit
	// and an effective range of 0 to 3582 s (Table 7-2).
	bcnav1MaxSOH = 199
)

// The k-stage registers of ICD Figure 6-2. Table 6-1 gives each code a
// polynomial of degree k, so a codeword is the k information bits followed by
// the sequence the register generates from them: bit i is the sum of the bits
// i-k+j for every term x^j of the polynomial below x^k. Each constant holds
// those terms, bit j for x^j.
const (
	bcnav1BCH21Taps = 0b010111   // x⁶+x⁴+x²+x+1
	bcnav1BCH51Taps = 0b10011111 // x⁸+x⁷+x⁴+x³+x²+x+1
)

// ErrBCNAV1Length is returned for a frame that has the length of no B-CNAV1
// subframe.
var ErrBCNAV1Length = errors.New("frame: not the length of a B-CNAV1 subframe")

// BeiDouBCNAV1 holds the decoded fields of one B-CNAV1 subframe. Subframe says
// which group of fields is set.
type BeiDouBCNAV1 struct {
	Subframe int // 1, 2 or 3

	// Subframe 1.
	PRN int
	// SOH is the seconds of the BDT hour at the start of this frame's subframe
	// 1 (Table 7-2), a multiple of 18.
	SOH int

	// Subframe 2.
	WN      int // BDT week number
	HOW     int // hours of the BDT week
	IODC    int
	IODE    int
	SatType int     // 1 GEO, 2 IGSO, 3 MEO (Table 7-8)
	TGDB2ap float64 // group delay, B2a pilot against the B3I reference, seconds
	ISCB1Cd float64 // B1C data against pilot component, seconds
	TGDB1Cp float64 // B1C pilot against B3I, seconds

	// Subframe 3. PageID is set for every page; the fields below it only for
	// the page types that Defined reports.
	PageID int
	HS     int // health status (Table 7-22)
	DIF    bool
	SIF    bool
	AIF    bool
	SISMAI int

	// The signal-in-space accuracy indices, raw: the ICD defines their bit
	// layout and defers their meaning (§7.16). SISAIoe is on pages 1 and 3,
	// the SISAIoc block on pages 1, 2 and 4.
	HasSISAIoe bool
	HasSISAIoc bool
	SISAIoe    int
	SISAItop   int
	SISAIocb   int
	SISAIoc1   int
	SISAIoc2   int

	// Page 1: the BDGIM coefficients α1..α9 in TECu and the BDT-UTC offset.
	BDGIM [9]float64
	UTC   clock.UTCParams

	// Almanac is page 4's midi almanac, which describes the satellite PRNa, not
	// the transmitter; nil for other pages and for PRNa 0.
	Almanac *BeiDouMidiAlmanac

	eph kepler.Ephemeris
	clk clock.Model
}

// Defined reports whether a subframe 3 page is one of the four types the ICD
// defines (Table 7-1), whose flags and data are therefore decoded.
func (m *BeiDouBCNAV1) Defined() bool {
	return m.Subframe == 3 && m.PageID >= 1 && m.PageID <= 4
}

// DecodeBeiDouBCNAV1 decodes one B-CNAV1 subframe, chosen by the number of
// words. A subframe 1 that is not an exact codeword fails with ErrBadBCH and a
// subframe 2 or 3 whose CRC does not match with ErrBadCRC: neither is partly
// decoded.
func DecodeBeiDouBCNAV1(words []uint32) (*BeiDouBCNAV1, error) {
	buf := make([]byte, len(words)*4)
	for i, w := range words {
		binary.BigEndian.PutUint32(buf[i*4:], w)
	}
	switch len(words) {
	case bcnav1Subframe1Words:
		return decodeBCNAV1Subframe1(buf)
	case bcnav1Subframe2Words:
		return decodeBCNAV1Subframe2(buf)
	case bcnav1Subframe3Words:
		return decodeBCNAV1Subframe3(buf)
	}
	return nil, ErrBCNAV1Length
}

// bcnav1Codeword reports whether the n bits at start are a codeword of the
// k-stage register with the given taps.
func bcnav1Codeword(r *BitReader, start, n, k int, taps uint64) bool {
	for i := k; i < n; i++ {
		window, _ := r.Bits(start+i-k, k) // bit i-k is the MSB
		sum := uint64(0)
		for j := 0; j < k; j++ {
			if taps>>j&1 != 0 {
				sum ^= window >> (k - 1 - j)
			}
		}
		bit, _ := r.Bits(start+i, 1)
		if sum&1 != bit {
			return false
		}
	}
	return true
}

func decodeBCNAV1Subframe1(buf []byte) (*BeiDouBCNAV1, error) {
	r := NewBitReaderN(buf, 72)
	if !bcnav1Codeword(r, 0, 21, 6, bcnav1BCH21Taps) || !bcnav1Codeword(r, 21, 51, 8, bcnav1BCH51Taps) {
		return nil, ErrBadBCH
	}
	prn, _ := r.Bits(0, 6)
	soh, _ := r.Bits(21, 8)
	if soh > bcnav1MaxSOH {
		return nil, errBadEpoch
	}
	return &BeiDouBCNAV1{Subframe: 1, PRN: int(prn), SOH: int(soh) * 18}, nil
}

// decodeBCNAV1Subframe2 reads Figure 6-6: WN(13) HOW(8) IODC(10) IODE(8)
// Ephemeris I(203) Ephemeris II(222) clock(69) TGD_B2ap(12) ISC_B1Cd(12)
// TGD_B1Cp(12) Rev(7) CRC(24). The CRC covers the 576 bits before it.
func decodeBCNAV1Subframe2(buf []byte) (*BeiDouBCNAV1, error) {
	if !CheckCRC24QBits(buf, 0, bcnav1Subframe2Bits) {
		return nil, ErrBadCRC
	}
	b := bcnavBlocks{NewBitReaderN(buf, bcnav1Subframe2Bits)}
	m := &BeiDouBCNAV1{
		Subframe: 2,
		WN:       int(b.u(0, 13)),
		HOW:      int(b.u(13, 8)),
		IODC:     int(b.u(21, 10)),
		IODE:     int(b.u(31, 8)),
		TGDB2ap:  float64(b.s(533, 12)) * p2m34,
		ISCB1Cd:  float64(b.s(545, 12)) * p2m34,
		TGDB1Cp:  float64(b.s(557, 12)) * p2m34,
	}
	if m.HOW > 167 {
		return nil, errBadEpoch // Table 7-2: hours of week 0 to 167
	}
	var err error
	if m.SatType, err = b.ephemerisI(39, &m.eph); err != nil {
		return nil, err
	}
	b.ephemerisII(242, &m.eph)
	if m.clk, err = b.clock(464); err != nil {
		return nil, err
	}
	return m, nil
}

// decodeBCNAV1Subframe3 reads one page (Figures 6-7 to 6-11). Every defined
// page starts PageID(6) HS(2) DIF(1) SIF(1) AIF(1) SISMAI(4), the three flags
// being those of the B1C signal. The CRC covers the 240 bits before it.
func decodeBCNAV1Subframe3(buf []byte) (*BeiDouBCNAV1, error) {
	if !CheckCRC24QBits(buf, 0, bcnav1Subframe3Bits) {
		return nil, ErrBadCRC
	}
	b := bcnavBlocks{NewBitReaderN(buf, bcnav1Subframe3Bits)}
	m := &BeiDouBCNAV1{Subframe: 3, PageID: int(b.u(0, 6))}
	if !m.Defined() {
		return m, nil
	}
	m.HS = int(b.u(6, 2))
	m.DIF = b.u(8, 1) != 0
	m.SIF = b.u(9, 1) != 0
	m.AIF = b.u(10, 1) != 0
	m.SISMAI = int(b.u(11, 4))
	oe := func(p int) {
		m.SISAIoe, m.HasSISAIoe = int(b.u(p, 5)), true
	}
	oc := func(p int) { // Figure 6-15: top(11) SISAIocb(5) SISAIoc1(3) SISAIoc2(3)
		m.SISAItop = int(b.u(p, 11))
		m.SISAIocb = int(b.u(p+11, 5))
		m.SISAIoc1 = int(b.u(p+16, 3))
		m.SISAIoc2 = int(b.u(p+19, 3))
		m.HasSISAIoc = true
	}
	switch m.PageID {
	case 1: // Figure 6-8: SISAIoe(5) SISAIoc(22) BDGIM(74) BDT-UTC(97) Rev(27)
		oe(15)
		oc(20)
		m.BDGIM = b.bdgim(42)
		m.UTC = b.utc(116)
	case 2: // Figure 6-9: SISAIoc(22) WNa(13) toa(8) four reduced almanacs(38) Rev(30)
		oc(15)
	case 3: // Figure 6-10: SISAIoe(5) EOP(138) BGTO(68) Rev(14)
		oe(15)
	case 4: // Figure 6-11: SISAIoc(22) midi almanac(156) Rev(47)
		oc(15)
		var err error
		if m.Almanac, err = b.midiAlmanac(37); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Ephemeris returns the orbit and clock of a subframe 2, which holds one
// complete set under one IODE and IODC, for the satellite svid.
//
// The clock's group delay is the one for the data component, which is the
// component this message is read from: BDS-SIS-B1C-1.0 §7.6.2 eq. 7-5 corrects
// it by TGD_B1Cp + ISC_B1Cd, where TGD_B1Cp alone (eq. 7-4) is the pilot
// component's.
func (m *BeiDouBCNAV1) Ephemeris(svid int) (kepler.Ephemeris, clock.Model, error) {
	if m == nil || m.Subframe != 2 {
		return kepler.Ephemeris{}, clock.Model{}, ErrWrongMsgType
	}
	eph, clk := m.eph, m.clk
	eph.ID, eph.SVID = gnss.BeiDou, svid
	clk.TGD = m.TGDB1Cp + m.ISCB1Cd
	return eph, clk, nil
}

// EncodeBeiDouBCNAV1Subframe1 returns the three words of a subframe 1 for a
// PRN and a seconds-of-hour count in 18 s units: the two codewords and the
// zero bits that follow them.
func EncodeBeiDouBCNAV1Subframe1(prn, soh int) []uint32 {
	var bits [96]uint8
	encode := func(start, n, k int, value int, taps uint64) {
		for i := 0; i < k; i++ {
			bits[start+i] = uint8(value >> (k - 1 - i) & 1)
		}
		for i := k; i < n; i++ {
			for j := 0; j < k; j++ {
				if taps>>j&1 != 0 {
					bits[start+i] ^= bits[start+i-k+j]
				}
			}
		}
	}
	encode(0, 21, 6, prn, bcnav1BCH21Taps)
	encode(21, 51, 8, soh, bcnav1BCH51Taps)
	words := make([]uint32, bcnav1Subframe1Words)
	for i, bit := range bits {
		words[i/32] |= uint32(bit) << (31 - i%32)
	}
	return words
}
