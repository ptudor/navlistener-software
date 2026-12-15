package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/ingest"
)

// testDSN returns the DSN for a live TimescaleDB instance, or skips the test if
// NAVLISTENER_TEST_DSN is unset. These tests exercise the real schema (schema.sql)
// and the regression fix replay-dedup ledger end to end — the pure-Go unit tests elsewhere
// in this package (dedupBatch, persistRetry) cover the same logic without a
// database, but only a live TimescaleDB can confirm the SQL itself is correct
// (the unnest/ON CONFLICT/RETURNING upsert, the hypertable + plain-table mix, the
// prune DELETE).
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("NAVLISTENER_TEST_DSN")
	if dsn == "" {
		t.Skip("NAVLISTENER_TEST_DSN not set; skipping live-TimescaleDB integration test")
	}
	return dsn
}

func integrationLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// schemaDropper is the part of a pool or a connection that runs a statement.
type schemaDropper interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// dropScratchSchema drops a test's scratch schema, named as a quoted
// identifier. The schema holds hypertables whose compression and retention
// policies were installed a moment ago, and the extension runs a new policy at
// once. The drop then waits for a job that is starting while that job waits for
// a catalog lock the drop already holds, and PostgreSQL ends the deadlock by
// aborting one of the two. When it aborts the drop nothing was dropped, and
// the job it lost to is finished or gone a moment later, so the drop is run
// again, as applyPolicies reruns its own transaction after the same conflict.
func dropScratchSchema(t *testing.T, ctx context.Context, db schemaDropper, quoted string) {
	t.Helper()
	const attempts = 5
	var err error
	for range attempts {
		if _, err = db.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err == nil || !isTransientConflict(err) {
			break
		}
		time.Sleep(policyRetryBackoff)
	}
	if err != nil {
		t.Error(err)
	}
}

// clearLedger removes every replay claim of source. The ledger is keyed by
// session_key, so a source's claims are reached through nav_frames_sessions.
func clearLedger(t *testing.T, pool *pgxpool.Pool, source string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`DELETE FROM nav_frames_seq_seen WHERE session_key IN (SELECT session_key FROM nav_frames_sessions WHERE source_id = $1)`, source); err != nil {
		t.Fatalf("cleanup nav_frames_seq_seen: %v", err)
	}
}

// ledgerClaims counts the replay claims held for source.
func ledgerClaims(t *testing.T, pool *pgxpool.Pool, source string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM nav_frames_seq_seen l JOIN nav_frames_sessions s USING (session_key) WHERE s.source_id = $1`, source).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// isolatedDSN returns the DSN for a database with **no navlistener tables** —
// distinct from testDSN's shared instance — for tests that need to control initial
// table state (e.g. simulating a pre-existing intsat deployment) before store.New
// applies schema.sql. Skips if NAVLISTENER_TEST_DSN_ISOLATED is unset.
//
// Setup, both parts required:
//
//	createdb navlistener_test_isolated
//	psql -d navlistener_test_isolated -c 'CREATE EXTENSION timescaledb'
//
// "Empty" means empty of *our* tables, not of the extension: store.New requires
// TimescaleDB to be present already and deliberately does not install it (that needs
// a superuser), so a genuinely bare database fails these tests on the extension check
// long before reaching the column-drift check they exist to exercise.
func isolatedDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("NAVLISTENER_TEST_DSN_ISOLATED")
	if dsn == "" {
		t.Skip("NAVLISTENER_TEST_DSN_ISOLATED not set; skipping isolated-database integration test")
	}
	return dsn
}

// TestIntegrationSchemaApplies confirms store.New connects, requires TimescaleDB,
// applies schema.sql (including the regression fix nav_frames_seq_seen ledger), and installs
// the compression/retention policies without error against a real database.
func TestIntegrationSchemaApplies(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	var toRegclass string
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('nav_frames_seq_seen')::text`).Scan(&toRegclass); err != nil {
		t.Fatalf("query nav_frames_seq_seen: %v", err)
	}
	if toRegclass != "nav_frames_seq_seen" {
		t.Errorf("nav_frames_seq_seen table not created")
	}
	var chunkSeconds int64
	if err := s.pool.QueryRow(ctx, `SELECT extract(epoch FROM time_interval)::bigint
		FROM timescaledb_information.dimensions
		WHERE hypertable_name = 'nav_frames' AND column_name = 'ts'`).Scan(&chunkSeconds); err != nil {
		t.Fatalf("query nav_frames chunk interval: %v", err)
	}
	if chunkSeconds != 24*60*60 {
		t.Errorf("nav_frames chunk interval = %d seconds, want one day", chunkSeconds)
	}
}

