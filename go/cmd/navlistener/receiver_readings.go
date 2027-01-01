package main

import (
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/ptudor/navlistener/internal/ingest"
)

// Expose bounded, current station observations only on the private metrics
// listener. Slots are array positions, never frequencies or receiver text.
// Replace a complete group on every report so vanished bands disappear.
type readingKey struct{ station, group string }
type readingGroup struct {
	at      time.Time
	ttl     time.Duration
	points  []prometheus.Metric
	session string
}
type receiverReadings struct {
	sync.Mutex
	groups     map[readingKey]readingGroup
	deliveries deliveryBook
}

var readings = &receiverReadings{groups: make(map[readingKey]readingGroup)}
var readingDesc = prometheus.NewDesc("navlistener_receiver_reading",
	"Recent receiver readings by station, field and zero-based slot. Timestamp fields are Unix seconds.",
	[]string{"station", "field", "slot"}, nil)
var securityEventDesc = prometheus.NewDesc("navlistener_receiver_security_event_timestamp_seconds",
	"Estimated event time in the latest SEC-SIGLOG snapshot, or -1 for an event over 45 days old.",
	[]string{"station", "slot", "detection", "transition"}, nil)

// SEC-SIGLOG v1. Keep the label vocabulary bounded even for reserved codes.
var logDetections = [...]string{"Simulated signal", "Abnormal signal", "INS/GNSS mismatch",
	"Abrupt signal change", "Jamming", "Authentication failure", "Replayed signals"}
var logTransitions = [...]string{"Started", "Stopped", "Triggered", "Timed out"}

func securityLabel(names []string, code byte) string {
	if int(code) < len(names) {
		return names[code]
	}
	return "Unknown"
}

func init() { prometheus.MustRegister(readings) }
func (*receiverReadings) Describe(ch chan<- *prometheus.Desc) {
	ch <- readingDesc
	ch <- securityEventDesc
}
func (r *receiverReadings) snapshot(now time.Time) []prometheus.Metric {
	r.Lock()
	defer r.Unlock()
	var points []prometheus.Metric
	for k, g := range r.groups {
		if now.Sub(g.at) > g.ttl {
			delete(r.groups, k)
			continue
		}
		points = append(points, g.points...)
	}
	return points
}
func (r *receiverReadings) Collect(ch chan<- prometheus.Metric) {
	now := time.Now()
	for _, m := range r.deliveries.snapshot(now) {
		ch <- m
	}
	for _, m := range r.snapshot(now) {
		ch <- m
	}
}

// Call only after live admission. Retain the last observation across a lost
// socket. Neither a new handshake nor an old replay proves current delivery.
func (r *receiverReadings) delivery(f *ingest.RawFrame) {
	if f.Details != nil {
		return
	}
	at := f.ObservationTime().Truncate(time.Second)
	k := readingKey{f.Source, "delivery"}
	r.Lock()
	defer r.Unlock()
	if at.After(r.groups[k].at) {
		point := prometheus.MustNewConstMetric(readingDesc, prometheus.GaugeValue,
			float64(at.Unix()), f.Source, "delivery_time", "0")
		r.groups[k] = readingGroup{at: at, ttl: 24 * time.Hour, points: []prometheus.Metric{point}}
	}
}

