package frame

import (
	"errors"
	"math"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/clock"
	"github.com/ptudor/gnss/kepler"
	"github.com/ptudor/gnss/physconst"
)

// errBeiDouSOWGap is returned when D1 subframes 1/2/3 are not broadcast-adjacent
// — the only coherence guard available, since D1 has no IODE/IODC-style tag.
var errBeiDouSOWGap = errors.New("frame: BeiDou D1 subframes not broadcast-adjacent (SOW gap)")

// errBadFraID is returned for a length-valid D1 frame with an out-of-range
// FraID (not 1..5) — a mis-tagged or corrupt frame.
var errBadFraID = errors.New("frame: BeiDou D1 FraID out of range (1..5)")

// ErrBadBCH is returned when a delivered BCH(15,11,1) code block fails its
// x^4+x+1 parity check (BDS-SIS-B1I-3.0 §5.1.3).
var ErrBadBCH = errors.New("frame: BeiDou D1 BCH check failed")

// BeiDou D1 NAV decoding (BDS-SIS-B1I-3.0 §5.2.4), for MEO/IGSO SVs. u-blox
// delivers each 300-bit subframe as one UBX-RXM-SFRBX of ten 30-bit words. The
// receiver delivers the BCH(15,11) parity in the low bits: four bits in word 1
// and eight bits (two de-interleaved blocks) in words 2–10. After verifying it,
// we concatenate the information bits
// into a 224-bit information stream and read fields at their ICD offsets. Offsets
// and scale factors follow BDS-SIS-B1I-3.0 Figures 5-8…5-10 and Tables
// 5-5…5-10, and the decode cross-validates against the B-CNAV2 (B2a) decode of
// the same SVs on real captured frames (go/internal/ingest/realframes_test.go:
// TestRealBeiDouD1, TestRealBeiDouD1AgreesWithBCNAV2).

// BeiDou scale factors beyond the shared set (note Crc/Crs use 2^-6, not GPS 2^-5).
const (
	p2m6  = 1.0 / (1 << 6)
	p2m24 = 1.0 / (1 << 24)
	p2m27 = 1.0 / (1 << 27)
	p2m50 = 1.0 / float64(uint64(1)<<50)
	p2m66 = p2m33 * p2m33 // 2^-66 (2^66 overflows uint64)
	bdsT0 = 8.0           // toe / toc step, seconds (2^3)
)

// BeiDouSubframe holds the decoded fields of one D1 subframe (FraID 1–3 carry the
// clock and the two ephemeris halves; a full set is assembled with AssembleBeiDou).
type BeiDouSubframe struct {
	FraID         int
	SOW           int
	Health        int // SatH1
	AODC          int // age of clock data (ICD Table 5-6)
	URAI          int
	WN            int // BDT week number
	Toc           float64
	Af0, Af1, Af2 float64
	TGD1, TGD2    float64    // B1I / B2I equipment group delays, seconds
	Alpha, Beta   [4]float64 // Klobuchar coefficients (ICD Table 5-5)
	AODE          int        // age of ephemeris data (ICD Table 5-8)
	toeMSB        int
	toeLSB        int
	eph           kepler.Ephemeris

	// Pnum is the page number of a subframe 4 or 5 page (§5.2.4.13).
	Pnum int
	// AmEpID is the expanded-almanac identification carried by the basic
	// almanac pages, subframe 4 pages 1–24 and subframe 5 pages 1–6
	// (§5.2.4.14); HasAmEpID marks those pages.
	AmEpID    int
	HasAmEpID bool
	// AlmanacWN and AlmanacToa are the truncated BDT week and time of
	// almanac carried by subframe 5 page 8 (§5.2.4.14). HasAlmanacRef marks
	// that page; together the fields anchor every D1 almanac page to an
	// absolute instant.
	AlmanacWN     int
	AlmanacToa    float64
	HasAlmanacRef bool
	// Almanac is set for an almanac page that carries one: a basic page, or
	// an expanded page (subframe 5 pages 11–23) whose satellite is resolved
	// with ResolveExpanded. Unused entries (√A = 0) leave it nil.
	Almanac *BeiDouD1Almanac
}