// TestIntegrationReplayDedup drives the full regression fix path against a live database: a
// push-path frame replayed on reconnect (same source, same feeder_seq) must not
// duplicate in nav_frames, a genuinely new sequence must persist, and dial-mode
// frames (no feeder_seq) must never be deduplicated against each other.
func TestIntegrationReplayDedup(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	const obs, dial = "obsA-integration", "dial1-integration"
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames WHERE source_id = ANY($1)`, []string{obs, dial}); err != nil {
		t.Fatalf("cleanup nav_frames: %v", err)
	}
	clearLedger(t, s.pool, obs)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()

	now := time.Now()
	mk := func(source, session string, seq uint64, hasSeq bool, raw []byte) *NavFrame {
		return &NavFrame{
			Ts: time.Now(), ReceivedAt: now, SourceID: source,
			GnssID: 0, SvID: 1, SigID: 0, MsgType: 1, Raw: raw,
			SourceSeq: seq, HasSourceSeq: hasSeq, Session: session,
		}
	}

	s.Enqueue(mk(obs, "boot-a", 100, true, []byte{1, 2, 3}))
	s.Enqueue(mk(dial, "", 0, false, []byte{4, 5, 6}))
	time.Sleep(250 * time.Millisecond)

	// Reconnect replay of seq 100, plus a genuinely new seq 101; a second dial-mode
	// frame with identical content (dial-mode never dedups). Then the regression fix
	// scenario itself: a REBOOTED feeder (fresh session) reusing seq 100 — a
	// different frame in a different sequence space that must persist, where the
	// pre-session ledger silently discarded it as a replay.
	s.Enqueue(mk(obs, "boot-a", 100, true, []byte{1, 2, 3}))
	s.Enqueue(mk(obs, "boot-a", 101, true, []byte{7, 8, 9}))
	s.Enqueue(mk(dial, "", 0, false, []byte{4, 5, 6}))
	s.Enqueue(mk(obs, "boot-b", 100, true, []byte{10, 11, 12}))
	time.Sleep(250 * time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Store.Run did not shut down")
	}

	// A fresh pool for verification, since s.pool was closed by Run's shutdown.
	verify, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("verify store.New: %v", err)
	}
	defer verify.pool.Close()

	var navCount, dialCount int
	if err := verify.pool.QueryRow(ctx, `SELECT count(*) FROM nav_frames WHERE source_id = $1`, obs).Scan(&navCount); err != nil {
		t.Fatal(err)
	}
	if err := verify.pool.QueryRow(ctx, `SELECT count(*) FROM nav_frames WHERE source_id = $1`, dial).Scan(&dialCount); err != nil {
		t.Fatal(err)
	}
	ledgerCount := ledgerClaims(t, verify.pool, obs)

	// Three, not two: (boot-a,100), (boot-a,101), and (boot-b,100). The last is the
	// regression fix case this test's own body was extended to cover — a rebooted feeder
	// reusing seq 100 in a fresh sequence space — which the session dimension of the
	// dedup key must let through. The expectation was left at 2 when that case was
	// added, and no local TimescaleDB could run this test to catch it.
	if navCount != 3 {
		t.Errorf("nav_frames rows for %s = %d, want 3 (boot-a seq 100 once with its replay dropped, boot-a seq 101, and boot-b seq 100 from the rebooted feeder)", obs, navCount)
	}
	if dialCount != 2 {
		t.Errorf("nav_frames rows for %s = %d, want 2 (dial-mode frames are never deduplicated)", dial, dialCount)
	}
	if ledgerCount != 3 {
		t.Errorf("nav_frames_seq_seen rows for %s = %d, want 3 (boot-a seq 100, boot-a seq 101, boot-b seq 100 — the ledger is keyed on session too)", obs, ledgerCount)
	}
}

// TestIntegrationAtomicReplayClaim proves the replay claim is not stranded when
// CopyFrom rejects the corresponding raw row. The second attempt uses the same
// key with valid JSON and must persist exactly once.
func TestIntegrationAtomicReplayClaim(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close() // persistAtomicOnce below retains the writer connection; Close releases it

	const source = "r002-atomic-integration"
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames WHERE source_id = $1`, source); err != nil {
		t.Fatal(err)
	}
	clearLedger(t, s.pool, source)
	now := time.Now()
	frame := &NavFrame{Ts: now, ReceivedAt: now, SourceID: source, GnssID: 0, SvID: 1,
		SigID: 0, MsgType: 0x10, Raw: []byte{1}, Decoded: []byte(`{not-json`),
		SourceSeq: 1, HasSourceSeq: true, Session: "boot-r002"}
	if _, err := s.persistAtomicOnce(ctx, []*NavFrame{frame}); err == nil {
		t.Fatal("invalid JSON CopyFrom unexpectedly succeeded")
	}
	if claims := ledgerClaims(t, s.pool, source); claims != 0 {
		t.Fatalf("dedup claims after failed CopyFrom = %d, want 0", claims)
	}
	// The session the rolled-back claim created rolled back with it, and its
	// key was never cached, so the retry resolves it afresh.
	if _, cached := s.sessionKeys[sessionPair{source, "boot-r002"}]; cached {
		t.Fatal("session key cached from a rolled-back transaction")
	}

	frame.Decoded = []byte(`{"ok":true}`)
	if n, err := s.persistAtomicOnce(ctx, []*NavFrame{frame}); err != nil || n != 1 {
		t.Fatalf("retry persist = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := s.persistAtomicOnce(ctx, []*NavFrame{frame}); err != nil || n != 0 {
		t.Fatalf("replay persist = (%d, %v), want (0, nil)", n, err)
	}
	var rows int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM nav_frames WHERE source_id = $1`, source).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("nav_frames rows = %d, want exactly 1", rows)
	}
}

// TestIntegrationQueryEventsTotalPastLastPage guards QueryEvents' total is
// observed only via the paginated rows' count(*) OVER() -- a page past the last
// matching row (offset >= the matching count) returns zero rows, and without a
// fallback count total silently collapses to 0 even though rows genuinely match.
func TestIntegrationQueryEventsTotalPastLastPage(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	const sv = "R114-integration-sv"
	if _, err := s.pool.Exec(ctx, `DELETE FROM gnss_events WHERE sv = $1`, sv); err != nil {
		t.Fatalf("cleanup gnss_events: %v", err)
	}
	now := time.Now()
	for i := 0; i < 5; i++ {
		if _, err := s.WriteEvent(ctx, EventRow{
			Time: now.Add(time.Duration(i) * time.Second), SV: sv, Type: "orbit_disco", Severity: 1,
			DedupeKey: fmt.Sprintf("r114-test-%d", i),
		}); err != nil {
			t.Fatalf("WriteEvent %d: %v", i, err)
		}
	}

	events, total, err := s.QueryEvents(ctx, EventQuery{SV: sv, Limit: 100, Offset: 10})
	if err != nil {
		t.Fatalf("QueryEvents: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("events at offset=10 = %d, want 0 (only 5 rows exist)", len(events))
	}
	if total != 5 {
		t.Errorf("total = %d, want 5 (the fix spec's exact verification: insert 5, offset=10, total must still read 5)", total)
	}

	// A within-range page still reports the same total.
	events, total, err = s.QueryEvents(ctx, EventQuery{SV: sv, Limit: 100, Offset: 0})
	if err != nil {
		t.Fatalf("QueryEvents: %v", err)
	}
	if len(events) != 5 || total != 5 {
		t.Errorf("first page = %d events / total %d, want 5/5", len(events), total)
	}
}

func TestIntegrationRFConstraintReplay(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, config.Store{DSN: isolatedDSN(t), BatchSize: 100, BatchEvery: 50 * time.Millisecond,
		RawRetention: "7 days", CompressAfter: "1 day"}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, dedupe := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("dedupe=%t/reverse=%t", dedupe, reverse), func(t *testing.T) {
				source := fmt.Sprintf("constraint-%d", time.Now().UnixNano())
				tr := ingest.NewDurableTracker()
				s.SetDurableNotify(tr.Resolved)
				now := time.Now()
				nav := seqFrame(source, "boot", 1, 1)
				a, b := seqFrame(source, "boot", 2, 2), seqFrame(source, "boot", 3, 3)
				a.RF = &RFSample{Kind: "jamming", Data: []byte("{}")}
				b.RF = &RFSample{Kind: "solution", Data: []byte("{}")}
				batch := []*NavFrame{nav, a, b}
				if reverse {
					batch = []*NavFrame{b, a, nav}
				}
				for i, f := range batch {
					f.SourceSeq = uint64(i + 1)
					f.Ts, f.ReceivedAt = now, now
					tr.Received(source, "boot", f.SourceSeq, true)
				}
				wantWritten := int64(1)
				if dedupe {
					if _, err := s.persistAtomicOnce(ctx, []*NavFrame{nav}); err != nil {
						t.Fatal(err)
					}
					wantWritten = 0
				}
				const drop = "ALTER TABLE rf_samples DROP CONSTRAINT IF EXISTS reject_rf_test"
				if _, err := s.pool.Exec(ctx, "ALTER TABLE rf_samples ADD CONSTRAINT reject_rf_test CHECK (false) NOT VALID"); err != nil {
					t.Fatal(err)
				}
				defer s.pool.Exec(ctx, drop)
				w, d, abort, failed := s.persistAtomicRetry(ctx, batch)
				wantMark := uint64(1)
				if reverse {
					wantMark = 0
				}
				if w != wantWritten || d != 2 || abort || !failed || tr.Watermark(source, "boot") != wantMark || ledgerClaims(t, s.pool, source) != 1 {
					t.Fatalf("written %d dropped %d abort %t failed %t watermark %d", w, d, abort, failed, tr.Watermark(source, "boot"))
				}
				if _, err := s.pool.Exec(ctx, drop); err != nil {
					t.Fatal(err)
				}
				for _, want := range []int64{2, 0} {
					w, d, abort, failed = s.persistAtomicRetry(ctx, batch)
					if w != want || d != 0 || abort || failed || tr.Watermark(source, "boot") != 3 {
						t.Fatalf("replay %d %d %t %t", w, d, abort, failed)
					}
				}
				var navRows, rfRows int
				if err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM nav_frames WHERE source_id=$1),
					(SELECT count(*) FROM rf_samples WHERE source_id=$1)`, source).Scan(&navRows, &rfRows); err != nil || navRows != 1 || rfRows != 2 {
					t.Fatalf("nav %d RF %d: %v", navRows, rfRows, err)
				}
			})
		}
	}
}

