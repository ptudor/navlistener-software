package ingest

import (
	"encoding/binary"
	"time"

	"github.com/ptudor/gnss"
)

const SBFSatVisibilityBlock = 4012

type SkySatellite struct {
	System gnss.GNSSID
	Number int
}

type SBFDirection struct {
	Azimuth, Elevation float64
}

// SBFSky holds one validated block. Only a measured pseudorange proves tracking.
// SatVisibility alone also lists predicted satellites with no received signal.
type SBFSky struct {
	Epoch    time.Duration
	Measured bool // a known primary pseudorange, independent of display strength
	// A non-nil empty map is a complete snapshot with no displayable tracking.
	Strength  map[SkySatellite]int
	Direction map[SkySatellite]SBFDirection
}

type skyStatus uint8

const (
	skyMalformed skyStatus = iota
	skyUnsupported
	skyInvalidEpoch
	skyScrambled
	skyValid
)

func (f *RawFrame) SBFSky() (SBFSky, bool) {
	sky, status := f.parseSky()
	return sky, status == skyValid
}

func (f *RawFrame) parseSky() (SBFSky, skyStatus) {
	rev, ok := f.SBFRevision()
	b := f.Bytes
	if !ok || rev > 1 {
		return SBFSky{}, skyUnsupported
	}
	if len(b) < 8 {
		return SBFSky{}, skyMalformed
	}
	le := binary.LittleEndian
	week, tow := le.Uint16(b[4:]), le.Uint32(b)
	if week == 65535 || tow >= 604800000 {
		return SBFSky{}, skyInvalidEpoch
	}
	sky := SBFSky{Epoch: time.Duration(week)*7*24*time.Hour + time.Duration(tow)*time.Millisecond}
	switch f.MsgType {
	case SBFSatVisibilityBlock:
		n, size := int(b[6]), int(b[7])
		// The mosaic-G5's revision 1 extends SatInfo from 8 to 12 bytes.
		// SVID, azimuth and elevation retain their revision 0 offsets.
		minSize := 8
		if rev == 1 {
			minSize = 12
		}
		if (n > 0 && size < minSize) || 8+n*size > len(b) || len(b)-8-n*size >= 4 {
			return SBFSky{}, skyMalformed
		}
		sky.Direction = make(map[SkySatellite]SBFDirection, n)
		for i := range n {
			s := b[8+i*size:]
			g, sv, known := sbfSatellite(s[0])
			az, el := le.Uint16(s[2:]), int16(le.Uint16(s[4:]))
			if known && az < 36000 && el >= -9000 && el <= 9000 {
				sky.Direction[SkySatellite{g, sv}] = SBFDirection{float64(az) / 100, float64(el) / 100}
			}
		}
	case SBFMeasEpochBlock:
		if len(b) < 12 || (b[6] != 0 && b[7] < 20) || (b[6] == 0 && len(b) != 12) {
			return SBFSky{}, skyMalformed
		}
		if b[9]&128 != 0 {
			return SBFSky{}, skyScrambled
		}
		primary, secondary := int(b[7]), int(b[8])
		sky.Strength = make(map[SkySatellite]int, int(b[6]))
		pos := 12
		for range int(b[6]) {
			if pos+primary > len(b) {
				return SBFSky{}, skyMalformed
			}
			p := b[pos : pos+primary]
			pos += primary
			n := int(p[19])
			if n > 0 && (secondary < 12 || pos+n*secondary > len(b)) {
				return SBFSky{}, skyMalformed
			}
			g, sv, known := sbfSatellite(p[2])
			code := p[3]&15 != 0 || le.Uint32(p[4:]) != 0
			sky.Measured = sky.Measured || (known && code)
			key := SkySatellite{g, sv}
			// Match the receiver display: strongest usable signal on the main
			// antenna, rounded to dB-Hz. GPS P(Y) has no 10 dB offset.
			add := func(tag, raw byte) {
				if !known || !code || tag>>5 != 0 || raw == 255 {
					return
				}
				quarter := int(raw)
				if sig := tag & 31; sig != 1 && sig != 2 {
					quarter += 40
				}
				if quarter >= 4 {
					sky.Strength[key] = max(sky.Strength[key], (quarter+2)/4)
				}
			}
			add(p[1], p[15])
			for range n {
				q := b[pos:]
				pos += secondary
				if q[3]&7 != 4 || le.Uint16(q[6:]) != 0 {
					add(q[0], q[2])
				}
			}
		}
		if len(b)-pos >= 4 { // only word padding may follow the last group
			return SBFSky{}, skyMalformed
		}
	default:
		return SBFSky{}, skyUnsupported
	}
	return sky, skyValid
}
