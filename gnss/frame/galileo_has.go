package frame

import (
	"errors"

	"github.com/ptudor/gnss"
)

// Galileo High Accuracy Service message decoding (GAL-HAS-SIS-ICD 1.0 §4–§6).
//
// A HAS message of k pages of 53 octets is encoded column by column with a
// systematic Reed-Solomon code RS(255,32,224) over GF(256): each column of k
// octets, zero-filled to 32, becomes 255 octets, and row n of the result is the
// encoded page with page ID n (§6.3). The satellites share the rows between
// them, and any k different rows recover the message (§6.4), which
// RecoverHASMessage does by solving the k×k system those rows form.
//
// The message itself is Message Type 1, satellite corrections: a 32-bit header
// and up to six blocks whose lengths depend on the satellite and signal masks
// (§5). ParseHASMessage reads it. The generator matrix, both worked examples of
// Annexes C and D and pages captured off the air are the tests.

// The field is GF(2^8) with primitive polynomial x^8+x^4+x^3+x^2+1 (Eq. 7).
const hasFieldPolynomial = 0x11D

var (
	// ErrHASPages is returned when a set of encoded pages cannot recover a
	// message: the wrong number of pages, a repeated or impossible page ID.
	ErrHASPages = errors.New("frame: Galileo HAS pages do not form a decodable set")
	// ErrHASMaskUnknown is returned for a message that depends on a mask the
	// caller did not supply. The message is intact; it can be parsed once the
	// mask with its Mask ID has been received.
	ErrHASMaskUnknown = errors.New("frame: Galileo HAS message needs a mask that was not supplied")
	// ErrHASMessage is returned for a recovered message whose content is not a
	// well-formed Message Type 1: a field outside its range, a block that runs
	// past the end, or closing bits that are not the padding the ICD defines.
	ErrHASMessage = errors.New("frame: Galileo HAS message is malformed")
)

type hasCode struct {
	exp [510]byte // exp[i] = α^i, doubled so a product needs no reduction
	log [256]byte
	// generator is the systematic generator matrix G of Eq. 15: row r is the
	// encoded page with ID r+1, column c the message page c+1.
	generator [HASMaxPageID][HASMaxPages]byte
}

var hasRS = newHASCode()

func newHASCode() *hasCode {
	c := &hasCode{}
	x := 1
	for i := 0; i < 255; i++ {
		c.exp[i], c.exp[i+255] = byte(x), byte(x)
		c.log[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= hasFieldPolynomial
		}
	}
	// g(x) = ∏ (x − α^i) for i = 1..223 (Eq. 8), lowest coefficient first.
	const parity = HASMaxPageID - HASMaxPages
	g := make([]byte, 1, parity+1)
	g[0] = 1
	for i := 1; i <= parity; i++ {
		root := c.exp[i]
		next := make([]byte, len(g)+1)
		for j, coefficient := range g {
			next[j+1] ^= coefficient
			next[j] ^= c.mul(coefficient, root)
		}
		g = next
	}
	// Column c of G is the code vector of the information vector with a one in
	// position c. Information comes first and in order, so the code vector is
	// that unit vector followed by the remainder of x^(254−c) divided by g(x),
	// highest coefficient first (Eq. 11 and Eq. 12).
	for col := 0; col < HASMaxPages; col++ {
		c.generator[col][col] = 1
		var remainder [parity]byte
		for j := 0; j < HASMaxPages; j++ {
			feedback := remainder[parity-1]
			if j == col {
				feedback ^= 1
			}
			for k := parity - 1; k > 0; k-- {
				remainder[k] = remainder[k-1] ^ c.mul(feedback, g[k])
			}
			remainder[0] = c.mul(feedback, g[0])
		}
		for row := HASMaxPages; row < HASMaxPageID; row++ {
			c.generator[row][col] = remainder[HASMaxPageID-1-row]
		}
	}
	return c
}

func (c *hasCode) mul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return c.exp[int(c.log[a])+int(c.log[b])]
}

func (c *hasCode) inverse(a byte) byte { return c.exp[255-int(c.log[a])] }

// HASEncodedPage is one received row of an encoded message.
type HASEncodedPage struct {
	PageID int
	Octets [HASPageOctets]byte
}

// hasPageIDValid reports whether a page ID can belong to a message of size
// pages. Rows size+1..32 are the zero fill of the information vector: they are
// all zero, are never transmitted (§6.3) and carry nothing to solve with.
func hasPageIDValid(size, pageID int) bool {
	return pageID >= 1 && pageID <= HASMaxPageID && (pageID <= size || pageID > HASMaxPages)
}

