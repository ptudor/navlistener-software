package state

import (
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
)

// PNT-defense Tier-0 (docs/DEFENSE-PNT.md): the collector turns the RF-environment
// telemetry the fleet's receivers already produce (MON-RF/MON-HW AGC + jamming, a
// Septentrio receiver's per-front-end AGC gain, NAV-SAT C/N₀ + elevation) into
// per-station detection metrics — jamming departures from a
// learned baseline and the C/N₀-vs-elevation spoofing gate. The metrics are computed
// here (like the SV integrity signals); the debounced detector classifies them into
// station-scoped events (internal/detect). Thresholds are observational in v1 — we
// publish the metrics and learn per-station quiet-time baselines; alerting stays
// conservative until real distributions exist (docs/DEFENSE-PNT.md §4).

// The AGC baseline (docs/DEFENSE-PNT.md §2) is each band's clear-sky level: the median
// of per-minute AGC medians over agcBaselineWindow. A sample further than agcLearnBand
// from the baseline is measured but not learned, so a jammer's departure cannot poison
// the baseline it is measured against. No baseline is served until agcWarmupMinutes of
// quiet minutes exist, so a station is never measured against its first sample. Once
// established, the baseline moves at most agcDriftPerHour, so a jammer that ramps up
// more slowly than the learn band still cannot drag it along. A band persistently
// quieter than its baseline (gain above it by more than the learn band) for
// agcRelearnAfter learned its baseline under interference; it starts learning again.
//
// A departure that lasts is the station's new normal in the end. A band that has sat
// below its baseline without a break for the profile's BaselineRelearnAfter (a day by
// default) starts learning again at the level it holds, so a changed antenna or a
// repair nobody announced does not leave the station degraded for good; the
// departure is reported for all of that time first. A profile that sets no hold never
// learns a gain cut, and it stays until the station's baselines are discarded.
//
// Either hold is of watched time (awayRun): the band has to be seen away from its
// baseline for that long. Time in which it went unreported counts for nothing, so a
// station that falls silent while it is away does not come back healed.
const (
	agcLearnBand        = 400 // AGC counts; departures beyond this don't update the baseline
	agcMinuteMinSamples = 3   // a minute needs this many quiet samples to count
	agcMinuteMaxSamples = 600 // bound on one minute's samples (UBX MON-RF is 1 Hz by default)
	agcWarmupMinutes    = 10
	agcBaselineWindow   = 6 * time.Hour
	agcDriftPerHour     = 150.0 // AGC counts
	agcRelearnAfter     = 15 * time.Minute
	// agcRestoreMaxAge bounds how old a checkpointed baseline may be when restored.
	agcRestoreMaxAge = 24 * time.Hour
	// A Septentrio front end reports its AGC gain in whole dB (SBF ReceiverStatus)
	// where a u-blox band reports a count, so its baseline is learned by the same
	// rules on a dB scale: the learn band is half the departure that makes a front end
	// interference-suspect (integrity.DefaultGainDepartureDB), and the drift bound
	// keeps the proportion to it that the AGC bound keeps to its own departure.
	gainLearnBandDB    = 2.0
	gainDriftDBPerHour = 0.75
	// baselineRelearnNotice is how long a station, and the band or front end it
	// happened to, stays marked after a baseline was learned again at a level that
	// had held. The departure was reported while it lasted and its event has cleared;
	// the mark gives an operator who missed both two days to see that this station's
	// normal has moved.
	baselineRelearnNotice = 48 * time.Hour
	// rfStaleAfter is THE staleness operating point for station-scoped feeds —
	// and, through the feed.go alias `sbasStaleAfter = rfStaleAfter`, for the
	// served SBAS feed as well. two other constants are pinned to this
	// value and neither is reachable from here by grep, so retuning it silently
	// desynchronizes them:
	//   - state.sbasStaleAfter (feed.go) — the alias; moves automatically.
	//   - detect.SBASSilentThreshold (300.0 s) — a duplicated literal that does
	//     NOT move (detect depends on state, not the reverse, so it cannot
	//     import this). It exists so sbas_lost confirms one debounce after the
	//     PRN leaves the served feed; if the two diverge, either a PRN vanishes
	//     from the feed with no darkness event, or the event fires while the
	//     feed still serves it.
	// Retune all three together, or state the divergence deliberately.
	rfStaleAfter = 5 * time.Minute
	cn0MinSats   = 5 // fewest tracked SVs before the C/N₀-vs-elevation gate is meaningful
	// lockedQuality is the receiver quality indicator (u-blox scale) from which a
	// satellite counts as locked: 4 is code locked and time synchronized, the
	// integrity cn0_drop check's own gate.
	lockedQuality = 4
)

// baselineRules are the operating points of the baseline learner that differ between
// a u-blox band and a Septentrio front end; every other rule is shared.
type baselineRules struct {
	learnBand    float64 // a sample further than this from the baseline is measured, not learned
	driftPerHour float64 // the most an established baseline moves in an hour
	// relearnRise and relearnCut are how long a level above or below the baseline must
	// be watched there, without a sample back inside the band, before learning starts
	// again at it; zero never.
	relearnRise, relearnCut time.Duration
}

// bandRules are a u-blox band's: counts, the fifteen-minute rule for a band above
// its baseline, and the profile's hold for one below it. A band above its baseline
// raises nothing, and a baseline learned under interference would hide later jamming,
// so that side keeps its short rule whatever the profile says.
func (s *Store) bandRules() baselineRules {
	return baselineRules{learnBand: agcLearnBand, driftPerHour: agcDriftPerHour,
		relearnRise: agcRelearnAfter, relearnCut: s.agcProfile().BaselineRelearnAfter}
}

// frontEndRules are a Septentrio front end's: dB, and the profile's hold either way.
// A risen gain is reported, and is the only sign of a lost antenna, so it is held as
// long as a cut is: an antenna unplugged for an hour comes back to the baseline it
// left, where a short rule would have learned the unplugged level and then read the
// reconnection as a gain collapse.
func (s *Store) frontEndRules() baselineRules {
	hold := s.agcProfile().BaselineRelearnAfter
	return baselineRules{learnBand: gainLearnBandDB, driftPerHour: gainDriftDBPerHour, relearnRise: hold, relearnCut: hold}
}

// defaultAGCProfile is the standard agc operating profile, for a store with no
// integrity configuration.
var defaultAGCProfile = integrity.DefaultProfile().AGC

// agcProfile is the configured agc operating profile, or the standard one. The caller
// holds rfMu.
func (s *Store) agcProfile() integrity.AGCProfile {
	if s.integrityCfg != nil {
		return s.integrityCfg.profile.AGC
	}
	return defaultAGCProfile
}

// rfBand is one RF path's learned state at a station: the latest receiver numbers plus
// the quiet-time AGC baseline.
type rfBand struct {
	order                            sampleOrder
	block                            int
	agc, noise, cwSuppress, jamState int
	antStatus                        int
	lastSeen                         time.Time
	// departedSince starts the current run at or beyond the jamming AGC departure;
	// zero while the band is within it or has no baseline.
	departedSince time.Time
	agcBaseline
}

