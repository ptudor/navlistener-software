package integrity

import (
	"math"
	"slices"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/geo"
	"github.com/ptudor/gnss/physconst"
)

// Position-domain check names and versions.
const (
	CheckStaticPosition     = "static_position"
	CheckStationaryVelocity = "stationary_velocity"
	CheckMotionBound        = "motion_bound"
	CheckPositionVelocity   = "position_velocity"
	CheckMotionKinematics   = "motion_kinematics"
)

var (
	staticPositionInfo     = Info{Name: CheckStaticPosition, Version: 2, Domain: DomainPosition}
	stationaryVelocityInfo = Info{Name: CheckStationaryVelocity, Version: 1, Domain: DomainPosition}
	motionBoundInfo        = Info{Name: CheckMotionBound, Version: 1, Domain: DomainPosition}
	positionVelocityInfo   = Info{Name: CheckPositionVelocity, Version: 1, Domain: DomainPosition}
	motionKinematicsInfo   = Info{Name: CheckMotionKinematics, Version: 1, Domain: DomainPosition}
)

// Reason codes for the position checks.
const (
	ReasonNoSurveyedPosition = "no_surveyed_position"
	ReasonNo3DFix            = "no_3d_fix"
	ReasonNoSpeedAccuracy    = "no_speed_accuracy"
	ReasonNoMaxSpeed         = "no_max_speed"
	ReasonHorizontalError    = "horizontal_error"
	ReasonVerticalError      = "vertical_error"
	ReasonMeanOffset         = "mean_offset"
	ReasonSpeed              = "speed"
	ReasonMotionBound        = "motion_bound"
	ReasonReferenceReset     = "reference_reset"
	ReasonNoBaseEpoch        = "no_base_epoch"
	ReasonVelocityResidual   = "velocity_residual"
	// ReasonReceiverTimeReset marks the one epoch at which the receiver's reported
	// time stepped backwards by more than an epoch gap: the history was
	// re-anchored there instead of every later epoch being refused as out of order.
	ReasonReceiverTimeReset    = "receiver_time_reset"
	ReasonInsufficientAccuracy = "insufficient_accuracy"
	ReasonSolutionQuality      = "solution_quality"
	ReasonSegmentGap           = "segment_gap"
	ReasonRelocation           = "declared_relocation"
)

