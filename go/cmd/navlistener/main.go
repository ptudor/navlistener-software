// Command navlistener is the project GNSS navigation-message collector: the
// central Go daemon that ingests raw broadcast nav frames from a fleet of
// receivers, decodes supported signals across the GNSS constellations,
// propagates orbits and clocks,
// cross-checks broadcast-vs-observed for integrity, stores the forensic record,
// and serves live feeds and integrity events behind the Integrity Constellation
// Map.
//
// See the repository docs/DESIGN.md for the architecture and design reports.
// The optional store, read API, and authenticated push listener are enabled by
// their respective non-empty configuration sections.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ptudor/navlistener/internal/audience"
	"github.com/ptudor/navlistener/internal/authorization"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/detect"
	"github.com/ptudor/navlistener/internal/fleetreport"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/integrity"
	"github.com/ptudor/navlistener/internal/metrics"
	"github.com/ptudor/navlistener/internal/orbitref"
	"github.com/ptudor/navlistener/internal/reception"
	"github.com/ptudor/navlistener/internal/renewal"
	"github.com/ptudor/navlistener/internal/serve"
	"github.com/ptudor/navlistener/internal/server"
	"github.com/ptudor/navlistener/internal/state"
	"github.com/ptudor/navlistener/internal/stationcontrol"
	"github.com/ptudor/navlistener/internal/store"
	"github.com/ptudor/navlistener/internal/updates"
	"github.com/ptudor/navlistener/internal/version"
)

// frameQueue bounds the ingest→decode channel; a full queue backpressures ingest.
const frameQueue = 8192

// ingestStaleAfter is how long the collector may go without ingesting a single
// frame (across every dial source and push observer) before /healthz reports
// degraded. Mirrors the 5 min operating point of state's
// liveReceiverWindow / detect.ObserverOfflineThreshold ("an observer unseen
// this long is offline") — a healthy collector with any configured source sees
// frames every few seconds, so 5 min of total silence means the data plane is
// down even though every listener goroutine is alive.
const ingestStaleAfter = 5 * time.Minute

func main() {
	os.Exit(run())
}

