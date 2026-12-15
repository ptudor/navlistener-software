package state

import (
	"fmt"
	"time"

	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
)

// Station integrity assurance (docs/proposals/STATION-ASSURANCE.md). Each station's
// receiver solutions, clock and status, board pulse timing, NAV-SAT fits and MON-RF
// or Septentrio front-end reports feed one integrity.Station, which filters, holds
// and fuses its checks.
// FeedStationIntegrity serves the assessments to the observers feed and the
// detector. All of it is guarded by rfMu, with the other station-scoped state.

// IntegrityConfig is a validated operating profile and the configured
// installations, by station id. It is immutable, so every store can share one.
type IntegrityConfig struct {
	profile  integrity.Profile
	stations map[string]integrity.StationProfile
}

// NewIntegrityConfig validates a profile and installations into a shareable config.
func NewIntegrityConfig(profile integrity.Profile, stations map[string]integrity.StationProfile) (*IntegrityConfig, error) {
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	copied := make(map[string]integrity.StationProfile, len(stations))
	for id, sp := range stations {
		sp = sp.Clone()
		if err := sp.Validate(); err != nil {
			return nil, fmt.Errorf("integrity station %s: %w", id, err)
		}
		copied[id] = sp
	}
	return &IntegrityConfig{profile: profile, stations: copied}, nil
}

const (
	// integrityEvictAfter drops a station's checks after this long without input,
	// bounding memory for stations that have gone away; a returning station
	// starts its checks afresh.
	integrityEvictAfter = time.Hour
	// maxIntegrityStations bounds evaluators like the board map; authenticated
	// station identifiers are bounded independently of report size.
	maxIntegrityStations = 10000
	// statusPreferredFor is how long an epoch-rate receiver status block
	// supersedes the low-rate spoofing state in board reports.
	statusPreferredFor = 5 * time.Minute
	// baselineArrivalSkew bounds how far apart two matched epochs may arrive, so an
	// epoch from another week cannot match on time of week alone.
	baselineArrivalSkew = 30 * time.Second
	// baselineRecent retains every expected 1 Hz epoch across the inclusive
	// arrival-skew bound, even when the current epoch arrives before its partner.
	baselineRecent = int(baselineArrivalSkew/time.Second) + 1
)

type integrityStation struct {
	eval        *integrity.Station
	lastInput   time.Time
	lastStatus  time.Time
	navStatus   receiverTrack
	statusOrder sampleOrder
	// recent holds a paired station's latest accepted solutions, oldest first.
	recent []integrity.Solution
	// fix is the latest valid 3D position, for neighbour matching only; it is
	// never served.
	fix   integrity.Surveyed
	fixAt time.Time
	// pressure retains qualified, station-local samples for the regional
	// tendency comparison. It is bounded by the barometric profile.
	pressure        []integrity.PressureObservation
	pressureSession string
}

// StationConfigHash is the configuration hash a station's assessments carry under
// this configuration (integrity.ConfigHash), for tools that report it.
func (c *IntegrityConfig) StationConfigHash(id string) (string, error) {
	eval, err := integrity.NewStation(c.profile, c.stations[id])
	if err != nil {
		return "", err
	}
	return eval.ConfigHash(), nil
}

// SetIntegrity installs an integrity configuration. Per-station state evaluated
// under any previous configuration is discarded. A store with no configuration
// evaluates every station with the default profile and no installation profile.
func (s *Store) SetIntegrity(cfg *IntegrityConfig) {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	s.integrityCfg = cfg
	s.integrity = make(map[string]*integrityStation)
	s.neighbours = neighbourEvidence{} // locations and profiles may have changed
}