// RecoverHASMessage recovers a message of size pages from exactly size encoded
// pages with different page IDs, returning its size×53 octets (§6.4). The
// caller supplies only pages that passed the C/NAV checksum and share one
// message ID and size; the code corrects erasures, not errors, so a page from
// another message yields a wrong result that ParseHASMessage's checks or a
// later EncodeHASPage comparison must catch.
func RecoverHASMessage(size int, pages []HASEncodedPage) ([]byte, error) {
	if size < 1 || size > HASMaxPages || len(pages) != size {
		return nil, ErrHASPages
	}
	const width = HASMaxPages + HASPageOctets
	// Each row is [ G[pid−1][0..size) | the page's octets ]; reducing the left
	// part to the identity leaves the message pages on the right (Eq. 17).
	rows := make([][width]byte, size)
	var seen [HASMaxPageID + 1]bool
	for i, page := range pages {
		if !hasPageIDValid(size, page.PageID) || seen[page.PageID] {
			return nil, ErrHASPages
		}
		seen[page.PageID] = true
		copy(rows[i][:size], hasRS.generator[page.PageID-1][:size])
		copy(rows[i][HASMaxPages:], page.Octets[:])
	}
	for col := 0; col < size; col++ {
		pivot := col
		for pivot < size && rows[pivot][col] == 0 {
			pivot++
		}
		if pivot == size {
			// Any size valid rows are independent (the code is maximum distance
			// separable), so this is unreachable for IDs hasPageIDValid admits.
			return nil, ErrHASPages
		}
		rows[col], rows[pivot] = rows[pivot], rows[col]
		if scale := hasRS.inverse(rows[col][col]); scale != 1 {
			for k := range rows[col] {
				rows[col][k] = hasRS.mul(rows[col][k], scale)
			}
		}
		for r := 0; r < size; r++ {
			factor := rows[r][col]
			if r == col || factor == 0 {
				continue
			}
			for k := range rows[r] {
				rows[r][k] ^= hasRS.mul(factor, rows[col][k])
			}
		}
	}
	message := make([]byte, 0, size*HASPageOctets)
	for i := range rows {
		message = append(message, rows[i][HASMaxPages:]...)
	}
	return message, nil
}

// EncodeHASPage returns the encoded page with the given ID for a message of
// whole pages: the row a satellite would transmit. A receiver uses it to check
// that a further page of a message it has already recovered agrees with it.
func EncodeHASPage(message []byte, pageID int) ([HASPageOctets]byte, error) {
	var page [HASPageOctets]byte
	size := len(message) / HASPageOctets
	if size < 1 || size > HASMaxPages || len(message) != size*HASPageOctets || !hasPageIDValid(size, pageID) {
		return page, ErrHASPages
	}
	row := hasRS.generator[pageID-1]
	for i := 0; i < size; i++ {
		if row[i] == 0 {
			continue
		}
		for j := range page {
			page[j] ^= hasRS.mul(row[i], message[i*HASPageOctets+j])
		}
	}
	return page, nil
}

// HASSystemMask is the mask of one constellation: the satellites the message
// set corrects and the signals it gives biases for (§5.2.1).
type HASSystemMask struct {
	GNSS       gnss.GNSSID
	Satellites []int // corrected SVIDs or PRNs, ascending, 1..40
	Signals    []int // signal indexes of Table 20, ascending, 0..15
	// Cells says, for each satellite in turn, which of Signals carry a bias.
	// Nil when the mask sends no cell mask: every signal then applies to every
	// satellite.
	Cells [][]bool
	// NavMessage is the index of the navigation message the orbit and clock
	// corrections refer to (Table 21): 0 is I/NAV for Galileo, LNAV for GPS.
	NavMessage int
}

// biased reports whether satellite number sat of the mask has a bias for
// signal number sig of the mask.
func (m *HASSystemMask) biased(sat, sig int) bool {
	return m.Cells == nil || m.Cells[sat][sig]
}

// HASMask is a message set's mask, named by the Mask ID of the header.
type HASMask struct {
	Systems []HASSystemMask
}

// SatelliteCount is the number of corrected satellites over all constellations.
func (m *HASMask) SatelliteCount() int {
	n := 0
	for i := range m.Systems {
		n += len(m.Systems[i].Satellites)
	}
	return n
}

