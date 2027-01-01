package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ptudor/navlistener/internal/rolelimit"
)

type fakeRoleLimited struct {
	pool rolelimit.Pool
	err  error
}

func (f fakeRoleLimited) RoleLimit(context.Context) (rolelimit.Pool, error) { return f.pool, f.err }

// roleLimitWarnings runs the startup check over components and returns its log
// records.
func roleLimitWarnings(t *testing.T, components ...roleLimited) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	warnOnRoleConnectionLimit(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)), components)
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestWarnOnRoleConnectionLimit(t *testing.T) {
	pool := func(name string, maxConns, limit int) fakeRoleLimited {
		return fakeRoleLimited{pool: rolelimit.Pool{Name: name, Cluster: "1", Role: "collector", MaxConns: maxConns, Limit: limit}}
	}

	// A limit of eight under a six-connection historian pool and a
	// three-connection authorization pool: each fits, together they do not.
	recs := roleLimitWarnings(t, pool("authorization", 3, 8), pool("store", 6, 8))
	if len(recs) != 1 {
		t.Fatalf("logged %d records, want one warning: %v", len(recs), recs)
	}
	got := recs[0]
	if got["level"] != "WARN" || got["role"] != "collector" || got["connection_limit"] != float64(8) ||
		got["pool_connections"] != float64(9) || got["pools"] != "authorization+store" {
		t.Fatalf("warning = %v, want role collector, limit 8, 9 pool connections, both pools named", got)
	}

	// A limit that covers both pools is silent.
	if recs := roleLimitWarnings(t, pool("authorization", 3, 12), pool("store", 6, 12)); len(recs) != 0 {
		t.Fatalf("a sufficient limit logged %v", recs)
	}

	// No database at all is silent.
	if recs := roleLimitWarnings(t); len(recs) != 0 {
		t.Fatalf("no pools logged %v", recs)
	}

	// A pool whose limit could not be read is reported and the rest still
	// checked: the store alone fits its limit of eight.
	recs = roleLimitWarnings(t, fakeRoleLimited{err: errors.New("permission denied")}, pool("store", 6, 8))
	if len(recs) != 1 || recs[0]["msg"] != "could not read the database role's connection limit" {
		t.Fatalf("an unreadable limit logged %v, want one notice that it could not be read", recs)
	}
}

// A collector with no database components has nothing to check, and a nil
// component must never reach the check as a non-nil interface.
func TestRoleLimitedPoolsSkipsAbsentComponents(t *testing.T) {
	if pools := roleLimitedPools(nil, nil); len(pools) != 0 {
		t.Fatalf("roleLimitedPools(nil, nil) = %v, want none", pools)
	}
}

func TestRoleLimitIncludesOwner(t *testing.T) {
	p := fakeRoleLimited{pool: rolelimit.Pool{Name: "store", Cluster: "1", Role: "collector", MaxConns: 6, Limit: 6}}
	recs := roleLimitWarnings(t, historianWithOwner{p})
	if len(recs) != 1 || recs[0]["pool_connections"] != float64(7) || recs[0]["pools"] != "store+owner" {
		t.Fatalf("ownership session missing from role budget: %v", recs)
	}
}
