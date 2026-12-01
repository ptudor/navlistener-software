package state

import (
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/navlistener/internal/ingest"
)

type monitoringKey struct {
	system gnss.GNSSID
	sv     int
}

// SBF raw navigation pages provide reception evidence. Keep it separate from
// centrally decoded words, which also feed orbit, health and integrity checks.
func (s *Store) recordSBFWitness(page ingest.SBFNavigationPage, source string, at time.Time) {
	if at.IsZero() || !svIDInRange(page.System, page.SvID) || page.System == gnss.SBAS ||
		page.System == gnss.NavIC || (page.System == gnss.GLONASS && page.SvID > 24) {
		return
	}
	key := monitoringKey{page.System, page.SvID}
	s.monitoringMu.Lock()
	defer s.monitoringMu.Unlock()
	signal := Key{G: page.System, Sv: page.SvID, Sig: page.Signal}
	if at.After(s.sbfSignals[signal]) {
		s.sbfSignals[signal] = at
	}
	seen := s.monitoringRoster[key]
	if seen == nil {
		seen = make(map[string]time.Time)
		s.monitoringRoster[key] = seen
	}
	if at.After(seen[source]) {
		seen[source] = at
	}
}

func (s *Store) sbfSignalTimes() map[Key]time.Time {
	s.monitoringMu.Lock()
	defer s.monitoringMu.Unlock()
	return maps.Clone(s.sbfSignals)
}

// MonitoringSatellite reports observation evidence even before a complete
// ephemeris is assembled. Witnesses are distinct sources across all signals,
// never reference-file records. Source identities remain inside this audience.
// A position comes from a fresh broadcast ephemeris when one exists, otherwise
// from a decoded almanac, which also places satellites no station hears.
type MonitoringSatellite struct {
	Name           string      `json:"name"`
	GNSS           int         `json:"gnssid"`
	WitnessTimes   []int64     `json:"witness_times"`
	Position       *[3]float64 `json:"ecef_m,omitempty"`
	PositionSource string      `json:"position_source,omitempty"` // "ephemeris" or "almanac"
}

func (s *Store) MonitoringSatellites(now time.Time) []MonitoringSatellite {
	byName := map[string]*MonitoringSatellite{}
	witnesses := map[string]map[string]time.Time{}
	mergeWitnesses := func(name string, seen map[string]time.Time) {
		for id, at := range seen {
			if at.After(now) || now.Sub(at) > freshReceiverWindow || !at.After(witnesses[name][id]) {
				continue
			}
			if witnesses[name] == nil {
				witnesses[name] = make(map[string]time.Time)
			}
			witnesses[name][id] = at
		}
	}
	bestSig := map[string]int{}
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, st := range sh.m {
			if st.seenBy == nil {
				continue
			}
			name := fmt.Sprintf("%c%02d", st.key.G.Letter(), st.key.Sv)
			sv := byName[name]
			if sv == nil {
				sv = &MonitoringSatellite{Name: name, GNSS: int(st.key.G), WitnessTimes: []int64{}}
				byName[name] = sv
			}
			mergeWitnesses(name, st.seenBy)
			if sig, ok := bestSig[name]; !ok || st.key.Sig < sig {
				if st.havePos && !st.posAt.IsZero() && !st.posAt.After(now) && now.Sub(st.posAt) <= posStaleBound && finiteECEF(st.pos) && st.monitoringOrbitCurrent(now) {
					sv.Position = &[3]float64{st.pos.X, st.pos.Y, st.pos.Z}
					sv.PositionSource = "ephemeris"
					bestSig[name] = st.key.Sig
				}
			}
		}
		sh.mu.Unlock()
	}
	for _, a := range s.almanacPositions(now) {
		sv := byName[a.name]
		if sv == nil {
			sv = &MonitoringSatellite{Name: a.name, GNSS: int(a.g), WitnessTimes: []int64{}}
			byName[a.name] = sv
		}
		if sv.Position == nil {
			sv.Position = &[3]float64{a.pos.X, a.pos.Y, a.pos.Z}
			sv.PositionSource = "almanac"
		}
	}
	s.monitoringMu.Lock()
	for key, seen := range s.monitoringRoster {
		name := fmt.Sprintf("%c%02d", key.system.Letter(), key.sv)
		if byName[name] == nil {
			byName[name] = &MonitoringSatellite{Name: name, GNSS: int(key.system), WitnessTimes: []int64{}}
		}
		mergeWitnesses(name, seen)
	}
	s.monitoringMu.Unlock()
	out := make([]MonitoringSatellite, 0, len(byName))
	for name, sv := range byName {
		for _, at := range witnesses[name] {
			sv.WitnessTimes = append(sv.WitnessTimes, at.Unix())
		}
		sort.Slice(sv.WitnessTimes, func(i, j int) bool { return sv.WitnessTimes[i] > sv.WitnessTimes[j] })
		out = append(out, *sv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// monitoringOrbitCurrent checks orbital content, not its latest reception or
// propagation time. An unhealthy satellite can keep broadcasting an old set.
// Use the reference catalogue's conservative fit windows for local geometry;
// the diagnostic feeds retain the old set and its health/age evidence. Missing
// local geometry can still fall back to an almanac or the independent reference.
func (st *svState) monitoringOrbitCurrent(now time.Time) bool {
	if st.haveGloEph {
		if st.gloTbAt.IsZero() || st.gloTbAt.After(now) || !st.posOrbitAt.Equal(st.gloTbAt) {
			return false
		}
		age := gnsstime.EphAgeDay(gloTOD(st.gloTbAt), st.gloEph.Tb) + now.Sub(st.gloTbAt).Seconds()
		return finite(age) && age >= -15*60 && age <= 30*60
	}
	// Toe is week-relative. Without a validated broadcast week, a set from a
	// different week can alias into the current fit window.
	if !st.haveEph || st.ephAt.IsZero() || st.ephAt.After(now) || !st.haveWN || st.wnMismatch ||
		!st.posOrbitAt.Equal(st.ephAt) || st.posIOD != st.iod {
		return false
	}
	// Unwrap once at assembly, then advance monotonically. Reducing against
	// now would make a week-old orbit appear current again at the next rollover.
	age := gnsstime.EphAge(towFor(st.key.G, st.ephAt), st.eph.Toe) + now.Sub(st.ephAt).Seconds()
	return finite(age) && age >= -2*60*60 && age <= 4*60*60
}
