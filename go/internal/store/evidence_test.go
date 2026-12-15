package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
)

func testEvidencePolicy() EvidencePolicy {
	return EvidencePolicy{PreRoll: 10 * time.Minute, PostRoll: time.Minute, Horizon: 6 * 24 * time.Hour, Batch: 50, MaxSamples: 100}
}

func TestEvidencePolicyValidate(t *testing.T) {
	if err := testEvidencePolicy().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*EvidencePolicy){
		"no pre-roll":       func(p *EvidencePolicy) { p.PreRoll = 0 },
		"negative post":     func(p *EvidencePolicy) { p.PostRoll = -time.Second },
		"horizon too short": func(p *EvidencePolicy) { p.Horizon = p.PostRoll },
		"no batch":          func(p *EvidencePolicy) { p.Batch = 0 },
		"no sample bound":   func(p *EvidencePolicy) { p.MaxSamples = 0 },
	} {
		p := testEvidencePolicy()
		mutate(&p)
		if p.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestEvidenceSampleColumnsMatchSchema(t *testing.T) {
	if len(evidenceSampleColumns) != 4+len(rfColumns) || evidenceSampleColumns[4] != "ts" {
		t.Fatalf("evidence sample columns = %v", evidenceSampleColumns)
	}
	// Every origin selects exactly one expression per column.
	for origin, sel := range evidenceSelect {
		if n := len(strings.Split(sel, ", ")); n != len(rfColumns) {
			t.Fatalf("%s select has %d expressions, want %d", origin, n, len(rfColumns))
		}
	}
}

func TestEvidenceQueryValidate(t *testing.T) {
	op := identity.Audience{Kind: identity.AudienceOperator, ID: "c1"}
	for name, q := range map[string]EvidenceQuery{
		"public":       {Audience: identity.Audience{Kind: identity.AudiencePublic}, Seq: 1, Limit: 10},
		"zero id":      {Audience: op, Seq: 0, Limit: 10},
		"limit":        {Audience: op, Seq: 1, Limit: EvidenceMaxLimit + 1},
		"offset":       {Audience: op, Seq: 1, Limit: 1, Offset: -1},
		"bad audience": {Audience: identity.Audience{Kind: "galaxy", ID: "x"}, Seq: 1, Limit: 1},
	} {
		if q.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := (EvidenceQuery{Audience: op, Seq: 1, Limit: 1}).Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationEventEvidenceCapture stores RF, solution and board samples for two
// organizations' views of one station, confirms events in an operator and an
// organization audience, and checks that capture copies each audience's own window,
// runs once, honors the sample bound and serves the bundle back.
func TestIntegrationEventEvidenceCapture(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: testDSN(t)}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	collector := fmt.Sprintf("evidence-c%d", now.UnixNano())
	station := fmt.Sprintf("evidence-station-%d", now.UnixNano())
	eventTime := now.Add(-2 * time.Minute)

	var frames []*NavFrame
	seq := uint64(0)
	add := func(at time.Time, org string, rf *RFSample, board *BoardSample) {
		seq++
		frames = append(frames, &NavFrame{Ts: at, ReceivedAt: at, SourceID: station, OrganizationID: org,
			CollectorInstanceID: collector, Session: "boot", SourceSeq: seq, HasSourceSeq: true,
			Raw: []byte{1, byte(seq)}, RF: rf, Board: board})
	}
	for i := 0; i < 5; i++ {
		at := eventTime.Add(time.Duration(-i) * time.Minute)
		add(at, "org-a", &RFSample{Kind: "solution", Data: []byte(`{"pvt":{"tow_ms":1}}`)}, nil)
		add(at, "org-b", &RFSample{Kind: "jamming", Data: []byte(`{"Bands":[]}`)}, nil)
		stamp := at
		add(at, "org-a", nil, &BoardSample{Kind: "timing", SampleTime: &stamp, Data: []byte(`{"uptime_ms":1}`)})
	}
	// Outside the window on both sides.
	add(eventTime.Add(-11*time.Minute), "org-a", &RFSample{Kind: "solution", Data: []byte(`{}`)}, nil)
	add(eventTime.Add(2*time.Minute), "org-a", &RFSample{Kind: "solution", Data: []byte(`{}`)}, nil)
	if n, err := s.persistAtomicOnce(ctx, frames); err != nil || n != int64(len(frames)) {
		t.Fatalf("persist samples: %d %v", n, err)
	}

	operator := identity.Audience{Kind: identity.AudienceOperator, ID: collector}
	orgA := identity.Audience{Kind: identity.AudienceOrganization, ID: "org-a"}
	write := func(a identity.Audience, typ string) int64 {
		id, err := s.WriteEvent(ctx, EventRow{Audience: a.Key(), Time: eventTime, SV: station, Type: typ,
			OldValue: "ok", NewValue: "suspected", Severity: 2, Raw: []byte(`{"station":"` + station + `"}`),
			DedupeKey: fmt.Sprintf("%s-%s-%d", typ, a.Key(), now.UnixNano()), CollectorInstanceID: collector})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	opSeq := write(operator, "spoofing_suspected")
	orgSeq := write(orgA, "station_assurance")
	write(operator, "orbit_disco") // not a station evidence type

	p := testEvidencePolicy()
	n, err := s.CaptureEventEvidence(ctx, collector, now, p)
	if err != nil || n != 2 {
		t.Fatalf("capture: %d %v", n, err)
	}
	if n, err := s.CaptureEventEvidence(ctx, collector, now, p); err != nil || n != 0 {
		t.Fatalf("second capture: %d %v", n, err)
	}
	if n, err := s.CaptureEventEvidence(ctx, "evidence-other-collector", now, p); err != nil || n != 0 {
		t.Fatalf("another collector captured this collector's events: %d %v", n, err)
	}

	op, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: opSeq, Limit: EvidenceMaxLimit})
	if err != nil {
		t.Fatal(err)
	}
	// The operator sees both organizations' samples in the window: 5 solution + 5
	// jamming RF rows and 5 board rows.
	if op.Event.Type != "spoofing_suspected" || op.RFSamples != 10 || op.BoardSamples != 5 || op.Truncated || len(op.Samples) != 15 {
		t.Fatalf("operator bundle: type %s rf %d board %d truncated %v samples %d", op.Event.Type, op.RFSamples, op.BoardSamples, op.Truncated, len(op.Samples))
	}
	if op.Samples[0].Origin != "rf" || op.Samples[len(op.Samples)-1].Origin != "board" || op.Samples[0].Sequence == nil || len(op.Samples[0].Raw) != 2 {
		t.Fatalf("sample order or content: first %+v last %+v", op.Samples[0], op.Samples[len(op.Samples)-1])
	}
	if !op.WindowStart.Equal(eventTime.Add(-p.PreRoll)) || !op.WindowEnd.Equal(eventTime.Add(p.PostRoll)) {
		t.Fatalf("window %v..%v", op.WindowStart, op.WindowEnd)
	}
	org, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: orgA, Seq: orgSeq, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if org.RFSamples != 5 || org.BoardSamples != 5 || len(org.Samples) != 4 || !org.HasMore {
		t.Fatalf("organization bundle: rf %d board %d page %d more %v", org.RFSamples, org.BoardSamples, len(org.Samples), org.HasMore)
	}
	for _, sample := range org.Samples {
		if sample.Kind == "jamming" {
			t.Fatal("organization bundle holds another organization's sample")
		}
	}
	// A bundle is keyed by its event's audience: the organization's page is its own
	// event, and a sequence the audience never issued has no evidence.
	if org.Event.Type != "station_assurance" || org.Event.SV != station || org.Event.ID != orgSeq {
		t.Fatalf("organization bundle is for %+v", org.Event)
	}
	if _, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: opSeq + 1000, Limit: 10}); !errors.Is(err, ErrNoEvidence) {
		t.Fatalf("unknown event: %v", err)
	}

	// A bound smaller than the window marks the bundle truncated.
	tight := p
	tight.MaxSamples = 3
	trSeq := write(operator, "jamming_detected")
	if n, err := s.CaptureEventEvidence(ctx, collector, now, tight); err != nil || n != 1 {
		t.Fatalf("tight capture: %d %v", n, err)
	}
	tr, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: trSeq, Limit: EvidenceMaxLimit})
	if err != nil || !tr.Truncated || tr.RFSamples != 3 || tr.BoardSamples != 3 {
		t.Fatalf("truncated bundle: %+v %v", tr, err)
	}
	// The bound keeps the samples nearest the event: the event instant survives
	// in both origins and only the oldest pre-roll samples went. The window holds
	// samples at the event and one to four minutes before it, so three per
	// origin reach back at most two minutes.
	atEvent := map[string]bool{}
	for _, sample := range tr.Samples {
		if sample.ReceivedAt.Equal(eventTime) {
			atEvent[sample.Origin] = true
		}
		if sample.ReceivedAt.Before(eventTime.Add(-2 * time.Minute)) {
			t.Fatalf("truncation kept an older sample over one nearer the event: %+v", sample)
		}
	}
	if !atEvent["rf"] || !atEvent["board"] {
		t.Fatalf("truncation dropped the sample at the event instant: kept at event %v", atEvent)
	}

	// A bound the window exactly fills is not a truncation: the operator window
	// holds ten RF samples and five board samples.
	exact := p
	exact.MaxSamples = 10
	exSeq := write(operator, "station_rf_degraded")
	if n, err := s.CaptureEventEvidence(ctx, collector, now, exact); err != nil || n != 1 {
		t.Fatalf("exact capture: %d %v", n, err)
	}
	ex, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: exSeq, Limit: EvidenceMaxLimit})
	if err != nil || ex.Truncated || ex.RFSamples != 10 || ex.BoardSamples != 5 || len(ex.Samples) != 15 {
		t.Fatalf("exactly filled bundle: truncated %v rf %d board %d samples %d %v", ex.Truncated, ex.RFSamples, ex.BoardSamples, len(ex.Samples), err)
	}
}

