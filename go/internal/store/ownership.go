package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ptudor/navlistener/internal/config"
)

// An Owner is the daemon's admission interlock. One direct PostgreSQL session
// owns the historian database through the final drain. Receipt keys and
// public audience cursors are shared even if two daemons name different
// realms. The two-int lock space is disjoint from the bigint event locks.
// An operator must still fence a host after a lost database connection.
type Owner struct {
	conn *pgx.Conn
	pid  int32
}

var ErrAlreadyActive = errors.New("collector already active in this historian database")

const ownerLock int32 = 0x4e4c4301

func ClaimOwner(ctx context.Context, cfg config.Store) (*Owner, error) {
	pc, err := cfg.PoolConfig()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cc := pc.ConnConfig.Copy()
	cc.RuntimeParams["application_name"] = "navlistener-owner"
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, fmt.Errorf("owner session: %w", err)
	}
	o := &Owner{conn: conn}
	var held bool
	err = conn.QueryRow(ctx, `SELECT pg_backend_pid(), pg_try_advisory_lock($1, 0)`, ownerLock).Scan(&o.pid, &held)
	if err != nil || !held {
		o.Close()
		if err != nil {
			return nil, fmt.Errorf("claim collector: %w", err)
		}
		return nil, ErrAlreadyActive
	}
	return o, nil
}

// Check verifies the original session and its actual lock. Re-acquiring a
// session lock would increment its nesting count and hide a lost lock.
func (o *Owner) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var held bool
	err := o.conn.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_locks WHERE locktype='advisory' AND granted
		AND pid=pg_backend_pid() AND pid=$1 AND mode='ExclusiveLock'
		AND classid::bigint=$2 AND objid=0
		AND objsubid=2)`, o.pid, int64(ownerLock)).Scan(&held)
	if err != nil {
		return fmt.Errorf("check collector owner: %w", err)
	}
	if !held {
		return errors.New("collector no longer owns the historian lock")
	}
	return nil
}

// Watch returns on shutdown or the first failed ownership check. Callers
// stop the producer and serving loops on failure and never reacquire in place.
func (o *Owner) Watch(ctx context.Context) error {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			// A canceled query closes the pgx connection. Keep the lock through
			// the drain even if shutdown races a bounded check.
			if err := o.Check(context.WithoutCancel(ctx)); err != nil && ctx.Err() == nil {
				return err
			}
		}
	}
}

func (o *Owner) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = o.conn.Close(ctx)
}
