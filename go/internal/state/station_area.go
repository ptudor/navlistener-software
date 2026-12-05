package state

import (
	"encoding/binary"
	"math"
	"slices"
	"time"

	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
)

// AcceptedMobileFix checks the private evaluator immediately after applying the
// frame. Only the eligibility decision crosses into the public presentation path.
func (s *Store) AcceptedMobileFix(f *ingest.RawFrame) bool {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if s.integrityCfg == nil || s.integrityCfg.stations[f.Source].Mode != integrity.ModeMobile {
		return false
	}
	st := s.integrity[f.Source]
	if st == nil || !st.fixAt.Equal(f.LocalRecv()) || (f.Solution.Status != nil && f.Solution.Status.SpoofState >= 2) {
		return false
	}
	v := st.eval.Fused()
	return !v.SpoofingIndicated && !slices.Contains(v.UnassuredDomains, integrity.DomainPosition)
}

const areaMaxAge = 10 * time.Minute

type mapCell struct{ lat, lon float64 }

type stationArea struct {
	cell, candidate        mapCell
	confirmed, last, since time.Time
	tow                    uint32
	count                  int
}

// update works with rounded cell centers. The 50 m edge margin keeps an antenna
// on a workbench near a boundary from switching cells as its fix wanders.
func (a *stationArea) update(lat, lon float64, tow uint32, at time.Time) {
	const week = 7 * 24 * 60 * 60 * 1000
	if !at.After(a.last) || tow >= week {
		return
	}
	gap := at.Sub(a.last)
	if gap <= 15*time.Second {
		step := (int64(tow) - int64(a.tow) + week) % week
		if step == 0 || step > week/2 {
			return
		}
	} else {
		a.count = 0
	}
	a.last, a.tow = at, tow
	if !a.confirmed.IsZero() && at.Sub(a.confirmed) <= areaMaxAge {
		const margin = 50.0 / 111000
		dlon := math.Abs(math.Remainder(lon-a.cell.lon, 360))
		if math.Abs(lat-a.cell.lat) <= 0.05+margin && (dlon-0.05)*math.Cos(lat*math.Pi/180) <= margin {
			a.confirmed, a.count = at, 0
			return
		}
	}
	c := mapCell{roundCoordinate(lat, 0.1), roundCoordinate(lon, 0.1)}
	if c.lon == 180 {
		c.lon = -180
	}
	if a.count == 0 || c != a.candidate {
		a.candidate, a.since, a.count = c, at, 0
	}
	a.count++
	if a.count >= 3 && at.Sub(a.since) >= 2*time.Second {
		a.cell, a.confirmed, a.count = c, at, 0
	}
}

// RecordDerivedPosition receives only admitted live fixes from the mobile
// evaluator. Public state retains cell centers and observation times only.
func (s *Store) RecordDerivedPosition(f *ingest.RawFrame) {
	c, err := f.Observer.Normalize()
	if err != nil || !c.PublicAttributed() || c.ObserverID != f.Source {
		return
	}
	p := f.Solution.PVT
	at := f.ObservationTime()
	if at.IsZero() || math.Abs(math.Remainder(float64(p.TOWMS)/1000-gpsTOW(at), 604800)) > ingest.LiveMaxAge.Seconds() {
		return
	}
	if fixUTC, valid := p.UTC(); valid && at.Sub(fixUTC).Abs() > ingest.LiveMaxAge {
		return
	}
	if f.MsgType == ingest.SBFPVTGeodeticBlock {
		week, _ := gnsstime.WeekAt(gnsstime.SysGPS, float64(at.Unix()), float64(gpsUTCOffset))
		// Allow the adjacent week at rollover only when the full epoch is fresh.
		if len(f.Bytes) < 6 || math.Abs(float64(int(binary.LittleEndian.Uint16(f.Bytes[4:]))-week)*604800+float64(p.TOWMS)/1000-gpsTOW(at)) > ingest.LiveMaxAge.Seconds() {
			return
		}
	}
	if p.FixType != 3 || p.FixFlags&ingest.FixFlagOK == 0 || p.PosFlags&ingest.PosFlagInvalidLLH != 0 ||
		p.NumSV < 4 || p.HAccMM == 0 || p.HAccMM > 25000 || p.LatE7 < -900000000 || p.LatE7 > 900000000 || p.LonE7 < -1800000000 || p.LonE7 > 1800000000 {
		return
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	if !s.publicStations.profiles[f.Source].DerivedLocation {
		return
	}
	a := s.publicStations.locations[f.Source]
	a.update(float64(p.LatE7)/1e7, float64(p.LonE7)/1e7, p.TOWMS, at)
	s.publicStations.locations[f.Source] = a
}
