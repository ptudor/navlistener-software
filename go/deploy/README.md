# `go/deploy` — service integration files

**Headline:** the files that make navlistener a real service on the deploy host. Today that's
FreeBSD on `collector-host`: an rc.d script that supervises the daemon and refuses to start it on a bad
config, plus the newsyslog rule that rotates its log without interrupting the historian.

---

## Index — what's in this folder

| Path | Installs as | What it is |
|---|---|---|
| `freebsd/navlistener` | `/usr/local/etc/rc.d/navlistener` (mode 755) | The rc.d service script. |
| `freebsd/newsyslog.conf.d/navlistener.conf` | `/usr/local/etc/newsyslog.conf.d/navlistener.conf` | Log rotation. |
| `README.md` | — | This file. |

Only FreeBSD is present, because `collector-host` is the deploy target. The Makefile can cross-compile for
linux/amd64, linux/arm64, and darwin, but there is no systemd unit here yet — the SBC field boxes
run `navfeeder`, not the collector.

---

## Summary

### One-time provisioning

The daemon runs as its own unprivileged user, and the rundir must be owned by it. `service start`
on a fresh host **fails without this** :

```sh
pw useradd navlistener -d /nonexistent -s /usr/sbin/nologin -c "navlistener collector"
install -d -o navlistener -g navlistener -m 0755 /usr/local/etc/navlistener
```

### Install and enable

```sh
install -m 755 deploy/freebsd/navlistener /usr/local/etc/rc.d/navlistener
install -m 644 deploy/freebsd/newsyslog.conf.d/navlistener.conf \
        /usr/local/etc/newsyslog.conf.d/navlistener.conf
sysrc navlistener_enable=YES
service navlistener start
```

### rc.d variables

| Variable | Default |
|---|---|
| `navlistener_enable` | `NO` |
| `navlistener_config` | `/usr/local/etc/navlistener/navlistener.toml` |
| `navlistener_user` | `navlistener` |
| `navlistener_logfile` | `/var/log/navlistener.log` |
| `navlistener_rundir` | `/var/run/navlistener` |

---

## Details

### The preflight gate — why `service start` validates first

`daemon(8)` forks and returns 0 immediately. So without a gate, a bad config produces
`Starting navlistener.`, exit status 0, a green operator-visible surface — and a **5-second
supervisor crash-loop** visible only in the logfile. regression fix closes that: `start` runs
`navlistener -check-config` and refuses to start on failure.

**The check runs as `${navlistener_user}`, not as root,** and that detail is the whole
point. Root bypasses file permissions, so a config, TLS key, client CA, or NTRIP CA readable by
root but *not* by the daemon user would pass a root-run gate and then fail in the child — exactly
the crash-loop the gate exists to prevent, with the added insult of a green `service start`.
Running the preflight under the daemon's own identity closes the privilege skew rather than
documenting it. The failure message names the user, because a permission-denied here is a
provisioning fact about that account.

**Provisioning consequence:** `${navlistener_user}` must be able to **read** the config and every
file it references — `tls_cert`, `tls_key`, `client_ca`, NTRIP `ca_file`. Chown them to the
daemon user and keep `tls_key` at 0600; a world-readable key is rejected outright.

`-check-config` has **startup parity** for everything the daemon binds before readiness: it
loads the `[push]` TLS keypair and client CA, parses the store DSN, validates NTRIP CA files,
verifies the `[[manufacturer_authority]]` keys and registry, and probes the two files the daemon
must *write* — `manufacturer_authority.registry_state` and `updates.state_file` — for a
directory writable by `${navlistener_user}` and, when the file exists, for one the daemon would
load. **Not covered:** database connectivity (DSNs are parsed, never connected), listener
binds, and the update state's instance lock (held by a running daemon). **On a bare host
without certs it fails by design** — provision certificates before first start, and create the
state directories (`install -d -o navlistener -m 0700 /var/db/navlistener`) before enabling
`registry_state` or `[updates]`.

Non-fatal `WARNING:` lines from the preflight (a group/world-readable secrets file, a
non-loopback bind of an unauthenticated surface) are echoed at start **without** blocking it.

### The two pidfiles

`daemon(8)` runs as a supervisor with `-r` (restart on unexpected exit) and `-R 5`, dropping the
child to `${navlistener_user}`. That produces two processes and therefore two pidfiles, both in a
daemon-owned rundir — because `daemon(8)` writes the child pidfile *after* the privilege drop:

| Pidfile | Names |
|---|---|
| `${rundir}/supervisor.pid` | the `daemon(8)` supervisor |
| `${rundir}/navlistener.pid` | the collector itself |

`status` targets the **child** (both `pidfile` and `procname` name the collector), so it works
even though `daemon(8)` renames the supervisor process.