func (r *receiverReadings) observe(f *ingest.RawFrame, authenticityFlag bool) {
	at := f.ObservationTime()
	if at.IsZero() {
		return
	}
	var points []prometheus.Metric
	emit := func(field string, slot int, v float64) {
		points = append(points, prometheus.MustNewConstMetric(readingDesc, prometheus.GaugeValue, v, f.Source, field, strconv.Itoa(slot)))
	}
	put := func(field string, v int64) { emit(field, 0, float64(v)) }
	flag := func(field string, on bool) {
		if on {
			put(field, 1)
		} else {
			put(field, 0)
		}
	}
	finish := func(group string, ttl time.Duration) {
		k := readingKey{f.Source, group}
		r.Lock()
		if at.After(r.groups[k].at) {
			r.groups[k] = readingGroup{at, ttl, points, f.Session}
		}
		r.Unlock()
		points = nil
	}
	const recent = 20 * time.Second
	// Independent five-minute check-ins. Expire after two missed reports.
	const boardTTL = 11 * time.Minute
	// A timing report from a fresh boot often arrives before either slow
	// check-in. Retire both old groups immediately, even if still in TTL.
	if f.Details != nil && f.Session != "" {
		r.Lock()
		for _, group := range []string{"network", "resources"} {
			key := readingKey{f.Source, group}
			if old, ok := r.groups[key]; ok && old.session != f.Session && at.After(old.at) {
				delete(r.groups, key)
			}
		}
		r.Unlock()
	}
	if d := f.Details; d != nil && d.Network != nil {
		recordNetwork(f, put, flag, emit)
		finish("network", boardTTL)
	}
	if d := f.Details; d != nil && d.Resources != nil {
		b := d.Resources
		if d.Boot != nil {
			recordBoot(f)
			put("reset_code", int64(d.Boot.ResetCode))
			put("boot_uptime_s", int64(d.UptimeMS/1000))
			if d.Boot.FaultStreak != nil {
				put("fault_streak", int64(*d.Boot.FaultStreak))
			}
		}
		put("buffer_time", at.Unix())
		put("buffer_used", int64(b.Used))
		put("buffer_capacity", int64(b.Capacity))
		put("buffer_records", int64(b.Queued))
		emit("buffer_drops", 0, float64(b.Dropped))
		flag("buffer_psram", b.SpoolPSRAM)
		put("psram_free", int64(b.PSRAMFree))
		if b.Capacity > 0 {
			emit("buffer_fraction", 0, float64(b.Used)/float64(b.Capacity))
		}
		finish("resources", boardTTL)
	}
	// Retain the actual observation time through several scrapes, even when
	// the first report after startup was flagged and a clear follows at once.
	if authenticityFlag {
		put("last_auth_flag", at.Unix())
		finish("auth_flag", 3*time.Minute)
	}
	if d := f.Details; d != nil && d.Attention != nil {
		a := d.Attention
		put("lamp_time", at.Unix())
		flag("panel", a.Panel)
		put("active", int64(a.Active))
		put("displayed", int64(a.Displayed))
		put("lamp", map[string]int64{"off": 0, "steady": 1, "flashing": 2}[a.Lamp])
		put("policy", map[string]int64{"normal": 0, "three_seconds": 1, "one_second": 2, "record_only": 3}[a.Mode])
		put("period_ms", int64(a.PeriodMS))
		put("signature", int64(a.Signature))
		put("crossings", int64(a.Crossings))
		put("matches", int64(a.Matches))
		finish("lamp", recent)
	}
	if d := f.Details; d != nil && d.Timing != nil {
		if ch := d.Timing.GNSS; ch.Flags&1 != 0 {
			put("pps_time", at.Unix())
			flag("pps", ch.LastRiseMS > 0 && d.UptimeMS >= ch.LastRiseMS && d.UptimeMS-ch.LastRiseMS <= 1500)
		}
		finish("pps", recent)
	}
	if f.Solution != nil && f.Solution.Status != nil {
		put("nav_status_time", at.Unix())
		put("nav_spoof", int64(f.Solution.Status.SpoofState))
		finish("nav_status", recent)
	}
	if f.Solution != nil && f.Solution.PVT != nil {
		p := f.Solution.PVT
		put("fix_time", at.Unix())
		put("fix_type", int64(p.FixType))
		valid := p.FixFlags&ingest.FixFlagOK != 0 && p.PosFlags&ingest.PosFlagInvalidLLH == 0 && p.FixType >= 2 && p.FixType <= 4
		flag("fix", valid)
		put("satellites", int64(p.NumSV))
		if valid && p.HAccMM != 0 && p.HAccMM != 0xffffffff {
			emit("accuracy_m", 0, float64(p.HAccMM)/1000)
		}
		finish("fix", recent)
	}
	rf := f.RF
	if rf == nil {
		return
	}
	// A poll returns the entire receiver log, including old events. Replace
	// the snapshot atomically, even when empty. Never feed these into alerts.
	if log := rf.SecurityLog; log != nil {
		events := (*log)[:min(len(*log), 16)]
		put("siglog_time", at.Unix())
		put("siglog_count", int64(len(events)))
		for i, e := range events {
			when := int64(-1)
			if e.AgeSeconds != 0xffffffff {
				when = at.Unix() - int64(e.AgeSeconds)
			}
			points = append(points, prometheus.MustNewConstMetric(securityEventDesc, prometheus.GaugeValue,
				float64(when), f.Source, strconv.Itoa(i), securityLabel(logDetections[:], e.Detection),
				securityLabel(logTransitions[:], e.Event)))
		}
		finish("siglog", 90*time.Second)
	}
	if s := rf.RFStatus; s != nil {
		put("rf_time", at.Unix())
		put("auth_flags", int64(s.Flags&3))
		put("band_count", int64(len(s.Bands)))
		for i, b := range s.Bands[:min(len(s.Bands), 16)] {
			emit("mode", i, float64(b.Mode))
			emit("center_hz", i, float64(b.CenterHz))
			emit("width_khz", i, float64(b.BandwidthKHz))
			emit("antenna", i, float64(b.Antenna))
			if b.PowerDBM != nil {
				emit("power_dbm", i, float64(*b.PowerDBM))
			}
		}
		finish("sbf", recent)
	}
	if s := rf.SignalSecurity; s != nil {
		put("security_time", at.Unix())
		if s.JamEnabled {
			put("security_jam", int64(s.JamState))
		}
		if s.SpoofEnabled {
			put("security_spoof", int64(s.SpoofState))
		}
		for i, c := range s.Centers[:min(len(s.Centers), 16)] {
			if c.Jammed {
				emit("flagged_hz", i, float64(c.KHz)*1000)
			}
		}
		finish("security", 45*time.Second)
	}
	if len(rf.Bands) > 0 {
		put("monitor_time", at.Unix())
		for i, b := range rf.Bands[:min(len(rf.Bands), 8)] {
			emit("block", i, float64(b.Block))
			emit("agc", i, float64(b.AGC))
			emit("noise", i, float64(b.NoiseLevel))
			emit("cw", i, float64(b.CWSuppress))
			emit("jam", i, float64(b.JamState))
		}
		finish("monitor", recent)
	}
	if s := rf.Status; s != nil {
		for i, b := range s.FrontEnds[:min(len(s.FrontEnds), 16)] {
			emit("front_end", i, float64(b.ID))
			if b.GainDB != nil {
				emit("gain_db", i, float64(*b.GainDB))
			}
		}
		finish("gain", recent)
	}
}
