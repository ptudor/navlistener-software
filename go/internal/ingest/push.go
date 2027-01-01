package ingest

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ptudor/navlistener/internal/authority"
	"github.com/ptudor/navlistener/internal/commissioning"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/metrics"
	"github.com/ptudor/navlistener/internal/reception"
	"github.com/ptudor/navlistener/internal/renewal"
	"github.com/ptudor/navlistener/internal/wire"
)

// idleReadTimeout bounds silence on a feeder connection: feeders stream steadily (or PING),
// so a longer gap means a dead peer. idleConn refreshes this deadline on every underlying
// read, so a wrapping zstd decoder — which pulls bytes outside the per-frame loop — still
// honours the timeout.
const idleReadTimeout = 120 * time.Second

// writeTimeout bounds every WriteFrame on a push connection (WELCOME/ACK/PONG). A
// feeder that stops reading must not be able to wedge the writer (and, via
// connWriter's mutex, every other writer on the same connection) past this deadline.
const writeTimeout = 30 * time.Second

// acceptBackoffInitial/acceptBackoffMax bound the accept loop's retry pace on a
// persistent Accept error (EMFILE/ENFILE, regression fix) -- without backoff, Accept
// fails instantly and the loop hot-spins at 100% CPU while flooding the log at
// line rate, exactly when the process is already in trouble (out of file
// descriptors, possibly from the regression fix pre-auth flood or the regression fix FD leak).
const (
	acceptBackoffInitial = 5 * time.Millisecond
	acceptBackoffMax     = 1 * time.Second
)

// zstdMaxWindow bounds the per-connection zstd decoder's window/memory.
// navfeeder.c's compressor sets only ZSTD_c_compressionLevel=3 (no explicit
// windowLog, no pledged source size), whose default window is 2 MiB
// (ZSTD_WINDOWLOG_LIMIT_DEFAULT-class level-3 table entry) — 16 MiB leaves a wide
// margin for that while still bounding a hostile-but-authenticated feeder that
// declares a large window from allocating an unbounded amount per connection.
const zstdMaxWindow = 16 << 20 // 16 MiB

// idleConn refreshes the read deadline on every Read, so a decoder reading through it (zstd)
// can't outlive the idle timeout even though it reads outside wire.ReadFrame's frame loop.
type idleConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}

// Authenticator validates an edge feeder's HELLO. It returns the complete
// server-resolved observer context (identity, ownership, enrollment and
// publication policy), not just the source tag. Implementations must be safe for
// concurrent use. Ordinary DATA can never override this result.
type Authenticator interface {
	Authenticate(context.Context, string, string, string) (identity.ObserverContext, bool)
}

// AuthorizationVerifier is the error-reporting form of Authenticator. ok=false
// with a nil error is an authoritative denial; a non-nil error means the
// credential could not be verified right now — a transport failure, a timeout,
// a lookup that raced a cache invalidation — and says nothing about it. The
// push server prefers it when its Authenticator implements it: a handshake
// that cannot verify is still denied, but a live session's recheck that merely
// could not be completed keeps the session and its policy as they are.
type AuthorizationVerifier interface {
	VerifyAuthorization(ctx context.Context, token, station, feed string) (identity.ObserverContext, bool, error)
}

// ErrAuthorizationUnavailable wraps every authorize error that is a failure to
// verify rather than a verdict.
var ErrAuthorizationUnavailable = errors.New("authorization unavailable")

// configAuth authenticates against the [[push.observer]] table: it matches the
// SHA-256 of the presented bearer token and checks the feed grant.
type configAuth struct {
	byHash map[string]config.PushObserver
}

// NewConfigAuthenticator builds an Authenticator from the configured observers.
func NewConfigAuthenticator(observers []config.PushObserver) Authenticator {
	m := make(map[string]config.PushObserver, len(observers))
	for _, o := range observers {
		m[normalizeHex(o.TokenSHA256)] = o
	}
	return &configAuth{byHash: m}
}

func (a *configAuth) Authenticate(_ context.Context, token, station, feed string) (identity.ObserverContext, bool) {
	sum := sha256.Sum256([]byte(token))
	o, ok := a.byHash[hex.EncodeToString(sum[:])]
	if !ok {
		return identity.ObserverContext{}, false
	}
	// The token is the identity; station is a misconfiguration guard — a
	// feeder pointed at the wrong station id (valid token, wrong presented name)
	// is rejected rather than silently accepted under the token's canonical
	// identity. handshake()'s caller already logs the rejected station/feed.
	if station != o.Station {
		return identity.ObserverContext{}, false
	}
	for _, f := range o.Feeds {
		if f == feed {
			ctx := o.ObserverContext
			if ctx.ObserverID == "" { // tests/programmatic callers may bypass config.finalize
				ctx = identity.NewPrivateContext(o.Station, identity.CredentialToken)
			}
			// Preserve the complete server-side receipt evidence even for
			// programmatic callers that bypass config.finalize.
			ctx.FeedGrants = append([]string(nil), o.Feeds...)
			if len(ctx.DeclaredCapabilities) == 0 {
				for _, capability := range o.CapDecl {
					ctx.DeclaredCapabilities = append(ctx.DeclaredCapabilities, identity.Signal{
						GnssID: capability.Gnss, SigID: capability.Sig,
					})
				}
			}
			ctx, err := ctx.Normalize()
			if err != nil || ctx.ObserverID != o.Station {
				return identity.ObserverContext{}, false
			}
			return ctx, true
		}
	}
	return identity.ObserverContext{}, false // authenticated, but not granted this feed
}

func normalizeHex(s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range []byte(s) {
		if r >= 'A' && r <= 'F' {
			r += 'a' - 'A'
		}
		b = append(b, r)
	}
	return string(b)
}

// PushServer is the authenticated GNF1 push listener (the production fleet ingest
// path). It terminates TLS, authenticates each feeder, and forwards decoded frames
// to the same decode stage the dial connectors feed — one code path from either
// ingest mode.
type UpdateCoordinator interface {
	BeginSession(identity.ObserverContext, string) uint64
	EndSession(identity.ObserverContext, uint64)
	Dispatch(identity.ObserverContext, uint64, func([]byte) error) error
	Report(identity.ObserverContext, uint64, string, uint64, wire.UpdateStatus) error
}

type ReceptionCoordinator interface {
	BeginSession(identity.ObserverContext, string, uint8)
	Pending(identity.ObserverContext, string, time.Time) ([]byte, []byte, []byte)
	Check(identity.ObserverContext, string, reception.Sample, time.Time) *reception.Check
	CheckPower(identity.ObserverContext, string, reception.PowerSample, time.Time) *reception.PowerCheck
	SnapshotResult(identity.ObserverContext, string, reception.SnapshotResult)
}

type receptionContextKey struct{}
type deliveryContextKey struct{}

type PushServer struct {
	accepting func() bool
	renewal   renewal.Exchange
	delivery  func(string, string, wire.DeliveryReport, time.Time)
	reception ReceptionCoordinator
	attention func(identity.ObserverContext, time.Time) []byte
	updates   UpdateCoordinator

	addr        string
	tlsConfig   *tls.Config
	auth        Authenticator
	out         chan<- *RawFrame
	ackInterval time.Duration
	log         *slog.Logger
	// conns bounds authenticated feeder sessions: a slot is taken once the
	// HELLO has authenticated and held until the session ends. Unauthenticated
	// connections live in preAuth instead — a separate pool under
	// preAuthDeadline and the per-address bounds of addresses — so an idle
	// TCP flood, which never reaches the TLS layer whether mTLS is configured
	// or not, cannot occupy a feeder's slot (see preauth.go).
	conns     chan struct{}
	preAuth   chan struct{}
	addresses *addressGuard

	// durable, when non-nil, switches ACK to the regression fix durability
	// watermark (see DurableTracker). nil = live-only mode (no historian):
	// ACK on receipt, the pre-regression fix semantics. Set via SetDurableTracker
	// before Run; main wires it exactly when the historian is enabled.
	durable *DurableTracker

	// reauthorizeEvery bounds how long an active feeder can retain authority
	// after a credential/enrollment/policy revocation. The provider's cache TTL
	// (authorityTTL) is the other half of the documented bound: their sum is
	// how long a live session may stay unverifiable before it is withdrawn,
	// and a policy verified within the TTL is not queried by the sweep.
	reauthorizeEvery time.Duration
	authorityTTL     time.Duration

	// reconcileBudget is one sweep's whole deadline (reconciliationBudget in
	// production; tests shrink it).
	reconcileBudget time.Duration

	// policyRetention is how long a policy with no live session is kept for
	// reconciliation after its last admission before the table may reclaim it
	// at its ceiling (SetPolicyRetention; defaultPolicyRetention otherwise).
	policyRetention time.Duration

	// collectorInstanceID is this deployment's stable realm. A control-plane
	// row for another instance is rejected even if its credential otherwise
	// verifies, preventing one database/view mistake from crossing CA realms.
	collectorInstanceID string

	// evidence verifies the hardware evidence a commissioned device presents
	// after authenticating (docs/COMMISSIONING.md §6). nil means this collector
	// pins no manufacturer keys: evidence is still read, to keep the handshake
	// in step, and answered "unconfigured". Set via SetEvidenceVerifier before
	// Run/Serve (connections read the field without a lock).
	evidence    commissioning.Authorities
	authorities *authority.Set

	authorizationMu sync.Mutex
	policies        map[string]*observerPolicy
}

