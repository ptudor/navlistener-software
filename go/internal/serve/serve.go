// Package serve is the SERVE stage: the native, versioned read API
// (docs/OUTPUT.md). It publishes the live per-SV state as the /gnss/api/v2/*
// feeds, each wrapped in the standard response envelope, from an in-RAM snapshot
// refreshed on a slow cadence (satellites move slowly; §5). It binds loopback and
// is physically separate from the ingest write path and the metrics listener — a
// TLS-terminating reverse proxy fronts it as intsat.space.
package serve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ptudor/navlistener/internal/audience"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/integrity"
	"github.com/ptudor/navlistener/internal/metrics"
	"github.com/ptudor/navlistener/internal/orbitref"
	"github.com/ptudor/navlistener/internal/state"
	"github.com/ptudor/navlistener/internal/store"
)

// EventStore is the read side of the integrity-event historian the query API serves
// (docs/OUTPUT.md §2.1/§3). The TimescaleDB store satisfies it; it is nil when the
// historian is disabled, in which case the events query endpoints report unavailable.
type EventStore interface {
	QueryEvents(ctx context.Context, q store.EventQuery) ([]store.StoredEvent, int, error)
	SummarizeEventsForAudience(ctx context.Context, audience string, since, until time.Time) (store.EventSummary, error)
}

type ReadAuthorizer interface {
	AuthorizeRead(context.Context, string) (identity.ReadPrincipal, bool)
}

type ViewResolver interface {
	Resolve(identity.Audience) (*state.Store, []config.Source, bool)
}

type viewLister interface {
	Audiences() []identity.Audience
}

type requestView struct {
	audience  identity.Audience
	store     *state.Store
	sources   []config.Source
	principal identity.ReadPrincipal
	token     string
}

// schemaVersion is the OUTPUT contract version carried in every feed's data object.
const schemaVersion = "2.0"

// historySlotCount is how many authenticated history/evidence reads may run at
// once (each holds a historian pool connection for up to its deadline);
// historyPerPrincipal is one principal's share of them, so a tenant at its
// share is refused while another tenant can still be admitted. The global
// count stays the outer bound; per-client fairness beyond the principal is the
// fronting proxy's job (docs/OUTPUT.md §5).
const (
	historySlotCount    = 8
	historyPerPrincipal = historySlotCount / 2
)

// fastFeeds and slowFeeds are the historian's fixed snapshot feed set (§4);
// coverage is cached too but is never part of that set (docs/MONITORING-MAP.md).
var fastFeeds = []string{"svs", "global", "observers", "sbas", "has", "l1s"}
var slowFeeds = []string{"almanac", "almanac-records"}

func snapshotFeedNames() []string {
	out := make([]string, 0, len(fastFeeds)+len(slowFeeds))
	out = append(out, fastFeeds...)
	return append(out, slowFeeds...)
}

// coverageTTL bounds how stale a served coverage body may be. Coverage is not
// warmed by the refresh tickers: it is rendered on demand, single-flight, and
// reused until this age so a stream of requests costs one shard walk and one
// reference-catalogue propagation per TTL instead of one per request. A client
// that polls every 30 s can therefore hold a body up to a minute old, so it
// judges witness times against the envelope's own time, never its clock, and
// treats a body older than 90 s as stale (docs/MONITORING-MAP.md).
const coverageTTL = 30 * time.Second

// cacheKey identifies one warmed envelope: a feed rendered for one audience.
// Only the fixed/default audience and the public audience (whose bodies are
// shared-safe by construction) are ever admitted; principal-bearing private
// requests are rendered per request and never enter the cache.
type cacheKey struct {
	audience string
	feed     string
}

// cacheEntry is one admitted render with the facts it was rendered under. A
// request serves it only while the audience's policy generation and the view's
// state generation still match, and, for entries with a serve-time TTL, while
// it is younger than that TTL.
type cacheEntry struct {
	etag       string
	body       []byte
	epoch      uint64
	state      uint64
	renderedAt time.Time
}

// Server is the v2 read API. It caches each feed's marshalled envelope and swaps it
// under an RWMutex on refresh, so a request never blocks on state-lock contention or
// JSON encoding — it copies a ready []byte.
type Server struct {
	mapReference      *orbitref.Catalogue
	updates           http.Handler
	receptionControls http.Handler
	http              *http.Server
	store             *state.Store
	events            EventStore
	observerHistory   ObserverHistoryStore
	eventEvidence     EventEvidenceStore
	historyCollector  string
	// historySlots bounds the authenticated history and evidence reads
	// globally; historyInUse partitions them per principal (see
	// acquireHistorySlot) so one tenant's slow evidence queries cannot hold
	// every slot against every other tenant.
	historySlots chan struct{}
	historyMu    sync.Mutex
	historyInUse map[string]int
	// querySlots bounds the concurrency of the three historian-backed event
	// endpoints the public audience reaches without a credential (events,
	// summary, conditions), the same way historySlots bounds the authenticated
	// history and evidence reads: each request holds a pool connection for up
	// to eventsQueryTimeout, and without a bound a modest flood held every
	// connection the historian's writer needs.
	querySlots chan struct{}
	sources    []config.Source
	log        *slog.Logger
	now        func() time.Time
	audience   identity.Audience

	fast time.Duration
	slow time.Duration

	broker   *Broker
	brokerMu sync.Mutex
	brokers  map[string]*Broker

	readAuth         ReadAuthorizer
	resolver         ViewResolver
	reauthorizeEvery time.Duration
	policyEpochs     *audience.PolicyEpochs
	// unauthenticatedPrivate is the explicit embedding opt-in that lets a
	// non-public default audience be served with no ReadAuthorizer installed.
	// Without it (and without EnableAudienceSelection) a private default
	// audience answers 503: the operator view carries every station's board
	// telemetry, integrity assessments and operator events, and must never be
	// reachable credential-free by omission. See ServeUnauthenticated.
	unauthenticatedPrivate bool

	mu    sync.RWMutex
	cache map[cacheKey]cacheEntry
	// rendering holds one mutex per cache key so concurrent misses on a key
	// (a cold or just-invalidated feed under a request burst) wait for one
	// render instead of each walking the shards and marshalling the feed.
	renderMu             sync.Mutex
	rendering            map[cacheKey]*sync.Mutex
	beforeCacheAdmission func()                                        // deterministic render/admission race seam
	onBuildFeed          func(feed string, selected identity.Audience) // render-count seam for cache tests
	deliveryMu           sync.Mutex
	deliveries           map[*responseDelivery]struct{}
}