func TestIntegrationRetireDuringClaim(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := New(ctx, config.Store{DSN: testDSN(t), BatchSize: 100, BatchEvery: 50 * time.Millisecond,
		RawRetention: "7 days", CompressAfter: "1 day"}, integrationLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// An independent writer has a separate mutex and session cache.
	other := &Store{pool: s.pool, seqSeenRetention: s.seqSeenRetention, log: integrationLog()}
	for _, retireFirst := range []bool{false, true} {
		p := sessionPair{fmt.Sprintf("retire-%t", retireFirst), "boot"}
		clearLedger(t, s.pool, p.source)
		if _, err := s.pool.Exec(ctx, "DELETE FROM nav_frames WHERE source_id=$1", p.source); err != nil {
			t.Fatal(err)
		}
		old := seedSession(t, s.pool, p.source, p.session)
		if _, err := s.pool.Exec(ctx, "UPDATE nav_frames_sessions SET first_seen=now()-interval '30 days' WHERE session_key=$1", old); err != nil {
			t.Fatal(err)
		}
		s.sessionKeys[p] = old
		f := seqFrame(p.source, p.session, 1, 1)
		f.Ts, f.ReceivedAt = time.Now(), time.Now()
		if retireFirst {
			other.pruneSeqSeen(ctx)
			if n, err := s.persistAtomicOnce(ctx, []*NavFrame{f}); err != nil || n != 1 || s.sessionKeys[p] == old {
				t.Fatalf("stale session reused: %v %v %v", s.sessionKeys, n, err)
			}
		} else {
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if keys, err := s.resolveSessionKeys(ctx, tx, []sessionPair{p}); err != nil || keys[p] != old {
				t.Fatalf("resolve: %v %v", keys, err)
			}
			other.pruneSeqSeen(ctx)
			_, keys, err := s.claimSeqKeys(ctx, tx, []seqKey{{p.source, p.session, 1}})
			if err != nil || keys[p] != old {
				t.Fatalf("lost pinned key: %v %v", keys, err)
			}
			if _, err := tx.CopyFrom(ctx, pgx.Identifier{"nav_frames"}, copyColumns, pgx.CopyFromRows([][]any{navFrameToRow(f)})); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
		clear(s.sessionKeys)
		if n, err := s.persistAtomicOnce(ctx, []*NavFrame{f}); err != nil || n != 0 {
			t.Fatalf("replay: %v %v", n, err)
		}
		var sessions, raw, orphan int
		if err := s.pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM nav_frames_sessions WHERE source_id=$1),
			(SELECT count(*) FROM nav_frames WHERE source_id=$1),
			(SELECT count(*) FROM nav_frames_seq_seen l LEFT JOIN nav_frames_sessions s USING(session_key)
			 WHERE s.session_key IS NULL)`, p.source).Scan(&sessions, &raw, &orphan); err != nil {
			t.Fatal(err)
		}
		if sessions != 1 || raw != 1 || orphan != 0 || ledgerClaims(t, s.pool, p.source) != 1 {
			t.Fatalf("retireFirst=%t sessions=%d raw=%d orphan=%d", retireFirst, sessions, raw, orphan)
		}
	}
}

// TestIntegrationPruneSeqSeen confirms pruneSeqSeen deletes ledger entries older
// than the configured raw-retention window and leaves recent ones alone.
func TestIntegrationPruneSeqSeen(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	const source = "prune-integration"
	clearLedger(t, s.pool, source)
	old := time.Now().Add(-30 * 24 * time.Hour)
	recent := time.Now()
	// The ledger is keyed by the session's BIGINT key; the prune is keyed on
	// seen_at alone, so one session is enough to exercise it.
	key := seedSession(t, s.pool, source, "boot-prune")
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO nav_frames_seq_seen (session_key, feeder_seq, seen_at) VALUES ($1, 1, $2), ($1, 2, $3)`,
		key, old, recent); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s.pruneSeqSeen(ctx)

	if remaining := ledgerClaims(t, s.pool, source); remaining != 1 {
		t.Errorf("remaining ledger rows = %d, want 1 (only the recent entry should survive a 7-day prune)", remaining)
	}
	// The session still has a claim, so it survives the sweep's session pass.
	var sessions int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM nav_frames_sessions WHERE source_id = $1`, source).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 {
		t.Errorf("sessions for %s = %d, want 1 (a session with a live claim is kept)", source, sessions)
	}
}

// seedSession creates (or finds) the session row for source/session and
// returns its key, the way a test seeds ledger rows directly.
func seedSession(t *testing.T, pool *pgxpool.Pool, source, session string) int64 {
	t.Helper()
	var key int64
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO nav_frames_sessions (source_id, session_id) VALUES ($1, $2)
		 ON CONFLICT (source_id, session_id) DO UPDATE SET source_id = EXCLUDED.source_id
		 RETURNING session_key`, source, session).Scan(&key); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return key
}

