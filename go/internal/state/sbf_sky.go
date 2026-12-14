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
func (s *Store) recordSBFSky(f *ingest.RawFrame) {
	sky, ok := f.SBFSky()
	if !ok || f.Source == "" || f.ObservationTime().IsZero() {
		return
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if s.publicStations.sbf == nil {
		s.publicStations.sbf = make(map[string]sbfPair)
	}
	pair := s.publicStations.sbf[f.Source]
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
		if row.Perrecv == nil {
			row.Perrecv = make(map[string]*FeedPerRecv)
		}
		per := row.Perrecv[id]
		seen := int(age.Seconds())
		if per == nil {
			per = &FeedPerRecv{}
			row.Perrecv[id] = per
		}
		if per.LastSeenS != nil && *per.LastSeenS < seen {
			continue
		}
		per.LastSeenS, per.Cn0DBHz = &seen, &strength
		if d, found := v.Direction[sat]; aligned && found {
			per.AziDeg, per.ElevDeg = &d.Azimuth, &d.Elevation
		}
		out[key] = row
	}
}