// SetDurableTracker installs the regression fix durability watermark source. Must be
// called before Run/Serve (connections read the field without a lock).
func (p *PushServer) SetDurableTracker(t *DurableTracker) { p.durable = t }

// SetAdmissionGate is installed before Serve. Recheck after authentication
// so a handshake started just before a drain cannot open a new stream.
func (p *PushServer) SetAdmissionGate(accepting func() bool) { p.accepting = accepting }

func (p *PushServer) refusing() bool {
	if p.accepting == nil || p.accepting() {
		return false
	}
	metrics.PushConnectionsRefusedTotal.WithLabelValues("draining").Inc()
	return true
}

func (p *PushServer) SetRenewal(exchange renewal.Exchange) { p.renewal = exchange }

func (p *PushServer) SetAttention(f func(identity.ObserverContext, time.Time) []byte) {
	p.attention = f
}
func (p *PushServer) SetUpdates(updates UpdateCoordinator) { p.updates = updates }
func (p *PushServer) SetDelivery(fn func(string, string, wire.DeliveryReport, time.Time)) {
	p.delivery = fn
}
func (p *PushServer) SetReception(r ReceptionCoordinator) { p.reception = r }

// SetEvidenceVerifier installs the hardware-evidence verifier. Must be called
// before Run/Serve.
func (p *PushServer) SetEvidenceVerifier(v commissioning.Authorities) { p.evidence = v }
func (p *PushServer) SetAuthorities(v *authority.Set)                 { p.authorities = v }

// SetReauthorizationInterval changes the active-session authorization cadence.
// Config validation requires a positive bounded value.
func (p *PushServer) SetReauthorizationInterval(every time.Duration) {
	if every > 0 {
		p.reauthorizeEvery = every
	}
}

// SetReauthorization sets the active-session recheck cadence and the
// authorization provider's cache TTL together; their sum is the documented
// revocation bound, which also caps how long a session may stay unverifiable.
// Config validation requires positive bounded values.
func (p *PushServer) SetReauthorization(every, cacheTTL time.Duration) {
	p.SetReauthorizationInterval(every)
	if cacheTTL > 0 {
		p.authorityTTL = cacheTTL
	}
}

// unavailabilityBound is how long a live session's authority may go
// unconfirmed — rechecks the control plane cannot answer — before the session
// is withdrawn: the documented worst case for a revocation to take effect.
func (p *PushServer) unavailabilityBound() time.Duration {
	return p.authorityTTL + p.reauthorizeEvery
}

// SetCollectorInstance binds every admitted observer to this collector realm.
// Configuration validation supplies a normalized non-empty value.
func (p *PushServer) SetCollectorInstance(instanceID string) {
	if identity.ValidScopeID(instanceID) {
		p.collectorInstanceID = instanceID
	}
}

// NewPushServer builds the listener from config. It loads the server certificate and,
// if a client CA is configured, requires and verifies client certificates (mTLS).
func NewPushServer(cfg config.Push, out chan<- *RawFrame, auth Authenticator, log *slog.Logger) (*PushServer, error) {
	cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		return nil, fmt.Errorf("push tls keypair: %w", err)
	}
	if len(cert.Certificate) == 0 {
		return nil, fmt.Errorf("push tls keypair: certificate chain is empty")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("push tls leaf certificate: %w", err)
	}
	cert.Leaf = leaf
	observePushServerCertificate(cfg.TLSCert, leaf, time.Now(), log)
	tc := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12, // collector floor (docs/DESIGN.md §2)
	}
	if cfg.ClientCA != "" {
		pem, err := os.ReadFile(cfg.ClientCA)
		if err != nil {
			return nil, fmt.Errorf("push client_ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("push client_ca: no certificates parsed from %s", cfg.ClientCA)
		}
		tc.ClientCAs = pool
		tc.ClientAuth = tls.RequireAndVerifyClientCert
	}
	if cfg.RequireClientCertificate {
		if cfg.Authorities == nil {
			return nil, errors.New("mTLS requires registered operational authorities")
		}
		tc.ClientCAs, tc.ClientAuth = cfg.Authorities.ClientPool(), tls.RequireAndVerifyClientCert
	}
	p := newPushServer(cfg.Addr, tc, out, auth, cfg.AckInterval, cfg.MaxConns, log)
	if cfg.Authorities != nil {
		p.authorities = cfg.Authorities
	}
	return p, nil
}

func observePushServerCertificate(path string, leaf *x509.Certificate, now time.Time, log *slog.Logger) {
	metrics.PushServerCertNotAfterSeconds.Set(float64(leaf.NotAfter.Unix()))
	const certWarnHorizon = 30 * 24 * time.Hour
	if now.Before(leaf.NotBefore) {
		log.Warn("push server certificate is not yet valid", "path", path, "not_before", leaf.NotBefore)
	} else if !now.Before(leaf.NotAfter) {
		log.Warn("push server certificate has expired", "path", path, "not_after", leaf.NotAfter)
	} else if leaf.NotAfter.Sub(now) <= certWarnHorizon {
		log.Warn("push server certificate expires soon", "path", path, "not_after", leaf.NotAfter)
	}
}

// newPushServer builds a PushServer from a ready TLS config (the file-loading
// NewPushServer wraps it; tests construct an in-memory config directly).
func newPushServer(addr string, tc *tls.Config, out chan<- *RawFrame, auth Authenticator, ack time.Duration, maxConns int, log *slog.Logger) *PushServer {
	if ack <= 0 {
		ack = time.Second
	}
	if maxConns <= 0 {
		maxConns = 512
	}
	local, _ := authority.New([]authority.Operational{{ID: "local", Enabled: true}}, nil, time.Now())
	return &PushServer{addr: addr, tlsConfig: tc, auth: auth, out: out, ackInterval: ack, authorities: local,
		reauthorizeEvery: 30 * time.Second, authorityTTL: 30 * time.Second, reconcileBudget: reconciliationBudget,
		policyRetention:     defaultPolicyRetention,
		collectorInstanceID: identity.LocalCollectorInstance,
		policies:            make(map[string]*observerPolicy),
		log:                 log, conns: make(chan struct{}, maxConns),
		preAuth:   make(chan struct{}, preAuthSlots(maxConns)),
		addresses: newAddressGuard(time.Now)}
}

// Run listens until ctx is cancelled, handling each feeder connection concurrently.
func (p *PushServer) Run(ctx context.Context) error {
	ln, err := p.Listen()
	if err != nil {
		return err
	}
	return p.Serve(ctx, ln)
}

// Listen binds the configured TLS listener. Startup calls this synchronously
// before any producer or historian goroutine is started.
func (p *PushServer) Listen() (net.Listener, error) {
	ln, err := tls.Listen("tcp", p.addr, p.tlsConfig)
	if err != nil {
		return nil, fmt.Errorf("push listen %s: %w", p.addr, err)
	}
	return ln, nil
}

// Serve runs an already-bound push listener until cancellation or a terminal
// listener error.
func (p *PushServer) Serve(ctx context.Context, ln net.Listener) error {
	p.log.Info("push endpoint listening", "addr", p.addr, "mtls", p.tlsConfig.ClientAuth != tls.NoClientCert)
	return p.serve(ctx, ln)
}

// serve runs the accept loop on an established listener until ctx is cancelled,
// then waits for in-flight connections to drain (tests supply their own listener).
func (p *PushServer) serve(ctx context.Context, ln net.Listener) error {
	go func() { <-ctx.Done(); _ = ln.Close() }()

	// handlers exit when their context is cancelled (the stop goroutine in handle()
	// closes the conn so a blocked read returns), but the PARENT ctx is cancelled only AFTER
	// this function returns — main wires the returned terminal error into reportFatal ->
	// cancel(). On a non-temporary Accept error with the parent ctx still alive, a bare
	// wg.Wait() would therefore block forever on fleet feeders that stream + PING indefinitely:
	// Serve never returns, the fatal is never reported, and /healthz stays OK (the half-alive
	// state the terminal-error path exists to prevent, regression fix). Give the handlers a
	// child context this function can cancel itself, so wg.Wait() completes on that path.
	hctx, hcancel := context.WithCancel(ctx)
	defer hcancel()
	reconciled := make(chan struct{})
	go func() { defer close(reconciled); p.runReconciliation(hctx) }()
	defer func() { hcancel(); <-reconciled }()

	var wg sync.WaitGroup
	backoff := acceptBackoffInitial
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				wg.Wait()
				return nil // clean shutdown
			}
			if ne, ok := err.(net.Error); !ok || !ne.Temporary() {
				hcancel() // tear down in-flight handlers so wg.Wait() can complete
				wg.Wait()
				return fmt.Errorf("push accept: %w", err)
			}
			p.log.Warn("push accept failed", "error", err, "backoff", backoff)
			if !sleep(ctx, backoff) {
				wg.Wait()
				return nil // ctx cancelled during the backoff sleep; clean shutdown
			}
			backoff *= 2
			if backoff > acceptBackoffMax {
				backoff = acceptBackoffMax
			}
			continue
		}
		backoff = acceptBackoffInitial
		if p.refusing() {
			_ = conn.Close()
			continue
		}
		// Nothing here blocks the accept loop or costs TLS work: a connection
		// over its address's bounds, or arriving while every pre-auth slot is
		// held by a connection still in its handshake, is simply closed. The
		// fleet's MaxConns slot is taken in handle, after the HELLO authenticates.
		release, reason := p.addresses.admit(remoteHost(conn.RemoteAddr().String()))
		if reason == "" {
			select {
			case p.preAuth <- struct{}{}:
			default:
				release()
				reason = "preauth_budget"
			}
		}
		if reason != "" {
			metrics.PushConnectionsRefusedTotal.WithLabelValues(reason).Inc()
			_ = conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.handle(hctx, conn, func() { <-p.preAuth; release() })
		}()
	}
}