func run() int {
	configPath := flag.String("config", "", "path to the TOML config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	checkConfig := flag.Bool("check-config", false, "validate config, print a summary, and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return 0
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		return 1
	}
	if *checkConfig {
		printConfigSummary(cfg)
		return 0
	}

	process := processIdentity(cfg.Collector)
	log := setupLogger(cfg.Logging).With("instance_id", process.InstanceID, "node_id", process.NodeID, "process_id", process.ProcessID)
	slog.SetDefault(log)
	log.Info("starting", "version", version.Version, "build_number", version.BuildNumber, "revision", version.Revision, "build", version.BuildTime)

	// Signal disposition is installed before anything else starts. Until it is,
	// Go's defaults apply: SIGINT/SIGTERM terminate at once with no drain, and
	// SIGHUP terminates too — and startup can legitimately take tens of seconds
	// (authorization connect, schema and policy setup, model restore). A stop
	// that arrives during that window is held in the buffered channel and
	// consumed by the readiness select below, which then runs the ordered
	// shutdown immediately. Go's default SIGHUP action terminates the process.
	// Ignore it so a mis-aimed newsyslog HUP (or a HUP at the child pidfile
	// instead of the daemon(8) supervisor) can never kill the collector, during
	// startup or mid-drain. Log rotation reopens the logfile via daemon(8)'s -H
	// on the supervisor; the collector needs no reload signal of its own.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	signal.Ignore(syscall.SIGHUP)
	control := make(chan os.Signal, 4)
	signal.Notify(control, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(control)
	defer signal.Stop(sigCh)
	// The shutdown plan is fixed by the configuration, so it is decided here
	// and handed to the historian before it runs: its drain budget is the
	// plan's store share, not a constant that happens to fit.
	plan := planShutdown(cfg.ShutdownTimeout)
	// regression fix/non-fatal config findings (world-readable secrets file,
	// non-loopback bind of an unauthenticated surface) — loud at startup, once.
	for _, w := range cfg.Warnings {
		log.Warn("config warning", "warning", w)
	}
	metrics.Init()
	if len(cfg.Federation.ExportGrants) > 0 {
		log.Info("federation export grants loaded; peer transport remains disabled",
			"grants", len(cfg.Federation.ExportGrants))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Only observability runs during startup and on a passive node.
	live, publicLive, publicEventsLive := newAudienceStores(cfg.State.Shards)
	debug := newDebugStateHandler(live, log)
	var obs *server.Server
	obs = server.New(cfg.Metrics.Addr, log, func(w http.ResponseWriter, r *http.Request) {
		if !obs.Accepting() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		debug(w, r)
	})
	obs.SetProcess(process)
	obs.SetRoutes(cfg.Serve.Addr != "", cfg.Push.Addr != "")
	metrics.Collector(process.InstanceID, process.NodeID, obs.Readiness)
	obsLn, err := obs.Listen()
	if err != nil {
		log.Error("metrics server", "error", err)
		return 1
	}
	defer obs.Close()
	// Any required listener that terminates after readiness fails health and drives
	// the same ordered shutdown path as a signal.
	fatalCh := make(chan error, 1)
	reportFatal := func(component string, err error) {
		if err == nil || ctx.Err() != nil {
			return
		}
		wrapped := fmt.Errorf("%s: %w", component, err)
		obs.Fail(wrapped)
		select {
		case fatalCh <- wrapped:
		default:
		}
	}
	go func() {
		if err := obs.Start(obsLn); err != nil {
			log.Error("metrics server", "error", err)
			reportFatal("metrics server", err)
		}
	}()

	owner, err := activate(ctx, cfg, obs, sigCh, control, fatalCh, log)
	if err != nil {
		return activationExit(err, log)
	}
	if owner != nil {
		defer owner.Close()
	}
	if err := interrupted(sigCh, fatalCh); err != nil {
		return activationExit(err, log)
	}

	var authProvider *authorization.Provider
	if cfg.Authorization.DSN != "" {
		connectCtx, connectCancel := context.WithTimeout(ctx, 10*time.Second)
		authProvider, err = authorization.NewDatabase(connectCtx, cfg.Authorization.DSN, cfg.Authorization.CacheTTL, log)
		if err == nil {
			err = authProvider.VerifyContracts(connectCtx, cfg.Push.Addr != "", cfg.Serve.Addr != "")
		}
		connectCancel()
		if err != nil {
			if authProvider != nil {
				authProvider.Close()
			}
			log.Error("control-plane authorization init failed", "error", err)
			return 1
		}
		// Cancel the LISTEN waiter before closing its pool; pgxpool.Close waits
		// for acquired connections to return.
		defer func() {
			cancel()
			authProvider.Close()
		}()
		authProvider.ObserveCapacity()
		go authProvider.RunInvalidation(ctx)
		log.Info("database authorization enabled", "cache_ttl", cfg.Authorization.CacheTTL,
			"session_recheck_interval", cfg.Authorization.RecheckEvery)
	}
	var readAuthorizer serve.ReadAuthorizer
	if authProvider != nil {
		readAuthorizer = authProvider
	} else if len(cfg.Serve.Principals) > 0 {
		grants := make([]authorization.StaticReadGrant, 0, len(cfg.Serve.Principals))
		for _, configured := range cfg.Serve.Principals {
			grants = append(grants, authorization.StaticReadGrant{
				TokenSHA256: configured.TokenSHA256,
				Principal:   configured.Principal,
			})
		}
		readAuthorizer, err = authorization.NewStaticReadAuthorizer(grants)
		if err != nil {
			log.Error("static read authorization init failed", "error", err)
			return 1
		}
	}

	// Pipeline: ingest → decode → live state (+ optional persist historian).
	state.SetLeapSeconds(cfg.State.LeapSeconds) // interim config override for ΔtLS
	publicLive.ConfigurePublicStations(cfg.Serve.PublicStations)
	publicSources := audience.PublicSources(cfg.Ingest)
	publicLive.ConfigurePublicStationMetadata(publicSources)
	audienceRegistry := audience.NewRegistry(cfg.State.Shards, cfg.Ingest)
	audienceRegistry.SetLogger(log)
	audienceRegistry.Register(identity.Audience{Kind: identity.AudiencePublic}, publicLive, publicSources)
	audienceRegistry.Register(identity.Audience{Kind: identity.AudienceOperator, ID: cfg.Collector.InstanceID}, live, cfg.Ingest)
	integrityCfg, err := state.NewIntegrityConfig(cfg.IntegrityProfile(), cfg.IntegrityStations())
	if err != nil {
		log.Error("station integrity configuration invalid", "error", err)
		return 1
	}
	publicEventsLive.SetIntegrity(integrityCfg)
	audienceRegistry.SetIntegrity(integrityCfg) // live and publicLive are registered views
	log.Info("station integrity checks configured", "installations", len(cfg.IntegrityStations()), "engine", integrity.EngineVersion)
	policyEpochs := audience.NewPolicyEpochs(time.Now())
	detector := detect.New(0)
	publicDetector := detect.New(0)
	scopeController := &scopeController{
		registry: audienceRegistry, publicEvents: publicEventsLive,
		operatorDetector: detector, publicDetector: publicDetector,
		epochs: policyEpochs, log: log,
	}
	if decl := declaredCapabilities(cfg); len(decl) > 0 {
		live.SetDeclaredCapabilities(decl)
		log.Info("declared capabilities loaded", "stations", len(decl))
	}
	if decl := declaredPublicCapabilities(cfg, false); len(decl) > 0 {
		publicLive.SetDeclaredCapabilities(decl)
	}
	if decl := declaredPublicCapabilities(cfg, true); len(decl) > 0 {
		publicEventsLive.SetDeclaredCapabilities(decl)
	}
	frames := make(chan *ingest.RawFrame, frameQueue)
	metrics.Queue("decode", cap(frames), func() int { return len(frames) })
	mgr := ingest.New(cfg.Ingest, frames, log)
	// lastFrameNano tracks receipts admitted to live state. Historical replay
	// alone must not keep the /healthz ingest probe healthy.
	var lastFrameNano atomic.Int64

	// validate/construct the authenticated push endpoint (TLS cert/key/CA
	// load, addr) *before* any pipeline goroutine starts. Previously this lived
	// after the historian/decode/state goroutines were already running, so a bad
	// push.tls_cert failed via cancel()+storeCancel() waiting for nothing --
	// dying while the historian could be mid-CopyFrom instead of a clean
	// pre-pipeline exit. Only construction moves; Run() still starts below,
	// alongside the other pipeline goroutines.
	var pushSrv *ingest.PushServer
	if cfg.Push.Addr != "" {
		var auth ingest.Authenticator
		if authProvider != nil {
			auth = authProvider
		} else {
			auth = ingest.NewConfigAuthenticator(cfg.Push.Observers)
		}
		pushSrv, err = ingest.NewPushServer(cfg.Push, frames, auth, log)
		if err != nil {
			log.Error("push endpoint init failed", "error", err)
			return 1
		}
		if cfg.Authorization.RenewalSocket != "" {
			pushSrv.SetRenewal(renewal.Client(cfg.Authorization.RenewalSocket))
		}
		pushSrv.SetReauthorization(cfg.Authorization.RecheckEvery, cfg.Authorization.CacheTTL)
		pushSrv.SetCollectorInstance(cfg.Collector.InstanceID)
		pushSrv.SetAdmissionGate(obs.Accepting)
		pushSrv.SetDelivery(readings.deliveries.report)
		evidenceVerifier, err := startManufacturers(ctx, cfg.ManufacturerAuthorities, log)
		if err != nil {
			log.Error("hardware trust init failed", "error", err)
			return 1
		}
		pushSrv.SetEvidenceVerifier(evidenceVerifier)
	}

	// Update control state (docs/esp32 UPDATE-OPERATIONS). Opened here, before
	// any data listener binds or pipeline goroutine starts: Open creates the state
	// directory and takes the instance lock, so a directory the daemon user
	// cannot write, an unreadable or corrupt state file, or a lock still held by
	// a predecessor draining under the supervisor must fail while the process
	// has accepted nothing — and through run()'s return, so every deferred
	// cleanup runs, never through os.Exit. -check-config probes the same
	// directory and file read-only (config.finalize), without the lock.
	updateManager, err := updates.Open(cfg.Updates)
	if err != nil {
		log.Error("update control state unavailable", "error", err)
		return 1
	}
	if updateManager != nil {
		defer updateManager.Close()
		updateManager.SetLogger(log)
		updateManager.SetHardwareVerification(cfg.ManufacturerAuthorities.Enabled())
	}

	// Bind every configured data listener before starting the historian or any producer.
	// A startup address conflict therefore accepts zero frames and needs no drain.
	// /healthz must reflect the data plane, not just listener liveness
	// — before these probes it stayed "ok" while every source was down or the
	// historian dropped every frame. The ingest probe is armed only when at
	// least one frame producer is configured: a deliberately source-less config
	// has no data plane to be stale.
	ingestConfigured := cfg.Push.Addr != ""
	for _, src := range cfg.Ingest {
		if !src.Disabled {
			ingestConfigured = true
			break
		}
	}
	if ingestConfigured {
		startAt := time.Now()
		obs.AddProbe("ingest", func() string {
			last := lastFrameNano.Load()
			if last == 0 {
				// Nothing ingested yet: allow the same window from process start
				// (sources dial with backoff; feeders reconnect on their own time).
				if age := time.Since(startAt); age > ingestStaleAfter {
					return fmt.Sprintf("no fresh frames ingested since start %s ago", age.Round(time.Second))
				}
				return ""
			}
			if age := time.Since(time.Unix(0, last)); age > ingestStaleAfter {
				return fmt.Sprintf("no fresh frames ingested for %s", age.Round(time.Second))
			}
			return ""
		})
	}
	var apiLn net.Listener
	if cfg.Serve.Addr != "" {
		apiLn, err = net.Listen("tcp", cfg.Serve.Addr)
		if err != nil {
			log.Error("v2 serve", "error", fmt.Errorf("v2 serve listen %s: %w", cfg.Serve.Addr, err))
			return 1
		}
		defer apiLn.Close()
	}
	var pushLn net.Listener
	if pushSrv != nil {
		pushLn, err = pushSrv.Listen()
		if err != nil {
			log.Error("push endpoint", "error", err)
			return 1
		}
		defer pushLn.Close()
	}

	// The TimescaleDB historian is optional (enabled by [store].dsn). It runs under
	// its own context, cancelled only after the decode loop has drained — so no frame
	// is lost at the decode→persist hop at shutdown.
	var historian *store.Store
	var evidence store.EvidencePolicy
	storeCtx, storeCancel := context.WithCancel(context.Background())
	storeDone := make(chan struct{})
	if cfg.Store.DSN != "" {
		// Evidence capture looks back only as far as raw retention keeps inputs.
		// config.finalize parsed and defaulted the interval; re-parsing the raw
		// string here is what once let an explicitly empty raw_retention pass
		// -check-config and fail startup after every listener was bound.
		rawRetention := cfg.Store.RawRetentionDuration
		evidence = evidencePolicy(rawRetention)
		historian, err = store.New(ctx, cfg.Store, log)
		if err != nil {
			log.Error("historian init failed — TimescaleDB is required when store.dsn is set", "error", err)
			storeCancel()
			return 1
		}
		// The drain gives up inside the plan's store phase, leaving the pool
		// close its reserve, instead of racing a constant against the share.
		historian.SetShutdownBudget(plan.store)
		historian.ObserveCapacity()
		go func() { defer close(storeDone); historian.Run(storeCtx) }()
		// surface persistent flush failure (the historian silently
		// dropping the forensic record) as a degraded /healthz.
		obs.AddProbe("historian", historian.Degraded)
		// with a historian present, GNF1 ACK is the durability
		// watermark — the feeder prunes its spool only for frames the store has
		// durably resolved (committed / dedup-proven / quarantined-unfixable).
		// Without a historian the tracker stays nil and push acks on receipt:
		// the explicit live-only mode, documented in wire.go's Ack contract.
		if pushSrv != nil {
			tracker := ingest.NewDurableTracker()
			pushSrv.SetDurableTracker(tracker)
			metrics.Gauge("durable_pending_records", "Received records awaiting durable resolution across retained sessions.", func() float64 { return float64(tracker.Pending()) })
			historian.SetDurableNotify(tracker.Resolved)
			// A disconnected observer's policy is kept for reconciliation as
			// long as anything it contributed is still retained.
			pushSrv.SetPolicyRetention(rawRetention)
		}
		log.Info("historian enabled")
	} else {
		close(storeDone)
	}
	warnOnRoleConnectionLimit(ctx, log, roleLimitedPools(authProvider, historian))

	stationManager := stationcontrol.New(cfg.Reception, func(c identity.ObserverContext, site reception.Site, now time.Time) reception.Expectation {
		// Public broadcasts or the station's own organization; never the all-source operator view.
		st := publicLive
		if c.OrganizationID != identity.UnassignedOrganization {
			if private, _, ok := audienceRegistry.Resolve(identity.Audience{Kind: identity.AudienceOrganization, ID: c.OrganizationID}); ok {
				st = private
			}
		}
		return st.ReceptionForecast(site, now)
	})
	if pushSrv != nil {
		for observer, profile := range cfg.Serve.PublicStations {
			if profile.Sensors {
				stationManager.RequestInitialSensors(observer)
			}
		}
		pushSrv.SetReception(stationManager)
		if len(cfg.Attention) > 0 {
			pushSrv.SetAttention(cfg.Attention.Lease)
		}
	}
	if historian != nil {
		restoreCtx, restoreCancel := context.WithTimeout(ctx, 30*time.Second)
		err = restoreReceptionPowerModels(restoreCtx, historian, cfg.Collector.InstanceID, stationManager, log)
		if err == nil {
			// Before ingest starts, so every band's first report finds its checkpoint.
			err = restoreAGCBaselines(restoreCtx, historian, cfg.Collector.InstanceID, live, agcEpochs(cfg), time.Now(), log)
		}
		restoreCancel()
		if err != nil {
			log.Error("station model restore failed", "error", err)
			storeCancel()
			<-storeDone
			return 1
		}
	}

	// Recheck after startup I/O, before starting dial, push, API or detection.
	// Close the guard only after the watcher and the entire drain have ended.
	if owner != nil {
		err = owner.Check(ctx)
	}
	if err == nil {
		err = interrupted(sigCh, fatalCh)
	}
	if err != nil {
		storeCancel()
		<-storeDone
		return activationExit(err, log)
	}
	var ownerLost atomic.Bool
	if owner != nil {
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			if err := owner.Watch(ctx); err != nil {
				ownerLost.Store(true)
				reportFatal("collector ownership", err)
			}
		}()
		defer func() { cancel(); <-watchDone }()
	}

	// ingestWG tracks only the frame producers (dial connectors + the authenticated
	// push server) so shutdown can wait for "nothing will ever send to frames again"
	// before closing it. decodeLoop's own completion (tracked in wg below)
	// depends on that closure, so producers must be waited on separately, and first.
	var ingestWG sync.WaitGroup
	ingestWG.Add(1)
	go func() { defer ingestWG.Done(); mgr.Run(ctx) }()

	var wg sync.WaitGroup
	if historian != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			receptionPowerModelLoop(ctx, historian, cfg.Collector.InstanceID, stationManager, log)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			agcBaselineLoop(ctx, historian, cfg.Collector.InstanceID, live, agcEpochs(cfg), log)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		decodeLoop(frames, live, publicLive, publicEventsLive, historian, log, &lastFrameNano, audienceRegistry, scopeController.Apply, stationManager)
	}()

	wg.Add(1)
	// Run the public projection first and the operator state last so legacy
	// process-wide gauges retain their all-source/operator meaning.
	go func() {
		defer wg.Done()
		stateLoop(ctx, cfg.State, audienceRegistry, publicEventsLive, publicLive, live)
	}()

	// The update manager was opened before any data listener bound (above); the push
	// endpoint only needs it before Serve, and the lifetime watch is a pipeline
	// goroutine like the rest.
	if updateManager != nil {
		if pushSrv != nil {
			pushSrv.SetUpdates(updateManager)
		}
		wg.Add(1)
		go func() { defer wg.Done(); updateManager.WatchLifetimes(ctx.Done(), log) }()
	}
	// The opt-in field report to the boards' manufacturer (docs/FLEET-REPORTS.md):
	// nothing is sent unless [fleet_report] url is set. It reads the operator
	// store, which every authenticated board frame reaches.
	if cfg.FleetReport.Enabled() {
		reporter := fleetreport.New(cfg.FleetReport, live, cfg.Collector.InstanceID, log)
		wg.Add(1)
		go func() { defer wg.Done(); reporter.Run(ctx) }()
	}
	// The native v2 read API (docs/OUTPUT.md) is optional (enabled by [serve].addr).
	// It serves the live feeds from RAM on a loopback listener behind a TLS front,
	// separate from the ingest write path and the metrics listener.
	var apiSrv *serve.Server
	var orbitCatalogue *orbitref.Catalogue
	if cfg.Serve.Addr != "" {
		// The events query API reads the historian; a true nil interface (not a typed nil
		// *store.Store) keeps the endpoints reporting "unavailable" when persistence is off.
		var eventStore serve.EventStore
		if historian != nil {
			eventStore = historian
		}
		serveState := publicLive
		serveSources := audience.PublicSources(cfg.Ingest)
		if cfg.Serve.Audience == "operator" {
			serveState = live
			serveSources = cfg.Ingest
		}
		apiSrv = serve.NewForAudience(cfg.Serve.Addr, serveState, eventStore, serveSources,
			cfg.Serve.RefreshFast, cfg.Serve.RefreshSlow, log, cfg.Serve.AudienceContext)
		apiSrv.SetAdmissionGate(obs.Accepting)
		apiSrv.SetPolicyEpochs(policyEpochs)
		if historian != nil {
			apiSrv.SetObserverHistory(historian, cfg.Collector.InstanceID)
			apiSrv.SetEventEvidence(historian)
		}
		if cfg.Serve.MapReference == nil || *cfg.Serve.MapReference {
			orbitCatalogue = orbitref.New(cfg.Serve.MapReferenceCache, cfg.State.LeapSeconds)
			apiSrv.SetMapReference(orbitCatalogue)
			wg.Add(1)
			go func() { defer wg.Done(); orbitCatalogue.Run(ctx, log) }()
		}
		apiSrv.SetReceptionControls(stationManager)
		if updateManager != nil {
			apiSrv.SetUpdates(updateManager)
		}
		scopeController.AttachServer(apiSrv)
		if readAuthorizer != nil {
			apiSrv.EnableAudienceSelection(readAuthorizer, audienceRegistry, cfg.Authorization.RecheckEvery)
			log.Info("authenticated read audience selection enabled", "static_principals", len(cfg.Serve.Principals))
		}
		wg.Add(1)
		var warm atomic.Bool
		obs.SetWarm(warm.Load)
		go func() {
			defer wg.Done()
			apiSrv.Run(ctx, func() bool { return !ingestConfigured || lastFrameNano.Load() != 0 }, func() { warm.Store(true) })
		}()
		go func() {
			if err := apiSrv.Start(apiLn); err != nil {
				log.Error("v2 serve", "error", err)
				reportFatal("v2 serve", err)
			}
		}()
		// Persist each served feed to the historian on a slow cadence — the replay/backfill
		// record (docs/OUTPUT.md §4). Only meaningful when the historian is on and the
		// cadence is non-zero ([serve].snapshot_interval; "0s" disables).
		if historian != nil && cfg.Serve.SnapshotEvery > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				snapshotLoop(ctx, apiSrv, historian, cfg.Serve.SnapshotEvery, log)
			}()
			log.Info("feed snapshots enabled", "interval", cfg.Serve.SnapshotEvery.String())
		}
	}

	// The authenticated GNF1 push endpoint (docs/DESIGN.md §1/§2) is the production
	// fleet ingest path: navfeeder edge feeders connect out to us over TLS and their
	// frames join the same decode stage as the dial connectors. Constructed/validated
	// above; only the run loop starts here.
	if pushSrv != nil {
		ingestWG.Add(1)
		go func() {
			defer ingestWG.Done()
			if err := pushSrv.Serve(ctx, pushLn); err != nil {
				log.Error("push endpoint", "error", err)
				reportFatal("push endpoint", err)
			}
		}()
		authSource := "config"
		if authProvider != nil {
			authSource = "database"
		}
		log.Info("push endpoint enabled", "addr", cfg.Push.Addr, "observers", len(cfg.Push.Observers), "authorization", authSource)
	}

	// Integrity DETECT: the debounced detector runs on a cadence over the same live
	// read model the feeds serve, persists confirmed events (firing pg_notify) and
	// pushes them to the SSE broker (docs/INTEGRITY.md, docs/OUTPUT.md §3).
	// publish the spoofing detector's coverage so that any dormancy is a
	// fact on the operational surface, not an implication — were wired < quorum,
	// spoofing_suspected could not fire, and an operator must be able to tell
	// that from "no spoofing observed".
	metrics.SpoofGatesWired.Set(float64(detect.WiredSpoofGates))
	metrics.SpoofGateQuorumGauge.Set(float64(detect.SpoofGateQuorum))
	if detect.WiredSpoofGates < detect.SpoofGateQuorum {
		log.Warn("spoofing_suspected detector is dormant: fewer independent physics domains wired than the fusion quorum requires",
			"wired", detect.WiredSpoofGates, "quorum", detect.SpoofGateQuorum)
	}
	// detectLoop/emitEvent take the eventWriter/eventPublisher interfaces, but
	// historian/apiSrv are concrete pointers that are nil when their config section is
	// off. A nil concrete pointer boxed into an interface is a non-nil interface, so the
	// `== nil` guards in emitEvent would never fire and the first confirmed event would
	// dereference a nil receiver. Convert to true interface nils here, exactly once, the
	// same pattern used for serve.EventStore above.
	ew := asEventWriter(historian, cfg.Collector.InstanceID)
	operatorPublisher, publicPublisher := fixedEventPublishers(apiSrv, cfg.Collector.InstanceID)
	wg.Add(1)
	go func() {
		defer wg.Done()
		detectLoop(ctx, live, detector, ew, operatorPublisher, policyEpochs, orbitCatalogue, log,
			(identity.Audience{Kind: identity.AudienceOperator, ID: cfg.Collector.InstanceID}).Key())
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		detectLoop(ctx, publicEventsLive, publicDetector, ew, publicPublisher, policyEpochs, orbitCatalogue, log, "public")
	}()
	if readAuthorizer != nil && historian != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scopedDetectLoop(ctx, audienceRegistry, ew, apiSrv, policyEpochs, orbitCatalogue, log)
		}()
	}
	if historian != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evidenceLoop(ctx, historian, cfg.Collector.InstanceID, evidence, log)
		}()
	}

	obs.SetPhase(server.Accepting)
	log.Info("ready", "ingest_sources", len(cfg.Ingest), "metrics_addr", cfg.Metrics.Addr, "serve_addr", cfg.Serve.Addr, "shards", cfg.State.Shards)
	if len(cfg.Ingest) == 0 {
		log.Warn("no ingest sources configured")
	}

	exitCode := awaitShutdown(obs, sigCh, control, fatalCh, log)

	// Ordered shutdown : cancel() stops every producer's accept/dial loop, but
	// decodeLoop must not race them to give up on a momentarily-empty frames channel —
	// a producer still mid-teardown (an in-flight connection handler, an in-flight
	// dial reconnect) can still send after that false-empty read, and those frames
	// would reach neither state nor the historian with no drop metric or log. Instead:
	// wait for ingestWG (every producer's own Run already waits out its in-flight
	// handlers before returning, so ingestWG.Wait() is a reliable "nothing can send to
	// frames again" signal), THEN close frames, THEN let decodeLoop range it to
	// closure — draining every already-enqueued frame with no race. Only close frames
	// once producers are confirmed done: closing while one might still send would
	// panic.
	// shutdown runs an explicit phase plan instead of letting one
	// deadline be consumed in order. Previously a single shutCtx covered producers,
	// then the whole pipeline, then the API — and only after all of that was the
	// historian even told to drain, on the same already-spent context. A slow
	// producer, a stalled decode, or an SSE client that never disconnects could
	// therefore leave the store no time at all, losing dial-mode frames
	// permanently, while the process still logged "graceful shutdown complete" and
	// returned success.
	cancel()
	var incomplete []string

	// Stop serving immediately and concurrently with the pipeline drain. New
	// API/SSE work must end early, and its teardown must never spend the
	// historian's reservation: Shutdown waits for in-flight requests, and an SSE
	// stream is in-flight until its client disconnects, so this phase is bounded
	// by a force-close.
	apiDone := make(chan struct{})
	go func() {
		defer close(apiDone)
		if apiSrv == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), plan.api)
		defer cancel()
		if err := apiSrv.Shutdown(ctx); err != nil {
			log.Warn("v2 serve did not stop within its shutdown phase; force-closing", "error", err)
			_ = apiSrv.Close()
		}
	}()

	// Pipeline phase, in dependency order: producers finish (every producer's Run
	// waits out its own in-flight handlers, so ingestWG is a reliable "nothing can
	// send to frames again" signal), then the queue closes, then decode drains it.
	pipelineCtx, pipelineCancel := context.WithTimeout(context.Background(), plan.pipeline)
	defer pipelineCancel()
	ingestDone := make(chan struct{})
	go func() { ingestWG.Wait(); close(ingestDone) }()
	select {
	case <-ingestDone:
		close(frames)
	case <-pipelineCtx.Done():
		// Closing while a producer might still send would panic, so the queue
		// stays open and decode below will not see closure either.
		incomplete = append(incomplete, "ingest producers")
		log.Warn("shutdown phase expired waiting for ingest producers; the frame queue stays open")
	}

	decodeDone := make(chan struct{})
	go func() { wg.Wait(); close(decodeDone) }()
	select {
	case <-decodeDone:
		log.Info("pipeline drained")
	case <-pipelineCtx.Done():
		incomplete = append(incomplete, "decode pipeline")
		log.Warn("shutdown phase expired draining the decode pipeline")
	}

	// Checkpoint the final in-memory pass accumulators after decode has consumed
	// every accepted RF sample and before closing the historian pool. The phase
	// has its own share of the plan: it is neither the historian's reservation
	// nor free time outside the bound.
	if ownerLost.Load() {
		// A replacement may already be restoring the last good checkpoint.
		// Never overwrite its station model after a known ownership loss.
		log.Warn("skipping final station checkpoints after ownership loss")
	} else if historian != nil {
		checkpointCtx, checkpointCancel := context.WithTimeout(context.Background(), plan.checkpoint)
		if err := saveReceptionPowerModels(checkpointCtx, historian, cfg.Collector.InstanceID, stationManager, true); err != nil {
			incomplete = append(incomplete, "reception power model checkpoint")
			log.Warn("final reception power model checkpoint failed", "error", err)
		}
		if err := saveAGCBaselines(checkpointCtx, historian, cfg.Collector.InstanceID, live, agcEpochs(cfg)); err != nil {
			incomplete = append(incomplete, "AGC baseline checkpoint")
			log.Warn("final AGC baseline checkpoint failed", "error", err)
		}
		checkpointCancel()
	}

	// The historian's reservation. It starts the moment decoding is done (or its
	// phase expired) and is a fresh budget, so nothing earlier and nothing later
	// can spend it — that reservation is the whole point of the plan.
	storeCancel() // historian drains its queue, flushes, closes the pool
	storeCtx, storeShutCancel := context.WithTimeout(context.Background(), plan.store)
	defer storeShutCancel()
	select {
	case <-storeDone:
	case <-storeCtx.Done():
		incomplete = append(incomplete, "historian drain")
		log.Warn("shutdown phase expired draining the historian; accepted frames may not be persisted")
	}

	// The serve teardown has had the pipeline, checkpoint and store phases to
	// complete — longer than its own phase, after which its goroutine already
	// force-closed the listener. Nothing more is waited for: a second wait
	// here would spend time the plan never allotted.
	select {
	case <-apiDone:
	default:
		incomplete = append(incomplete, "v2 serve shutdown")
		if apiSrv != nil {
			_ = apiSrv.Close()
		}
	}

	metricsCtx, metricsCancel := context.WithTimeout(context.Background(), plan.metrics)
	defer metricsCancel()
	if err := obs.Shutdown(metricsCtx); err != nil {
		incomplete = append(incomplete, "metrics server shutdown")
		log.Warn("metrics server shutdown", "error", err)
	}

	if len(incomplete) > 0 {
		// An incomplete shutdown is not a graceful one, and a service manager that
		// only reads the exit status must be able to tell the difference — even for
		// an otherwise normal signal.
		log.Error("shutdown incomplete", "phases", strings.Join(incomplete, ", "))
		if exitCode == 0 {
			exitCode = 1
		}
		return exitCode
	}
	log.Info("graceful shutdown complete")
	return exitCode
}

