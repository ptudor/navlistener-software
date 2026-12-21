package frame

import (
	"encoding/binary"
	"errors"
	"math/bits"
)

// QZSSL6 describes one corrected L6D or L6E word group (IS-QZSS-L6-008
// §§3.2.1 and 4.1, IS-QZSS-MDC-003 §4.2.1). The alert belongs to the
// augmentation service. It says nothing about the satellite's ranging signals.
type QZSSL6 struct {
	Channel      string            `json:"channel"`
	PRN          int               `json:"prn"`
	SV           int               `json:"sv"`
	TypeID       byte              `json:"type_id"`
	Vendor       byte              `json:"vendor"`
	Service      string            `json:"service"`
	FacilityBits byte              `json:"facility_bits"`
	ClassBits    byte              `json:"class_bits"`
	Start        bool              `json:"start"`
	Alert        bool              `json:"alert"`
	SSR          *CompactSSRHeader `json:"compact_ssr,omitempty"`
}

// CompactSSRHeader is the first 4073 header at a subframe boundary. Epoch
// is seconds of week for ST1 and seconds of hour for the other supported
// subtypes. A mask can span pages. Only complete masks are exposed.
type CompactSSRHeader struct {
	Subtype  int              `json:"subtype"`
	Epoch    int              `json:"epoch_s"`
	Interval int              `json:"interval_s"`
	Multiple bool             `json:"multiple"`
	Issue    int              `json:"iod_ssr"`
	Masks    []CompactSSRMask `json:"masks,omitempty"`
}

// CompactSSRMask preserves the transmitted MSB-first SV and signal masks.
// Cells contains one mask per selected satellite in satellite order. Each
// bit uses the original signal position, even for a sparse signal mask.
type CompactSSRMask struct {
	System     int      `json:"system"`
	Satellites uint64   `json:"satellites"`
	Signals    uint16   `json:"signals"`
	Cells      []uint16 `json:"cells"`
}

var ErrL6Parity = errors.New("frame: QZSS L6 Reed-Solomon check failed")
var ErrL6PRN = errors.New("frame: invalid QZSS L6 PRN")

// The receiver has already corrected symbols. Verify the shortened RS
// (255,223) code independently, without trying to repair the page. Convert
// transmitted dual-basis symbols to polynomial basis once, then evaluate
// at all 32 roots in §4.1.3, equations 4.1.3-9 and 4.1.3-10. The nine
// omitted leading zeros do not affect any syndrome.
var l6Tables = func() (t struct {
	symbol [256]byte
	root   [32][256]byte
}) {
	var power [255]byte
	power[0] = 1
	for i := 1; i < len(power); i++ {
		x := uint16(power[i-1]) << 1
		if x&256 != 0 {
			x ^= 0x187
		}
		power[i] = byte(x)
	}
	for i := range t.symbol {
		for bit, exp := range [...]int{125, 88, 226, 163, 46, 184, 67, 242} {
			if i&(128>>bit) != 0 {
				t.symbol[i] ^= power[exp]
			}
		}
	}
	for j := range t.root {
		for i, a := range power {
			t.root[j][a] = power[(i+11*(112+j))%255]
		}
	}
	return t
}()

// DecodeQZSSL6 takes the 63 MSB-first NAVBits words of SBF 4270 or 4271.
// The low sixteen bits of the last word are padding. A caller must match
// both the transmitting satellite and the channel to the receiver header.
func DecodeQZSSL6(words []uint32) (*QZSSL6, error) {
	if len(words) < 63 {
		return nil, ErrShortFrame
	}
	if len(words) != 63 {
		return nil, ErrWrongMsgType
	}
	if words[0] != 0x1acffc1d {
		return nil, ErrBadPreamble
	}
	var b [252]byte
	for i, w := range words {
		binary.BigEndian.PutUint32(b[4*i:], w)
	}
	var code [246]byte
	for i, v := range b[4:250] {
		code[i] = l6Tables.symbol[v]
	}
	for i := range l6Tables.root {
		multiply := &l6Tables.root[i]
		var check byte
		for _, v := range code {
			check = multiply[check] ^ v
		}
		if check != 0 {
			return nil, ErrL6Parity
		}
	}
	m := &QZSSL6{PRN: int(b[4]), TypeID: b[5], Vendor: b[5] >> 5, FacilityBits: b[5] >> 3 & 3, ClassBits: b[5] >> 1 & 3, Start: b[5]&1 != 0, Alert: b[6]&128 != 0}
	switch {
	case m.PRN >= 193 && m.PRN <= 202:
		m.Channel, m.SV = "L6D", m.PRN-192
	case m.PRN >= 203 && m.PRN <= 212:
		m.Channel, m.SV = "L6E", m.PRN-202
	default:
		return nil, ErrL6PRN
	}
	switch m.Vendor {
	case 5:
		m.Service = "CLAS"
	case 2:
		m.Service = "MADOCA-PPP"
	case 3:
		m.Service = "QZNMA"
	default:
		m.Service = "unknown"
	}
	// Continuation pages have no message boundary here. MADOCA ionosphere
	// pages and other services have their own data formats.
	if m.Start && !m.Alert && ((m.Vendor == 5 && m.Channel == "L6D") || (m.Vendor == 2 && m.ClassBits&2 == 0)) {
		m.SSR = firstCompactSSR(b[:218])
	}
	return m, nil
}

// IS-QZSS-L6-008 §4.1.2.2. Start at bit 50, immediately after Alert.
// An unknown, unavailable or incomplete payload leaves the checked outer
// message intact. Never read the parity symbols as augmentation data.
func firstCompactSSR(data []byte) *CompactSSRHeader {
	r := NewBitReader(data)
	pos := 49
	take := func(n int) uint64 {
		v, err := r.Bits(pos, n)
		if err != nil {
			pos = r.Len() + 1
			return 0
		}
		pos += n
		return v
	}
	if take(12) != 4073 {
		return nil
	}
	h := &CompactSSRHeader{Subtype: int(take(4))}
	switch h.Subtype {
	case 1:
		h.Epoch = int(take(20))
		if h.Epoch >= 604800 {
			return nil
		}
	case 2, 3, 4, 5, 6, 7, 8, 9, 11, 12:
		h.Epoch = int(take(12))
		if h.Epoch >= 3600 {
			return nil
		}
	default:
		return nil
	}
	h.Interval = [...]int{1, 2, 5, 10, 15, 30, 60, 120, 240, 300, 600, 900, 1800, 3600, 7200, 10800}[take(4)]
	h.Multiple = take(1) != 0
	h.Issue = int(take(4))
	if pos > r.Len() {
		return nil
	}
	if h.Subtype != 1 {
		return h
	}
	n := int(take(4))
	var masks []CompactSSRMask
	var seen uint16
	for i := 0; i < n; i++ {
		m := CompactSSRMask{System: int(take(4)), Satellites: take(40), Signals: uint16(take(16))}
		explicit := take(1) != 0
		if pos > r.Len() || seen&(1<<m.System) != 0 {
			return h
		}
		seen |= 1 << m.System
		nsat := bits.OnesCount64(m.Satellites)
		if explicit && nsat*bits.OnesCount16(m.Signals) > r.Len()-pos {
			return h
		}
		m.Cells = make([]uint16, nsat)
		for k := range m.Cells {
			if !explicit {
				m.Cells[k] = m.Signals
				continue
			}
			for bit := uint16(0x8000); bit != 0; bit >>= 1 {
				if m.Signals&bit != 0 && take(1) != 0 {
					m.Cells[k] |= bit
				}
			}
		}
		masks = append(masks, m)
	}
	h.Masks = masks
	return h
}
