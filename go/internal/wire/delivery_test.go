package wire

import (
	"encoding/binary"
	"testing"
)

func TestDeliveryBounds(t *testing.T) {
	b := make([]byte, 76)
	b[0] = 1
	b[1] = 255
	for off, v := range map[int]uint32{4: 200, 8: 124, 12: 125, 16: 0xffffffff, 20: 0xffffffff, 24: 20, 28: 100, 32: 1, 36: 4, 52: 0xffffffff, 64: 130} {
		binary.BigEndian.PutUint32(b[off:], v)
	}
	if _, ok := DecodeDelivery(b); !ok {
		t.Fatal("valid delivery")
	}
	for _, off := range []int{0, 1, 2, 3, 8, 12, 16, 20, 24, 32, 48, 56, 64, 68} {
		b[off] ^= 32
		if _, ok := DecodeDelivery(b); ok {
			t.Errorf("accepted inconsistent field at %d", off)
		}
		b[off] ^= 32
	}
	for i := range b {
		if _, ok := DecodeDelivery(b[:i]); ok {
			t.Fatalf("length %d", i)
		}
	}
	if _, ok := DecodeDelivery(append(b, 0)); ok {
		t.Error("trailing byte")
	}
}