// intsatGnssEventsDDL and intsatGnssSnapshotsDDL are copied verbatim from
// apps/intsat/go/migrations/001_init.sql (this repo's sibling product,
// docs/DESIGN.md's stated compatibility goal) to regression-test actual
// premise: today the two schemas are column-identical, but nothing enforces that
// going forward, and this pins the real shape rather than a hypothetical one.
const intsatGnssEventsDDL = `
CREATE TABLE IF NOT EXISTS gnss_events (
    id          BIGSERIAL,
    time        TIMESTAMPTZ NOT NULL,
    sv          TEXT NOT NULL,
    event_type  TEXT NOT NULL,
    old_value   TEXT,
    new_value   TEXT,
    severity    SMALLINT NOT NULL DEFAULT 0,
    message     TEXT,
    raw         JSONB
);`

const intsatGnssSnapshotsDDL = `
CREATE TABLE IF NOT EXISTS gnss_snapshots (
    time        TIMESTAMPTZ NOT NULL,
    endpoint    TEXT NOT NULL,
    data        JSONB NOT NULL
);`

// TestIntegrationVerifyRequiredColumnsAcceptsIntsatSchema guards happy
// path: a database where gnss_events/gnss_snapshots were already created by
// intsat's actual 001_init.sql (verified byte-identical to navlistener's own
// column set as of this fix) must not be rejected by verifyRequiredColumns.
func TestIntegrationVerifyRequiredColumnsAcceptsIntsatSchema(t *testing.T) {
	dsn := isolatedDSN(t)
	ctx := context.Background()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, intsatGnssEventsDDL); err != nil {
		t.Fatalf("pre-create gnss_events (intsat shape): %v", err)
	}
	if _, err := pool.Exec(ctx, intsatGnssSnapshotsDDL); err != nil {
		t.Fatalf("pre-create gnss_snapshots (intsat shape): %v", err)
	}

	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New rejected an intsat-pre-created schema it should accept: %v", err)
	}
	s.pool.Close()
}

