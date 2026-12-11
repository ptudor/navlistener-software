package frame

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"testing"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/kepler"
)

// FuzzBitReader asserts the reader never panics or reads out of bounds for any
// input bytes and any offset/length — the untrusted-input contract
// (docs/INTEGRITY.md §9). Reads that fall outside the frame must return
// ErrOutOfRange, not crash.
func FuzzBitReader(f *testing.F) {
	f.Add([]byte{0xA5, 0x5A}, 3, 10)
	f.Add([]byte{}, 0, 8)
	f.Add([]byte{0xFF}, -1, 100)
	f.Fuzz(func(t *testing.T, data []byte, start, n int) {
		r := NewBitReader(data)
		if v, err := r.Bits(start, n); err == nil {
			// A successful read must not exceed the requested width.
			if n < 64 && v >= (1<<uint(n)) {
				t.Fatalf("Bits(%d,%d) = %#x exceeds width", start, n, v)
			}
		}
		_, _ = r.Signed(start, n)
		_, _ = r.SignMag(start, n)
		_, _ = r.Concat(start, n, start, n)

		// A bounded reader must never allow a read past its limit.
		rn := NewBitReaderN(data, n)
		if rn.Len() > len(data)*8 {
			t.Fatalf("NewBitReaderN len %d exceeds data", rn.Len())
		}
	})
}

// FuzzCRC24Q asserts the checksum never panics on arbitrary input.
func FuzzCRC24Q(f *testing.F) {
	f.Add([]byte("123456789"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if got := CRC24Q(data); got > 0xFFFFFF {
			t.Fatalf("CRC-24Q result %#x exceeds 24 bits", got)
		}
		_ = CheckCRC24Q(data)
	})
}

// FuzzGPSLNAV asserts the LNAV subframe decoder never panics on arbitrary word
// content — malformed frames must return an error (parity/short), never crash. Ten
// independent words, so words 5–10 (subframe 3's fields, word 10's fit/AODO) and
// the per-word chained parity are exercised on their own, not through aliases of
// words 1–4.
func FuzzGPSLNAV(f *testing.F) {
	f.Add(uint32(0x22c00000), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7, w8, w9}
		if sf, err := DecodeGPSLNAV(words); err == nil && sf == nil {
			t.Fatal("nil subframe without error")
		}
	})
}

// FuzzLNAVAlmanac fuzzes the payload of a parity-valid subframe 4/5 page, which
// random words almost never reach: a page decodes, or fails only for a toa past
// the ICD range, and an almanac that Ephemeris accepts for GPS or QZSS
// propagates to a finite position or an error, never NaN.
func FuzzLNAVAlmanac(f *testing.F) {
	// G05 almanac page: data ID 1, SV ID 5, e, toa 74, δi, Ω̇, √A, Ω0, ω, M0.
	f.Add(uint8(5), uint32(0x452F4D), uint32(0x4A1192), uint32(0xFD4E00), uint32(0xA10E5B),
		uint32(0xE12A78), uint32(0x3254C4), uint32(0x0F4240), uint32(0))
	// QZS almanac page: data ID 3, SV ID 2.
	f.Add(uint8(4), uint32(0xC27C29), uint32(0x47D0A1), uint32(0xFF6000), uint32(0xCAE980),
		uint32(0x1A2B3C), uint32(0xE00000), uint32(0x000100), uint32(0))
	f.Fuzz(func(t *testing.T, sf uint8, w3, w4, w5, w6, w7, w8, w9, w10 uint32) {
		words := make([]uint32, 10)
		words[0] = 0x8B << 22
		words[1] = (1000<<7 | uint32(4+sf%2)<<2) << 6
		for i, w := range []uint32{w3, w4, w5, w6, w7, w8, w9, w10} {
			words[i+2] = (w & 0xFFFFFF) << 6
		}
		StampGPSLNAVParity(words)
		page, err := DecodeGPSLNAV(words)
		if err != nil {
			if !errors.Is(err, errBadEpoch) {
				t.Fatalf("parity-valid page rejected: %v", err)
			}
			return
		}
		if page.Almanac == nil {
			return
		}
		for _, id := range []gnss.GNSSID{gnss.GPS, gnss.QZSS} {
			eph, err := page.Almanac.Ephemeris(id)
			if err != nil {
				continue
			}
			if p, err := kepler.Propagate(eph, page.Almanac.Toa+3600); err == nil &&
				(math.IsNaN(p.X) || math.IsNaN(p.Y) || math.IsNaN(p.Z)) {
				t.Fatalf("NaN position from %+v", eph)
			}
		}
	})
}

