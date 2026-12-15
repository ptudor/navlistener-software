package state

import (
	"testing"
	"time"

	"github.com/ptudor/gnss"
)

func TestStationSatellitesHeardNowAndDailyPeak(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := New(4)
	hear := func(source string, at time.Time, satellites ...int) {
		for _, sv := range satellites {
			f := navFrame(source, gnss.GPS, 0, at)
			f.SvID = sv
			s.Apply(f)
		}
	}
	hear("roof", now, 1, 2, 3)
	hear("window", now, 2)
	// A verified Septentrio page counts its satellite once, with or without a
	// decoded frame of the same satellite from the same station.
	s.Apply(gpsSBFFrame(t, sbfGPSL1, "roof", now, now)) // G05
	hear("roof", now, 5)
	s.SampleStationSatellites(now)
	got := s.StationSatellites(now)
	if got["roof"] != (StationSatellites{Heard: 4, Peak: 4}) || got["window"] != (StationSatellites{Heard: 1, Peak: 1}) || len(got) != 2 {
		t.Fatalf("first sample: %+v", got)
	}

	// Ten minutes on, only one satellite is still heard. The peak stays.
	later := now.Add(10 * time.Minute)
	hear("roof", later, 3)
	s.SampleStationSatellites(later)
	if got := s.StationSatellites(later)["roof"]; got != (StationSatellites{Heard: 1, Peak: 4, PeakWindowS: 600}) {
		t.Fatalf("after ten minutes: %+v", got)
	}
	// A count rising between samples is never below the peak that is reported.
	hear("roof", later, 6, 7, 8, 9, 10)
	if got := s.StationSatellites(later)["roof"]; got.Heard != 6 || got.Peak != 6 {
		t.Fatalf("between samples: %+v", got)
	}
	s.SampleStationSatellites(later.Add(time.Second)) // inside the sampling interval: not recorded
	if got := s.StationSatellites(later.Add(2 * time.Minute))["roof"]; got.Heard != 0 || got.Peak != 4 {
		t.Fatalf("unsampled count entered the peak: %+v", got)
	}

	// The window is the day behind now, and no more.
	day := now.Add(23*time.Hour + 50*time.Minute)
	s.SampleStationSatellites(day)
	if got := s.StationSatellites(day)["roof"]; got != (StationSatellites{Heard: 0, Peak: 4, PeakWindowS: 85800}) {
		t.Fatalf("near the end of the day: %+v", got)
	}
	hear("roof", now.Add(25*time.Hour), 4)
	s.SampleStationSatellites(now.Add(25 * time.Hour))
	if got := s.StationSatellites(now.Add(25 * time.Hour))["roof"]; got != (StationSatellites{Heard: 1, Peak: 1, PeakWindowS: 86400}) {
		t.Fatalf("yesterday's peak still reported: %+v", got)
	}
	// A station silent for a whole day is forgotten; an authorization reset forgets all.
	if got := s.StationSatellites(now.Add(25 * time.Hour)); len(got) != 1 {
		t.Fatalf("silent station kept: %+v", got)
	}
	s.Reset()
	s.SampleStationSatellites(now.Add(26 * time.Hour))
	if got := s.StationSatellites(now.Add(26 * time.Hour)); len(got) != 0 {
		t.Fatalf("counts survived a reset: %+v", got)
	}
}

func TestStationSatellitesResetAfterScan(t *testing.T) {
	s := New(4)
	now := time.Now()
	for i := 1; i <= 5; i++ {
		f := navFrame("station", gnss.GPS, 0, now)
		f.SvID = i
		s.Apply(f)
	}
	scanned, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.sampleStationSatellites(now, func(at time.Time) map[string]int {
			counts := s.stationSatelliteCounts(at)
			close(scanned)
			<-resume
			return counts
		})
	}()
	<-scanned
	read := make(chan struct{})
	go func() {
		defer close(read)
		for i := 0; i < 30; i++ {
			s.StationSatellites(now)
		}
	}()
	s.Reset()
	later := now.Add(2 * time.Second)
	s.Apply(navFrame("station", gnss.GPS, 0, later))
	s.SampleStationSatellites(later)
	close(resume)
	<-done
	<-read
	if got := s.StationSatellites(later.Add(time.Second))["station"]; got != (StationSatellites{Heard: 1, Peak: 1, PeakWindowS: 1}) {
		t.Fatalf("stale sky %v", got)
	}
}

func TestStationSatellitesExactDay(t *testing.T) {
	start := time.Date(2026, 10, 5, 12, 14, 59, 0, time.UTC)
	s := New(1)
	s.sampleStationSatellites(start, func(time.Time) map[string]int { return map[string]int{"a": 15} })
	for elapsed := stationSkySampleEvery; elapsed <= stationSkyWindow; elapsed += stationSkySampleEvery {
		now := start.Add(elapsed)
		s.sampleStationSatellites(now, func(time.Time) map[string]int { return map[string]int{"a": 3} })
		if elapsed == 23*time.Hour+46*time.Minute || elapsed == stationSkyWindow || elapsed == stationSkySampleEvery {
			if got := s.StationSatellites(now)["a"]; got.Peak != 15 || got.PeakWindowS != int64(elapsed/time.Second) {
				t.Fatalf("%v: %+v", elapsed, got)
			}
		}
	}
	if got := s.StationSatellites(start.Add(stationSkyWindow + time.Nanosecond))["a"]; got.Peak != 3 || got.PeakWindowS != 86400 {
		t.Fatal(got)
	}
	if n := len(s.sky["a"].maxima); n != 2 {
		t.Fatalf("retained %d candidates", n)
	}
}