// connWriter serializes frame writes to one connection: the read loop (PONG) and the
// ack ticker both write, so every WriteFrame is mutex-guarded.
type connWriter struct {
	mu sync.Mutex
	c  net.Conn
}

func (w *connWriter) write(ft wire.FrameType, payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.SetWriteDeadline(time.Now().Add(writeTimeout))
	return wire.WriteFrame(w.c, ft, payload)
}

// handle runs one feeder connection: drive the TLS handshake and read the GNF1
// magic under the pre-auth deadline, authenticate the HELLO, take a fleet slot,
// then stream DATA frames into the decode stage with acked, in-order sequence
// tracking. preAuthDone gives back the pre-auth slot and the address
// reservation; it runs exactly once, when the HELLO authenticates and the
// fleet slot takes over, or when the connection ends before that.
func (p *PushServer) handle(ctx context.Context, conn net.Conn, preAuthDone func()) {
	defer conn.Close()
	remote := conn.RemoteAddr().String()
	var preAuthOnce sync.Once
	finishPreAuth := func() { preAuthOnce.Do(preAuthDone) }
	defer finishPreAuth()

	// recover so a future parser edge case in the push path (wire.DecodeData,
	// decodeJammingStats, decodeReceptionData, bytesToWords, rtcm) reconnects this one
	// authenticated feeder instead of crashing the whole collector — symmetric with the dial
	// path's runScanner recover. decodeLoop's per-frame recover only covers the far side.
	var observer string // set after handshake; labels the panic metric below
	defer func() {
		if r := recover(); r != nil {
			metrics.PushErrorsTotal.WithLabelValues(observer, "panic").Inc()
			p.log.Error("push handler panicked; closing connection", "observer", observer, "remote", remote, "panic", r)
		}
	}()

	// Close the connection when the daemon shuts down so a blocked read returns.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()

	// The TLS handshake (driven by the first read), the magic and the HELLO are
	// time-boxed together by the pre-auth deadline; the DATA stream that follows
	// refreshes its own deadline through idleConn below.
	if err := conn.SetReadDeadline(time.Now().Add(preAuthDeadline)); err != nil {
		return
	}
	if err := wire.ReadMagic(conn); err != nil {
		p.preAuthWarn(remote, "push bad handshake", "error", err)
		return
	}
	w := &connWriter{c: conn}
	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()
	authorized, ok := p.handshake(sessionCtx, conn, w, remote)
	if !ok {
		return
	}
	if p.refusing() {
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "collector draining"}))
		return
	}
	observerContext, feed, session, useZstd := authorized.observer, authorized.feed, authorized.session, authorized.useZstd
	observer = observerContext.ObserverID
	// Authenticated: take a slot from the fleet budget. None free means the
	// fleet is at capacity; the HELLO is answered so the feeder backs off
	// knowing why, instead of waiting in the accept backlog.
	select {
	case p.conns <- struct{}{}:
		defer func() { <-p.conns }()
	default:
		metrics.PushConnectionsRefusedTotal.WithLabelValues("fleet_capacity").Inc()
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "collector at connection capacity"}))
		p.log.Warn("push feeder refused: fleet connection budget full", "observer", observer, "remote", remote, "max_conns", cap(p.conns))
		return
	}
	finishPreAuth()
	// Admit this session under the observer's policy generation before
	// WELCOME is answered: a context that differs from the observer's current
	// policy — a transfer or revocation that happened while the feeder was
	// disconnected — transitions the policy, cancels every older session and
	// enqueues the ordered reset marker before a single newly-authorized DATA
	// record can enter live state. A refusal is therefore a refused handshake
	// the feeder can see, not a close after a WELCOME it took as success. The
	// credential digest is retained (never the token) so a later withdrawal
	// can be reconciled without a reconnect.
	digest := sha256.Sum256([]byte(authorized.token))
	admission, refused := p.admit(ctx, observerContext, authorized.policyGeneration, func() { sessionCancel(); _ = conn.Close() }, policyCredential{digest: hex.EncodeToString(digest[:]), feed: feed})
	if admission == nil {
		metrics.PushAdmissionRefusedTotal.WithLabelValues(refused).Inc()
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: admissionRefusalError(refused)}))
		p.log.Warn("push session refused by policy admission", "observer", observer, "feed", feed, "remote", remote, "reason", refused)
		return
	}
	defer admission.release()
	if err := w.write(wire.Welcome, mustWelcome(authorized.welcome)); err != nil {
		return
	}
	metrics.PushConnectsTotal.WithLabelValues(observer).Inc()
	metrics.PushObserversUp.WithLabelValues(observer).Inc()
	defer metrics.PushObserversUp.WithLabelValues(observer).Dec()
	p.log.Info("push feeder authenticated", "observer", observer, "feed", feed, "remote", remote, "session", session, "zstd", useZstd,
		"hardware_trust", observerContext.HardwareTrust)

	// Everything after the handshake is read through idleConn (deadline discipline); when the
	// feeder negotiated zstd, the DATA stream is decompressed first. ACKs/PONGs back to the
	// feeder stay plaintext (written straight to conn via connWriter).
	var frames io.Reader = &idleConn{Conn: conn, timeout: idleReadTimeout}
	if useZstd {
		zr, err := zstd.NewReader(frames,
			zstd.WithDecoderConcurrency(1), // one connection, one stream: no goroutine fan-out
			zstd.WithDecoderMaxWindow(zstdMaxWindow),
			zstd.WithDecoderMaxMemory(zstdMaxWindow),
		)
		if err != nil {
			p.log.Warn("push zstd reader init failed", "observer", observer, "error", err)
			return
		}
		defer zr.Close()
		frames = zr
	}

	metrics.PushHardwareTrustSessionsTotal.WithLabelValues(string(observerContext.HardwareTrust)).Inc()
	if p.updates != nil {
		admission.updateOwner = p.updates.BeginSession(observerContext, session)
		defer p.updates.EndSession(observerContext, admission.updateOwner)
	}
	if (authorized.reception == 1 || authorized.reception == 2) && (feed == "ubx" || feed == "sbf") && p.reception != nil {
		p.reception.BeginSession(observerContext, session, authorized.reception)
		sessionCtx = context.WithValue(sessionCtx, receptionContextKey{}, authorized.reception)
	}
	if authorized.welcome.Delivery == 1 {
		sessionCtx = context.WithValue(sessionCtx, deliveryContextKey{}, true)
	}
	sessionCtx = context.WithValue(sessionCtx, admissionContextKey{}, admission)
	go p.watchAuthorization(sessionCtx, ctx, conn, authorized.token, observer, feed, observerContext, authorized.evidence, admission)
	p.stream(sessionCtx, frames, w, observerContext, feed, session)
	sessionCancel()
}

// admissionRefusalError is the WELCOME error a feeder sees for a policy
// admission refusal: the two capacity cases name themselves, since the fix is
// on the collector, not the feeder; the rest is a policy matter the feeder
// cannot act on beyond backing off.
func admissionRefusalError(reason string) string {
	switch reason {
	case "observer_ceiling":
		return "collector observer capacity"
	case "observer_sessions":
		return "observer session limit"
	}
	return "policy admission refused"
}

// maxConsecutiveUnforwarded bounds how many frames in a row a connection may
// produce without a single record reaching the decode stage. The DATA
// path self-throttles (p.out <- f blocks, TCP backpressure does the rest), but
// every other outcome — unexpected frame type, short_record, bad_telemetry —
// looped straight back to wire.ReadFrame with only a metric increment. Behind
// zstd that is an amplifier: a few KB compressing a long run of zeros parses as
// an endless sequence of type=0/len=0 frames (ReadFrameMax returns
// FrameType(0), empty payload for five zero bytes), each landing in the
// default: branch — one collector core pinned per connection, x MaxConns, with
// idleConn never tripping because the compressed reads keep succeeding. Past
// this bound the connection is torn down (the regression fix misbehaving-feeder
// pattern; no wire/ack contract change — unacked frames replay on reconnect).
// 256 is far above anything a correct feeder produces consecutively (feeders
// send DATA + PING only; a corrupt spool record among flowing DATA resets the
// count at every delivered frame) while ending a hostile spin within
// microseconds. PING neither increments nor resets: it is valid protocol, but
// resetting on it would let junk+periodic-ping streams evade the bound.
const maxConsecutiveUnforwarded = 256

// helloMaxLen caps the pre-auth HELLO frame length far below wire.MaxFrameLen
// : a real HELLO is ~150 bytes and navfeeder.c bounds its own to exactly
// this value (its HELLO_CAP, regression fix — it previously stopped at 1024 while
// silently truncating any token past 512 bytes), but ReadFrame's normal 1 MiB cap would let any unauthenticated
// connection pin up to 1 MiB before a single byte is verified -- a
// per-connection amplifier for the regression fix pre-auth flood. This is a
// reception-side policy, not a wire change: DATA-phase reads (in stream, after
// authentication) keep the full MaxFrameLen.
const helloMaxLen = 4096

