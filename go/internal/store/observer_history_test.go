package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
)

func historyQuery() ObserverSampleQuery {
	return ObserverSampleQuery{
		Audience:    identity.Audience{Kind: identity.AudienceOrganization, ID: "org-a"},
		CollectorID: "collector-a", Observer: "receiver: 001/東京", Kind: "environment",
		Since: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Limit: 100,
	}
}

func TestObserverHistoryValidation(t *testing.T) {
	if err := historyQuery().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ObserverSampleQuery){
		"public":      func(q *ObserverSampleQuery) { q.Audience = identity.Audience{Kind: identity.AudiencePublic} },
		"empty scope": func(q *ObserverSampleQuery) { q.Audience = identity.Audience{} },
		"unassigned":  func(q *ObserverSampleQuery) { q.Audience.ID = identity.UnassignedOrganization },
		"other collector": func(q *ObserverSampleQuery) {
			q.Audience = identity.Audience{Kind: identity.AudienceOperator, ID: "collector-b"}
		},
		"missing collector": func(q *ObserverSampleQuery) { q.CollectorID = "" },
		"empty observer":    func(q *ObserverSampleQuery) { q.Observer = "" },
		"nul observer":      func(q *ObserverSampleQuery) { q.Observer = "a\x00b" },
		"invalid UTF8":      func(q *ObserverSampleQuery) { q.Observer = "\xff" },
		"large observer":    func(q *ObserverSampleQuery) { q.Observer = strings.Repeat("a", ObserverHistoryMaxIDBytes+1) },
		"kind":              func(q *ObserverSampleQuery) { q.Kind = "raw" },
		"zero time":         func(q *ObserverSampleQuery) { q.Since = time.Time{} },
		"inverted":          func(q *ObserverSampleQuery) { q.Since = q.Until.Add(time.Second) },
		"large window":      func(q *ObserverSampleQuery) { q.Since = q.Until.Add(-ObserverHistoryMaxWindow - time.Second) },
		"limit":             func(q *ObserverSampleQuery) { q.Limit = ObserverHistoryMaxLimit + 1 },
		"zero limit":        func(q *ObserverSampleQuery) { q.Limit = 0 },
		"offset":            func(q *ObserverSampleQuery) { q.Offset = ObserverHistoryMaxOffset + 1 },
		"negative offset":   func(q *ObserverSampleQuery) { q.Offset = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			q := historyQuery()
			change(&q)
			// An invalid scope must fail before dereferencing the database pool.
			if _, err := (&Store{}).QueryObserverSamples(context.Background(), q); err == nil {
				t.Fatal("invalid query accepted")
			}
		})
	}
}

