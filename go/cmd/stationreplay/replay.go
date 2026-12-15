package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ptudor/navlistener/internal/detect"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
	"github.com/ptudor/navlistener/internal/state"
)

// record is one line of the replay timeline: a change in a station's assessment, or
// a confirmed station event.
type record struct {
	Time              time.Time                  `json:"time"`
	Kind              string                     `json:"kind"`
	Station           string                     `json:"station"`
	State             string                     `json:"state,omitempty"`
	Score             *float64                   `json:"score,omitempty"`
	UnassuredDomains  []integrity.Domain         `json:"unassured_domains,omitempty"`
	SpoofingIndicated *bool                      `json:"spoofing_indicated,omitempty"`
	Checks            map[string]integrity.State `json:"checks,omitempty"`
	ConfigHash        string                     `json:"config_hash,omitempty"`
	Type              string                     `json:"type,omitempty"`
	OldValue          string                     `json:"old_value,omitempty"`
	NewValue          string                     `json:"new_value,omitempty"`
	Severity          *int                       `json:"severity,omitempty"`
	Message           string                     `json:"message,omitempty"`
}

// replayer applies stored station inputs to a fresh live state in collector receipt
// order and runs the station detectors on the collector's cadence, so the timeline is
// what the live collector would have produced from the same inputs.
type replayer struct {
	live       *state.Store
	det        *detect.Detector
	interval   time.Duration
	next       time.Time
	started    bool
	ctx        context.Context
	err        error
	out        func(record) error
	compare    bool
	eventCount int
	last       map[string]string // station -> the assessment last emitted, as a comparable key
	events     []detect.Event
	inputs     int
}

func newTimeline(ctx context.Context, cfg *state.IntegrityConfig, interval time.Duration, compare bool, out func(record) error) *replayer {
	live := state.New(1)
	live.SetIntegrity(cfg)
	return &replayer{ctx: ctx, compare: compare, live: live, det: detect.New(0), interval: interval, out: out, last: map[string]string{}}
}

// apply runs every detector tick due before the frame's receipt, then applies it.
func (r *replayer) apply(f *ingest.RawFrame) {
	r.applyReceipt(f, false)
}

// Reconstruct freshness on the collector's recorded clock. Only rows from
// before receipt clocks were recorded use the approximate historical mode.
func (r *replayer) applyReceipt(f *ingest.RawFrame, approximate bool) string {
	at := f.LocalRecv()
	r.advance(at)
	if r.err != nil {
		return ""
	}
	if !approximate {
		if reason := f.LiveRejection(at); reason != "" {
			return reason
		}
	}
	r.live.Apply(f)
	r.inputs++
	return ""
}

// advance runs the detector ticks due at or before to. The first tick falls one
// interval after the first input, as the live ticker's phase is not recorded.
func (r *replayer) advance(to time.Time) {
	if r.err != nil {
		return
	}
	if r.err = r.ctx.Err(); r.err != nil {
		return
	}
	if !r.started {
		r.started, r.next = true, to.Add(r.interval)
		return
	}
	for !r.next.After(to) {
		if r.err = r.ctx.Err(); r.err != nil {
			return
		}
		r.tick(r.next)
		if r.err != nil {
			return
		}
		r.next = r.next.Add(r.interval)
	}
}

// tick evaluates every station at now, in the live detector's order.
func (r *replayer) tick(now time.Time) {
	assessments := r.live.FeedStationIntegrity(now)
	for _, id := range slices.Sorted(maps.Keys(assessments)) {
		r.emitAssessment(now, id, assessments[id])
		if r.err != nil {
			return
		}
	}
	events := r.det.TickStations(now, r.live.FeedStationRF(now))
	events = append(events, r.det.TickIntegrity(now, assessments)...)
	for _, e := range events {
		sev := e.Severity
		r.emit(record{Time: e.Time, Kind: "event", Station: e.SV, Type: e.Type, OldValue: e.OldValue,
			NewValue: e.NewValue, Severity: &sev, Message: e.Message})
		if r.err != nil {
			return
		}
	}
	r.eventCount += len(events)
	if r.compare {
		r.events = append(r.events, events...)
	}
}

func (r *replayer) emit(rec record) {
	if err := r.out(rec); err != nil {
		r.err = fmt.Errorf("write timeline: %w", err)
	}
}

func (r *replayer) emitAssessment(now time.Time, id string, a integrity.Assessment) {
	checks := make(map[string]integrity.State, len(a.Checks))
	key := string(a.State)
	for _, c := range a.Checks {
		checks[c.Check] = c.State
		key += "|" + c.Check + "=" + string(c.State)
	}
	if r.last[id] == key {
		return
	}
	r.last[id] = key
	spoofing := a.SpoofingIndicated
	r.emit(record{Time: now, Kind: "assessment", Station: id, State: string(a.State), Score: a.Score,
		UnassuredDomains: a.UnassuredDomains, SpoofingIndicated: &spoofing, Checks: checks, ConfigHash: a.ConfigHash})
}

// finish runs the ticks due through until.
func (r *replayer) finish(until time.Time) {
	if r.started {
		r.advance(until)
	}
}