// shutdownPlan splits the configured shutdown bound into phases that cannot
// spend each other's time. The historian's share is the one that
// must be guaranteed: producers and decode feed it, and the API and metrics
// listeners are cleanup that must never delay it.
type shutdownPlan struct {
	pipeline   time.Duration // producers -> close frame queue -> finish decoding
	api        time.Duration // stop serving; force-closed when this expires
	checkpoint time.Duration // final reception-model and AGC-baseline checkpoints
	store      time.Duration // reserved persistence budget (drain + pool close)
	metrics    time.Duration
}

// The split is proportional so a deliberately small bound still gives every
// phase a real share rather than whatever the phase before it left over. The
// API phase overlaps the pipeline phase and is never waited for again, so the
// serial worst case is pipeline + checkpoint + store + metrics, which the
// shares below keep within the bound (cfg.ShutdownTimeout). The historian's
// drain budget is derived from the store share (store.DrainBudget), with a
// fixed slice of that share reserved for closing the pool.
func planShutdown(total time.Duration) shutdownPlan {
	if total <= 0 {
		total = 15 * time.Second
	}
	share := func(pct int64) time.Duration {
		d := time.Duration(int64(total) * pct / 100)
		if d <= 0 {
			d = time.Millisecond // never a zero-length phase
		}
		return d
	}
	return shutdownPlan{
		pipeline:   share(50),
		api:        share(15),
		checkpoint: share(8),
		store:      share(32),
		metrics:    share(10),
	}
}