type authorizedHello struct {
	reception        uint8
	policyGeneration uint64
	observer         identity.ObserverContext
	// evidence is what the session's hardware evidence established. It is the
	// zero Result (trust none) for a session that presented none or whose
	// evidence was rejected, and is retained so the periodic recheck can notice
	// a registry that later withdraws the board.
	evidence commissioning.Result
	feed     string
	session  string
	token    string
	useZstd  bool
	// welcome is the WELCOME{ok:true} the handshake prepared. The caller writes
	// it once the session is admitted under the observer's policy, so a
	// refused admission answers the HELLO instead of closing after a success.
	welcome wire.WelcomeMsg
}

// handshake reads and authenticates the HELLO and prepares the WELCOME. Every
// refusal is answered here; the successful WELCOME is the caller's to write
// after policy admission. The bearer token remains session-local only so
// active authorization can be rechecked.
func (p *PushServer) handshake(ctx context.Context, conn net.Conn, w *connWriter, remote string) (authorizedHello, bool) {
	ft, payload, err := wire.ReadFrameMax(conn, helloMaxLen)
	if err != nil || ft != wire.Hello {
		p.preAuthWarn(remote, "push expected HELLO", "frame", ft, "error", err)
		return authorizedHello{}, false
	}
	h, err := wire.ParseHello(payload)
	if err != nil {
		p.preAuthWarn(remote, "push bad HELLO json", "error", err)
		return authorizedHello{}, false
	}
	policyGeneration := p.policyGeneration(h.Station)
	observerContext, authed, authErr := p.authorize(ctx, conn, h.Token, h.Station, h.Feed)
	if !authed {
		metrics.PushAuthFailuresTotal.Inc()
		reason := "token_or_grant"
		if authErr != nil {
			reason = "certificate_identity"
		}
		metrics.PushAuthFailuresByReasonTotal.WithLabelValues(reason).Inc()
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "unauthorized"}))
		p.preAuthWarn(remote, "push auth rejected", "station", clipHelloField(h.Station), "feed", clipHelloField(h.Feed), "error", authErr)
		return authorizedHello{}, false
	}
	obs := observerContext.ObserverID
	// regression fix/regression fix defense-in-depth: push has an explicit wire-contract allow-list,
	// independent of what a future non-config Authenticator may accidentally grant.
	// Dial-only ntrip must never reach recordToFrame's ubx/rtcm/sbf branches.
	if !wire.PushFeed(h.Feed) {
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "unsupported feed"}))
		return authorizedHello{}, false
	}
	// An sbf session names the one record format it sends, and only an sbf session may
	// name one: a feeder speaking another format must never have its records read as
	// format 1, and one that did not ask must never be told SBF was agreed.
	if (h.Feed == "sbf") != (h.SBF != 0) || (h.SBF != 0 && h.SBF != wire.SBFFormat) {
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "unsupported sbf format"}))
		p.log.Warn("push HELLO SBF format refused", "remote", remote, "observer", obs, "feed", h.Feed, "sbf", h.SBF)
		return authorizedHello{}, false
	}
	// the session is the boot-identity half of the replay-dedup key
	// (observer, session, seq) — see wire.HelloMsg.Session for the full contract.
	// Checked after token auth (an unauthenticated probe learns nothing new) and
	// rejected like the feed allow-list above: a feeder that cannot mint a
	// session would silently re-enter the seq-reuse loss regime this field ends.
	if !wire.ValidSession(h.Session) {
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "missing or invalid session"}))
		p.log.Warn("push HELLO missing or invalid session", "remote", remote, "observer", obs)
		return authorizedHello{}, false
	}
	welcome := wire.WelcomeMsg{
		DurableACK: p.durable != nil, OK: true, AckIntervalMS: int(p.ackInterval / time.Millisecond), Zstd: h.Zstd,
		SBF:     h.SBF,
		Renewal: p.renewal != nil && observerContext.CredentialTier == identity.CredentialHardwareMTLS,
	}
	if h.Delivery == 1 && p.delivery != nil {
		welcome.Delivery = 1
	}
	// Hardware evidence is read only now: the HELLO has authenticated and named
	// a usable feed and session, so an unauthenticated or malformed peer never
	// makes this collector parse a record or verify a signature. What it proves
	// is stamped on the context before admission, so every receipt of the
	// session carries it.
	var evidence commissioning.Result
	if h.Evidence {
		payload, ok := p.readEvidence(conn, w, remote, obs)
		if !ok {
			return authorizedHello{}, false
		}
		var reason string
		evidence, reason = p.evaluateEvidence(conn, observerContext, payload)
		observerContext, evidence, reason = stampEvidence(observerContext, evidence, reason)
		welcome.HardwareTrust, welcome.EvidenceError = string(observerContext.HardwareTrust), reason
		if reason != "" {
			metrics.PushEvidenceRejectedTotal.WithLabelValues(reason).Inc()
		}
	}
	return authorizedHello{observer: observerContext, evidence: evidence, feed: h.Feed, session: h.Session, token: h.Token, useZstd: h.Zstd,
		policyGeneration: policyGeneration, reception: h.Reception, welcome: welcome}, true
}

// readEvidence reads the one EVIDENCE frame a HELLO announced, under the
// handshake read deadline and the evidence length cap. Anything else in its
// place is a protocol error: the stream cannot be resynchronised, so the
// session is refused rather than guessed at.
func (p *PushServer) readEvidence(conn net.Conn, w *connWriter, remote, observer string) ([]byte, bool) {
	ft, payload, err := wire.ReadFrameMax(conn, commissioning.EvidenceMaxLen)
	if err != nil || ft != wire.Evidence {
		metrics.PushErrorsTotal.WithLabelValues(observer, "evidence_frame").Inc()
		_ = w.write(wire.Welcome, mustWelcome(wire.WelcomeMsg{OK: false, Error: "expected evidence"}))
		p.log.Warn("push HELLO announced evidence but no EVIDENCE frame followed",
			"remote", remote, "observer", observer, "frame", ft, "error", err)
		return nil, false
	}
	return payload, true
}

// evaluateEvidence decides what an authenticated session's evidence proves and,
// when it proves nothing, the stable reason. It never refuses the session:
// evidence labels data, and the operational credential decides admission.
func (p *PushServer) evaluateEvidence(conn net.Conn, enrolled identity.ObserverContext, payload []byte) (commissioning.Result, string) {
	observer := enrolled.ObserverID
	none := commissioning.Result{Trust: identity.HardwareTrustNone}
	if p.evidence == nil {
		return none, commissioning.ReasonUnconfigured
	}
	evidence, err := commissioning.ParseEvidence(payload)
	if err != nil {
		p.log.Warn("push hardware evidence rejected", "observer", observer, "reason", commissioning.ReasonMalformed, "error", err)
		return none, commissioning.ReasonMalformed
	}
	// The exported keying material exists only inside this TLS session, which
	// is what stops a proof from being replayed or relayed. A session that
	// cannot export any (TLS 1.2 without the extended master secret) leaves it
	// empty, and a proof then fails to verify rather than being waived.
	var exported []byte
	if tlsConn, ok := conn.(*tls.Conn); ok {
		state := tlsConn.ConnectionState()
		if material, err := state.ExportKeyingMaterial(commissioning.ExporterLabel, nil, commissioning.ExporterLength); err == nil {
			exported = material
		} else {
			p.log.Warn("push TLS session exports no keying material; a session proof cannot verify", "observer", observer, "error", err)
		}
	}
	result, err := p.evidence.Evaluate(enrolled, evidence, exported)
	if err != nil {
		reason := commissioning.ReasonMalformed
		var rejection *commissioning.Rejection
		if errors.As(err, &rejection) {
			reason = rejection.Reason
		}
		p.log.Warn("push hardware evidence rejected", "observer", observer, "reason", reason, "error", err)
		return none, reason
	}
	return result, ""
}

// stampEvidence records a verified result on the session context. A result the
// context refuses (which a verified record cannot produce) degrades to none
// rather than reaching a receipt half-formed.
func stampEvidence(observer identity.ObserverContext, result commissioning.Result, reason string) (identity.ObserverContext, commissioning.Result, string) {
	if result.Trust == identity.HardwareTrustNone || result.Trust == "" {
		return observer, commissioning.Result{Trust: identity.HardwareTrustNone}, reason
	}
	stamped, err := observer.WithSessionEvidence(result.Trust, result.ManufacturerAuthorityID, hex.EncodeToString(result.Fingerprint[:]))
	if err != nil {
		return observer, commissioning.Result{Trust: identity.HardwareTrustNone}, commissioning.ReasonMalformed
	}
	stamped.CommissioningSignerSPKI, stamped.RegistrySignerSPKI = result.CommissioningSignerSPKI, result.RegistrySignerSPKI
	return stamped, result, ""
}

