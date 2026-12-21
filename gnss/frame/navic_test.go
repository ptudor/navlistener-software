package frame

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/ptudor/gnss/physconst"
)

func regionalWords(b []byte) []uint32 {
	w := make([]uint32, len(b)/4)
	for i := range w {
		w[i] = binary.BigEndian.Uint32(b[4*i:])
	}
	return w
}

func navTestWords(sf int, fill func([]byte)) []uint32 {
	b := make([]byte, 40)
	setBits(b, 8, 17, uint64(sf))
	setBits(b, 27, 2, uint64(sf-1))
	if sf >= 3 {
		setBits(b, 256, 6, 14)
	}
	if fill != nil {
		fill(b)
	}
	// Left-pad the protected part to a byte boundary. Check independently
	// of the decoder's non-byte-aligned CRC loop.
	var aligned [33]byte
	for i := 0; i < 262; i++ {
		if b[i/8]&(128>>(i%8)) != 0 {
			aligned[(i+2)/8] |= 128 >> ((i + 2) % 8)
		}
	}
	setBits(b, 262, 24, uint64(CRC24Q(aligned[:])))
	return regionalWords(b)
}

func TestNavICPrimary(t *testing.T) {
	w := navTestWords(1, func(b []byte) {
		setBits(b, 26, 1, 1)
		setBits(b, 30, 10, 498)
		setBits(b, 40, 22, 0x3fffff)
		setBits(b, 86, 4, 15)
		setBits(b, 90, 16, 123)
		setBits(b, 136, 8, 91)
		setBits(b, 154, 2, 2)
		setBits(b, 216, 15, 0x7fff)
		setBits(b, 246, 14, 1)
	})
	w[9] |= 0xfffffff
	m, err := DecodeNavICL5(w)
	if err != nil || m.Subframe != 1 || m.NextTOW != 12 || !m.AutoNav || m.Alert || m.Orbit != nil {
		t.Fatalf("SF1 %+v %v", m, err)
	}
	c := m.Clock
	if c.WN != 498 || c.Af0 != -0x1p-31 || c.URA != 15 || c.Toc != 1968 || c.IODEC != 91 || !c.L5Bad || c.SBad || c.Crc != -0.0625 || c.IDot != physconst.Pi*0x1p-43 {
		t.Fatalf("clock %+v", c)
	}
	for i := 0; i < 292; i++ {
		w[i/32] ^= 1 << (31 - i%32)
		if err := DecodeNavICSPS(w); err == nil {
			t.Fatalf("accepted changed bit %d", i)
		}
		w[i/32] ^= 1 << (31 - i%32)
	}
	w = navTestWords(2, func(b []byte) {
		setBits(b, 30, 32, 1<<31)
		setBits(b, 62, 16, 123)
		setBits(b, 78, 32, 1<<31)
		setBits(b, 110, 32, 6493<<19)
		setBits(b, 142, 32, 1<<30)
		setBits(b, 206, 22, 0x3fffff)
		setBits(b, 228, 32, 1<<29)
	})
	m, err = DecodeNavICL5(w)
	if err != nil || m.Clock != nil || m.NextTOW != 24 {
		t.Fatalf("SF2 %+v %v", m, err)
	}
	o := m.Orbit
	if o.Toe != 1968 || o.M0 != -physconst.Pi || o.E != 0.25 || o.SqrtA != 6493 || o.Omega0 != physconst.Pi/2 || o.OmegaDot != -physconst.Pi*0x1p-41 || o.I0 != physconst.Pi/4 {
		t.Fatalf("orbit %+v", o)
	}
}

