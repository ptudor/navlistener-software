package frame

import (
	"encoding/binary"
	"errors"

	"github.com/ptudor/gnss"
)

// QZSS L1S decoding (IS-QZSS-L1S-009 §4.1; IS-QZSS-DCR-017 §4.1 and
// IS-QZSS-DCX-004 §4 for disaster reports). L1S carries one 250-bit message a second in the SBAS
// block format: an 8-bit preamble (0x53, 0x9A, 0xC6 in turn), a 6-bit message
// type, a 212-bit data field and a CRC-24Q. A u-blox receiver delivers it as
// one 8-word SFRBX on sigId 1, packed MSB-first, with six zero bits after it,
// under the satellite number it gives the same satellite's L1 C/A signal.
//
// Two services share the stream. The Sub-meter Level Augmentation Service
// (SLAS) is differential corrections from monitoring stations in Japan:
// message types 47 to 51, with type 0 marking a satellite in test mode. The
// disaster and crisis reports are types 43 (the Japan Meteorological Agency's
// reports) and 44 (DCX messages). ReportBody and DCXMessage read their
// service-specific data fields. The original 212 data bits remain available.
//
// Checked on 40 minutes of a ZED-X20P's output, 2,384 messages from one
// satellite: all pass the CRC with a valid preamble. The thirteen monitoring
// stations of type 47 are the coordinates of the ICD's Table 4.1.2-4, and each
// issue number of type 49 is the IODE of the LNAV ephemeris the same receiver
// decoded from that satellite (312 comparisons).

// L1S message types (IS-QZSS-L1S Table 4.1.2-1).
const (
	L1STypeTest       = 0
	L1STypeDCReport   = 43
	L1STypeDCX        = 44
	L1STypeStations   = 47
	L1STypeMask       = 48
	L1STypeIssue      = 49
	L1STypeCorrection = 50
	L1STypeHealth     = 51
	L1STypeNull       = 63
)

const (
	// SLASMaxSatellites is how many satellites a PRN mask may select (§4.1.2.7).
	SLASMaxSatellites = 23
	// SLASMaxCorrections is how many pseudorange corrections one type 50 holds.
	SLASMaxCorrections = 14
	// SLASNoStation is the monitoring station code of an empty slot (§4.1.2.6).
	SLASNoStation = 63

	l1sMessageBits = 250
	l1sDataStart   = 14
	l1sDataBits    = 212
)

// ErrL1SMessage is returned for a message that passes its CRC and breaks a
// rule of its own type, such as a mask naming more satellites than it may.
var ErrL1SMessage = errors.New("frame: malformed L1S message")

// SLASSatellite names a satellite of a PRN mask or health message by
// constellation and the receiver's satellite number: a GPS, Galileo or BeiDou
// PRN, a GLONASS slot, or a QZSS PRN less 192.
type SLASSatellite struct {
	GNSS gnss.GNSSID
	SV   int
}

// SLASStation is one monitoring station of a type 47 message.
type SLASStation struct {
	Code      int
	Latitude  float64 // degrees north
	Longitude float64 // degrees east
	Height    float64 // metres above the ellipsoid
}

// SLASMask is a type 48 message: the satellites the service augments, in the
// order every type 49 and 50 with the same IODP refers to them.
type SLASMask struct {
	IODP       int
	Satellites []SLASSatellite
}

// SLASIssue is a type 49 message. Selected holds one bit per mask satellite,
// set when the satellite can be augmented, and IOD the issue numbers of the
// set bits in order: each is the IODE of the ephemeris the corrections apply to
// (§4.1.2.8). Count is the number of set bits.
type SLASIssue struct {
	IODI     int
	IODP     int
	Selected [SLASMaxSatellites]bool
	Count    int
	IOD      [SLASMaxSatellites]int
}

// SLASCorrection is a type 50 message: one monitoring station's pseudorange
// corrections for the mask satellites whose Selected bit is set, in order.
// DoNotUse marks a correction sent as -81.92 m, which excludes the satellite
// for 30 seconds (§4.1.2.9).
type SLASCorrection struct {
	IODP             int
	IODI             int
	Station          int
	StationUnhealthy bool
	Selected         [SLASMaxSatellites]bool
	Count            int
	PRC              [SLASMaxCorrections]float64 // metres
	DoNotUse         [SLASMaxCorrections]bool
}