// authorize binds a server-side grant to the proof actually presented on this
// connection. A control-plane hardware label is rejected unless this is mTLS,
// the active leaf fingerprint matches, and manufacturer attestation is present.
func (p *PushServer) authorize(ctx context.Context, conn net.Conn, token, station, feed string) (identity.ObserverContext, bool, error) {
	var resolved identity.ObserverContext
	var ok bool
	if verifier, verifies := p.auth.(AuthorizationVerifier); verifies {
		var err error
		resolved, ok, err = verifier.VerifyAuthorization(ctx, token, station, feed)
		if err != nil {
			return identity.ObserverContext{}, false, fmt.Errorf("%w: %w", ErrAuthorizationUnavailable, err)
		}
	} else {
		resolved, ok = p.auth.Authenticate(ctx, token, station, feed)
	}
	if !ok {
		return identity.ObserverContext{}, false, nil
	}
	if err := p.authorities.Allows(resolved.OperationalAuthorityID, resolved.ManufacturerAuthorityID); err != nil {
		return identity.ObserverContext{}, false, err
	}
	if resolved.CollectorInstanceID != p.collectorInstanceID {
		return identity.ObserverContext{}, false, errors.New("observer enrollment belongs to a different collector instance")
	}
	feedGranted := false
	for _, granted := range resolved.FeedGrants {
		if granted == feed {
			feedGranted = true
			break
		}
	}
	if !feedGranted {
		return identity.ObserverContext{}, false, errors.New("resolved context does not retain the presented feed grant")
	}
	if p.tlsConfig.ClientAuth == tls.NoClientCert {
		if resolved.CredentialTier == identity.CredentialSoftwareMTLS ||
			resolved.CredentialTier == identity.CredentialHardwareMTLS || resolved.CredentialFingerprint != "" {
			return identity.ObserverContext{}, false, errors.New("control-plane credential requires an mTLS client certificate")
		}
		resolved.CredentialTier = identity.CredentialToken
		resolved.CredentialFingerprint = ""
		resolved, err := resolved.Normalize()
		return resolved, err == nil, err
	}

	tlsConn, isTLS := conn.(*tls.Conn)
	if !isTLS {
		return identity.ObserverContext{}, false, errors.New("verified TLS connection missing")
	}
	state := tlsConn.ConnectionState()
	issuer, err := p.authorities.MatchIssuer(state.VerifiedChains, resolved.OperationalAuthorityID)
	if err != nil {
		return identity.ObserverContext{}, false, err
	}
	if err := matchPeerIdentity(state.PeerCertificates, resolved.ObserverID); err != nil {
		return identity.ObserverContext{}, false, err
	}
	leaf := state.PeerCertificates[0]
	if !currentClientChain(state.VerifiedChains, time.Now()) {
		return identity.ObserverContext{}, false, errors.New("client certificate chain is outside its validity period")
	}
	fingerprintBytes := sha256.Sum256(leaf.Raw)
	actualFingerprint := hex.EncodeToString(fingerprintBytes[:])
	if !resolved.SelectCredential(issuer, actualFingerprint) && resolved.CredentialTier == identity.CredentialHardwareMTLS && p.renewal != nil {
		// A published replacement overlaps the exact previous leaf until the
		// GPS proves durable installation. All token, realm and TLS checks apply.
		check := deviceRenewalRequest(resolved, "match")
		check.Issuer, check.Fingerprint = issuer, actualFingerprint
		reply, err := p.renewal(ctx, check)
		if err != nil {
			return identity.ObserverContext{}, false, fmt.Errorf("%w: %w", ErrAuthorizationUnavailable, err)
		}
		if !reply.Allowed {
			return identity.ObserverContext{}, false, errors.New("unknown renewal credential")
		}
		resolved.IssuerSPKI, resolved.CredentialFingerprint = issuer, actualFingerprint
		resolved.AlternateIssuerSPKI, resolved.AlternateCredentialFingerprint = "", ""
	}
	if resolved.AlternateCredentialFingerprint != "" && !resolved.SelectCredential(issuer, actualFingerprint) {
		return identity.ObserverContext{}, false, errors.New("client certificate does not match either enrolled issuer and leaf fingerprint")
	}
	if resolved.IssuerSPKI != "" && resolved.IssuerSPKI != issuer {
		return identity.ObserverContext{}, false, errors.New("issuer differs from enrolled credential")
	}
	resolved.IssuerSPKI = issuer
	expectedFingerprint := resolved.CredentialFingerprint
	if (resolved.CredentialTier == identity.CredentialSoftwareMTLS ||
		resolved.CredentialTier == identity.CredentialHardwareMTLS) && expectedFingerprint == "" {
		return identity.ObserverContext{}, false, errors.New("mTLS control-plane credential has no active leaf fingerprint")
	}
	if expectedFingerprint != "" && subtle.ConstantTimeCompare([]byte(expectedFingerprint), []byte(actualFingerprint)) != 1 {
		return identity.ObserverContext{}, false, errors.New("client certificate fingerprint does not match active credential")
	}
	resolved.CredentialFingerprint = actualFingerprint
	if resolved.CredentialTier == identity.CredentialHardwareMTLS {
		if resolved.AttestationTier == identity.AttestationNone {
			return identity.ObserverContext{}, false, errors.New("hardware mTLS credential lacks verified manufacturer attestation")
		}
	} else {
		// A config/bootstrap token plus a CA-verified certificate proves software
		// mTLS, but can never promote itself to hardware mTLS.
		resolved.CredentialTier = identity.CredentialSoftwareMTLS
	}
	resolved, err = resolved.Normalize()
	return resolved, err == nil, err
}

// A long-lived TLS session retains the chains verified at its initial handshake.
// At least one entire path must still be valid on each authorization recheck.
func currentClientChain(chains [][]*x509.Certificate, now time.Time) bool {
paths:
	for _, chain := range chains {
		for _, cert := range chain {
			if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
				continue paths
			}
		}
		if len(chain) >= 2 {
			return true
		}
	}
	return false
}

func (p *PushServer) enqueueScopeRevocation(ctx context.Context, previous identity.ObserverContext) bool {
	marker := &RawFrame{Source: previous.ObserverID, ScopeRevocation: &ScopeRevocation{
		Previous: previous, ChangedAt: time.Now(),
	}}
	select {
	case p.out <- marker:
		return true
	case <-ctx.Done():
		return false
	}
}

// watchAuthorization rechecks an active session on the reauthorization cadence.
//
// The authorization recheck resolves a context with no hardware evidence, by
// construction: evidence is proved once, at the handshake, and no authorization
// source supplies it. AuthorizationEqual ignores it for that reason, so a
// commissioned device's recheck is not a spurious change, and nothing here can
// raise a session's trust — the context stamped on its receipts is never
// replaced. The registry is the one thing that can change underneath a live
// session, and only downward: a board withdrawn or superseded while connected
// has its session closed, and the reconnect is evaluated against the registry
// now in force. That is not a policy transition — ownership, audiences and
// publication are untouched — so no audience reset accompanies it.
func (p *PushServer) watchAuthorization(ctx, ingestCtx context.Context, conn net.Conn, token, station, feed string, initial identity.ObserverContext, evidence commissioning.Result, admission *Admission) {
	defer p.recoverConnectionPanic(conn, initial.ObserverID, "authorization watcher")
	if p.reauthorizeEvery <= 0 {
		return
	}
	ticker := time.NewTicker(p.reauthorizeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			current, ok, err := p.authorize(checkCtx, conn, token, station, feed)
			cancel()
			if ctx.Err() != nil {
				// The session ended while the check ran (the ticker and the
				// cancellation were both ready). Whatever the answer was, it is
				// not new authority over a session that is already gone.
				return
			}
			if errors.Is(err, ErrAuthorizationUnavailable) {
				// Not a verdict. The session keeps the authority the control
				// plane last confirmed, until that confirmation is older than
				// the documented revocation bound; then it is withdrawn so the
				// bound still holds, and the reconnect is denied until the
				// control plane answers again.
				metrics.PushAuthorizationUnavailableTotal.WithLabelValues("session").Inc()
				unverifiedFor := time.Since(admission.verifiedAt())
				if bound := p.unavailabilityBound(); unverifiedFor <= bound {
					p.log.Warn("push feeder authorization recheck could not be completed; keeping the session within the revocation bound",
						"observer", initial.ObserverID, "unverified_for", unverifiedFor, "bound", bound, "error", err)
					continue
				}
				p.log.Warn("push feeder authorization unverifiable past the revocation bound; closing active session",
					"observer", initial.ObserverID, "unverified_for", unverifiedFor, "error", err)
				p.changeAdmission(ingestCtx, admission, identity.ObserverContext{})
				_ = conn.Close()
				return
			}
			if !ok || !initial.AuthorizationEqual(current) {
				p.log.Warn("push feeder authorization changed; closing active session",
					"observer", initial.ObserverID, "authorized", ok, "error", err)
				if !ok {
					current = identity.ObserverContext{}
				}
				p.changeAdmission(ingestCtx, admission, current)
				_ = conn.Close()
				return
			}
			admission.verified(time.Now())
			if p.evidence != nil {
				if err := p.evidence.Recheck(evidence); err != nil {
					reason := commissioning.ReasonMalformed
					var rejection *commissioning.Rejection
					if errors.As(err, &rejection) {
						reason = rejection.Reason
					}
					metrics.PushEvidenceRejectedTotal.WithLabelValues(reason).Inc()
					p.log.Warn("registry withdrew this session's hardware trust; closing so the reconnect is re-evaluated",
						"observer", initial.ObserverID, "reason", reason, "error", err)
					_ = conn.Close()
					return
				}
			}
		}
	}
}

// recoverConnectionPanic contains coordinator failures to the affected feeder.
func (p *PushServer) recoverConnectionPanic(conn net.Conn, observer, component string) {
	if r := recover(); r != nil {
		metrics.PushErrorsTotal.WithLabelValues(observer, "panic").Inc()
		p.log.Error("push coordinator panicked; closing connection", "observer", observer, "component", component, "panic", r)
		_ = conn.Close()
	}
}