// New builds the v2 API server bound to addr. sources supplies the configured
// dial observers; state-derived RF/capability reports add authenticated push
// stations as they are seen, so the observer feed is the union of configured
// dial sources and active push identities. fast/slow are the refresh cadences
// (§5); zero uses the defaults (30 s / 90 s).
//
// New is the operator-view convenience constructor for tests and single-user
// embedding: it serves the local operator audience credential-free, which is
// the explicit ServeUnauthenticated opt-in. The daemon constructs through
// NewForAudience and installs a ReadAuthorizer instead.
func New(addr string, st *state.Store, events EventStore, sources []config.Source, fast, slow time.Duration, log *slog.Logger) *Server {
	s := NewForAudience(addr, st, events, sources, fast, slow, log,
		identity.Audience{Kind: identity.AudienceOperator, ID: identity.LocalCollectorInstance})
	s.ServeUnauthenticated()
	return s
}

// NewForAudience builds one physically separated audience view. Callers must
// pass a state store that was populated only with contributions authorized for
// this audience; Server never attempts to redact a global aggregate after the
// fact. Organization/collection audiences require a separately authenticated
// read front before they may be constructed.
func NewForAudience(addr string, st *state.Store, events EventStore, sources []config.Source, fast, slow time.Duration, log *slog.Logger, selected identity.Audience) *Server {
	if fast <= 0 {
		fast = 30 * time.Second
	}
	if slow <= 0 {
		slow = 90 * time.Second
	}
	s := &Server{
		store:        st,
		events:       events,
		sources:      sources,
		log:          log,
		now:          time.Now,
		audience:     selected,
		fast:         fast,
		slow:         slow,
		broker:       newBroker(),
		cache:        map[cacheKey]cacheEntry{},
		rendering:    map[cacheKey]*sync.Mutex{},
		brokers:      map[string]*Broker{},
		policyEpochs: audience.NewPolicyEpochs(time.Now()),
		historySlots: make(chan struct{}, historySlotCount),
		historyInUse: map[string]int{},
		querySlots:   make(chan struct{}, eventsQuerySlots),
	}
	s.broker.log = log // SSE marshal failures log through the server's real logger
	s.bindBroker(s.broker, selected)
	s.brokers[selected.Key()] = s.broker
	mux := http.NewServeMux()
	mux.HandleFunc("/gnss/api/v2/coverage", s.serveFeed("coverage"))
	mux.HandleFunc("/gnss/api/v2/svs", s.serveFeed("svs"))
	mux.HandleFunc("/gnss/api/v2/global", s.serveFeed("global"))
	mux.HandleFunc("/gnss/api/v2/observers", s.serveFeed("observers"))
	mux.HandleFunc("/gnss/api/v2/observer-samples", s.serveObserverSamples)
	mux.HandleFunc("/gnss/api/v2/event-evidence", s.serveEventEvidence)
	mux.HandleFunc("/gnss/api/v2/almanac", s.serveFeed("almanac"))
	mux.HandleFunc("/gnss/api/v2/almanac-records", s.serveFeed("almanac-records"))
	mux.HandleFunc("/gnss/api/v2/almanac/gps.yuma", s.serveGPSYUMA)
	mux.HandleFunc("/gnss/api/v2/sbas", s.serveFeed("sbas"))
	mux.HandleFunc("/gnss/api/v2/has", s.serveFeed("has"))
	mux.HandleFunc("/gnss/api/v2/l1s", s.serveFeed("l1s"))
	mux.HandleFunc("/gnss/api/v2/audiences", s.serveAudiences)
	mux.HandleFunc("/gnss/api/v2/station-snapshot", func(w http.ResponseWriter, r *http.Request) {
		if s.receptionControls == nil {
			http.Error(w, "station controls are not configured", http.StatusServiceUnavailable)
			return
		}
		s.receptionControls.ServeHTTP(w, r)
	})
	mux.HandleFunc("/gnss/api/v2/updates", func(w http.ResponseWriter, r *http.Request) {
		if s.updates == nil {
			http.Error(w, "update controls are not configured", http.StatusServiceUnavailable)
			return
		}
		s.updates.ServeHTTP(w, r)
	})
	mux.HandleFunc("/gnss/api/events/summary", s.serveEventsSummary)
	mux.HandleFunc("/gnss/api/events/conditions", s.serveCurrentConditions)
	mux.HandleFunc("/gnss/api/events", s.serveEventsQuery)
	mux.HandleFunc("/gnss/events", s.serveEventStream)
	s.http = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ConnContext:       connectionContext,
		ReadHeaderTimeout: 5 * time.Second,
		// bounds an idle keep-alive connection between requests. Does not affect
		// an active SSE stream (net/http only counts a connection idle while no handler
		// is running on it) -- WriteTimeout stays unset, SSE's per-write deadline is regression fix.
		IdleTimeout: 120 * time.Second,
	}
	// Shutdown() doesn't cancel in-flight SSE request contexts, so signal the broker
	// to release its handlers when a graceful shutdown begins.
	s.http.RegisterOnShutdown(s.closeBrokers)
	return s
}

// SetAdmissionGate runs per request, including on reused connections. A
// pre-drain leaves existing SSE handlers and their rechecks untouched.
// Install it once, before Start.
func (s *Server) SetAdmissionGate(accepting func() bool) {
	next := s.http.Handler
	s.http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !accepting() {
			boundRequestBodyRead(w)
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusServiceUnavailable, "collector unavailable")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SetPolicyEpochs shares the collector's current-policy boundary with history,
// pending-event, and SSE invalidation. It must be called before serving.
func (s *Server) SetPolicyEpochs(epochs *audience.PolicyEpochs) {
	if epochs != nil {
		s.policyEpochs = epochs
	}
}

// ServeUnauthenticated opts a non-public default audience into credential-free
// serving on a listener with no ReadAuthorizer. It is the embedding/test
// escape hatch, not a deployment mode: the daemon never calls it, and a
// private default audience without it (and without EnableAudienceSelection)
// answers 503 "private audience requires read authorization" on every feed,
// events query and stream, while an explicit X-GNSS-Audience: public selection
// is still served. Public default audiences are unaffected either way. Call it
// before Listen/Start.
func (s *Server) ServeUnauthenticated() { s.unauthenticatedPrivate = true }

// EnableAudienceSelection installs authenticated organization/collection view
// selection. It must be called before Listen/Start. Public remains credential-
// free; every private request is authorized server-side on its canonical key.
func (s *Server) EnableAudienceSelection(auth ReadAuthorizer, resolver ViewResolver, reauthorizeEvery time.Duration) {
	s.readAuth = auth
	s.resolver = resolver
	if reauthorizeEvery <= 0 {
		reauthorizeEvery = 10 * time.Second
	}
	s.reauthorizeEvery = reauthorizeEvery
}

// Listen binds the v2 API listener synchronously : call this at startup, before
// the daemon logs "ready", so a malformed or already-bound [serve].addr fails the process
// immediately instead of leaving it running with no API and rc.d reporting it healthy.
func (s *Server) Listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", s.http.Addr)
	if err != nil {
		return nil, fmt.Errorf("v2 serve listen %s: %w", s.http.Addr, err)
	}
	return ln, nil
}