// TestIntegrationVerifyRequiredColumnsFailsOnMissingColumn guards failure
// path: a pre-existing gnss_events missing a column this build requires (here,
// `raw`) must fail store.New with a clear, actionable error — not a working start
// that only fails later on the first WriteEvent/QueryEvents touching that column.
func TestIntegrationVerifyRequiredColumnsFailsOnMissingColumn(t *testing.T) {
	dsn := isolatedDSN(t)
	ctx := context.Background()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	// If TestIntegrationVerifyRequiredColumnsAcceptsIntsatSchema already ran against
	// this same isolated DB, gnss_events exists with the right shape; drop it so
	// this test controls the initial state.
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS gnss_events CASCADE`); err != nil {
		t.Fatalf("drop gnss_events: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE gnss_events (
		id BIGSERIAL, time TIMESTAMPTZ NOT NULL, sv TEXT NOT NULL, event_type TEXT NOT NULL,
		old_value TEXT, new_value TEXT, severity SMALLINT NOT NULL DEFAULT 0, message TEXT
		-- raw JSONB intentionally omitted
	)`); err != nil {
		t.Fatalf("pre-create incompatible gnss_events: %v", err)
	}

	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	_, err = New(ctx, cfg, integrationLog())
	if err == nil {
		t.Fatal("store.New succeeded against a gnss_events missing the raw column, want a fail-fast error")
	}
	if !strings.Contains(err.Error(), "gnss_events") || !strings.Contains(err.Error(), "raw") {
		t.Errorf("error = %q, want it to name the table and the missing column", err.Error())
	}
	t.Logf("got expected error: %v", err)

	// Restore a compatible table so a later run of the happy-path test against this
	// same isolated DB isn't left broken.
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS gnss_events CASCADE`); err != nil {
		t.Fatalf("cleanup gnss_events: %v", err)
	}
}

// TestIntegrationNotifyPayloadBounded guards an event with a multi-KB
// message must not fail its INSERT (pg_notify's ~8000-byte payload limit would
// raise inside the AFTER INSERT trigger and fail the whole transaction if message
// were still in the payload), and the fired notification's payload must be well
// under the limit regardless of message length.
func TestIntegrationNotifyPayloadBounded(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN gnss_event_v2"); err != nil {
		t.Fatalf("LISTEN: %v", err)
	}

	longMessage := strings.Repeat("x", 20_000) // well past pg_notify's ~8000-byte payload limit
	id, err := s.WriteEvent(ctx, EventRow{
		Audience: "public", RedactionClass: "public_policy_filtered",
		Time: time.Now(), SV: "G01-notify-test", Type: "test_event", Severity: 1, Message: longMessage,
		DedupeKey: fmt.Sprintf("notify-test-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatalf("WriteEvent with a %d-byte message failed (pg_notify payload limit leaking into the INSERT): %v", len(longMessage), err)
	}

	nctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := conn.Conn().WaitForNotification(nctx)
	if err != nil {
		t.Fatalf("WaitForNotification: %v", err)
	}
	if n.Channel != "gnss_event_v2" {
		t.Errorf("notification channel = %q, want gnss_event_v2", n.Channel)
	}
	if len(n.Payload) > 1000 {
		t.Errorf("notification payload is %d bytes, want well under pg_notify's ~8000-byte limit", len(n.Payload))
	}
	if strings.Contains(n.Payload, "xxxx") {
		t.Error("notification payload contains the long message; it must carry only id/sv/type/severity")
	}
	if !strings.Contains(n.Payload, fmt.Sprintf(`"id" : %d`, id)) { // json_build_object spaces its colons
		t.Errorf("notification payload = %q, want it to carry the inserted event's id (%d)", n.Payload, id)
	}
}

// TestIntegrationEventAudienceSequencesDoNotCross proves regression fix against the
// real cursor table: an operator-only event between two public events cannot
// create a gap in the public SSE/query id sequence.
func TestIntegrationEventAudienceSequencesDoNotCross(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	stamp := fmt.Sprintf("rju439-%d", time.Now().UnixNano())
	write := func(audience, suffix string) int64 {
		t.Helper()
		seq, err := s.WriteEvent(ctx, EventRow{
			Audience: audience, RedactionClass: "test", Time: time.Now(),
			SV: stamp, Type: "test_event", DedupeKey: stamp + "-" + suffix,
		})
		if err != nil {
			t.Fatalf("WriteEvent(%s): %v", audience, err)
		}
		return seq
	}
	public1 := write("public", "public-a")
	_ = write("operator:local", "private-between")
	public2 := write("public", "public-b")
	if public2 != public1+1 {
		t.Fatalf("public sequence jumped %d -> %d after private event", public1, public2)
	}

	pub, total, err := s.QueryEvents(ctx, EventQuery{Audience: "public", SV: stamp, Limit: 10})
	if err != nil || total != 2 || len(pub) != 2 {
		t.Fatalf("public query = %d/%d, %v", len(pub), total, err)
	}
	op, total, err := s.QueryEvents(ctx, EventQuery{Audience: "operator:local", SV: stamp, Limit: 10})
	if err != nil || total != 1 || len(op) != 1 {
		t.Fatalf("operator query = %d/%d, %v", len(op), total, err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM gnss_events WHERE sv = $1`, stamp); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