// QZSSDCReport is the header of a type 43 disaster and crisis report
// (IS-QZSS-DCR §4.1.2.3). The time of issue is UTC and has no year.
type QZSSDCReport struct {
	Classification int // Rc
	Category       int // Dc
	Month          int
	Day            int
	Hour           int
	Minute         int
	InfoType       int // It
	Version        int // Vn
}

// ClassificationName names the report classification (IS-QZSS-DCR Table
// 4.1.2-3), or "reserved" for a value the ICD does not assign.
func (r QZSSDCReport) ClassificationName() string {
	switch r.Classification {
	case 1:
		return "maximum_priority"
	case 2:
		return "priority"
	case 3:
		return "regular"
	case 7:
		return "training_test"
	}
	return "reserved"
}

// CategoryName names the disaster category (IS-QZSS-DCR Table 4.1.2-2), or
// "unused" for a code the ICD does not assign.
func (r QZSSDCReport) CategoryName() string {
	switch r.Category {
	case 1:
		return "earthquake_early_warning"
	case 2:
		return "hypocenter"
	case 3:
		return "seismic_intensity"
	case 4:
		return "nankai_trough_earthquake"
	case 5:
		return "tsunami"
	case 6:
		return "northwest_pacific_tsunami"
	case 8:
		return "volcano"
	case 9:
		return "ash_fall"
	case 10:
		return "weather"
	case 11:
		return "flood"
	case 12:
		return "typhoon"
	case 14:
		return "marine"
	}
	return "unused"
}

// InfoTypeName names the information type every category defines alike.
func (r QZSSDCReport) InfoTypeName() string {
	switch r.InfoType {
	case 0:
		return "issue"
	case 1:
		return "correction"
	case 2:
		return "cancellation"
	}
	return "reserved"
}

// QZSSL1S is one decoded L1S message. Type says which of the fields below it
// is set; a type this decoder does not interpret has only Type and Data.
type QZSSL1S struct {
	Type int
	// Data is the 212-bit data field as broadcast, MSB first, with four zero
	// bits after it.
	Data [27]byte

	Stations   []SLASStation   // type 47
	Mask       *SLASMask       // type 48
	Issue      *SLASIssue      // type 49
	Correction *SLASCorrection // type 50
	Unhealthy  []SLASSatellite // type 51: the satellites flagged unhealthy
	Report     *QZSSDCReport   // type 43
}

// DCReportContent returns the part of a type 43 data field that identifies
// the report: everything but its last six bits, which the ICD reserves and
// which change between transmissions of one report.
func (m *QZSSL1S) DCReportContent() [27]byte {
	content := m.Data
	// Data bits 206 to 211 are the reserved bits: the low two of byte 25 and
	// the high four of byte 26, whose low four are already zero.
	content[25] &^= 0x03
	content[26] = 0
	return content
}

// ReportContent is the deduplication key within one report type. For DCX
// the SD mask may change independently of the alert (IS-QZSS-DCX §5.5).
func (m *QZSSL1S) ReportContent() [27]byte {
	content := m.DCReportContent()
	if m.Type == L1STypeDCX {
		content[0] = 0
		content[1] &= 0x3f
	}
	return content
}

// slasMaskLayout is the order of the 197 mask numbers after the first 16 of
// the message (IS-QZSS-L1S Table 4.1.2-6): a block for each constellation,
// with the satellite number of its first bit.
var slasMaskLayout = [...]struct {
	gnss  gnss.GNSSID
	count int
}{{gnss.GPS, 64}, {gnss.QZSS, 9}, {gnss.GLONASS, 36}, {gnss.Galileo, 36}, {gnss.BeiDou, 36}}

// slasSatellites lists the satellites whose bit is set in a 181-bit mask or
// health field starting at bit start.
func slasSatellites(r *BitReader, start int) []SLASSatellite {
	var out []SLASSatellite
	bit := start
	for _, block := range slasMaskLayout {
		for sv := 1; sv <= block.count; sv++ {
			if v, _ := r.Bits(bit, 1); v != 0 {
				out = append(out, SLASSatellite{GNSS: block.gnss, SV: sv})
			}
			bit++
		}
	}
	return out
}