// ScaledBand is a threshold that scales with a reported accuracy:
// clamp(Sigmas × accuracy, Min, Max). Min keeps a receiver that reports an
// optimistic accuracy from tripping on ordinary noise; Max keeps one that reports a
// poor accuracy from widening the band without limit.
type ScaledBand struct {
	Sigmas float64 `json:"sigmas"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

func (b ScaledBand) at(accuracy float64) float64 {
	return math.Min(math.Max(b.Sigmas*accuracy, b.Min), b.Max)
}

// ScaledBands are the inconsistent and unassured thresholds of one measurement.
type ScaledBands struct {
	Inconsistent ScaledBand `json:"inconsistent"`
	Unassured    ScaledBand `json:"unassured"`
}

// classify returns the state for a value against both bands at an accuracy, and
// the two thresholds it applied.
func (b ScaledBands) classify(value, accuracy float64) (State, float64, float64) {
	inc, un := b.Inconsistent.at(accuracy), b.Unassured.at(accuracy)
	switch {
	case value > un:
		return Unassured, inc, un
	case value > inc:
		return Inconsistent, inc, un
	}
	return Assured, inc, un
}

// StaticPositionProfile holds the static_position operating points.
type StaticPositionProfile struct {
	// Horizontal and Vertical bands are in metres, scaled by the reported
	// horizontal and vertical accuracy.
	Horizontal ScaledBands `json:"horizontal"`
	Vertical   ScaledBands `json:"vertical"`
	// The mean offset over DriftWindow (needing at least DriftMinEpochs epochs)
	// beyond DriftHorizontalM/DriftVerticalM is inconsistent, and beyond the
	// unassured pair unassured: a slow drag the instantaneous bands allow. A
	// sustained mean is stronger evidence than one epoch, so its unassured bands
	// are tighter than the instantaneous ones.
	DriftWindow               time.Duration `json:"drift_window_ns"`
	DriftMinEpochs            int           `json:"drift_min_epochs"`
	DriftHorizontalM          float64       `json:"drift_horizontal_m"`
	DriftVerticalM            float64       `json:"drift_vertical_m"`
	DriftUnassuredHorizontalM float64       `json:"drift_unassured_horizontal_m"`
	DriftUnassuredVerticalM   float64       `json:"drift_unassured_vertical_m"`
}

// MotionBoundProfile holds the motion_bound operating points.
type MotionBoundProfile struct {
	// The distance from the reference epoch may not exceed
	// max speed × elapsed + Sigmas × (both 3D accuracies) + MarginM.
	Sigmas  float64 `json:"sigmas"`
	MarginM float64 `json:"margin_m"`
	// A reference older than MaxReferenceAge (receiver time) is replaced by the
	// current epoch, which is then unavailable.
	MaxReferenceAge time.Duration `json:"max_reference_age_ns"`
}

// PositionVelocityProfile holds the position_velocity operating points.
type PositionVelocityProfile struct {
	// Window is the position-difference interval; the base epoch may be up to
	// MaxSlack older than Window.
	Window   time.Duration `json:"window_ns"`
	MaxSlack time.Duration `json:"max_slack_ns"`
	// Bands are in m/s, scaled by the RMS speed accuracy over the window.
	Bands ScaledBands `json:"bands"`
}

// maxEpochGapMS bounds the receiver-time gap across which kinematic history is kept.
const maxEpochGapMS = 10_000

// epoch is one accepted 3D solution in the kinematic history.
type epoch struct {
	t      int64 // continuous receiver time, ms
	pos    gnss.ECEF
	vel    gnss.ECEF
	acc3D  float64
	sAcc   float64
	enu    [3]float64 // offset from the surveyed position, when one exists
	hasENU bool
	up     gnss.ECEF
}

// positionChecks evaluates the position domain from solution epochs.
type positionChecks struct {
	station     StationProfile
	surveyed    gnss.ECEF
	surveyedGeo geo.Geodetic

	lastTOW  uint32
	clock    int64 // continuous receiver time of the latest epoch, ms
	started  bool
	resynced bool    // the latest accepted epoch re-anchored receiver time (ReasonReceiverTimeReset)
	history  []epoch // accepted 3D epochs within the longest window, oldest first
	sumENU   [3]float64
	countENU int

	reference  *epoch // motion_bound's last epoch that was within bounds
	lastUsable int64
	haveUsable bool
	segmented  bool
}

func newPositionChecks(station StationProfile) *positionChecks {
	p := &positionChecks{station: station}
	if station.Position != nil {
		p.surveyedGeo = geo.Geodetic{Lat: geo.Rad(station.Position.LatDeg), Lon: geo.Rad(station.Position.LonDeg), Height: station.Position.HeightM}
		p.surveyed = geo.GeodeticToECEF(p.surveyedGeo, physconst.WGS84)
	}
	return p
}

// infos lists the position checks that apply to the station's installation.
func (p *positionChecks) infos() []Info {
	switch p.station.Mode {
	case ModeFixed:
		return []Info{staticPositionInfo, stationaryVelocityInfo, positionVelocityInfo}
	case ModeMobile:
		out := []Info{motionBoundInfo, positionVelocityInfo}
		if p.station.Motion.ReportedSpeed || p.station.Motion.MaxAccelerationMPS2 > 0 || p.station.Motion.MaxLateralAccelerationMPS2 > 0 || p.station.Motion.MaxVerticalSpeedMPS > 0 {
			out = append(out, motionKinematicsInfo)
		}
		return out
	}
	return []Info{positionVelocityInfo}
}

// accept advances the receiver clock with a new solution. It returns false for a
// duplicate or an epoch reordered by less than an epoch gap, which must not be
// evaluated again. A larger backward step is not reordering but the receiver's
// time being reset — a cold start that reported a default or RTC-derived time
// before its first time fix, a restart — and is treated as a gap: receiver time
// re-anchors at the new epoch, the kinematic history starts afresh, and the epoch
// is evaluated with ReasonReceiverTimeReset. Refusing it instead left lastTOW ahead
// of true time and silently rejected every genuine epoch until true time caught
// up, for as long as 3.5 days: all physics domains unavailable and no event raised.
func (p *positionChecks) accept(s Solution) bool {
	p.resynced = false
	p.segmented = false
	if !p.started {
		p.started, p.lastTOW = true, s.TOW
		return true
	}
	d := towDelta(p.lastTOW, s.TOW)
	switch {
	case d == 0:
		return false
	case d < 0 && -d <= maxEpochGapMS:
		return false // reordered within an epoch gap
	case d < 0:
		p.lastTOW = s.TOW
		p.resync()
		return true
	}
	p.lastTOW = s.TOW
	p.clock += d
	if p.station.Motion.ResetAfterGap && ((d > p.station.Motion.Gap.Milliseconds()) || (p.haveUsable && p.clock-p.lastUsable > p.station.Motion.Gap.Milliseconds())) {
		p.resync()
		p.resynced = false
		p.segmented = true
		p.haveUsable = false
	}
	if d > maxEpochGapMS {
		p.reset()
	}
	return true
}

// resync re-anchors receiver time at the current epoch after a backward step:
// the history and motion_bound's reference are discarded, since nothing before
// the step is comparable with anything after it.
func (p *positionChecks) resync() {
	p.reset()
	p.reference = nil
	p.resynced = true
}

func (p *positionChecks) reset() {
	p.history, p.sumENU, p.countENU = p.history[:0], [3]float64{}, 0
}

// A valid 3D fix can still lack inputs required by the installation.
// For example, SBF PVTGeodetic reports velocity without its accuracy.
func (p *positionChecks) solutionIssues(s Solution) []string {
	if !s.Usable3D() {
		return []string{ReasonNo3DFix}
	}
	m, f := p.station.Motion, p.station.Fixed
	if m == (MotionPolicy{}) && f == (FixedPolicy{}) {
		return nil
	}
	var issues []string
	if !validCoordinates(s) || !finite(s.VelN) || !finite(s.VelE) || !finite(s.VelD) ||
		(f != (FixedPolicy{}) && (s.NumSV < f.MinSV || (f.RequireGNSSOnly && s.FixType != Fix3D))) {
		issues = append(issues, ReasonSolutionQuality)
	}
	if !finite(s.SAccMPS) || s.SAccMPS <= 0 {
		issues = append(issues, ReasonNoSpeedAccuracy)
	}
	if !finite(s.HAccM) || !finite(s.VAccM) || s.HAccM <= 0 || s.VAccM <= 0 ||
		(m.MaxPositionAccuracyM > 0 && math.Max(s.HAccM, s.VAccM) > m.MaxPositionAccuracyM) ||
		(f.MaxHorizontalAccuracyM > 0 && s.HAccM > f.MaxHorizontalAccuracyM) ||
		(f.MaxVerticalAccuracyM > 0 && s.VAccM > f.MaxVerticalAccuracyM) {
		issues = append(issues, ReasonInsufficientAccuracy)
	}
	// Each check may append its own tracker reasons.
	return slices.Clip(issues)
}

// evaluate returns every applicable verdict for one accepted solution.
func (p *positionChecks) evaluate(s Solution, prof Profile) map[string]Verdict {
	out := map[string]Verdict{}
	issues := p.solutionIssues(s)
	usable := len(issues) == 0
	if !usable && (p.station.Motion != (MotionPolicy{}) || p.station.Fixed != (FixedPolicy{})) {
		p.reset()
	}
	var e epoch
	if usable {
		e = epoch{t: p.clock, pos: s.ecef(), vel: s.velocityECEF(), acc3D: math.Hypot(s.HAccM, s.VAccM), sAcc: s.SAccMPS}
		_, _, e.up = geo.ENUBasis(s.geodetic())
		if p.station.Position != nil {
			east, north, up := geo.ENU(e.pos.Sub(p.surveyed), p.surveyedGeo)
			e.enu, e.hasENU = [3]float64{east, north, up}, true
		}
	}
	window := prof.PositionVelocity.Window + prof.PositionVelocity.MaxSlack
	if prof.StaticPosition.DriftWindow > window {
		window = prof.StaticPosition.DriftWindow
	}
	p.trim(p.clock - window.Milliseconds())

	switch p.station.Mode {
	case ModeFixed:
		out[CheckStaticPosition] = p.staticPosition(s, e, issues, prof.StaticPosition)
		out[CheckStationaryVelocity] = stationaryVelocity(s, issues, prof.StationaryVelocity)
	case ModeMobile:
		out[CheckMotionBound] = p.motionBound(e, issues, prof.MotionBound)
		if p.station.Motion != (MotionPolicy{}) {
			out[CheckMotionKinematics] = p.kinematics(s, e, issues)
		}
	}
	out[CheckPositionVelocity] = p.positionVelocity(e, issues, prof.PositionVelocity)
	if p.resynced {
		for name, v := range out {
			v.Reasons = appendReason(v.Reasons, ReasonReceiverTimeReset)
			out[name] = v
		}
	}

	if usable {
		p.lastUsable, p.haveUsable = p.clock, true
		p.history = append(p.history, e)
		if e.hasENU {
			for i := range e.enu {
				p.sumENU[i] += e.enu[i]
			}
			p.countENU++
		}
	}
	return out
}

// trim drops history older than the cutoff (receiver time, ms).
func (p *positionChecks) trim(cutoff int64) {
	n := 0
	for n < len(p.history) && p.history[n].t < cutoff {
		if p.history[n].hasENU {
			for i := range p.history[n].enu {
				p.sumENU[i] -= p.history[n].enu[i]
			}
			p.countENU--
		}
		n++
	}
	p.history = p.history[n:]
}

func (p *positionChecks) staticPosition(s Solution, e epoch, issues []string, prof StaticPositionProfile) Verdict {
	switch {
	case p.station.Position == nil:
		return Verdict{State: Unavailable, Reasons: []string{ReasonNoSurveyedPosition}}
	case len(issues) > 0:
		return Verdict{State: Unavailable, Reasons: issues}
	}
	if p.station.Fixed.DisplacementM > 0 || p.station.Fixed.VerticalDisplacementM > 0 {
		return p.displacement(s, e)
	}
	h, v := math.Hypot(e.enu[0], e.enu[1]), math.Abs(e.enu[2])
	hs, hInc, hUn := prof.Horizontal.classify(h, s.HAccM)
	vs, vInc, vUn := prof.Vertical.classify(v, s.VAccM)
	verdict := Verdict{
		State: worse(hs, vs),
		Metrics: map[string]float64{
			"east_m": e.enu[0], "north_m": e.enu[1], "up_m": e.enu[2],
			"horizontal_m": h, "vertical_m": v, "h_acc_m": s.HAccM, "v_acc_m": s.VAccM,
		},
		Thresholds: map[string]float64{
			"horizontal_inconsistent_m": hInc, "horizontal_unassured_m": hUn,
			"vertical_inconsistent_m": vInc, "vertical_unassured_m": vUn,
			"mean_horizontal_inconsistent_m": prof.DriftHorizontalM, "mean_vertical_inconsistent_m": prof.DriftVerticalM,
			"mean_horizontal_unassured_m": prof.DriftUnassuredHorizontalM, "mean_vertical_unassured_m": prof.DriftUnassuredVerticalM,
		},
	}
	if hs != Assured {
		verdict.Reasons = append(verdict.Reasons, ReasonHorizontalError)
	}
	if vs != Assured {
		verdict.Reasons = append(verdict.Reasons, ReasonVerticalError)
	}
	// The mean includes this epoch; history holds the earlier ones in the window.
	n := p.countENU + 1
	verdict.Metrics["mean_epochs"] = float64(n)
	if n >= prof.DriftMinEpochs {
		me := (p.sumENU[0] + e.enu[0]) / float64(n)
		mn := (p.sumENU[1] + e.enu[1]) / float64(n)
		mu := (p.sumENU[2] + e.enu[2]) / float64(n)
		mh, mv := math.Hypot(me, mn), math.Abs(mu)
		verdict.Metrics["mean_horizontal_m"], verdict.Metrics["mean_vertical_m"] = mh, mv
		switch {
		case mh > prof.DriftUnassuredHorizontalM || mv > prof.DriftUnassuredVerticalM:
			verdict.State = worse(verdict.State, Unassured)
			verdict.Reasons = append(verdict.Reasons, ReasonMeanOffset)
		case mh > prof.DriftHorizontalM || mv > prof.DriftVerticalM:
			verdict.State = worse(verdict.State, Inconsistent)
			verdict.Reasons = append(verdict.Reasons, ReasonMeanOffset)
		}
	}
	return verdict
}

func stationaryVelocity(s Solution, issues []string, bands ScaledBands) Verdict {
	if len(issues) > 0 {
		return Verdict{State: Unavailable, Reasons: issues}
	}
	speed := math.Sqrt(s.VelN*s.VelN + s.VelE*s.VelE + s.VelD*s.VelD)
	state, inc, un := bands.classify(speed, s.SAccMPS)
	v := Verdict{
		State:      state,
		Metrics:    map[string]float64{"speed_mps": speed, "s_acc_mps": s.SAccMPS},
		Thresholds: map[string]float64{"speed_inconsistent_mps": inc, "speed_unassured_mps": un},
	}
	if state != Assured {
		v.Reasons = []string{ReasonSpeed}
	}
	return v
}

func (p *positionChecks) motionBound(e epoch, issues []string, prof MotionBoundProfile) Verdict {
	switch {
	case p.station.MaxSpeedMPS <= 0:
		return Verdict{State: Unavailable, Reasons: []string{ReasonNoMaxSpeed}}
	case len(issues) > 0:
		return Verdict{State: Unavailable, Reasons: issues}
	case p.reference == nil || time.Duration(e.t-p.reference.t)*time.Millisecond > prof.MaxReferenceAge:
		ref := e
		p.reference = &ref
		return Verdict{State: Unavailable, Reasons: []string{ReasonReferenceReset}}
	}
	ref := p.reference
	elapsed := float64(e.t-ref.t) / 1000
	dist := e.pos.Sub(ref.pos).Norm()
	bound := p.station.MaxSpeedMPS*elapsed + prof.Sigmas*(e.acc3D+ref.acc3D) + prof.MarginM
	v := Verdict{
		State:      Assured,
		Metrics:    map[string]float64{"distance_m": dist, "elapsed_s": elapsed},
		Thresholds: map[string]float64{"bound_m": bound, "max_speed_mps": p.station.MaxSpeedMPS},
	}
	if dist > bound {
		v.State, v.Reasons = Unassured, []string{ReasonMotionBound}
		return v
	}
	cur := e
	p.reference = &cur
	return v
}

func (p *positionChecks) positionVelocity(e epoch, issues []string, prof PositionVelocityProfile) Verdict {
	if len(issues) > 0 {
		return Verdict{State: Unavailable, Reasons: issues}
	}
	window, slack := prof.Window.Milliseconds(), prof.MaxSlack.Milliseconds()
	base := -1
	for i := len(p.history) - 1; i >= 0; i-- {
		if e.t-p.history[i].t >= window {
			base = i
			break
		}
	}
	if base < 0 || e.t-p.history[base].t > window+slack {
		return Verdict{State: Unavailable, Reasons: []string{ReasonNoBaseEpoch}}
	}
	span := p.history[base:]
	dt := float64(e.t-span[0].t) / 1000
	derived := e.pos.Sub(span[0].pos).Scale(1 / dt)
	// The reported velocity's time integral over the same interval, by the
	// trapezoid rule over the accepted epochs.
	var integral gnss.ECEF
	var sumSAcc2 float64
	prev := span[0]
	for _, cur := range append(span[1:len(span):len(span)], e) {
		step := float64(cur.t-prev.t) / 1000
		integral = integral.Add(prev.vel.Add(cur.vel).Scale(step / 2))
		prev = cur
	}
	for _, x := range span {
		sumSAcc2 += x.sAcc * x.sAcc
	}
	sumSAcc2 += e.sAcc * e.sAcc
	reported := integral.Scale(1 / dt)
	residual := derived.Sub(reported).Norm()
	sAcc := math.Sqrt(sumSAcc2 / float64(len(span)+1))
	state, inc, un := prof.Bands.classify(residual, sAcc)
	v := Verdict{
		State: state,
		Metrics: map[string]float64{
			"residual_mps": residual, "derived_speed_mps": derived.Norm(), "reported_speed_mps": reported.Norm(),
			"interval_s": dt, "s_acc_mps": sAcc,
		},
		Thresholds: map[string]float64{"residual_inconsistent_mps": inc, "residual_unassured_mps": un},
	}
	if state != Assured {
		v.Reasons = []string{ReasonVelocityResidual}
	}
	return v
}
