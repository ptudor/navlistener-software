package main

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/state"
)

// The timing extension carries the receiver, reception and rail alarm masks.
// Causes are independent, so a report may increment several counters.
var attentionCauses = [...]struct {
	bit  uint16
	name string
}{
	{1, "silent"}, {2, "antenna_short"}, {4, "antenna_open"},
	{8, "warning"}, {16, "critical"}, {32, "authenticity"},
	{256, "reception"}, {512, "rail"},
}

// Count samples, including brief indications between scrapes. Only the admitted
// source and a bounded vocabulary are labels. Frequencies stay in private history.
var receiverReports = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "navlistener_receiver_indications_total",
	Help: "Live receiver and ATTENTION observations by station, measurement and state.",
}, []string{"station", "measurement", "state"})

func recordReceiver(f *ingest.RawFrame) {
	if f.RF == nil && f.Details == nil && f.Solution == nil {
		return
	}
	// Pre-create each possible state with the first sample so increase()
	// includes the first brief warning after a quiet baseline.
	initStates := func(measurement string, states ...string) {
		for _, v := range states {
			receiverReports.WithLabelValues(f.Source, measurement, v)
		}
	}
	count := func(m, v string) {
		if v != "" {
			receiverReports.WithLabelValues(f.Source, m, v).Inc()
		}
	}
	flagged := false
	if f.RF != nil {
		r := state.ReadReceiver(f.RF)
		if r.Interference != "" {
			initStates("interference", interferenceStates...)
			recordRFSecond(f, r.Interference)
		}
		if r.Authenticity != "" {
			initStates("authenticity", "clear", "signal_suspect", "message_failed", "signal_and_message")
			flagged = r.Authenticity != "clear"
		}
		count("interference", r.Interference)
		count("authenticity", r.Authenticity)
	}
	if f.Solution != nil {
		if v := state.NAVStatusIndication(f.Solution.Status); v != "" {
			initStates("nav_status", "clear", "signal_suspect")
			count("nav_status", v)
			flagged = flagged || v != "clear"
		}
	}
	if f.Details != nil && f.Details.Attention != nil {
		a := f.Details.Attention
		initStates("lamp", "off", "steady", "flashing")
		initStates("matched", "one_second", "three_seconds", "record_only")
		count("lamp", a.Lamp)
		if a.Matched {
			count("matched", a.Mode)
		}
		for _, cause := range attentionCauses {
			initStates("cause", cause.name)
			if a.Active&cause.bit != 0 {
				count("cause", cause.name)
			}
		}
		flagged = flagged || a.Active&32 != 0
	}
	readings.observe(f, flagged)
}
