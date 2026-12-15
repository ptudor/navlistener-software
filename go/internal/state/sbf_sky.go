package state

import (
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/ingest"
)

type sbfSample struct {
	ingest.SBFSky
	at      time.Time
	session string
}

type sbfPair struct{ measurement, visibility sbfSample }

// Keep one immutable pair per receiver in each admitted audience. A visibility
// block must never create a satellite, a tracking claim, or a fix of its own.
func (s *Store) recordSBFSky(f *ingest.RawFrame, sky ingest.SBFSky) {
	if f.Source == "" || f.ObservationTime().IsZero() {
		return
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if s.publicStations.sbf == nil {
		s.publicStations.sbf = make(map[string]sbfPair)
	}
	pair, exists := s.publicStations.sbf[f.Source]
	if !exists && len(s.publicStations.sbf) >= maxStationSkies {
		return
	}
	dst := &pair.measurement
	if sky.Direction != nil {
		dst = &pair.visibility
	}
	if !f.ObservationTime().Before(dst.at) {
		*dst = sbfSample{sky, f.ObservationTime(), f.Session}
		s.publicStations.sbf[f.Source] = pair
	}
}

func (pair sbfPair) merge(out map[string]FeedSV, id string, now time.Time) {
	m, v := pair.measurement, pair.visibility
	age := now.Sub(m.at)
	if age < 0 || age > rfStaleAfter {
		return
	}
	aligned := m.session == v.session && !v.at.After(now) && m.at.Sub(v.at).Abs() <= 5*time.Second && (m.Epoch-v.Epoch).Abs() <= 5*time.Second
	for sat, strength := range m.Strength {
		if sat.System == gnss.SBAS || !svIDInRange(sat.System, sat.Number) {
			continue
		}
		key := Key{G: sat.System, Sv: sat.Number, Sig: 0}.Name()
		row, ok := out[key]
		if !ok {
			continue
		}
		per := row.selectMeasurement(id, m.at, now, strength)
		if per == nil {
			continue
		}
		if d, found := v.Direction[sat]; aligned && found {
			per.AziDeg, per.ElevDeg = &d.Azimuth, &d.Elevation
		}
		out[key] = row
	}
}