// departure is the band's AGC below its learned baseline; ok is false while no
// baseline is learned.
func (b *rfBand) departure() (dep float64, ok bool) {
	if !b.haveBaseline {
		return 0, false
	}
	return b.baseline - float64(b.agc), true
}

// rfFrontEnd is one Septentrio front end's learned state at a station: the latest AGC
// state the receiver reported for it, and its quiet-time gain baseline in dB.
type rfFrontEnd struct {
	order    sampleOrder
	id       uint8 // FrontEndID: front-end code and antenna
	locked   bool  // the latest report had a gain (the front end's PLL was locked)
	gainDB   int   // the latest gain; meaningful only while locked
	variance *int
	blanked  int
	lastSeen time.Time
	// cutSince starts the current run at or beyond the gain-cut departure; zero while
	// the front end is within it, unlocked or has no baseline.
	cutSince time.Time
	agcBaseline
}

// departure is the front end's gain below its learned baseline in dB: positive when the
// receiver has turned its gain down (more power arriving), negative when it has turned
// it up (less). ok is false while no baseline is learned or the front end is unlocked.
func (e *rfFrontEnd) departure() (dep float64, ok bool) {
	if !e.haveBaseline || !e.locked {
		return 0, false
	}
	return e.baseline - float64(e.gainDB), true
}

// AGCMinute is one completed minute's median of quiet AGC samples.
type AGCMinute struct {
	Start  time.Time `json:"start"`
	Median float64   `json:"median"`
}

// agcBaseline learns one band's clear-sky AGC level (see the constants above).
type agcBaseline struct {
	baseline     float64
	haveBaseline bool
	baselineAt   time.Time   // when the baseline was last moved
	minutes      []AGCMinute // completed minutes within agcBaselineWindow, oldest first
	minuteStart  time.Time
	current      []int   // quiet samples of the minute in progress
	away         awayRun // the run the level is holding beyond the learn band, if any
	// relearnedAt is when a level that had held made learning start again here, and
	// relearnedFrom the baseline it replaced; relearnedAt is zero for a baseline that
	// was only ever learned from quiet.
	relearnedAt   time.Time
	relearnedFrom float64
}

// awayRun is a run of samples beyond the learn band on one side of the baseline, with
// none back inside it or on the other side. It is how a level is found to have held.
type awayRun struct {
	side int8          // -1 below the baseline (a gain cut), +1 above it, 0 no run
	seen time.Time     // the run's latest sample; zero for a run restored from a checkpoint
	held time.Duration // how long the level has been watched there
}

// extend takes a sample at at, beyond the learn band on the given side, into the run
// and returns how long the level has now been watched there. Only the time between two
// samples no further apart than rfStaleAfter is watched time: over a longer silence
// nobody saw what the level was, so it adds nothing, though it does not end the run.
func (r *awayRun) extend(at time.Time, side int8) time.Duration {
	if r.side != side {
		*r = awayRun{side: side, seen: at}
		return 0
	}
	if gap := at.Sub(r.seen); gap > 0 {
		if gap <= rfStaleAfter {
			r.held += gap
		}
		r.seen = at
	}
	return r.held
}

// relearned reports the baseline's relearn for the read model, while it is within the
// notice: when it happened, in epoch seconds, and the departure that was accepted (the
// baseline it replaced less this one, positive for a gain cut), nil until this
// baseline is established.
func (b *agcBaseline) relearned(now time.Time) (at *int64, accepted *float64) {
	if b.relearnedAt.IsZero() || b.relearnedAt.After(now) || now.Sub(b.relearnedAt) > baselineRelearnNotice {
		return nil, nil
	}
	unix := b.relearnedAt.Unix()
	if b.haveBaseline {
		moved := b.relearnedFrom - b.baseline
		accepted = &moved
	}
	return &unix, accepted
}

// rfStation is one observer's RF-environment state: per-band front-end state and the
// derived C/N₀-vs-elevation residual (the spoofing gate).
type rfStation struct {
	interference, authenticity receiverTrack
	id                         string
	lastSeen                   time.Time
	bands                      map[int]*rfBand
	// frontEnds are a Septentrio receiver's front ends, by FrontEndID. A station has
	// bands or front ends, by its receiver.
	frontEnds       map[uint8]*rfFrontEnd
	rfStatus        *RFReading[ingest.SBFRFStatus]
	security        *RFReading[ingest.SignalSecurity]
	securityLog     *RFReading[[]ingest.SecurityEvent]
	highSensitivity *RFReading[bool]
	spectra         map[byte]*RFReading[ingest.RFSpectrum]
	sweepAt         time.Time

	haveCn0     bool
	cn0Mean     float64
	cn0Resid    float64 // variance of C/N₀ after removing the elevation trend
	cn0NumSats  int
	cn0ByGNSS   map[int]Cn0Stats
	cn0LastSeen time.Time // last NAV-SAT sample; ages the spoof gate independently of MON-RF
	cn0DropAt   time.Time // last NAV-SAT at which the cn0_drop check served a drop
	// cn0DropEvalAt is the latest cn0_drop evaluation that itself found a drop (the
	// check's EvaluatedAt for that verdict), independent of how long the served state
	// is then held; neighbour corroboration bounds the drop by the neighbour window
	// from here.
	cn0DropEvalAt time.Time

	// Signal presence, for the antenna gate (StationRF.SignalsLost): when the latest
	// satellite list arrived, how many of its satellites the receiver had locked, and
	// whether any list has had cn0MinSats locked, which shows a station that had
	// signals to lose. Kept in memory only: after a restart a station must be seen
	// tracking again before a loss can be claimed.
	satsAt     time.Time
	satsLocked int
	hadSignals bool
}

// lockedSatellites counts the satellites of one list that the receiver has locked: a
// C/N₀ above zero at the receiver's lockedQuality, or, from a list that carries no
// quality indicator, one the receiver used in its solution.
func lockedSatellites(sats []ingest.SatCN0) int {
	n := 0
	for _, sat := range sats {
		locked := sat.Used
		if sat.Extended {
			locked = sat.Quality >= lockedQuality
		}
		if locked && sat.Cn0 > 0 {
			n++
		}
	}
	return n
}