// FuzzGalileoAlmanac fuzzes the content of two CRC-valid I/NAV almanac words
// of consecutive types: they decode, or fail only for a t0a past the week, and
// a joined almanac propagates to a finite position or an error, never NaN.
func FuzzGalileoAlmanac(f *testing.F) {
	f.Add(uint8(0), []byte("\x1c\x52\x5e\x4b\x0f\x00\x2e\xe0\x00\x10\x00\x00\x00\x0f\xa0\x00"), []byte("\x20\x50\x00\x00\x00\x00\x18\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, kind uint8, a, b []byte) {
		wt := 7 + int(kind%3)
		decode := func(raw []byte, typ int) *GalileoINAV {
			content := make([]byte, 16)
			copy(content, raw)
			content[0] = byte(typ)<<2 | content[0]&3
			page := make([]byte, 32)
			page[16] = 0x80
			copyGalileoBits(page, 2, content, 0, 112)
			copyGalileoBits(page, 130, content, 112, 16)
			words := make([]uint32, 8)
			for i := range words {
				words[i] = uint32(page[i*4])<<24 | uint32(page[i*4+1])<<16 | uint32(page[i*4+2])<<8 | uint32(page[i*4+3])
			}
			StampGalileoINAVCRC(words)
			w, err := DecodeGalileoINAV(words)
			if err != nil {
				if !errors.Is(err, errBadEpoch) {
					t.Fatalf("CRC-valid word type %d rejected: %v", typ, err)
				}
				return nil
			}
			if w.Type != typ || w.Almanac == nil {
				t.Fatalf("word type %d decoded as %+v", typ, w)
			}
			return w
		}
		first, second := decode(a, wt), decode(b, wt+1)
		if first == nil || second == nil {
			return
		}
		alm, err := CompleteGalileoAlmanac(first, second)
		if err != nil {
			return
		}
		if p, err := kepler.Propagate(alm.Ephemeris(), alm.T0a+3600); err == nil &&
			(math.IsNaN(p.X) || math.IsNaN(p.Y) || math.IsNaN(p.Z)) {
			t.Fatalf("NaN position from %+v", alm)
		}
	})
}

// FuzzBeiDouMidiAlmanac fuzzes the midi almanac of a CRC-valid B-CNAV2 message
// type 40: it decodes, or fails only for a toa past its range, and an almanac
// that converts propagates to a finite position or an error, never NaN.
func FuzzBeiDouMidiAlmanac(f *testing.F) {
	f.Add([]byte("\x5f\x20\xb3\x67\x04\xb0\xff\xa5\x29\x4a\x30\x39\xfd\xe8\xb1\xe0\x75\x30\xff\x90\x4c"))
	f.Fuzz(func(t *testing.T, payload []byte) {
		buf := make([]byte, 36)
		setBits(buf, 0, 6, 30) // PRN
		setBits(buf, 6, 6, 40) // MesType
		midi := make([]byte, 20)
		copy(midi, payload)
		copyGalileoBits(buf, 69, midi, 0, 156)
		c := CRC24Q(buf[:33])
		buf[33], buf[34], buf[35] = byte(c>>16), byte(c>>8), byte(c)
		words := make([]uint32, 9)
		for i := range words {
			words[i] = uint32(buf[i*4])<<24 | uint32(buf[i*4+1])<<16 | uint32(buf[i*4+2])<<8 | uint32(buf[i*4+3])
		}
		m, err := DecodeBeiDouBCNAV2(words)
		if err != nil {
			if !errors.Is(err, errBadEpoch) {
				t.Fatalf("CRC-valid message type 40 rejected: %v", err)
			}
			return
		}
		if m.MesType != 40 || m.Almanac == nil {
			return
		}
		eph, err := m.Almanac.Ephemeris()
		if err != nil {
			return
		}
		if p, err := kepler.Propagate(eph, m.Almanac.Toa+3600); err == nil &&
			(math.IsNaN(p.X) || math.IsNaN(p.Y) || math.IsNaN(p.Z)) {
			t.Fatalf("NaN position from %+v", eph)
		}
	})
}