// Start refreshes every feed once so the API is warm on the first request, then serves ln
// until it closes. Call Listen synchronously first; run Start in a goroutine.
func (s *Server) Start(ln net.Listener) error {
	s.refreshAll()
	s.log.Info("v2 serve listening", "addr", s.http.Addr)
	err := s.http.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// Run drives the refresh tickers until ctx is cancelled. The fast tick rebuilds the
// per-SV/global/observer/sbas/has/l1s feeds; the slow tick rebuilds the almanac.
// Once input is live, replace the initial empty snapshots before advertising
// readiness. Waiting for the regular slow tick can take several minutes.
func (s *Server) Run(ctx context.Context, hasInput func() bool, warmed func()) {
	warm := time.NewTicker(250 * time.Millisecond)
	defer warm.Stop()
	wake := warm.C
	fast := time.NewTicker(s.fast)
	defer fast.Stop()
	slow := time.NewTicker(s.slow)
	defer slow.Stop()
	for {
		select {
		case <-wake:
			if hasInput() && s.refreshAll() {
				warmed()
				warm.Stop()
				wake = nil
			}
		case <-fast.C:
			for _, f := range fastFeeds {
				s.refresh(f)
			}
		case <-slow.C:
			for _, f := range slowFeeds {
				s.refresh(f)
			}
		case <-ctx.Done():
			return
		}
	}
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.http.Shutdown(ctx)
}

// Close force-closes the listener and every active connection. Shutdown is the
// graceful path, but it waits for in-flight requests, and an SSE stream is
// in-flight until its client disconnects — so on this listener Shutdown alone is
// unbounded in practice. Close is what bounds it, and shutdown's phase plan uses
// it when the serve phase expires so API teardown can never spend the
// historian's persistence reservation.
func (s *Server) Close() error {
	return s.http.Close()
}

// PublishEvent fans a confirmed integrity event out to the SSE clients and records
// it in the reconnect-replay ring (docs/OUTPUT.md §3).
func (s *Server) PublishEvent(e EventMsg) {
	s.PublishEventForAudience(s.audience, e)
}

func (s *Server) PublishEventForAudience(a identity.Audience, e EventMsg) {
	if !e.GenerationSet {
		e.PolicyGeneration, _ = s.policyEpochs.Current(a.Key())
		e.GenerationSet = true
	}
	s.brokerFor(a).Publish(e)
}

// InvalidateAudiences removes warmed bodies and SSE replay/live clients after
// a source-policy transition. Private bodies are never shared-cached, but their
// brokers still need the same boundary.
func (s *Server) InvalidateAudiences(audiences []identity.Audience) {
	for _, selected := range audiences {
		s.invalidateDeliveries(selected)
		s.mu.Lock()
		for key := range s.cache {
			if key.audience == selected.Key() {
				delete(s.cache, key)
			}
		}
		s.mu.Unlock()
		s.brokerMu.Lock()
		broker := s.brokers[selected.Key()]
		s.brokerMu.Unlock()
		if broker != nil {
			broker.Reset()
		}
	}
}

func (s *Server) brokerFor(a identity.Audience) *Broker {
	key := a.Key()
	s.brokerMu.Lock()
	defer s.brokerMu.Unlock()
	if broker := s.brokers[key]; broker != nil {
		return broker
	}
	broker := newBroker()
	s.bindBroker(broker, a)
	broker.log = s.log
	s.brokers[key] = broker
	return broker
}

func (s *Server) bindBroker(b *Broker, a identity.Audience) {
	b.maxClients = func() int { return sseAudienceShare(a) }
	b.policyAdmission = func(generation uint64, admit func()) bool {
		admitted := s.policyEpochs.IfCurrent(a.Key(), generation, admit)
		if !admitted {
			// The historian-side guard logs the wide window; this is the narrow
			// guard-passed-then-generation-advanced one, otherwise invisible.
			metrics.SSEPublishRejectedTotal.Inc()
		}
		return admitted
	}
	b.policyGeneration = func() uint64 { generation, _ := s.policyEpochs.Current(a.Key()); return generation }
}

// acquireHistorySlot takes one bounded history/evidence query slot for
// principal, refusing without blocking when the principal already holds
// historyPerPrincipal slots or the global pool is exhausted. release returns
// both the principal's share and the global slot.
func (s *Server) acquireHistorySlot(principal string) (release func(), ok bool) {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	if s.historyInUse[principal] >= historyPerPrincipal {
		return nil, false
	}
	select {
	case s.historySlots <- struct{}{}:
	default:
		return nil, false
	}
	s.historyInUse[principal]++
	return func() {
		s.historyMu.Lock()
		if s.historyInUse[principal]--; s.historyInUse[principal] <= 0 {
			delete(s.historyInUse, principal)
		}
		s.historyMu.Unlock()
		<-s.historySlots
	}, true
}

func (s *Server) closeBrokers() {
	s.brokerMu.Lock()
	brokers := make([]*Broker, 0, len(s.brokers))
	for _, broker := range s.brokers {
		brokers = append(brokers, broker)
	}
	s.brokerMu.Unlock()
	for _, broker := range brokers {
		broker.Close()
	}
}

// Audience returns the immutable view key served and snapshotted by this server.
func (s *Server) Audience() identity.Audience { return s.audience }

// SnapshotFeeds returns a copy of every warmed snapshot feed's current marshalled
// envelope, keyed by feed name, for the historian's replay/backfill record
// (docs/OUTPUT.md §4). The set is the fixed fast and slow feeds; coverage is cached
// for serving but is not a historian feed. Feeds not yet built are omitted;
// the returned byte slices are copies, so the caller may retain them without racing
// the next refresh's cache swap.
func (s *Server) SnapshotFeeds() map[string][]byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	epoch, _ := s.policyEpochs.Current(s.audience.Key())
	stateGeneration := s.store.Generation()
	out := make(map[string][]byte, len(fastFeeds)+len(slowFeeds))
	for _, f := range snapshotFeedNames() {
		entry, ok := s.cache[cacheKey{audience: s.audience.Key(), feed: f}]
		if !ok || len(entry.body) == 0 || entry.epoch != epoch || entry.state != stateGeneration {
			continue
		}
		cp := make([]byte, len(entry.body))
		copy(cp, entry.body)
		out[f] = cp
	}
	return out
}

