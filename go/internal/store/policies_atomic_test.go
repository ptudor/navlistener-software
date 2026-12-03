package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ptudor/navlistener/internal/config"
)

// policySet is the installed compression/retention configuration for the raw
// hypertables, as the extension's own job metadata reports it. This is the state
// regression fix is about: a partial set here means a hypertable is running with
// no retention or no compression.
func policySet(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(ctx,
		`SELECT hypertable_name, proc_name, config::text
		   FROM timescaledb_information.jobs
		  WHERE hypertable_name IN ('nav_frames', 'gnss_snapshots', 'gnss_events', 'observer_samples', 'rf_samples')`)
	if err != nil {
		t.Fatalf("read policy jobs: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var table, proc, cfg string
		if err := rows.Scan(&table, &proc, &cfg); err != nil {
			t.Fatalf("scan job: %v", err)
		}
		out = append(out, fmt.Sprintf("%s/%s/%s", table, proc, cfg))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("job rows: %v", err)
	}
	sort.Strings(out)
	return out
}

// TestIntegrationPolicyReplacementIsAtomic proves regression fix against a live
// database. applyPolicies replaces the policies as remove-then-add pairs; run as
// independent autocommit statements, any failure or cancellation between a remove
// and its add left that hypertable with no compression or no retention while
// startup merely returned an error. Every failure point must now leave the
// previous policy set completely intact.
func TestIntegrationPolicyReplacementIsAtomic(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()

	// Install a known-good baseline through the normal path.
	baseCfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond,
		RawRetention: "21 days", CompressAfter: "2 days"}
	s, err := New(ctx, baseCfg, integrationLog())
	if err != nil {
		t.Fatalf("baseline store.New: %v", err)
	}
	pool := s.pool
	defer pool.Close()

	baseline := policySet(t, ctx, pool)
	if len(baseline) == 0 {
		t.Fatal("baseline installed no policies; the fixture is not exercising anything")
	}

	// Each of these statements is one of applyPolicies' remove/add boundaries
	// for the changed configuration below: the policies whose interval comes
	// from the configuration. The fixed-interval policies already match and are
	// left alone, so no statement is issued for them. Cancelling at each in turn
	// covers "after every remove/add boundary".
	boundaries := []string{
		"remove_compression_policy('nav_frames'",
		"add_compression_policy('nav_frames'",
		"remove_retention_policy('nav_frames'",
		"add_retention_policy('nav_frames'",
		"remove_compression_policy('observer_samples'",
		"add_compression_policy('observer_samples'",
		"remove_retention_policy('observer_samples'",
		"add_retention_policy('observer_samples'",
		"remove_compression_policy('rf_samples'",
		"add_compression_policy('rf_samples'",
		"remove_retention_policy('rf_samples'",
		"add_retention_policy('rf_samples'",
	}
	// A different interval, so a partial application would be visibly different
	// from the baseline rather than coincidentally identical.
	changed := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond,
		RawRetention: "13 days", CompressAfter: "3 hours"}

	for i, boundary := range boundaries {
		t.Run(fmt.Sprintf("fail_after_%d_%s", i, strings.SplitN(boundary, "(", 2)[0]), func(t *testing.T) {
			failCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			// Cancel the moment this boundary's statement has been issued, which
			// aborts the transaction partway through the replacement sequence.
			hook := func(sql string) {
				if strings.Contains(sql, boundary) {
					cancel()
				}
			}
			err := applyPoliciesWithHook(failCtx, pool, integrationLog(), changed, hook)
			if err == nil {
				t.Fatal("cancelled policy application reported success")
			}
			if got := policySet(t, ctx, pool); !equalSets(got, baseline) {
				t.Fatalf("policy set changed after a failure at %q:\n got: %v\nwant: %v",
					boundary, got, baseline)
			}
		})
	}

	// A successful application replaces every policy whose interval changed, and
	// repeating it is a no-op — restart idempotency.
	if err := applyPolicies(ctx, pool, integrationLog(), changed); err != nil {
		t.Fatalf("applyPolicies: %v", err)
	}
	applied := policySet(t, ctx, pool)
	if equalSets(applied, baseline) {
		t.Fatal("successful application left the baseline policies in place")
	}
	if !containsPolicy(applied, "nav_frames", "13 days") {
		t.Fatalf("nav_frames retention was not replaced: %v", applied)
	}
	if err := applyPolicies(ctx, pool, integrationLog(), changed); err != nil {
		t.Fatalf("second applyPolicies (restart idempotency): %v", err)
	}
	if again := policySet(t, ctx, pool); !equalSets(again, applied) {
		t.Fatalf("re-applying the same config changed the policy set:\n got: %v\nwant: %v", again, applied)
	}

	// regression fix still holds: events are compression-only, never retention.
	for _, p := range applied {
		if strings.HasPrefix(p, "gnss_events/policy_retention") {
			t.Fatalf("a retention policy was installed on gnss_events: %v", applied)
		}
	}

	// Restore the baseline so a shared test database is left as it was found.
	if err := applyPolicies(ctx, pool, integrationLog(), baseCfg); err != nil {
		t.Fatalf("restore baseline: %v", err)
	}
}

func equalSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsPolicy(set []string, table, want string) bool {
	for _, p := range set {
		if strings.HasPrefix(p, table+"/") && strings.Contains(p, want) {
			return true
		}
	}
	return false
}

// The policy replacement must fit comfortably inside its own reserved budget.
// regression fix split the single 10 s startup context in two precisely because a
// slow ping/extension-check/schema-migration could otherwise leave this step with
// almost nothing; the reservation is only meaningful if the work it protects
// genuinely fits.
func TestIntegrationPolicyBudgetIsSufficient(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond,
		RawRetention: "21 days", CompressAfter: "2 days"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.pool.Close()

	if schemaSetupBudget <= 0 || policySetupBudget <= 0 {
		t.Fatal("both startup budgets must be positive")
	}
	// Run under exactly the reserved budget, as Store.New does, and measure.
	budgeted, cancel := context.WithTimeout(ctx, policySetupBudget)
	defer cancel()
	start := time.Now()
	if err := applyPolicies(budgeted, s.pool, integrationLog(), cfg); err != nil {
		t.Fatalf("applyPolicies did not complete within its documented %v budget: %v", policySetupBudget, err)
	}
	if took := time.Since(start); took > policySetupBudget/3 {
		t.Errorf("policy replacement took %v of its %v budget; the reservation is too tight to absorb "+
			"a loaded database", took, policySetupBudget)
	}
}

