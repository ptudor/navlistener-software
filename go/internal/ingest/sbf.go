package ingest

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/ptudor/navlistener/internal/wire"
)

// Septentrio SBF framing (docs/CONSTELLATIONS.md §2.2). A block is: sync "$@",
// CRC-16 (LE), ID (LE; low 13 bits = block number, high 3 = revision), Length (LE;
// total block length incl the 8-byte header, a multiple of 4), then the body. The
// CRC-16-CCITT covers ID+Length+body. SBF delivers already-de-interleaved ICD nav
// bits, so the collector emits the raw block body tagged with its block number.
// A dial capture and an sbf push session (wire.SBFFormat) give the same frame: the
// block number and body with the original header, kept for the historian and exact
// reconstruction. One block is decoded as well: ReceiverStatus, whose front-end gains
// feed the station RF state (sbf_receiver_status.go). A valid MeasEpoch also
// supplies the station's last measurement time. All original blocks are retained.
const (
	// SBFMeasEpochBlock contains a receiver's code and carrier measurements.
	SBFMeasEpochBlock = 4027
	sbfSync1          = '$'
	sbfSync2          = '@'
	// sbfScanBuf is the bufio buffer scanSBF peeks whole blocks out of. The real
	// overrun invariant is: the largest Peek extent is the largest
	// multiple-of-4 uint16 Length (65532) minus the 2 already-consumed sync bytes
	// = 65530 <= sbfScanBuf, so Peek(total) always fits. The guard in scanSBF is
	// therefore unreachable while Length is a uint16 — it exists to pin the
	// invariant against a future edit (shrinking this buffer, widening the length
	// field): a Peek past the buffer returns bufio.ErrBufferFull, which the
	// connector treats as a stream error — a permanent reconnect loop replaying
	// the same block. (The previous guard compared the uint16 length against
	// 1<<16, which was always false and enforced nothing.)
	sbfScanBuf = 1 << 16
)

func scanSBF(r io.Reader, source string, now func() time.Time, emit func(*RawFrame), onErr func(kind string)) error {
	br := bufio.NewReaderSize(r, sbfScanBuf)
	for {
		if err := syncTo(br, sbfSync1, sbfSync2); err != nil {
			return err
		}
		// peek the header+body without consuming it. On a length or CRC
		// failure, nothing here is Discarded, so the next syncTo call resumes
		// scanning byte-by-byte from right after the sync pattern instead of
		// skipping the whole claimed (possibly bogus) extent (up to ~64 KiB),
		// which may contain a real, complete block.
		hdr, err := br.Peek(6) // CRC(2), ID(2), Length(2), all LE
		if err != nil {
			return err
		}
		crc := binary.LittleEndian.Uint16(hdr[0:])
		id := binary.LittleEndian.Uint16(hdr[2:])
		length := int(binary.LittleEndian.Uint16(hdr[4:]))
		// Length counts the whole block (2 sync + 6 header + body) and is a
		// multiple of 4. Body length is length − 8. total is the Peek extent:
		// header(6) + body(length-8); the 2 sync bytes are already consumed.
		total := length - 2
		if length < 8 || length%4 != 0 || total > sbfScanBuf {
			onErr("sbf_length")
			continue
		}
		peeked, err := br.Peek(total)
		if err != nil {
			return err
		}
		body := peeked[6:total]
		// CRC-16-CCITT over ID + Length + body.
		if crc16ccitt(peeked[2:6], body) != crc {
			onErr("sbf_crc")
			continue
		}
		// Copy out before Discard invalidates br's buffer view (peeked aliases it).
		body = append([]byte(nil), body...)
		header := append([]byte{sbfSync1, sbfSync2}, peeked[:6]...)
		if _, err := br.Discard(total); err != nil {
			return err
		}
		f := &RawFrame{
			Recv:      now(),
			Source:    source,
			MsgType:   int(id & 0x1FFF), // block number; revision remains in SBFHeader
			SBFHeader: header,
			Bytes:     body,
		}
		// A ReceiverStatus that passed its CRC but does not decode is still captured.
		if attachSBFTelemetry(f) {
			onErr("sbf_receiver_status")
		}
		emit(f)
	}
}

// HasSBFCodeMeasurement reports whether a validated MeasEpoch contains a satellite
// pseudorange. Every secondary range is relative to its group's primary range.
// Walk all groups before accepting any evidence, including extended sub-blocks.
func (f *RawFrame) HasSBFCodeMeasurement() bool {
	body := f.Bytes
	if f.MsgType != SBFMeasEpochBlock || len(f.SBFHeader) != 8 || len(body) < 12 {
		return false
	}
	groups, primarySize, secondarySize := int(body[6]), int(body[7]), int(body[8])
	if groups == 0 || primarySize < 20 || body[9]&0x80 != 0 { // empty or scrambled epoch
		return false
	}
	remaining := body[12:]
	var measured bool
	for range groups {
		if len(remaining) < primarySize {
			return false
		}
		primary := remaining[:primarySize]
		secondaries := int(primary[19])
		if secondaries > 0 && secondarySize < 12 {
			return false
		}
		size := primarySize + secondaries*secondarySize
		if size > len(remaining) {
			return false
		}
		// SBF-REF satellite number ranges used by the observer's sbf_svid.
		svid := primary[2]
		knownSV := (svid >= 1 && svid <= 61) || (svid >= 63 && svid <= 68) ||
			(svid >= 71 && svid <= 106) || (svid >= 120 && svid <= 245)
		// Both CodeMSB and CodeLSB are zero when the code is unavailable.
		if knownSV && (primary[3]&0x0f != 0 || binary.LittleEndian.Uint32(primary[4:8]) != 0) {
			measured = true
		}
		remaining = remaining[size:]
	}
	return measured && len(remaining) < 4 // the wire length includes word padding
}