// TestIntegrationEventEvidencePageBudget: a page of evidence samples is bounded
// by the shared history byte budget, not only by its row limit, and a stored
// sample over the per-sample cap fails the page instead of being served.
func TestIntegrationEventEvidencePageBudget(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: testDSN(t)}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	collector := fmt.Sprintf("evidence-budget-c%d", now.UnixNano())
	operator := identity.Audience{Kind: identity.AudienceOperator, ID: collector}
	eventTime := now.Add(-2 * time.Minute)
	p := testEvidencePolicy()

	// persist stores n RF samples of rawBytes each for a station, inside the
	// capture window, writes the station's event and captures it.
	persist := func(station, eventType string, n, rawBytes int) int64 {
		t.Helper()
		var frames []*NavFrame
		for i := 0; i < n; i++ {
			at := eventTime.Add(time.Duration(-i) * time.Second)
			frames = append(frames, &NavFrame{Ts: at, ReceivedAt: at, SourceID: station, CollectorInstanceID: collector,
				Session: "boot", SourceSeq: uint64(i + 1), HasSourceSeq: true, Raw: make([]byte, rawBytes),
				RF: &RFSample{Kind: "jamming", Data: []byte(`{"Bands":[]}`)}})
		}
		if n, err := s.persistAtomicOnce(ctx, frames); err != nil || n != int64(len(frames)) {
			t.Fatalf("persist samples: %d %v", n, err)
		}
		seq, err := s.WriteEvent(ctx, EventRow{Audience: operator.Key(), Time: eventTime, SV: station, Type: eventType,
			OldValue: "ok", NewValue: "suspected", Severity: 2, DedupeKey: fmt.Sprintf("%s-%s-%d", eventType, station, now.UnixNano()),
			CollectorInstanceID: collector})
		if err != nil {
			t.Fatal(err)
		}
		if n, err := s.CaptureEventEvidence(ctx, collector, now, p); err != nil || n != 1 {
			t.Fatalf("capture: %d %v", n, err)
		}
		return seq
	}

	// 100 samples of 40 KiB raw each encode to well over the 4 MiB page budget
	// while every one of them is under the per-sample cap.
	large := persist(fmt.Sprintf("evidence-large-%d", now.UnixNano()), "jamming_detected", 100, 40*1024)
	first, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: large, Limit: EvidenceMaxLimit})
	if err != nil || !first.HasMore || len(first.Samples) == 0 || len(first.Samples) >= 100 || first.RFSamples != 100 || first.Truncated {
		t.Fatalf("unbounded page: count=%d more=%v rf=%d truncated=%v err=%v", len(first.Samples), first.HasMore, first.RFSamples, first.Truncated, err)
	}
	if len(first.Samples[0].Raw) != 40*1024 {
		t.Fatalf("raw body changed: %d bytes", len(first.Samples[0].Raw))
	}
	next, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: large, Limit: EvidenceMaxLimit, Offset: len(first.Samples)})
	if err != nil || len(next.Samples) == 0 || !next.Samples[0].ReceivedAt.After(first.Samples[len(first.Samples)-1].ReceivedAt) {
		t.Fatalf("byte-limited pagination failed: %d %v", len(next.Samples), err)
	}
	if len(first.Samples)+len(next.Samples) != 100 || next.HasMore {
		t.Fatalf("pages do not add up: %d + %d, more=%v", len(first.Samples), len(next.Samples), next.HasMore)
	}

	// One stored sample over the per-sample cap fails the whole page.
	oversized := persist(fmt.Sprintf("evidence-oversized-%d", now.UnixNano()), "antenna_fault", 1, historyMaxSampleBytes+1)
	if _, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: operator, Seq: oversized, Limit: EvidenceMaxLimit}); err == nil {
		t.Fatal("oversized stored sample served")
	}
}