// TestIntegrationEventWriteIdempotent proves the regression fix contract against a
// live database: retrying WriteEvent with the identical row (the ambiguous
// commit-then-client-error case — PostgreSQL committed but the client saw a
// timeout) returns the SAME already-committed id and leaves exactly one row,
// while a distinct confirmation (its own dedupe key) still inserts freshly.
func TestIntegrationEventWriteIdempotent(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	const sv = "R152-integration-sv"
	if _, err := s.pool.Exec(ctx, `DELETE FROM gnss_events WHERE sv = $1`, sv); err != nil {
		t.Fatalf("cleanup gnss_events: %v", err)
	}

	row := EventRow{
		Time: time.Now(), SV: sv, Type: "orbit_disco", Severity: 2,
		DedupeKey: fmt.Sprintf("r152-test-%d", time.Now().UnixNano()),
	}
	id1, err := s.WriteEvent(ctx, row)
	if err != nil {
		t.Fatalf("first WriteEvent: %v", err)
	}
	id2, err := s.WriteEvent(ctx, row) // the retry after an ambiguous result
	if err != nil {
		t.Fatalf("retried WriteEvent: %v", err)
	}
	if id1 != id2 {
		t.Errorf("retry returned id %d, want the committed id %d", id2, id1)
	}
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM gnss_events WHERE sv = $1`, sv).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Errorf("rows after retry = %d, want 1", count)
	}

	// A different confirmation (fresh key) at the same instant still inserts.
	row2 := row
	row2.DedupeKey = row.DedupeKey + "-b"
	id3, err := s.WriteEvent(ctx, row2)
	if err != nil {
		t.Fatalf("distinct-key WriteEvent: %v", err)
	}
	if id3 == id1 {
		t.Errorf("distinct confirmation reused id %d", id1)
	}

	// An empty key is a caller bug and must be rejected, not silently unprotected.
	if _, err := s.WriteEvent(ctx, EventRow{Time: time.Now(), SV: sv, Type: "orbit_disco"}); err == nil {
		t.Error("WriteEvent accepted an empty dedupe key")
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM gnss_events WHERE sv = $1`, sv); err != nil {
		t.Fatalf("cleanup gnss_events: %v", err)
	}
}

