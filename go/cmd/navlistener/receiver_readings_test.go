package main

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/ptudor/navlistener/internal/ingest"
)

func TestSecurityLogSnapshots(t *testing.T) {
	r := &receiverReadings{groups: make(map[readingKey]readingGroup)}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(r)
	at := time.Now().Truncate(time.Second).Add(-10 * time.Second)
	report := func(offset int, events ...ingest.SecurityEvent) {
		r.observe(&ingest.RawFrame{Source: "station", Recv: at.Add(time.Duration(offset) * time.Second),
			RecvLocal: at.Add(9 * time.Second), RecvStamped: true, RF: &ingest.RawRF{SecurityLog: &events}}, false)
	}
	check := func(offset, count int) {
		t.Helper()
		fields := map[string]float64{}
		events := map[string]float64{}
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			for _, point := range family.Metric {
				labels := map[string]string{}
				for _, label := range point.Label {
					labels[label.GetName()] = label.GetValue()
				}
				if key := labels["field"]; key != "" {
					fields[key] = point.Gauge.GetValue()
				} else {
					events[labels["slot"]+" "+labels["detection"]+" "+labels["transition"]] = point.Gauge.GetValue()
				}
			}
		}
		if len(fields) != 2 || fields["siglog_time"] != float64(at.Unix()+int64(offset)) ||
			fields["siglog_count"] != float64(count) || len(events) != count {
			t.Fatal(fields, events)
		}
		if count == 2 && (events["0 Jamming Started"] != float64(at.Unix()-42) || events["1 Unknown Unknown"] != -1) {
			t.Fatal(events)
		}
	}
	old := ingest.SecurityEvent{AgeSeconds: 0xffffffff, Detection: 255, Event: 255}
	report(0, ingest.SecurityEvent{AgeSeconds: 42, Detection: 4}, old)
	check(0, 2)
	report(5, ingest.SecurityEvent{AgeSeconds: 47, Detection: 4}, old)
	check(5, 2)
	report(4) // an older empty poll cannot erase a more recent log
	check(5, 2)
	report(6)
	check(6, 0)
	report(7, make([]ingest.SecurityEvent, 18)...)
	check(7, 16)
	if len(r.snapshot(at.Add(98*time.Second))) != 0 {
		t.Fatal("expired security log retained")
	}
}

func TestIndependentReceiverMeasurements(t *testing.T) {
	r := &receiverReadings{groups: make(map[readingKey]readingGroup)}
	now := time.Unix(1700000000, 0)
	fields := func(at time.Time) map[string]float64 {
		values := map[string]float64{}
		for _, point := range r.snapshot(at) {
			var m dto.Metric
			if err := point.Write(&m); err != nil {
				t.Fatal(err)
			}
			for _, label := range m.Label {
				if label.GetName() == "field" {
					values[label.GetValue()] = m.Gauge.GetValue()
				}
			}
		}
		return values
	}
	channel := ingest.TimingChannel{Flags: 1, LastRiseMS: 2000}
	f := &ingest.RawFrame{Source: "test", Recv: now, Details: &ingest.ObserverDetails{
		UptimeMS: 3000, Timing: &ingest.BoardTiming{GNSS: channel},
	}}
	r.observe(f, false)
	f.Details = nil
	p := &ingest.SolutionPVT{FixType: 3, FixFlags: ingest.FixFlagOK, HAccMM: 1200}
	f.Solution = &ingest.ReceiverSolution{PVT: p}
	r.observe(f, false)
	f.Solution = &ingest.ReceiverSolution{Status: &ingest.SolutionStatus{SpoofState: 2}}
	r.observe(f, true)
	v := fields(now)
	if v["pps"] != 1 || v["pps_time"] != float64(now.Unix()) || v["nav_spoof"] != 2 || v["fix"] != 1 || v["accuracy_m"] != 1.2 {
		t.Fatal(v)
	}
	f.Recv = now.Add(time.Second)
	p.PosFlags = ingest.PosFlagInvalidLLH
	f.Solution = &ingest.ReceiverSolution{PVT: p}
	r.observe(f, false)
	f.Solution = nil
	f.Details = &ingest.ObserverDetails{Timing: &ingest.BoardTiming{}}
	r.observe(f, false)
	v = fields(f.Recv)
	fix, exists := v["fix"]
	if !exists || fix != 0 || v["nav_spoof"] != 2 {
		t.Fatal(v)
	}
	for _, field := range []string{"accuracy_m", "pps", "pps_time", "lamp"} {
		if _, ok := v[field]; ok {
			t.Fatalf("unexpected %s in %v", field, v)
		}
	}
	v = fields(now.Add(21 * time.Second))
	if _, ok := v["nav_spoof"]; ok || v["fix_time"] != float64(f.Recv.Unix()) {
		t.Fatal("NAV-STATUS did not expire independently", v)
	}
	if v["last_auth_flag"] != float64(now.Unix()) || len(fields(now.Add(4*time.Minute))) != 0 {
		t.Fatal("brief flag must survive a scrape, then expire", v)
	}
}