// applyRF folds one RF-telemetry sample into the per-station RF state, updating the
// per-band AGC baselines and the C/N₀-vs-elevation residual. Station identity is the
// ingest source (dial) or observer id (push).
func (s *Store) applyRF(f *ingest.RawFrame) {
	// RF staleness (rfStaleAfter) and the live-receiver window are
	// elapsed times against this collector's clock, so recency must be stamped
	// from it — a feeder lagging near the 5 min push timestamp slack would
	// otherwise sit permanently at the equally-sized staleness bound.
	recv := f.LocalRecv()
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	st := s.rf[f.Source]
	if st == nil {
		st = &rfStation{id: f.Source, bands: map[int]*rfBand{}}
		s.rf[f.Source] = st
	}
	if recv.After(st.lastSeen) {
		st.lastSeen = recv
	}
	updateRFReading(&st.rfStatus, f, f.RF.RFStatus)
	updateRFReading(&st.security, f, f.RF.SignalSecurity)
	updateRFReading(&st.securityLog, f, f.RF.SecurityLog)
	updateRFReading(&st.highSensitivity, f, f.RF.HighSensitivity)
	if spectrum := f.RF.Spectrum; spectrum != nil {
		stamp, ok := f.WallClockStamp()
		if ok && stamp.After(st.sweepAt) {
			st.sweepAt = stamp
			st.spectra = make(map[byte]*RFReading[ingest.RFSpectrum])
		}
		if ok && stamp.Equal(st.sweepAt) && st.spectra != nil {
			path := st.spectra[spectrum.Path]
			updateRFReading(&path, f, spectrum)
			st.spectra[spectrum.Path] = path
		}
	}

	accepted := false
	bandRules := s.bandRules()
	for _, b := range f.RF.Bands {
		band := st.bands[b.Block]
		if band == nil {
			band = &rfBand{block: b.Block}
			if restored, ok := s.agcRestore[f.Source][b.Block]; ok {
				band.agcBaseline = restored
				delete(s.agcRestore[f.Source], b.Block)
			}
			st.bands[b.Block] = band
		}
		if !band.order.accept(f, false) {
			continue
		}
		accepted = true
		band.agc, band.noise, band.cwSuppress = b.AGC, b.NoiseLevel, b.CWSuppress
		band.jamState, band.antStatus = b.JamState, b.AntStatus
		band.lastSeen = recv
		band.learn(b.AGC, recv, bandRules)
		if dep, ok := band.departure(); ok && dep >= integrity.DefaultAGCDeparture {
			if band.departedSince.IsZero() {
				band.departedSince = recv
			}
		} else {
			band.departedSince = time.Time{}
		}
	}
	// Form the receiver indication only from paths accepted for this epoch.
	// Keep the original frame intact for persistence and other consumers.
	event, rf := *f, *f.RF
	rf.Bands = nil
	if accepted {
		for _, band := range st.bands {
			if band.order.at.Equal(f.Recv) && band.order.session == f.Session {
				rf.Bands = append(rf.Bands, ingest.RFBand{Block: band.block, JamState: band.jamState})
			}
		}
	}
	event.RF = &rf
	st.observeReceiver(&event)
	if f.RF.Status != nil {
		accepted = s.applyFrontEnds(st, f, recv) || accepted
	}
	// The receiver may replay an earlier list after a newer one. Keep the
	// antenna check, C/N₀ fit and per-receiver rows on the same observation.
	at := f.ObservationTime()
	if at.IsZero() {
		at = recv // historical replay of legacy rows without an independent stamp
	}
	newList := (len(f.RF.Sats) > 0 || f.MsgType == ingest.TelemReceptionData) && !at.Before(st.satsAt)
	if newList {
		s.recordStationReceptionLocked(f.Source, at, f.RF.Sats)
		if f.DisplayOnlyReception() {
			return
		}
		st.satsAt, st.satsLocked = at, lockedSatellites(f.RF.Sats)
		if st.satsLocked >= cn0MinSats {
			st.hadSignals = true
		}
		st.cn0Mean, st.cn0Resid, st.cn0NumSats = cn0ElevationResidual(f.RF.Sats)
		st.cn0ByGNSS = cn0ElevationResidualByConstellation(f.RF.Sats)
		st.haveCn0 = st.cn0NumSats >= cn0MinSats
		st.cn0LastSeen = at
	}
	if accepted || newList {
		s.integrityRF(st, f, recv, newList, accepted)
	}
}

// applyFrontEnds folds one ReceiverStatus block's AGC state into the station's front
// ends. An unlocked front end has no gain: it is neither measured nor learned, and its
// baseline waits for the gain to return. The caller holds rfMu.
func (s *Store) applyFrontEnds(st *rfStation, f *ingest.RawFrame, recv time.Time) (accepted bool) {
	reported := f.RF.Status.FrontEnds
	if len(reported) > 0 && st.frontEnds == nil {
		st.frontEnds = map[uint8]*rfFrontEnd{}
	}
	rules := s.frontEndRules()
	for _, r := range reported {
		end := st.frontEnds[r.ID]
		if end == nil {
			end = &rfFrontEnd{id: r.ID}
			if restored, ok := s.gainRestore[st.id][r.ID]; ok {
				end.agcBaseline = restored
				delete(s.gainRestore[st.id], r.ID)
			}
			st.frontEnds[r.ID] = end
		}
		if !end.order.accept(f, false) {
			continue
		}
		accepted = true
		end.variance, end.blanked, end.lastSeen = r.SampleVariance, r.BlankedPercent, recv
		end.locked = r.Locked && r.GainDB != nil
		if !end.locked {
			end.cutSince = time.Time{}
			continue
		}
		end.gainDB = *r.GainDB
		end.learn(end.gainDB, recv, rules)
		if dep, ok := end.departure(); ok && dep >= integrity.DefaultGainDepartureDB {
			if end.cutSince.IsZero() {
				end.cutSince = recv
			}
		} else {
			end.cutSince = time.Time{}
		}
	}
	return
}

// cn0ElevationResidualByConstellation keeps the single-constellation transmitter
// signature visible in a mixed-GNSS sky. SBAS GEOs are excluded because one
// fixed-elevation satellite cannot form a constellation trend.
func cn0ElevationResidualByConstellation(sats []ingest.SatCN0) map[int]Cn0Stats {
	grouped := make(map[int][]ingest.SatCN0)
	for _, sat := range sats {
		if gnss.GNSSID(sat.GnssID) == gnss.SBAS {
			continue
		}
		grouped[sat.GnssID] = append(grouped[sat.GnssID], sat)
	}
	out := make(map[int]Cn0Stats)
	for id, group := range grouped {
		mean, resid, n := cn0ElevationResidual(group)
		if n >= cn0MinSats {
			out[id] = Cn0Stats{Mean: mean, Resid: resid, NumSats: n}
		}
	}
	return out
}

// learn folds a sample received at at into the quiet-time baseline: an AGC count, or a
// front end's gain in dB, under its rules.
func (b *agcBaseline) learn(agc int, at time.Time, rules baselineRules) {
	if b.haveBaseline {
		switch d := float64(agc) - b.baseline; {
		case d < -rules.learnBand:
			// A gain cut: a jamming departure, measured and not learned, so it cannot
			// poison the baseline it is measured against. One that has been watched
			// for the whole relearn hold is the station's normal now, and learning
			// starts again; with no hold it is never learned.
			if held := b.away.extend(at, -1); rules.relearnCut <= 0 || held < rules.relearnCut {
				return
			}
			*b = agcBaseline{relearnedAt: at, relearnedFrom: b.baseline}
		case d > rules.learnBand:
			// Quieter than the clear-sky reference. Brief excursions are not
			// learned; a sustained one means the reference was learned under
			// interference, or the antenna path has changed for good, so learning
			// starts again.
			if held := b.away.extend(at, +1); rules.relearnRise <= 0 || held < rules.relearnRise {
				return
			}
			*b = agcBaseline{relearnedAt: at, relearnedFrom: b.baseline}
		default:
			b.away = awayRun{}
		}
	}
	if b.minuteStart.IsZero() {
		b.minuteStart = at
	}
	if at.Sub(b.minuteStart) >= time.Minute {
		b.closeMinute(at, rules)
	}
	if len(b.current) < agcMinuteMaxSamples {
		b.current = append(b.current, agc)
	}
}