// TestIntegrationQueryNavFramesAcrossChunks exercises QueryNavFrames against a real
// hypertable, which is the only place its ordering contract can actually be tested.
// schema.sql sets chunk_time_interval to 1 day, and a QA replay window spans many
// days, so the rows a replay consumes are physically spread across chunks. A plain
// table — the workaround used while local TimescaleDB was Apache-licensed and could
// not apply schema.sql — stores them in one heap and would report a total order the
// hypertable does not owe us.
//
// It also pins the two properties a replay depends on and a unit test cannot reach:
// the window is half-open (Since inclusive, Until exclusive), and freqid survives the
// round trip, which is the whole reason the column exists (a GLONASS frame cannot be
// replayed without its FDMA channel, and it is absent from raw).
func TestIntegrationQueryNavFramesAcrossChunks(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	const source = "qnf-integration"
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames WHERE source_id = $1`, source); err != nil {
		t.Fatalf("cleanup: %v", err)
	}

	// Six frames at 25-hour spacing: with a 1-day chunk interval every frame lands
	// in a different chunk, so a correct result cannot come from within-chunk order.
	base := time.Now().Add(-6 * 24 * time.Hour).UTC().Truncate(24 * time.Hour)
	const step = 25 * time.Hour
	const n = 6
	rows := make([][]any, 0, n)
	for i := range n {
		at := base.Add(time.Duration(i) * step)
		rows = append(rows, navFrameToRow(&NavFrame{
			Ts: at, ReceivedAt: at, SourceID: source,
			GnssID: 6, SvID: 1 + i, SigID: 0, FreqID: i, MsgType: 0x30,
			Raw: []byte{byte(i), 0, 0, 0}, DecoderVer: "test",
		}))
	}
	// Insert in reverse reception-time order: regression fix now preserves this
	// first-storage admission order, even when the receiver clock goes backwards.
	for i := len(rows) - 1; i >= 0; i-- {
		if _, err := s.copyRows(ctx, rows[i:i+1]); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}

	glo := 6
	var got []StoredNavFrame
	// Half-open window: [base, base+step*(n-1)) must exclude the final frame.
	if err := s.QueryNavFrames(ctx, NavFrameQuery{
		GnssID: &glo, SourceID: source,
		Since: base, Until: base.Add(step * time.Duration(n-1)),
	}, func(f StoredNavFrame) error {
		got = append(got, f)
		return nil
	}); err != nil {
		t.Fatalf("QueryNavFrames: %v", err)
	}

	if len(got) != n-1 {
		t.Fatalf("got %d frames, want %d (Until is exclusive, so the last frame is out)", len(got), n-1)
	}
	for i, f := range got {
		index := n - 2 - i // last timestamp excluded; remaining admission order is descending
		if want := base.Add(time.Duration(index) * step); !f.ReceivedAt.Equal(want) {
			t.Errorf("frame %d received_at = %s, want %s (rows must retain first-storage order across chunks)",
				i, f.ReceivedAt, want)
		}
		if f.FreqID != index {
			t.Errorf("frame %d freqid = %d, want %d — the GLONASS channel did not survive the round trip", i, f.FreqID, index)
		}
		if f.SvID != 1+index {
			t.Errorf("frame %d svid = %d, want %d", i, f.SvID, 1+index)
		}
	}
}

// TestIntegrationQueryNavFramesLimitIsLoud pins that hitting the row cap reports
// ErrNavFrameLimit rather than truncating silently. A distribution built from a
// quietly clipped head is wrong in a way that still looks entirely plausible, so the
// caller has to be told.
func TestIntegrationQueryNavFramesLimitIsLoud(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	const source = "qnf-limit-integration"
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames WHERE source_id = $1`, source); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Hour)
	for i := range 4 {
		at := base.Add(time.Duration(i) * time.Minute)
		if _, err := s.copyRows(ctx, [][]any{navFrameToRow(&NavFrame{
			Ts: at, ReceivedAt: at, SourceID: source,
			GnssID: 6, SvID: 1, SigID: 0, FreqID: 0, MsgType: 0x30,
			Raw: []byte{0, 0, 0, 0}, DecoderVer: "test",
		})}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	seen := 0
	err = s.QueryNavFrames(ctx, NavFrameQuery{
		SourceID: source, Since: base, Limit: 2,
	}, func(StoredNavFrame) error { seen++; return nil })
	if !errors.Is(err, ErrNavFrameLimit) {
		t.Fatalf("err = %v, want ErrNavFrameLimit", err)
	}
	if seen != 2 {
		t.Errorf("delivered %d frames before the cap, want 2", seen)
	}
}

// TestIntegrationWriterCommitsWhileReadersHoldThePool proves the batched writer
// holds its own pool connection: with every other connection held by slow
// reads, a batch must still commit within one flush cycle instead of waiting
// behind the readers through the writer's retry budget and being dropped.
func TestIntegrationWriterCommitsWhileReadersHoldThePool(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, MaxConns: 3, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	const obs = "obs-pool-integration"
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames WHERE source_id = $1`, obs); err != nil {
		t.Fatalf("cleanup nav_frames: %v", err)
	}
	clearLedger(t, s.pool, obs)
	resolved := make(chan uint64, 8)
	s.SetDurableNotify(func(source, session string, seq uint64) {
		if source == obs {
			resolved <- seq
		}
	})
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	readCtx, stopReaders := context.WithCancel(ctx)
	var readers sync.WaitGroup
	var stopOnce sync.Once
	// Readers release before Run closes the pool: pool.Close blocks until every
	// acquired connection is back.
	stop := func() {
		stopOnce.Do(func() {
			stopReaders()
			readers.Wait()
			cancel()
			<-done
		})
	}
	defer stop()

	frame := func(seq uint64) *NavFrame {
		return &NavFrame{Ts: time.Now(), ReceivedAt: time.Now(), SourceID: obs, SvID: 1, MsgType: 1,
			Raw: []byte{byte(seq)}, SourceSeq: seq, HasSourceSeq: true, Session: "boot-a"}
	}
	awaitSeq := func(want uint64, within time.Duration) {
		t.Helper()
		timeout := time.After(within)
		for {
			select {
			case seq := <-resolved:
				if seq == want {
					return
				}
			case <-timeout:
				t.Fatalf("seq %d not durably resolved within %v", want, within)
			}
		}
	}
	// A first commit proves the writer is up; it keeps its connection afterwards.
	s.Enqueue(frame(1))
	awaitSeq(1, 5*time.Second)

	for i := 0; i < cfg.MaxConns-1; i++ {
		actx, acancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := s.pool.Acquire(actx)
		acancel()
		if err != nil {
			t.Fatalf("acquire reader %d: %v (the writer should hold exactly one of %d connections)", i, err, cfg.MaxConns)
		}
		readers.Add(1)
		go func() {
			defer readers.Done()
			defer conn.Release()
			_, _ = conn.Exec(readCtx, `SELECT pg_sleep(30)`) // a slow read, cut by stop()
		}()
	}
	if got := s.pool.Stat().AcquiredConns(); got != int32(cfg.MaxConns) {
		t.Fatalf("acquired connections = %d, want %d (writer + %d readers holding the whole pool)", got, cfg.MaxConns, cfg.MaxConns-1)
	}

	// Every reader slot is held for 30 s; the writer must not need one.
	s.Enqueue(frame(2))
	awaitSeq(2, 2*time.Second)
	stop()

	verify, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("verify store.New: %v", err)
	}
	defer verify.pool.Close()
	var n int
	if err := verify.pool.QueryRow(ctx, `SELECT count(*) FROM nav_frames WHERE source_id = $1`, obs).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("nav_frames rows for %s = %d, want 2", obs, n)
	}
}

// TestIntegrationSchemaVersionNewerThanBuildFailsFast: store.New marks the
// database with this build's schema generation, and a database marked by a
// newer build must refuse this one at startup with an actionable message.
func TestIntegrationSchemaVersionNewerThanBuildFailsFast(t *testing.T) {
	dsn := isolatedDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	var stored int
	if err := s.pool.QueryRow(ctx, `SELECT version FROM navlistener_schema`).Scan(&stored); err != nil || stored != schemaVersion {
		t.Fatalf("schema marker = %d (%v), want %d", stored, err, schemaVersion)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE navlistener_schema SET version = $1`, schemaVersion+1); err != nil {
		t.Fatal(err)
	}
	s.Close()
	defer func() {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatalf("restore connect: %v", err)
		}
		defer pool.Close()
		if _, err := pool.Exec(ctx, `UPDATE navlistener_schema SET version = $1`, schemaVersion); err != nil {
			t.Fatalf("restore schema marker: %v", err)
		}
	}()
	_, err = New(ctx, cfg, integrationLog())
	if err == nil || !strings.Contains(err.Error(), "schema is version") {
		t.Fatalf("store.New against a newer schema: err = %v, want a fail-fast version error", err)
	}
	t.Logf("got expected error: %v", err)
}

