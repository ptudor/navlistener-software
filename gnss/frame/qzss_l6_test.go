package frame

import (
	"encoding/hex"
	"errors"
	"testing"
)

// Synthetic shortened codewords. Parity was computed separately by
// systematic polynomial division (IS-QZSS-L6-008 §4.1.3). The decoder
// uses syndromes. Padding is deliberately nonzero.
func l6Vector(header, parity string) []uint32 {
	h, e := hex.DecodeString(header)
	p, err := hex.DecodeString(parity)
	if e != nil || err != nil || len(p) != 32 {
		panic("invalid L6 test vector")
	}
	b := make([]byte, 252)
	copy(b, h)
	copy(b[218:], p)
	b[250], b[251] = 0xff, 0xff
	return regionalWords(b)
}

func TestL6DMaskAndParity(t *testing.T) {
	w := l6Vector("1acffc1dc1a17f48859371604a0000000006040320", "b60eb4be14308fc58048749230b3fd2dc3d06d80399df648219d94ab125ea44a")
	m, err := DecodeQZSSL6(w)
	if err != nil || m.Channel != "L6D" || m.SV != 1 || m.Service != "CLAS" || !m.Start || m.Alert || m.SSR == nil {
		t.Fatalf("L6D %+v %v", m, err)
	}
	s := m.SSR
	if s.Subtype != 1 || s.Epoch != 45678 || s.Interval != 5 || !s.Multiple || s.Issue != 8 || len(s.Masks) != 1 {
		t.Fatalf("mask %+v", s)
	}
	a := s.Masks[0]
	if a.System != 2 || a.Satellites != 0x8000000001 || a.Signals != 0x8100 || len(a.Cells) != 2 || a.Cells[0] != 0x8000 || a.Cells[1] != 0x0100 {
		t.Fatalf("cells %+v", a)
	}
	for i := 0; i < 2000; i++ {
		w[i/32] ^= 1 << (31 - i%32)
		_, err := DecodeQZSSL6(w)
		want := ErrL6Parity
		if i < 32 {
			want = ErrBadPreamble
		}
		if !errors.Is(err, want) {
			t.Fatalf("bad bit %d: %v", i, err)
		}
		w[i/32] ^= 1 << (31 - i%32)
	}
}

func TestL6ChannelAndBounds(t *testing.T) {
	w := l6Vector("1acffc1dcb4180", "e717d92a31443add6d54698eb6f2ed97c3d38eaf635a04b574faf77be85df430")
	m, err := DecodeQZSSL6(w)
	if err != nil || m.Channel != "L6E" || m.SV != 1 || m.Service != "MADOCA-PPP" || !m.Alert || m.SSR != nil {
		t.Fatalf("L6E %+v %v", m, err)
	}
	if _, err := DecodeQZSSL6(w[:62]); err != ErrShortFrame {
		t.Fatal("short L6")
	}
	if _, err := DecodeQZSSL6(append(w, 0)); err == nil {
		t.Fatal("long L6")
	}
	w = l6Vector("1acffc1db7a0", "032912545a6c4aeab7d8b33cf52249dc848bac177394626bd154fed552cc43f1")
	if _, err := DecodeQZSSL6(w); err != ErrL6PRN {
		t.Fatalf("bad PRN: %v", err)
	}
	b := make([]byte, 218)
	setBits(b, 49, 12, 4073)
	setBits(b, 61, 4, 1)
	setBits(b, 94, 4, 3)
	for i := 98; i < 8*len(b); i++ {
		setBits(b, i, 1, 1)
	}
	if h := firstCompactSSR(b); h == nil || h.Masks != nil {
		t.Fatalf("partial masks escaped: %+v", h)
	}
	setBits(b, 61, 4, 3)
	setBits(b, 65, 12, 3600)
	if firstCompactSSR(b) != nil {
		t.Fatal("unavailable epoch")
	}
}

func FuzzQZSSL6(f *testing.F) {
	f.Add([]byte{0x1a, 0xcf, 0xfc, 0x1d})
	f.Fuzz(func(t *testing.T, data []byte) {
		var b [252]byte
		copy(b[:], data)
		_, _ = DecodeQZSSL6(regionalWords(b[:]))
		setBits(b[:], 49, 12, 4073)
		_ = firstCompactSSR(b[:218])
	})
}
