package main

import (
	"github.com/ptudor/navlistener/internal/ingest"
	"testing"
	"time"
)

func TestReceiverMeasurementReplacement(t *testing.T) {
	r := &receiverReadings{groups: make(map[readingKey]readingGroup)}
	now := time.Now()
	f := &ingest.RawFrame{Source: "station", Recv: now, RF: &ingest.RawRF{RFStatus: &ingest.SBFRFStatus{Bands: make([]ingest.SBFRFBand, 40)}}}
	r.observe(f)
	if n := len(r.snapshot(now)); n != 3+4*16 {
		t.Fatal(n)
	}
	f.RF.RFStatus.Bands = nil
	f.Recv = now.Add(-time.Second)
	r.observe(f)
	if n := len(r.snapshot(now)); n != 3+4*16 {
		t.Fatal("reordered sample", n)
	}
	f.Recv = now.Add(time.Second)
	r.observe(f)
	if n := len(r.snapshot(now)); n != 3 {
		t.Fatal("phantom band", n)
	}
	if n := len(r.snapshot(now.Add(time.Minute))); n != 0 {
		t.Fatal("stale", n)
	}
}