`stop` prefers signalling the **supervisor**, so its restart loop ends before the child is torn
down — otherwise `-r` would helpfully restart the daemon you just stopped. But it **verifies the
supervisor pidfile actually names a live `daemon(8)`** first: a stale pidfile could otherwise
`TERM` a reused, unrelated PID. If the supervisor is already gone but the child survives, it
`TERM`s the child directly, so a dead supervisor can't leave `service stop` hanging on
`wait_for_pids` forever. Then it waits on **both** the supervisor and the collector: the child
pidfile is written only after `daemon(8)`'s privilege drop, so it can be absent or stale while
the supervisor is live (a crash-looping child, a start caught mid-fork), and waiting on the
child alone would have returned at once and let `restart` race the historian's ordered drain.
When the pidfile cannot name a live collector, `stop` finds it in the process table by its
exact command line (`pgrep -f '^/usr/local/bin/navlistener -config '`) and waits on that.

### Log rotation — signal the supervisor, never the collector

`daemon(8)` is invoked with **`-H`**, so on `SIGHUP` it reopens its `-o` output file onto the
freshly-rotated path. Requires `daemon(8)` 13.x or later.

```
/var/log/navlistener.log  navlistener:navlistener  640  7  10240  *  JC  /var/run/navlistener/supervisor.pid  SIGHUP
```

The signal goes to the **supervisor pidfile**, never the child's. The collector is never
signalled, so its ordered drain and the historian's in-flight batch are never interrupted.
A `SIGHUP` delivered to the collector itself is ignored in `../cmd/navlistener/main.go` as belt
and braces — but rotation must target the supervisor regardless.

Rotation: 7 generations, at 10 MB, mode 640, owned by the daemon user, with `J` (bzip2) and `C`
(create if missing). `start` pre-creates a missing log with that same ownership and mode
(`install -o navlistener -g navlistener -m 640 /dev/null /var/log/navlistener.log`), because
`daemon(8)` runs as root and would otherwise create it `root:wheel 0600` — unreadable to the
daemon user and the operator group until the first rotation.

### Routing and collector takeover

Run **one active collector per historian database**. All receivers contributing to
a detector must reach that collector. Dividing receivers between independent
processes can suppress a quorum alarm or make a moved station appear offline.
HTTP requests also depend on the same live state, authorization epochs and
event ring. Keep a stable service address in front of the active process.

Every historian-backed daemon claims a PostgreSQL session advisory lock before
opening the update state, initializing the historian or starting data listeners.
This also excludes accidental second starts on the same host, in another jail,
or under a different deployment ID. The replay ledger and public event cursor
span the database. Use a direct connection to a single writable primary. Budget
**one additional session** beyond the configured pools. Transaction pooling
cannot preserve the session lock. A live-only deployment without a historian
has no cross-host interlock and cannot be a standby.

| Internal probe | Route on HTTP 200 |
|---|---|
| `/readyz` | Read API enabled, feeds refreshed after the first fresh live input if configured, all health probes clear |
| `/readyz/push` | Push enabled and healthy enough to receive feeders, even when a lack of input degrades the API |
| `/healthz` | Process liveness only. A standby, a draining collector or a degraded pipeline can return 200 |

Both routing probes send `Cache-Control: no-store` and return 503 during startup,
standby, drain, failure or when the corresponding listener is disabled. Put
these probes on the private metrics network. A ready API still needs time to
relearn orbits and detector history.

Use the same `collector.instance_id`, service credentials, authorization source,
station configuration and historian on both nodes. Give each deployment slot a
different `collector.node_id`. The default is a hostname digest. A random
`process_id` distinguishes restarts in logs and probes. Neither identifier
changes grants, receipt keys, or event cursors. A passive configuration adds
`standby = true` under `[collector]` and requires an explicit node ID. Only
observability starts. The standby holds no database connections. Run
`-check-config` on both hosts, then rehearse against a scratch database.

1. Verify both binaries support ownership. Older binaries ignore the lock.
   Check the actual collector child PID before sending signals. On FreeBSD
   use the child pidfile described above. Keep log rotation on the supervisor.
2. Send `SIGUSR1` to the active child and wait for both routing probes to
   return 503. New requests and TLS connections are refused. Established
   feeder and event streams continue. Dial sources continue collecting.
   Send `SIGUSR2` to the same child to cancel the drain if needed.
3. Stop the old service including its supervisor, disable automatic restart
   there, and confirm shutdown. If the host is unreachable, fence its power or
   its access to feeders, data services and the database first. A lost database
   session alone cannot establish that the host has stopped.
4. Preserve the latest update control state and manufacturer registry
   checkpoints after shutdown. Keep signing material and configuration in sync.
   Never run two writers on the same state files. Purge public proxy entries
   before cutover.
5. Send `SIGUSR2` to the standby child. A busy lock or connection error leaves
   it passive. A successful claim starts normal initialization. Check
   `/readyz/push` before admitting reconnects, then `/readyz` before routing
   reads. Verify fresh rows, observer sessions and queue pressure. Reconcile
   SSE clients against the conditions snapshot on `replay_gap`.
6. Set the desired modes for future starts. Promotion is in memory. Restarting
   a node still configured for standby returns it to standby. For failback,
   repeat the same stop, state transfer and promotion in the opposite direction.

The owner checks its original backend and lock every two seconds with a
three-second timeout. A failed check closes admission and triggers an ordered
shutdown with a nonzero exit. A supervisor can retry the configured active
node. The standby never promotes itself. Database partitions and competing
writable primaries require external fencing. Durable push feeders replay
unacknowledged records within their spool limits. Dial sources may lose data
during an outage. Stickiness alone cannot preserve a detector quorum or an
event stream across live collectors.

