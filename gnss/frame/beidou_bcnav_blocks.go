package frame

import (
	"math"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/clock"
	"github.com/ptudor/gnss/kepler"
	"github.com/ptudor/gnss/physconst"
)

// The data blocks B-CNAV1 (B1C) and B-CNAV2 (B2a) have in common. Both ICDs
// define the same blocks with the same bit allocations and scale factors
// (BDS-SIS-B1C-1.0 §6.2.3.4 Figures 6-12…6-21 and BDS-SIS-B2a-1.0 §6.2.2.3
// Figures 6-11…6-20; Tables 7-5, 7-8, 7-10, 7-13 and 7-20 of each), and a
// satellite sends the same values in both messages: in 40 minutes of one
// receiver's B1C and B2a frames, every B-CNAV1 ephemeris, clock and group delay
// equalled the B-CNAV2 set with the same IODE bit for bit (19 sets). Each reader
// takes the bit offset of its block in the message.
type bcnavBlocks struct{ r *BitReader }

func (b bcnavBlocks) u(p, n int) uint64 { v, _ := b.r.Bits(p, n); return v }
func (b bcnavBlocks) s(p, n int) int64  { v, _ := b.r.Signed(p, n); return v }

// ephemerisI reads the 203-bit Ephemeris I block into eph and returns the
// satellite orbit type: toe(11) SatType(2) ΔA(26) Ȧ(25) Δn0(17) Δṅ0(23) M0(33)
// e(33) ω(33), Table 7-8. ΔA is relative to the reference axis of the orbit type.
func (b bcnavBlocks) ephemerisI(p int, eph *kepler.Ephemeris) (int, error) {
	satType := int(b.u(p+11, 2))
	if satType == 0 {
		return 0, errBadSatType
	}
	aref := bcnavArefMEO
	if satType != 3 {
		aref = bcnavArefIGSO
	}
	eph.Toe = float64(b.u(p, 11)) * bcnavT0
	if eph.Toe >= weekSeconds {
		return 0, errBadEpoch // Table 7-8: toe ≤ 604 500
	}
	semi := physconst.Pi
	eph.SqrtA = math.Sqrt(aref + float64(b.s(p+13, 26))*p2m9)
	eph.ADot = float64(b.s(p+39, 25)) * p2m21 // Ȧ, m/s
	eph.DeltaN = float64(b.s(p+64, 17)) * p2m44 * semi
	eph.DeltaNDot = float64(b.s(p+81, 23)) * p2m57 * semi // Δṅ₀, rad/s²
	eph.M0 = float64(b.s(p+104, 33)) * p2m32 * semi
	eph.Ecc = float64(b.u(p+137, 33)) * p2m34
	eph.Omega = float64(b.s(p+170, 33)) * p2m32 * semi
	return satType, nil
}

// ephemerisII reads the 222-bit Ephemeris II block into eph: Ω0(33) i0(33)
// Ω̇(19) i̇(15) Cis(16) Cic(16) Crs(24) Crc(24) Cus(21) Cuc(21), Table 7-8.
func (b bcnavBlocks) ephemerisII(p int, eph *kepler.Ephemeris) {
	semi := physconst.Pi
	eph.Omega0 = float64(b.s(p, 33)) * p2m32 * semi
	eph.I0 = float64(b.s(p+33, 33)) * p2m32 * semi
	eph.OmegaDot = float64(b.s(p+66, 19)) * p2m44 * semi
	eph.IDot = float64(b.s(p+85, 15)) * p2m44 * semi
	eph.Cis = float64(b.s(p+100, 16)) * p2m30
	eph.Cic = float64(b.s(p+116, 16)) * p2m30
	eph.Crs = float64(b.s(p+132, 24)) * p2m8
	eph.Crc = float64(b.s(p+156, 24)) * p2m8
	eph.Cus = float64(b.s(p+180, 21)) * p2m30
	eph.Cuc = float64(b.s(p+201, 21)) * p2m30
}

