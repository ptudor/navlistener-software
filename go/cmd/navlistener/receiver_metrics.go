package main

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/state"
)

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
	readings.observe(f)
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
	if f.RF != nil {
		r := state.ReadReceiver(f.RF)
		if r.Interference != "" {
			initStates("interference", "clear", "canceled", "unmitigated", "warning", "critical")
		}
		if r.Authenticity != "" {
			initStates("authenticity", "clear", "signal_suspect", "message_failed", "signal_and_message")
		}
		count("interference", r.Interference)
		count("authenticity", r.Authenticity)
	}
	if f.Details != nil && f.Details.Attention != nil {
		a := f.Details.Attention
		initStates("lamp", "off", "steady", "flashing")
		initStates("cause", "warning", "critical", "authenticity")
		initStates("matched", "one_second", "three_seconds", "record_only")
		count("lamp", a.Lamp)
		if a.Matched {
			count("matched", a.Mode)
		}
		if a.Active&8 != 0 {
			count("cause", "warning")
		}
		if a.Active&16 != 0 {
			count("cause", "critical")
		}
		if a.Active&32 != 0 {
			count("cause", "authenticity")
		}
	}
}
