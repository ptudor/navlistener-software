package frame

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/ptudor/gnss/physconst"
)

// NavICSPS is one IRNSS SPS L5 subframe after deinterleaving and Viterbi
// decoding (IRNSS-SPS ICD 1.1, §§5–6). TOW counts the start of the next
// subframe. WN is the transmitted ten-bit week. Angles are in radians.
type NavICSPS struct {
	Subframe int           `json:"subframe"`
	NextTOW  int           `json:"next_tow_s"`
	Alert    bool          `json:"alert"`
	AutoNav  bool          `json:"autonav"`
	Idle     bool          `json:"idle,omitempty"`
	Clock    *NavICClock   `json:"clock,omitempty"`
	Orbit    *NavICOrbit   `json:"orbit,omitempty"`
	Message  *NavICMessage `json:"message,omitempty"`
}

// NavICClock includes the harmonic corrections sent with the clock in SF1.
// L5Bad and SBad are the two independent navigation data flags in Table 24.
type NavICClock struct {
	WN     int     `json:"week_mod_1024"`
	Af0    float64 `json:"af0_s"`
	Af1    float64 `json:"af1_s_s"`
	Af2    float64 `json:"af2_s_s2"`
	URA    int     `json:"ura_index"`
	Toc    int     `json:"toc_s"`
	TGD    float64 `json:"tgd_s"`
	DeltaN float64 `json:"delta_n_rad_s"`
	IODEC  int     `json:"iodec"`
	L5Bad  bool    `json:"l5_bad"`
	SBad   bool    `json:"s_bad"`
	Cuc    float64 `json:"cuc_rad"`
	Cus    float64 `json:"cus_rad"`
	Cic    float64 `json:"cic_rad"`
	Cis    float64 `json:"cis_rad"`
	Crc    float64 `json:"crc_m"`
	Crs    float64 `json:"crs_m"`
	IDot   float64 `json:"idot_rad_s"`
}

// NavICOrbit contains the remaining ephemeris terms from SF2.
type NavICOrbit struct {
	M0       float64 `json:"m0_rad"`
	Toe      int     `json:"toe_s"`
	E        float64 `json:"e"`
	SqrtA    float64 `json:"sqrt_a_m_half"`
	Omega0   float64 `json:"omega0_rad"`
	Omega    float64 `json:"omega_rad"`
	OmegaDot float64 `json:"omega_dot_rad_s"`
	I0       float64 `json:"i0_rad"`
}

// NavICMessage identifies the transmitting spacecraft independently of the
// subject of an almanac or differential correction. Reserved types have no
// interpreted payload. Octets remain data, including nonprinting text bytes.
type NavICMessage struct {
	ID           int                `json:"id"`
	PRN          int                `json:"prn"`
	Grid         *NavICGrid         `json:"grid,omitempty"`
	Almanac      *NavICAlmanac      `json:"almanac,omitempty"`
	Time         *NavICTime         `json:"time,omitempty"`
	Earth        *NavICEarth        `json:"earth,omitempty"`
	Differential *NavICDifferential `json:"differential,omitempty"`
	Text         *NavICText         `json:"text,omitempty"`
}

type NavICGrid struct {
	Regions int     `json:"regions_mask"`
	Region  int     `json:"region"`
	Issue   int     `json:"iodi"`
	GIVEI   [15]int `json:"givei"`
	GIVD    [15]int `json:"givd_eighth_m"` // preserve the unavailable code
}

type NavICAlmanac struct {
	PRN      int     `json:"prn"`
	WN       int     `json:"week_mod_1024"`
	Toa      int     `json:"toa_s"`
	E        float64 `json:"e"`
	I0       float64 `json:"i0_rad"`
	OmegaDot float64 `json:"omega_dot_rad_s"`
	SqrtA    float64 `json:"sqrt_a_m_half"`
	Omega0   float64 `json:"omega0_rad"`
	Omega    float64 `json:"omega_rad"`
	M0       float64 `json:"m0_rad"`
	Af0      float64 `json:"af0_s"`
	Af1      float64 `json:"af1_s_s"`
	ISC      float64 `json:"isc_s"`
}

type NavICTime struct {
	UTC          [3]float64 `json:"utc_coefficients"`
	Leap         int        `json:"leap_s"`
	UTCReference int        `json:"utc_reference_s"`
	UTCWeek      int        `json:"utc_week_mod_1024"`
	LeapWeek     int        `json:"leap_week_mod_1024"`
	LeapDay      int        `json:"leap_day"`
	NextLeap     int        `json:"next_leap_s"`
	Offset       [3]float64 `json:"offset_coefficients"`
	Reference    int        `json:"reference_s"`
	Week         int        `json:"week_mod_1024"`
	System       int        `json:"system_id"`
}