// closeMinute completes the minute in progress, drops minutes older than the window,
// and moves the baseline toward the median of the remaining minutes.
func (b *agcBaseline) closeMinute(at time.Time, rules baselineRules) {
	if len(b.current) >= agcMinuteMinSamples {
		b.minutes = append(b.minutes, AGCMinute{Start: b.minuteStart, Median: medianInt(b.current)})
	}
	b.current, b.minuteStart = b.current[:0], at
	n := 0
	for n < len(b.minutes) && at.Sub(b.minutes[n].Start) > agcBaselineWindow {
		n++
	}
	b.minutes = b.minutes[n:]
	b.update(at, rules)
}

// update moves the baseline toward the median of the learned minutes, establishing it
// after the warm-up and then at most the rules' drift an hour.
func (b *agcBaseline) update(at time.Time, rules baselineRules) {
	if len(b.minutes) == 0 {
		return
	}
	medians := make([]float64, len(b.minutes))
	for i, m := range b.minutes {
		medians[i] = m.Median
	}
	target := medianFloat(medians)
	switch {
	case !b.haveBaseline:
		if len(b.minutes) >= agcWarmupMinutes {
			b.baseline, b.haveBaseline, b.baselineAt = target, true, at
		}
	default:
		limit := rules.driftPerHour * at.Sub(b.baselineAt).Hours()
		b.baseline += math.Max(-limit, math.Min(limit, target-b.baseline))
		b.baselineAt = at
	}
}

// cn0ElevationResidual fits C/N₀ against elevation across the tracked SVs and returns the
// mean C/N₀, the residual variance about that linear trend, and the SV count. A genuine
// sky spreads C/N₀ with elevation and SV-to-SV; a single-transmitter spoofer drives the
// residual variance toward zero at an unnaturally uniform, high C/N₀ (docs/DEFENSE-PNT.md
// §3). Only SVs the receiver is actually tracking (C/N₀ > 0) count.
func cn0ElevationResidual(sats []ingest.SatCN0) (mean, residVar float64, n int) {
	var xs, ys []float64
	for _, s := range sats {
		// UBX-NAV-SAT elevation is valid only in [0,90]; > 90 is the
		// "elevation unknown" sentinel (91), typical for a freshly-acquired SV.
		// The GNF1 telemetry encode preserves it (clampElev bounds at the wire
		// field's int8 range, not 90), so this one choke point covers both the
		// dial and push paths. Feeding an unknown elevation into the regression
		// as if it were a real data point biases the slope/residual this
		// single-transmitter spoof gate depends on.
		if s.Cn0 <= 0 || s.ElevDeg < 0 || s.ElevDeg > 90 {
			continue // untracked, below-horizon, or elevation-unknown sentinel
		}
		xs = append(xs, float64(s.ElevDeg))
		ys = append(ys, float64(s.Cn0))
	}
	n = len(xs)
	if n == 0 {
		return 0, 0, 0
	}
	var sy float64
	for _, y := range ys {
		sy += y
	}
	mean = sy / float64(n)
	if n < 2 {
		return mean, 0, n
	}
	// Least-squares line C/N₀ = a + b·elev; residual variance is the spread the trend
	// cannot explain — the discriminator that collapses under a flat spoofer.
	var sx, sxx, sxy float64
	for i := range xs {
		sx += xs[i]
		sxx += xs[i] * xs[i]
		sxy += xs[i] * ys[i]
	}
	fn := float64(n)
	denom := fn*sxx - sx*sx
	var a, slope float64
	if denom != 0 {
		slope = (fn*sxy - sx*sy) / denom
		a = (sy - slope*sx) / fn
	} else {
		a = mean // all SVs at one elevation: fall back to the mean model
	}
	var ss float64
	for i := range xs {
		r := ys[i] - (a + slope*xs[i])
		ss += r * r
	}
	return mean, ss / fn, n
}

// RFReading keeps the independent sample clock for SIGLOG event ages and for
// grouping all paths from one spectrum sweep, including after a spool delay.
type RFReading[T any] struct {
	ReceivedAt time.Time `json:"received_at"`
	SampleTime time.Time `json:"sample_time"`
	Value      *T        `json:"value"`
}

func updateRFReading[T any](dst **RFReading[T], f *ingest.RawFrame, value *T) {
	if value == nil {
		return
	}
	stamp, ok := f.WallClockStamp()
	if ok && !stamp.IsZero() && (*dst == nil || stamp.After((*dst).SampleTime)) {
		*dst = &RFReading[T]{ReceivedAt: f.LocalRecv(), SampleTime: stamp, Value: value}
	}
}

func (r *RFReading[T]) fresh(now time.Time, age time.Duration) bool {
	return r != nil && now.Sub(r.SampleTime) <= age && now.Sub(r.ReceivedAt) <= age
}