// BeiDouD1Almanac is one satellite's almanac from a D1 subframe 4 or 5 page
// (BDS-SIS-B1I-3.0 Figure 5-11-1 and 5-11-6, Table 5-14), scaled to SI.
type BeiDouD1Almanac struct {
	// SVID is the satellite described: the page number for subframe 4, page
	// number + 24 for subframe 5 pages 1–6 (§5.2.4.13), 0 for an expanded page
	// until ResolveExpanded maps it.
	SVID     int
	Pnum     int
	Expanded bool
	AmID     int // expanded pages only
	Toa      float64
	SqrtA    float64
	Ecc      float64
	DeltaI   float64 // rad, relative to i0 = 0.30π (MEO/IGSO) or 0 (GEO)
	Omega0   float64 // rad
	OmegaDot float64 // rad/s
	Omega    float64 // rad
	M0       float64 // rad
	A0, A1   float64 // s, s/s
}

// bdsAlmanacAxisTolerance is deliberately much wider than the complete
// B-CNAV2 ΔA range around the constellation's two reference axes (Table 7-8).
// It accepts coarse D1 elements for every BDS MEO, IGSO and GEO orbit while
// rejecting inactive expanded slots observed carrying a non-zero fill pattern
// that decodes to a physically impossible 65 539 km semi-major axis.
const bdsAlmanacAxisTolerance = 1_000_000.0

func validBeiDouAlmanacAxis(svid int, sqrtA float64) bool {
	if !(sqrtA > 0) || math.IsInf(sqrtA, 0) {
		return false
	}
	a := sqrtA * sqrtA
	meo := math.Abs(a-bcnavArefMEO) <= bdsAlmanacAxisTolerance
	geoIGSO := math.Abs(a-bcnavArefIGSO) <= bdsAlmanacAxisTolerance
	if svid != 0 && kepler.IsBeiDouGEO(gnss.BeiDou, svid) {
		return geoIGSO
	}
	return meo || geoIGSO
}

// ResolveExpanded maps an expanded page (subframe 5 pages 11–23) to its
// satellite by the broadcasting satellite's AmEpID and the page's AmID (Table
// 5-13): only AmEpID "11" makes these pages almanacs, and AmID 01, 10 and 11
// select SV IDs 31–43, 44–56 and 57–63 (pages 11–17). Reserved combinations and
// a toa past 602 112 s (Table 5-14) are refused.
func (a *BeiDouD1Almanac) ResolveExpanded(amEpID int) bool {
	if !a.Expanded || amEpID != 3 || a.Toa > 602112 {
		return false
	}
	switch {
	case a.AmID == 1:
		a.SVID = 30 + a.Pnum - 10
	case a.AmID == 2:
		a.SVID = 43 + a.Pnum - 10
	case a.AmID == 3 && a.Pnum <= 17:
		a.SVID = 56 + a.Pnum - 10
	default:
		return false
	}
	return true
}

// Ephemeris returns the Kepler elements of the almanac: toe is toa, every
// parameter the almanac omits is zero, and i0 is 0.30π, or 0 for a GEO
// (Table 5-15). GEO almanacs use the standard algorithm, so the GEO ephemeris
// rotation is not applied. An expanded page must be resolved first.
func (a *BeiDouD1Almanac) Ephemeris() (kepler.Ephemeris, error) {
	if a.SVID < 1 || a.SVID > 63 || !validBeiDouAlmanacAxis(a.SVID, a.SqrtA) {
		return kepler.Ephemeris{}, errBadAlmanac
	}
	i0 := 0.30
	if kepler.IsBeiDouGEO(gnss.BeiDou, a.SVID) {
		i0 = 0
	}
	return kepler.Ephemeris{
		ID: gnss.BeiDou, SVID: a.SVID,
		SqrtA: a.SqrtA, Ecc: a.Ecc, M0: a.M0, I0: i0*physconst.Pi + a.DeltaI,
		Omega0: a.Omega0, OmegaDot: a.OmegaDot, Omega: a.Omega,
		Toe: a.Toa, Almanac: true,
	}, nil
}

// beidouInfo builds the 224-bit information stream from the ten delivered
// words: the top 26 bits of word 1 followed by the top 22 bits of words 2–10.
// The omitted low bits are the BCH parity that DecodeBeiDouD1 verifies before
// calling this helper.
func beidouInfo(words []uint32) []byte {
	buf := make([]byte, 28) // 224 bits
	pos := 0
	put := func(v uint32, n int) {
		for i := 0; i < n; i++ {
			if v&(1<<uint(n-1-i)) != 0 {
				buf[pos>>3] |= 1 << uint(7-(pos&7))
			}
			pos++
		}
	}
	put((words[0]>>4)&0x3FFFFFF, 26)
	for i := 1; i < 10; i++ {
		put((words[i]>>8)&0x3FFFFF, 22)
	}
	return buf
}