type FeedSnapshot struct {
	Audience identity.Audience
	Feed     string
	Body     []byte
}

// SnapshotAllFeeds returns every materialized audience as an independently
// rendered record. The fixed/default audience reuses the exact warmed bytes
// consumers received; private/dynamic audiences are rendered directly and are
// never inserted into the shared response cache.
func (s *Server) SnapshotAllFeeds() []FeedSnapshot {
	defaultFeeds := s.SnapshotFeeds()
	audiences := []identity.Audience{s.audience}
	if lister, ok := s.resolver.(viewLister); ok {
		audiences = lister.Audiences()
	}
	now := s.now()
	out := make([]FeedSnapshot, 0, len(audiences)*(len(fastFeeds)+len(slowFeeds)))
	for _, selected := range audiences {
		if selected == s.audience {
			for _, feed := range snapshotFeedNames() {
				if body := defaultFeeds[feed]; len(body) > 0 {
					out = append(out, FeedSnapshot{Audience: selected, Feed: feed, Body: body})
				}
			}
			continue
		}
		if s.resolver == nil {
			continue
		}
		st, sources, ok := s.resolver.Resolve(selected)
		if !ok {
			continue
		}
		for _, feed := range snapshotFeedNames() {
			body, err := s.buildFeed(feed, selected, st, sources, now)
			if err != nil {
				s.log.Error("snapshot scoped feed marshal failed", "audience", selected.Key(), "feed", feed, "error", err)
				continue
			}
			out = append(out, FeedSnapshot{Audience: selected, Feed: feed, Body: body})
		}
	}
	return out
}

// Only advertise an initial set that survived a complete refresh without
// crossing a policy reset or losing a render to a concurrent invalidation.
func (s *Server) refreshAll() bool {
	generation := s.store.Generation()
	epoch, _ := s.policyEpochs.Current(s.audience.Key())
	complete := true
	for _, feed := range snapshotFeedNames() {
		if !s.refresh(feed) {
			complete = false
		}
	}
	current, _ := s.policyEpochs.Current(s.audience.Key())
	return complete && current == epoch && s.store.Generation() == generation
}

// refresh rebuilds one of the default audience's cached envelopes: the ticker
// path, and the on-demand path for a cold default-audience feed. A marshalling
// failure is logged and leaves the previous (stale) bytes in place rather than
// serving a broken body.
func (s *Server) refresh(feed string) bool {
	key := cacheKey{audience: s.audience.Key(), feed: feed}
	unlock := s.lockRender(key)
	defer unlock()
	return s.render(key, feed, s.audience, s.store, s.sources)
}

// lockRender serializes renders of one cache key (single-flight). The caller
// re-checks the cache after acquiring: a concurrent miss that lost the race
// finds the winner's body admitted and must not render again.
func (s *Server) lockRender(key cacheKey) (unlock func()) {
	s.renderMu.Lock()
	mu := s.rendering[key]
	if mu == nil {
		mu = &sync.Mutex{}
		s.rendering[key] = mu
	}
	s.renderMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// render builds one feed for one cacheable audience and admits it under the
// policy generation and state generation it was rendered against, so a reset
// or policy transition during the render cannot admit a body that mixes
// pre-withdrawal and post-withdrawal state. The caller holds the key's render
// lock. The refresh metrics describe the ticker-warmed default-audience feeds
// only: coverage and the public-under-private-default cache are rendered on
// demand, so a quiet period would otherwise read as a stalled refresh loop.
func (s *Server) render(key cacheKey, feed string, selected identity.Audience, st *state.Store, sources []config.Source) bool {
	now := s.now()
	stateGeneration := st.Generation()
	epoch, _ := s.policyEpochs.Current(selected.Key())
	tickerWarmed := selected == s.audience && feed != "coverage"
	body, err := s.buildFeed(feed, selected, st, sources, now)
	if err != nil {
		if tickerWarmed {
			metrics.ServeFeedMarshalErrorsTotal.WithLabelValues(feed).Inc()
		}
		s.log.Error("serve feed marshal failed", "feed", feed, "audience", selected.Key(), "error", err)
		return false
	}
	entry := cacheEntry{body: body, epoch: epoch, state: stateGeneration, renderedAt: now}
	if selected.Kind == identity.AudiencePublic {
		// Compute once per admitted representation. A weak tag also works
		// through a proxy that compresses the response.
		entry.etag = fmt.Sprintf(`W/"%x"`, sha256.Sum256(body))
	}
	if s.beforeCacheAdmission != nil {
		s.beforeCacheAdmission()
	}
	admitted := false
	s.mu.Lock()
	s.policyEpochs.IfCurrent(selected.Key(), epoch, func() {
		if st.Generation() == stateGeneration {
			s.cache[key] = entry
			admitted = true
		}
	})
	s.mu.Unlock()
	if tickerWarmed && admitted {
		metrics.ServeFeedRefreshTimestamp.WithLabelValues(feed).SetToCurrentTime()
	}
	return admitted
}

// cacheTTL is the serve-time age bound of a cached entry; zero means the entry
// stays valid until the ticker replaces it or a reset/policy transition
// invalidates it. Coverage always expires (it is never ticker-warmed), and so
// does every feed of a public audience that is not this listener's default,
// which no ticker refreshes either.
func (s *Server) cacheTTL(feed string, selected identity.Audience) time.Duration {
	switch {
	case feed == "coverage":
		return coverageTTL
	case selected == s.audience:
		return 0
	case feed == "almanac" || feed == "almanac-records":
		return s.slow
	default:
		return s.fast
	}
}

// cachedEntry returns key's admitted render when it is still current for a request
// made at now under the audience's policy generation and the view's state
// generation, or a zero entry when the request must render.
func (s *Server) cachedEntry(key cacheKey, epoch, stateGeneration uint64, ttl time.Duration, now time.Time) cacheEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.cache[key]
	if !ok || len(entry.body) == 0 || entry.epoch != epoch || entry.state != stateGeneration {
		return cacheEntry{}
	}
	if ttl > 0 && now.Sub(entry.renderedAt) > ttl {
		return cacheEntry{}
	}
	return entry
}

