package config

import (
	"bytes"
	"github.com/pelletier/go-toml/v2"
	"github.com/ptudor/navlistener/internal/identity"
	"testing"
	"time"
)

func TestIsolatedAttentionLease(t *testing.T) {
	var cfg Config
	if err := toml.Unmarshal([]byte(`[[attention]]
observer="station-a"
organization="owner-a"
signature=305419896
period_ms=12000
mode="three_seconds"
reason="reviewed recurring pattern"
until=2030-01-01T00:00:00Z`), &cfg); err != nil {
		t.Fatal(err)
	}
	rules := cfg.Attention
	if len(rules) != 1 || rules.validate() != nil {
		t.Fatal(rules)
	}
	c := identity.ObserverContext{ObserverID: "station-a", OrganizationID: "owner-a"}
	end := rules[0].Until
	if b := rules.Lease(c, end.Add(-time.Minute)); !bytes.Equal(b, []byte{1, 60, 1, 0x12, 0x34, 0x56, 0x78, 0x2e, 0xe0, 1}) {
		t.Fatal(b)
	}
	if b := rules.Lease(c, end); !bytes.Equal(b, []byte{1, 60, 0}) {
		t.Fatal(b)
	}
	c.OrganizationID = "owner-b"
	if len(rules.Lease(c, end.Add(-time.Minute))) != 0 {
		t.Fatal("rule crossed owners")
	}
	if append(rules, rules...).validate() == nil {
		t.Fatal("overlap")
	}
	rules[0].Mode = "silent"
	if rules.validate() == nil {
		t.Fatal("unknown mode")
	}
}