// TestIntegrationUnsuppliedNotNullColumnFailsFast: a NOT NULL column without a
// default that this build does not write — a newer schema's, or an operator's
// — must fail store.New naming the table and column, not start and trip a
// not-null violation on every row.
func TestIntegrationUnsuppliedNotNullColumnFailsFast(t *testing.T) {
	dsn := isolatedDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	// The replay ledger is the plain table of the set (TimescaleDB refuses a NOT
	// NULL column without a default on a columnstore hypertable); a NOT NULL
	// column cannot be added over existing rows.
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames_seq_seen`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `ALTER TABLE nav_frames_seq_seen ADD COLUMN added_later TEXT NOT NULL`); err != nil {
		t.Fatalf("add column: %v", err)
	}
	s.Close()
	defer dropAddedLater(t, dsn)
	_, err = New(ctx, cfg, integrationLog())
	if err == nil || !strings.Contains(err.Error(), "nav_frames_seq_seen") || !strings.Contains(err.Error(), "added_later") {
		t.Fatalf("store.New with an unsupplied NOT NULL column: err = %v, want it to name nav_frames_seq_seen and added_later", err)
	}
	t.Logf("got expected error: %v", err)
}

// dropAddedLater removes the column the NOT NULL tests add, through a plain
// pool: store.New itself refuses to start while the column exists.
func dropAddedLater(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("cleanup connect: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `ALTER TABLE nav_frames_seq_seen DROP COLUMN IF EXISTS added_later`); err != nil {
		t.Fatalf("cleanup added_later: %v", err)
	}
}

// TestIntegrationSystemicConstraintFailureUnderRun: a NOT NULL column added
// while the writer runs (a rolling upgrade whose schema outran this binary)
// makes every row fail. The writer must ack nothing, leave no replay claims in
// the ledger, and degrade /healthz within two cycles instead of quarantining
// the whole forensic record with the feeder's spool released.
func TestIntegrationSystemicConstraintFailureUnderRun(t *testing.T) {
	dsn := isolatedDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond, RawRetention: "7 days", CompressAfter: "1 day"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	const obs = "obs-systemic-integration"
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames WHERE source_id = $1`, obs); err != nil {
		t.Fatal(err)
	}
	// Emptied wholesale: a NOT NULL column cannot be added over existing rows.
	if _, err := s.pool.Exec(ctx, `DELETE FROM nav_frames_seq_seen`); err != nil {
		t.Fatal(err)
	}
	acked := make(chan string, 64)
	s.SetDurableNotify(func(source, session string, seq uint64) {
		acked <- fmt.Sprintf("%s/%s/%d", source, session, seq)
	})
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	defer dropAddedLater(t, dsn)
	// The schema outruns the binary with the writer live: the ledger claim that
	// opens every atomic persist now trips a not-null violation.
	if _, err := s.pool.Exec(ctx, `ALTER TABLE nav_frames_seq_seen ADD COLUMN added_later TEXT NOT NULL`); err != nil {
		cancel()
		<-done
		t.Fatalf("add column: %v", err)
	}
	frame := func(seq uint64) *NavFrame {
		return &NavFrame{Ts: time.Now(), ReceivedAt: time.Now(), SourceID: obs, SvID: 1, MsgType: 1,
			Raw: []byte{byte(seq)}, SourceSeq: seq, HasSourceSeq: true, Session: "boot-a"}
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.Degraded() == "" && time.Now().Before(deadline) {
		for seq := uint64(1); seq <= 4; seq++ { // the same frames each cycle, as a replaying feeder would send
			s.Enqueue(frame(seq))
		}
		time.Sleep(100 * time.Millisecond)
	}
	reason := s.Degraded()
	cancel()
	<-done
	if reason == "" {
		t.Fatal("Degraded() stayed empty while every row failed a NOT NULL constraint")
	}
	select {
	case got := <-acked:
		t.Fatalf("frame %s was acked although no row could be written", got)
	default:
	}
	pool, err := pgxpool.New(ctx, dsn) // store.New would refuse the column
	if err != nil {
		t.Fatalf("verify connect: %v", err)
	}
	defer pool.Close()
	if claims := ledgerClaims(t, pool, obs); claims != 0 {
		t.Errorf("ledger holds %d claims for %s, want 0 (every transaction must have rolled back)", claims, obs)
	}
}