// FuzzBeiDouD1Almanac fuzzes the information bits of a BCH-valid D1 subframe 4
// or 5 page: it decodes, or fails only for a basic page's toa past its range,
// and an almanac that resolves and converts propagates to a finite position or
// an error, never NaN.
func FuzzBeiDouD1Almanac(f *testing.F) {
	f.Add(uint8(0), []byte("\x00\x00\x01\x80\x00\x0c\xa5\x0a\x00\xbc\x12\x34\x56\x0f\xa0\xff\xf0\x64\xff\xf0\x40\x00\x00\x0a\xbc\xde\x03\x00"))
	f.Fuzz(func(t *testing.T, kind uint8, payload []byte) {
		info := make([]byte, 28)
		copy(info, payload)
		setBits(info, 15, 3, uint64(4+kind%2)) // FraID 4 or 5
		r := NewBitReaderN(info, 224)
		words := make([]uint32, 10)
		v, _ := r.Bits(0, 26)
		words[0] = uint32(v) << 4
		for i := 1; i < 10; i++ {
			v, _ = r.Bits(26+(i-1)*22, 22)
			words[i] = uint32(v) << 8
		}
		StampBeiDouD1BCH(words)
		sf, err := DecodeBeiDouD1(words)
		if err != nil {
			if !errors.Is(err, errBadEpoch) {
				t.Fatalf("BCH-valid page rejected: %v", err)
			}
			return
		}
		if sf.Almanac == nil {
			return
		}
		a := *sf.Almanac
		if a.Expanded && !a.ResolveExpanded(int(kind>>1)&3) {
			return
		}
		eph, err := a.Ephemeris()
		if err != nil {
			return
		}
		if p, err := kepler.Propagate(eph, a.Toa+3600); err == nil &&
			(math.IsNaN(p.X) || math.IsNaN(p.Y) || math.IsNaN(p.Z)) {
			t.Fatalf("NaN position from %+v", eph)
		}
	})
}

// FuzzGLONASSAlmanac asserts the almanac-pair decoder never panics on arbitrary word
// content — a short or malformed pair returns an error or an in-range struct, never a
// crash or an out-of-bounds bit read.
func FuzzGLONASSAlmanac(f *testing.F) {
	f.Add(uint32(0x60000000), uint32(0), uint32(0), uint32(0),
		uint32(0x70000000), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, a0, a1, a2, a3, b0, b1, b2, b3 uint32) {
		e, err := DecodeGLONASSAlmanac([]uint32{a0, a1, a2, a3}, []uint32{b0, b1, b2, b3}, 100)
		if err != nil {
			return
		}
		if e.Alm.Slot < 0 || e.Alm.Slot > 31 {
			t.Fatalf("slot out of range: %d", e.Alm.Slot)
		}
	})
}

// every decoder gets a fuzz target, not just BitReader/CRC24Q/GPSLNAV/
// GLONASSAlmanac -- "every decoder is fuzzed" (the package doc's own claim) was
// false for 7 of 9 decoders. Each target below follows the existing style: no
// panic on arbitrary word content, and a nil result must come with a non-nil
// error (never a silent zero value mistaken for a decoded message). Go's fuzzing
// engine doesn't support []uint32 directly, so each word is its own fuzzed
// uint32 parameter, assembled into the slice the decoder expects inside the
// closure (the same pattern FuzzGPSLNAV/FuzzGLONASSAlmanac already use).

// FuzzDecodeGPSCNAV asserts the GPS/QZSS CNAV decoder never panics.
func FuzzDecodeGPSCNAV(f *testing.F) {
	f.Add(uint8(gnss.GPS), uint32(0x8B000000), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, id uint8, w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7, w8, w9}
		if m, err := DecodeGPSCNAV(gnss.GNSSID(id), words); err == nil && m == nil {
			t.Fatal("nil message without error")
		}
	})
}