// HASOrbitCorrection is one satellite's correction to its broadcast orbit, in
// metres along the radial, in-track and cross-track axes (§7.2).
type HASOrbitCorrection struct {
	GNSS gnss.GNSSID
	SV   int
	// IODRef names the broadcast data set corrected: IODnav for Galileo, IODE
	// for GPS.
	IODRef                      int
	Radial, InTrack, CrossTrack float64
	// Available is false when any component was sent as "data not available";
	// the three corrections are then zero.
	Available bool
}

// HASClockState says whether a clock correction carries a value.
type HASClockState uint8

const (
	HASClockOK HASClockState = iota
	HASClockNotAvailable
	// HASClockDoNotUse is the service telling its users not to use the satellite.
	HASClockDoNotUse
)

// HASClockCorrection is one satellite's correction to its broadcast clock,
// in metres with the constellation's multiplier applied (§7.3).
type HASClockCorrection struct {
	GNSS       gnss.GNSSID
	SV         int
	Correction float64
	State      HASClockState
}

// HASCodeBias is one signal's code bias in metres (§7.4). Signal is an index
// of Table 20.
type HASCodeBias struct {
	GNSS      gnss.GNSSID
	SV        int
	Signal    int
	Bias      float64
	Available bool
}

// HASPhaseBias is one signal's phase bias in cycles and its discontinuity
// counter (§7.5).
type HASPhaseBias struct {
	GNSS          gnss.GNSSID
	SV            int
	Signal        int
	Bias          float64
	Available     bool
	Discontinuity int
}

// HASHeader is the 32-bit header every Message Type 1 starts with (Table 12).
type HASHeader struct {
	// TOH is the message's reference time, in seconds into the Galileo System
	// Time hour, 0..3599.
	TOH                                                      int
	Mask, Orbit, ClockFull, ClockSubset, CodeBias, PhaseBias bool
	ReservedFlags                                            int // four bits kept for later blocks
	// MaskID names the mask the content refers to, and IODSetID the set of
	// reference issues of data given with the orbit corrections.
	MaskID, IODSetID int
}

// HASMessage is a decoded Message Type 1. A block is nil or empty when the
// header does not flag it. Each validity is the number of seconds its block
// holds from the reference time, or zero for the reserved index.
type HASMessage struct {
	HASHeader
	// MaskBlock is the mask this message defines, nil when it relies on one
	// sent earlier.
	MaskBlock *HASMask

	OrbitValidity int
	Orbits        []HASOrbitCorrection

	ClockValidity int
	Clocks        []HASClockCorrection

	SubsetClockValidity int
	SubsetClocks        []HASClockCorrection

	CodeBiasValidity int
	CodeBiases       []HASCodeBias

	PhaseBiasValidity int
	PhaseBiases       []HASPhaseBias
}

// hasValiditySeconds is the Validity Interval Index table (Table 23); index 15
// is reserved.
var hasValiditySeconds = [16]int{5, 10, 15, 20, 30, 60, 90, 120, 180, 240, 300, 600, 900, 1800, 3600, 0}

// hasCursor reads consecutive fields. The first failed read latches.
type hasCursor struct {
	r    *BitReader
	pos  int
	fail bool
}

func (c *hasCursor) bits(n int) int {
	v, err := c.r.Bits(c.pos, n)
	if err != nil {
		c.fail = true
		return 0
	}
	c.pos += n
	return int(v)
}

func (c *hasCursor) signed(n int) int {
	v, err := c.r.Signed(c.pos, n)
	if err != nil {
		c.fail = true
		return 0
	}
	c.pos += n
	return int(v)
}

// ParseHASHeader reads the header of a recovered message, which names the mask
// the rest of the message needs.
func ParseHASHeader(message []byte) (HASHeader, error) {
	c := &hasCursor{r: NewBitReader(message)}
	h := parseHASHeader(c)
	if c.fail || h.TOH > 3599 {
		return HASHeader{}, ErrHASMessage
	}
	return h, nil
}

func parseHASHeader(c *hasCursor) HASHeader {
	return HASHeader{
		TOH:           c.bits(12),
		Mask:          c.bits(1) == 1,
		Orbit:         c.bits(1) == 1,
		ClockFull:     c.bits(1) == 1,
		ClockSubset:   c.bits(1) == 1,
		CodeBias:      c.bits(1) == 1,
		PhaseBias:     c.bits(1) == 1,
		ReservedFlags: c.bits(4),
		MaskID:        c.bits(5),
		IODSetID:      c.bits(5),
	}
}