// integrityFor returns a station's evaluator, creating it on first input. It returns
// nil at the station ceiling. The caller holds rfMu.
func (s *Store) integrityFor(id string, at time.Time) *integrityStation {
	st := s.integrity[id]
	if st == nil {
		if len(s.integrity) >= maxIntegrityStations {
			return nil
		}
		profile, stationProfile := integrity.DefaultProfile(), integrity.StationProfile{}
		if s.integrityCfg != nil {
			profile, stationProfile = s.integrityCfg.profile, s.integrityCfg.stations[id]
		}
		eval, err := integrity.NewStation(profile, stationProfile)
		if err != nil {
			// NewIntegrityConfig validated both profiles, and the defaults are
			// covered by tests: this is unreachable without a programming error.
			panic(fmt.Sprintf("state: integrity station %s: %v", id, err))
		}
		st = &integrityStation{eval: eval}
		s.integrity[id] = st
	}
	if at.After(st.lastInput) {
		st.lastInput = at
	}
	return st
}

// applySolution handles any restart, then position and UTC before the clock
// so its evaluation sees the fix state from this epoch.
func (s *Store) applySolution(f *ingest.RawFrame) {
	if f.Source == "" {
		return
	}
	recv := f.LocalRecv()
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	st := s.integrityFor(f.Source, recv)
	if st == nil {
		return
	}
	sol := f.Solution
	// Establish restart and ordering before this epoch's position and clock.
	if status := sol.Status; status != nil {
		prior := st.statusOrder.session
		if st.statusOrder.accept(f, false) {
			st.navStatus.observeAt(f, "receiver_nav_status", NAVStatusIndication(status), true)
			st.lastStatus = recv
			st.eval.ApplyStatus(integrity.ReceiverStatus{
				Received: recv, SpoofState: int(status.SpoofState), SinceStartMS: status.SinceStart, HaveStart: true,
				NewSession: prior != "" && f.Session != "" && prior != f.Session,
			})
		}
	}
	if p := sol.PVT; p != nil {
		in := integrity.Solution{
			Received: recv, TOW: p.TOWMS,
			FixType: int(p.FixType), FixOK: p.FixFlags&ingest.FixFlagOK != 0,
			InvalidLLH: p.PosFlags&ingest.PosFlagInvalidLLH != 0, NumSV: int(p.NumSV),
			LatDeg: float64(p.LatE7) / 1e7, LonDeg: float64(p.LonE7) / 1e7, HeightM: float64(p.HeightMM) / 1e3,
			HAccM: float64(p.HAccMM) / 1e3, VAccM: float64(p.VAccMM) / 1e3,
			VelN: float64(p.VelNMMS) / 1e3, VelE: float64(p.VelEMMS) / 1e3, VelD: float64(p.VelDMMS) / 1e3,
			SAccMPS: float64(p.SAccMMS) / 1e3,
		}
		in.UTC, in.UTCValid = p.UTC()
		in.HostStamp, in.HostStampLocal = utcReference(f)
		if st.eval.ApplySolution(in) {
			s.integrityBaseline(f.Source, st, in)
			if in.Usable3D() {
				st.fix, st.fixAt = integrity.Surveyed{LatDeg: in.LatDeg, LonDeg: in.LonDeg, HeightM: in.HeightM}, recv
			}
		}
	}
	if c := sol.Clock; c != nil {
		st.eval.ApplyClock(integrity.ClockSample{
			Received: recv, TOW: c.TOWMS, BiasNs: float64(c.BiasNS), DriftNsPerS: float64(c.DriftNSS),
			TAccNs: float64(c.TAccNS), FAccPsPerS: float64(c.FAccPSS),
		})
	}

}

// utcReferenceLiveBound is how far behind the collector's receipt clock a frame's
// reception stamp may be for the frame to count as live (no spool backlog): within
// it the collector's own clock is the UTC reference. utcReferenceStampLead is how
// far ahead of the receipt clock a stamp may run before it is distrusted
// altogether; a backlog only makes stamps older, so a stamp further ahead than
// transport latency is a clock error at the observer.
const (
	utcReferenceLiveBound = 2 * time.Second
	utcReferenceStampLead = time.Second
)