func TestIntegrationVisibilityFloor(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: testDSN(t)}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	a := identity.Audience{Kind: identity.AudienceOperator, ID: fmt.Sprintf("floor-%d", base.UnixNano())}
	for i, ts := range []time.Time{base.Add(time.Microsecond), base.Add(100 * time.Nanosecond)} {
		id, err := s.WriteEvent(ctx, EventRow{Audience: a.Key(), CollectorInstanceID: a.ID, Time: ts, SV: fmt.Sprintf("station%d", i), Type: "jamming_detected", DedupeKey: fmt.Sprintf("%s-%d", a.ID, i)})
		if err != nil || id != int64(i+1) {
			t.Fatalf("id %d %v", id, err)
		}
	}
	if n, err := s.CaptureEventEvidence(ctx, a.ID, time.Now(), testEvidencePolicy()); err != nil || n != 2 {
		t.Fatalf("capture %d %v", n, err)
	}
	for _, tc := range []struct {
		after time.Duration
		want  int
	}{{0, 2}, {900 * time.Nanosecond, 1}, {time.Microsecond, 1}, {time.Microsecond + 1, 0}} {
		since := base.Add(tc.after)
		for _, offset := range []int{0, 10} {
			rows, total, err := s.QueryEvents(ctx, EventQuery{Audience: a.Key(), Since: since, Limit: 5, Offset: offset})
			if err != nil || len(rows) != max(tc.want-offset, 0) || int(total) != tc.want {
				t.Fatalf("%v offset %d rows %v count %d %v", tc, offset, rows, total, err)
			}
		}
		summary, err := s.SummarizeEventsForAudience(ctx, a.Key(), since, time.Now())
		if err != nil || summary.TotalEvents != tc.want {
			t.Fatalf("%v summary %v %v", tc, summary, err)
		}
		conditions, err := s.CurrentConditions(ctx, a.Key(), since)
		if err != nil || len(conditions.Events) != tc.want || conditions.Cursor != int64(tc.want) {
			t.Fatalf("%v conditions %v %v", tc, conditions, err)
		}
		for seq := 1; seq <= 2; seq++ {
			_, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: a, Seq: int64(seq), Limit: 1, Since: since})
			if (seq <= tc.want && err != nil) || (seq > tc.want && !errors.Is(err, ErrNoEvidence)) {
				t.Fatalf("%v seq %d evidence %v", tc, seq, err)
			}
		}
	}
}