// FuzzDecodeGalileoINAV asserts the Galileo I/NAV word decoder never panics.
func FuzzDecodeGalileoINAV(f *testing.F) {
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3, w4, w5, w6, w7 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7}
		if m, err := DecodeGalileoINAV(words); err == nil && m == nil {
			t.Fatal("nil message without error")
		}
	})
}

// FuzzDecodeGalileoFNAV asserts the Galileo F/NAV page decoder never panics.
func FuzzDecodeGalileoFNAV(f *testing.F) {
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3, w4, w5, w6, w7 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7}
		if m, err := DecodeGalileoFNAV(words); err == nil && m == nil {
			t.Fatal("nil message without error")
		}
	})
}

// FuzzDecodeGLONASSString asserts the GLONASS nav-string decoder never panics.
func FuzzDecodeGLONASSString(f *testing.F) {
	f.Add(uint32(0x08000000), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3 uint32) {
		words := []uint32{w0, w1, w2, w3}
		if s, err := DecodeGLONASSString(words); err == nil && s == nil {
			t.Fatal("nil string without error")
		}
	})
}

// FuzzDecodeGLONASSFrameNA asserts the GLONASS frame-day (string 5) decoder never
// panics.
func FuzzDecodeGLONASSFrameNA(f *testing.F) {
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3 uint32) {
		words := []uint32{w0, w1, w2, w3}
		_, _ = DecodeGLONASSFrameNA(words)
	})
}

// FuzzDecodeBeiDouD1 asserts the BeiDou D1 subframe decoder never panics.
func FuzzDecodeBeiDouD1(f *testing.F) {
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3, w4, w5, w6, w7, w8, w9 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7, w8, w9}
		if sf, err := DecodeBeiDouD1(words); err == nil && sf == nil {
			t.Fatal("nil subframe without error")
		}
	})
}

// FuzzDecodeBeiDouBCNAV2 asserts the BeiDou B-CNAV2 message decoder never panics.
func FuzzDecodeBeiDouBCNAV2(f *testing.F) {
	f.Add(uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3, w4, w5, w6, w7, w8 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7, w8}
		if m, err := DecodeBeiDouBCNAV2(words); err == nil && m == nil {
			t.Fatal("nil message without error")
		}
	})
}

// FuzzDecodeSBASL1 asserts the SBAS L1 message decoder never panics.
func FuzzDecodeSBASL1(f *testing.F) {
	f.Add(1, uint32(0x53000000), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, prn int, w0, w1, w2, w3, w4, w5, w6, w7 uint32) {
		words := []uint32{w0, w1, w2, w3, w4, w5, w6, w7}
		if m, err := DecodeSBASL1(prn, words); err == nil && m == nil {
			t.Fatal("nil message without error")
		}
	})
}

// FuzzGPSParity asserts the LNAV Hamming-parity check never panics on arbitrary
// words -- it's the untrusted-input entry point every LNAV word passes through
// before any field is read.
func FuzzGPSParity(f *testing.F) {
	f.Add(uint32(0x22c000), uint32(0), uint32(0))
	f.Fuzz(func(t *testing.T, word, d29star, d30star uint32) {
		_, _ = GPSParity(word, d29star, d30star)
	})
}

// FuzzDecodeGalileoCNAV asserts the C/NAV page decoder never panics on arbitrary
// words, and that a page built from arbitrary header fields decodes to them.
func FuzzDecodeGalileoCNAV(f *testing.F) {
	raw, _ := hex.DecodeString(icdCNAVPage)
	f.Add(raw, uint8(1), uint8(1), uint8(15), uint8(15), uint8(55))
	f.Add([]byte{}, uint8(3), uint8(0), uint8(31), uint8(32), uint8(255))
	f.Fuzz(func(t *testing.T, data []byte, status, messageType, messageID, messageSize, pageID uint8) {
		words := make([]uint32, len(data)/4)
		for i := range words {
			words[i] = binary.BigEndian.Uint32(data[i*4:])
		}
		if page, err := DecodeGalileoCNAV(words); err == nil && page == nil {
			t.Fatal("nil page without error")
		}
		want := GalileoCNAV{Status: HASStatus(status), MessageType: int(messageType), MessageID: int(messageID),
			MessageSize: int(messageSize), PageID: int(pageID)}
		copy(want.Encoded[:], data)
		built, ok := EncodeGalileoCNAV(want)
		if !ok {
			return
		}
		got, err := DecodeGalileoCNAV(built)
		if err != nil {
			t.Fatalf("built page rejected: %v", err)
		}
		// A header that happens to spell the dummy pattern is a dummy page.
		if !got.Dummy && *got != want {
			t.Fatalf("round trip = %+v, want %+v", *got, want)
		}
	})
}

