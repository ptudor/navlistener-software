package rolelimit

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// asRole returns dsn with its user replaced, in either DSN form.
func asRole(t *testing.T, dsn, role string) string {
	t.Helper()
	if !strings.Contains(dsn, "://") {
		return dsn + " user=" + role
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.User(role)
	return u.String()
}

// Read against a live server: a role created with a CONNECTION LIMIT reports
// that limit, the pool reports its own size, and two pools of that role that
// fit the limit singly but not together are a shortfall.
func TestIntegrationReadRoleLimit(t *testing.T) {
	dsn := os.Getenv("NAVLISTENER_TEST_DSN")
	if dsn == "" {
		t.Skip("NAVLISTENER_TEST_DSN not set; skipping live-PostgreSQL integration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first so it runs last, after the role is dropped below.
	t.Cleanup(admin.Close)

	const role = "navlistener_rolelimit_test"
	// Roles are cluster-wide: tolerate a role another suite on the same
	// cluster created first, and set the limit either way.
	if _, err := admin.Exec(ctx, `DO $$ BEGIN
	BEGIN
	CREATE ROLE `+role+` LOGIN;
	EXCEPTION WHEN duplicate_object THEN NULL;
	END; END $$;
	ALTER ROLE `+role+` CONNECTION LIMIT 4`); err != nil {
		t.Fatalf("create the limited role: %v", err)
	}

	open := func(maxConns int32) *pgxpool.Pool {
		t.Helper()
		cfg, err := pgxpool.ParseConfig(asRole(t, dsn, role))
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = maxConns
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return pool
	}
	first, second := open(3), open(2)
	t.Cleanup(func() {
		first.Close()
		second.Close()
		if _, err := admin.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
			t.Logf("drop the limited role: %v", err)
		}
	})

	a, err := Read(ctx, "store", first)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	b, err := Read(ctx, "authorization", second)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if a.Role != role || a.Limit != 4 || a.MaxConns != 3 || a.Cluster == "" {
		t.Fatalf("first pool read as %+v, want role %s, limit 4, 3 connections and a cluster identifier", a, role)
	}
	if b.MaxConns != 2 || b.Cluster != a.Cluster {
		t.Fatalf("second pool read as %+v, want 2 connections in cluster %s", b, a.Cluster)
	}
	short := Shortfalls([]Pool{a, b})
	if len(short) != 1 || short[0].Limit != 4 || short[0].Connections != 5 {
		t.Fatalf("Shortfalls = %+v, want one role with limit 4 and 5 pool connections", short)
	}

	// The administrative role the suite connects as: when it is a superuser the
	// limit does not apply to it, whatever the catalog holds.
	own, err := Read(ctx, "admin", admin)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	var superuser bool
	if err := admin.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = session_user`).Scan(&superuser); err != nil {
		t.Fatal(err)
	}
	if superuser && own.Limit >= 0 {
		t.Fatalf("a superuser read as limited: %+v", own)
	}
}