// persistMsgType returns the msg_type to persist for f : a dial connector
// (ubx.go's scanUBX) never populates MsgType (leaves it 0), while the push path's
// feeder sets it via its own frame_type() mirror of NavType() -- so the identical
// GPS LNAV subframe historian-persists as msg_type=0 via one ingest mode and
// msg_type=0x10 via the other, splitting one frame type into two populations for
// queries/replay tooling. Backfilling from NavType() here (word-oriented frames
// only -- f.Words != nil -- so SBF/RTCM's own Bytes-frame message numbers are
// never overwritten) makes both paths agree without touching the wire.
func persistMsgType(f *ingest.RawFrame) int {
	if f.MsgType == 0 && f.Words != nil {
		return f.NavType()
	}
	return f.MsgType
}

type scopeController struct {
	registry         *audience.Registry
	publicEvents     *state.Store
	operatorDetector *detect.Detector
	publicDetector   *detect.Detector
	epochs           *audience.PolicyEpochs
	log              *slog.Logger

	mu     sync.RWMutex
	server *serve.Server
}

func (c *scopeController) AttachServer(server *serve.Server) {
	c.mu.Lock()
	c.server = server
	c.mu.Unlock()
}

// Apply is called from the ordered decode channel after every DATA record from
// the changed session. Whole-audience invalidation is conservative but sound:
// merged ephemeris/confidence/detector state cannot subtract one source exactly.
func (c *scopeController) Apply(revocation *ingest.ScopeRevocation) {
	if c == nil || revocation == nil || c.registry == nil {
		return
	}
	var affected []identity.Audience
	reset := func() []identity.Audience {
		affected = c.registry.ResetContext(revocation.Previous)
		for _, selected := range affected {
			switch selected.Kind {
			case identity.AudiencePublic:
				if c.publicEvents != nil {
					c.publicEvents.Reset()
				}
				if c.publicDetector != nil {
					c.publicDetector.Reset()
				}
			case identity.AudienceOperator:
				if c.operatorDetector != nil {
					c.operatorDetector.Reset()
				}
			}
		}
		return affected
	}
	var changed []string
	if c.epochs != nil {
		changed = c.epochs.ResetViews(revocation.ChangedAt, reset)
	} else {
		reset()
	}
	if len(affected) == 0 {
		return
	}
	c.mu.RLock()
	server := c.server
	c.mu.RUnlock()
	if server != nil {
		server.InvalidateAudiences(affected)
	}
	if c.log != nil {
		c.log.Warn("authorization scope changed; rebuilt affected audiences from post-change receipts",
			"observer", revocation.Previous.ObserverID, "audiences", changed,
			"previous_policy_revision", revocation.Previous.Publication.Revision)
	}
}

// decodeLoop folds every ingested frame into live state and, when the historian
// is enabled, enqueues the raw frame for the forensic record — persistence is
// independent of decode success, so a decoder bug never loses evidence. Each
// frame is applied with a per-frame recover so a decoder edge case drops one
// frame rather than crashing the process. It has no shutdown logic of its own
// : it simply ranges frames until the channel is closed, which the owner
// (run, above) does only after every producer has confirmed it will never send
// again — so every already-enqueued frame is applied with no drain race.
func decodeLoop(frames <-chan *ingest.RawFrame, live, publicLive, publicEventsLive *state.Store, historian *store.Store, log *slog.Logger, lastFrame *atomic.Int64, scoped *audience.Registry, revoke func(*ingest.ScopeRevocation), stations *stationcontrol.Manager) {
	lim := &panicLogLimiter{}
	apply := func(f *ingest.RawFrame) {
		// The recover is installed before anything else runs: a panic in the
		// scope-revocation path (registry reset, detector resets, epoch advance,
		// audience invalidation) drops that one marker, not the process. An
		// unrecovered panic on this goroutine is fatal to the whole daemon, and
		// the documented contract is that every frame goes through a
		// recover-wrapped apply.
		defer recoverDecodePanic(f, log, lim)
		if f == nil {
			return
		}
		if f.ScopeRevocation != nil {
			if revoke != nil {
				revoke(f.ScopeRevocation)
			}
			return
		}
		if historian != nil && f.Obs == nil { // navigation, board and RF inputs route to separate historian tables
			saved, quarantined := safeFrameForPersistence(f, log)
			historian.Enqueue(saved)
			if quarantined {
				return
			}
		}
		if f.QuarantineReason != "" || !f.Admission.Current() {
			return
		}
		// Persist first, then fence every live projection and detector from
		// backlog replay. Arrival time alone cannot make an old sample current.
		readings.deliveries.observe(f)
		now := time.Now()
		if reason := f.LiveRejection(now); reason != "" {
			metrics.LiveProjectionRejectedTotal.WithLabelValues(f.Source, reason).Inc()
			return
		}
		readings.delivery(f)
		if stations != nil && f.RF != nil && len(f.RF.Sats) != 0 {
			observations := make([]reception.PowerObservation, 0, len(f.RF.Sats))
			for _, sat := range f.RF.Sats {
				if sat.GnssID < 0 || sat.GnssID > 255 || sat.SvID < 0 || sat.SvID > 255 || sat.Cn0 < 0 || sat.Cn0 > 255 {
					continue
				}
				if sat.ElevDeg < 0 || sat.ElevDeg > 90 {
					continue
				}
				observations = append(observations, reception.PowerObservation{GNSS: uint8(sat.GnssID), SV: uint8(sat.SvID),
					Signal: reception.Satellite, CN0: uint8(sat.Cn0), Elevation: int16(sat.ElevDeg)})
			}
			stations.ObservePower(f.Source, f.Recv, observations)
		}
		recordReceiver(f)
		live.Apply(f)
		if scoped != nil {
			scoped.ApplyPrivate(f)
		}
		if f.Details != nil {
			publicLive.RecordPublicSensors(f)
		}
		publicLive.RecordPublicStation(f)
		if f.Solution != nil && f.Solution.PVT != nil && live.AcceptedMobileFix(f) {
			publicLive.RecordDerivedPosition(f)
		}
		if publicFrame, ok := audience.ProjectPublic(f); ok {
			publicLive.Apply(publicFrame)
		}
		if publicEventFrame, ok := audience.ProjectPublicEvents(f); ok {
			publicEventsLive.Apply(publicEventFrame)
		}
		lastFrame.Store(now.UnixNano())
	}
	for f := range frames {
		start := time.Now()
		apply(f)
		metrics.DecodeDuration.Observe(time.Since(start).Seconds())
	}
}

func policySignalStrings(signals []identity.Signal) []string {
	out := make([]string, len(signals))
	for i, signal := range signals {
		out[i] = fmt.Sprintf("%d:%d", signal.GnssID, signal.SigID)
	}
	return out
}

// panicLogEvery is the per-signal decode-panic log cadence : one full
// ERROR line per offending (gnssid, svid, sigid) per interval; recurrences
// within the interval increment DecodePanicsTotal silently.
const panicLogEvery = time.Minute

// panicLogLimiter rate-limits the decode-panic ERROR line per (gnssid, svid,
// sigid) : a decoder that panics on a specific bit pattern panics on
// every re-broadcast — the same SV every few seconds, for months — and per-frame
// ERROR logging both fills the logfile and buries the one line an operator
// needs. Only the LOG line is limited; the counter increments on every
// recurrence.
//
// the third key component is the SIGNAL id, not msg_type. sigid is what
// actually selects the panicking code path (decode dispatch is by gnssid+sigid,
// never by msg_type) and dispatch NARROWS it to ~10 values that reach any
// decoder — it is an unvalidated wire/receiver byte on arrival (not
// range-checked; the recover also wraps pre-dispatch work), whereas push-path
// msg_type is an unvalidated wire byte ranging over ~240 values. The honest bound
// is therefore 8 constellations × ≤256 SVs (svid is byte-wide — the ≤63 cap
// applies only to SBAS/QZSS/NavIC, see state.svIDInRange) × ~10 sigIds; entries
// are kept forever rather than evicted because that product is small and the map
// only ever grows on ACTUAL panics.
type panicLogLimiter struct {
	mu   sync.Mutex
	last map[[3]int]time.Time
	// kinds limits the line for frames that carry no satellite identity — RF,
	// board, solution and observables samples and scope-revocation markers —
	// per frame kind, since a systematically panicking telemetry path recurs at
	// sample rate just as a bad bit pattern recurs per re-broadcast.
	kinds map[string]time.Time
}

