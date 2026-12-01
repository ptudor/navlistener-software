package ingest

import (
	"encoding/binary"

	"github.com/ptudor/gnss"
)

// SBFNavigationPage identifies one navigation page which passed the receiver's
// broadcast parity or CRC check, inside a separately CRC-checked SBF block.
type SBFNavigationPage struct {
	System gnss.GNSSID
	SvID   int // PRN or GLONASS slot within System
	Signal int
	// A combined Galileo I/NAV page uses an E1-B and an E5b sub-page.
	// SBF attributes the complete page to E1-B. Both bands must be publishable.
	MixedINAV bool
	// FreqID is a GLONASS string's FDMA channel as a u-blox receiver numbers it
	// (k + 7); SBF's FreqNr is k + 8 (§4.1.9). Zero for every other system.
	FreqID int
}

// The P3 Res3 output, per mosaic-G5 firmware reference 1.0.1 §§4.1.10, 4.2.2.
// Index by SBF Source and require its specific block and NAVBits array length.
// Each signal is the u-blox identifier (X20 HPG 2.10, table 4) of the component
// that carries the message, the one a u-blox receiver reports with the same
// broadcast, so both receivers share one satellite row. GPS L2C rides L2 CM
// (sigId 4, as a ZED-F9P reports it). Capabilities and publication grants
// compare these in the canonical signal space, where that signal is 0:3.
var sbfNavSources = [...]struct {
	block, words int
	system       gnss.GNSSID
	signal       int
}{
	0:  {4017, 10, gnss.GPS, 0},    // GPSRawCA
	3:  {4018, 10, gnss.GPS, 4},    // GPSRawL2C, L2 CM
	4:  {4019, 10, gnss.GPS, 6},    // GPSRawL5
	6:  {4066, 10, gnss.QZSS, 0},   // QZSRawL1CA, L1 C/A
	7:  {4067, 10, gnss.QZSS, 4},   // QZSRawL2C
	8:  {4026, 3, gnss.GLONASS, 0}, // GLORawCA, L1
	11: {4026, 3, gnss.GLONASS, 2}, // GLORawCA, L2
	14: {4219, 18, gnss.BeiDou, 8}, // BDSRawB2a
	17: {4023, 8, gnss.Galileo, 0}, // GALRawINAV, E1
	20: {4022, 8, gnss.Galileo, 3}, // GALRawFNAV, E5a
	21: {4023, 8, gnss.Galileo, 5}, // GALRawINAV, E5b
	24: {4020, 8, gnss.SBAS, 0},    // GEORawL1
	26: {4068, 10, gnss.QZSS, 8},   // QZSRawL5
	28: {4047, 10, gnss.BeiDou, 0}, // BDSRaw, B1I
	29: {4047, 10, gnss.BeiDou, 2}, // BDSRaw, B2I
	30: {4047, 10, gnss.BeiDou, 4}, // BDSRaw, B3I
	38: {4066, 10, gnss.QZSS, 12},  // QZSRawL1CA, L1 C/B
}

// sbfSatellite follows the SVID table (§4.1.9). A reserved ID, an L-band
// beam or a GLONASS satellite with unknown slot provides no identified satellite.
func sbfSatellite(svid byte) (gnss.GNSSID, int, bool) {
	switch {
	case svid >= 1 && svid <= 37:
		return gnss.GPS, int(svid), true
	case svid >= 38 && svid <= 61:
		return gnss.GLONASS, int(svid) - 37, true
	case svid >= 63 && svid <= 68:
		return gnss.GLONASS, int(svid) - 38, true
	case svid >= 71 && svid <= 106:
		return gnss.Galileo, int(svid) - 70, true
	case svid >= 120 && svid <= 140:
		return gnss.SBAS, int(svid), true
	case svid >= 141 && svid <= 180:
		return gnss.BeiDou, int(svid) - 140, true
	case svid >= 181 && svid <= 190:
		return gnss.QZSS, int(svid) - 180, true
	case svid >= 191 && svid <= 197:
		return gnss.NavIC, int(svid) - 190, true
	case svid >= 198 && svid <= 215:
		return gnss.SBAS, int(svid) - 57, true
	case svid >= 216 && svid <= 222:
		return gnss.NavIC, int(svid) - 208, true
	case svid >= 223 && svid <= 245:
		return gnss.BeiDou, int(svid) - 182, true
	default:
		return 0, 0, false
	}
}