type NavICEarth struct {
	Reference int        `json:"reference_s"`
	Polar     [2]float64 `json:"polar_arcsec"`
	PolarRate [2]float64 `json:"polar_arcsec_day"`
	UT1       float64    `json:"ut1_utc_s"`
	UT1Rate   float64    `json:"ut1_utc_s_day"`
	Alpha     [4]float64 `json:"alpha"`
	Beta      [4]float64 `json:"beta"`
}

type NavICDifferential struct {
	PRN      int     `json:"prn"`
	Af0      float64 `json:"af0_s"`
	Af1      float64 `json:"af1_s_s"`
	UDRA     int     `json:"udra"`
	Alpha    float64 `json:"alpha"`
	Beta     float64 `json:"beta"`
	Gamma    float64 `json:"gamma_rad"`
	I        float64 `json:"i_rad"`
	Omega    float64 `json:"omega_rad"`
	A        float64 `json:"a_m"`
	UDRARate int     `json:"udra_rate"`
	IODEC    int     `json:"iodec"`
	Tod      int     `json:"tod_s"`
}

type NavICText struct {
	ID     int      `json:"id"`
	Count  int      `json:"blocks"`
	Block  int      `json:"block"`
	Octets [25]byte `json:"octets"`
}

// Deprecated: the former placeholder error is retained for source compatibility.
var ErrNavICDeferred = errors.New("frame: NavIC decoder deferred")

var ErrNavICFormat = errors.New("frame: invalid NavIC SPS subframe")

// DecodeNavICSPS validates a subframe. Use DecodeNavICL5 to read its fields.
func DecodeNavICSPS(words []uint32) error {
	_, err := DecodeNavICL5(words)
	return err
}

