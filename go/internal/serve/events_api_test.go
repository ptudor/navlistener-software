package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/audience"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/store"
)

// fakeEvents is an in-memory EventStore for the query-API tests: it records the last query
// it received and returns canned results, so the handler's param parsing and envelope
// shaping are tested without a database.
type fakeEvents struct {
	lastQuery    store.EventQuery
	lastAudience string
	lastCtx      context.Context
	lastSince    time.Time
	lastUntil    time.Time
	calls        int
	events       []store.StoredEvent
	total        int
	summary      store.EventSummary
	err          error
}

func (f *fakeEvents) QueryEvents(ctx context.Context, q store.EventQuery) ([]store.StoredEvent, int, error) {
	f.calls++
	f.lastQuery = q
	f.lastCtx = ctx
	return f.events, f.total, f.err
}

func (f *fakeEvents) SummarizeEventsForAudience(ctx context.Context, audience string, since, until time.Time) (store.EventSummary, error) {
	f.calls++
	f.lastCtx = ctx
	f.lastAudience = audience
	f.lastSince, f.lastUntil = since, until
	return f.summary, f.err
}

func TestEventHistoryIsClampedToCurrentPolicyEpoch(t *testing.T) {
	started := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	transition := started.Add(time.Hour)
	now := transition.Add(time.Hour)
	epochs := audience.NewPolicyEpochs(started)
	operator := identity.Audience{Kind: identity.AudienceOperator, ID: identity.LocalCollectorInstance}
	epochs.Advance([]identity.Audience{operator}, transition)
	fe := &fakeEvents{summary: store.EventSummary{ByType: map[string]int{}, ByConstellation: map[string]int{}}}
	s := newTestServer(nil, fe)
	s.SetPolicyEpochs(epochs)
	s.now = func() time.Time { return now }

	query := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(query, httptest.NewRequest(http.MethodGet,
		"/gnss/api/events?since=2026-08-01T00:00:00Z&until=2026-08-10T12:00:00Z", nil))
	if query.Code != http.StatusOK || !fe.lastQuery.Since.Equal(transition) {
		t.Fatalf("query policy boundary = status %d since %v", query.Code, fe.lastQuery.Since)
	}
	// The clamp is reported alongside the rows.
	data := decodeEnvelope(t, query)
	if data["audience"] != operator.Key() || data["history_limited"] != true || data["visible_since"] != transition.Format(time.RFC3339) || data["effective_since"] != transition.Format(time.RFC3339) {
		t.Fatalf("clamped query did not report its boundary: %s", query.Body.String())
	}

	summary := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(summary, httptest.NewRequest(http.MethodGet, "/gnss/api/events/summary?hours=24", nil))
	if summary.Code != http.StatusOK || !fe.lastSince.Equal(transition) {
		t.Fatalf("summary policy boundary = status %d since %v", summary.Code, fe.lastSince)
	}
	if data := decodeEnvelope(t, summary); data["history_limited"] != true || data["visible_since"] != transition.Format(time.RFC3339) {
		t.Fatalf("clamped summary did not report its boundary: %s", summary.Body.String())
	}

	// A window that ends before the transition is answered empty without a
	// query, and says so, instead of running since > until and returning a
	// "confidently empty" total of 0.
	calls := fe.calls
	inverted := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(inverted, httptest.NewRequest(http.MethodGet,
		"/gnss/api/events?since=2026-08-10T10:00:00Z&until=2026-08-10T10:30:00Z", nil))
	data = decodeEnvelope(t, inverted)
	if fe.calls != calls {
		t.Fatalf("a window entirely before the policy boundary reached the store")
	}
	if data["audience"] != operator.Key() || data["history_limited"] != true || data["total"] != float64(0) || data["visible_since"] != transition.Format(time.RFC3339) {
		t.Fatalf("pre-boundary window not reported as limited and empty: %s", inverted.Body.String())
	}
	if events, ok := data["events"].([]any); !ok || len(events) != 0 {
		t.Fatalf("pre-boundary window events = %#v, want []", data["events"])
	}

	// A window inside the current epoch is not limited.
	open := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(open, httptest.NewRequest(http.MethodGet,
		"/gnss/api/events?since=2026-08-10T11:30:00Z", nil))
	if data := decodeEnvelope(t, open); data["history_limited"] != false || data["effective_since"] != "2026-08-10T11:30:00Z" {
		t.Fatalf("in-epoch window reported as limited: %s", open.Body.String())
	}
}