// StationRF is one observer's RF-defense read model (docs/OUTPUT.md §1.3).
// RFTrust is the weight given to this station's votes (1 = fully trusted).
type StationRF struct {
	ID       string          `json:"id"`
	LastSeen int64           `json:"last_seen"`
	Bands    []StationRFBand `json:"bands,omitempty"`
	Cn0Mean  *float64        `json:"cn0_mean_db_hz,omitempty"`
	Cn0Resid *float64        `json:"cn0_elev_resid_var,omitempty"`
	NumSats  int             `json:"num_sats"`
	RFTrust  float64         `json:"rf_trust"`
	// FrontEnds are a Septentrio receiver's front ends, in FrontEndID order; a u-blox
	// receiver has Bands instead.
	FrontEnds       []StationFrontEnd                  `json:"front_ends,omitempty"`
	RFStatus        *RFReading[ingest.SBFRFStatus]     `json:"rf_status,omitempty"`
	SignalSecurity  *RFReading[ingest.SignalSecurity]  `json:"signal_security,omitempty"`
	HighSensitivity *RFReading[bool]                   `json:"jamming_high_sensitivity,omitempty"`
	SecurityLog     *RFReading[[]ingest.SecurityEvent] `json:"security_log,omitempty"`
	Spectra         []*RFReading[ingest.RFSpectrum]    `json:"spectra,omitempty"`
	// Neighbours lists, sorted by id, the nearest maxNamedNeighbours stations within
	// the neighbour radius that show corroborated interference evidence of their own
	// (Store.interferingNeighbours), computed only while this station shows an AGC
	// departure; NeighbourCount is how many qualified in all, so an event payload
	// names a bounded few while the count still carries the whole picture. The
	// jamming classifier takes them as corroboration; neither is served.
	Neighbours     []string `json:"-"`
	NeighbourCount int      `json:"-"`
	// BaselineRelearnedAt marks a station whose RF baseline healed itself: the epoch
	// second a fresh band or front end last started learning its baseline again
	// because a level away from it had held. It is served for baselineRelearnNotice
	// (two days) and then dropped; the bands or front ends it happened to carry the
	// same mark and what was accepted. A departure that ends this way has not gone:
	// the station's normal has moved to it, and the station RF classifiers say so on
	// the events they clear.
	BaselineRelearnedAt *int64 `json:"baseline_relearned_at,omitempty"`
	// Cn0Drop reports a simultaneous C/N₀ drop across the station's signals: served
	// now by the integrity cn0_drop check (held through its recovery period), or
	// served at some point during a band's current AGC departure, so it lasts as long
	// as that departure. The jamming classifier takes it as corroboration
	// (docs/DEFENSE-PNT.md §2); the station's assessment serves the check itself.
	Cn0Drop bool `json:"-"`
	// SignalsLost reports a C/N₀ collapse: a station that has had at least cn0MinSats
	// satellites locked at once now has none, by a satellite list no older than
	// rfStaleAfter. The receiver is alive and reporting, and nothing is arriving. The
	// antenna classifier takes it as a fault of the antenna path when no interference
	// signature stands beside it (docs/DEFENSE-PNT.md §4). A list that stops arriving
	// stops speaking: the flag falls back to false rather than holding its last word.
	SignalsLost bool `json:"-"`
}

// Cn0Stats is one constellation's elevation-fit result. The integrity
// cn0_uniformity check evaluates each one beside the aggregate fit (integrity.go).
type Cn0Stats struct {
	Mean    float64
	Resid   float64
	NumSats int
}

// StationRFBand is one RF path's published metrics (docs/DEFENSE-PNT.md §6): the raw
// numbers plus the derived AGC departure from the learned baseline.
type StationRFBand struct {
	Block        int      `json:"block"`
	AGC          int      `json:"agc"`
	AGCDeparture *float64 `json:"agc_departure,omitempty"` // baseline − current; +ve ⇒ gain cut
	CWSuppress   int      `json:"cw_suppress"`
	NoiseLevel   int      `json:"noise_level"`
	JamState     int      `json:"jam_state"`
	AntStatus    int      `json:"ant_status"`
	// BaselineRelearnedAt is when this band's baseline last started being learned
	// again at a level that had held, for two days afterwards, and
	// AGCDepartureAccepted the departure that became its normal: the baseline it
	// replaced less the new one, positive for a gain cut, absent until the new
	// baseline is established.
	BaselineRelearnedAt  *int64   `json:"baseline_relearned_at,omitempty"`
	AGCDepartureAccepted *float64 `json:"agc_departure_accepted,omitempty"`
}

// StationFrontEnd is one Septentrio front end's published metrics (docs/DEFENSE-PNT.md
// §6): the AGC state the receiver reports and the gain's departure from the learned
// baseline. The gain is in dB; it is not a u-blox AGC count and is never served as one.
type StationFrontEnd struct {
	// ID is the receiver's FrontEndID; Name is the front end's name with the antenna
	// when it is not the main one ("GPSL1/E1", "aux1 GPSL1/E1").
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Antenna int    `json:"antenna"`
	// Locked is false while the front end's PLL is not locked; there is then no gain.
	Locked bool `json:"locked"`
	GainDB *int `json:"gain_db,omitempty"`
	// GainDeparture is the baseline minus the current gain: positive when the gain has
	// been cut (more power arriving), negative when it has risen (less).
	GainDeparture  *float64 `json:"gain_departure_db,omitempty"`
	SampleVariance *int     `json:"sample_variance,omitempty"`
	BlankedPercent int      `json:"blanked_percent"`
	// BaselineRelearnedAt and GainDepartureAccepted are a band's mark and accepted
	// departure, in dB: positive when a gain cut became this front end's normal,
	// negative when a rise did.
	BaselineRelearnedAt   *int64   `json:"baseline_relearned_at,omitempty"`
	GainDepartureAccepted *float64 `json:"gain_departure_accepted_db,omitempty"`
}

// FeedStationRF builds the per-station RF-defense read model as of now, for the
// observers feed and the station RF classifiers. rf_trust falls when a band shows a
// sustained AGC departure — an untrustworthy RF environment down-weights the station's
// integrity votes (docs/DEFENSE-PNT.md §2). The C/N₀-vs-elevation residual is served as
// cn0_resid and evaluated by the integrity cn0_uniformity check, but is deliberately NOT
// folded into rf_trust, and nothing in detect consumes rf_trust; this comment matches the code.
func (s *Store) FeedStationRF(now time.Time) map[string]StationRF {
	out := make(map[string]StationRF)
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	// One pass over the fleet builds the neighbour candidate set every departed
	// station below is answered from, instead of a scan per departed station.
	candidates := s.neighbourCandidates(now, 0)
	for id, st := range s.rf {
		if now.Sub(st.lastSeen) > rfStaleAfter {
			continue
		}
		entry := StationRF{
			ID:       id,
			LastSeen: st.lastSeen.Unix(),
			RFTrust:  st.rfTrust(now),
		}
		if st.rfStatus.fresh(now, 15*time.Second) {
			entry.RFStatus = st.rfStatus
		}
		if st.security.fresh(now, 45*time.Second) {
			entry.SignalSecurity = st.security
		}
		if st.securityLog.fresh(now, 90*time.Second) {
			entry.SecurityLog = st.securityLog
		}
		if st.highSensitivity.fresh(now, 90*time.Second) {
			entry.HighSensitivity = st.highSensitivity
		}
		for _, path := range slices.Sorted(maps.Keys(st.spectra)) {
			if r := st.spectra[path]; r.fresh(now, 90*time.Second) {
				entry.Spectra = append(entry.Spectra, r)
			}
		}
		// MON-RF and NAV-SAT arrive as independent frames and jointly keep
		// the station-level lastSeen fresh; without its own staleness check, a
		// C/N₀ residual computed once and never refreshed (NAV-SAT stopped while
		// MON-RF kept the station alive) would be served as current forever. The
		// integrity cn0_uniformity check ages its own input the same way.
		if st.haveCn0 && now.Sub(st.cn0LastSeen) <= rfStaleAfter {
			m, r := st.cn0Mean, st.cn0Resid
			entry.Cn0Mean, entry.Cn0Resid = &m, &r
			entry.NumSats = st.cn0NumSats
		}
		entry.Cn0Drop = s.cn0DropCorroboration(st, now)
		entry.SignalsLost = st.hadSignals && st.satsLocked == 0 && now.Sub(st.satsAt) <= rfStaleAfter
		if st.departed(now) {
			entry.Neighbours, entry.NeighbourCount = s.interferingNeighbours(id, now, candidates)
		}
		blocks := make([]int, 0, len(st.bands))
		for b := range st.bands {
			blocks = append(blocks, b)
		}
		sort.Ints(blocks)
		for _, bn := range blocks {
			b := st.bands[bn]
			// symmetrically, a band whose own telemetry has stopped must
			// not keep contributing its last-ever (possibly jammed) agc/jamState
			// to the jamming classification forever.
			if now.Sub(b.lastSeen) > rfStaleAfter {
				continue
			}
			sb := StationRFBand{
				Block: b.block, AGC: b.agc, CWSuppress: b.cwSuppress,
				NoiseLevel: b.noise, JamState: b.jamState, AntStatus: b.antStatus,
			}
			if dep, ok := b.departure(); ok {
				sb.AGCDeparture = &dep
			}
			sb.BaselineRelearnedAt, sb.AGCDepartureAccepted = b.relearned(now)
			entry.Bands = append(entry.Bands, sb)
			entry.BaselineRelearnedAt = laterMark(entry.BaselineRelearnedAt, sb.BaselineRelearnedAt)
		}
		for _, fid := range slices.Sorted(maps.Keys(st.frontEnds)) {
			e := st.frontEnds[fid]
			// A front end that has stopped reporting is withheld like a stale band.
			if now.Sub(e.lastSeen) > rfStaleAfter {
				continue
			}
			fe := StationFrontEnd{
				ID: int(e.id), Name: ingest.SBFFrontEndLabel(e.id), Antenna: int(e.id >> 5),
				Locked: e.locked, SampleVariance: e.variance, BlankedPercent: e.blanked,
			}
			if e.locked {
				gain := e.gainDB
				fe.GainDB = &gain
			}
			if dep, ok := e.departure(); ok {
				fe.GainDeparture = &dep
			}
			fe.BaselineRelearnedAt, fe.GainDepartureAccepted = e.relearned(now)
			entry.FrontEnds = append(entry.FrontEnds, fe)
			entry.BaselineRelearnedAt = laterMark(entry.BaselineRelearnedAt, fe.BaselineRelearnedAt)
		}
		out[id] = entry
	}
	return out
}