// utcReference chooses the independent wall-clock reference the utc_offset check
// measures the receiver's UTC against, and reports whether it is the collector's
// own clock. The observer's stamp was taken as the reference whenever the push
// path had accepted it, but an observer stamps from its free-running clock once
// NTP has synced once, so an NTP outage of a day lets a crystal drift past the 2 s
// and 5 s bands and a healthy receiver votes a time-reference fault — a physics
// domain, one spoofing_suspected quorum member. For a frame received live the
// collector's receipt clock is the better reference (transport latency is
// milliseconds against 2 s bands); the observer's stamp is used only for a
// replayed frame, whose receipt time says nothing about the record's UTC; a stamp
// ahead of the receipt clock is impossible for a genuine record and leaves the
// check without a reference (no_host_stamp). A dial frame's Recv is already this
// host's clock. The push wire format and the replay horizon are untouched.
func utcReference(f *ingest.RawFrame) (stamp time.Time, local bool) {
	if f.RecvLocal.IsZero() {
		return f.Recv, true // dial connection: Recv is this host's clock
	}
	if !f.RecvStamped {
		return time.Time{}, false // arrival time may include spool backlog
	}
	lag := f.RecvLocal.Sub(f.Recv)
	switch {
	case lag < -utcReferenceStampLead:
		return time.Time{}, false // the observer's clock runs ahead: untrustworthy
	case lag <= utcReferenceLiveBound:
		return f.RecvLocal, true // live: the collector's own clock
	default:
		if f.Solution != nil && f.Solution.StampSource != 0 && f.Solution.StampSource != ingest.StampNetwork && f.Solution.StampSource != ingest.StampFactory {
			return time.Time{}, false
		}
		return f.Recv, false // replayed: only the observer's stamp knows the instant
	}
}

// integrityBaseline matches an accepted solution of a paired station with its
// partner's solution for the same epoch and evaluates the pair for both stations,
// once: when the second of the two epochs arrives. Only stations that name each other
// are paired. The caller holds rfMu.
func (s *Store) integrityBaseline(id string, st *integrityStation, sol integrity.Solution) {
	if s.integrityCfg == nil || s.integrityCfg.stations[id].Baseline == nil {
		return
	}
	st.recent = append(st.recent, sol)
	if len(st.recent) > baselineRecent {
		st.recent = st.recent[len(st.recent)-baselineRecent:]
	}
	partnerID := s.integrityCfg.stations[id].Baseline.Partner
	if back := s.integrityCfg.stations[partnerID].Baseline; back == nil || back.Partner != id {
		return
	}
	partner := s.integrity[partnerID]
	if partner == nil {
		return
	}
	maxSkew := s.integrityCfg.profile.Baseline.MaxEpochSkew
	for i := len(partner.recent) - 1; i >= 0; i-- {
		p := partner.recent[i]
		apart := sol.Received.Sub(p.Received)
		if apart > baselineArrivalSkew || apart < -baselineArrivalSkew || integrity.EpochSkew(sol.TOW, p.TOW) > maxSkew {
			continue
		}
		at := sol.Received
		if p.Received.After(at) {
			at = p.Received
		}
		st.eval.ApplyBaseline(sol, p, at)
		partner.eval.ApplyBaseline(p, sol, at)
		return
	}
}

