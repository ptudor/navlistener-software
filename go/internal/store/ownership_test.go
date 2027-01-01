package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/config"
)

func TestIntegrationCollectorOwnership(t *testing.T) {
	cfg := config.Store{DSN: testDSN(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	claim := func() *Owner {
		t.Helper()
		o, err := ClaimOwner(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(o.Close)
		if err := o.Check(ctx); err != nil {
			t.Fatal(err)
		}
		return o
	}
	assertBusy := func() {
		t.Helper()
		if o, err := ClaimOwner(ctx, cfg); !errors.Is(err, ErrAlreadyActive) {
			if o != nil {
				o.Close()
			}
			t.Fatalf("second collector acquired busy database or wrong error: %v", err)
		}
	}
	first := claim()
	assertBusy()
	stopping, stop := context.WithCancel(ctx)
	stop()
	if err := first.Watch(stopping); err != nil {
		t.Fatal(err)
	}
	assertBusy() // drain retains ownership even though the watcher has stopped
	first.Close()
	next := claim()
	if _, err := next.conn.Exec(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
		t.Fatal(err)
	}
	if err := next.Watch(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("watch failed to detect loss of the actual lock on a live backend: %v", err)
	}
	claim() // watcher must never silently reacquire it
}