func (s *Server) buildFeed(feed string, selected identity.Audience, st *state.Store, sources []config.Source, now time.Time) ([]byte, error) {
	if st == nil {
		return nil, fmt.Errorf("audience state is unavailable")
	}
	for range 3 {
		generation := st.Generation()
		body, err := s.buildFeedOnce(feed, selected, st, sources, now)
		if err != nil {
			return nil, err
		}
		if generation == st.Generation() {
			return body, nil
		}
	}
	return nil, fmt.Errorf("audience %s changed repeatedly while rendering %s", selected.Key(), feed)
}

func (s *Server) buildFeedOnce(feed string, selected identity.Audience, st *state.Store, sources []config.Source, now time.Time) ([]byte, error) {
	if s.onBuildFeed != nil {
		s.onBuildFeed(feed, selected)
	}
	data := map[string]any{"schema": schemaVersion, "audience": selected.Key()}
	switch feed {
	case "svs":
		data["svs"] = st.FeedSVs(now)
	case "global":
		g := st.FeedGlobal(now)
		for k, v := range g.Counts {
			data[k] = v
		}
		data["last_seen"] = g.LastSeen
		data["leap_seconds"] = g.LeapSeconds
		data["total_live_svs"] = g.TotalLiveSVs
		data["total_live_signals"] = g.TotalLiveSignals
		data["total_live_receivers"] = g.TotalLiveReceivers
	case "observers":
		data["observers"] = s.observers(now, st, sources, selected)
	case "almanac":
		data["almanac"] = st.FeedAlmanac(now)
	case "almanac-records":
		data["almanac_records"] = st.FeedAlmanacRecords(now)
	case "sbas":
		data["sbas"] = st.FeedSBAS(now)
	case "has":
		// null until a High Accuracy Service page has been received.
		data["has"] = st.FeedHAS(now)
	case "l1s":
		// null until a QZSS L1S message has been received.
		data["l1s"] = st.FeedL1S(now)
	case "coverage":
		data["reference"] = s.mapReferenceSnapshot(now)
		data["observations"] = st.MonitoringSatellites(now)
		data["fresh_seconds"] = 60
	default:
		return nil, fmt.Errorf("unknown feed %q", feed)
	}
	body, err := json.Marshal(envelope{OK: true, Time: now.UTC().Format(time.RFC3339), Data: data})
	if err != nil {
		return nil, err
	}
	return body, nil
}

// serveFeed returns the handler for one cached feed. GET/HEAD only; other methods
// get 405. A not-yet-warmed feed is built on demand.
func (s *Server) serveFeed(feed string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if methodNotAllowedGetHead(w, r) {
			return
		}
		view, ok := s.resolveRequestView(w, r)
		if !ok {
			return
		}
		delivery := s.beginDelivery(r, view)
		defer delivery.finish()
		// The fixed/default view and the public view (shared-safe by
		// construction, even when it is not this listener's default) use the
		// per-audience warmed cache. Principal-bearing private responses are
		// rendered per request so cache entries never cross principals or
		// audiences.
		cacheable := view.principal.ID == "" && (view.audience == s.audience || view.audience.Kind == identity.AudiencePublic)
		if !cacheable {
			body, err := s.buildFeed(feed, view.audience, view.store, view.sources, s.now())
			if err != nil {
				s.log.Error("serve scoped feed marshal failed", "feed", feed, "audience", view.audience.Key(), "error", err)
				writeError(w, http.StatusInternalServerError, "feed encode failed")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			s.setAudienceCacheHeaders(w, view.audience)
			delivery.write(w, body)
			return
		}
		key := cacheKey{audience: view.audience.Key(), feed: feed}
		ttl := s.cacheTTL(feed, view.audience)
		now := s.now()
		entry := s.cachedEntry(key, delivery.generation, view.store.Generation(), ttl, now)
		if entry.body == nil {
			// Single-flight: a burst of misses after a reset or on a cold/expired
			// entry waits for one render; the re-check after the lock finds it.
			unlock := s.lockRender(key)
			entry = s.cachedEntry(key, delivery.generation, view.store.Generation(), ttl, now)
			if entry.body == nil {
				s.render(key, feed, view.audience, view.store, view.sources)
				entry = s.cachedEntry(key, delivery.generation, view.store.Generation(), ttl, now)
			}
			unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		s.setAudienceCacheHeaders(w, view.audience)
		if entry.body == nil {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "feed not ready")
			return
		}
		if len(r.Header.Values("Authorization")) != 0 {
			// An explicit public selection may have arrived with a bearer.
			// Never offer that response to a shared cache.
			w.Header().Set("Cache-Control", "private, no-store")
			entry.etag = ""
		}
		delivery.writeRepresentation(w, entry.body, entry.etag, r.Header.Values("If-None-Match"))
	}
}

// envelope is the standard v2 response wrapper (docs/OUTPUT.md §0).
type envelope struct {
	OK   bool           `json:"ok"`
	Time string         `json:"time"`
	Data map[string]any `json:"data"`
}