// integrityRF folds a MON-RF, NAV-SAT or Septentrio ReceiverStatus update into the
// station's checks after applyRF has refreshed the baselines and fits. The caller
// holds rfMu.
func (s *Store) integrityRF(st *rfStation, f *ingest.RawFrame, recv time.Time, newList, accepted bool) {
	is := s.integrityFor(st.id, recv)
	if is == nil {
		return
	}
	if accepted {
		sample := integrity.RFSample{Received: recv, Cn0Drop: s.cn0DropCorroboration(st, recv)}
		if st.departed(recv) {
			// The candidate set built by the latest tick (or by the first departed
			// frame since it) answers every departed station's frame for the next
			// few seconds; one O(N) pass per neighbourEvidenceReuse, not per frame.
			_, sample.Neighbours = s.interferingNeighbours(st.id, recv, s.neighbourCandidates(recv, neighbourEvidenceReuse))
		}
		for _, b := range st.bands {
			if recv.Sub(b.lastSeen) > rfStaleAfter {
				continue
			}
			band := integrity.RFBand{Block: b.block, CWSuppress: b.cwSuppress, JamState: b.jamState, AntStatus: b.antStatus}
			if dep, ok := b.departure(); ok {
				band.Departure = &dep
			}
			sample.Bands = append(sample.Bands, band)
		}
		for _, e := range st.frontEnds {
			if recv.Sub(e.lastSeen) > rfStaleAfter {
				continue
			}
			end := integrity.RFFrontEnd{ID: int(e.id)}
			if dep, ok := e.departure(); ok {
				end.Departure = &dep
			}
			sample.FrontEnds = append(sample.FrontEnds, end)
		}
		is.eval.ApplyRF(sample)
	}
	if newList && len(f.RF.Sats) > 0 {
		fit := integrity.Cn0Fit{Received: recv, Mean: st.cn0Mean, ResidVar: st.cn0Resid, NumSats: st.cn0NumSats,
			PerConstellation: make(map[int]integrity.Cn0Group, len(st.cn0ByGNSS))}
		for id, g := range st.cn0ByGNSS {
			fit.PerConstellation[id] = integrity.Cn0Group{Mean: g.Mean, ResidVar: g.Resid, NumSats: g.NumSats}
		}
		is.eval.ApplyCn0(fit)
		snap := integrity.Cn0Snapshot{Received: recv, Signals: make([]integrity.Cn0Signal, len(f.RF.Sats))}
		for i, sat := range f.RF.Sats {
			snap.Signals[i] = integrity.Cn0Signal{GnssID: sat.GnssID, SvID: sat.SvID, Cn0: sat.Cn0, Used: sat.Used,
				Quality: sat.Quality, HaveQuality: sat.Extended}
		}
		is.eval.ApplyCn0Snapshot(snap)
		if served, _ := is.eval.Served(integrity.CheckCn0Drop, recv); degradedState(served) {
			st.cn0DropAt = recv
		}
		// The raw verdict of this very snapshot, before the filter and the
		// recovery hold: the instant a drop was actually seen, for the
		// neighbour window (interferenceEvidence).
		if state, at, ok := is.eval.LastEvaluation(integrity.CheckCn0Drop); ok && degradedState(state) && at.Equal(recv) {
			st.cn0DropEvalAt = at
		}
	}
}

// degradedState reports an inconsistent or unassured served state.
func degradedState(s integrity.State) bool {
	return s == integrity.Inconsistent || s == integrity.Unassured
}

// integrityBoard folds an accepted board report: environmental instrumentation,
// pulse timing, and the receiver's spoofing state when no epoch-rate status block is
// arriving. The caller holds rfMu.
func (s *Store) integrityBoard(f *ingest.RawFrame, recv time.Time) {
	d := f.Details
	environment, hasEnvironment := integrityEnvironment(d, recv)
	environment.Session = f.Session
	if !hasEnvironment && d.Timing == nil && d.Receiver == nil {
		return
	}
	st := s.integrityFor(f.Source, recv)
	if st == nil {
		return
	}
	if hasEnvironment {
		health := st.eval.ApplyEnvironment(environment)
		s.integrityPressure(f.Source, st, environment, health)
	}
	if t := d.Timing; t != nil {
		st.eval.ApplyTiming(integrity.TimingSample{
			Received: recv, UptimeMS: d.UptimeMS, PhaseNs: t.PhaseNS,
			RTCRunning: t.RTCState == "enabled_1hz", RTCTrim: t.RTCTrim,
		})
	}
	if r := d.Receiver; r != nil && recv.Sub(st.lastStatus) > statusPreferredFor {
		st.eval.ApplyStatus(integrity.ReceiverStatus{Received: recv, SpoofState: int(r.Spoofing)})
	}
}