func TestReceiverStatusCounters(t *testing.T) {
	count := func(measurement, state string) float64 {
		return testutil.ToFloat64(receiverReports.WithLabelValues(t.Name(), measurement, state))
	}
	clearBefore, suspectBefore := count("nav_status", "clear"), count("nav_status", "signal_suspect")
	other := count("authenticity", "signal_suspect")
	for _, value := range []byte{0, 1, 2, 3} {
		recordReceiver(&ingest.RawFrame{Source: t.Name(), Recv: time.Now(), Solution: &ingest.ReceiverSolution{
			Status: &ingest.SolutionStatus{SpoofState: value},
		}})
	}
	if count("nav_status", "clear")-clearBefore != 1 || count("nav_status", "signal_suspect")-suspectBefore != 2 ||
		count("authenticity", "signal_suspect") != other {
		t.Fatal("NAV-STATUS must exclude unknown samples and have its own denominator")
	}
}

func TestReceiverCauseCounters(t *testing.T) {
	value := func(name string) float64 {
		return testutil.ToFloat64(receiverReports.WithLabelValues(t.Name(), "cause", name))
	}
	before := make(map[string]float64)
	for _, cause := range attentionCauses {
		before[cause.name] = value(cause.name)
	}
	a := &ingest.BoardAttention{Active: 2 | 8 | 256 | 512, Displayed: 2 | 8 | 32 | 256 | 512, Lamp: "flashing"}
	recordReceiver(&ingest.RawFrame{Source: t.Name(), Recv: time.Now(), Details: &ingest.ObserverDetails{Attention: a}})
	for name, v := range before {
		want := name == "antenna_short" || name == "warning" || name == "rail" || name == "reception"
		if (value(name)-v == 1) != want {
			t.Errorf("unexpected count for %s", name)
		}
	}
}

func TestReceiverMeasurementReplacement(t *testing.T) {
	r := &receiverReadings{groups: make(map[readingKey]readingGroup)}
	now := time.Now()
	f := &ingest.RawFrame{Source: "station", Recv: now, RF: &ingest.RawRF{RFStatus: &ingest.SBFRFStatus{Bands: make([]ingest.SBFRFBand, 40)}}}
	r.observe(f, false)
	if n := len(r.snapshot(now)); n != 3+4*16 {
		t.Fatal(n)
	}
	f.RF.RFStatus.Bands = nil
	f.Recv = now.Add(-time.Second)
	r.observe(f, false)
	if n := len(r.snapshot(now)); n != 3+4*16 {
		t.Fatal("reordered sample", n)
	}
	f.Recv = now.Add(time.Second)
	r.observe(f, false)
	if n := len(r.snapshot(now)); n != 3 {
		t.Fatal("phantom band", n)
	}
	if n := len(r.snapshot(now.Add(time.Minute))); n != 0 {
		t.Fatal("stale", n)
	}
}