func decodeEnvelope(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body.String())
	}
	var env struct {
		OK   bool           `json:"ok"`
		Time string         `json:"time"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v (%s)", err, rr.Body.String())
	}
	if !env.OK || env.Data["schema"] != schemaVersion {
		t.Fatalf("envelope = %+v, want ok+schema %s", env, schemaVersion)
	}
	return env.Data
}

// TestEventsQueryDisabled confirms the endpoints report unavailable when no historian is
// wired (persist-less dev), rather than panicking on a nil store.
func TestEventsQueryDisabled(t *testing.T) {
	s := testServer(nil) // events == nil
	for _, path := range []string{"/gnss/api/events", "/gnss/api/events/summary"} {
		rr := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", path, rr.Code)
		}
	}
}

// TestEventsQueryParamsAndShape drives the query handler: params map onto the store query,
// and the response carries the envelope with total + the typed events.
func TestEventsQueryParamsAndShape(t *testing.T) {
	fe := &fakeEvents{
		total: 3,
		events: []store.StoredEvent{
			{ID: 42, Time: time.Unix(1000, 0).UTC(), SV: "E14@1", Type: "orbit_disco", Severity: 1, Message: "disco"},
		},
	}
	s := newTestServer(nil, fe)

	req := httptest.NewRequest(http.MethodGet,
		"/gnss/api/events?sv=E14@1&type=orbit_disco&severity=1&limit=9999&offset=5", nil)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, req)
	data := decodeEnvelope(t, rr)

	// Params reached the store, with limit clamped to the max and the filters passed through.
	if fe.lastQuery.SV != "E14@1" || fe.lastQuery.Type != "orbit_disco" || fe.lastQuery.MinSeverity != 1 {
		t.Errorf("filters not passed: %+v", fe.lastQuery)
	}
	if fe.lastQuery.Audience != "operator:local" {
		t.Errorf("query audience = %q, want operator:local", fe.lastQuery.Audience)
	}
	if fe.lastQuery.Limit != eventsMaxLimit {
		t.Errorf("limit = %d, want clamp to %d", fe.lastQuery.Limit, eventsMaxLimit)
	}
	if fe.lastQuery.Offset != 5 {
		t.Errorf("offset = %d, want 5", fe.lastQuery.Offset)
	}
	if total, _ := data["total"].(float64); int(total) != 3 {
		t.Errorf("total = %v, want 3", data["total"])
	}
	evs, _ := data["events"].([]any)
	if len(evs) != 1 {
		t.Fatalf("events len = %d, want 1", len(evs))
	}
	ev0, _ := evs[0].(map[string]any)
	if ev0["sv"] != "E14@1" || ev0["type"] != "orbit_disco" {
		t.Errorf("event0 = %+v", ev0)
	}
}

// TestEventsQueryMalformedParamsRejected guards a malformed since/until/severity/
// limit/offset must return 400 with ok:false, not silently coerce to a default and
// return ok:true with a confidently-wrong filter.
func TestEventsQueryMalformedParamsRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"bad since", "since=2026-7-1"},
		{"bad until", "until=not-a-time"},
		{"bad severity", "severity=high"},
		{"bad limit", "limit=abc"},
		{"bad offset", "offset=abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(nil, &fakeEvents{})
			rr := httptest.NewRecorder()
			s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events?"+tc.query, nil))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rr.Code, rr.Body.String())
			}
			var env struct {
				OK   bool   `json:"ok"`
				Code int    `json:"code"`
				Err  string `json:"error"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if env.OK || env.Code != http.StatusBadRequest || env.Err == "" {
				t.Errorf("envelope = %+v, want ok:false code:400 with a message", env)
			}
		})
	}
}