func (l *panicLogLimiter) allow(gnssid, svid, sigid int, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[[3]int]time.Time{}
	}
	k := [3]int{gnssid, svid, sigid}
	if t, ok := l.last[k]; ok && now.Sub(t) < panicLogEvery {
		return false
	}
	l.last[k] = now
	return true
}

func (l *panicLogLimiter) allowKind(kind string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.kinds == nil {
		l.kinds = map[string]time.Time{}
	}
	if t, ok := l.kinds[kind]; ok && now.Sub(t) < panicLogEvery {
		return false
	}
	l.kinds[kind] = now
	return true
}

// frameKind names what a frame carries, for the panic metric and log line:
// nav (broadcast navigation words), an rf, board, solution or obs sample,
// control (a scope-revocation marker), or none for a nil frame.
func frameKind(f *ingest.RawFrame) string {
	switch {
	case f == nil:
		return "none"
	case f.ScopeRevocation != nil:
		return "control"
	case f.Details != nil:
		return "board"
	case f.Solution != nil:
		return "solution"
	case f.RF != nil:
		return "rf"
	case f.Obs != nil:
		return "obs"
	default:
		return "nav"
	}
}

// frameSource names where a non-navigation frame came from for the panic log:
// its ingest source, or for a scope-revocation marker the observer whose scope
// changed.
func frameSource(f *ingest.RawFrame) string {
	switch {
	case f == nil:
		return ""
	case f.ScopeRevocation != nil && f.Source == "":
		return f.ScopeRevocation.Previous.ObserverID
	default:
		return f.Source
	}
}

// recoverDecodePanic is decodeLoop's per-frame recover; it must be
// deferred DIRECTLY (recover() is effective only in a directly-deferred
// function). The counter is the alertable signal — dashboards watching
// decode_errors_total/nav_crc_fail_total structurally never see panics — and
// the rate-limited log line carries the SV identity a debugger needs to
// reproduce the offending bit pattern from the historian's raw record.
func recoverDecodePanic(f *ingest.RawFrame, log *slog.Logger, lim *panicLogLimiter) {
	r := recover()
	if r == nil {
		return
	}
	kind := frameKind(f)
	if kind != "nav" {
		// Only a navigation frame has a constellation. An RF, board, solution or
		// observables sample and a scope-revocation marker carry the zero GnssID,
		// so counting them by it filed every such panic under GPS; they count
		// without a constellation and the line names the kind instead.
		metrics.DecodePanicsTotal.WithLabelValues("").Inc()
		if lim.allowKind(kind, time.Now()) {
			log.Error("decode panic recovered; frame dropped", "kind", kind,
				"source", frameSource(f), "recover", fmt.Sprint(r))
		}
		return
	}
	metrics.DecodePanicsTotal.WithLabelValues(fmt.Sprint(int(f.GnssID))).Inc()
	// keyed on sigid (the decode-dispatch key), not msg_type; the log line
	// still carries msg_type for the debugger.
	if lim.allow(int(f.GnssID), f.SvID, f.SigID, time.Now()) {
		log.Error("decode panic recovered; frame dropped", "kind", kind,
			"gnssid", int(f.GnssID), "svid", f.SvID, "sigid", f.SigID,
			"source", f.Source, "msg_type", f.MsgType, "recover", fmt.Sprint(r))
	}
}

// declaredCapabilities collects each station's declared tudorgps fingerprint (the signals its
// silicon can produce) from the dial sources and push observers, keyed by station id, for the
// capability-plausibility detector (docs/INTEGRITY.md §6). config.finalize enforces that a
// station is configured in one place only (a dial source or a push observer, never both),
// so the two loops below never write the same key. A database-authorized observer is not
// a config row and is not covered by that check.
func declaredCapabilities(cfg *config.Config) map[string][]state.CapSignal {
	out := map[string][]state.CapSignal{}
	add := func(id string, decl []config.Capability) {
		if len(decl) == 0 {
			return
		}
		sigs := make([]state.CapSignal, len(decl))
		for i, c := range decl {
			sigs[i] = state.CapSignal{Gnss: c.Gnss, Sig: c.Sig}
		}
		out[id] = sigs
	}
	for _, s := range cfg.Ingest {
		add(s.Name, s.CapDecl)
	}
	for _, o := range cfg.Push.Observers {
		add(o.Station, o.CapDecl)
	}
	return out
}

// declaredPublicCapabilities projects the server-owned declarations into the
// same source keys used by public state. Anonymous contributors collapse into
// one bucket, so their declared signal sets are unioned; private sources vanish.
func declaredPublicCapabilities(cfg *config.Config, eventsOnly bool) map[string][]state.CapSignal {
	sets := map[string]map[state.CapSignal]bool{}
	add := func(c identity.ObserverContext, decl []config.Capability) {
		c, err := c.Normalize()
		if err != nil || !c.PublicEligible() || len(decl) == 0 {
			return
		}
		if eventsOnly && c.Publication.EventVisibility == identity.EventsPrivate {
			return
		}
		id := c.ObserverID
		if c.Publication.AggregateUse == identity.AggregatePublicAnonymous {
			id = audience.AnonymousPublicSource
		}
		if sets[id] == nil {
			sets[id] = map[state.CapSignal]bool{}
		}
		for _, capability := range decl {
			sets[id][state.CapSignal{Gnss: capability.Gnss, Sig: capability.Sig}] = true
		}
	}
	for _, s := range cfg.Ingest {
		add(s.ObserverContext, s.CapDecl)
	}
	for _, o := range cfg.Push.Observers {
		add(o.ObserverContext, o.CapDecl)
	}
	out := make(map[string][]state.CapSignal, len(sets))
	for id, set := range sets {
		for sig := range set {
			out[id] = append(out[id], sig)
		}
	}
	return out
}