func TestNavICMessages(t *testing.T) {
	for _, id := range []int{0, 5, 7, 9, 11, 14, 18, 26, 63} {
		w := navTestWords(4, func(b []byte) {
			setBits(b, 8, 17, 50400)
			setBits(b, 30, 6, uint64(id))
			switch id {
			case 5:
				setBits(b, 232, 4, 13)
				setBits(b, 236, 9, 511)
				setBits(b, 245, 3, 5)
			case 7:
				setBits(b, 236, 6, 9)
				setBits(b, 242, 8, 255)
			case 9, 26:
				setBits(b, 72, 8, 18)
				setBits(b, 157, 7, 127)
				setBits(b, 190, 3, 2)
			case 11:
				setBits(b, 174, 8, 255)
				setBits(b, 230, 8, 1)
			case 14:
				setBits(b, 37, 6, 8)
				setBits(b, 136, 12, 4095)
				setBits(b, 153, 8, 178)
			case 18:
				setBits(b, 36, 4, 4)
				setBits(b, 40, 8, 2)
				setBits(b, 48, 8, 1)
				copy(b[7:], "hello")
				b[31] = 255
			}
		})
		m, err := DecodeNavICL5(w)
		if err != nil || m.NextTOW != 604800 || m.Message.PRN != 14 || m.Message.ID != id {
			t.Fatalf("MT%d %+v %v", id, m, err)
		}
		v := m.Message
		switch id {
		case 5:
			if v.Grid.GIVEI[14] != 13 || v.Grid.GIVD[14] != 511 || v.Grid.Issue != 5 {
				t.Fatal(v.Grid)
			}
		case 7:
			if v.Almanac.PRN != 9 || v.Almanac.ISC != -0x1p-31 {
				t.Fatal(v.Almanac)
			}
		case 9, 26:
			if v.Time.Leap != 18 || v.Time.Offset[2] != math.Ldexp(-1, -68) || v.Time.System != 2 {
				t.Fatal(v.Time)
			}
		case 11:
			if v.Earth.Alpha[0] != -0x1p-30 || v.Earth.Beta[3] != 65536 {
				t.Fatal(v.Earth)
			}
		case 14:
			if v.Differential.PRN != 8 || v.Differential.IODEC != 178 || v.Differential.A != -0x1p-9 {
				t.Fatal(v.Differential)
			}
		case 18:
			if v.Text.ID != 4 || v.Text.Count != 2 || v.Text.Block != 1 || string(v.Text.Octets[:5]) != "hello" || v.Text.Octets[24] != 255 {
				t.Fatal(v.Text)
			}
		}
	}
}

func TestNavICBoundsAndIdle(t *testing.T) {
	if !errors.Is(DecodeNavICSPS(make([]uint32, 9)), ErrShortFrame) {
		t.Fatal("short subframe")
	}
	for _, w := range [][]uint32{
		make([]uint32, 11), make([]uint32, 10),
		navTestWords(1, func(b []byte) { setBits(b, 8, 17, 50401) }),
		navTestWords(1, func(b []byte) { setBits(b, 90, 16, 37800) }),
		navTestWords(2, func(b []byte) { setBits(b, 62, 16, 37800) }),
		navTestWords(3, func(b []byte) { setBits(b, 256, 6, 15) }),
		navTestWords(4, func(b []byte) { setBits(b, 256, 6, 0) }),
	} {
		if DecodeNavICSPS(w) == nil {
			t.Fatalf("accepted %x", w)
		}
	}
	for _, sf := range []int{1, 2} {
		w := navTestWords(sf, func(b []byte) {
			setBits(b, 25, 1, 1)
			start := 30
			if sf == 1 {
				start = 40
			}
			for i := start; i < 262; i += 2 {
				setBits(b, i, 2, 1)
			}
		})
		m, err := DecodeNavICL5(w)
		if err != nil || !m.Idle || m.Clock != nil || m.Orbit != nil {
			t.Fatalf("idle %+v %v", m, err)
		}
	}
}

func FuzzNavICL5(f *testing.F) {
	f.Add([]byte{0, 0, 1, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		var b [40]byte
		copy(b[:], data)
		setBits(b[:], 262, 24, uint64(CRC24QBits(b[:], 0, 262)))
		setBits(b[:], 286, 6, 0)
		_, _ = DecodeNavICL5(regionalWords(b[:]))
	})
}