// FuzzRecoverHASMessage asserts the Reed-Solomon recovery never panics, and
// that a message it returns encodes back to every page it was given.
func FuzzRecoverHASMessage(f *testing.F) {
	f.Add(uint8(2), []byte{61, 151}, []byte{203, 86, 176, 248, 240, 236})
	f.Add(uint8(32), []byte{}, []byte{})
	f.Fuzz(func(t *testing.T, size uint8, ids, octets []byte) {
		pages := make([]HASEncodedPage, len(ids))
		for i, id := range ids {
			pages[i].PageID = int(id)
			if start := i * HASPageOctets; start < len(octets) {
				copy(pages[i].Octets[:], octets[start:])
			}
		}
		message, err := RecoverHASMessage(int(size), pages)
		if err != nil {
			if message != nil {
				t.Fatal("message with an error")
			}
			return
		}
		if len(message) != int(size)*HASPageOctets {
			t.Fatalf("%d octets for %d pages", len(message), size)
		}
		for _, page := range pages {
			if encoded, err := EncodeHASPage(message, page.PageID); err != nil || encoded != page.Octets {
				t.Fatalf("page %d does not encode back (%v)", page.PageID, err)
			}
		}
	})
}

// FuzzParseHASMessage asserts the Message Type 1 parser never panics or reads
// out of bounds, with and without a mask, and never pairs a nil message with a
// nil error.
func FuzzParseHASMessage(f *testing.F) {
	first, _ := hex.DecodeString(icdHASExample1.message)
	second, _ := hex.DecodeString(icdHASExample2.message)
	f.Add(first, false)
	f.Add(second, true)
	f.Add(make([]byte, HASPageOctets), true)
	mask := &HASMask{Systems: []HASSystemMask{
		{GNSS: gnss.GPS, Satellites: []int{1, 2, 3}, Signals: []int{0, 7}, Cells: [][]bool{{true, false}, {false, false}, {true, true}}},
		{GNSS: gnss.Galileo, Satellites: []int{4, 36}, Signals: []int{1}},
	}}
	f.Fuzz(func(t *testing.T, data []byte, withMask bool) {
		var known *HASMask
		if withMask {
			known = mask
		}
		m, err := ParseHASMessage(data, known)
		if (m == nil) == (err == nil) {
			t.Fatalf("message %v with error %v", m != nil, err)
		}
		if _, err := ParseHASHeader(data); err == nil && len(data) < 4 {
			t.Fatal("header read from fewer than four octets")
		}
	})
}