// TestEventsSummaryMalformedHoursRejected guards regression fix for the summary endpoint's
// ?hours= param.
func TestEventsSummaryMalformedHoursRejected(t *testing.T) {
	s := newTestServer(nil, &fakeEvents{})
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events/summary?hours=lots", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

// TestEventsQueryAbsentParamsStillDefault confirms stricter parsing does not
// change behavior for absent (as opposed to malformed) params -- the pre-existing
// default-on-absence contract is unchanged.
func TestEventsQueryAbsentParamsStillDefault(t *testing.T) {
	fe := &fakeEvents{}
	s := newTestServer(nil, fe)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if fe.lastQuery.Limit != eventsDefaultLimit {
		t.Errorf("limit = %d, want default %d", fe.lastQuery.Limit, eventsDefaultLimit)
	}
	if fe.lastQuery.MinSeverity != 0 {
		t.Errorf("severity = %d, want default 0", fe.lastQuery.MinSeverity)
	}
}

// TestEventsQueryEmpty confirms an empty result serializes as [] (not null), so consumers
// can iterate without a nil guard.
func TestEventsQueryEmpty(t *testing.T) {
	s := newTestServer(nil, &fakeEvents{total: 0, events: nil})
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events", nil))
	data := decodeEnvelope(t, rr)
	evs, ok := data["events"].([]any)
	if !ok || len(evs) != 0 {
		t.Errorf("events = %#v, want empty array", data["events"])
	}
}

// TestEventsQueryWindowClamped guards an unbounded since (e.g. the Unix epoch) must
// not reach the store as-is -- count(*) OVER() over the entire retention-less gnss_events
// table is the DoS this finding describes. since is pulled forward to eventsMaxWindow before
// until, not rejected outright.
func TestEventsQueryWindowClamped(t *testing.T) {
	fe := &fakeEvents{}
	s := newTestServer(nil, fe)
	fixedNow := time.Unix(2_000_000_000, 0).UTC()
	s.now = func() time.Time { return fixedNow }

	req := httptest.NewRequest(http.MethodGet, "/gnss/api/events?since=1970-01-01T00:00:00Z", nil)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, req)
	decodeEnvelope(t, rr)

	wantSince := fixedNow.Add(-eventsMaxWindow)
	if !fe.lastQuery.Since.Equal(wantSince) {
		t.Errorf("since = %v, want clamped to %v (until - eventsMaxWindow)", fe.lastQuery.Since, wantSince)
	}
	if !fe.lastQuery.Until.Equal(fixedNow) {
		t.Errorf("until = %v, want the request's anchor %v unchanged", fe.lastQuery.Until, fixedNow)
	}

	// A window already inside the bound must pass through unclamped.
	fe2 := &fakeEvents{}
	s2 := newTestServer(nil, fe2)
	s2.now = func() time.Time { return fixedNow }
	since := fixedNow.Add(-time.Hour)
	req2 := httptest.NewRequest(http.MethodGet, "/gnss/api/events?since="+since.Format(time.RFC3339), nil)
	rr2 := httptest.NewRecorder()
	s2.http.Handler.ServeHTTP(rr2, req2)
	decodeEnvelope(t, rr2)
	if !fe2.lastQuery.Since.Equal(since) {
		t.Errorf("since = %v, want the requested %v unclamped (within the max window)", fe2.lastQuery.Since, since)
	}
}

