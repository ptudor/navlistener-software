package main

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ptudor/navlistener/internal/authorization"
	"github.com/ptudor/navlistener/internal/rolelimit"
	"github.com/ptudor/navlistener/internal/store"
)

// roleLimitBudget bounds the startup read of the database roles' connection
// limits. It is a diagnostic, so it never delays or fails a start for longer.
const roleLimitBudget = 5 * time.Second

// roleLimited is a component holding a database pool whose role may carry a
// connection limit: the historian and the authorization provider.
type roleLimited interface {
	RoleLimit(context.Context) (rolelimit.Pool, error)
}

// roleLimitedPools lists the pools this collector opened.
func roleLimitedPools(auth *authorization.Provider, historian *store.Store) []roleLimited {
	var pools []roleLimited
	if auth != nil {
		pools = append(pools, auth)
	}
	if historian != nil {
		pools = append(pools, historianWithOwner{historian})
	}
	return pools
}

// The ownership session connects with the historian's role outside its pool.
type historianWithOwner struct{ roleLimited }

func (h historianWithOwner) RoleLimit(ctx context.Context) (rolelimit.Pool, error) {
	p, err := h.roleLimited.RoleLimit(ctx)
	p.Name += "+owner"
	p.MaxConns++
	return p, err
}

// warnOnRoleConnectionLimit logs when a database role's CONNECTION LIMIT is
// below what the collector's pools connecting as it can open. The historian
// and the authorization provider are separate pools, usually in two databases
// under one role, and the limit counts both. A limit that is too low breaks
// nothing until both pools are busy at once, so it is named here, at startup,
// instead of surfacing later as an occasional refused connection.
func warnOnRoleConnectionLimit(ctx context.Context, log *slog.Logger, components []roleLimited) {
	ctx, cancel := context.WithTimeout(ctx, roleLimitBudget)
	defer cancel()
	var pools []rolelimit.Pool
	for _, c := range components {
		p, err := c.RoleLimit(ctx)
		if err != nil {
			log.Warn("could not read the database role's connection limit", "error", err)
			continue
		}
		pools = append(pools, p)
	}
	for _, s := range rolelimit.Shortfalls(pools) {
		log.Warn("database role's connection limit is below the collector's pools; PostgreSQL will refuse connections when they are busy together",
			"role", s.Role, "connection_limit", s.Limit, "pool_connections", s.Connections,
			"pools", strings.Join(s.Pools, "+"),
			"fix", "ALTER ROLE ... CONNECTION LIMIT, with room for an operator session, or smaller pools")
	}
}
