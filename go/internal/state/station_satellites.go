package state

import "time"

// StationSatellites says how much of the sky one station hears: the navigation
// satellites it has heard in the last minute and the most it heard at once over
// the past day. It describes an antenna and its site more plainly than a count
// of frames, which only grows with uptime.
type StationSatellites struct {
	// Heard is the number of distinct navigation satellites with a decoded
	// frame or a verified Septentrio page from this station inside the
	// witness window (freshReceiverWindow). SBAS satellites are not counted.
	Heard int `json:"heard"`
	// Peak is the largest Heard sampled in the last PeakWindowS seconds.
	Peak int `json:"peak"`
	// PeakWindowS is the history Peak covers: 86400 once the collector has
	// watched the station for a day, less after a restart or for a new station.
	PeakWindowS int64 `json:"peak_window_s"`
}

const (
	stationSkyWindow = 24 * time.Hour
	// Counting walks every shard, so the state loop's one-second tick is thinned.
	stationSkySampleEvery = 15 * time.Second
	// Station identifiers are authenticated, and still bounded like board records.
	maxStationSkies = 10000
)

type skyMaximum struct {
	at    time.Time
	count int
}

type stationSky struct {
	since time.Time
	// Increasing times, strictly decreasing counts. At the sampling cadence
	// the closed 24-hour window holds at most 5,761 samples.
	maxima []skyMaximum
}

// stationSatelliteCounts counts, for every source, the distinct satellites it has
// heard inside the witness window: the same evidence, and the same window, as the
// coverage map's station counts (MonitoringSatellites).
func (s *Store) stationSatelliteCounts(now time.Time) map[string]int {
	heard := map[string]map[monitoringKey]struct{}{}
	add := func(source string, key monitoringKey, at time.Time) {
		if source == "" || at.After(now) || now.Sub(at) > freshReceiverWindow {
			return
		}
		satellites := heard[source]
		if satellites == nil {
			satellites = make(map[monitoringKey]struct{})
			heard[source] = satellites
		}
		satellites[key] = struct{}{}
	}
	for _, sh := range s.shards {
		sh.mu.Lock()
		for key, st := range sh.m {
			for source, at := range st.seenBy {
				add(source, monitoringKey{key.G, key.Sv}, at)
			}
		}
		sh.mu.Unlock()
	}
	s.monitoringMu.Lock()
	for key, seen := range s.monitoringRoster {
		for source, at := range seen {
			add(source, key, at)
		}
	}
	s.monitoringMu.Unlock()
	counts := make(map[string]int, len(heard))
	for source, satellites := range heard {
		counts[source] = len(satellites)
	}
	return counts
}

// SampleStationSatellites records each station's current count toward its daily
// peak. The state loop calls it on every tick; it samples every
// stationSkySampleEvery and forgets a station that has heard nothing for a day.
func (s *Store) SampleStationSatellites(now time.Time) {
	s.sampleStationSatellites(now, s.stationSatelliteCounts)
}

func (s *Store) sampleStationSatellites(now time.Time, scan func(time.Time) map[string]int) {
	s.skyMu.Lock()
	generation := s.Generation()
	due := now.Before(s.skySampled) || now.Sub(s.skySampled) >= stationSkySampleEvery
	if due {
		s.skySampled = now
	}
	s.skyMu.Unlock()
	if !due {
		return
	}
	counts := scan(now)
	s.skyMu.Lock()
	defer s.skyMu.Unlock()
	if generation != s.Generation() || !s.skySampled.Equal(now) {
		return
	}
	for source, count := range counts {
		sky := s.sky[source]
		if sky == nil {
			if len(s.sky) >= maxStationSkies {
				continue
			}
			sky = &stationSky{since: now}
			s.sky[source] = sky
		}
		for len(sky.maxima) > 0 {
			last := sky.maxima[len(sky.maxima)-1]
			if last.at.Before(now) && last.count > count {
				break
			}
			sky.maxima = sky.maxima[:len(sky.maxima)-1]
		}
		sky.maxima = append(sky.maxima, skyMaximum{now, count})
	}
	for source, sky := range s.sky {
		for len(sky.maxima) > 0 && now.Sub(sky.maxima[0].at) > stationSkyWindow {
			sky.maxima = sky.maxima[1:]
		}
		if len(sky.maxima) == 0 {
			delete(s.sky, source)
		}
	}
}

// Include the exact cutoff. A render can fall between sampling ticks.
func (sky *stationSky) peak(now time.Time) int {
	for _, sample := range sky.maxima {
		if age := now.Sub(sample.at); age >= 0 && age <= stationSkyWindow {
			return sample.count
		}
	}
	return 0
}

// StationSatellites reports every station that hears a satellite now or has in
// the past day. Heard is counted at now; Peak never reads below it.
func (s *Store) StationSatellites(now time.Time) map[string]StationSatellites {
	counts := s.stationSatelliteCounts(now)
	out := make(map[string]StationSatellites, len(counts))
	s.skyMu.Lock()
	defer s.skyMu.Unlock()
	for source, sky := range s.sky {
		window := min(max(now.Sub(sky.since), 0), stationSkyWindow)
		out[source] = StationSatellites{
			Heard:       counts[source],
			Peak:        max(sky.peak(now), counts[source]),
			PeakWindowS: int64(window / time.Second),
		}
	}
	for source, count := range counts {
		if _, sampled := out[source]; !sampled { // heard since the last sample
			out[source] = StationSatellites{Heard: count, Peak: count}
		}
	}
	return out
}