// These query tests need only PostgreSQL. They use the production table DDL in
// an isolated schema, without changing existing tables or Timescale policies.
func observerHistoryTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("NAVLISTENER_OBSERVER_TEST_DSN")
	if dsn == "" {
		t.Skip("set NAVLISTENER_OBSERVER_TEST_DSN for PostgreSQL sensor-history query tests")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(ctx) })
	schema := pgx.Identifier{fmt.Sprintf("observer_history_test_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropScratchSchema(t, ctx, admin, schema) })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	start := strings.Index(schemaSQL, "CREATE TABLE IF NOT EXISTS observer_samples (")
	if start < 0 {
		t.Fatal("observer_samples DDL missing")
	}
	end := strings.Index(schemaSQL[start:], "\n);")
	if end < 0 {
		t.Fatal("observer_samples DDL incomplete")
	}
	if _, err := pool.Exec(ctx, schemaSQL[start:start+end+3]); err != nil {
		t.Fatal(err)
	}
	return &Store{pool: pool}
}

func TestObserverHistoryPostgres(t *testing.T) {
	s := observerHistoryTestStore(t)
	ctx := context.Background()
	base := historyQuery()
	stamp := base.Since.Add(time.Hour)
	insert := func(collector, org, source, kind string, collections []string, at time.Time, seq any, data string) {
		t.Helper()
		_, err := s.pool.Exec(ctx, `INSERT INTO observer_samples
			(ts,received_at,source_id,collector_instance_id,organization_id,collection_ids,kind,raw,data,hardware_trust,source_seq)
			VALUES ($1,$1,$2,$3,$4,$5,$6,'secret raw wire',$7,'trusted',$8)`, at, source, collector, org, collections, kind, data, seq)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert("collector-a", "org-a", base.Observer, "environment", []string{"group-a"}, stamp, int64(-1), `{"environment":{"mcp9808_c":24.5,"humidity_percent":null}}`)
	insert("collector-a", "org-b", base.Observer, "environment", []string{"group-b"}, stamp, nil, `{"marker":"other owner"}`)
	insert("collector-b", "org-a", base.Observer, "environment", []string{"group-a"}, stamp, nil, `{"marker":"other collector"}`)
	insert("collector-a", "org-a", "other receiver", "environment", []string{"group-a"}, stamp, nil, `{}`)
	insert("collector-a", "org-a", base.Observer, "timing", []string{"group-a"}, stamp, nil, `{"timing":{}}`)
	insert("collector-a", "org-a", base.Observer, "environment", []string{"group-a"}, base.Since.Add(-time.Second), nil, `{}`)
	insert("collector-a", "org-a", base.Observer, "environment", []string{"group-a"}, base.Until.Add(time.Second), nil, `{}`)
	for name, scope := range map[string]identity.Audience{
		"organization": base.Audience,
		"collection":   {Kind: identity.AudienceCollection, ID: "group-a"},
	} {
		t.Run(name, func(t *testing.T) {
			q := base
			q.Audience = scope
			page, err := s.QueryObserverSamples(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Samples) != 1 || page.HasMore {
				t.Fatalf("scope leaked or lost rows: %+v", page)
			}
			r := page.Samples[0]
			if r.Sequence == nil || *r.Sequence != "18446744073709551615" || r.Session != nil || r.SampleTime != nil || r.HardwareTrust != "trusted" || !strings.Contains(string(r.Details), `"humidity_percent": null`) {
				t.Fatalf("evidence changed: %+v", r)
			}
		})
	}
	t.Run("operator and tied pagination", func(t *testing.T) {
		q := base
		q.Audience = identity.Audience{Kind: identity.AudienceOperator, ID: "collector-a"}
		q.Limit = 1
		first, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(first.Samples) != 1 || !first.HasMore {
			t.Fatalf("first: %+v %v", first, err)
		}
		q.Offset = 1
		second, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(second.Samples) != 1 || second.HasMore {
			t.Fatalf("second: %+v %v", second, err)
		}
		if string(first.Samples[0].Details) == string(second.Samples[0].Details) {
			t.Fatal("repeated tied row")
		}
	})
	t.Run("empty and kind", func(t *testing.T) {
		q := base
		q.Observer = "unseen"
		p, err := s.QueryObserverSamples(ctx, q)
		if err != nil || p.Samples == nil || len(p.Samples) != 0 {
			t.Fatalf("empty: %+v %v", p, err)
		}
		q = base
		q.Kind = "timing"
		p, err = s.QueryObserverSamples(ctx, q)
		if err != nil || len(p.Samples) != 1 || p.Samples[0].Sequence != nil {
			t.Fatalf("timing: %+v %v", p, err)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := s.QueryObserverSamples(canceled, base); err == nil {
			t.Fatal("cancellation ignored")
		}
	})
	t.Run("policy boundary precision", func(t *testing.T) {
		q := base
		q.Since = stamp.Add(time.Nanosecond)
		p, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(p.Samples) != 0 {
			t.Fatalf("pre-policy microsecond leaked: %+v %v", p, err)
		}
		q.Since = base.Since
		q.Until = stamp.Add(-time.Nanosecond)
		p, err = s.QueryObserverSamples(ctx, q)
		if err != nil || len(p.Samples) != 0 {
			t.Fatalf("upper bound rounded forward: %+v %v", p, err)
		}
	})
	t.Run("transfer and collection withdrawal", func(t *testing.T) {
		q := base
		q.Observer = "transferred-receiver"
		transition := stamp.Add(time.Minute)
		insert("collector-a", "org-a", q.Observer, q.Kind, []string{"shared-group"}, stamp, nil, `{"owner":"a"}`)
		insert("collector-a", "org-b", q.Observer, q.Kind, []string{}, transition, nil, `{"owner":"b"}`)
		q.Audience.ID = "org-b"
		p, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(p.Samples) != 1 || !strings.Contains(string(p.Samples[0].Details), `"b"`) {
			t.Fatalf("new owner acquired old receipts: %+v %v", p, err)
		}
		q.Since = transition
		q.Audience.ID = "org-a"
		p, err = s.QueryObserverSamples(ctx, q)
		if err != nil || len(p.Samples) != 0 {
			t.Fatalf("old owner saw new receipts: %+v %v", p, err)
		}
		q.Audience = identity.Audience{Kind: identity.AudienceCollection, ID: "shared-group"}
		p, err = s.QueryObserverSamples(ctx, q)
		if err != nil || len(p.Samples) != 0 {
			t.Fatalf("withdrawn collection retained history across boundary: %+v %v", p, err)
		}
	})
	t.Run("oversized sample", func(t *testing.T) {
		q := base
		q.Observer = "oversized"
		insert("collector-a", "org-a", q.Observer, q.Kind, []string{}, stamp, nil, `{"value":"`+strings.Repeat("a", historyMaxSampleBytes)+`"}`)
		if _, err := s.QueryObserverSamples(ctx, q); err == nil {
			t.Fatal("oversized record accepted")
		}
	})
	t.Run("page byte budget", func(t *testing.T) {
		q := base
		q.Observer = "large-page"
		q.Limit = 500
		for i := 0; i < 100; i++ {
			insert("collector-a", "org-a", q.Observer, q.Kind, []string{}, stamp.Add(time.Duration(i)*time.Second), nil, `{"value":"`+strings.Repeat("<", 32*1024)+`"}`)
		}
		p, err := s.QueryObserverSamples(ctx, q)
		if err != nil || !p.HasMore || len(p.Samples) == 0 || len(p.Samples) >= 100 {
			t.Fatalf("unbounded page: count=%d more=%v err=%v", len(p.Samples), p.HasMore, err)
		}
		q.Offset = len(p.Samples)
		next, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(next.Samples) == 0 || !next.Samples[0].ReceivedAt.After(p.Samples[len(p.Samples)-1].ReceivedAt) {
			t.Fatalf("byte-limited pagination failed: %v", err)
		}
	})
}

func TestInterferenceHistoryPostgres(t *testing.T) {
	s := observerHistoryTestStore(t)
	ctx := context.Background()
	start := strings.Index(schemaSQL, "CREATE TABLE IF NOT EXISTS rf_samples (")
	end := strings.Index(schemaSQL[start:], "\n);")
	if _, err := s.pool.Exec(ctx, schemaSQL[start:start+end+3]+"ALTER TABLE rf_samples ADD COLUMN local_received_at timestamptz"); err != nil {
		t.Fatal(err)
	}
	q := historyQuery()
	q.Kind = "interference"
	if q.Validate() == nil {
		t.Fatal("wide window")
	}
	q.Until = q.Since.Add(time.Minute)
	for _, org := range []string{"org-a", "org-b"} {
		_, err := s.pool.Exec(ctx, `INSERT INTO rf_samples(ts,received_at,local_received_at,sample_time,source_id,collector_instance_id,organization_id,kind,raw,data)
   VALUES($1,$1,$1,$1,$2,$3,$4,'solution','wire','{"pvt":{"fix_type":3,"lat_e7":123,"pos_flags":1}}'),
         ($5,$5,$5,$5,$2,$3,$4,'solution','wire','{"status":{"spoof_state":2,"since_start_ms":123}}'),
         ($6,$6,$6,$6,$2,$3,$4,'jamming','wire','{"security_log":[],"spectrum":{"bins":"private"}}'),
         ($7,$7,$7,$7,$2,$3,$4,'jamming','wire','{"security_log":[{"detection_type":4,"event_type":1,"age_s":9}]}')`,
			q.Since, q.Observer, q.CollectorID, org, q.Since.Add(time.Second), q.Since.Add(2*time.Second), q.Since.Add(3*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.QueryObserverSamples(ctx, q)
	if err != nil || len(page.Samples) != 4 {
		t.Fatal(page, err)
	}
	empty, events := string(page.Samples[2].Details), string(page.Samples[3].Details)
	if !strings.Contains(empty, `"security_log": []`) || strings.Contains(empty, "spectrum") ||
		!strings.Contains(events, `"detection_type": 4`) || !strings.Contains(events, `"age_s": 9`) {
		t.Fatal(empty, events)
	}
	fix, status := string(page.Samples[0].Details), string(page.Samples[1].Details)
	if strings.Contains(fix, "lat_e7") || !strings.Contains(fix, `"fix_type": 3`) || !strings.Contains(fix, `"pos_flags": 1`) ||
		strings.Contains(status, "since_start_ms") || !strings.Contains(status, `"nav_spoof": 2`) {
		t.Fatal(fix, status)
	}
	q.Limit = 1
	for _, trust := range []string{"z", "a"} {
		_, err := s.pool.Exec(ctx, `INSERT INTO observer_samples(ts,received_at,sample_time,source_id,collector_instance_id,organization_id,kind,raw,data,hardware_trust,source_seq)
		VALUES($1,$1,$1,'tie',$2,'org-a','timing','wire',jsonb_build_object('attention',repeat('a',65000)),$3,-1)`, q.Since, q.CollectorID, trust)
		if err != nil {
			t.Fatal(err)
		}
	}
	q.Observer = "tie"
	for i := 0; i < 6; i++ {
		q.Offset = i % 2
		page, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(page.Samples) != 1 || page.HasMore != (q.Offset == 0) {
			t.Fatalf("tie %d %v", i, err)
		}
		got := page.Samples[0]
		if got.HardwareTrust != []string{"a", "z"}[q.Offset] || got.Session != nil || *got.Sequence != "18446744073709551615" {
			t.Fatalf("bad page %d", i)
		}
	}
	q.Offset = 0
	for _, col := range []string{"source_session", "hardware_trust"} {
		for _, table := range []string{"observer_samples", "rf_samples"} {
			q.Observer = "tie"
			if table == "rf_samples" {
				q.Observer = historyQuery().Observer
			}
			if _, err := s.pool.Exec(ctx, "UPDATE "+table+" SET "+col+"=repeat('X',257)"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.QueryObserverSamples(ctx, q); err == nil {
				t.Fatalf("accepted %s.%s", table, col)
			}
			if _, err := s.pool.Exec(ctx, "UPDATE "+table+" SET "+col+"='fixed'"); err != nil {
				t.Fatal(err)
			}
		}
	}

}

func TestIntegrationInterferenceClocks(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: testDSN(t)}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := historyQuery()
	q.Kind = "interference"
	q.Until = time.Now().UTC().Truncate(time.Microsecond)
	q.Since = q.Until.Add(-time.Minute)
	q.CollectorID = fmt.Sprintf("clock-%d", q.Until.UnixNano())
	inside, outside := q.Until.Add(-100*time.Millisecond), q.Until.Add(time.Millisecond)
	for i, pair := range [][2]time.Time{{inside, inside}, {inside, outside}, {outside, inside}, {outside, outside}} {
		processed := q.Until.Add(time.Duration(i)*(-48*time.Hour) + 100*time.Millisecond)
		args := []any{processed, pair[0], pair[1], q.Observer, q.CollectorID}
		for _, stmt := range []string{
			"INSERT INTO rf_samples(ts,received_at,local_received_at,sample_time,source_id,collector_instance_id,organization_id,kind,raw,data) VALUES($1,$2,$2,$3,$4,$5,'org-a','jamming','body','{\"Bands\":[]}')",
			"INSERT INTO observer_samples(ts,received_at,sample_time,source_id,collector_instance_id,organization_id,kind,raw,data) VALUES($1,$2,$3,$4,$5,'org-a','timing','body','{\"attention\":{}}')",
		} {
			if _, err := s.pool.Exec(ctx, stmt, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, want := range []time.Time{inside, outside} {
		page, err := s.QueryObserverSamples(ctx, q)
		if err != nil || len(page.Samples) != 2 {
			t.Fatalf("%v %v", page, err)
		}
		for _, sample := range page.Samples {
			if !sample.ReceivedAt.Equal(want) || !sample.SampleTime.Equal(want) {
				t.Fatalf("wrong window %+v", sample)
			}
		}
		q.Since = q.Until
		q.Until = q.Since.Add(time.Minute)
	}
}
