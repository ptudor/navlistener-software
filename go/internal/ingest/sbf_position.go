package ingest

import (
	"encoding/binary"
	"errors"
	"math"
)

const SBFPVTGeodeticBlock = 4007

// decodeSBFPosition reads a CRC-checked PVTGeodetic body. Keep the original
// block for replay. PVTGeodetic supplies neither UTC validity nor speed accuracy.
func decodeSBFPosition(body []byte, revision uint8) (*ReceiverSolution, error) {
	if len(body) < 80 || revision >= 1 && len(body) < 88 {
		return nil, errors.New("short PVTGeodetic block")
	}
	le := binary.LittleEndian
	p := &SolutionPVT{TOWMS: le.Uint32(body), PosFlags: PosFlagInvalidLLH}
	solution := &ReceiverSolution{PVT: p}
	// Without an epoch identifier this capture cannot advance solution state.
	if p.TOWMS >= solutionWeekMS || le.Uint16(body[4:]) == math.MaxUint16 {
		return nil, nil
	}
	if body[66] != 255 {
		p.NumSV = body[66]
	}
	if revision >= 1 {
		// Keep the receiver's conservative 2DRMS / two-sigma bounds in mm.
		if h := le.Uint16(body[82:]); h != math.MaxUint16 {
			p.HAccMM = uint32(h) * 10
		}
		if v := le.Uint16(body[84:]); v != math.MaxUint16 {
			p.VAccMM = uint32(v) * 10
		}
	}
	mode := body[6] & 15
	// Configured/fixed-location solutions and non-WGS84 datums are unsuitable.
	if body[7] != 0 || body[65] != 0 {
		return solution, nil
	}
	switch mode {
	case 1, 10:
	case 2, 6:
		p.FixFlags = FixFlagDifferential
	case 4, 7:
		p.FixFlags = FixFlagDifferential | FixFlagCarrierFixed
	case 5, 8:
		p.FixFlags = FixFlagDifferential | FixFlagCarrierFloat
	default:
		return solution, nil
	}
	lat := math.Float64frombits(le.Uint64(body[8:]))
	lon := math.Float64frombits(le.Uint64(body[16:]))
	height := math.Float64frombits(le.Uint64(body[24:]))
	if !(math.Abs(lat) <= math.Pi/2 && math.Abs(lon) <= math.Pi && math.Abs(height*1000) <= math.MaxInt32) {
		return solution, nil
	}
	p.LatE7 = int32(math.Round(lat * (180e7 / math.Pi)))
	p.LonE7 = int32(math.Round(lon * (180e7 / math.Pi)))
	p.HeightMM = int32(math.Round(height * 1000))
	p.PosFlags, p.FixType = 0, 3
	if body[6]&0x80 != 0 {
		p.FixType = 2
	}
	p.FixFlags |= FixFlagOK
	for i, dest := range []*int32{&p.VelNMMS, &p.VelEMMS, &p.VelDMMS} {
		v := float64(math.Float32frombits(le.Uint32(body[36+i*4:]))) * 1000
		if math.Abs(v) <= math.MaxInt32 {
			if i == 2 {
				v = -v
			}
			*dest = int32(math.Round(v))
		}
	}
	return solution, nil
}