// snapshotLoop persists each served v2 feed's current body to the historian on the
// configured cadence — the light replay/backfill record (docs/OUTPUT.md §4), complementary
// to the raw-nav-frame hypertable. A write failure is logged and the loop continues: a
// missed snapshot never disrupts serving or ingest. It stops when ctx is cancelled, before
// the historian is closed in the ordered shutdown.
func snapshotLoop(ctx context.Context, api *serve.Server, historian *store.Store, every time.Duration, log *slog.Logger) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			now := time.Now()
			for _, snapshot := range api.SnapshotAllFeeds() {
				// Per-call deadline : ctx is cancel-only, so a hung DB connection
				// must not block this loop indefinitely on OS TCP timeouts.
				callCtx, cancel := context.WithTimeout(ctx, snapshotWriteTimeout)
				err := historian.WriteSnapshot(callCtx, now, snapshot.Audience.Key(), snapshot.Feed, snapshot.Body)
				cancel()
				if err != nil {
					if ctx.Err() != nil {
						return // shutting down: the historian context is going away
					}
					log.Warn("feed snapshot write failed", "audience", snapshot.Audience.Key(), "feed", snapshot.Feed, "error", err)
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

// snapshotWriteTimeout bounds each feed-snapshot write.
const snapshotWriteTimeout = 10 * time.Second

// detectInterval is the cadence at which the integrity detector samples live state.
// It is well under the 60 s debounce window, so a confirmed transition is caught
// promptly without the detector itself defining the confirmation delay.
const detectInterval = 15 * time.Second

// detectLoop samples the live read model on a cadence, folds it through the
// debounced detector, and routes each confirmed event to the historian (which
// assigns the id and fires pg_notify) and the SSE broker. Only durable events are
// published, so the database id is the sole replay cursor domain.
func detectLoop(ctx context.Context, live *state.Store, det *detect.Detector, historian eventWriter, api eventPublisher, epochs *audience.PolicyEpochs, reference *orbitref.Catalogue, log *slog.Logger, audienceKey ...string) {
	tick := time.NewTicker(detectInterval)
	defer tick.Stop()
	// regression fix/detector sampling and durable writes have separate owners. The
	// detector only appends to the bounded FIFO; a slow historian therefore cannot
	// stall the 15-second sampling cadence or let a newer transition bypass an older
	// queued one.
	writer := newEventPipeline(historian, api, log, audienceKey...)
	writer.epochs = epochs
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		writer.run(ctx)
	}()
	for {
		select {
		case <-tick.C:
			detectTick(live, det, writer, reference, log)
		case <-ctx.Done():
			// writer.run performs one bounded final flush with a fresh
			// context while run() deliberately keeps the historian alive.
			<-writerDone
			return
		}
	}
}

// detectTick runs one detector sample and emits its confirmed events. It is wrapped in
// a recover() : "the collector must never go down" — a panic in the detector or
// an event write must reconnect/skip this tick, not kill the detect goroutine (which has
// no supervisor within the process) and with it all integrity monitoring. Events already
// appended to the writer-owned FIFO remain visible if a later classification panics.
func detectTick(live *state.Store, det *detect.Detector, writer *eventPipeline, reference *orbitref.Catalogue, log *slog.Logger) {
	defer func() {
		if r := recover(); r != nil {
			metrics.EventWriteErrorsTotal.Inc()
			log.Error("detect tick panicked; skipping", "panic", r)
		}
	}()
	if strings.HasPrefix(writer.audience, string(identity.AudienceOperator)+":") {
		flushRFSeconds(time.Now())
	}
	generation := writer.policyGeneration()
	for _, e := range detectEvents(live, det, writer.audience, reference) {
		if pe := prepareAudienceEvent(writer.audience, e, writer.historian, log); pe != nil {
			pe.row.Audience = writer.audience
			pe.row.RedactionClass = writer.redactionClass
			pe.policyGeneration = generation
			writer.enqueue(*pe)
		}
	}
}

func detectEvents(live *state.Store, det *detect.Detector, audienceKey string, reference *orbitref.Catalogue) []detect.Event {
	return det.Sample(live.Generation, func(generation uint64) []detect.Event {
		now := time.Now()
		// the live-receiver count gates the per-SV silence classifier — from a
		// sub-constellation-footprint fleet, "unseen for an hour" is orbital mechanics,
		// not an outage.
		// the detector reads the UNFILTERED SBAS view (SBASDetect) so a dark
		// GEO stays classifiable after the served feed drops it — the sbas_lost event
		// has no input otherwise. The served /gnss feed keeps using FeedSBAS.
		svs := live.DecodedSVs(now)
		events := det.Tick(now, svs, live.SBASDetect(now), live.LiveReceivers(now))
		events = append(events, det.TickOrbitReference(now, referenceOrbitComparisons(
			reference, now, svs, live.AlmanacReferencePositions(now)))...)
		// Station-scoped PNT-defense events (jamming/RF, docs/DEFENSE-PNT.md) share the
		// debounce state machine and event pipeline, as do the station integrity events
		// (spoofing_suspected, station_assurance) evaluated from each station's checks.
		events = append(events, det.TickStations(now, live.FeedStationRF(now))...)
		events = append(events, det.TickIntegrity(now, live.FeedStationIntegrity(now))...)
		// Board health (rtc_backup, boot_loop) from each station's latest board report. Board reports
		// are private, so a public view has none and raises nothing here.
		events = append(events, det.TickBoards(now, live.FeedBoardHealth(now))...)
		if audienceKey != "public" {
			for _, tr := range live.DrainReceiverEventsAt(generation) {
				severity := detect.SevWarning
				if tr.After == "clear" {
					severity = detect.SevInfo
				} else if tr.Kind == "receiver_authenticity" || tr.Kind == "receiver_nav_status" || tr.After == "critical" {
					severity = detect.SevCritical
				}
				events = append(events, detect.Event{Time: tr.Time, SV: tr.Station, Type: tr.Kind, OldValue: tr.Before, NewValue: tr.After,
					Severity: severity, Message: strings.ReplaceAll(tr.Kind+" · "+tr.After, "_", " "),
					Params: map[string]any{"station": tr.Station, "detector": "receiver"}})
			}
		}
		// Station liveness (station_offline, regression fix/regression fix) reads the unfiltered
		// per-station age map — retained state, not the staleness-filtered RF view.
		// Private audiences see every input a station produces, so a station that
		// keeps reporting only board telemetry or receiver solutions still goes
		// offline when those stop; public views know only navigation and RF inputs,
		// exactly as the public observers row does.
		stationLastSeen := live.StationLastSeen(now)
		if audienceKey == "public" {
			stationLastSeen = live.ReceiverLastSeen(now)
		}
		capabilityReports := live.FeedCapabilityReports(now)
		if audienceKey == "public" {
			// Anonymous/redacted contributors may affect satellite-level public
			// detection, but the synthetic bucket must never become a station event.
			delete(stationLastSeen, audience.AnonymousPublicSource)
			delete(capabilityReports, audience.AnonymousPublicSource)
		}
		events = append(events, det.TickStationLiveness(now, stationLastSeen)...)
		// Capability plausibility: a demonstrated signal gone silent, or a signal the
		// node's silicon can't produce (docs/INTEGRITY.md §6, CONSTELLATIONS §7).
		events = append(events, det.TickCapabilities(now, capabilityReports)...)
		return events
	})
}

// referenceOrbitComparisons evaluates the independent orbit and the receiver's
// decoded broadcast position at the identical epoch. A nil/delayed catalogue,
// a missing SV, or an orbit outside its fit window yields no classification;
// detector state then holds rather than inventing either an alarm or recovery.
func referenceOrbitComparisons(reference *orbitref.Catalogue, now time.Time, svs map[string]state.FeedSV, almanacs []state.AlmanacReferencePosition) map[string]detect.OrbitReferenceComparison {
	comparisons := make(map[string]detect.OrbitReferenceComparison)
	if reference == nil {
		return comparisons
	}
	for subject, sv := range svs {
		if sv.XM == nil || sv.YM == nil || sv.ZM == nil || sv.PosAtUnixNs == 0 {
			continue
		}
		positionAt := time.Unix(0, sv.PosAtUnixNs)
		independent, ok := reference.CurrentPosition(sv.Name, now, positionAt)
		if !ok || independent.Position == nil || independent.GNSS != sv.GnssID {
			continue
		}
		dx := *sv.XM - independent.Position[0]
		dy := *sv.YM - independent.Position[1]
		dz := *sv.ZM - independent.Position[2]
		delta := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if math.IsNaN(delta) || math.IsInf(delta, 0) {
			continue
		}
		comparisons[subject] = detect.OrbitReferenceComparison{
			Name: sv.Name, GNSSID: sv.GnssID, SigID: sv.SigID, DeltaM: delta,
			Conf: sv.Conf, ConfWeighted: sv.ConfWeighted,
			PositionAt: positionAt, ReferenceEpoch: independent.Epoch,
			ReferenceSource: independent.Source,
		}
	}
	for _, almanac := range almanacs {
		independent, ok := reference.CurrentPosition(almanac.Name, now, almanac.At)
		if !ok || independent.Position == nil || independent.GNSS != almanac.GNSSID {
			continue
		}
		dx := almanac.Position[0] - independent.Position[0]
		dy := almanac.Position[1] - independent.Position[1]
		dz := almanac.Position[2] - independent.Position[2]
		delta := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if math.IsNaN(delta) || math.IsInf(delta, 0) {
			continue
		}
		comparisons[almanac.Name] = detect.OrbitReferenceComparison{
			Name: almanac.Name, GNSSID: almanac.GNSSID, DeltaM: delta,
			PositionAt: almanac.At, ReferenceEpoch: independent.Epoch,
			ReferenceSource: independent.Source, PositionSource: "almanac",
		}
	}
	return comparisons
}

func detectEventsSafely(live *state.Store, det *detect.Detector, audienceKey string, reference *orbitref.Catalogue, log *slog.Logger) (events []detect.Event) {
	defer func() {
		if recovered := recover(); recovered != nil {
			metrics.EventWriteErrorsTotal.Inc()
			log.Error("scoped detect tick panicked; skipping", "audience", audienceKey, "panic", recovered)
			events = nil
		}
	}()
	return detectEvents(live, det, audienceKey, reference)
}

type scopedEventPublisher struct {
	server   *serve.Server
	audience identity.Audience
}

func (p scopedEventPublisher) PublishEvent(event serve.EventMsg) {
	p.server.PublishEventForAudience(p.audience, event)
}

// Every selectable fixed audience has its own publisher, regardless of which
// audience is configured as the default route.
func fixedEventPublishers(api *serve.Server, collector string) (operator, public eventPublisher) {
	if api == nil {
		return nil, nil
	}
	return scopedEventPublisher{server: api, audience: identity.Audience{Kind: identity.AudienceOperator, ID: collector}},
		scopedEventPublisher{server: api, audience: identity.Audience{Kind: identity.AudiencePublic}}
}

// scopedDetectLoop gives each organization/collection an independent detector
// state machine and durable audience cursor. Writer goroutines are allocated
// lazily only after a view confirms its first event.
func scopedDetectLoop(ctx context.Context, registry *audience.Registry, historian eventWriter, api *serve.Server, epochs *audience.PolicyEpochs, reference *orbitref.Catalogue, log *slog.Logger) {
	tick := time.NewTicker(detectInterval)
	defer tick.Stop()
	type scopedState struct {
		detector *detect.Detector
		writer   *eventPipeline
		done     chan struct{}
		audience identity.Audience
	}
	states := make(map[string]*scopedState)
	for {
		select {
		case <-tick.C:
			for _, view := range registry.Views() {
				if view.Audience.Kind != identity.AudienceOrganization && view.Audience.Kind != identity.AudienceCollection {
					continue
				}
				key := view.Audience.Key()
				scoped := states[key]
				if scoped == nil {
					scoped = &scopedState{detector: detect.New(0), audience: view.Audience}
					states[key] = scoped
				}
				policyGeneration, _ := epochs.Current(key)
				events := detectEventsSafely(view.Store, scoped.detector, key, reference, log)
				if len(events) == 0 {
					continue
				}
				if scoped.writer == nil {
					var publisher eventPublisher
					if api != nil {
						publisher = scopedEventPublisher{server: api, audience: scoped.audience}
					}
					scoped.writer = newEventPipeline(historian, publisher, log, key)
					scoped.writer.epochs = epochs
					scoped.done = make(chan struct{})
					go func(state *scopedState) {
						defer close(state.done)
						state.writer.run(ctx)
					}(scoped)
				}
				for _, event := range events {
					if pending := prepareAudienceEvent(key, event, scoped.writer.historian, log); pending != nil {
						pending.row.Audience = key
						pending.row.RedactionClass = "private"
						pending.policyGeneration = policyGeneration
						scoped.writer.enqueue(*pending)
					}
				}
			}
		case <-ctx.Done():
			for _, scoped := range states {
				if scoped.done != nil {
					<-scoped.done
				}
			}
			return
		}
	}
}

// emitEvent persists one integrity event (if the historian is enabled) and pushes it
// to the SSE broker, tagging metrics. The historian-assigned id is the only SSE
// cursor: a non-durable event is logged/metriced but deliberately unavailable to
// SSE rather than receiving an id PostgreSQL may later allocate.
type eventWriter interface {
	WriteEvent(context.Context, store.EventRow) (int64, error)
}
type eventPublisher interface{ PublishEvent(serve.EventMsg) }

type generationPublisher struct {
	publisher  eventPublisher
	generation uint64
}

func (p generationPublisher) PublishEvent(e serve.EventMsg) {
	e.PolicyGeneration, e.GenerationSet = p.generation, true
	p.publisher.PublishEvent(e)
}

// asEventWriter / asEventPublisher convert the concrete historian/serve pointers to
// their interface types at the run() boundary, returning a true interface nil when the
// pointer is nil. Without this explicit conversion, a nil *store.Store boxed
// into an eventWriter would be a non-nil interface and defeat emitEvent's nil guard,
// crashing the daemon on the first confirmed event in any persist-less/serve-less config.
// asEventWriter stamps every event with the collector that confirmed it, so
// evidence capture finds its own events when several collectors share a database.
func asEventWriter(s *store.Store, collectorID string) eventWriter {
	if s == nil {
		return nil
	}
	return collectorEventWriter{store: s, collector: collectorID}
}

type collectorEventWriter struct {
	store     *store.Store
	collector string
}

func (w collectorEventWriter) WriteEvent(ctx context.Context, e store.EventRow) (int64, error) {
	e.CollectorInstanceID = w.collector
	return w.store.WriteEvent(ctx, e)
}

func asEventPublisher(s *serve.Server) eventPublisher {
	if s == nil {
		return nil
	}
	return s
}

// eventRetry bounds the per-call WriteEvent retry (mirrors store.flushRetry): confirmed
// integrity events are the low-rate, individually-meaningful namesake artifact, so a
// transient DB error gets a few bounded attempts under a per-call timeout rather than the
// single un-timeout'd shot that could silently drop a confirmed transition forever
// . A var so tests can shrink the timing.
type eventRetry struct {
	attempts  int
	backoff   time.Duration
	perCallTO time.Duration
}

var defaultEventRetry = eventRetry{attempts: 3, backoff: 250 * time.Millisecond, perCallTO: 10 * time.Second}

// eventFinalFlushTimeout is one shared shutdown budget, deliberately shorter than the
// daemon's default 15-second ShutdownTimeout. It is a var so the hard-down test does not
// have to spend five seconds proving the bound.
var eventFinalFlushTimeout = 5 * time.Second

// eventPendingMax bounds the in-RAM re-attempt queue so a persistent DB outage cannot grow
// it without limit : when full, the oldest queued event is dropped (counted, logged
// loudly) rather than OOMing the process.
const eventPendingMax = 256

// pendingEvent is a confirmed event whose durable write has not yet succeeded, held for
// re-attempt on a later detector tick. row is the fully-built insert; ev carries the
// already-sanitized fields the SSE publish needs once the id is assigned.
type pendingEvent struct {
	row              store.EventRow
	ev               detect.Event
	policyGeneration uint64
}

// eventPipeline owns the ordered durable-write queue. The detector only holds mu long
// enough to append, so database latency never delays sampling. pending[0] stays in the
// slice while it is being written; enqueue therefore knows not to discard that in-flight
// item when applying the established oldest-drop policy at capacity.
type eventPipeline struct {
	mu             sync.Mutex
	pending        []pendingEvent
	writing        bool
	wake           chan struct{}
	historian      eventWriter
	publisher      eventPublisher
	log            *slog.Logger
	audience       string
	redactionClass string
	epochs         *audience.PolicyEpochs
}

func (p *eventPipeline) policyGeneration() uint64 {
	if p.epochs == nil {
		return 0
	}
	generation, _ := p.epochs.Current(p.audience)
	return generation
}

func (p *eventPipeline) generationCurrent(generation uint64) bool {
	return p.epochs == nil || p.policyGeneration() == generation
}

func newEventPipeline(historian eventWriter, publisher eventPublisher, log *slog.Logger, audienceKey ...string) *eventPipeline {
	audienceKeyValue := "operator:local"
	redactionClass := "private"
	if len(audienceKey) > 0 && audienceKey[0] != "" {
		audienceKeyValue = audienceKey[0]
	}
	if audienceKeyValue == "public" {
		redactionClass = "public_policy_filtered"
	}
	return &eventPipeline{
		pending:        make([]pendingEvent, 0, eventPendingMax),
		wake:           make(chan struct{}, 1),
		historian:      historian,
		publisher:      publisher,
		log:            log,
		audience:       audienceKeyValue,
		redactionClass: redactionClass,
	}
}

// enqueue preserves global detection order. At capacity it keeps an item currently in a
// database call and drops the oldest waiting item; otherwise it drops the oldest item,
// matching bounded-queue accounting without racing the writer.
func (p *eventPipeline) enqueue(pe pendingEvent) {
	if p.epochs != nil && !p.epochs.AdmitEvent(p.audience, pe.policyGeneration, pe.row.Time) {
		return
	}
	if pe.row.Audience == "" {
		pe.row.Audience = p.audience
	}
	if pe.row.RedactionClass == "" {
		pe.row.RedactionClass = p.redactionClass
	}
	p.mu.Lock()
	if len(p.pending) >= eventPendingMax {
		dropAt := 0
		if p.writing {
			dropAt = 1
		}
		dropped := p.pending[dropAt]
		copy(p.pending[dropAt:], p.pending[dropAt+1:])
		p.pending = p.pending[:len(p.pending)-1]
		metrics.EventWriteErrorsTotal.Inc()
		p.log.Error("integrity event re-attempt queue full; dropping oldest confirmed event",
			"dropped_sv", dropped.ev.SV, "dropped_type", dropped.ev.Type, "queue_max", eventPendingMax)
	}
	p.pending = append(p.pending, pe)
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *eventPipeline) head() (pendingEvent, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pending) == 0 {
		return pendingEvent{}, false
	}
	p.writing = true
	return p.pending[0], true
}