func TestIntegrationEvidenceSampleEpoch(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: testDSN(t)}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	at := now.Add(-3 * time.Minute)
	a := identity.Audience{Kind: identity.AudienceOperator, ID: fmt.Sprintf("sample-%d", now.UnixNano())}
	old := at.Add(-time.Second)
	var frames []*NavFrame
	for i, times := range [][2]time.Time{{old, at}, {at, old}, {at, {}}, {at, at}, {old, old}} {
		frames = append(frames, &NavFrame{Ts: at, ReceivedAt: times[0], SourceID: "sample", CollectorInstanceID: a.ID, Session: a.ID, SourceSeq: uint64(i + 1), HasSourceSeq: true, Raw: []byte{1}, RF: &RFSample{LocalReceivedAt: times[1], Kind: "jamming", Data: []byte("{}")}})
	}
	frames = append(frames, &NavFrame{Ts: at, ReceivedAt: at, SourceID: "sample", CollectorInstanceID: a.ID, Session: a.ID, SourceSeq: 6, HasSourceSeq: true, Raw: []byte{2}, Board: &BoardSample{Kind: "timing", SampleTime: &at, Data: []byte("{}")}})
	if n, err := s.persistAtomicOnce(ctx, frames); err != nil || n != 6 {
		t.Fatalf("persist %d %v", n, err)
	}
	seq, err := s.WriteEvent(ctx, EventRow{Audience: a.Key(), CollectorInstanceID: a.ID, Time: at.Add(time.Minute), SV: "sample", Type: "jamming_detected", DedupeKey: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.CaptureEventEvidence(ctx, a.ID, now, testEvidencePolicy()); err != nil || n != 1 {
		t.Fatalf("capture %d %v", n, err)
	}
	for _, floor := range []time.Time{old, at} {
		want := 4
		if floor == at {
			want = 1
		}
		for offset := 0; offset <= want; offset++ {
			page, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: a, Seq: seq, Since: floor, Limit: 1, Offset: offset})
			if err != nil || len(page.Samples) != 1 || page.RFSamples != want || page.BoardSamples != 1 || !page.WindowStart.Equal(floor) || page.HasMore != (offset < want) {
				t.Fatalf("page %d %+v %v", offset, page, err)
			}
			r := page.Samples[0]
			if r.LocalReceivedAt == nil || r.LocalReceivedAt.Before(floor) || r.SampleTime.Before(floor) {
				t.Fatalf("forbidden sample %+v", r)
			}
		}
	}
}