// DecodeQZSSL1S decodes one L1S message from its eight words. A message that
// fails its CRC-24Q returns ErrBadCRC and one whose preamble is not one of the
// three patterns ErrBadPreamble: neither is partly decoded.
func DecodeQZSSL1S(words []uint32) (*QZSSL1S, error) {
	if len(words) < 8 {
		return nil, ErrShortFrame
	}
	buf := make([]byte, 32)
	for i := 0; i < 8; i++ {
		binary.BigEndian.PutUint32(buf[i*4:], words[i])
	}
	if !CheckCRC24QBits(buf, 0, l1sMessageBits) {
		return nil, ErrBadCRC
	}
	r := NewBitReaderN(buf, l1sMessageBits)
	u := func(p, n int) int { v, _ := r.Bits(p, n); return int(v) }
	s := func(p, n int) int { v, _ := r.Signed(p, n); return int(v) }

	preamble := uint64(u(0, 8))
	if preamble != sbasPreambles[0] && preamble != sbasPreambles[1] && preamble != sbasPreambles[2] {
		return nil, ErrBadPreamble
	}
	m := &QZSSL1S{Type: u(8, 6)}
	for i := 0; i < l1sDataBits; i++ {
		if v, _ := r.Bits(l1sDataStart+i, 1); v != 0 {
			m.Data[i/8] |= 0x80 >> (i % 8)
		}
	}

	switch m.Type {
	case L1STypeDCReport:
		// Rc(3) Dc(4) At: month(4) day(5) hour(5) minute(6), It(2), the
		// category's fields, then Vn(6) and six reserved bits before the CRC.
		m.Report = &QZSSDCReport{
			Classification: u(14, 3), Category: u(17, 4),
			Month: u(21, 4), Day: u(25, 5), Hour: u(30, 5), Minute: u(35, 6),
			InfoType: u(41, 2), Version: u(214, 6),
		}
	case L1STypeStations:
		// Five slots of code(6) latitude(15) longitude(15) height(6). Latitude
		// is signed in 0.005°; longitude is signed in 0.005° from 115° east;
		// height is in 50 m steps from -100 m (Table 4.1.2-3).
		for i := 0; i < 5; i++ {
			p := l1sDataStart + 42*i
			code := u(p, 6)
			if code == SLASNoStation {
				continue
			}
			m.Stations = append(m.Stations, SLASStation{
				Code:      code,
				Latitude:  float64(s(p+6, 15)) / 200,
				Longitude: 115 + float64(s(p+21, 15))/200,
				Height:    float64(u(p+36, 6))*50 - 100,
			})
		}
	case L1STypeMask:
		mask := &SLASMask{IODP: u(14, 2), Satellites: slasSatellites(r, 16)}
		if len(mask.Satellites) > SLASMaxSatellites {
			return nil, ErrL1SMessage
		}
		m.Mask = mask
	case L1STypeIssue:
		issue := &SLASIssue{IODI: u(14, 2), IODP: u(223, 2)}
		for i := range issue.Selected {
			if u(16+i, 1) != 0 {
				issue.Selected[i] = true
				issue.Count++
			}
		}
		// The issue numbers belong to the set bits, in order (§4.1.2.8 (3)).
		// The capture cannot tell that from one number per mask position: every
		// satellite of its masks was selected.
		for i := 0; i < issue.Count; i++ {
			issue.IOD[i] = u(39+8*i, 8)
		}
		m.Issue = issue
	case L1STypeCorrection:
		c := &SLASCorrection{IODP: u(14, 2), IODI: u(16, 2), Station: u(18, 6), StationUnhealthy: u(24, 1) != 0}
		for i := range c.Selected {
			if u(25+i, 1) != 0 {
				c.Selected[i] = true
				c.Count++
			}
		}
		if c.Count > SLASMaxCorrections {
			return nil, ErrL1SMessage
		}
		for i := 0; i < c.Count; i++ {
			raw := s(48+12*i, 12)
			c.PRC[i], c.DoNotUse[i] = float64(raw)/25, raw == -2048 // 0.04 m; -81.92 m
		}
		m.Correction = c
	case L1STypeHealth:
		m.Unhealthy = slasSatellites(r, 16)
	}
	return m, nil
}

// slasStationNames are the monitoring stations of IS-QZSS-L1S Table 4.1.2-4.
// The codes between and after them are spare.
var slasStationNames = map[int]string{
	0: "Sapporo", 1: "Sendai", 3: "Hitachiota", 5: "Komatsu", 6: "Kobe", 7: "Hiroshima", 8: "Fukuoka",
	9: "Tanegashima", 10: "Amami", 11: "Itoman", 12: "Miyako", 13: "Ishigaki", 14: "Chichijima",
}

// SLASStationName names a monitoring station code, or returns "" for a spare
// one. A station's location is the one it broadcasts in type 47, which takes
// precedence over the table's (§4.1.2.6 (2)).
func SLASStationName(code int) string { return slasStationNames[code] }
