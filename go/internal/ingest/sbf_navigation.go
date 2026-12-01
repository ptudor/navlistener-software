package ingest

import "github.com/ptudor/gnss"

// SBFNavigationPage identifies one navigation page which passed the receiver's
// broadcast parity or CRC check, inside a separately CRC-checked SBF block.
type SBFNavigationPage struct {
	System gnss.GNSSID
	Signal int
	// A combined Galileo I/NAV page uses an E1-B and an E5b sub-page.
	// SBF attributes the complete page to E1-B. Both bands must be publishable.
	MixedINAV bool
}

// The P3 Res3 output, per mosaic-G5 firmware reference 1.0.1 §§4.1.10, 4.2.2.
// Index by SBF Source and require its specific block and NAVBits array length.
// Signal IDs on the API use the canonical u-blox numbering (X20 HPG 2.10, table 4).
var sbfNavSources = [...]struct {
	block, words int
	system       gnss.GNSSID
	signal       int
}{
	0:  {4017, 10, gnss.GPS, 0},    // GPSRawCA
	3:  {4018, 10, gnss.GPS, 3},    // GPSRawL2C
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

// sbfSatelliteSystem follows the SVID table (§4.1.9). A reserved ID, an L-band
// beam or a GLONASS satellite with unknown slot provides no identified satellite.
func sbfSatelliteSystem(svid byte) (gnss.GNSSID, bool) {
	switch {
	case svid >= 1 && svid <= 37:
		return gnss.GPS, true
	case svid >= 38 && svid <= 61, svid >= 63 && svid <= 68:
		return gnss.GLONASS, true
	case svid >= 71 && svid <= 106:
		return gnss.Galileo, true
	case svid >= 120 && svid <= 140, svid >= 198 && svid <= 215:
		return gnss.SBAS, true
	case svid >= 141 && svid <= 180, svid >= 223 && svid <= 245:
		return gnss.BeiDou, true
	case svid >= 181 && svid <= 190:
		return gnss.QZSS, true
	case svid >= 191 && svid <= 197, svid >= 216 && svid <= 222:
		return gnss.NavIC, true
	default:
		return 0, false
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
	system, known := sbfSatelliteSystem(body[6])
	if !known || system != spec.system {
		return SBFNavigationPage{}, false
	}
	mixed := f.MsgType == 4023 && body[9]&0x20 != 0
	if mixed && source != 17 { // the combined page must identify E1 as its source
		return SBFNavigationPage{}, false
	}
	return SBFNavigationPage{System: system, Signal: spec.signal, MixedINAV: mixed}, true
}