// integrityEnvironment maps every environmental or hardware-temperature channel
// without collapsing its identity or physical location. An ObserverDetails record
// containing none of these channels is not an environmental sample: separately
// paced timing/network records must not refresh environmental staleness.
func integrityEnvironment(d *ingest.ObserverDetails, recv time.Time) (integrity.EnvironmentSample, bool) {
	sample := integrity.EnvironmentSample{Received: recv, UptimeMS: d.UptimeMS}
	if d.Heater != nil {
		sample.HeaterActive = d.Heater.State != "normal"
	}
	if e := d.Environment; e != nil {
		mcp := integrity.EnvironmentalReading{Name: "mcp9808", Location: integrity.SensorEnclosure,
			ExpectedTemperature: true, Ready: e.ReadyMask&1 != 0, TemperatureC: e.MCP9808C}
		sample.Readings = append(sample.Readings, mcp)

		hdcExpected := d.HumiditySensor == "hdc2080" || d.HumiditySensor == "hdc2022" ||
			d.HumiditySensor == "conflicting" || e.ReadyMask&2 != 0 || e.HDC2080C != nil || e.HumidityPercent != nil
		if hdcExpected {
			sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
				Name: "hdc", Location: integrity.SensorEnclosure, ExpectedTemperature: true, ExpectedHumidity: true,
				Ready: e.ReadyMask&2 != 0, Fault: d.HumiditySensor == "conflicting",
				TemperatureC: e.HDC2080C, HumidityPercent: e.HumidityPercent,
			})
		}

		pressureExpected := d.PressureSensor == "bmp388" || d.PressureSensor == "bmp384" ||
			d.PressureSensor == "bmp580" || d.PressureSensor == "bmp581" || d.PressureSensor == "conflicting" ||
			e.ReadyMask&4 != 0 || e.BMP3C != nil || e.PressurePa != nil
		if pressureExpected {
			name := d.PressureSensor
			if name == "" || name == "conflicting" {
				name = "bosch_barometer"
			}
			sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
				Name: name, Location: integrity.SensorEnclosure, ExpectedTemperature: true, ExpectedPressure: true,
				Ready: e.ReadyMask&4 != 0, Fault: d.PressureSensor == "conflicting",
				TemperatureC: e.BMP3C, PressurePa: uint32Float(e.PressurePa),
			})
		}
	}
	if b := d.Barometer; b != nil {
		sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
			Name: "ms5607", Location: integrity.SensorEnclosure, ExpectedTemperature: true, ExpectedPressure: true,
			Ready: b.State == "ready", Fault: b.State == "calibration_rejected", ExtendedPressure: b.ExtendedRange,
			TemperatureC: b.TemperatureC, PressurePa: uint32Float(b.PressurePa),
		})
	}
	if h := d.SHT3x; h != nil {
		sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
			Name: "sht3x", Location: integrity.SensorEnclosure, ExpectedTemperature: true, ExpectedHumidity: true,
			Ready: h.State == "ready", TemperatureC: h.TemperatureC, HumidityPercent: h.HumidityPercent,
		})
	}
	if h := d.HIH8121; h != nil {
		sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
			Name: "hih8121", Location: integrity.SensorEnclosure, ExpectedTemperature: true, ExpectedHumidity: true,
			Ready: h.State == "answering" && h.Status == "fresh", TemperatureC: h.TemperatureC, HumidityPercent: h.HumidityPercent,
		})
	}
	if r := d.Regulator; r != nil {
		sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
			Name: "regulator_spreader", Location: integrity.SensorRegulator, ExpectedTemperature: true,
			Ready: r.State == "ready", TemperatureC: r.SpreaderC,
		})
	}
	if r := d.RTCTemperature; r != nil {
		sample.Readings = append(sample.Readings, integrity.EnvironmentalReading{
			Name: "rtc", Location: integrity.SensorRTC, ExpectedTemperature: true,
			Ready: r.State == "answering", TemperatureC: r.TemperatureC,
		})
	}
	return sample, len(sample.Readings) > 0 || d.Heater != nil
}

func uint32Float(value *uint32) *float64 {
	if value == nil {
		return nil
	}
	v := float64(*value)
	return &v
}

// FeedStationIntegrity returns each station's assessment as of now, evicting
// stations without input for integrityEvictAfter.
func (s *Store) FeedStationIntegrity(now time.Time) map[string]integrity.Assessment {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := make(map[string]integrity.Assessment, len(s.integrity))
	for id, st := range s.integrity {
		if now.Sub(st.lastInput) > integrityEvictAfter {
			delete(s.integrity, id)
			continue
		}
		out[id] = st.eval.Assess(now)
	}
	return out
}