// laterMark is the later of two relearn marks, either of which may be absent.
func laterMark(a, b *int64) *int64 {
	if a == nil || b != nil && *b > *a {
		return b
	}
	return a
}

// rfTrust is how much the station's votes count given its front end: 0.3 while a
// fresh band shows a real AGC departure or a fresh front end a real gain cut,
// otherwise 1. The caller holds rfMu.
func (st *rfStation) rfTrust(now time.Time) float64 {
	if st.departed(now) {
		return 0.3
	}
	return 1
}

// sourceVoteWeights returns, as of now, each station whose testimony counts for less
// than a full vote toward a satellite's weighted corroboration (FeedSV.ConfWeighted):
// its RF trust, lowered further by its assessment, which maps the integrity levels
// to weights (assured 1, inconsistent ½, unassured 0) and gives a station whose
// evidence indicates spoofing no weight. A station with no RF or integrity evidence
// is absent and weighs 1: lacking evidence is not distrust.
//
// The assessment is read from the checks' served states as they stand
// (integrity.Station.Fused), not re-evaluated: FeedSVs runs on every detect tick
// and on every authenticated /svs render, so a full Assess here cloned every
// tracker's metrics for every station under rfMu — stalling applySolution/applyRF
// for the fleet — and let a request's clock age checks out. Staleness is applied
// where the assessments are served (FeedStationIntegrity, on the tick), so a
// weight can lag a check's expiry by at most one tick.
func (s *Store) sourceVoteWeights(now time.Time) map[string]float64 {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := map[string]float64{}
	lower := func(id string, w float64) {
		if prev, ok := out[id]; ok {
			w = min(w, prev)
		}
		if w < 1 {
			out[id] = w
		}
	}
	for id, st := range s.rf {
		if now.Sub(st.lastSeen) <= rfStaleAfter {
			lower(id, st.rfTrust(now))
		}
	}
	for id, is := range s.integrity {
		if now.Sub(is.lastInput) > integrityEvictAfter {
			continue
		}
		switch f := is.eval.Fused(); {
		case f.SpoofingIndicated || f.State == integrity.Unassured:
			lower(id, 0)
		case f.State == integrity.Inconsistent:
			lower(id, 0.5)
		}
	}
	return out
}

// departed reports a fresh band at or beyond the jamming AGC departure, or a fresh
// front end whose gain has been cut by at least the gain departure. A gain that has
// risen is not interference and does not count. The caller holds rfMu.
func (st *rfStation) departed(now time.Time) bool {
	for _, b := range st.bands {
		if now.Sub(b.lastSeen) > rfStaleAfter {
			continue
		}
		if dep, ok := b.departure(); ok && dep >= integrity.DefaultAGCDeparture {
			return true
		}
	}
	for _, e := range st.frontEnds {
		if now.Sub(e.lastSeen) > rfStaleAfter {
			continue
		}
		if dep, ok := e.departure(); ok && dep >= integrity.DefaultGainDepartureDB {
			return true
		}
	}
	return false
}

// neighbourProfile is the configured neighbour definition, or the default one.
func (s *Store) neighbourProfile() integrity.NeighbourProfile {
	if s.integrityCfg != nil {
		return s.integrityCfg.profile.Neighbour
	}
	return integrity.DefaultProfile().Neighbour
}

// stationLocation is a station's antenna location for neighbour matching: its
// surveyed position when one is configured — a fixed installation is never
// relocated by what its receiver reports — or, only for a station configured
// mobile, its latest valid fix within the neighbour profile's location age, and
// only while its position domain is not unassured: a receiver whose position is
// being contested cannot place itself beside a target. A station with neither has
// no location and takes no part in neighbour matching. The caller holds rfMu.
func (s *Store) stationLocation(id string, now time.Time) (integrity.Surveyed, bool) {
	if s.integrityCfg == nil {
		return integrity.Surveyed{}, false
	}
	profile := s.integrityCfg.stations[id]
	if profile.Position != nil {
		return *profile.Position, true
	}
	if profile.Mode != integrity.ModeMobile {
		return integrity.Surveyed{}, false
	}
	is := s.integrity[id]
	if is == nil || is.fixAt.IsZero() || now.Sub(is.fixAt) > s.neighbourProfile().LocationMaxAge {
		return integrity.Surveyed{}, false
	}
	if slices.Contains(is.eval.Fused().UnassuredDomains, integrity.DomainPosition) {
		return integrity.Surveyed{}, false
	}
	return is.fix, true
}