// observer is one station record (docs/OUTPUT.md §1.3). Configured dial connectors
// and push stations discovered through live RF/capability state share this shape.
// Per-SV reception details live in the svs feed's perrecv map. RF carries the
// PNT-defense per-station RF-environment metrics when
// the receiver reports MON-RF/NAV-SAT telemetry (docs/DEFENSE-PNT.md §6). Capabilities is the
// node's demonstrated (gnssId, sigId) fingerprint — what signals it actually produces, so a
// consumer (and the integrity layer) knows what it should be reporting (docs/CONSTELLATIONS.md
// §7, docs/INTEGRITY.md §6).
type observer struct {
	ID              string                    `json:"id"`
	Vendor          string                    `json:"vendor"`
	Remark          string                    `json:"remark"`
	Disabled        bool                      `json:"disabled"`
	ReceiverModel   string                    `json:"receiver_model,omitempty"`
	CountryCode     string                    `json:"country_code,omitempty"`
	LatDeg          *float64                  `json:"lat_deg,omitempty"`
	LonDeg          *float64                  `json:"lon_deg,omitempty"`
	HeightM         *float64                  `json:"height_m,omitempty"`
	PositionSource  string                    `json:"position_source,omitempty"`
	PositionPrecDeg *float64                  `json:"position_precision_deg,omitempty"`
	SensorReporting bool                      `json:"sensor_reporting,omitempty"`
	FirmwareVersion string                    `json:"firmware_version,omitempty"`
	HardwareTrust   identity.HardwareTrust    `json:"hardware_trust,omitempty"`
	UptimeS         *uint64                   `json:"uptime_s,omitempty"`
	Sensors         *state.PublicSensorSample `json:"sensors,omitempty"`
	// LastSeen (epoch seconds) and LastSeenS (age at serving time) are the
	// station's receiver liveness: the most recent input of any kind the
	// collector has from it — the same source the station_offline detector
	// reads (state.StationLastSeen), not the RF model, which is withheld once
	// stale. A station the collector has never heard from omits both; a station
	// that went dark keeps a climbing age, so a client can show it offline.
	LastSeen  *int64 `json:"last_seen,omitempty"`
	LastSeenS *int   `json:"last_seen_s,omitempty"`
	// Satellites is how many navigation satellites the station hears now and the
	// most it heard at once in the past day, from the same navigation evidence as
	// the rest of this row. Absent for a station that has heard none in that time.
	Satellites *state.StationSatellites `json:"satellites,omitempty"`
	Board      *state.StationBoard      `json:"board,omitempty"`
	RF         *state.StationRF         `json:"rf,omitempty"`
	// Integrity is the station's assurance assessment
	// (docs/proposals/STATION-ASSURANCE.md): the fused state, every check's state
	// with its measured values and thresholds, and the configuration hash. It
	// carries offsets from a surveyed position, never coordinates. Like Board, it
	// is private: it is evaluated from the receiver's own solution and the
	// board's pulse timing, which public views exclude.
	Integrity    *integrity.Assessment     `json:"integrity,omitempty"`
	Capabilities []state.StationCapability `json:"capabilities,omitempty"`
	// Declared/Unexpected/Missing surface the tudorgps capability mismatch directly in the
	// feed (docs/INTEGRITY.md §6), so an operator sees a signal the silicon shouldn't produce
	// (unexpected) or one it should but hasn't (missing) without waiting for a detector event.
	// All omitted when the node has no declared fingerprint.
	Declared   []state.CapSignal `json:"declared_capabilities,omitempty"`
	Unexpected []state.CapSignal `json:"unexpected_capabilities,omitempty"`
	Missing    []state.CapSignal `json:"missing_capabilities,omitempty"`
}