// TestEventsQueryFarFutureUntilClamped guards a far-future until (the "no upper
// bound" idiom) must be clamped to now so the window-size clamp doesn't drag since into the
// future and silently return zero rows. A last-hour request with until=9999 must still reach
// the store with Since ≈ now-1h and Until = now.
func TestEventsQueryFarFutureUntilClamped(t *testing.T) {
	fe := &fakeEvents{}
	s := newTestServer(nil, fe)
	fixedNow := time.Unix(2_000_000_000, 0).UTC()
	s.now = func() time.Time { return fixedNow }
	since := fixedNow.Add(-time.Hour)

	req := httptest.NewRequest(http.MethodGet,
		"/gnss/api/events?since="+since.Format(time.RFC3339)+"&until=9999-01-01T00:00:00Z", nil)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, req)
	decodeEnvelope(t, rr)

	if !fe.lastQuery.Until.Equal(fixedNow) {
		t.Errorf("until = %v, want clamped to now %v", fe.lastQuery.Until, fixedNow)
	}
	if !fe.lastQuery.Since.Equal(since) {
		t.Errorf("since = %v, want the requested %v (not dragged into the future)", fe.lastQuery.Since, since)
	}
}

// TestEventsQueryPastUntilAnchorsDefaultSince guards an explicit historical
// upper bound with no since is a 24-hour window ending there, never an inverted window
// ending before now-24h.
func TestEventsQueryPastUntilAnchorsDefaultSince(t *testing.T) {
	fe := &fakeEvents{}
	s := newTestServer(nil, fe)
	fixedNow := time.Unix(2_000_000_000, 0).UTC()
	s.now = func() time.Time { return fixedNow }
	until := fixedNow.Add(-72 * time.Hour)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/gnss/api/events?until="+until.Format(time.RFC3339), nil)
	s.http.Handler.ServeHTTP(rr, req)
	decodeEnvelope(t, rr)
	if !fe.lastQuery.Until.Equal(until) || !fe.lastQuery.Since.Equal(until.Add(-24*time.Hour)) {
		t.Fatalf("query window = %v..%v, want %v..%v", fe.lastQuery.Since, fe.lastQuery.Until, until.Add(-24*time.Hour), until)
	}
}

func TestEventsQueryExplicitInvertedWindowRejected(t *testing.T) {
	s := newTestServer(nil, &fakeEvents{})
	fixedNow := time.Unix(2_000_000_000, 0).UTC()
	s.now = func() time.Time { return fixedNow }
	since := fixedNow.Add(-time.Hour)
	until := fixedNow.Add(-2 * time.Hour)
	path := "/gnss/api/events?since=" + since.Format(time.RFC3339) + "&until=" + until.Format(time.RFC3339)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

// TestEventsAndFeed405CarryAllow guards a non-GET/HEAD request to the feed and events
// endpoints must return 405 with the RFC 9110 §15.5.6 Allow header (as the SSE endpoint does).
func TestEventsAndFeed405CarryAllow(t *testing.T) {
	s := newTestServer(nil, &fakeEvents{})
	for _, path := range []string{"/gnss/api/v2/svs", "/gnss/api/events", "/gnss/api/events/summary"} {
		rr := httptest.NewRecorder()
		s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, path, nil))
		if rr.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s POST: status = %d, want 405", path, rr.Code)
		}
		if got := rr.Header().Get("Allow"); got != "GET, HEAD" {
			t.Errorf("%s POST: Allow = %q, want \"GET, HEAD\"", path, got)
		}
	}
}

// TestEventsQueryOffsetClamped guards second clamp: offset is bounded, not just
// floored at zero.
func TestEventsQueryOffsetClamped(t *testing.T) {
	fe := &fakeEvents{}
	s := newTestServer(nil, fe)
	req := httptest.NewRequest(http.MethodGet, "/gnss/api/events?offset=999999999", nil)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, req)
	decodeEnvelope(t, rr)
	if fe.lastQuery.Offset != eventsMaxOffset {
		t.Errorf("offset = %d, want clamp to %d", fe.lastQuery.Offset, eventsMaxOffset)
	}
}