// interferenceEvidence grades a station's own front-end evidence of interference
// within the window: how many independent signs it shows — a band at or beyond the
// jamming AGC departure or a front end's gain cut by the gain departure, a CW tone,
// the receiver's jam flag, a simultaneous C/N₀ drop — and whether a band or a front
// end shows a severe collapse. The drop counts only while the
// cn0_drop check's latest evaluation, not its held served state, found one inside
// the window: the served state is held through the recovery period and survives
// staleness, so a drop up to ten minutes old would otherwise corroborate. Neighbours'
// corroboration is not evidence, so stations cannot corroborate each other in a
// loop. The caller holds rfMu.
func (s *Store) interferenceEvidence(st *rfStation, now time.Time, window time.Duration) (signs int, severe bool) {
	departed, cw, jam := false, false, false
	for _, b := range st.bands {
		if now.Sub(b.lastSeen) > window {
			continue
		}
		if dep, ok := b.departure(); ok && dep >= integrity.DefaultAGCDeparture {
			departed = true
			severe = severe || dep >= integrity.DefaultAGCDepartureSevere
		}
		cw = cw || b.cwSuppress >= integrity.DefaultCWSuppress
		jam = jam || b.jamState >= 2
	}
	for _, e := range st.frontEnds {
		if now.Sub(e.lastSeen) > window {
			continue
		}
		if dep, ok := e.departure(); ok && dep >= integrity.DefaultGainDepartureDB {
			departed = true
			severe = severe || dep >= integrity.DefaultGainDepartureSevereDB
		}
	}
	drop := !st.cn0DropEvalAt.IsZero() && now.Sub(st.cn0DropEvalAt) <= window
	for _, sign := range []bool{departed, cw, jam, drop} {
		if sign {
			signs++
		}
	}
	return signs, severe
}

// corroboratingNeighbour reports whether a station's own evidence is strong enough
// to corroborate a neighbour's departure: a severe collapse, or at least two of the
// four signs — a lone departure, tone, flag or drop is the degradation the design
// classes as a receiver or antenna fault, and two nearby stations with unrelated
// lone departures must not escalate each other. A station whose own assessment is
// unassured or indicates spoofing is excluded: its testimony carries no weight for
// a satellite's corroboration (sourceVoteWeights), so it carries none here either.
// The caller holds rfMu.
func (s *Store) corroboratingNeighbour(st *rfStation, now time.Time, window time.Duration) bool {
	signs, severe := s.interferenceEvidence(st, now, window)
	if !severe && signs < 2 {
		return false
	}
	if is := s.integrity[st.id]; is != nil {
		if f := is.eval.Fused(); f.SpoofingIndicated || f.State == integrity.Unassured {
			return false
		}
	}
	return true
}

// neighbourCandidate is one station able to corroborate a neighbour's departure: it
// shows corroborating interference evidence of its own and has a known location,
// converted to ECEF once so every departed station can measure its distance
// without a geodetic conversion per pair.
type neighbourCandidate struct {
	id   string
	ecef gnss.ECEF
}

// neighbourEvidence is the candidate set as of one instant. FeedStationRF builds it
// once per call and answers every departed station from it; the per-frame
// integrityRF path reuses it for neighbourEvidenceReuse rather than rescanning the
// fleet on every MON-RF frame of every departed station (a regional jammer is
// exactly the case where many stations are departed at once).
type neighbourEvidence struct {
	at         time.Time
	candidates []neighbourCandidate
}

// neighbourEvidenceReuse is how long the per-frame path may answer from a candidate
// set built earlier: a third of the detect tick, so a station that has just begun
// showing evidence corroborates its neighbours within a few seconds while the
// fleet is scanned at most once per interval instead of once per frame.
const neighbourEvidenceReuse = 5 * time.Second

// maxNamedNeighbours bounds how many corroborating neighbours a station's read model
// names (the nearest ones); NeighbourCount carries the total, so a jamming event's
// payload stays small whatever the fleet size.
const maxNamedNeighbours = 8

// neighbourCandidates returns the stations able to corroborate a departure as of
// now, rebuilt in one pass over the fleet unless a set built within reuse of now
// exists; a zero reuse always rebuilds (a tick wants the fleet as it stands at
// its own instant, not a set the first departed frame of that instant built).
// The caller holds rfMu.
func (s *Store) neighbourCandidates(now time.Time, reuse time.Duration) []neighbourCandidate {
	if age := now.Sub(s.neighbours.at); reuse > 0 && !s.neighbours.at.IsZero() && age >= 0 && age <= reuse {
		return s.neighbours.candidates
	}
	prof := s.neighbourProfile()
	candidates := make([]neighbourCandidate, 0, 8)
	for id, st := range s.rf {
		if !s.corroboratingNeighbour(st, now, prof.Window) {
			continue
		}
		if there, ok := s.stationLocation(id, now); ok {
			candidates = append(candidates, neighbourCandidate{id: id, ecef: integrity.SurveyedECEF(there)})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].id < candidates[j].id })
	s.neighbours = neighbourEvidence{at: now, candidates: candidates}
	return candidates
}

// interferingNeighbours lists the other candidates within the neighbour radius of
// id — the nearest maxNamedNeighbours of them, sorted by id — and how many there are
// in all. Both locations must be known. The caller holds rfMu; callers ask only for
// a station with a departure of its own.
func (s *Store) interferingNeighbours(id string, now time.Time, candidates []neighbourCandidate) (named []string, count int) {
	here, ok := s.stationLocation(id, now)
	if !ok {
		return nil, 0
	}
	hereECEF := integrity.SurveyedECEF(here)
	radius := s.neighbourProfile().RadiusM
	type near struct {
		id       string
		distance float64
	}
	var within []near
	for _, c := range candidates {
		if c.id == id {
			continue
		}
		if d := c.ecef.Sub(hereECEF).Norm(); d <= radius {
			within = append(within, near{id: c.id, distance: d})
		}
	}
	count = len(within)
	if count == 0 {
		return nil, 0
	}
	if count > maxNamedNeighbours {
		sort.SliceStable(within, func(i, j int) bool { return within[i].distance < within[j].distance })
		within = within[:maxNamedNeighbours]
	}
	named = make([]string, 0, len(within))
	for _, n := range within {
		named = append(named, n.id)
	}
	sort.Strings(named)
	return named, count
}

// cn0DropCorroboration reports a simultaneous C/N₀ drop that corroborates the
// station's front-end evidence as of now: one the cn0_drop check serves now, or one
// it served during a fresh band's current AGC departure or a fresh front end's current
// gain cut. The drop marks a jammer's
// onset and C/N₀ then stays low without dropping again, so a drop seen during a
// departure keeps corroborating it until the departure ends. The caller holds rfMu.
func (s *Store) cn0DropCorroboration(st *rfStation, now time.Time) bool {
	if is := s.integrity[st.id]; is != nil {
		if served, ok := is.eval.Served(integrity.CheckCn0Drop, now); ok && degradedState(served) {
			return true
		}
	}
	if st.cn0DropAt.IsZero() {
		return false
	}
	for _, b := range st.bands {
		if now.Sub(b.lastSeen) <= rfStaleAfter && !b.departedSince.IsZero() && !st.cn0DropAt.Before(b.departedSince) {
			return true
		}
	}
	for _, e := range st.frontEnds {
		if now.Sub(e.lastSeen) <= rfStaleAfter && !e.cutSince.IsZero() && !st.cn0DropAt.Before(e.cutSince) {
			return true
		}
	}
	return false
}

