package config

import (
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"github.com/ptudor/navlistener/internal/identity"
)

// AttentionRules are opt-in presentation settings for one observer and owner.
// Neither the raw receiver events nor the collector alerts consult these rules.
type AttentionRules []struct {
	Organization string    `toml:"organization"`
	Observer     string    `toml:"observer"`
	Signature    uint32    `toml:"signature"`
	PeriodMS     int       `toml:"period_ms"`
	Mode         string    `toml:"mode"`
	Reason       string    `toml:"reason"`
	Until        time.Time `toml:"until"`
}

var lampModes = map[string]byte{"three_seconds": 1, "one_second": 2, "record_only": 3}

func (rules AttentionRules) validate() error {
	for i, r := range rules {
		if !identity.ValidScopeID(r.Organization) || r.Organization == identity.UnassignedOrganization || !ValidObserverID(r.Observer) || r.Signature == 0 || r.PeriodMS < 4000 || r.PeriodMS > 20000 || lampModes[r.Mode] == 0 || strings.TrimSpace(r.Reason) == "" || r.Until.IsZero() {
			return fmt.Errorf("attention rule %d requires a station, organization, signature, period (4000..20000 ms), mode, reason and expiry", i+1)
		}
		count := 1
		for _, prev := range rules[:i] {
			if r.Observer == prev.Observer && r.Organization == prev.Organization {
				count++
				if prev.Signature == r.Signature && prev.PeriodMS <= r.PeriodMS+1000 && prev.PeriodMS >= r.PeriodMS-1000 {
					return fmt.Errorf("attention rule %d overlaps a previous rule", i+1)
				}
			}
		}
		if count > 8 {
			return fmt.Errorf("at most eight attention rules per station")
		}
	}
	return nil
}

func (rules AttentionRules) Lease(c identity.ObserverContext, now time.Time) []byte {
	var b []byte
	for _, r := range rules {
		if r.Observer != c.ObserverID || r.Organization != c.OrganizationID {
			continue
		}
		if b == nil {
			b = []byte{1, 60, 0}
		}
		remaining := r.Until.Sub(now) / time.Second
		if remaining < 1 {
			continue
		}
		if remaining < time.Duration(b[1]) {
			b[1] = byte(remaining)
		}
		b[2]++
		b = binary.BigEndian.AppendUint32(b, r.Signature)
		b = binary.BigEndian.AppendUint16(b, uint16(r.PeriodMS))
		b = append(b, lampModes[r.Mode])
	}
	return b
}
