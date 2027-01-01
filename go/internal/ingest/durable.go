package ingest

import (
	"container/heap"
	"sync"
	"time"

	"github.com/ptudor/navlistener/internal/metrics"
)

// DurableTracker computes, per (observer, session), the GNF1 ACK watermark
// under the regression fix contract: the highest sequence N such that every
// sequenced frame ≤ N this collector RECEIVED has been durably resolved —
// committed by the historian (or deduped as a replay of an already-committed
// row), quarantined as unfixable, or classified never-persistable (raw
// observables or a malformed body). Before the regression fix, ACK meant
// "queued in RAM": the feeder then
// pruned its only replay copy while the historian could still fail, so a DB
// outage after ACK permanently erased raw forensic evidence with both sides
// behaving to spec.
//
// Reception gaps are NOT waited for (the regression fix half of the contract that
// survives): a sequence that never arrived is skipped past — only RECEIVED
// frames can hold the watermark back. Keyed by session so a reconnect (same
// session, replayed frames) resumes the same accounting, and a rebooted
// feeder (fresh session, regression fix) starts clean.
//
// The tracker is nil when the collector runs without a historian — live-only
// mode, where stream() acks on receipt exactly as before (documented in
// wire.go's Ack contract).
type DurableTracker struct {
	mu                                                      sync.Mutex
	m                                                       map[durableKey]*sessionDurable
	perSource                                               map[string]int // live sessions per observer
	outstanding, maxOutstanding, maxPerSession, maxSessions int
	maxPerSource                                            int
	nextPrune                                               time.Time
}

type durableKey struct{ source, session string }

type sessionDurable struct {
	highest     uint64         // highest sequence received, any class
	outstanding map[uint64]int // sequence -> index in pending min-heap
	pending     []uint64
	touched     time.Time
}

// Fully resolved sessions are reclaimed after durableResolvedIdle of silence.
// Such a session holds no outstanding state — the historian's ledger, not
// this table, is the dedup authority — and a feeder that reappears with it
// simply re-tracks what it replays, so a short idle costs nothing. It used to
// be seven days, which let a station that restarts more than
// maxDurableSessionsPerSource times in a week (every start mints a session)
// lock itself out of durable ingest until a resolved session aged out.
const durableResolvedIdle = 15 * time.Minute

// durableHoleAbandonAfter bounds how long an unresolved hole is tracked once
// its session goes silent. A live feeder that still holds the record is
// replaying it continuously (the C feeder resends from its ACK watermark and
// cycles the connection after ACK_STALL_S = 600 s; the ESP32 after 30 s), so
// an hour with no receipt or resolution on the session means the replay copy
// is gone: the feeder was power-cut and lost its RAM tail (post-regression fix it
// restarts under a NEW session) or was decommissioned. Holding such holes
// forever turned the regression fix budget into a permanent ingest outage — ~16
// unrecoverable outages at the per-session cap exhausted the global budget
// until a collector restart, and one crash-looping observer could fill the
// session table for everyone (astra-6 verification). Abandoning is bounded
// forgetting, done loudly (DurableHolesAbandonedTotal): nothing is ever
// acknowledged, and a feeder that does reappear with that session simply
// re-tracks what it replays.
const durableHoleAbandonAfter = time.Hour

const (
	maxDurableSessions    = 1024
	maxDurableOutstanding = 65536
	maxDurablePerSession  = 4096
	// maxDurableSessionsPerSource keeps one observer's session churn (a fresh
	// session per process start, regression fix) from consuming the whole table.
	maxDurableSessionsPerSource = 64
)

// Indexed min-heap: ACK lookup is O(1); receipt and arbitrary commit resolution
// are O(log per-session budget), without scanning other observers' holes.
type pendingHeap struct{ s *sessionDurable }

func (h pendingHeap) Len() int           { return len(h.s.pending) }
func (h pendingHeap) Less(i, j int) bool { return h.s.pending[i] < h.s.pending[j] }
func (h pendingHeap) Swap(i, j int) {
	h.s.pending[i], h.s.pending[j] = h.s.pending[j], h.s.pending[i]
	h.s.outstanding[h.s.pending[i]] = i
	h.s.outstanding[h.s.pending[j]] = j
}
func (h pendingHeap) Push(v any) {
	seq := v.(uint64)
	h.s.outstanding[seq] = len(h.s.pending)
	h.s.pending = append(h.s.pending, seq)
}
func (h pendingHeap) Pop() any {
	n := len(h.s.pending) - 1
	seq := h.s.pending[n]
	h.s.pending = h.s.pending[:n]
	delete(h.s.outstanding, seq)
	return seq
}

// NewDurableTracker builds an empty tracker.
func NewDurableTracker() *DurableTracker {
	return &DurableTracker{m: map[durableKey]*sessionDurable{}, perSource: map[string]int{},
		maxSessions: maxDurableSessions, maxOutstanding: maxDurableOutstanding, maxPerSession: maxDurablePerSession,
		maxPerSource: maxDurableSessionsPerSource}
}