### Public response caching

Allow shared caching only for anonymous GET and HEAD requests to the public
JSON feeds under `/gnss/api/v2/` such as `global`, `svs` and `observers`.
Use an explicit feed allowlist. Bypass cache lookup and storage whenever
`Authorization` is present or a private audience is selected. Preserve
`Vary: Authorization, X-GNSS-Audience`, the full request target and the
response cache directives. Cache only successful public responses for at most
their advertised 30 seconds. Revalidate with `If-None-Match`. Disable stale
serving and purge on policy withdrawal, or bypass caching where immediate
withdrawal is required. Keep discovery, history, controls, errors and event
streams out of the shared cache. Stream SSE without response buffering.

Route feeder TCP connections for their full lifetime. Pass TLS through to
the collector so client credentials and session-bound hardware proofs remain
valid. Preserve the source address for pre-authentication limits. The listener
does not parse a PROXY protocol header. Never balance individual frames.

### Reverse-proxy request limits

The read API binds to loopback behind the TLS reverse proxy (`docs/OUTPUT.md §5`). The collector
bounds how many historian queries run at once — four for the credential-free
`/gnss/api/events*` endpoints, eight for the authenticated history and evidence reads (at most
four per read principal) — and how many SSE streams are open (1000, of which the public
audience may hold at most 500 and each private audience at most 250), answering `503` +
`Retry-After: 1` beyond that. Those partitions stop one tenant from locking out another, but
the collector never sees the client address, so within an audience one client could still keep
every slot busy or hold every public stream. Per-client fairness therefore belongs in the
reverse proxy and **is required**, keyed on the client address (`limit_req`/`limit_conn` or the
equivalent in whichever proxy fronts the collector):

| Path | Request rate per client | Concurrent connections per client |
|---|---|---|
| `/gnss/api/events` (events, summary, conditions) | 5 per second, burst 10 | 4 |
| `/gnss/api/v2/` (feeds, observer samples, event evidence) | 5 per second, burst 20 | 8 |
| `/gnss/events` (the SSE stream) | — | 4 (the streams one dashboard opens) |

Apply the `/gnss/events` connection cap as its own `limit_conn` zone rather than sharing the
API zone — a stream is held open for hours, so counting it against the short-request cap would
starve the dashboard's polling — and keep response buffering off on it as §5 requires. Keep
request-body buffering **on** for every path (the reverse proxy's usual default), so a slowly
trickled request body never reaches the collector: the collector bounds the drain of a
rejected request's body with a one-second read deadline and closes that connection, but that
is a backstop for an exposed listener, not a substitute for buffering at the proxy. The rates are a starting point: a
dashboard polls the feeds every 30 s and the summary a few times a minute, so single-digit
requests per second per client is generous for real use and still far below what fills the
collector's slots.

### The observability listener is not a public surface

`[metrics].addr` normally stays on loopback. Binding it elsewhere so a remote Prometheus can
scrape it is allowed (the preflight only warns), but it then **requires a network ACL**: a
firewall rule or a scraper-only network that admits the scraper's address alone. Nothing on
that listener authenticates, and `/metrics` labels name every station the collector has seen —
including stations whose policy keeps them out of the public audience — in its `source` and
`observer` label values, while the push series show which observers are connected and why
their authentication fails. `/healthz` reports only a fixed reason code for a failed component;
the actual error is in the log. Never add a reverse-proxy location that forwards to the
metrics port. All probes, metrics and debug state must stay unreachable through the
public hostname (`go/internal/server/README.md`).

### Deploying a new binary

```sh
make build-freebsd                     # on the dev box → build/navlistener-freebsd-amd64
# copy to collector-host:/usr/local/bin/navlistener
service navlistener restart
```

Restarting loses in-RAM live state by design: positions return as each SV re-broadcasts a full
ephemeris set, and discos return once a second post-restart ephemeris arrives. The one
exception is learned station state — each station's AGC baselines and received-power model —
which the daemon checkpoints to the historian (`agc_baselines`, `reception_power_models`) every
five minutes and at shutdown and restores at the next start, **gated on the station's antenna
epoch**: a checkpoint from another `power_model_epoch` is skipped and the station relearns, so
bump that setting after an antenna, cable or receiver change when you want a clean relearn; a
plain restart restores what was learned (`../internal/store/README.md`, "Point state"). A
change nobody announces is reported and then learned on its own once it has held for
`rf_baseline_relearn`, a day by default (`docs/DEFENSE-PNT.md §2`). The
`nav_frames` hypertable is the durable record; offline replay is the recovery path. Check
`navlistener_build_info` afterwards to confirm the fleet is on the version you think it is.

---

## See also

- `../README.md` — build targets and the deployment overview.
- `../internal/config/README.md` — what `-check-config` validates.
- `../cmd/navlistener/README.md` — the health model behind rc.d's restart behavior, and why
  `degraded` is HTTP 200.
- `../../docs/DESIGN.md` — the deployment story.
