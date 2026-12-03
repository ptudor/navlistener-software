package rolelimit

import (
	"reflect"
	"testing"
)

func TestShortfalls(t *testing.T) {
	const here, elsewhere = "7400000000000000001", "7400000000000000002"
	store := Pool{Name: "store", Cluster: here, Role: "collector", MaxConns: 6, Limit: 8}
	auth := Pool{Name: "authorization", Cluster: here, Role: "collector", MaxConns: 3, Limit: 8}
	with := func(p Pool, limit int) Pool { p.Limit = limit; return p }

	tests := []struct {
		name  string
		pools []Pool
		want  []Shortfall
	}{
		{
			// The case this package exists for: each pool fits the limit on its
			// own, and the two together do not.
			name:  "two pools of one role exceed its limit together",
			pools: []Pool{auth, store},
			want: []Shortfall{{Role: "collector", Limit: 8, Connections: 9,
				Pools: []string{"authorization", "store"}}},
		},
		{
			name:  "a limit equal to the pools is enough",
			pools: []Pool{with(auth, 9), with(store, 9)},
		},
		{
			name:  "no limit",
			pools: []Pool{with(auth, -1), with(store, -1)},
		},
		{
			name:  "one pool alone within the limit",
			pools: []Pool{store},
		},
		{
			name: "the same role name in another cluster has its own limit",
			pools: []Pool{store,
				{Name: "authorization", Cluster: elsewhere, Role: "collector", MaxConns: 3, Limit: 8}},
		},
		{
			name: "different roles are counted apart",
			pools: []Pool{store,
				{Name: "authorization", Cluster: here, Role: "control_reader", MaxConns: 3, Limit: 2}},
			want: []Shortfall{{Role: "control_reader", Limit: 2, Connections: 3,
				Pools: []string{"authorization"}}},
		},
		{
			name:  "a pool that was never read is ignored",
			pools: []Pool{{Name: "authorization", MaxConns: 3}, store},
		},
		{
			name:  "a limit of zero admits no connection",
			pools: []Pool{with(store, 0)},
			want: []Shortfall{{Role: "collector", Limit: 0, Connections: 6,
				Pools: []string{"store"}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Shortfalls(tt.pools); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Shortfalls = %+v, want %+v", got, tt.want)
			}
		})
	}
}