func TestIntegrationEvidenceReconciliation(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)
	open := func() *Store {
		s, err := New(ctx, config.Store{DSN: dsn}, integrationLog())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() { s.Close() }()
	now := time.Now().UTC().Truncate(time.Microsecond)
	at := now.Add(-2 * time.Minute)
	a := identity.Audience{Kind: identity.AudienceOperator, ID: fmt.Sprintf("late-%d", now.UnixNano())}
	p := testEvidencePolicy()
	p.Horizon = 10 * time.Minute
	p.MaxSamples = 2
	for _, station := range []string{"backlog", "missing"} {
		if _, err := s.WriteEvent(ctx, EventRow{Audience: a.Key(), CollectorInstanceID: a.ID, Time: at, SV: station, Type: "jamming_detected", DedupeKey: a.ID + station}); err != nil {
			t.Fatal(err)
		}
	}
	capture := func(at time.Time, want int) {
		t.Helper()
		if n, err := s.CaptureEventEvidence(ctx, a.ID, at, p); err != nil || n != want {
			t.Fatalf("capture %d %v", n, err)
		}
	}
	check := func(seq int64, rows int, status string, truncated bool) {
		t.Helper()
		got, err := s.QueryEventEvidence(ctx, EvidenceQuery{Audience: a, Seq: seq, Limit: 10})
		if err != nil || got.CaptureVersion != 1 || got.CaptureStatus != status || got.Truncated != truncated || got.RFSamples != rows || len(got.Samples) != rows {
			t.Fatalf("bundle %+v %v", got, err)
		}
	}
	add := func(seq uint64) {
		f := &NavFrame{Ts: now, ReceivedAt: at, CollectorInstanceID: a.ID, SourceID: "backlog", Session: a.ID, SourceSeq: seq, HasSourceSeq: true, Raw: []byte{byte(seq)}, RF: &RFSample{Kind: "jamming", Data: []byte("{}"), LocalReceivedAt: at}}
		if n, err := s.persistAtomicOnce(ctx, []*NavFrame{f}); err != nil || n != 1 {
			t.Fatalf("persist %v %v", n, err)
		}
	}
	capture(now, 2)
	check(1, 0, "pending", false)
	add(1)
	capture(at.Add(4*time.Minute), 2)
	check(1, 1, "pending", false)
	s.Close()
	s = open()
	add(2)
	capture(at.Add(8*time.Minute), 2)
	check(1, 2, "pending", false)
	add(3)
	capture(at.Add(p.Horizon), 2)
	check(1, 2, "late_or_missing_unverified", true)
	check(2, 0, "late_or_missing_unverified", false)
	add(4)
	capture(at.Add(time.Hour), 0)
	check(1, 2, "late_or_missing_unverified", true)
}