// matchPeerIdentity binds an mTLS-authenticated leaf to the token's canonical
// observer. GNF1 uses exactly one DNS SAN as the identity field. Legacy CN-only
// certificates are deliberately rejected; enabling them requires an explicit
// future migration setting rather than an implicit fallback.
func matchPeerIdentity(chain []*x509.Certificate, observer string) error {
	if len(chain) == 0 {
		return errors.New("verified client certificate missing")
	}
	if !config.ValidObserverID(observer) {
		return errors.New("canonical observer id is not a certificate-bindable name")
	}
	names := chain[0].DNSNames
	if len(names) != 1 {
		return fmt.Errorf("client certificate must contain exactly one DNS SAN, got %d", len(names))
	}
	if !config.ValidObserverID(names[0]) || names[0] != observer {
		return fmt.Errorf("DNS SAN does not exactly match canonical observer")
	}
	return nil
}

// stream reads DATA/PING frames, forwards decoded records to the decode stage, and
// acks the DURABLE watermark on the configured cadence (the highest
// durably resolved sequence per the DurableTracker; receipt-based only in the
// documented live-only mode). The feeder assigns monotonically increasing global
// sequences and, on every reconnect, replays all frames past the last ack it
// received (docs/DESIGN.md §2). A fresh connection therefore resumes at an
// arbitrary sequence, not 1, so the watermark tracks sequences seen this
// connection — acking "contiguous from zero" would never advance past a replay and
// the feeder's spool would grow without bound. Frames are forwarded to decode
// unconditionally (nav frames are idempotent, so a replayed duplicate is
// harmless); the sequence governs only spool pruning.
func (p *PushServer) stream(ctx context.Context, frames io.Reader, w *connWriter, observerContext identity.ObserverContext, feed, session string) {
	observer := observerContext.ObserverID
	var (
		mu        sync.Mutex
		highest   uint64 // highest sequence received this connection
		acked     uint64
		sampleSeq uint64
		sampleAt  time.Time
		// updateStatusRejectedLogged keeps the undecodable-tag warning to one
		// line per session; the counter still moves for every report.
		updateStatusRejectedLogged bool
	)
	// Sample one real receipt at a time. Neither sparse sequences nor
	// retries are a measure of time spent waiting for a durable ACK.
	admitted := func(seq uint64) {
		mu.Lock()
		defer mu.Unlock()
		if seq > highest {
			highest = seq
			if sampleSeq == 0 {
				sampleSeq, sampleAt = seq, time.Now()
			}
		}
	}
	// Serialize watermark selection and writing across the ticker and final
	// flood ACK so concurrent writers cannot put a lower ACK on the wire.
	sendAck := func() bool {
		mu.Lock()
		defer mu.Unlock()
		last := highest
		if p.durable != nil {
			last = min(last, p.durable.Watermark(observer, session))
		}
		if last <= acked {
			return true
		}
		if err := w.write(wire.Ack, wire.EncodeAck(last)); err != nil {
			_ = w.c.Close()
			return false
		}
		acked = last
		if sampleSeq != 0 && last >= sampleSeq {
			metrics.PushAckDelay.Observe(time.Since(sampleAt).Seconds())
			sampleSeq = 0
		}
		return true
	}
	closeAfterDurable := func(seq uint64) {
		defer w.c.Close()
		// A storage outage or shutdown leaves the receipt unacked for replay.
		if waitForDurable(ctx, p.durable, observer, session, seq, writeTimeout) {
			sendAck()
		}
	}
	// Replay can fill the tracking window faster than a database batch commits
	// or the ACK ticker fires. Apply bounded backpressure instead of repeatedly
	// disconnecting before the feeder can learn that its prefix was committed.
	admitReceipt := func(seq uint64, persistable bool) bool {
		if p.durable == nil || p.durable.Received(observer, session, seq, persistable) {
			return true
		}
		mu.Lock()
		last := highest
		mu.Unlock()
		if last != 0 && waitForDurable(ctx, p.durable, observer, session, last, writeTimeout) {
			if sendAck() && p.durable.Received(observer, session, seq, persistable) {
				return true
			}
		}
		// A partial commit still earns its ACK; unresolved evidence stays in
		// the feeder's spool. Never ACK the refused record or exceed the budget.
		sendAck()
		p.log.Warn("durability tracking budget full after drain; closing for replay", "observer", observer)
		return false
	}
	ackTicker := time.NewTicker(p.ackInterval)
	defer ackTicker.Stop()
	ackDone := make(chan struct{})
	quit := make(chan struct{})
	defer func() { close(quit); <-ackDone }()
	go func() {
		var nextControl time.Time
		var nextReception time.Time
		defer close(ackDone)
		defer p.recoverConnectionPanic(w.c, observer, "control writer")
		for {
			select {
			case <-quit:
				return
			case <-ackTicker.C:
				if version, ok := ctx.Value(receptionContextKey{}).(uint8); p.reception != nil && ok && time.Now().After(nextReception) && ctx.Err() == nil {
					nextReception = time.Now().Add(5 * time.Second)
					admission, _ := ctx.Value(admissionContextKey{}).(*Admission)
					if admission.Current() {
						expectation, power, snapshot := p.reception.Pending(observerContext, session, time.Now())
						for _, c := range []struct {
							kind wire.FrameType
							body []byte
						}{{wire.ReceptionExpectation, expectation}, {wire.ReceptionPower, func() []byte {
							if version >= 2 {
								return power
							}
							return nil
						}()}, {wire.SnapshotRequest, snapshot}} {
							if len(c.body) > 0 {
								if err := w.write(c.kind, c.body); err != nil {
									_ = w.c.Close()
									return
								}
							}
						}
					}
				}
				if (p.updates != nil || p.attention != nil) && time.Now().After(nextControl) && ctx.Err() == nil {
					nextControl = time.Now().Add(15 * time.Second)
					admission, _ := ctx.Value(admissionContextKey{}).(*Admission)
					if admission.Current() && p.attention != nil {
						if lease := p.attention(observerContext, time.Now()); len(lease) > 0 {
							if err := w.write(wire.AttentionControl, lease); err != nil {
								_ = w.c.Close()
								return
							}
						}
					}
					if admission.Current() && p.updates != nil {
						if err := p.updates.Dispatch(observerContext, admission.updateConnection(), func(command []byte) error {
							if !admission.Current() || ctx.Err() != nil {
								return nil
							}
							return w.write(wire.UpdateControl, command)
						}); err != nil {
							_ = w.c.Close()
							return
						}
					}
				}
				if !sendAck() {
					return
				}
			}
		}
	}()

	// unforwarded counts consecutive frames that produced no p.out
	// delivery; see maxConsecutiveUnforwarded for why it exists and its bound.
	unforwarded := 0
	allowDelivery, _ := ctx.Value(deliveryContextKey{}).(bool)
	var nextDelivery time.Time
	var renewCadence renewalCadence
	// dropPermanentlyMalformed handles a record a retransmit can never repair.
	// It is counted, registered as never-persistable so it advances the durable
	// watermark instead of holding it — otherwise one bad record would wedge
	// every valid later spool record behind it forever — and dropped without
	// reaching live state or the historian. Returns false when the durability
	// budget is full and the connection must close so the feeder replays.
	dropPermanentlyMalformed := func(seq uint64, reason string) bool {
		metrics.PushErrorsTotal.WithLabelValues(observer, reason).Inc()
		unforwarded++
		if !admitReceipt(seq, false) {
			return false
		}
		admitted(seq)
		return true
	}
	for {
		if ctx.Err() != nil {
			return
		}
		// The idle-timeout deadline is refreshed by idleConn on every underlying read, so a
		// stalled feeder (or a stalled zstd stream) still trips it here.
		ft, payload, err := wire.ReadFrame(frames)
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				reason := "read_error"
				if errors.Is(err, io.EOF) {
					reason = "eof"
				}
				metrics.PushDisconnectsTotal.WithLabelValues(observer, reason).Inc()
				p.log.Info("push feeder disconnected", "observer", observer, "error", err)
			} else {
				metrics.PushDisconnectsTotal.WithLabelValues(observer, "idle_timeout").Inc()
				p.log.Warn("push feeder idle timeout", "observer", observer)
			}
			return
		}
		switch ft {
		case wire.Data:
			seq, rec, err := wire.DecodeData(payload)
			if err != nil {
				metrics.PushErrorsTotal.WithLabelValues(observer, "short_record").Inc()
				unforwarded++
			} else if seq == 0 {
				// sequence 0 is outside the assigned sequence space.
				// Both reference feeders emit ++seq, so the first record of a session
				// is 1 (feeder/navfeeder.c disk_put, esp32 spool.c spool_put). A zero
				// can never advance the durable watermark — DurableTracker.Received
				// ignores it rather than underflow Watermark's pending[0]-1 — so
				// before this gate the collector applied and persisted the record on
				// every reconnect while its spool copy could never be retired.
				// This is a protocol error, not a malformed body: a peer emitting it
				// is not speaking GNF1, so the connection is closed rather than acked
				// past. Nothing is registered, forwarded, or acked for it.
				metrics.PushErrorsTotal.WithLabelValues(observer, "seq_zero").Inc()
				p.log.Warn("push feeder sent DATA sequence zero; closing connection",
					"observer", observer, "session", session)
				return
			} else if !IsTelemetryType(int(rec.FrameType)) && !rec.GnssID.Valid() {
				// the GNF1 record's gnssId byte is outside every nav
				// CRC — gate it on the documented 0..7-minus-IMES domain at the
				// boundary (telemetry records don't carry a meaningful gnssId
				// and are exempt), before the frame can mint a
				// FramesTotal{gnssid=<raw>} series or persist a nav_frames row
				// outside the schema's domain. A corrupt id is not fixable by
				// retransmit, so the sequence is acked like bad_telemetry.
				if !dropPermanentlyMalformed(seq, "gnssid_range") {
					return
				}
			} else if !navRecordBounded(rec, feed) {
				// a navigation record body past the largest legitimate frame by
				// an order of magnitude is not a frame. The wire allows 1 MiB per
				// record because HELLO and telemetry share MaxFrameLen, but every
				// broadcast nav frame is a few hundred bytes and an RTCM3 message
				// at most 1029, so a larger body can only be a defect or an
				// attempt to pin the collector's memory and database with raw
				// bytes it would otherwise persist regardless of decode. No
				// retransmit can shrink it: the acked permanent-malformation policy.
				if !dropPermanentlyMalformed(seq, "record_oversize") {
					return
				}
			} else if feed == "rtcm" && !IsTelemetryType(int(rec.FrameType)) && len(rec.Raw) < 3 {
				if !dropPermanentlyMalformed(seq, "rtcm_short") {
					return
				}
			} else if !sbfRecordWellFormed(rec, feed) {
				// a record on an sbf session that is neither telemetry nor one whole,
				// CRC-valid SBF block (wire.SBFFormat). A block that fails its own CRC
				// or Length was damaged before it was framed; no retransmit restores it.
				if !dropPermanentlyMalformed(seq, "sbf_block") {
					return
				}
			} else if !wordRecordWellFormed(rec, feed) {
				// a word-oriented record whose body is empty or not a
				// multiple of four bytes is malformed on the wire. bytesToWords used
				// to silently discard the 1–3 byte remainder, so what the historian
				// stored as immutable raw evidence was not what the authenticated
				// feeder sent — and the sequence was still acked, making the lost
				// suffix unrecoverable from the edge spool. Alignment is a wire
				// invariant no retransmit can repair, so it takes the acked
				// permanent-malformation policy (never the seq-0 close: a single bad
				// record must not wedge the valid spool records behind it), under its
				// own label, distinct from a malformed telemetry body.
				if !dropPermanentlyMalformed(seq, "word_alignment") {
					return
				}
			} else if f := recordToFrame(rec, feed, observer); f == nil {
				// The body is malformed; a retransmit cannot fix it, so this sequence is
				// acked (matches the pre-existing behaviour for this branch, regression fix).
				if !dropPermanentlyMalformed(seq, "bad_telemetry") {
					return
				}
			} else {
				f.Observer = observerContext // trusted handshake result; never record metadata
				f.Admission, _ = ctx.Value(admissionContextKey{}).(*Admission)
				f.Seq, f.HasSeq = seq, true // historian dedup key : this connection may be a replay
				f.Session = session         // boot-identity half of the dedup key
				if f.RF == nil {
					countNavigationFrame(observer, f)
				}
				// register receipt BEFORE the decode handoff, so the
				// store's resolution can never race its own arrival. Board and RF
				// samples wait for persistence alongside navigation. Raw observables
				// remain live-only and advance without a database write.
				if !admitReceipt(seq, f.Obs == nil) {
					return
				}
				quarantined := p.checkReception(f, observerContext, session)
				select {
				case p.out <- f:
					admitted(seq)
					if quarantined {
						closeAfterDurable(seq)
						return
					}
					if f.Details != nil && f.Details.UpdateStatusRejected {
						metrics.PushUpdateStatusRejectedTotal.WithLabelValues(observer).Inc()
						if !updateStatusRejectedLogged {
							updateStatusRejectedLogged = true
							p.log.Warn("update status tag undecodable; skipped, rest of the observer report kept",
								"observer", observer, "session", session)
						}
					}
					if p.reportUpdate(f, observerContext, session, seq) {
						closeAfterDurable(seq)
						return
					}
					unforwarded = 0 // a delivered record proves a live, well-formed stream
				case <-ctx.Done(): // daemon teardown; frame is unacked, feeder replays on reconnect
					return
				}
			}
		case wire.Delivery:
			// No DATA, ACK or liveness credit. Bound work even for an
			// authenticated peer interleaving reports with valid records.
			unforwarded++
			now := time.Now()
			admission, _ := ctx.Value(admissionContextKey{}).(*Admission)
			if !allowDelivery || now.Before(nextDelivery) || !admission.Current() || ctx.Err() != nil {
				break
			}
			if report, valid := wire.DecodeDelivery(payload); valid {
				nextDelivery = now.Add(5 * time.Second)
				p.delivery(observer, session, report, now)
			} else {
				metrics.PushErrorsTotal.WithLabelValues(observer, "bad_delivery").Inc()
			}
		case wire.RenewalRequest:
			if p.renewal == nil || observerContext.CredentialTier != identity.CredentialHardwareMTLS {
				unforwarded++
				break
			}
			q, valid := renewCadence.request(observerContext, payload, time.Now())
			if !valid {
				unforwarded++
				break
			}
			if err := p.replyRenewal(ctx, w, q); err != nil {
				return
			}
		case wire.Ping:
			// same rationale as the ack-writer above -- a dead write side must
			// tear down the connection, not just silently drop the PONG.
			if err := w.write(wire.Pong, nil); err != nil {
				_ = w.c.Close()
			}
		default:
			metrics.PushErrorsTotal.WithLabelValues(observer, "unexpected_frame").Inc()
			unforwarded++
		}
		if unforwarded >= maxConsecutiveUnforwarded {
			sendAck() // let the feeder prune the resolved run before reconnecting
			metrics.PushErrorsTotal.WithLabelValues(observer, "unforwarded_flood").Inc()
			p.log.Warn("push feeder sent too many consecutive unusable frames; closing connection",
				"observer", observer, "limit", maxConsecutiveUnforwarded)
			return
		}
	}
}

