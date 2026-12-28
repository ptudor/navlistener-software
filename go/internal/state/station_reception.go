package state

import (
	"math"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/geo"
	"github.com/ptudor/gnss/physconst"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
)

// stationReception is the latest complete NAV-SAT/ReceptionData view from one
// observer. It is presentation evidence, separate from the RF trust model: the
// public audience may expose these per-SV observations without exposing bands,
// gain, spectra, security logs or the receiver solution.
type stationReception struct {
	at   time.Time
	sats []ingest.SatCN0
}

// RecordPublicStation records only the attributed presentation policy and the
// publication-allowed satellite reception fields of one admitted live receipt.
// It creates neither an observer nor an SV row. Anonymous contributors never
// acquire a perrecv identity.
func (s *Store) RecordPublicStation(f *ingest.RawFrame) {
	if f == nil {
		return
	}
	c, err := f.Observer.Normalize()
	if err != nil || !c.PublicAttributed() {
		return
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if s.publicStations.metadata == nil {
		s.publicStations.metadata = make(map[string]identity.StationMetadata)
	}
	s.publicStations.metadata[c.ObserverID] = c.Publication.StationMetadata
	if f.Source == c.ObserverID && s.publicStations.profiles[f.Source].ClientStatus &&
		(c.Publication.StationMetadata == identity.MetadataCoarse || c.Publication.StationMetadata == identity.MetadataFull) {
		if f.Details != nil {
			s.recordClientLocked(f, c.HardwareTrust)
		} else if last, ok := s.publicStations.clients[f.Source]; ok && last.session != f.Session && f.ObservationTime().After(last.at) {
			delete(s.publicStations.clients, f.Source)
		}
	}
	if f.RF == nil || (len(f.RF.Sats) == 0 && f.MsgType != ingest.TelemReceptionData) {
		return
	}
	allowed := make([]ingest.SatCN0, 0, len(f.RF.Sats))
	for _, sat := range f.RF.Sats {
		// NAV-SAT is satellite-level rather than band-specific. Its public row
		// belongs to the constellation's canonical primary signal.
		if c.Publication.AllowsSignal(sat.GnssID, 0) {
			allowed = append(allowed, sat)
		}
	}
	s.recordStationReceptionLocked(c.ObserverID, f.ObservationTime(), allowed)
}

// recordStationReceptionLocked retains a complete, bounded snapshot. Use
// observation time so a replay arriving later cannot replace a fresher sky
// or reset the age of a previous observation. rfMu is held.
func (s *Store) recordStationReceptionLocked(id string, at time.Time, sats []ingest.SatCN0) {
	if id == "" || at.IsZero() {
		return
	}
	if s.publicStations.receptions == nil {
		s.publicStations.receptions = make(map[string]stationReception)
	}
	if previous, ok := s.publicStations.receptions[id]; (ok && at.Before(previous.at)) || (!ok && len(s.publicStations.receptions) >= maxStationSkies) {
		return
	}
	s.publicStations.receptions[id] = stationReception{at: at, sats: append([]ingest.SatCN0(nil), sats...)}
}

type receptionFeedStation struct {
	id   string
	at   time.Time
	sats []ingest.SatCN0
}

// Exact ties favor the later merge stage (NAV-SAT, then SBF, then RAWX
// in priority order). Replace the whole measurement so optional fields cannot
// leak from an older epoch. Surveyed geometry is applied after selection.
func (row *FeedSV) selectMeasurement(id string, at, now time.Time, strength int) *FeedPerRecv {
	if row.Perrecv == nil {
		row.Perrecv = make(map[string]*FeedPerRecv)
	}
	if previous := row.Perrecv[id]; previous != nil && at.Before(previous.observedAt) {
		return nil
	}
	seen := int(now.Sub(at).Seconds())
	per := &FeedPerRecv{observedAt: at, LastSeenS: &seen, Cn0DBHz: &strength}
	row.Perrecv[id] = per
	return per
}

// mergeStationReception adds fresh receiver observations to already-established
// SV rows. NAV-SAT has no signal id, so it annotates only @0, the canonical
// primary-signal row; it never fabricates a signal-specific row.
func (s *Store) mergeStationReception(out map[string]FeedSV, now time.Time) {
	s.rfMu.Lock()
	stations := make([]receptionFeedStation, 0, len(s.publicStations.receptions))
	positions := make(map[string]integrity.Surveyed)
	if s.integrityCfg != nil {
		for id, profile := range s.integrityCfg.stations {
			if profile.Position != nil {
				positions[id] = *profile.Position
			}
		}
	}
	for id, snapshot := range s.publicStations.receptions {
		age := now.Sub(snapshot.at)
		if age < 0 || age > rfStaleAfter {
			continue
		}
		station := receptionFeedStation{id: id, at: snapshot.at, sats: append([]ingest.SatCN0(nil), snapshot.sats...)}
		stations = append(stations, station)
	}
	pairs := make(map[string]sbfPair)
	for id, pair := range s.publicStations.sbf {
		if age := now.Sub(pair.measurement.at); age >= 0 && age <= rfStaleAfter {
			pairs[id] = pair
		}
	}
	s.rfMu.Unlock()
	for id, pair := range pairs {
		pair.merge(out, id, now)
	}

	for _, station := range stations {
		for _, sat := range station.sats {
			g := gnss.GNSSID(sat.GnssID)
			if !g.Valid() || g == gnss.SBAS || !svIDInRange(g, sat.SvID) || (sat.Cn0 <= 0 && !sat.NoStrength) {
				continue
			}
			key := Key{G: g, Sv: sat.SvID, Sig: 0}.Name()
			row, ok := out[key]
			if !ok {
				continue
			}
			per := row.selectMeasurement(station.id, station.at, now, sat.Cn0)
			if per == nil {
				continue
			}
			if sat.NoStrength {
				per.Cn0DBHz = nil
			}
			if !sat.ProjectedSBF {
				used := sat.Used
				per.Used = &used
			}
			per.geometryWithheld = sat.NoGeometry
			if !sat.NoGeometry && sat.ElevDeg >= -90 && sat.ElevDeg <= 90 {
				elevation := float64(sat.ElevDeg)
				per.ElevDeg = &elevation
			}
			if sat.Extended {
				qi := sat.Quality
				per.QI = &qi
				if !sat.NoResidual {
					residual := float64(sat.PrResDM) / 10
					per.PrResM = &residual
				}
			}
			if (sat.Extended || sat.ProjectedSBF) && !sat.NoGeometry && sat.AziDeg >= 0 && sat.AziDeg < 360 {
				azimuth := float64(sat.AziDeg)
				per.AziDeg = &azimuth
			}
			out[key] = row
		}
	}

	// Geometry is derived from the configured surveyed installation and the
	// collector's ECEF solution, as documented in MATH.md §5.2. It supersedes
	// receiver-reported angles and also supplies az/el for MeasEpoch/RAWX
	// perrecv entries that have no NAV-SAT row.
	for key, row := range out {
		if row.XM == nil || row.YM == nil || row.ZM == nil || len(row.Perrecv) == 0 {
			continue
		}
		ellipsoid := physconst.WGS84
		if parameters, ok := physconst.For(gnss.GNSSID(row.GnssID)); ok {
			ellipsoid = parameters.Datum
		}
		sv := gnss.ECEF{X: *row.XM, Y: *row.YM, Z: *row.ZM}
		for id, per := range row.Perrecv {
			position, ok := positions[id]
			if !ok || per.geometryWithheld {
				continue
			}
			az, elev := geo.AzEl(sv, geo.Geodetic{Lat: geo.Rad(position.LatDeg), Lon: geo.Rad(position.LonDeg), Height: position.HeightM}, ellipsoid)
			azDeg, elevDeg := geo.Deg(az), geo.Deg(elev)
			if math.IsNaN(azDeg) || math.IsInf(azDeg, 0) || math.IsNaN(elevDeg) || math.IsInf(elevDeg, 0) {
				continue
			}
			per.AziDeg, per.ElevDeg = &azDeg, &elevDeg
		}
		out[key] = row
	}
}