// ParseHASMessage reads a recovered Message Type 1. known is the mask already
// received under the message's Mask ID, or nil; a message that defines its own
// mask ignores it, and one that needs a mask it was not given returns
// ErrHASMaskUnknown.
//
// With no reserved flag set, every bit after the last block must be the
// alternating padding the ICD fills a message with (§4). A message recovered
// from pages of two different messages, or read against a mask its Mask ID has
// since been given to another definition, ends somewhere else and fails here.
func ParseHASMessage(message []byte, known *HASMask) (*HASMessage, error) {
	if len(message) == 0 || len(message)%HASPageOctets != 0 || len(message) > HASMaxPages*HASPageOctets {
		return nil, ErrHASMessage
	}
	c := &hasCursor{r: NewBitReader(message)}
	m := &HASMessage{HASHeader: parseHASHeader(c)}
	if c.fail || m.TOH > 3599 {
		return nil, ErrHASMessage
	}
	mask := known
	if m.Mask {
		block, ok := parseHASMask(c)
		if !ok {
			return nil, ErrHASMessage
		}
		m.MaskBlock, mask = block, block
	}
	if mask == nil && (m.Orbit || m.ClockFull || m.ClockSubset || m.CodeBias || m.PhaseBias) {
		return nil, ErrHASMaskUnknown
	}
	if m.Orbit {
		m.OrbitValidity = hasValiditySeconds[c.bits(4)]
		m.Orbits = make([]HASOrbitCorrection, 0, mask.SatelliteCount())
		for i := range mask.Systems {
			system := &mask.Systems[i]
			iodBits := 10 // Galileo IODnav; GPS IODE is 8 bits (Table 26)
			if system.GNSS == gnss.GPS {
				iodBits = 8
			}
			for _, sv := range system.Satellites {
				o := HASOrbitCorrection{GNSS: system.GNSS, SV: sv, IODRef: c.bits(iodBits)}
				radial, inTrack, crossTrack := c.signed(13), c.signed(12), c.signed(12)
				if radial != -4096 && inTrack != -2048 && crossTrack != -2048 {
					o.Available = true
					o.Radial, o.InTrack, o.CrossTrack = float64(radial)*0.0025, float64(inTrack)*0.008, float64(crossTrack)*0.008
				}
				m.Orbits = append(m.Orbits, o)
			}
		}
	}
	if m.ClockFull {
		m.ClockValidity = hasValiditySeconds[c.bits(4)]
		multipliers := make([]int, len(mask.Systems))
		for i := range multipliers {
			multipliers[i] = c.bits(2) + 1
		}
		m.Clocks = make([]HASClockCorrection, 0, mask.SatelliteCount())
		for i := range mask.Systems {
			for _, sv := range mask.Systems[i].Satellites {
				m.Clocks = append(m.Clocks, hasClock(mask.Systems[i].GNSS, sv, c.signed(13), multipliers[i]))
			}
		}
	}
	if m.ClockSubset {
		m.SubsetClockValidity = hasValiditySeconds[c.bits(4)]
		systems := c.bits(4)
		for n := 0; n < systems && !c.fail; n++ {
			id, multiplier := gnss.GNSSID(c.bits(4)), c.bits(2)+1
			var system *HASSystemMask
			for i := range mask.Systems {
				if mask.Systems[i].GNSS == id {
					system = &mask.Systems[i]
				}
			}
			if system == nil {
				// The subset's length is the satellite count of a constellation
				// the mask does not hold, so the rest cannot be located.
				return nil, ErrHASMessage
			}
			selected := make([]int, 0, len(system.Satellites))
			for _, sv := range system.Satellites {
				if c.bits(1) == 1 {
					selected = append(selected, sv)
				}
			}
			for _, sv := range selected {
				m.SubsetClocks = append(m.SubsetClocks, hasClock(id, sv, c.signed(13), multiplier))
			}
		}
	}
	if m.CodeBias {
		m.CodeBiasValidity = hasValiditySeconds[c.bits(4)]
		for i := range mask.Systems {
			system := &mask.Systems[i]
			for sat, sv := range system.Satellites {
				for sig, signal := range system.Signals {
					if !system.biased(sat, sig) {
						continue
					}
					raw := c.signed(11)
					m.CodeBiases = append(m.CodeBiases, HASCodeBias{GNSS: system.GNSS, SV: sv, Signal: signal,
						Bias: hasBias(raw, 0.02), Available: raw != -1024})
				}
			}
		}
	}
	if m.PhaseBias {
		m.PhaseBiasValidity = hasValiditySeconds[c.bits(4)]
		for i := range mask.Systems {
			system := &mask.Systems[i]
			for sat, sv := range system.Satellites {
				for sig, signal := range system.Signals {
					if !system.biased(sat, sig) {
						continue
					}
					raw := c.signed(11)
					m.PhaseBiases = append(m.PhaseBiases, HASPhaseBias{GNSS: system.GNSS, SV: sv, Signal: signal,
						Bias: hasBias(raw, 0.01), Available: raw != -1024, Discontinuity: c.bits(2)})
				}
			}
		}
	}
	if c.fail {
		return nil, ErrHASMessage
	}
	if m.ReservedFlags == 0 {
		// Nothing a later issue of the ICD could have appended is present, so
		// the remainder is padding: "010101…" (§4).
		for i := c.pos; i < c.r.Len(); i++ {
			if bit, _ := c.r.Bits(i, 1); int(bit) != (i-c.pos)&1 {
				return nil, ErrHASMessage
			}
		}
	}
	return m, nil
}

