package audience

import (
	"sync"
	"time"

	"github.com/ptudor/navlistener/internal/identity"
)

type policyEpoch struct {
	generation  uint64
	visibleAt   time.Time
	latestEvent time.Time
}

// PolicyEpochs is the in-process current-policy intersection for derived
// history and pending event publication. Its conservative startup boundary
// means this collector never serves event rows from an earlier process whose
// source policy cannot be reconstructed from the aggregate event alone.
type PolicyEpochs struct {
	mu      sync.RWMutex
	started time.Time
	epochs  map[string]policyEpoch
}

func NewPolicyEpochs(started time.Time) *PolicyEpochs {
	if started.IsZero() {
		started = time.Now()
	}
	return &PolicyEpochs{started: started.UTC(), epochs: make(map[string]policyEpoch)}
}

func (p *PolicyEpochs) Current(audience string) (generation uint64, visibleAt time.Time) {
	p.mu.RLock()
	epoch, ok := p.epochs[audience]
	started := p.started
	p.mu.RUnlock()
	if !ok {
		return 0, started
	}
	return epoch.generation, epoch.visibleAt
}

// IfCurrent synchronizes an in-memory admission with Advance. The callback
// must not perform network/database I/O or acquire another policy epoch lock.
func (p *PolicyEpochs) IfCurrent(audience string, generation uint64, admit func()) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.epochs[audience].generation != generation {
		return false
	}
	admit()
	return true
}

// AdmitEvent reserves a timestamp before handing an event to a writer. A
// commit can finish after reset, so even outstanding writes bound the new epoch.
func (p *PolicyEpochs) AdmitEvent(key string, generation uint64, at time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	epoch, ok := p.epochs[key]
	if !ok {
		epoch.visibleAt = p.started
	}
	at = at.UTC()
	if epoch.generation != generation || at.Before(epoch.visibleAt) {
		return false
	}
	if at.After(epoch.latestEvent) {
		epoch.latestEvent = at
		p.epochs[key] = epoch
	}
	return true
}

// ResetViews serializes in-memory materialization reset with detector generation
// reads and writer admission. The callback must never call policy methods or do I/O.
func (p *PolicyEpochs) ResetViews(at time.Time, reset func() []identity.Audience) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	affected := reset()
	if now := time.Now().UTC(); now.After(at) {
		at = now
	}
	return p.advanceLocked(affected, at)
}

// Advance makes every pre-transition derived event invisible and invalidates
// pending publication generations. It returns canonical keys actually changed.
func (p *PolicyEpochs) Advance(audiences []identity.Audience, at time.Time) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.advanceLocked(audiences, at)
}

func (p *PolicyEpochs) advanceLocked(audiences []identity.Audience, at time.Time) []string {
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC()
	seen := make(map[string]bool, len(audiences))
	changed := make([]string, 0, len(audiences))
	for _, selected := range audiences {
		key := selected.Key()
		if seen[key] {
			continue
		}
		seen[key] = true
		epoch, exists := p.epochs[key]
		if !exists {
			epoch.visibleAt = p.started
		}
		epoch.generation++
		if epoch.visibleAt.Before(at) {
			epoch.visibleAt = at
		}
		if !epoch.latestEvent.Before(epoch.visibleAt) {
			epoch.visibleAt = epoch.latestEvent.Add(time.Nanosecond)
		}
		epoch.latestEvent = time.Time{}
		p.epochs[key] = epoch
		changed = append(changed, key)
	}
	return changed
}