// FuzzDecodeBeiDouBCNAV1 asserts the B-CNAV1 decoder never panics on arbitrary
// words of any length, and that a subframe 2 or 3 with arbitrary message bits
// and a matching CRC decodes or fails cleanly: an ephemeris it accepts
// propagates to a finite position or an error, never NaN.
func FuzzDecodeBeiDouBCNAV1(f *testing.F) {
	seed := func(words []uint32) []byte {
		buf := make([]byte, len(words)*4)
		for i, w := range words {
			binary.BigEndian.PutUint32(buf[i*4:], w)
		}
		return buf
	}
	f.Add(seed(bcnav1C30Subframe1))
	f.Add(seed(bcnav1C30Subframe2))
	f.Add(seed(bcnav1C30Page1))
	f.Add(seed(bcnav1C30Page4))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		words := make([]uint32, len(data)/4)
		for i := range words {
			words[i] = binary.BigEndian.Uint32(data[i*4:])
		}
		if m, err := DecodeBeiDouBCNAV1(words); err == nil && m == nil {
			t.Fatal("nil subframe without error")
		}
		if len(words) != bcnav1Subframe2Words && len(words) != bcnav1Subframe3Words {
			return
		}
		m, err := DecodeBeiDouBCNAV1(bcnav1Patched(words, func([]byte) {}))
		if err != nil {
			return
		}
		if m.Subframe == 2 {
			eph, clk, err := m.Ephemeris(30)
			if err != nil {
				t.Fatalf("subframe 2 gave no ephemeris: %v", err)
			}
			if math.IsNaN(clk.Af0) || math.IsNaN(clk.TGD) {
				t.Fatalf("clock is not a number: %+v", clk)
			}
			if pos, err := kepler.Propagate(eph, eph.Toe); err == nil &&
				(math.IsNaN(pos.X) || math.IsNaN(pos.Y) || math.IsNaN(pos.Z)) {
				t.Fatalf("position is not a number for %+v", eph)
			}
		}
		if m.Almanac != nil {
			if eph, err := m.Almanac.Ephemeris(); err == nil {
				if pos, err := kepler.Propagate(eph, eph.Toe); err == nil &&
					(math.IsNaN(pos.X) || math.IsNaN(pos.Y) || math.IsNaN(pos.Z)) {
					t.Fatalf("almanac position is not a number for %+v", eph)
				}
			}
		}
	})
}

// FuzzDecodeQZSSL1S asserts the L1S decoder never panics on arbitrary words,
// and that a message of any type with arbitrary data and a matching CRC decodes
// within the limits of its type or fails cleanly.
func FuzzDecodeQZSSL1S(f *testing.F) {
	seed := func(words []uint32) []byte {
		buf := make([]byte, len(words)*4)
		for i, w := range words {
			binary.BigEndian.PutUint32(buf[i*4:], w)
		}
		return buf
	}
	for _, words := range [][]uint32{l1sDCReport, l1sDCX, l1sStations12, l1sMask, l1sIssue, l1sCorrection9} {
		f.Add(seed(words))
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		words := make([]uint32, len(data)/4)
		for i := range words {
			words[i] = binary.BigEndian.Uint32(data[i*4:])
		}
		if m, err := DecodeQZSSL1S(words); err == nil && m == nil {
			t.Fatal("nil message without error")
		}
		if len(words) < 8 {
			return
		}
		m, err := DecodeQZSSL1S(l1sPatched(words[:8], func(buf []byte) { buf[0] = 0x9A }))
		if err != nil {
			if !errors.Is(err, ErrL1SMessage) {
				t.Fatalf("a message with a valid preamble and CRC failed: %v", err)
			}
			return
		}
		if m.Type == L1STypeDCX {
			if r := m.DCXMessage(); (r != nil) != m.HasDCXReport() || (r != nil && len(r.Extension.Raw) != 17) {
				t.Fatal("invalid DCX extension or message selection")
			}
		}
		if m.Report != nil {
			// Exercise the known layout as well as the version found in the input.
			m.ReportBody()
			m.Report.Version = 1
			if b := m.ReportBody(); b != nil && len(b.Areas) > 80 {
				t.Fatalf("report has %d areas", len(b.Areas))
			}
		}
		if m.Mask != nil && len(m.Mask.Satellites) > SLASMaxSatellites {
			t.Fatalf("mask of %d satellites", len(m.Mask.Satellites))
		}
		if c := m.Correction; c != nil {
			if c.Count > SLASMaxCorrections {
				t.Fatalf("%d corrections", c.Count)
			}
			for i := 0; i < c.Count; i++ {
				if c.PRC[i] < -81.92 || c.PRC[i] > 81.88 || c.DoNotUse[i] != (c.PRC[i] == -81.92) {
					t.Fatalf("correction %d = %v, do not use %v", i, c.PRC[i], c.DoNotUse[i])
				}
			}
		}
		for _, station := range m.Stations {
			if station.Code == SLASNoStation || math.Abs(station.Latitude) > 81.92 || station.Longitude < 33 || station.Longitude > 197 {
				t.Fatalf("station %+v", station)
			}
		}
	})
}