func TestIntegrationEvidenceFailurePaging(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: testDSN(t)}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := fmt.Sprintf("sweep-%d", now.UnixNano())
	p := testEvidencePolicy()
	p.Batch = 2
	legacy := "legacy:" + id
	for i := 0; i < 7; i++ {
		a := "operator:" + id
		if i == 0 {
			a = legacy
		}
		if _, err := s.WriteEvent(ctx, EventRow{Audience: a, CollectorInstanceID: id, Time: now.Add(time.Duration(i-10) * time.Minute), SV: "station", Type: "jamming_detected", DedupeKey: fmt.Sprintf("%s-%d", id, i)}); err != nil {
			t.Fatal(err)
		}
	}
	for run := 0; run < 2; run++ {
		n, err := s.CaptureEventEvidence(ctx, id, now, p)
		var failures *EvidenceFailures
		if !errors.As(err, &failures) || !strings.Contains(err.Error(), legacy+"/1") || failures.OldestAge != 10*time.Minute {
			t.Fatalf("missing diagnosis %v", err)
		}
		page := p
		page.After = failures.Last
		for {
			count, err := s.CaptureEventEvidence(ctx, id, now, page)
			if err != nil {
				t.Fatal(err)
			}
			n += count
			if count < p.Batch {
				break
			}
		}
		if n != 6*(1-run) {
			t.Fatalf("sweep %d captured %d", run, n)
		}
	}
	// Simulate an administrator repairing the unsupported legacy audience
	// in this disposable fixture.
	if _, err := s.pool.Exec(ctx, "UPDATE gnss_events SET audience=$2 WHERE audience=$1", legacy, "organization:"+id); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CaptureEventEvidence(ctx, id, now, p); err != nil || n != 1 {
		t.Fatalf("repair %d %v", n, err)
	}
	s.pool.Close()
	if n, err := s.CaptureEventEvidence(ctx, id, now, p); err == nil || n != 0 {
		t.Fatalf("closed database %d %v", n, err)
	}
}

func TestIntegrationReceiptWindow(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)
	s, err := New(ctx, config.Store{DSN: dsn}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := OpenReader(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-5 * time.Minute)
	collector := fmt.Sprintf("window-%d", at.UnixNano())
	audience := "operator:" + collector
	for i, v := range [][2]int{{-31, -30}, {31, 30}, {-29, -31}, {29, 31}, {-3600, -5}, {0, 15}} {
		sample := at.Add(time.Duration(v[0]) * time.Second)
		local := at.Add(time.Duration(v[1]) * time.Second)
		var receipt any = local
		if i == 5 {
			receipt = nil
		}
		_, err := s.pool.Exec(ctx, `INSERT INTO rf_samples(ts,received_at,sample_time,source_id,collector_instance_id,kind,raw,data,source_session,source_seq,local_received_at,wall_clock_stamp)
            VALUES($1,$2,$2,$3,$3,'solution',$4,'{}','boot',$5,$6,$2)`, local, sample, collector, []byte{byte(i)}, i, receipt)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO observer_samples(ts,received_at,sample_time,source_id,collector_instance_id,kind,raw,data)
        VALUES($1,$1,$1,$2,$2,'timing',$3,'{}')`, at, collector, []byte{6}); err != nil {
		t.Fatal(err)
	}
	id, err := s.WriteEvent(ctx, EventRow{Audience: audience, Time: at, CollectorInstanceID: collector, SV: collector, Type: "jamming_detected", DedupeKey: collector})
	if err != nil {
		t.Fatal(err)
	}
	policy := testEvidencePolicy()
	policy.PreRoll = 30 * time.Second
	policy.PostRoll = 30 * time.Second
	if _, err = s.CaptureEventEvidence(ctx, collector, at.Add(time.Minute), policy); err != nil {
		t.Fatal(err)
	}
	var got []byte
	collect := func(in StationInput) error {
		if in.Approximate != (in.Raw[0] == 5) {
			t.Fatal("receipt provenance", in)
		}
		got = append(got, in.Raw...)
		return nil
	}
	q := StationInputQuery{CollectorID: collector, Station: collector, Since: at.Add(-30 * time.Second), Until: at.Add(30 * time.Second)}
	if err = r.QueryStationInputs(ctx, q, collect); err != nil {
		t.Fatal(err)
	}
	if _, err = r.QueryEvidenceInputs(ctx, audience, id, collect); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[0 4 6 5 1 0 4 6 5 1]" {
		t.Fatal(got)
	}
}