func bch15Remainder(code uint16) uint16 {
	for bit := 14; bit >= 4; bit-- {
		if code&(1<<uint(bit)) != 0 {
			code ^= 0x13 << uint(bit-4) // g(x) = x^4 + x + 1
		}
	}
	return code & 0xF
}

func bch15Valid(info uint16, parity uint16) bool {
	return bch15Remainder((info<<4)|(parity&0xF)) == 0
}

// StampBeiDouD1BCH mutates the first ten words in place, writing parity bits for
// a synthetic/test D1 subframe while preserving its delivered information
// layout. It is a no-op when words is shorter than one complete subframe.
func StampBeiDouD1BCH(words []uint32) {
	if len(words) < 10 {
		return
	}
	stamp := func(info uint16) uint16 { return bch15Remainder(info << 4) }
	info1 := uint16((words[0] >> 4) & 0x7FF)
	words[0] = (words[0] &^ 0xF) | uint32(stamp(info1))
	for i := 1; i < 10; i++ {
		info := (words[i] >> 8) & 0x3FFFFF
		hi, lo := uint16(info>>11), uint16(info&0x7FF)
		words[i] = (words[i] &^ 0xFF) | uint32(stamp(hi)<<4|stamp(lo))
	}
}

func beidouBCHValid(words []uint32) bool {
	if !bch15Valid(uint16((words[0]>>4)&0x7FF), uint16(words[0]&0xF)) {
		return false
	}
	for i := 1; i < 10; i++ {
		info := (words[i] >> 8) & 0x3FFFFF
		if !bch15Valid(uint16(info>>11), uint16((words[i]>>4)&0xF)) ||
			!bch15Valid(uint16(info&0x7FF), uint16(words[i]&0xF)) {
			return false
		}
	}
	return true
}

// BeiDouParityValid reports whether a ten-word BeiDou subframe passes its
// BCH(15,11,1) parity. D1 and D2 subframes on B1I, B2I and B3I share this word
// structure (BDS-SIS-ICD-2.1 §5.1.3), so the check also verifies a subframe
// whose content has no decoder here.
func BeiDouParityValid(words []uint32) bool {
	return len(words) >= 10 && beidouBCHValid(words)
}