func (p *eventPipeline) finishHead(remove bool) {
	p.mu.Lock()
	if remove && len(p.pending) > 0 {
		copy(p.pending, p.pending[1:])
		p.pending = p.pending[:len(p.pending)-1]
	}
	p.writing = false
	p.mu.Unlock()
}

func (p *eventPipeline) len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pending)
}

// run writes one FIFO head at a time. A panic from an EventStore implementation or
// publisher is contained here; because the head is removed only after a normal
// successful return, the queue remains exactly ordered and contains no alias-created
// duplicates after recovery.
func (p *eventPipeline) run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			p.flushFinal()
			return
		}
		pe, ok := p.head()
		if !ok {
			select {
			case <-p.wake:
			case <-ctx.Done():
			}
			continue
		}
		ok = p.writeSafely(ctx, pe, defaultEventRetry, true)
		p.finishHead(ok)
		if ok {
			continue
		}
		select {
		case <-time.After(defaultEventRetry.backoff):
		case <-ctx.Done():
		}
	}
}

func (p *eventPipeline) writeSafely(ctx context.Context, pe pendingEvent, retry eventRetry, queued bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			metrics.EventWriteErrorsTotal.Inc()
			p.log.Error("integrity event writer panicked; event retained", "type", pe.ev.Type, "sv", pe.ev.SV, "panic", r)
			ok = false
		}
	}()
	publisher := p.publisher
	if publisher != nil {
		publisher = generationPublisher{publisher: publisher, generation: pe.policyGeneration}
	}
	guard := func() bool { return p.generationCurrent(pe.policyGeneration) }
	return writeAndPublishRetry(ctx, pe.row, pe.ev, p.historian, publisher, p.log, retry, queued, guard)
}

// flushFinal uses a fresh shared deadline because the detector's parent context is already
// cancelled. Every queued event gets at most one final call; failures are removed, counted
// by writeAndPublishRetry, and summarized loudly before the writer returns.
func (p *eventPipeline) flushFinal() {
	if p.len() == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), eventFinalFlushTimeout)
	defer cancel()
	retry := eventRetry{attempts: 1, perCallTO: eventFinalFlushTimeout}
	dropped := 0
	for {
		pe, ok := p.head()
		if !ok {
			break
		}
		if !p.writeSafely(ctx, pe, retry, false) {
			dropped++
		}
		// A final attempt is final whether it succeeds or fails.
		p.finishHead(true)
	}
	if dropped > 0 {
		p.log.Error("dropping confirmed integrity events after final shutdown flush", "count", dropped)
	}
}

// emitEvent counts, sanitizes and marshals one confirmed event (exactly once), then makes
// the first durable-write+publish attempt. It returns a *pendingEvent when the write failed
// after its bounded retry and the caller should re-attempt on a later tick; nil when the
// event was published, permanently non-durable (no historian), or otherwise complete.
func emitEvent(ctx context.Context, e detect.Event, historian eventWriter, api eventPublisher, log *slog.Logger) *pendingEvent {
	pe := prepareEvent(e, historian, log)
	if pe == nil {
		return nil
	}
	if writeAndPublish(ctx, pe.row, pe.ev, historian, api, log) {
		return nil
	}
	return pe
}

// prepareEvent performs the once-per-confirmation work before the event enters the FIFO.
// Retries only see the returned immutable row/event pair and never touch EventsTotal.
func prepareEvent(e detect.Event, historian eventWriter, log *slog.Logger) *pendingEvent {
	return prepareAudienceEvent("operator:local", e, historian, log)
}

// The operator detector sees the entire fleet. Other views have independent
// policy, timing and durable cursors and must never multiply fleet metrics.
func prepareAudienceEvent(key string, e detect.Event, historian eventWriter, log *slog.Logger) *pendingEvent {
	if strings.HasPrefix(key, string(identity.AudienceOperator)+":") {
		metrics.EventsTotal.WithLabelValues(e.Type, fmt.Sprint(e.Severity)).Inc()
		if e.Type == "receiver_interference" {
			receiverReports.WithLabelValues(e.SV, "transition", e.NewValue).Inc()
		}
	}

	// Params is a map of ephemeris-derived float64s, and encoding/json fails
	// the whole document on NaN/±Inf -- sanitize once here, the single production
	// EventMsg/EventRow construction point, so neither the historian write nor the
	// SSE publish below can silently drop the event over one bad value.
	e.Params = sanitizeEventParams(e.Params)

	var rawJSON []byte
	if len(e.Params) > 0 {
		b, err := json.Marshal(e.Params)
		if err != nil {
			log.Error("event params marshal failed", "type", e.Type, "sv", e.SV, "error", err)
		} else {
			rawJSON = b
		}
	}

	if historian == nil {
		log.Warn("integrity event is not publishable without durable historian", "sv", e.SV, "type", e.Type)
		return nil
	}
	row := store.EventRow{
		Time: e.Time, SV: e.SV, Type: e.Type, OldValue: e.OldValue,
		NewValue: e.NewValue, Severity: e.Severity, Message: e.Message, Raw: rawJSON,
		DedupeKey: newEventDedupeKey(),
	}
	return &pendingEvent{row: row, ev: e}
}

// newEventDedupeKey mints the regression fix idempotency identity for one confirmed
// transition. It is generated HERE — once, before the first write attempt — and
// carried unchanged in the immutable pendingEvent row, so every retry of the
// same confirmation presents the same key and the store's (time, dedupe_key)
// upsert returns the already-committed id instead of inserting a duplicate.
// Random rather than content-derived: a content hash (type/sv/values/time)
// would collide two legitimately identical transitions if a detector ever
// confirmed them at the same timestamp, and the review's requirement is only
// that the key be stable across retries of ONE confirmation. crypto/rand.Read
// never returns an error (its Go 1.24+ contract; it crashes on entropy
// failure, which is unreachable on supported platforms).
func newEventDedupeKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// writeAndPublish makes the durable write (bounded retry under a per-call timeout) and, on
// success, publishes to SSE with the assigned id — the durable-id contract (commit 93a21a9):
// SSE only ever carries a real DB id. Returns true on success, false when every attempt
// failed and the event must remain queued. It does NOT touch EventsTotal, so a retry never
// double-counts the event.
func writeAndPublish(ctx context.Context, row store.EventRow, e detect.Event, historian eventWriter, api eventPublisher, log *slog.Logger) bool {
	return writeAndPublishRetry(ctx, row, e, historian, api, log, defaultEventRetry, true, nil)
}