// Received records one sequenced frame's arrival BEFORE it is handed to the
// decode stage (so a resolution can never race its own arrival). persistable
// is false for frames that will never reach the historian — raw observables
// and the acked-immediately malformed classes — which
// advance the watermark without ever holding it.
// Received returns false before admitting a frame when the tracking budget is full.
// The caller must close the stream before handoff; reconnect can replay already
// tracked holes even at capacity and thereby release budget after commit.
func (t *DurableTracker) Received(source, session string, seq uint64, persistable bool) bool {
	// GNF1 sequences start at 1 (the C feeder's ++seq); 0 is never a valid
	// assigned sequence. Since the regression fix the push boundary rejects a seq-0
	// DATA frame as a protocol error and closes the connection, so this branch is
	// defense-in-depth for any other caller: ignoring the sequence keeps it from
	// wedging the watermark at oldest-1 underflow. It does not mark anything
	// resolved — nothing was ever tracked — and no ACK can advance over it.
	if seq == 0 {
		return true
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	k := durableKey{source, session}
	reject := func(reason string) bool {
		metrics.DurableReceiptsRejectedTotal.WithLabelValues(reason).Inc()
		return false
	}
	// Any budget pressure earns one (rate-limited) sweep before refusing, so
	// resolved-idle and abandoned-hole sessions release capacity promptly.
	atCapacity := len(t.m) >= t.maxSessions || t.perSource[source] >= t.maxPerSource ||
		(persistable && t.outstanding >= t.maxOutstanding)
	if atCapacity && !now.Before(t.nextPrune) {
		// A returning session is active again, including any older holes.
		// Keep it indexed through the sweep and bind only after pruning.
		if active := t.m[k]; active != nil {
			active.touched = now
		}
		t.pruneLocked(now)
		t.nextPrune = now.Add(time.Minute)
	}
	s := t.m[k]
	if s == nil {
		if len(t.m) >= t.maxSessions {
			return reject("sessions")
		}
		// At the per-observer cap, a fully resolved session of this observer
		// is evicted for the new one — the oldest first; it holds nothing the
		// ledger does not — and the receipt is refused only when every
		// retained session still has unresolved holes.
		if t.perSource[source] >= t.maxPerSource && !t.evictResolvedLocked(source) {
			return reject("observer_sessions")
		}
		// Do not allocate a session for a frame the global budget cannot admit.
		if persistable && t.outstanding >= t.maxOutstanding {
			return reject("outstanding")
		}
		s = &sessionDurable{outstanding: map[uint64]int{}}
		t.m[k] = s
		t.perSource[source]++
	}
	if _, exists := s.outstanding[seq]; persistable && !exists {
		if len(s.pending) >= t.maxPerSession {
			return reject("session_outstanding")
		}
		if t.outstanding >= t.maxOutstanding {
			return reject("outstanding")
		}
		heap.Push(pendingHeap{s}, seq)
		t.outstanding++
	}
	s.touched = now
	if seq > s.highest {
		s.highest = seq
	}
	return true
}

// Resolved marks one sequenced frame durably resolved (the store's
// post-commit/quarantine notification). Resolving a sequence that was never
// received (or already resolved) is a harmless no-op — the store notifies per
// batch entry and a batch can span a reconnect's replayed duplicates.
func (t *DurableTracker) Resolved(source, session string, seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.m[durableKey{source, session}]
	if s == nil {
		return
	}
	s.touched = time.Now()
	if index, ok := s.outstanding[seq]; ok {
		heap.Remove(pendingHeap{s}, index)
		t.outstanding--
	}
}

// Pending counts actual unresolved records. Sequence numbers may be sparse
// and the same receipt may have been replayed on several connections.
func (t *DurableTracker) Pending() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.outstanding
}

// Watermark returns the current ACK value for the session: the highest
// received sequence when nothing is outstanding, else one below the oldest
// outstanding sequence. A replayed low sequence (reconnect) can make the
// value regress transiently; stream() only sends monotonically increasing
// acks per connection, and the feeder additionally clamps (spool_ack ignores
// regressions), so a transient dip is invisible on the wire.
func (t *DurableTracker) Watermark(source, session string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.m[durableKey{source, session}]
	if s == nil {
		return 0
	}
	if len(s.outstanding) == 0 {
		return s.highest
	}
	return s.pending[0] - 1
}

// pruneLocked reclaims resolved sessions untouched for durableResolvedIdle and
// abandons unresolved sessions untouched for durableHoleAbandonAfter (see that
// constant: bounded, loud forgetting — never an acknowledgement). A session
// still being replayed is touched on every receipt and is never reclaimed.
// Caller holds mu.
func (t *DurableTracker) pruneLocked(now time.Time) {
	for k, s := range t.m {
		idle := now.Sub(s.touched)
		switch {
		case len(s.pending) == 0 && idle > durableResolvedIdle:
		case len(s.pending) > 0 && idle > durableHoleAbandonAfter:
			metrics.DurableHolesAbandonedTotal.WithLabelValues(k.source).Add(float64(len(s.pending)))
			t.outstanding -= len(s.pending)
		default:
			continue
		}
		t.forgetLocked(k)
	}
}

// evictResolvedLocked drops source's least recently touched fully resolved
// session to make room for a new one, counting the eviction. It reports false
// when every retained session of source still has unresolved holes. Caller
// holds mu.
func (t *DurableTracker) evictResolvedLocked(source string) bool {
	var oldest durableKey
	var found bool
	var at time.Time
	for k, s := range t.m {
		if k.source != source || len(s.pending) > 0 {
			continue
		}
		if !found || s.touched.Before(at) {
			oldest, at, found = k, s.touched, true
		}
	}
	if !found {
		return false
	}
	metrics.DurableSessionsEvictedTotal.WithLabelValues(source).Inc()
	t.forgetLocked(oldest)
	return true
}

// forgetLocked removes one session and its per-observer accounting. Caller
// holds mu and has already settled any outstanding holes.
func (t *DurableTracker) forgetLocked(k durableKey) {
	delete(t.m, k)
	if t.perSource[k.source]--; t.perSource[k.source] <= 0 {
		delete(t.perSource, k.source)
	}
}