// parseHASMask reads the Mask block (Table 15). Only GPS and Galileo have a
// defined layout: a reserved constellation's reference issue of data has no
// known length, so a mask naming one cannot be used to read any later block.
func parseHASMask(c *hasCursor) (*HASMask, bool) {
	systems := c.bits(4)
	if c.fail || systems == 0 {
		return nil, false
	}
	mask := &HASMask{Systems: make([]HASSystemMask, 0, systems)}
	for n := 0; n < systems; n++ {
		system := HASSystemMask{GNSS: gnss.GNSSID(c.bits(4))}
		if system.GNSS != gnss.GPS && system.GNSS != gnss.Galileo {
			return nil, false
		}
		for _, earlier := range mask.Systems {
			if earlier.GNSS == system.GNSS {
				return nil, false
			}
		}
		for index := 0; index < 40; index++ {
			if c.bits(1) == 1 {
				system.Satellites = append(system.Satellites, index+1)
			}
		}
		for index := 0; index < 16; index++ {
			if c.bits(1) == 1 {
				system.Signals = append(system.Signals, index)
			}
		}
		if c.bits(1) == 1 {
			system.Cells = make([][]bool, len(system.Satellites))
			for sat := range system.Cells {
				system.Cells[sat] = make([]bool, len(system.Signals))
				for sig := range system.Cells[sat] {
					system.Cells[sat][sig] = c.bits(1) == 1
				}
			}
		}
		system.NavMessage = c.bits(3)
		mask.Systems = append(mask.Systems, system)
	}
	c.bits(6) // reserved
	return mask, !c.fail
}

func hasClock(id gnss.GNSSID, sv, raw, multiplier int) HASClockCorrection {
	clock := HASClockCorrection{GNSS: id, SV: sv}
	switch raw {
	case -4096:
		clock.State = HASClockNotAvailable
	case 4095:
		clock.State = HASClockDoNotUse
	default:
		clock.Correction = float64(raw*multiplier) * 0.0025
	}
	return clock
}

func hasBias(raw int, scale float64) float64 {
	if raw == -1024 {
		return 0
	}
	return float64(raw) * scale
}

var hasGalileoSignals = [16]string{"E1-B", "E1-C", "E1-B+C", "E5a-I", "E5a-Q", "E5a-I+Q", "E5b-I", "E5b-Q", "E5b-I+Q",
	"E5-I", "E5-Q", "E5-I+Q", "E6-B", "E6-C", "E6-B+C", ""}

var hasGPSSignals = [16]string{"L1 C/A", "", "", "L1C(D)", "L1C(P)", "L1C(D+P)", "L2 CM", "L2 CL", "L2 CM+CL",
	"L2 P", "", "L5 I", "L5 Q", "L5 I+Q", "", ""}

// HASSignalName names a signal index of a mask (Table 20), or returns "" for a
// reserved index or a constellation HAS does not define.
func HASSignalName(id gnss.GNSSID, index int) string {
	if index < 0 || index > 15 {
		return ""
	}
	switch id {
	case gnss.Galileo:
		return hasGalileoSignals[index]
	case gnss.GPS:
		return hasGPSSignals[index]
	default:
		return ""
	}
}