func writeAndPublishRetry(ctx context.Context, row store.EventRow, e detect.Event, historian eventWriter, api eventPublisher, log *slog.Logger, retry eventRetry, queued bool, authorized func() bool) bool {
	if authorized != nil && !authorized() {
		log.Warn("dropping integrity event invalidated by an audience policy transition",
			"audience", row.Audience, "type", e.Type, "sv", e.SV)
		return true
	}
	id, err := writeEventRetry(ctx, historian, row, retry, log, authorized)
	if err != nil {
		if queued && ctx.Err() != nil {
			// Shutdown interrupted the write; the database did not fail it. The
			// event stays queued and flushFinal re-attempts it on a fresh context,
			// and flushFinal's own accounting reports the ones genuinely dropped.
			// Counting it here made every restart that caught a write in flight
			// a false persistence failure on the error counter and in the log.
			log.Info("integrity event write interrupted by shutdown; deferred to the final flush",
				"type", e.Type, "sv", e.SV)
			return false
		}
		metrics.EventWriteErrorsTotal.Inc()
		msg := "persist integrity event failed during final shutdown flush"
		if queued {
			msg = "persist integrity event failed after retries; retained for re-attempt"
		}
		log.Error(msg, "type", e.Type, "sv", e.SV, "error", err)
		return false
	}
	if authorized != nil && !authorized() {
		// The write may have committed while the policy changed. Historical reads
		// are clamped to the new epoch; do not put the stale event back into SSE.
		log.Warn("withholding committed integrity event after an audience policy transition",
			"audience", row.Audience, "id", id, "type", e.Type, "sv", e.SV)
		return true
	}
	log.Info("integrity event", "id", id, "audience", row.Audience, "sv", e.SV, "type", e.Type,
		"severity", e.Severity, "old", e.OldValue, "new", e.NewValue)

	if api != nil {
		api.PublishEvent(serve.EventMsg{
			ID: id, Time: e.Time.UTC().Format(time.RFC3339), SV: e.SV, Type: e.Type,
			OldValue: e.OldValue, NewValue: e.NewValue, Severity: e.Severity,
			Message: e.Message, Params: e.Params,
		})
	}
	return true
}

// writeEventRetry does a bounded WriteEvent retry, each attempt under its own timeout.
// main's ctx is cancel-only (no statement timeout), so a silently-hung DB connection would
// otherwise block the whole detect loop for minutes on OS TCP timeouts; the per-call
// deadline bounds it. Returns immediately if ctx is cancelled (shutdown).
func writeEventRetry(ctx context.Context, historian eventWriter, row store.EventRow, r eventRetry, log *slog.Logger, authorized func() bool) (int64, error) {
	var lastErr error
	for attempt := 0; attempt < r.attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(r.backoff):
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		if authorized != nil && !authorized() {
			return 0, nil // The caller rechecks before publication.
		}
		callCtx, cancel := context.WithTimeout(ctx, r.perCallTO)
		id, err := historian.WriteEvent(callCtx, row)
		cancel()
		if err == nil {
			return id, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		log.Warn("write integrity event attempt failed", "attempt", attempt+1, "type", row.Type, "sv", row.SV, "error", err)
	}
	return 0, lastErr
}

// sanitizeEventParams replaces any non-finite float64 (NaN/±Inf) in params with its
// string representation ("NaN", "+Inf", "-Inf") so json.Marshal can never fail on it
// . encoding/json fails the whole document on a non-finite float; without
// this, one such value in an event's params silently drops the event from both the
// SSE stream (whose id is still consumed, so Last-Event-ID replay can't recover it)
// and the persisted historian row (no params at all, no log, no metric). Returns
// params unchanged (same map) when nothing needs sanitizing, to avoid an allocation
// on the common path.
// sanitizeEventParams makes an event's params object JSON-safe at EVERY depth
// before it is written to history or published.
//
// It used to inspect only top-level float64 values, but Params is a generic
// nested map[string]any: a non-finite number one level down, or a value of a
// type encoding/json cannot marshal, still failed the whole document. That
// mattered because the SSE broker treated a marshal failure as successful
// delivery — the event kept its place in the durable and broker sequences but
// emitted no bytes, so a later event advanced the client's cursor across it with
// no replay-gap and no disconnect. Fixing the broker is the barrier; this is the
// gate that stops such a value from entering history in the first place.
//
// Invalid values are rendered as text rather than dropped: an event is a
// confirmed integrity transition, so publishing it with one readable "NaN" is
// strictly better than losing the transition. The whole map is returned
// unchanged when nothing needed normalizing, so the common path allocates nothing.
func sanitizeEventParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return params
	}
	cleaned, dirty := sanitizeParamsMap(params)
	if !dirty {
		return params
	}
	return cleaned
}

func sanitizeParamsMap(in map[string]any) (map[string]any, bool) {
	var dirty bool
	out := make(map[string]any, len(in))
	for k, v := range in {
		cv, changed := sanitizeParamValue(v)
		dirty = dirty || changed
		out[k] = cv
	}
	return out, dirty
}

func sanitizeParamValue(v any) (any, bool) {
	switch t := v.(type) {
	case nil, bool, string, json.Number,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64:
		return v, false
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return fmt.Sprint(t), true // "NaN", "+Inf", "-Inf"
		}
		return v, false
	case float32:
		f := float64(t)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Sprint(f), true
		}
		return v, false
	case map[string]any:
		return sanitizeParamsMap(t)
	case []any:
		var dirty bool
		out := make([]any, len(t))
		for i, elem := range t {
			cv, changed := sanitizeParamValue(elem)
			dirty = dirty || changed
			out[i] = cv
		}
		if !dirty {
			return v, false
		}
		return out, true
	default:
		// An unrecognized dynamic type from a future detector. Ask the encoder
		// directly rather than guessing: a channel, func, complex number or a
		// struct with an unmarshalable field would otherwise poison the sequence.
		if _, err := json.Marshal(v); err != nil {
			return fmt.Sprint(v), true
		}
		return v, false
	}
}

// expireTickFor derives the SV-expiry sweep cadence from the configured TTL
// : min(30 s, ttl/2), floored at 1 s. The default 2 h TTL keeps the
// established 30 s sweep; a fast-expiry configuration (a short sv_ttl in a test
// deployment — parseDurPositive accepts any positive duration) previously
// quantized silently to the unrelated 30 s constant, holding SVs up to 30 s
// past their TTL. ttl/2 keeps the worst-case overshoot at half the TTL.
func expireTickFor(ttl time.Duration) time.Duration {
	tick := ttl / 2
	if tick > 30*time.Second {
		tick = 30 * time.Second
	}
	if tick < time.Second {
		tick = time.Second
	}
	return tick
}

// newDebugStateHandler builds the /debug/state handler: the regression fix loopback-peer
// gate plus the regression fix marshal-before-status body. It is a package-level
// constructor rather than a closure inside run() so the security gate — the sole
// control keeping a full live-state + source-name dump off a deliberately
// non-loopback metrics bind — is directly testable.
func newDebugStateHandler(live *state.Store, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// /debug/state dumps full live state + source names. Even when
		// [metrics].addr is deliberately bound non-loopback (remote Prometheus),
		// this endpoint stays loopback-only — a reverse proxy on this host still
		// reaches it (its upstream connection originates from loopback). The gate
		// reads ONLY the transport peer: X-Forwarded-For and friends are attacker-
		// settable headers and are deliberately never consulted.
		if !isLoopbackPeer(r.RemoteAddr) {
			http.Error(w, "forbidden: /debug/state is loopback-only", http.StatusForbidden)
			return
		}
		// marshal to a buffer BEFORE committing a status, so an encode
		// failure is a clean 500 + log instead of a silently truncated 200.
		// Defense-in-depth: every float in SVEntry is finite-gated (snapshot.go),
		// so this branch is unreachable today — kept so a future field can never
		// reintroduce the truncation mode.
		b, err := json.Marshal(live.Snapshot(time.Now()))
		if err != nil {
			log.Error("debug/state marshal failed", "error", err)
			http.Error(w, "encode failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b) // a mid-write client disconnect is the client's problem
	}
}

// isLoopbackPeer reports whether an http.Request.RemoteAddr is a loopback
// address. RemoteAddr is always host:port from net/http; anything
// unparsable is treated as non-loopback (deny).
func isLoopbackPeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func printConfigSummary(cfg *config.Config) {
	fmt.Println("Configuration valid.")
	fmt.Printf("  collector realm: %s\n", cfg.Collector.InstanceID)
	fmt.Printf("  collector node:  %s (standby=%t, database guard=%t)\n", collectorNode(cfg.Collector), cfg.Collector.Standby, cfg.Store.DSN != "")
	fmt.Printf("  metrics addr:   %s\n", cfg.Metrics.Addr)
	serveAddr := cfg.Serve.Addr
	if serveAddr == "" {
		serveAddr = "(disabled)"
	}
	fmt.Printf("  serve addr:     %s\n", serveAddr)
	fmt.Printf("  serve audience: %s\n", cfg.Serve.Audience)
	pushAddr := cfg.Push.Addr
	if pushAddr == "" {
		pushAddr = "(disabled)"
	}
	fmt.Printf("  push addr:      %s (%d observers)\n", pushAddr, len(cfg.Push.Observers))
	authSource := "config bootstrap"
	if cfg.Authorization.DSN != "" {
		authSource = fmt.Sprintf("database (TTL %s, recheck %s)", cfg.Authorization.CacheTTL, cfg.Authorization.RecheckEvery)
	}
	fmt.Printf("  authorization:  %s\n", authSource)
	hardwareTrust := "(disabled: evidence is answered unconfigured)"
	if cfg.ManufacturerAuthorities.Enabled() {
		hardwareTrust = fmt.Sprintf("%d scoped manufacturer authorities", len(cfg.ManufacturerAuthorities))
	}
	fmt.Printf("  hardware trust: %s\n", hardwareTrust)
	fmt.Printf("  log:            %s / %s\n", cfg.Logging.Level, cfg.Logging.Format)
	fmt.Printf("  state shards:   %d\n", cfg.State.Shards)
	fmt.Printf("  sv ttl:         %s\n", cfg.State.SVTTL)
	fmt.Printf("  ingest sources: %d\n", len(cfg.Ingest))
	fmt.Printf("  export grants:  %d (transport disabled)\n", len(cfg.Federation.ExportGrants))
	for _, s := range cfg.Ingest {
		status := "enabled"
		if s.Disabled {
			status = "disabled"
		}
		fmt.Printf("    - %-16s %-4s %-22s %s\n", s.Name, s.Type, s.Addr, status)
	}
	// regression fix/-check-config surfaces the same non-fatal findings the
	// daemon logs at startup, so the rc.d preflight shows them too.
	for _, w := range cfg.Warnings {
		fmt.Printf("  WARNING: %s\n", w)
	}
}

func setupLogger(c config.Logging) *slog.Logger {
	var level slog.Level
	switch c.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if c.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}