// TestEventsQueryHasDeadline guards third mitigation: the context reaching the store
// carries a bounded deadline, not just the client's r.Context() (which lives as long as the
// client holds the connection open).
func TestEventsQueryHasDeadline(t *testing.T) {
	fe := &fakeEvents{}
	s := newTestServer(nil, fe)
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events", nil))
	decodeEnvelope(t, rr)
	dl, ok := fe.lastCtx.Deadline()
	if !ok {
		t.Fatal("QueryEvents context has no deadline")
	}
	if remaining := time.Until(dl); remaining <= 0 || remaining > eventsQueryTimeout {
		t.Errorf("deadline %v from now, want (0, %v]", remaining, eventsQueryTimeout)
	}

	fe2 := &fakeEvents{}
	s2 := newTestServer(nil, fe2)
	rr2 := httptest.NewRecorder()
	s2.http.Handler.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, "/gnss/api/events/summary", nil))
	decodeEnvelope(t, rr2)
	if _, ok := fe2.lastCtx.Deadline(); !ok {
		t.Error("SummarizeEvents context has no deadline")
	}
}

// TestEventsSummaryShape drives the summary handler: hours clamps, and the aggregates and
// idle message land in the envelope.
func TestEventsSummaryShape(t *testing.T) {
	last := time.Unix(2000, 0).UTC()
	fe := &fakeEvents{summary: store.EventSummary{
		TotalEvents: 5, CriticalEvents: 2, WarningEvents: 3,
		LastCritical:    &last,
		ByType:          map[string]int{"orbit_disco": 4, "clock_jump": 1},
		ByConstellation: map[string]int{"galileo": 5},
	}}
	s := newTestServer(nil, fe)

	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events/summary?hours=99999", nil))
	data := decodeEnvelope(t, rr)

	if ph, _ := data["period_hours"].(float64); int(ph) != summaryMaxHours {
		t.Errorf("period_hours = %v, want clamp to %d", data["period_hours"], summaryMaxHours)
	}
	if tot, _ := data["total_events"].(float64); int(tot) != 5 {
		t.Errorf("total_events = %v, want 5", data["total_events"])
	}
	// the severity buckets are historical counts and must be published
	// under the truthful names — the misleading active_* keys are gone.
	if v, _ := data["critical_events"].(float64); int(v) != 2 {
		t.Errorf("critical_events = %v, want 2", data["critical_events"])
	}
	if v, _ := data["warning_events"].(float64); int(v) != 3 {
		t.Errorf("warning_events = %v, want 3", data["warning_events"])
	}
	if _, present := data["active_critical"]; present {
		t.Error("active_critical still published; renamed to critical_events ")
	}
	if data["last_critical"] != last.Format(time.RFC3339) {
		t.Errorf("last_critical = %v, want %s", data["last_critical"], last.Format(time.RFC3339))
	}
	if data["idle_message"] != nil {
		t.Errorf("idle_message = %v, want null when events exist", data["idle_message"])
	}
	byType, _ := data["by_type"].(map[string]any)
	if v, _ := byType["orbit_disco"].(float64); int(v) != 4 {
		t.Errorf("by_type[orbit_disco] = %v, want 4", byType["orbit_disco"])
	}
}

// TestEventsSummaryIdle confirms an empty window reports a null last_critical and an idle
// message naming the actual window (not a hardcoded 24h).
func TestEventsSummaryIdle(t *testing.T) {
	s := newTestServer(nil, &fakeEvents{summary: store.EventSummary{
		ByType: map[string]int{}, ByConstellation: map[string]int{},
	}})
	rr := httptest.NewRecorder()
	s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/gnss/api/events/summary?hours=6", nil))
	data := decodeEnvelope(t, rr)
	if data["last_critical"] != nil {
		t.Errorf("last_critical = %v, want null", data["last_critical"])
	}
	msg, _ := data["idle_message"].(string)
	if msg != "No events in the last 6 hours" {
		t.Errorf("idle_message = %q, want the 6-hour message", msg)
	}
}

// blockedEvents fails the test if any query reaches it: a request refused for
// lack of a query slot must be answered before the historian is touched.
type blockedEvents struct{ t *testing.T }