// DecodeBeiDouD1 decodes one D1 subframe from ten words.
func DecodeBeiDouD1(words []uint32) (*BeiDouSubframe, error) {
	if len(words) < 10 {
		return nil, ErrShortFrame
	}
	if !beidouBCHValid(words) {
		return nil, ErrBadBCH
	}
	r := NewBitReaderN(beidouInfo(words), 224)
	u := func(p, n int) uint64 { v, _ := r.Bits(p, n); return v }
	s := func(p, n int) int64 { v, _ := r.Signed(p, n); return v }

	fra := u(15, 3)
	sf := &BeiDouSubframe{
		FraID: int(fra),
		SOW:   int(u(18, 8)<<12 | u(26, 12)),
	}
	semi := physconst.Pi
	switch fra {
	case 1:
		// Figure 5-8. Note the clock order quirk: B1I broadcasts a2 BEFORE
		// a0 and a1 (a2@162, a0@173, a1@197), and the Klobuchar α/β set
		// rides in subframe 1 (@98–161), unlike GPS (subframe 4).
		sf.Health = int(u(38, 1))
		sf.AODC = int(u(39, 5))
		sf.URAI = int(u(44, 4))
		sf.WN = int(u(48, 13))
		sf.Toc = float64(u(61, 17)) * bdsT0
		if sf.Toc >= weekSeconds {
			return nil, errBadEpoch // BDS-SIS-ICD-2.1 Table 5-7: toc ≤ 604 792
		}
		sf.TGD1 = float64(s(78, 10)) * 1e-10 // 0.1 ns
		sf.TGD2 = float64(s(88, 10)) * 1e-10
		sf.Alpha[0] = float64(s(98, 8)) * p2m30
		sf.Alpha[1] = float64(s(106, 8)) * p2m27
		sf.Alpha[2] = float64(s(114, 8)) * p2m24
		sf.Alpha[3] = float64(s(122, 8)) * p2m24
		sf.Beta[0] = float64(s(130, 8)) * (1 << 11)
		sf.Beta[1] = float64(s(138, 8)) * (1 << 14)
		sf.Beta[2] = float64(s(146, 8)) * (1 << 16)
		sf.Beta[3] = float64(s(154, 8)) * (1 << 16)
		sf.Af2 = float64(s(162, 11)) * p2m66
		sf.Af0 = float64(s(173, 24)) * p2m33
		sf.Af1 = float64(s(197, 22)) * p2m50
		sf.AODE = int(u(219, 5))
	case 2:
		sf.eph.DeltaN = float64(s(38, 16)) * p2m43 * semi
		sf.eph.Cuc = float64(s(54, 18)) * p2m31
		sf.eph.M0 = float64(s(72, 32)) * p2m31 * semi
		sf.eph.Ecc = float64(u(104, 32)) * p2m33
		sf.eph.Cus = float64(s(136, 18)) * p2m31
		sf.eph.Crc = float64(s(154, 18)) * p2m6
		sf.eph.Crs = float64(s(172, 18)) * p2m6
		sf.eph.SqrtA = float64(u(190, 32)) * p2m19
		sf.toeMSB = int(u(222, 2))
	case 3:
		// Figure 5-10 field order: toe(15 LSB), i0, Cic, Ω̇, Cis, IDOT, Ω0, ω —
		// note IDOT sits BETWEEN Cis and Ω0 (the word-split fields are
		// contiguous in the parity-stripped information stream). Verified
		// against BDS-SIS-B1I-3.0 and cross-validated against the
		// ICD-authoritative B-CNAV2 decode of the same SVs (frame test).
		sf.toeLSB = int(u(38, 15))
		sf.eph.I0 = float64(s(53, 32)) * p2m31 * semi
		sf.eph.Cic = float64(s(85, 18)) * p2m31
		sf.eph.OmegaDot = float64(s(103, 24)) * p2m43 * semi
		sf.eph.Cis = float64(s(127, 18)) * p2m31
		sf.eph.IDot = float64(s(145, 14)) * p2m43 * semi
		sf.eph.Omega0 = float64(s(159, 32)) * p2m31 * semi
		sf.eph.Omega = float64(s(191, 32)) * p2m31 * semi
	case 4, 5:
		// Almanac pages (Figure 5-11-1; expanded pages Figure 5-11-6 share the
		// layout with AmID in place of AmEpID). Subframe 5 page 8 supplies the
		// WNa/toa reference for the set. Health and time-offset pages are
		// structurally valid and not decoded here.
		sf.Pnum = int(u(39, 7))
		if fra == 5 && sf.Pnum == 8 {
			sf.AlmanacWN = int(u(145, 8))
			sf.AlmanacToa = float64(u(153, 8)) * (1 << 12)
			if sf.AlmanacToa > 602112 {
				return nil, errBadEpoch // Table 5-14: toa ≤ 602 112 s
			}
			sf.HasAlmanacRef = true
			break
		}
		basic := (fra == 4 && sf.Pnum >= 1 && sf.Pnum <= 24) || (fra == 5 && sf.Pnum >= 1 && sf.Pnum <= 6)
		expanded := fra == 5 && sf.Pnum >= 11 && sf.Pnum <= 23
		if !basic && !expanded {
			break
		}
		a := &BeiDouD1Almanac{
			Pnum:     sf.Pnum,
			SqrtA:    float64(u(46, 24)) / (1 << 11),
			A1:       float64(s(70, 11)) / float64(uint64(1)<<38),
			A0:       float64(s(81, 11)) / (1 << 20),
			Omega0:   float64(s(92, 24)) / (1 << 23) * semi,
			Ecc:      float64(u(116, 17)) / (1 << 21),
			DeltaI:   float64(s(133, 16)) / (1 << 19) * semi,
			Toa:      float64(u(149, 8)) * (1 << 12),
			OmegaDot: float64(s(157, 17)) / float64(uint64(1)<<38) * semi,
			Omega:    float64(s(174, 24)) / (1 << 23) * semi,
			M0:       float64(s(198, 24)) / (1 << 23) * semi,
		}
		if basic {
			sf.AmEpID, sf.HasAmEpID = int(u(222, 2)), true
			a.SVID = sf.Pnum
			if fra == 5 {
				a.SVID += 24
			}
			if a.Toa > 602112 {
				return nil, errBadEpoch // Table 5-14: toa ≤ 602 112 s
			}
		} else {
			// Reserved unless the satellite's AmEpID is "11"; validated only
			// by ResolveExpanded, so a reserved page never fails the frame.
			a.Expanded, a.AmID = true, int(u(222, 2))
		}
		// Inactive entries are not consistently all zero. Live expanded pages
		// also use a repeated non-zero fill pattern; only expose an Almanac when
		// its axis lies on one of the BDS constellation's two orbital shells.
		// SVID 0 means an expanded page not yet mapped through AmID.
		if validBeiDouAlmanacAxis(a.SVID, a.SqrtA) {
			sf.Almanac = a
		}
	default:
		// FraID must be 1..5 (BDS-SIS-B1I-3.0 §5.2). A length-valid frame with an
		// out-of-range FraID (0/6/7) is mis-tagged or corrupt — reject so the caller counts
		// a decode error and records no capability off garbage.
		return nil, errBadFraID
	}
	return sf, nil
}

