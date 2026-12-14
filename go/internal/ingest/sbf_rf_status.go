package ingest

import (
	"encoding/binary"
	"errors"
)

const SBFRFStatusBlock = 4092

// SBFRFStatus preserves both independent authenticity tests. An empty list is
// a valid observation even when the receiver questions signal authenticity.
type SBFRFStatus struct {
	Flags         byte        `json:"flags"`
	SignalSuspect bool        `json:"signal_suspect"`
	MessageFailed bool        `json:"message_failed"`
	Bands         []SBFRFBand `json:"bands"`
}

type SBFRFBand struct {
	CenterHz     uint32 `json:"center_hz"`
	BandwidthKHz uint16 `json:"bandwidth_khz"`
	Antenna      byte   `json:"antenna"`
	Mode         byte   `json:"mode"` // 1 manual, 2 canceled, 8 unmitigated
	PowerDBM     *int8  `json:"power_dbm"`
}

// DecodeSBFRFStatus takes a revision zero body after the SBF header. See
// mosaic-G5 firmware reference v1.0.1, RFStatus and RFBand, p. 298.
func DecodeSBFRFStatus(body []byte) (*SBFRFStatus, error) {
	if len(body) < 12 {
		return nil, errors.New("short RFStatus")
	}
	n, stride, flags := int(body[6]), int(body[7]), body[8]
	if n > 0 && stride < 8 || 12+n*stride > len(body) || len(body)-12-n*stride > 3 {
		return nil, errors.New("invalid RFStatus band layout")
	}
	s := &SBFRFStatus{Flags: flags, SignalSuspect: flags&1 != 0, MessageFailed: flags&2 != 0, Bands: make([]SBFRFBand, n)}
	for i := range s.Bands {
		b := body[12+i*stride:]
		a := &s.Bands[i]
		a.CenterHz = binary.LittleEndian.Uint32(b)
		a.BandwidthKHz = binary.LittleEndian.Uint16(b[4:])
		a.Antenna = b[6] >> 6
		a.Mode = b[6] & 15
		if p := int8(b[7]); p != 0 && a.Mode != 1 {
			a.PowerDBM = &p
		}
	}
	return s, nil
}
