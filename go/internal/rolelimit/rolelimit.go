// Package rolelimit checks that a PostgreSQL role may hold as many connections
// as the pools connecting as it can open.
//
// A role's CONNECTION LIMIT counts every session of that role in the cluster,
// whichever database each is in. A collector whose historian and authorization
// pools connect as one role therefore needs a limit covering both pools
// together. A limit below that is not an error until both pools are busy at
// once; then PostgreSQL refuses the next connection with "too many connections
// for role", which reaches the log as a failed write or a failed lookup with
// nothing naming the cause. Reading the limit at startup names it.
package rolelimit

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Pool is one connection pool's demand on the role it connects as.
type Pool struct {
	Name     string // which pool, for the operator
	Cluster  string // the PostgreSQL system identifier: one limit per cluster
	Role     string // the session role
	MaxConns int    // the most connections the pool opens
	Limit    int    // the role's CONNECTION LIMIT; negative when none applies
}

// Read asks the database which role pool connects as and what that role's
// connection limit is. PostgreSQL does not apply the limit to a superuser, so
// one is reported as unlimited.
func Read(ctx context.Context, name string, pool *pgxpool.Pool) (Pool, error) {
	p := Pool{Name: name, MaxConns: int(pool.Config().MaxConns)}
	var superuser bool
	err := pool.QueryRow(ctx, `
SELECT r.rolname::text, r.rolconnlimit, r.rolsuper,
       (SELECT system_identifier::text FROM pg_control_system())
  FROM pg_roles r
 WHERE r.rolname = session_user`).Scan(&p.Role, &p.Limit, &superuser, &p.Cluster)
	if err != nil {
		return Pool{}, err
	}
	if superuser {
		p.Limit = -1
	}
	return p, nil
}

// Shortfall is a role whose connection limit is below what its pools can open.
type Shortfall struct {
	Role        string
	Limit       int
	Connections int      // what the pools can open together
	Pools       []string // their names, in the order given
}

// Shortfalls adds up the pools that share a role in one cluster and returns
// each role whose limit is below the total, in the order first seen. A limit
// equal to the total is enough for the pools themselves, so it is not
// reported. A Pool with no role (a pool that was never read) is ignored.
func Shortfalls(pools []Pool) []Shortfall {
	type key struct{ cluster, role string }
	index := map[key]int{}
	var roles []Shortfall
	for _, p := range pools {
		if p.Role == "" {
			continue
		}
		k := key{p.Cluster, p.Role}
		i, seen := index[k]
		if !seen {
			i = len(roles)
			index[k] = i
			roles = append(roles, Shortfall{Role: p.Role, Limit: p.Limit})
		}
		roles[i].Connections += p.MaxConns
		roles[i].Pools = append(roles[i].Pools, p.Name)
	}
	var short []Shortfall
	for _, r := range roles {
		if r.Limit >= 0 && r.Connections > r.Limit {
			short = append(short, r)
		}
	}
	return short
}