// clock reads the 69-bit clock correction block: toc(11) a0(25) a1(22) a2(11),
// Table 7-5. The group delays are separate fields of the message that carries it.
func (b bcnavBlocks) clock(p int) (clock.Model, error) {
	m := clock.Model{
		ID:  gnss.BeiDou,
		Toc: float64(b.u(p, 11)) * bcnavT0,
		Af0: float64(b.s(p+11, 25)) * p2m34,
		Af1: float64(b.s(p+36, 22)) * p2m50,
		Af2: float64(b.s(p+58, 11)) * p2m66,
	}
	if m.Toc >= weekSeconds {
		return clock.Model{}, errBadEpoch // Table 7-5: toc ≤ 604 500
	}
	return m, nil
}

// bdgim reads the 74-bit ionospheric delay correction block, the BDGIM
// coefficients α1..α9 in TECu at 2⁻³ resolution (Table 7-10): α1 is 10 bits
// unsigned; α2 8 signed; α3 and α4 8 unsigned; α5 8 unsigned with the −2⁻³
// scale; α6..α9 8 signed.
func (b bcnavBlocks) bdgim(p int) [9]float64 {
	const p2m3 = 1.0 / 8.0
	var a [9]float64
	a[0] = float64(b.u(p, 10)) * p2m3
	a[1] = float64(b.s(p+10, 8)) * p2m3
	a[2] = float64(b.u(p+18, 8)) * p2m3
	a[3] = float64(b.u(p+26, 8)) * p2m3
	a[4] = float64(b.u(p+34, 8)) * -p2m3
	for i := 0; i < 4; i++ {
		a[5+i] = float64(b.s(p+42+8*i, 8)) * p2m3
	}
	return a
}

// utc reads the 97-bit BDT-UTC time offset block (Table 7-20): A0UTC(16,
// 2⁻³⁵ s) A1UTC(13, 2⁻⁵¹ s/s) A2UTC(7, 2⁻⁶⁸ s/s²) ΔtLS(8, 1 s) tot(16, 2⁴ s)
// WNot(13) WNLSF(13) DN(3) ΔtLSF(8). The coefficients and the two leap counts
// are two's complement. ΔtLS and ΔtLSF are the BDT-UTC leap counts: BDT itself
// has no leap seconds.
func (b bcnavBlocks) utc(p int) clock.UTCParams {
	return clock.UTCParams{
		A0:    float64(b.s(p, 16)) * p2m35,
		A1:    float64(b.s(p+16, 13)) * p2m51,
		A2:    float64(b.s(p+29, 7)) * p2m68,
		DtLS:  float64(b.s(p+36, 8)),
		Tot:   float64(b.u(p+44, 16)) * 16,
		WNot:  int(b.u(p+60, 13)),
		WNLSF: int(b.u(p+73, 13)),
		DN:    int(b.u(p+86, 3)),
		DtLSF: float64(b.s(p+89, 8)),
	}
}

// midiAlmanac reads the 156-bit midi almanac block (Table 7-13). It describes
// the satellite PRNa, not the transmitter, and a block with PRNa 0 holds no
// almanac: the result is then nil.
func (b bcnavBlocks) midiAlmanac(p int) (*BeiDouMidiAlmanac, error) {
	semi := physconst.Pi
	alm := &BeiDouMidiAlmanac{
		PRN:      int(b.u(p, 6)),
		SatType:  int(b.u(p+6, 2)),
		WN:       int(b.u(p+8, 13)),
		Toa:      float64(b.u(p+21, 8)) * (1 << 12),
		Ecc:      float64(b.u(p+29, 11)) / (1 << 16),
		DeltaI:   float64(b.s(p+40, 11)) / (1 << 14) * semi,
		SqrtA:    float64(b.u(p+51, 17)) / (1 << 4),
		Omega0:   float64(b.s(p+68, 16)) / (1 << 15) * semi,
		OmegaDot: float64(b.s(p+84, 11)) / float64(uint64(1)<<33) * semi,
		Omega:    float64(b.s(p+95, 16)) / (1 << 15) * semi,
		M0:       float64(b.s(p+111, 16)) / (1 << 15) * semi,
		Af0:      float64(b.s(p+127, 11)) / (1 << 20),
		Af1:      float64(b.s(p+138, 10)) / float64(uint64(1)<<37),
		Health:   int(b.u(p+148, 8)),
	}
	if alm.Toa > 602112 {
		return nil, errBadEpoch // Table 7-13: toa 0~602112 s
	}
	if alm.PRN == 0 {
		return nil, nil
	}
	return alm, nil
}