// checkReception isolates derived reception processing from the raw receipt.
// Recovery marks the frame for the historian; only the historian's committed
// ledger notification may resolve a persistable sequence.
func (p *PushServer) checkReception(f *RawFrame, observerContext identity.ObserverContext, session string) (quarantined bool) {
	if f.LiveRejection(time.Now()) != "" {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			f.QuarantineReason = "reception_check_panic"
			quarantined = true
			metrics.PushErrorsTotal.WithLabelValues(f.Source, "panic").Inc()
			p.log.Error("push reception check panicked; forwarding raw quarantine", "observer", f.Source,
				"session", f.Session, "sequence", f.Seq, "reason", f.QuarantineReason, "panic", r)
		}
	}()
	if p.reception != nil && f.Admission.Current() && f.Details != nil {
		if f.Details.Reception != nil {
			f.ReceptionCheck = p.reception.Check(observerContext, session, *f.Details.Reception, time.Now())
		}
		if f.Details.ReceptionPower != nil {
			f.ReceptionPowerCheck = p.reception.CheckPower(observerContext, session, *f.Details.ReceptionPower, time.Now())
		}
		if f.Details.Snapshot != nil {
			p.reception.SnapshotResult(observerContext, session, *f.Details.Snapshot)
		}
	}
	return false
}

// reportUpdate runs after the frame was handed off. Recovery must not mutate
// that shared frame or enqueue it twice; its original receipt is already on
// the historian path and the caller waits for its durable ACK before closing.
func (p *PushServer) reportUpdate(f *RawFrame, observerContext identity.ObserverContext, session string, seq uint64) (panicked bool) {
	if f.LiveRejection(time.Now()) != "" {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			metrics.PushErrorsTotal.WithLabelValues(f.Source, "panic").Inc()
			p.log.Error("push update report panicked; closing after durable receipt", "observer", f.Source,
				"session", session, "sequence", seq, "reason", "update_report_panic", "panic", r)
		}
	}()
	if p.updates != nil && f.Admission.Current() && f.Details != nil && f.Details.Update != nil {
		if err := p.updates.Report(observerContext, f.Admission.updateConnection(), session, seq, *f.Details.Update); err != nil {
			p.log.Error("update status storage unavailable", "observer", f.Source, "error", err)
		}
	}
	return false
}

func waitForDurable(ctx context.Context, tracker *DurableTracker, source, session string, seq uint64, timeout time.Duration) bool {
	if tracker == nil {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		if tracker.Watermark(source, session) >= seq {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-ticker.C:
		}
	}
}

// recordToFrame reconstructs a RawFrame from a GNF1 raw record. A telemetry record
// (frame_type < 0x10, docs/CONSTELLATIONS.md §6.2) decodes to an RF sample; the ubx feed
// carries the broadcast words big-endian in Raw; rtcm carries the message bytes; sbf
// carries one whole SBF block, split as a dial capture splits it, with a ReceiverStatus
// block decoded into an RF sample as well. The reception time falls back to now when the feeder did not stamp it. A
// malformed telemetry body returns nil (the caller counts and drops it).
// Future stamps remain tightly bounded as clock errors. Past stamps have a much
// wider horizon because the edge feeder deliberately replays its durable spool
// after an outage; preserving that original reception time is the forensic
// contract. Seven days comfortably covers the 256 MiB spool's hours-to-days
// design while still rejecting absurd/stale clock values.
const (
	// RecvTimestampSlack is the live clock-skew tolerance on a feeder's
	// reception stamp. Exported because the state layer orders data-set
	// replacement by the same stamp: a frame received more than this before
	// the applied set is a replay, not a newer broadcast.
	RecvTimestampSlack = 5 * time.Minute
	recvReplayHorizon  = 7 * 24 * time.Hour
)