// policyJobs maps "hypertable/procedure" to the job ids installed for it, for
// every hypertable the historian sets a policy on. It reads this connection's
// own schema only: another suite's scratch schema on the same database holds
// hypertables of the same names.
func policyJobs(t *testing.T, ctx context.Context, pool *pgxpool.Pool) map[string][]int {
	t.Helper()
	rows, err := pool.Query(ctx,
		`SELECT hypertable_name::text, proc_name::text, job_id
		   FROM timescaledb_information.jobs
		  WHERE hypertable_schema = current_schema()
		    AND hypertable_name IN ('nav_frames', 'gnss_snapshots', 'gnss_events',
		        'event_evidence_samples', 'observer_samples', 'rf_samples')
		  ORDER BY job_id`)
	if err != nil {
		t.Fatalf("read policy jobs: %v", err)
	}
	defer rows.Close()
	out := map[string][]int{}
	for rows.Next() {
		var table, proc string
		var id int
		if err := rows.Scan(&table, &proc, &id); err != nil {
			t.Fatalf("scan job: %v", err)
		}
		out[table+"/"+proc] = append(out[table+"/"+proc], id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("job rows: %v", err)
	}
	return out
}

// changedJobs lists the policies whose job ids differ between two readings.
func changedJobs(before, after map[string][]int) []string {
	var out []string
	for key, ids := range after {
		if fmt.Sprint(before[key]) != fmt.Sprint(ids) {
			out = append(out, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// A restart with an unchanged configuration must leave every policy's job in
// place. Replacing them all on each start gave every job a new id, discarded
// its run history, and made all ten due at the same instant, which asked the
// extension for more background workers than a small deployment configures.
// Only a policy that is missing, unscheduled or differently configured is
// replaced, and then only that one.
func TestIntegrationUnchangedPoliciesKeepTheirJobs(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	cfg := config.Store{DSN: dsn, BatchSize: 100, BatchEvery: 50 * time.Millisecond,
		RawRetention: "21 days", CompressAfter: "2 days"}
	s, err := New(ctx, cfg, integrationLog())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	pool := s.pool
	defer pool.Close()

	// apply runs one application and returns the statements it issued.
	apply := func(c config.Store) []string {
		t.Helper()
		var issued []string
		if err := applyPoliciesWithHook(ctx, pool, integrationLog(), c, func(sql string) {
			issued = append(issued, sql)
		}); err != nil {
			t.Fatalf("applyPolicies: %v", err)
		}
		return issued
	}

	installed := policyJobs(t, ctx, pool)
	if len(installed) != len(historianPolicies("", "")) {
		t.Fatalf("installed %d policies, want %d: %v", len(installed), len(historianPolicies("", "")), installed)
	}
	for key, ids := range installed {
		if len(ids) != 1 {
			t.Fatalf("%s has %d jobs, want one", key, len(ids))
		}
	}

	// Unchanged configuration: no statement, no job replaced.
	if issued := apply(cfg); len(issued) != 0 {
		t.Fatalf("an unchanged configuration issued %d statements: %v", len(issued), issued)
	}
	if changed := changedJobs(installed, policyJobs(t, ctx, pool)); len(changed) != 0 {
		t.Fatalf("an unchanged configuration replaced %v", changed)
	}

	// The same interval spelled in weeks is still the same policy: PostgreSQL
	// prints both as "21 days", which is what the extension stored.
	respelled := cfg
	respelled.RawRetention = "3 weeks"
	if issued := apply(respelled); len(issued) != 0 {
		t.Fatalf("the same retention spelled in weeks issued %d statements: %v", len(issued), issued)
	}

	// A policy an operator unscheduled is restored, and only that one.
	if _, err := pool.Exec(ctx, `SELECT alter_job($1, scheduled => false)`,
		installed["nav_frames/policy_retention"][0]); err != nil {
		t.Fatalf("unschedule: %v", err)
	}
	if issued := apply(cfg); len(issued) != 2 {
		t.Fatalf("restoring one unscheduled policy issued %d statements, want its remove and add: %v", len(issued), issued)
	}
	after := policyJobs(t, ctx, pool)
	if changed := changedJobs(installed, after); fmt.Sprint(changed) != "[nav_frames/policy_retention]" {
		t.Fatalf("restoring one unscheduled policy replaced %v", changed)
	}
	var scheduled bool
	if err := pool.QueryRow(ctx, `SELECT scheduled FROM timescaledb_information.jobs WHERE job_id = $1`,
		after["nav_frames/policy_retention"][0]).Scan(&scheduled); err != nil || !scheduled {
		t.Fatalf("the restored retention policy is not scheduled (scheduled=%v, err=%v)", scheduled, err)
	}
	installed = after

	// A policy that was removed is installed again, and only that one.
	if _, err := pool.Exec(ctx, `SELECT remove_compression_policy('rf_samples')`); err != nil {
		t.Fatalf("remove: %v", err)
	}
	apply(cfg)
	after = policyJobs(t, ctx, pool)
	if changed := changedJobs(installed, after); fmt.Sprint(changed) != "[rf_samples/policy_compression]" {
		t.Fatalf("installing one missing policy replaced %v", changed)
	}
	if len(after["rf_samples/policy_compression"]) != 1 {
		t.Fatalf("the removed compression policy was not installed again: %v", after)
	}
	installed = after

	// A changed interval replaces the policies that use it and no other.
	sooner := cfg
	sooner.CompressAfter = "5 hours"
	if issued := apply(sooner); len(issued) != 6 {
		t.Fatalf("a changed compress_after issued %d statements, want three removes and three adds: %v", len(issued), issued)
	}
	after = policyJobs(t, ctx, pool)
	want := "[nav_frames/policy_compression observer_samples/policy_compression rf_samples/policy_compression]"
	if changed := changedJobs(installed, after); fmt.Sprint(changed) != want {
		t.Fatalf("a changed compress_after replaced %v, want %s", changed, want)
	}
	if !containsPolicy(policySet(t, ctx, pool), "nav_frames", "05:00:00") {
		t.Fatalf("nav_frames compression was not moved to the new interval: %v", policySet(t, ctx, pool))
	}

	// Leave a shared test database as the next test expects to find it.
	apply(cfg)
}
