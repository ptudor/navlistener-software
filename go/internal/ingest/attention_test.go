package ingest

import "testing"

func TestAttentionStatus(t *testing.T) {
	b := make([]byte, 24)
	b[0], b[1] = 1, 1
	b = append(b, 28, 0, 20, 1, 3, 2, 1, 0, 8, 1, 40, 0x2e, 0xe0, 0, 25, 0x12, 0x34, 0x56, 0x78, 0, 0, 0, 7)
	d, err := decodeObserverDetails(b)
	if err != nil || d.Attention == nil {
		t.Fatal(err)
	}
	a := *d.Attention
	if a != (BoardAttention{Panel: true, Matched: true, Lamp: "flashing", Mode: "three_seconds", Active: 8, Displayed: 296, PeriodMS: 12000, Crossings: 25, Signature: 0x12345678, Matches: 7}) {
		t.Fatal(a)
	}
}