func medianFloat(v []float64) float64 {
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	n := len(c)
	if n%2 == 1 {
		return c[n/2]
	}
	return (c[n/2-1] + c[n/2]) / 2
}

func medianInt(v []int) float64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]int(nil), v...)
	sort.Ints(c)
	n := len(c)
	if n%2 == 1 {
		return float64(c[n/2])
	}
	return float64(c[n/2-1]+c[n/2]) / 2
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// AGCBaseline is one band's durable AGC baseline: what a checkpoint stores and a
// restart restores, so a collector restart does not repeat the warm-up. A Septentrio
// front end's gain baseline is checkpointed in the same list with FrontEnd set: Block
// is then its FrontEndID, and Baseline and Minutes are in dB, not AGC counts.
type AGCBaseline struct {
	Block      int         `json:"block"`
	FrontEnd   bool        `json:"front_end,omitempty"`
	Baseline   float64     `json:"baseline"`
	BaselineAt time.Time   `json:"baseline_at"`
	Minutes    []AGCMinute `json:"minutes"`
	// DepartedFor is how long the band or front end has been watched away from this
	// baseline in its current run, below it when DepartedBelow is set and above it
	// otherwise; zero while it is within the learn band. It carries the relearn hold
	// across a restart, which costs the hold only the time the collector was not
	// watching.
	DepartedFor   time.Duration `json:"departed_for_ns,omitempty"`
	DepartedBelow bool          `json:"departed_below,omitempty"`
	// RelearnedAt is when this baseline started being learned again after a level
	// away from the previous one had held, and RelearnedFrom the baseline it replaced;
	// both absent for one only ever learned from quiet. They carry the station's
	// two-day mark across a restart. A band still warming up after a relearn has no
	// baseline to checkpoint, so a restart in those ten minutes loses its mark.
	RelearnedAt   *time.Time `json:"relearned_at,omitempty"`
	RelearnedFrom *float64   `json:"relearned_from,omitempty"`
}

// checkpoint is the baseline as a checkpoint stores it.
func (b *agcBaseline) checkpoint(block int, frontEnd bool) AGCBaseline {
	out := AGCBaseline{Block: block, FrontEnd: frontEnd, Baseline: b.baseline, BaselineAt: b.baselineAt,
		Minutes: append([]AGCMinute(nil), b.minutes...)}
	if b.away.held > 0 {
		out.DepartedFor, out.DepartedBelow = b.away.held, b.away.side < 0
	}
	if !b.relearnedAt.IsZero() {
		at, from := b.relearnedAt, b.relearnedFrom
		out.RelearnedAt, out.RelearnedFrom = &at, &from
	}
	return out
}

// AGCBaselines returns every station's established baselines: its bands in block
// order, then its front ends in FrontEndID order.
func (s *Store) AGCBaselines() map[string][]AGCBaseline {
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	out := map[string][]AGCBaseline{}
	for id, st := range s.rf {
		blocks := make([]int, 0, len(st.bands))
		for block, b := range st.bands {
			if b.haveBaseline {
				blocks = append(blocks, block)
			}
		}
		sort.Ints(blocks)
		for _, block := range blocks {
			out[id] = append(out[id], st.bands[block].checkpoint(block, false))
		}
		for _, fid := range slices.Sorted(maps.Keys(st.frontEnds)) {
			if e := st.frontEnds[fid]; e.haveBaseline {
				out[id] = append(out[id], e.checkpoint(int(fid), true))
			}
		}
	}
	return out
}

// RestoreAGCBaselines queues a station's baselines from a checkpoint saved at savedAt.
// Each is installed when its band or front end first reports, so a restored station
// is not live until it is heard from. A checkpoint older than agcRestoreMaxAge is not
// restored: the station was last live in a collector that long ago, and what it has
// been since is unknown. That age is the checkpoint's, not the baseline's own: a
// baseline that has not moved for days because its band has been held away from it is
// still the one the band is being measured against. A baseline out of range, or for a
// band or front end that has already reported, is not restored either; the count
// restored is returned.
func (s *Store) RestoreAGCBaselines(id string, bands []AGCBaseline, savedAt, now time.Time) int {
	if savedAt.IsZero() || savedAt.After(now) || now.Sub(savedAt) > agcRestoreMaxAge {
		return 0
	}
	s.rfMu.Lock()
	defer s.rfMu.Unlock()
	restored := 0
	for _, b := range bands {
		// A band's AGC is a 16-bit count; a front end's gain is a signed byte of dB,
		// whose lowest value means its PLL is not locked.
		low, high := 0.0, 65535.0
		if b.FrontEnd {
			low, high = -127, 127
		}
		if b.Block < 0 || b.Block > 255 || math.IsNaN(b.Baseline) || b.Baseline < low || b.Baseline > high ||
			b.BaselineAt.IsZero() || b.BaselineAt.After(savedAt) {
			continue
		}
		st := s.rf[id]
		if b.FrontEnd {
			if st != nil && st.frontEnds[uint8(b.Block)] != nil {
				continue
			}
		} else if st != nil && st.bands[b.Block] != nil {
			continue
		}
		baseline := agcBaseline{baseline: b.Baseline, haveBaseline: true, baselineAt: b.BaselineAt}
		for _, m := range b.Minutes {
			if !math.IsNaN(m.Median) && now.Sub(m.Start) <= agcBaselineWindow && !m.Start.After(now) {
				baseline.minutes = append(baseline.minutes, m)
			}
		}
		// A hold longer than the time since its baseline last moved, or a relearn
		// dated after the checkpoint itself, is not this collector's record: a
		// baseline does not move while its band is held away from it. The baseline
		// is kept and the implausible part dropped.
		if b.DepartedFor > 0 && b.DepartedFor <= savedAt.Sub(b.BaselineAt) {
			baseline.away = awayRun{side: +1, held: b.DepartedFor}
			if b.DepartedBelow {
				baseline.away.side = -1
			}
		}
		if at, from := b.RelearnedAt, b.RelearnedFrom; at != nil && from != nil && !at.IsZero() && !at.After(savedAt) &&
			!math.IsNaN(*from) && *from >= low && *from <= high {
			baseline.relearnedAt, baseline.relearnedFrom = *at, *from
		}
		if b.FrontEnd {
			if s.gainRestore[id] == nil {
				s.gainRestore[id] = map[uint8]agcBaseline{}
			}
			s.gainRestore[id][uint8(b.Block)] = baseline
		} else {
			if s.agcRestore[id] == nil {
				s.agcRestore[id] = map[int]agcBaseline{}
			}
			s.agcRestore[id][b.Block] = baseline
		}
		restored++
	}
	return restored
}