// crc16ccitt is the CRC-16-CCITT (poly 0x1021, init 0, unreflected) Septentrio
// uses (SBF-REF, cite-only per reference/REFERENCES.md §3c), computed over the
// given byte groups in order. validated against an independently-authored
// implementation of the same named algorithm (CPython's binascii.crc_hqx — see
// TestCRC16CCITTGoldenVectors), so a wrong polynomial/init/shift here cannot pass
// the suite. That it is Septentrio's on-wire CRC is confirmed on hardware by the
// observer firmware, whose reader computes the same CRC and accepted every block
// a mosaic-G5 P3 sent it in an eight-hour run (esp32/docs/SBF-RECEIVER.md). A
// byte-for-byte captured block is still wanted as a vector here; the fixtures in
// this package are built or packed, not captured, and inventing one is prohibited.
func crc16ccitt(groups ...[]byte) uint16 {
	var crc uint16
	for _, g := range groups {
		for _, b := range g {
			crc ^= uint16(b) << 8
			for i := 0; i < 8; i++ {
				if crc&0x8000 != 0 {
					crc = (crc << 1) ^ 0x1021
				} else {
					crc <<= 1
				}
			}
		}
	}
	return crc
}

// splitSBFBlock checks one whole SBF block, as an sbf push record carries it
// (wire.SBFFormat): the "$@" sync, a Length equal to the block's size and a multiple of
// four, and the CRC over ID, Length and body. It returns the block number and copies of
// the eight-byte header and the body, the same RawFrame shape scanSBF gives a dial
// capture, so both persist and rebuild alike.
func splitSBFBlock(block []byte) (number int, header, body []byte, err error) {
	if len(block) < 8 || len(block) > wire.MaxSBFBlock || block[0] != sbfSync1 || block[1] != sbfSync2 {
		return 0, nil, nil, fmt.Errorf("not an SBF block")
	}
	id := binary.LittleEndian.Uint16(block[4:6])
	length := int(binary.LittleEndian.Uint16(block[6:8]))
	if length != len(block) || length%4 != 0 {
		return 0, nil, nil, fmt.Errorf("SBF block length %d does not match its %d bytes", length, len(block))
	}
	if crc16ccitt(block[4:8], block[8:]) != binary.LittleEndian.Uint16(block[2:4]) {
		return 0, nil, nil, fmt.Errorf("SBF block CRC mismatch")
	}
	return int(id & 0x1fff), append([]byte(nil), block[:8]...), append([]byte(nil), block[8:]...), nil
}

// SBFRevision reports the recorded revision. Legacy body-only captures remain
// explicitly unknown; zero is a real revision and must not stand in for missing.
func (f *RawFrame) SBFRevision() (uint8, bool) {
	if len(f.SBFHeader) != 8 {
		return 0, false
	}
	return uint8(binary.LittleEndian.Uint16(f.SBFHeader[4:6]) >> 13), true
}

// RestoreSBF reconstructs a captured block without dispatching a live decoder.
// Header nil is the legacy body-only representation: readable, revision unknown,
// and no original wire header/CRC can be promised. New headers are validated
// against both the stored block number and body before reconstruction.
func RestoreSBF(block int, body, header []byte) (*RawFrame, error) {
	f := &RawFrame{MsgType: block, Bytes: append([]byte(nil), body...), SBFHeader: append([]byte(nil), header...)}
	if len(header) == 0 {
		return f, nil
	}
	if len(header) != 8 || header[0] != sbfSync1 || header[1] != sbfSync2 {
		return nil, fmt.Errorf("invalid SBF capture header")
	}
	id := binary.LittleEndian.Uint16(header[4:6])
	size := int(binary.LittleEndian.Uint16(header[6:8]))
	if int(id&0x1fff) != block || size != len(body)+8 || size%4 != 0 ||
		binary.LittleEndian.Uint16(header[2:4]) != crc16ccitt(header[4:8], body) {
		return nil, fmt.Errorf("SBF capture metadata/CRC mismatch")
	}
	return f, nil
}

// SBFWire returns the exact original block when its header was retained. Legacy
// captures return an error instead of inventing revision zero or an original CRC.
func (f *RawFrame) SBFWire() ([]byte, error) {
	if len(f.SBFHeader) == 0 {
		return nil, fmt.Errorf("legacy SBF capture: revision/header unknown")
	}
	if _, err := RestoreSBF(f.MsgType, f.Bytes, f.SBFHeader); err != nil {
		return nil, err
	}
	return append(append([]byte(nil), f.SBFHeader...), f.Bytes...), nil
}