// SBFNavigation reads the page header. Raw captures, including failed pages,
// remain intact. No satellite orbit, health or time is inferred from this header.
func (f *RawFrame) SBFNavigation() (SBFNavigationPage, bool) {
	revision, framed := f.SBFRevision()
	body := f.Bytes
	if !framed || revision != 0 || len(body) < 12 || body[7] != 1 {
		return SBFNavigationPage{}, false
	}
	source := body[9]
	switch f.MsgType {
	case 4017, 4018, 4019, 4020, 4022, 4023, 4026, 4067, 4068:
		source &= 0x1f // signal in bits 0–4, flags in the upper bits
	}
	if int(source) >= len(sbfNavSources) {
		return SBFNavigationPage{}, false
	}
	spec := sbfNavSources[source]
	if spec.words == 0 || f.MsgType != spec.block || len(body) != 12+4*spec.words {
		return SBFNavigationPage{}, false
	}
	system, sv, known := sbfSatellite(body[6])
	if !known || system != spec.system {
		return SBFNavigationPage{}, false
	}
	mixed := f.MsgType == 4023 && body[9]&0x20 != 0
	if mixed && source != 17 { // the combined page must identify E1 as its source
		return SBFNavigationPage{}, false
	}
	page := SBFNavigationPage{System: system, SvID: sv, Signal: spec.signal, MixedINAV: mixed}
	if f.MsgType == 4026 {
		page.FreqID = int(body[10]) - 1
	}
	return page, true
}

// SBFNavigationWords returns a verified navigation page's bits as the words the
// collector's decoder for that message takes, which is the layout a u-blox
// receiver delivers the same broadcast in, so one decoder serves both receiver
// families. ok is false for a block that is not a verified navigation page and
// for SBAS, which has no conversion here.
//
// NAVBits is a run of little-endian U4s with the first received bit in the top
// bit of the first (§4.2.2). The conversions, each checked against u-blox frames
// of the same broadcasts (TestSBFNavigationWordsMatchUblox):
//
//   - GPS and QZSS L1 C/A: ten words of 24 source data bits over six parity
//     bits XORed with the previous word's D30, which is the normalised form
//     frame.DecodeGPSLNAV verifies. Only the two reserved top bits are cleared.
//   - GPS and QZSS L2C and L5: the 300-bit CNAV message in ten words, unchanged.
//   - GLONASS: the 85-bit string in three words; a zero fourth word completes
//     the block frame.DecodeGLONASSString reads.
//   - Galileo F/NAV: the 244-bit page in eight words, unchanged.
//   - Galileo I/NAV: 114 bits of the even part, its six tail bits removed, then
//     the 120-bit odd part. The decoder takes each part at the start of its own
//     128 bits.
//   - BeiDou B1I, B2I and B3I: 300 contiguous de-interleaved bits, regrouped
//     into ten 30-bit words.
//   - BeiDou B2a: 576 LDPC-coded symbols. The code is systematic, so the first
//     288 are the B-CNAV2 message and its CRC, which frame.DecodeBeiDouBCNAV2
//     checks again.
func (f *RawFrame) SBFNavigationWords() ([]uint32, bool) {
	if _, ok := f.SBFNavigation(); !ok {
		return nil, false
	}
	bits := f.Bytes[12:] // SBFNavigation checked the block's NAVBits length
	read := func(n int) []uint32 {
		words := make([]uint32, n)
		for i := range words {
			words[i] = binary.LittleEndian.Uint32(bits[4*i:])
		}
		return words
	}
	switch f.MsgType {
	case 4017, 4066: // GPSRawCA, QZSRawL1CA
		words := read(10)
		for i := range words {
			words[i] &= 0x3FFFFFFF
		}
		return words, true
	case 4018, 4019, 4067, 4068: // GPSRawL2C, GPSRawL5, QZSRawL2C, QZSRawL5
		return read(10), true
	case 4026: // GLORawCA
		return append(read(3), 0), true
	case 4022: // GALRawFNAV
		return read(8), true
	case 4023: // GALRawINAV
		in, words := read(8), make([]uint32, 8)
		copyBits := func(from, to, n int) {
			for i := 0; i < n; i++ {
				if in[(from+i)/32]>>(31-(from+i)%32)&1 != 0 {
					words[(to+i)/32] |= 1 << (31 - (to+i)%32)
				}
			}
		}
		copyBits(0, 0, 114)
		copyBits(114, 128, 120)
		return words, true
	case 4047: // BDSRaw
		in, words := read(10), make([]uint32, 10)
		for i := 0; i < 300; i++ {
			if in[i/32]>>(31-i%32)&1 != 0 {
				words[i/30] |= 1 << (29 - i%30)
			}
		}
		return words, true
	case 4219: // BDSRawB2a
		return read(9), true
	}
	return nil, false
}