// AssembleBeiDou combines D1 subframes 1/2/3 into the ephemeris and clock model.
// toe is the 17-bit value split across subframes 2 (2 MSB) and 3 (15 LSB). svid
// tags the constellation; kepler applies the GEO rotation for C01–C05/C59–C63.
func AssembleBeiDou(svid int, sf1, sf2, sf3 *BeiDouSubframe) (kepler.Ephemeris, clock.Model, error) {
	if sf1 == nil || sf2 == nil || sf3 == nil {
		return kepler.Ephemeris{}, clock.Model{}, ErrShortFrame
	}
	// Defense-in-depth against a mis-wired caller, same as every sibling
	// assembler (the regression fix idiom): a transposed argument list whose SOWs still
	// march +6/+6 passes the adjacency rule below, and toe is split across
	// sf2/sf3, so slot identity must be checked on FraID (already validated
	// 1..5 at decode), not inferred from timing.
	if sf1.FraID != 1 || sf2.FraID != 2 || sf3.FraID != 3 {
		return kepler.Ephemeris{}, clock.Model{}, ErrWrongMsgType
	}
	// D1 carries no AODE-style pairing tag across subframes (unlike GPS
	// IODE/IODC, Galileo IODnav, or B-CNAV2's SOW-adjacency check on m10/m11), so
	// broadcast adjacency — sf1/sf2/sf3 are each exactly 6s apart within one 30s
	// D1 frame — is the only valid rule. Without it, a stale sf2 (e.g. from
	// before an hourly changeover, after a subframe-2 loss) can pair with a
	// fresh sf1/sf3: toe is split across sf2/sf3, so this splices a toe
	// belonging to neither, fabricating a garbage ephemeris that would
	// otherwise pass the toe-based IOD gate in state.go and fire a false
	// critical orbit-disco event. The delta wraps mod 604800 so the one
	// legitimate frame per week that straddles the BDT rollover (604794 → 0 → 6)
	// still assembles; the exact +6 rule is unchanged everywhere else, and an
	// out-of-domain SOW fails the check rather than being normalized (sowDelta).
	d21, ok21 := sowDelta(sf2.SOW, sf1.SOW)
	d32, ok32 := sowDelta(sf3.SOW, sf2.SOW)
	if !ok21 || !ok32 || d21 != 6 || d32 != 6 {
		return kepler.Ephemeris{}, clock.Model{}, errBeiDouSOWGap
	}
	eph := sf2.eph
	eph.I0, eph.Cic, eph.OmegaDot = sf3.eph.I0, sf3.eph.Cic, sf3.eph.OmegaDot
	eph.Cis, eph.Omega0, eph.Omega, eph.IDot = sf3.eph.Cis, sf3.eph.Omega0, sf3.eph.Omega, sf3.eph.IDot
	eph.Toe = float64(sf2.toeMSB<<15|sf3.toeLSB) * bdsT0
	if eph.Toe >= weekSeconds {
		// toe is split across subframes 2 and 3, so the week bound can only be
		// applied once both halves are in hand (BDS-SIS-ICD-2.1 Table 5-10: ≤ 604 792).
		return kepler.Ephemeris{}, clock.Model{}, errBadEpoch
	}
	eph.ID = gnss.BeiDou
	eph.SVID = svid
	clk := clock.Model{
		ID:  gnss.BeiDou,
		Toc: sf1.Toc, Af0: sf1.Af0, Af1: sf1.Af1, Af2: sf1.Af2, TGD: sf1.TGD1,
	}
	return eph, clk, nil
}