func (s *Server) observers(now time.Time, st *state.Store, sources []config.Source, selected identity.Audience) []observer {
	rf := st.FeedStationRF(now)
	var boards map[string]state.StationBoard
	var assessments map[string]integrity.Assessment
	if selected.Kind != identity.AudiencePublic {
		boards = st.FeedStationBoards(now)
		assessments = st.FeedStationIntegrity(now)
	}
	reps := st.FeedCapabilityReports(now)
	// Receiver liveness from the detector's own read model: unfiltered, so a
	// dark station keeps its climbing age here after every other model has
	// withheld it as stale. Public views see only what navigation and RF
	// inputs establish, like the rest of this row: board reports and receiver
	// solutions are private and must neither enumerate a station publicly nor
	// refresh its public age.
	ages := st.ReceiverLastSeen(now)
	if selected.Kind != identity.AudiencePublic {
		ages = st.StationLastSeen(now)
	}
	liveness := func(o *observer) {
		if age, ok := ages[o.ID]; ok {
			epoch := now.Add(-time.Duration(age) * time.Second).Unix()
			o.LastSeenS, o.LastSeen = &age, &epoch
		}
	}
	seen := make(map[string]bool, len(sources))
	out := make([]observer, 0, len(sources))
	for _, src := range sources {
		seen[src.Name] = true
		o := observer{
			// the id is an identity, not display text, and is
			// emitted verbatim. config.finalize validated it as a canonical
			// observer id, so there is nothing to clean — and cleaning it is what
			// let two distinct stations collapse to one served id and broke the
			// round-trip to the identity used by events and station selection.
			// Vendor/Remark below are operator-supplied metadata and still are
			// sanitized.
			ID: src.Name,
			// Remark is the operator-supplied station note; the internal
			// dial address (LAN topology + the exact port of an unauthenticated
			// raw receiver TCP stream) must never reach this public feed.
			Vendor:   sanitize(src.Type),
			Remark:   sanitize(src.Remark),
			Disabled: src.Disabled,
		}
		if b, ok := boards[src.Name]; ok {
			o.Board = &b
		}
		if r, ok := rf[src.Name]; ok {
			o.RF = &r
		}
		if a, ok := assessments[src.Name]; ok {
			o.Integrity = &a
		}
		if rep, ok := reps[src.Name]; ok {
			o.Capabilities = rep.Observed
			o.Declared = rep.Declared
			o.Unexpected, o.Missing = state.CapabilityDiff(rep.Observed, rep.Declared)
		}
		liveness(&o)
		out = append(out, o)
	}
	// FeedStationRF/FeedCapabilityReports key stations by dial source OR
	// authenticated push station id -- the detector already sees both -- but until
	// now this loop joined them only against s.sources (cfg.Ingest), so a
	// push-fleet station's RF and capability data was collected, classified, and
	// evented, yet unreachable in this feed. Union in any station id present in
	// either read model that isn't already a dial source, with dial-only metadata
	// (vendor/remark/disabled) simply absent. Sorted for a stable feed.
	extra := make([]string, 0)
	for id := range rf {
		if !seen[id] && !(selected.Kind == identity.AudiencePublic && audience.IsAnonymousPublicSource(id)) {
			seen[id] = true
			extra = append(extra, id)
		}
	}
	for id := range reps {
		if !seen[id] && !(selected.Kind == identity.AudiencePublic && audience.IsAnonymousPublicSource(id)) {
			seen[id] = true
			extra = append(extra, id)
		}
	}
	for id := range assessments { // private audiences only, like boards
		if !seen[id] {
			seen[id] = true
			extra = append(extra, id)
		}
	}
	for id := range boards {
		if !seen[id] {
			seen[id] = true
			extra = append(extra, id)
		}
	}
	// A station that has gone dark is withheld by every serving read model
	// above but keeps its liveness age; it stays listed, with that age and
	// nothing else, so a client can tell "offline" from "never heard of".
	for id := range ages {
		if !seen[id] && !(selected.Kind == identity.AudiencePublic && audience.IsAnonymousPublicSource(id)) {
			seen[id] = true
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		// Identity again, verbatim: these ids come from the live read models, whose
		// only writers are authenticated push contexts (Normalize-validated) and
		// configured dial sources.
		o := observer{ID: id}
		if b, ok := boards[id]; ok {
			o.Board = &b
		}
		if r, ok := rf[id]; ok {
			o.RF = &r
		}
		if a, ok := assessments[id]; ok {
			o.Integrity = &a
		}
		if rep, ok := reps[id]; ok {
			o.Capabilities = rep.Observed
			o.Declared = rep.Declared
			o.Unexpected, o.Missing = state.CapabilityDiff(rep.Observed, rep.Declared)
		}
		liveness(&o)
		out = append(out, o)
	}
	satellites := st.StationSatellites(now)
	for i := range out {
		if heard, ok := satellites[out[i].ID]; ok {
			out[i].Satellites = &heard
		}
	}
	if selected.Kind == identity.AudiencePublic {
		clients := st.PublicClients(now)
		for i := range out {
			o := &out[i]
			profile, sample := st.PublicStation(o.ID, now)
			o.ReceiverModel, o.CountryCode = profile.ReceiverModel, profile.CountryCode
			o.SensorReporting, o.Sensors = profile.Sensors, sample

		}
		// A commissioned client may keep sending authenticated board reports while its
		// GNSS module is silent. Only the opted-in client status and configured
		// display labels belong on that row until navigation establishes it.
		var clientOnly []string
		for id := range clients {
			if !seen[id] && !audience.IsAnonymousPublicSource(id) {
				clientOnly = append(clientOnly, id)
			}
		}
		sort.Strings(clientOnly)
		for _, id := range clientOnly {
			profile, _ := st.PublicStation(id, now)
			out = append(out, observer{ID: id, ReceiverModel: profile.ReceiverModel, CountryCode: profile.CountryCode})
		}
		for i := range out {
			o := &out[i]
			if position, ok := st.PublicStationPosition(o.ID, now); ok {
				o.PositionSource = position.Source
				lat, lon := position.LatDeg, position.LonDeg
				o.LatDeg, o.LonDeg = &lat, &lon
				o.HeightM, o.PositionPrecDeg = position.HeightM, position.PrecisionDeg
			}
			if client, ok := clients[out[i].ID]; ok {
				out[i].FirmwareVersion, out[i].UptimeS, out[i].HardwareTrust = client.Firmware, &client.UptimeS, client.Trust
			}
		}
	}
	return out
}

// audienceVary names the request headers every audience-selectable response
// varies on, public bodies included: HTTP caches key variants by the Vary of
// the stored response, so a public body stored without it would be served to a
// later request on the same URL that carries a credential and selects a
// private audience, silently disabling audience selection behind any cache.
const audienceVary = "Authorization, X-GNSS-Audience"

func (s *Server) setAudienceCacheHeaders(w http.ResponseWriter, selected identity.Audience) {
	w.Header().Set("Vary", audienceVary)
	if selected.Kind == identity.AudiencePublic {
		w.Header().Set("Cache-Control", "public, max-age=30")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
}

func (s *Server) serveEventStream(w http.ResponseWriter, r *http.Request) {
	// Method first, as on every other endpoint: a POST gets the documented
	// 405 + Allow rather than a 401 from the credential check, and never
	// registers a delivery or spawns a re-authorization watcher.
	if methodNotAllowedGetHead(w, r) {
		return
	}
	view, ok := s.resolveRequestView(w, r)
	if !ok {
		return
	}
	w.Header().Set("Vary", audienceVary)
	if view.audience.Kind != identity.AudiencePublic {
		// Every authenticated response is private, no-store (docs/OUTPUT.md
		// §0.1); the stream handler keeps a Cache-Control already set and
		// defaults public streams to no-cache.
		w.Header().Set("Cache-Control", "private, no-store")
	}
	broker := s.brokerFor(view.audience)
	// HEAD answers with the stream headers and completes at once: it holds no
	// stream, so it needs neither a revocable delivery nor a watcher.
	if r.Method == http.MethodHead {
		broker.serveEvents(w, r)
		return
	}
	delivery := s.beginDelivery(r, view)
	defer delivery.finish()
	if view.principal.ID == "" {
		broker.serveEvents(w, r)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go s.watchReadAuthorization(ctx, cancel, view)
	broker.serveEvents(w, r.WithContext(ctx))
}

func (s *Server) resolveRequestView(w http.ResponseWriter, r *http.Request) (requestView, bool) {
	selected := s.audience
	if values := r.Header.Values("X-GNSS-Audience"); len(values) > 1 {
		writeError(w, http.StatusBadRequest, "multiple audience headers")
		return requestView{}, false
	} else if len(values) == 1 && strings.TrimSpace(values[0]) != "" {
		var err error
		selected, err = identity.ParseAudience(strings.TrimSpace(values[0]))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return requestView{}, false
		}
	}
	resolve := func() (*state.Store, []config.Source, bool) {
		if s.resolver != nil {
			if st, sources, ok := s.resolver.Resolve(selected); ok {
				return st, sources, true
			}
		}
		if selected == s.audience {
			return s.store, append([]config.Source(nil), s.sources...), s.store != nil
		}
		return nil, nil, false
	}
	if selected.Kind == identity.AudiencePublic {
		st, sources, ok := resolve()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "public audience unavailable")
			return requestView{}, false
		}
		return requestView{audience: selected, store: st, sources: sources}, true
	}
	if s.readAuth == nil {
		if selected != s.audience {
			writeError(w, http.StatusForbidden, "audience selection requires read authorization")
			return requestView{}, false
		}
		// Only the public audience is ever served without a credential by
		// default; a private default audience needs the explicit embedding
		// opt-in, otherwise the listener was deployed without the read
		// authorization its view requires and fails closed.
		if !s.unauthenticatedPrivate {
			writeError(w, http.StatusServiceUnavailable, "private audience requires read authorization")
			return requestView{}, false
		}
		st, sources, ok := resolve()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "audience state unavailable")
			return requestView{}, false
		}
		return requestView{audience: selected, store: st, sources: sources}, true
	}
	token, err := readBearerToken(r)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="navlistener"`)
		writeError(w, http.StatusUnauthorized, err.Error())
		return requestView{}, false
	}
	principal, ok, verifyErr := s.verifyRead(r.Context(), token)
	if verifyErr != nil {
		readUnavailable(w)
		return requestView{}, false
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="navlistener"`)
		writeError(w, http.StatusUnauthorized, "invalid read credential")
		return requestView{}, false
	}
	if !principal.Allows(selected) {
		writeError(w, http.StatusForbidden, "audience is not granted")
		return requestView{}, false
	}
	st, sources, ok := resolve()
	if !ok {
		writeError(w, http.StatusNotFound, "audience has no materialized state")
		return requestView{}, false
	}
	return requestView{audience: selected, store: st, sources: sources, principal: principal, token: token}, true
}

