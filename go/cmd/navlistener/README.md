# `cmd/navlistener` — the daemon entry point

**Headline:** `package main`. It parses three flags, loads the config, wires every stage
together in an order chosen so that a misconfiguration fails *before* the process claims to be
healthy, runs the loops, and drains them in dependency order on shutdown. There is no business
logic here — everything it does is composition, lifecycle, and the couple of concerns that
genuinely belong to the process rather than to a package.

---

## Index — what's in this folder

| File | What it is |
|---|---|
| `main.go` | Flags, startup ordering, the decode loop, the detect/propagate/expire tickers, the event pipeline, signal handling, and ordered shutdown. |
| `activation.go` | Process identity, standby promotion and drain signals. |
| `*_test.go` | Startup-ordering, shutdown-drain, event-pipeline retry, and `/debug/state` access-control tests. |
| `README.md` | This file. |

---

## Summary

### Flags

| Flag | Effect |
|---|---|
| `-config <path>` | Config file path. Without it, `config.DefaultPaths` is searched in order. |
| `-version` | Print build identity and exit. |
| `-check-config` | Load and validate the config, print a summary, exit. **Startup parity** for everything bound before readiness: it loads the `[push]` TLS keypair and client CA, parses the store DSN, validates NTRIP CA files, verifies the manufacturer keys and registry, and probes the directories of `manufacturer_authority.registry_state` and `updates.state_file` for writability (and an existing update state file for loadability) without creating or locking anything. Not covered: database connectivity and ownership, listener binds, the update state's instance lock. On a bare host without certs it fails by design — that's the point. |

### What lives here rather than in a package

- **Startup and shutdown ordering** — the whole reason this file is long.
- **The decode loop** — pulling `RawFrame`s off the channel into `state.Store.Apply`, wrapped in a
  per-frame `recover`.
- **The periodic tickers** — propagate, expire, detect, and feed-snapshot cadences.
- **The event pipelines** — isolated operator/public detector states → audience-stamped historian
  row → matching SSE audience, with retry and audience-local cursors.
- **`/debug/state` access control** — the `server` package serves the handler; the *policy* about
  who may call it is the process's to own.

---

## Details

### Startup order, and why it is this order

1. Load and validate the configuration, establish process identity and arm signals.
2. Start the observability listener with both routing probes closed. A configured
   standby waits here for an explicit promotion request.
3. Claim the historian database lock when persistence is enabled. Then open
   authorization and update state, configure the live projections and construct
   the bounded ingest queue.
4. Bind both configured data listeners before starting the historian. Initialize
   the schema and writer, restore station checkpoints and recheck ownership. A known ownership loss
   during service skips the final station checkpoints to protect a successor.
5. Start the pipeline, listeners and ownership monitor. Admit feeders before
   waiting for input freshness. The API routing probe waits for the first
   fresh input when applicable and a subsequent refresh of the cached feeds.

For signal handling and the database connection budget see
[the takeover procedure](../../deploy/README.md#routing-and-collector-takeover).

### The decode loop and its panic guard

Every frame goes through a `recover`-wrapped `apply` — the recover is deferred before anything
else runs, so the scope-revocation marker path (registry reset, detector resets, epoch advance,
audience invalidation) is covered too, not only the decoders. The reasoning is specific: a
decoder that panics on a particular broadcast bit pattern will panic on **every** recurrence —
the same SV re-transmits it every few seconds, and crafted frames replay it deliberately. This is
a PNT-defense product; malformed frames are the threat model. So a recovered panic drops one
frame, increments `navlistener_decode_panics_total{gnssid}`, and the daemon keeps running. Only
a navigation frame has a constellation: a panic while applying an RF, board, solution or
observables sample, or a scope-revocation marker, is counted with an empty `gnssid` and logged
with `kind=rf|board|solution|obs|control` rather than filed under GPS (their `GnssID` is the
zero value).

A rate limiter (`panicLogLimiter`, keyed on gnssId/svId/sigId for navigation frames and on the
frame kind otherwise) keeps a repeating panic from flooding the log while still counting every
occurrence in the metric. `decode_panics_total` is the alertable signal for a failure class
`decode_errors_total` — which counts *rejections* — structurally cannot see.

### The health model

`/healthz` distinguishes two very different situations:

- **`degraded` → HTTP 200.** A data-plane probe is unhappy: no frame ingested across every source
  and observer for `ingestStaleAfter` (5 minutes), or the store reports degraded. This is
  deliberately **not** 503, because a transient ingest gap or DB blip must not flap rc.d into a
  restart loop.
- **`Fail()` → HTTP 503.** A required component terminated. Reserved for real failure, followed by
  controlled process shutdown.

The 5-minute staleness window mirrors `state`'s `liveReceiverWindow` and
`detect.ObserverOfflineThreshold`. A healthy collector with any configured source sees frames
every few seconds, so five minutes of total silence means the data plane is down even though
every listener goroutine is still alive.

### The event pipeline

Detector events are not written inline. They go through a small pipeline that:

- **assigns the monotonic id** at persist time (the detector fills everything else),
- **retries** a failed historian write with a bounded policy, and
- **publishes to SSE** after persistence.

On shutdown there is a **final flush** with its own timeout, so events confirmed in the last tick
aren't lost — and any that still can't be written are counted as dropped rather than silently
discarded.

### Shutdown, in dependency order

`SIGINT`/`SIGTERM` (or a fatal from any component) starts a drain bounded by
`cfg.ShutdownTimeout`:

1. Cancel the ingest context — connectors and the push server stop accepting — and start the
   API teardown concurrently (15 % of the bound; force-closed when that expires, never waited
   for again).
2. Pipeline phase (50 %): producers finish, the frame queue closes, decode drains it so
   in-flight frames are applied rather than dropped, and the event pipelines flush.
3. Checkpoint phase (8 %): the final reception power model and AGC baseline checkpoints.
4. Store phase (32 %): cancel the **store's separate context** so the historian drains and
   commits what's queued. The historian's drain deadline is this share less a 500 ms reserve
   for closing the pool (`store.SetShutdownBudget` before `Run`), so the drain never outlives
   this wait.
5. Metrics phase (10 %): shut down the metrics server.

The serial sum of the phases the shutdown actually runs in sequence (pipeline + checkpoint +
store + metrics) is 100 % of the bound; `planShutdown`'s test pins that and the store's
drain-plus-close fit.

The store deliberately gets its own context: if it shared the ingest one, cancelling ingest would
cancel the writer mid-batch and lose exactly the frames the drain was trying to save.

**SIGHUP is explicitly ignored.** Log rotation signals the `daemon(8)` supervisor, not the
collector — see `../../deploy/freebsd/newsyslog.conf.d/navlistener.conf`. Ignoring it here is
belt and braces so a mis-aimed rotation can't interrupt an ordered drain.

### `/debug/state` access control

`server.New` takes the handler; `main` decides who may reach it. The policy is peer-address
based, and it lives here because it's a deployment concern — the `server` package explicitly
documents that "the caller owns any access-control policy for that handler."

---

## Tests

The tests in this directory cover the things that only exist at the composition level:
synchronous listener binding before "ready", the ordered shutdown drain (including a hard-down
variant that overrides the flush timeout), event-pipeline retry and final-flush accounting, the
panic-log limiter, and `/debug/state` peer gating.

```sh
go test ./cmd/navlistener/
```

---

## See also

- `../../README.md` — the daemon overview, build targets, and deployment.
- `../../internal/*/README.md` — each stage in detail.
- `../../../docs/DESIGN.md` — the architecture this file assembles.