// DecodeNavICL5 expects ten MSB-first words from NAVICRaw (SBF 4093)
// or ZED-X20P RXM-SFRBX (7,0). See docs/CONSTELLATIONS.md §4.1. The CRC
// covers 262 source bits followed by its 24 check bits. Six terminating
// zeros are part of the subframe. The other 28 bits are receiver padding.
func DecodeNavICL5(words []uint32) (*NavICSPS, error) {
	if len(words) < 10 {
		return nil, ErrShortFrame
	}
	if len(words) != 10 {
		return nil, ErrNavICFormat
	}
	var b [40]byte
	for i, w := range words {
		binary.BigEndian.PutUint32(b[4*i:], w)
	}
	if !CheckCRC24QBits(b[:], 0, 286) {
		return nil, ErrBadCRC
	}
	r := NewBitReaderN(b[:], 292)
	u := func(p, n int) int { v, _ := r.Bits(p, n); return int(v) }
	s := func(p, n int) int { v, _ := r.Signed(p, n); return int(v) }
	scaled := func(p, n, exp int) float64 { return math.Ldexp(float64(s(p, n)), exp) }
	angle := func(p, n, exp int) float64 { return scaled(p, n, exp) * physconst.Pi }
	if u(286, 6) != 0 {
		return nil, ErrNavICFormat
	}
	count := u(8, 17)
	if count < 1 || count > 50400 {
		return nil, errBadEpoch
	}
	m := &NavICSPS{Subframe: u(27, 2) + 1, NextTOW: count * 12, Alert: u(25, 1) != 0, AutoNav: u(26, 1) != 0}
	// §5.10.3. A valid CRC and alert can accompany fill in a primary page.
	if m.Subframe <= 2 {
		start := 30
		if m.Subframe == 1 {
			start = 40
		}
		idle := true
		for i := start; i < 262; i += 2 {
			if u(i, 2) != 1 {
				idle = false
				break
			}
		}
		if idle {
			if !m.Alert {
				return nil, ErrNavICFormat
			}
			m.Idle = true
			return m, nil
		}
	}
	switch m.Subframe {
	case 1: // Fig. 13
		c := &NavICClock{WN: u(30, 10), Af0: scaled(40, 22, -31), Af1: scaled(62, 16, -43), Af2: scaled(78, 8, -55),
			URA: u(86, 4), Toc: u(90, 16) * 16, TGD: scaled(106, 8, -31), DeltaN: angle(114, 22, -41),
			IODEC: u(136, 8), L5Bad: u(154, 1) != 0, SBad: u(155, 1) != 0,
			Cuc: scaled(156, 15, -28), Cus: scaled(171, 15, -28), Cic: scaled(186, 15, -28), Cis: scaled(201, 15, -28),
			Crc: scaled(216, 15, -4), Crs: scaled(231, 15, -4), IDot: angle(246, 14, -43)}
		if c.Toc >= 604800 {
			return nil, errBadEpoch
		}
		m.Clock = c
	case 2: // Fig. 14. The two unsigned 32-bit fields must fit on 32-bit hosts too.
		e, _ := r.Bits(78, 32)
		a, _ := r.Bits(110, 32)
		o := &NavICOrbit{M0: angle(30, 32, -31), Toe: u(62, 16) * 16, E: math.Ldexp(float64(e), -33), SqrtA: math.Ldexp(float64(a), -19),
			Omega0: angle(142, 32, -31), Omega: angle(174, 32, -31), OmegaDot: angle(206, 22, -41), I0: angle(228, 32, -31)}
		if o.Toe >= 604800 {
			return nil, errBadEpoch
		}
		if o.SqrtA == 0 {
			return nil, ErrNavICFormat
		}
		m.Orbit = o
	case 3, 4: // Figs. 15–22
		msg := &NavICMessage{ID: u(30, 6), PRN: u(256, 6)}
		if msg.PRN < 1 || msg.PRN > 14 {
			return nil, ErrNavICFormat
		}
		m.Message = msg
		switch msg.ID {
		case 5:
			g := &NavICGrid{Regions: u(36, 10), Region: u(46, 4), Issue: u(245, 3)}
			for j := range g.GIVEI {
				g.GIVEI[j] = u(50+13*j, 4)
				g.GIVD[j] = u(54+13*j, 9)
			}
			msg.Grid = g
		case 7:
			msg.Almanac = &NavICAlmanac{WN: u(36, 10), E: math.Ldexp(float64(u(46, 16)), -21), Toa: u(62, 16) * 16,
				I0: angle(78, 24, -23), OmegaDot: angle(102, 16, -38), SqrtA: math.Ldexp(float64(u(118, 24)), -11),
				Omega0: angle(142, 24, -23), Omega: angle(166, 24, -23), M0: angle(190, 24, -23), Af0: scaled(214, 11, -20),
				Af1: scaled(225, 11, -38), PRN: u(236, 6), ISC: scaled(242, 8, -31)}
		case 9, 26:
			msg.Time = &NavICTime{UTC: [3]float64{scaled(36, 16, -35), scaled(52, 13, -51), scaled(65, 7, -68)},
				Leap: s(72, 8), UTCReference: u(80, 16) * 16, UTCWeek: u(96, 10), LeapWeek: u(106, 10), LeapDay: u(116, 4), NextLeap: s(120, 8),
				Offset: [3]float64{scaled(128, 16, -35), scaled(144, 13, -51), scaled(157, 7, -68)}, Reference: u(164, 16) * 16, Week: u(180, 10), System: u(190, 3)}
		case 11:
			msg.Earth = &NavICEarth{Reference: u(36, 16) * 16, Polar: [2]float64{scaled(52, 21, -20), scaled(88, 21, -20)},
				PolarRate: [2]float64{scaled(73, 15, -21), scaled(109, 15, -21)}, UT1: scaled(124, 31, -24), UT1Rate: scaled(155, 19, -25),
				Alpha: [4]float64{scaled(174, 8, -30), scaled(182, 8, -27), scaled(190, 8, -24), scaled(198, 8, -24)},
				Beta:  [4]float64{scaled(206, 8, 11), scaled(214, 8, 14), scaled(222, 8, 16), scaled(230, 8, 16)}}
		case 14:
			msg.Differential = &NavICDifferential{PRN: u(37, 6), Af0: scaled(43, 13, -35), Af1: scaled(56, 8, -51), UDRA: s(64, 5),
				Alpha: scaled(69, 14, -34), Beta: scaled(83, 14, -34), Gamma: angle(97, 15, -32), I: angle(112, 12, -32),
				Omega: angle(124, 12, -32), A: scaled(136, 12, -9), UDRARate: s(148, 5), IODEC: u(153, 8), Tod: u(171, 16) * 16}
		case 18:
			t := &NavICText{ID: u(36, 4), Count: u(40, 8), Block: u(48, 8)}
			copy(t.Octets[:], b[7:32])
			msg.Text = t
		}
	}
	return m, nil
}