func recordToFrame(rec wire.RawRecord, feed, source string) *RawFrame {
	// local is the collector's own clock, monotonic : Recv below may be
	// replaced by the feeder's wall-clock stamp (the forensic reception time),
	// but every staleness/expiry/liveness age in live state must be an elapsed
	// time on ONE clock — time.Unix strips the monotonic reading, so ages built
	// on the feeder stamp silently become cross-machine wall-clock differences.
	local := time.Now()
	recv := local
	switch {
	case rec.RecvUnixNs > 0:
		if stamped := time.Unix(0, rec.RecvUnixNs); receiveTimestampPlausible(stamped, local) {
			recv = stamped
		} else {
			metrics.PushErrorsTotal.WithLabelValues(source, "recv_ts_implausible").Inc()
		}
	case rec.RecvUnixNs < 0:
		// a negative stamp (byte-swapped/sign-flipped clock) is as implausible as a
		// far-future one — count it under the same metric so a misbehaving feeder clock
		// stays visible. == 0 remains the deliberate "unstamped" sentinel (uncounted; falls
		// back to now()).
		metrics.PushErrorsTotal.WithLabelValues(source, "recv_ts_implausible").Inc()
	}
	if IsTelemetryType(int(rec.FrameType)) {
		return telemetryToFrame(rec, source, recv, local)
	}
	f := &RawFrame{
		Recv:        recv,
		RecvLocal:   local,
		RecvStamped: rec.RecvUnixNs > 0 && receiveTimestampPlausible(time.Unix(0, rec.RecvUnixNs), local),
		Source:      source,
		GnssID:      rec.GnssID,
		SvID:        int(rec.SvID),
		SigID:       int(rec.SigID),
		FreqID:      int(rec.FreqID),
		MsgType:     int(rec.FrameType),
	}
	if feed == "sbf" {
		number, header, body, err := splitSBFBlock(rec.Raw)
		if err != nil || rec.FrameType != wire.SBFBlockRecord {
			return nil
		}
		f.MsgType, f.SBFHeader, f.Bytes = number, header, body
		// A block that passed its CRC is retained even when its telemetry is malformed.
		if label := attachSBFTelemetry(f); label != "" {
			metrics.PushErrorsTotal.WithLabelValues(source, label).Inc()
		}
		return f
	}
	if feed == "rtcm" {
		if len(rec.Raw) < 3 {
			return nil
		}
		f.Bytes = rec.Raw
		// the GNF1 frame_type byte is 8 bits and cannot carry an RTCM message
		// number (12 bits, e.g. 1019/1020); derive it from the payload the same way
		// scanRTCM does (rtcm.go) rather than trusting the feeder-supplied frame_type.
		f.MsgType = int(rec.Raw[0])<<4 | int(rec.Raw[1])>>4
	} else {
		f.Words = bytesToWords(rec.Raw)
	}
	return f
}

// telemetryToFrame decodes a GNF1 telemetry record's body into a station-scoped RF sample
// (docs/CONSTELLATIONS.md §6.2), the fleet-push counterpart of the dial-mode MON-RF/NAV-SAT
// parsers. The sample is tagged with the authenticated observer id — the same station key
// applyRF uses — so the PNT-defense detector sees push and dial stations alike. An
// unrecognised telemetry type or malformed body returns nil. RF frames carry no nav words;
// the historian stores their exact versioned body in its private RF table.
func telemetryToFrame(rec wire.RawRecord, source string, recv, local time.Time) *RawFrame {
	if rec.GnssID != 0 || rec.SvID != 0 || rec.SigID != 0 || rec.FreqID != 0 {
		return nil
	}
	rf := &RawRF{}
	stamped := rec.RecvUnixNs > 0 && receiveTimestampPlausible(time.Unix(0, rec.RecvUnixNs), local)
	switch int(rec.FrameType) {
	case TelemObserverDetails:
		details, err := decodeObserverDetails(rec.Raw)
		if err != nil {
			return nil
		}
		return &RawFrame{Recv: recv, RecvLocal: local, Source: source, MsgType: int(rec.FrameType), Details: details, Bytes: append([]byte(nil), rec.Raw...), BoardSampleStamped: stamped}
	case TelemJammingStats:
		var err error
		rf, err = decodeRFStats(rec.Raw)
		if err != nil {
			return nil
		}
	case TelemReceptionData:
		sats, err := decodeReceptionData(rec.Raw)
		if err != nil {
			return nil
		}
		rf.Sats = sats
	case TelemReceiverSolution:
		sol, err := decodeReceiverSolution(rec.Raw)
		if err != nil {
			return nil
		}
		return &RawFrame{Recv: recv, RecvLocal: local, Source: source, MsgType: TelemReceiverSolution,
			Bytes: append([]byte(nil), rec.Raw...), Solution: sol, RecvStamped: stamped}
	default:
		return nil // a telemetry type we don't transport yet
	}
	return &RawFrame{Recv: recv, RecvLocal: local, Source: source, MsgType: int(rec.FrameType), Bytes: append([]byte(nil), rec.Raw...), RF: rf, RecvStamped: stamped}
}

// receiveTimestampPlausible applies the asymmetric live-clock/replay contract:
// at most RecvTimestampSlack in the future, at most recvReplayHorizon in the
// past.
//
// both bounds are compared against the signed difference
// directly, never by negating it. time.Time.Sub saturates at math.MaxInt64 /
// math.MinInt64 for differences outside a Duration's ~292-year range, and
// negating math.MinInt64 wraps straight back to math.MinInt64 — which is less
// than any positive horizon. The previous `-d <= recvReplayHorizon` form
// therefore *accepted* every stamp old enough to saturate, letting centuries-old
// received_at values into the historian, where they distort chunking, retention,
// replay windows, and every age-based query.
func receiveTimestampPlausible(stamped, now time.Time) bool {
	d := stamped.Sub(now)
	return d <= RecvTimestampSlack && d >= -recvReplayHorizon
}

// maxNavRecordBytes bounds a navigation record's body. The largest frame a
// word or RTCM feed legitimately carries is far smaller — a GNSS broadcast nav
// frame is at most ~600 bytes of words, an RTCM3 message at most 1023 bytes
// plus 6 of framing — so 4 KiB admits every real frame while refusing the
// 1 MiB bodies the wire's shared MaxFrameLen would otherwise let a feeder push
// into the decode queue and the historian. An SBF block is bounded by its own
// 16-bit Length instead (wire.MaxSBFBlock): a measurement epoch across every
// tracked signal can exceed 4 KiB. Telemetry records have their own
// exact-length codecs and are exempt.
const maxNavRecordBytes = 4096

// navRecordBounded reports whether a non-telemetry record's body is within the
// bound for its feed.
func navRecordBounded(rec wire.RawRecord, feed string) bool {
	if IsTelemetryType(int(rec.FrameType)) {
		return true
	}
	if feed == "sbf" {
		return len(rec.Raw) <= wire.MaxSBFBlock
	}
	return len(rec.Raw) <= maxNavRecordBytes
}

// sbfRecordWellFormed enforces SBF record format 1 (wire.SBFFormat) on an sbf
// session: every record that is not telemetry is one whole SBF block with the
// SBF record type, zero navigation header bytes, a Length equal to its size and
// a valid CRC. Other feeds are not affected.
func sbfRecordWellFormed(rec wire.RawRecord, feed string) bool {
	if feed != "sbf" || IsTelemetryType(int(rec.FrameType)) {
		return true
	}
	if rec.FrameType != wire.SBFBlockRecord || rec.GnssID != 0 || rec.SvID != 0 || rec.SigID != 0 || rec.FreqID != 0 {
		return false
	}
	_, _, _, err := splitSBFBlock(rec.Raw)
	return err == nil
}

// wordRecordWellFormed enforces the word-feed wire invariant before conversion
// . A word-oriented record — every non-telemetry record on the ubx
// feed — carries whole big-endian 32-bit broadcast words
// (docs/CONSTELLATIONS.md §6.1), so its body must be non-empty and a multiple of
// four bytes. Anything else is malformed on the wire, not merely undecodable:
// silently truncating it would store raw evidence that differs from the bytes
// the authenticated feeder actually sent. Telemetry bodies have their own
// exact-length codecs, rtcm carries byte-oriented messages and sbf whole
// blocks (sbfRecordWellFormed), so all three are exempt. Per-signal word-count
// expectations deliberately stay in the frame decoders — this gate asserts only
// what the wire format itself guarantees.
func wordRecordWellFormed(rec wire.RawRecord, feed string) bool {
	if IsTelemetryType(int(rec.FrameType)) || feed == "rtcm" || feed == "sbf" {
		return true
	}
	return len(rec.Raw) > 0 && len(rec.Raw)%4 == 0
}

// bytesToWords reassembles big-endian 32-bit nav words (the inverse of
// RawFrame.RawBytes). Callers must have accepted the body through
// wordRecordWellFormed first: a trailing partial word is dropped here, which is
// only safe because no such body can reach this point.
func bytesToWords(b []byte) []uint32 {
	n := len(b) / 4
	if n == 0 {
		return nil
	}
	words := make([]uint32, n)
	for i := 0; i < n; i++ {
		words[i] = binary.BigEndian.Uint32(b[i*4:])
	}
	return words
}

func mustWelcome(m wire.WelcomeMsg) []byte {
	b, _ := wire.MarshalWelcome(m)
	return b
}