// readBearerToken extracts the single Authorization header's bearer credential.
// The auth-scheme is case-insensitive (RFC 9110 §11.1), so `bearer x` from a
// client or proxy that normalizes it is accepted; the one-header, no-whitespace
// and 4096-byte rules are unchanged.
func readBearerToken(r *http.Request) (string, error) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", fmt.Errorf("one bearer authorization header is required")
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("bearer authorization is required")
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n") {
		return "", fmt.Errorf("bearer credential is malformed")
	}
	return token, nil
}

func (s *Server) serveAudiences(w http.ResponseWriter, r *http.Request) {
	if methodNotAllowedGetHead(w, r) {
		return
	}
	audiences := []string{"public"}
	principalID := ""
	principalRevision := ""
	var discovery requestView
	if len(r.Header.Values("Authorization")) > 0 {
		if s.readAuth == nil {
			writeError(w, http.StatusUnauthorized, "read authorization is not configured")
			return
		}
		token, err := readBearerToken(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="navlistener"`)
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		principal, ok, verifyErr := s.verifyRead(r.Context(), token)
		if verifyErr != nil {
			readUnavailable(w)
			return
		}
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="navlistener"`)
			writeError(w, http.StatusUnauthorized, "invalid read credential")
			return
		}
		discovery = requestView{token: token, principal: principal}
		principalID = principal.ID
		principalRevision = principal.Revision
		for _, grant := range principal.AudienceGrants {
			if s.resolver == nil {
				if grant == s.audience {
					audiences = append(audiences, grant.Key())
				}
				continue
			}
			if _, _, exists := s.resolver.Resolve(grant); exists {
				audiences = append(audiences, grant.Key())
			}
		}
	}
	now := s.now()
	data := map[string]any{
		"schema":    schemaVersion,
		"audiences": audiences,
		"revision":  s.discoveryRevision(principalRevision, audiences),
	}
	if principalID != "" {
		data["principal"] = principalID
	}
	body, err := json.Marshal(envelope{OK: true, Time: now.UTC().Format(time.RFC3339), Data: data})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encode failed")
		return
	}
	if !s.revalidateRead(w, r.Context(), discovery) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if principalID == "" {
		s.setAudienceCacheHeaders(w, identity.Audience{Kind: identity.AudiencePublic})
	} else {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Vary", audienceVary)
	}
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// discoveryRevision is an opaque client cache boundary. It changes when the
// read principal revision, visible grant set, collector process epoch, or any
// selected audience's current-policy epoch changes. Exposing the hash rather
// than its inputs avoids turning policy timing into new read-side metadata.
func (s *Server) discoveryRevision(principalRevision string, audiences []string) string {
	keys := append([]string(nil), audiences...)
	sort.Strings(keys)
	var material strings.Builder
	material.WriteString(principalRevision)
	for _, key := range keys {
		generation, visibleAt := s.policyEpochs.Current(key)
		fmt.Fprintf(&material, "\x00%s\x00%d\x00%d", key, generation, visibleAt.UnixNano())
	}
	sum := sha256.Sum256([]byte(material.String()))
	return fmt.Sprintf("%x", sum)
}

func (s *Server) watchReadAuthorization(ctx context.Context, cancel context.CancelFunc, view requestView) {
	ticker := time.NewTicker(s.reauthorizeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, checkCancel := context.WithTimeout(ctx, 5*time.Second)
			principal, ok, err := s.verifyRead(checkCtx, view.token)
			checkCancel()
			if err != nil || !ok || !view.principal.AuthorizationEqual(principal) || !principal.Allows(view.audience) {
				cancel()
				return
			}
		}
	}
}

// writeError is authoritative for an error's cache semantics: whatever
// Cache-Control the handler had set for its success body, the error must not be
// stored. An explicit freshness such as `public, max-age=30` makes any final
// status storable (RFC 9111 §3), which turned a transient 503 into a 30 s cached
// outage for every public consumer behind a shared cache. A handler's stricter
// `private, no-store` is kept; any Vary already set is kept.
func writeError(w http.ResponseWriter, code int, msg string) {
	if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg, "code": code})
}

// bodyReadDeadline bounds how long net/http's post-handler drain may wait on a
// request body no handler reads. The server deliberately sets no ReadTimeout
// (it would cancel SSE contexts through the background disconnect read), so
// without this a POST declaring a body it trickles in parked the connection
// goroutine for as long as the client liked. The proxy must still buffer
// request bodies (go/deploy/README.md); this bounds the exposed-listener case.
const bodyReadDeadline = time.Second

func boundRequestBodyRead(w http.ResponseWriter) {
	// Unsupported transports (none on this plain HTTP/1.1 listener) report
	// ErrNotSupported; the deadline is a bound, not a precondition.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadDeadline))
}

// methodNotAllowedGetHead writes a 405 with the RFC 9110 §15.5.6 Allow header when the
// request method is not GET or HEAD, returning true (the caller should then return). // shared by the feed, events-query/summary, and SSE handlers so the Allow header — which the
// SSE handler already set — is applied consistently on every read endpoint's 405.
//
// The 405 is final, so the drain of whatever body was declared is bounded and
// the connection is closed rather than kept for a client that may never send
// it. A GET/HEAD that declares a body (or a chunked one, ContentLength -1) is
// answered without reading it and gets the same bound; a bodiless request — the
// SSE case — gets no read deadline at all, since the stream's connection is
// read only by net/http's disconnect detector, which a deadline would trip.
func methodNotAllowedGetHead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		boundRequestBodyRead(w)
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return true
	}
	if r.ContentLength != 0 {
		boundRequestBodyRead(w)
	}
	return false
}

// SetUpdates installs separately authorized update controls before serving.
func (s *Server) SetUpdates(handler http.Handler)           { s.updates = handler }
func (s *Server) SetReceptionControls(handler http.Handler) { s.receptionControls = handler }