func (b blockedEvents) QueryEvents(context.Context, store.EventQuery) ([]store.StoredEvent, int, error) {
	b.t.Error("busy request reached QueryEvents")
	return nil, 0, nil
}

func (b blockedEvents) SummarizeEventsForAudience(context.Context, string, time.Time, time.Time) (store.EventSummary, error) {
	b.t.Error("busy request reached SummarizeEventsForAudience")
	return store.EventSummary{}, nil
}

func (b blockedEvents) CurrentConditions(context.Context, string, time.Time) (store.ConditionSnapshot, error) {
	b.t.Error("busy request reached CurrentConditions")
	return store.ConditionSnapshot{}, nil
}

// TestEventsEndpointsRejectWhenQuerySlotsBusy guards the three credential-free
// historian endpoints share a bounded query semaphore: with every slot taken
// they answer 503 + Retry-After: 1 without reaching the EventStore (mirroring
// the observer-samples "busy" case), and a served request returns its slot.
func TestEventsEndpointsRejectWhenQuerySlotsBusy(t *testing.T) {
	paths := []string{"/gnss/api/events", "/gnss/api/events/summary", "/gnss/api/events/conditions"}
	for _, path := range paths {
		t.Run("busy "+path, func(t *testing.T) {
			s := newTestServer(nil, blockedEvents{t})
			for i := 0; i < cap(s.querySlots); i++ {
				s.querySlots <- struct{}{}
			}
			rr := httptest.NewRecorder()
			s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("status %d, want 503: %s", rr.Code, rr.Body.String())
			}
			if rr.Header().Get("Retry-After") != "1" {
				t.Fatalf("Retry-After = %q, want 1", rr.Header().Get("Retry-After"))
			}
			if len(s.querySlots) != cap(s.querySlots) {
				t.Fatal("a refused request changed slot occupancy")
			}
		})
	}
	for _, path := range paths {
		t.Run("served "+path, func(t *testing.T) {
			backend := &fakeConditions{}
			backend.summary = store.EventSummary{ByType: map[string]int{}, ByConstellation: map[string]int{}}
			s := newTestServer(nil, backend)
			for i := 0; i < cap(s.querySlots)-1; i++ {
				s.querySlots <- struct{}{}
			}
			rr := httptest.NewRecorder()
			s.http.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d with one free slot, want 200: %s", rr.Code, rr.Body.String())
			}
			if len(s.querySlots) != cap(s.querySlots)-1 {
				t.Fatal("served request did not return its slot")
			}
		})
	}
}

func TestEventHistoryAudience(t *testing.T) {
	now := time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)
	for _, key := range []string{"public", "operator:local", "organization:org"} {
		selected, err := identity.ParseAudience(key)
		if err != nil {
			t.Fatal(err)
		}
		fe := &fakeEvents{}
		s := newTestServerForAudience(selected, fe)
		s.SetPolicyEpochs(audience.NewPolicyEpochs(now.Add(-48 * time.Hour)))
		s.now = func() time.Time { return now }
		s.readAuth = fixedReadAuthorizer{"test": {ID: "reader", Revision: "v1", AudienceGrants: []identity.Audience{selected}}}
		for n := 0; n < 2; n++ {
			if n > 0 {
				fe.events = []store.StoredEvent{{ID: 17, SV: "private-station", Type: "station_offline", Time: now.Add(-time.Minute), NewValue: "offline", Severity: 2}}
				fe.total = n
			}
			req := httptest.NewRequest(http.MethodGet, "/gnss/api/events", nil)
			req.Header.Set("X-GNSS-Audience", key)
			if key != "public" {
				req.Header.Set("Authorization", "Bearer test")
			}
			rr := httptest.NewRecorder()
			s.http.Handler.ServeHTTP(rr, req)
			data := decodeEnvelope(t, rr)
			if data["audience"] != key || data["total"] != float64(n) || len(data["events"].([]any)) != n {
				t.Fatalf("history for %s: %s", key, rr.Body.String())
			}
		}
	}
}
