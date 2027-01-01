# `internal/config` — TOML configuration

**Headline:** one file, one format, one place where every operational knob is defined and
validated. TOML at `/usr/local/etc/navlistener/navlistener.toml`, passed with `-config`. Never a
`.env`, never an environment-variable soup.

---

## Index — what's in this folder

| File | What it is |
|---|---|
| `config.go` | Core configuration structs, `Load`, validation, defaults, and identity validators. |
| `replay.go` | Strict replay configuration loading without daemon startup files. |
| `replay_test.go` | Replay installation resolution and isolation from daemon credentials. |
| `config_test.go` | Load/validate cases, defaults, and the rejection paths. |
| `hardware_trust_test.go` | `[[manufacturer_authority]]`: key loading, registry verification, and every incomplete combination. |
| `integrity.go` | `[[integrity.station]]` installations, merged with the surveyed `[[reception.station]]` sites, `[[integrity.baseline]]` pairs, and the operating profile with `rf_baseline_relearn` applied (`IntegrityProfile`). |
| `integrity_test.go` | Installation resolution and every rejection. |
| `README.md` | This file. |

See `../../navlistener.toml.example` for a commented reference config.

---

## Summary

```go
func Load(path string) (*Config, error)
func LoadForReplay(path string) (*Config, error)
var DefaultPaths = []string{
    "/usr/local/etc/navlistener/navlistener.toml",
    "/etc/navlistener/navlistener.toml",
    "./navlistener.toml",
}
```

`Load` reads an explicit path, or the first default path that exists. It parses, applies
defaults, validates, and populates `Config.Warnings`.

`LoadForReplay` takes an explicit path for `stationreplay`. It rejects unknown TOML keys,
validates the collector id, and resolves reception and integrity installations, including
baseline pairs. It reads no push TLS keys, CA files, authority files or manufacturer
registries, and performs no daemon startup checks or permission warnings. The replay
uses `[store].dsn` and `[collector].instance_id`; database connection validation happens
when its reader opens. Daemon startup and `-check-config` continue to use `Load`.

**Optional stages stay dormant when their enabling value is empty** (`docs/DESIGN.md §5`). No
`[store].dsn` means no historian. No `[serve].addr` means no read API. No `[push].addr` means no
fleet ingest. The daemon runs happily as a collector-only process.

---

## The sections

| Section | Enables | Key fields |
|---|---|---|
| `[collector]` | always | stable realm `instance_id`, diagnostic `node_id`, optional `standby` |
| `[logging]` | always | `level` (debug/info/warn/error), `format` (json/text) |
| `[metrics]` | `addr` set | Prometheus `/metrics`, `/healthz`, `/readyz`, `/readyz/push` on loopback |
| `[state]` | always | shard count, propagate cadence, SV TTL, `leap_seconds` |
| `[store]` | `dsn` set | TimescaleDB historian, `raw_retention`, `compress_after`, `max_conns` |
| `[authorization]` | `dsn` set | DB-backed observer/read grants, bounded cache, active-session recheck |
| `[serve]` | `addr` set | native v2 API, public default, authenticated audience selection, refresh cadences |
| `[[serve.principal]]` | no DB auth | standalone/bootstrap read token and explicit private audience grants |
| `[push]` | `addr` set | the authenticated GNF1 fleet listener; TLS mandatory |
| `[[manufacturer_authority]]` | `manufacturer_keys` set | explicit manufacturer authority, pinned device-evidence keys, optional signed registry and its keys |
| `[fleet_report]` | `url` set | opt-in field report to the boards' manufacturer: HTTPS URL, token file, authority, interval |
| `[[federation.export_grant]]` | no transport | explicit directed export authorization, validated before peer transport exists |
| `[[push.observer]]` | — | credential/feed grant plus server-owned organization and publication context |
| `[[ingest]]` | per entry | dial connector plus the same server-owned organization/publication context |
| `[integrity]` | `rf_baseline_relearn` | how long an RF band or front end must be seen away from its baseline before that level is learned, counting only time the station was reporting: a duration of at least `15m` (default `24h`), or `never` |
| `[[integrity.station]]` | per entry | a station's installation for the integrity checks: `mode` fixed or mobile, surveyed `position`, `max_speed_mps` |
| `[[integrity.baseline]]` | per entry | a co-located pair for the baseline check: two `stations` and their antennas' `distance_m`, derived from both surveyed positions when omitted |

---

## Details

### `[store]` — the historian's connection pool

`max_conns` sizes the pool the historian writes through and the read API queries through. The
batched writer keeps one of those connections for its whole life, so a flood of API reads can
never hold every connection ahead of the forensic record; the rest serve the read endpoints
(which run under their own small concurrency bounds) and the low-rate direct writers. `0` (the
default) means the DSN's own `pool_max_conns` when it carries one, otherwise `8`; a value from
`2` to `1024` overrides the DSN. A pool smaller than two — no reader beside the writer — is
rejected at load. `-check-config` sizes the pool exactly as `store.New` does (one
`Store.PoolConfig`), so the two cannot disagree.

A role’s `CONNECTION LIMIT` must cover all its pools **plus one direct ownership session**
for each active historian database. PostgreSQL counts a role's sessions across all databases of the cluster, so when
`[authorization]` connects as the same role its pool counts too: the DSN's `pool_max_conns`,
or pgx's default of four or the CPU count, whichever is larger. Leave room for an operator's
own session as that role. A limit below the total breaks nothing until both pools are busy
together, and then shows only as an occasional `too many connections for role` on a write or
an authorization lookup. The collector therefore reads the limit at startup and logs a warning
naming the role, its limit and the total session budget when the limit is the smaller
(`internal/rolelimit`). It cannot make that check under `-check-config`, which opens no
connection.

### `[authorization]` — production control-plane resolution

Setting `dsn` replaces static credential rows; it never supplements or falls back to them.
The collector reads the stable `navlistener_observer_authorization_v3` and
`navlistener_read_authorization_v1` views documented in
`internal/authorization`, caches positive and negative decisions by token digest, and listens
for `NOTIFY navlistener_authorization_changed`. `cache_ttl` (default 30s, maximum 5m) is the
stale-authority ceiling when notifications are interrupted. `session_recheck_interval`
(default 10s, maximum 5m) closes active feeder/read sessions after a revoked or changed row is
observed. The worst case without NOTIFY is their sum. That sum is also how long a live feeder
session may keep its last confirmed authority while the control plane cannot answer its
rechecks: a recheck that fails to complete is not a revocation, and the session is withdrawn
only once its last confirmation is older than the sum.

The authorization DSN should use a read-only database role with access only to the versioned
views and notification channel. Because it contains credentials, normal config-permission
warnings include this DSN. `-check-config` validates its syntax but does not connect.

### `[serve]` — isolated and authenticated read audiences

`audience = "public"` is the fail-closed default. The collector builds this state only from
sources whose server-resolved policy grants public aggregate use; private observations never
enter it. `audience = "operator"` selects the all-source local operations view and must be
protected by an authenticated private front. When database authorization or validated
`[[serve.principal]]` bootstrap rows are present, `/gnss/api/v2/audiences` discovers the
principal's server-side grants and opaque authorization/policy revision, and `X-GNSS-Audience`
selects one. Selection never creates a view and never widens authority; the view must already
have been materialized from trusted frame ownership/membership.

Static read rows store only SHA-256 token digests and are mutually exclusive with
`[authorization].dsn`. Their `audiences` values must be explicit canonical private keys; public
is always credential-free and is rejected as a stored grant.

Events queries and SSE use the same resolved key as polling. Organization/collection detector
state and event-id sequences are separate; a private event in one audience cannot create a
cursor gap in another.

### `[collector]` — one stable deployment realm

`instance_id` defaults to `local` for development and must be set deliberately in production.
Every static observer context and federation grant must match it, the operator audience is
`operator:<instance_id>`, and database-authorized push sessions are rejected if their enrollment
belongs to another collector instance. This is what makes `airport-f-onsite` a distinct,
standalone licensing/CA jurisdiction rather than a label supplied by a feeder.

### `[[ingest]]` — dial sources

```toml
[[ingest]]
name = "observer16"
type = "ubx"          # ubx | sbf | rtcm | ntrip
addr = "10.0.0.16:2947"
remark = "roof, ZED-F9T"
capabilities = ["0:0", "2:0", "2:3", "3:0", "6:0"]
```

- **`remark` is the only field that reaches the public observers feed**. `addr` is the
  internal LAN dial target; publishing it would disclose network topology and the exact
  `host:port` of an unauthenticated raw receiver TCP stream.
- **`capabilities`** is the node's declared *tudorgps* fingerprint — the `"gnss:sig"` signals its
  silicon can produce. The integrity layer compares declared against observed: a declared signal
  that goes silent, or an observed signal the silicon can't produce, is a threat
  (`docs/INTEGRITY.md §6`).
- **`capture_only`** persists raw frames without decoding them into live constellation state.
  Required for `rtcm` and `ntrip` sources until their navigation decoders land, and rejected
  on `ubx` and `sbf` sources, whose navigation data is decoded. An SBF source's navigation
  pages go through the same decoders as UBX frames (`docs/CONSTELLATIONS.md §2.2`), and its
  ReceiverStatus blocks give each front end's gain to the station RF state
  (`docs/DEFENSE-PNT.md §2`).
- **`disabled`** keeps an entry in the file but doesn't start it — pause without deleting.
- **Identity and policy fields** are `organization`, `enrollment`, `collector_instance`,
  `collections`, `aggregate_use`, `station_metadata`, `event_visibility`, `raw_export`,
  `federation_peers`, `publish_signals`, and `policy_revision`. They are resolved by
  this collector, stamped on every frame, and persisted with the raw receipt. Omitting them is
  deliberately safe: `local-unassigned`, `private`, and no station metadata. A receiver cannot
  send or override them. Database-authorized push sources resolve the same context
  through the versioned authorization views; configured sources provide it locally
  for standalone and bootstrap installations.
- **`max_frame_silence`** (default 5m, regression fix) tears down and re-dials a source that keeps
  delivering *bytes* but no decodable *frames*. The idle timeout covers byte silence (a half-open
  peer); this covers the chatter-but-no-frames variant — an F9 reset to factory NMEA output, a
  mis-pointed TCP port, a caster streaming an HTML error page — which otherwise reports
  `source_up = 1` with `frames_total` frozen, indefinitely. The slowest legitimate cadence on any
  dial source is RTCM ephemeris tens of seconds apart, so 5 minutes is roughly a 10× margin and a
  false trip costs one logged reconnect.
- **NTRIP** (`type = "ntrip"`) adds `mountpoint`, `username`, `password`, `ca_file`,
  `server_name`, and two explicit opt-outs: `allow_insecure_plaintext` and
  `allow_plaintext_credentials`. Real credentials live only in the deployed, git-ignored config —
  **never in a committed example.**

### `[push]` and `[[push.observer]]`

The production fleet ingest path. Feeders connect **outbound** to us over TLS, so observers are
configured separately from dial sources — they have credentials and feed grants rather than dial
addresses.

- **TLS is mandatory** when `addr` is set.
- **`client_ca`** enables mTLS. The bearer token remains the bootstrap tier and is *always*
  checked, so mTLS is defense in depth rather than a replacement.
- **`token_sha256`** stores the SHA-256 of the bearer token. The token itself is shown once at
  enrollment and never committed.
- **`max_conns`** (default 512) bounds concurrent *authenticated* feeder sessions; a slot is
  taken once a HELLO has authenticated. Connections still in their TLS/HELLO handshake live in a
  separate pre-auth pool (half of `max_conns`, at least 64) under a 10 s deadline and per-address
  in-flight and rate caps, and are closed at accept beyond those, so an idle connection flood
  cannot occupy a feeder's slot. mTLS does not gate this: a certificate is examined only inside
  the handshake such a flood never starts.
- **`ack_interval`** (default 1s) is the GNF1 ACK cadence.
- **`station` is configured in one place only.** A name that is both an `[[ingest]]` source
  `name` and a `[[push.observer]]` `station` is an error, even when the dial entry is
  `disabled = true` (a paused entry keeps its declaration and identity in the audience
  registry): the two receivers would otherwise merge into one live-state station, with
  interleaved AGC, reception and integrity inputs and two different observer contexts, and the
  historian would store both under one `source_id`. When a receiver migrates from dial to push,
  delete its `[[ingest]]` entry. Observers authorized by `[authorization].dsn` are not config
  rows and are not covered by this check; keep dial source names disjoint from them too.
- **`station` must not begin with `board-`** (in any letter case). That namespace belongs to
  hardware enrollment (`docs/BOARD-IDENTITY.md`): a board's name is derived from its factory
  serial, and the control plane refuses a software station there, so a config row may not
  occupy a board's canonical name with `hardware_trust = none` either.
- **Organization and publication fields** have the same meanings and fail-closed defaults as on
  `[[ingest]]`. They are authorization output, not feeder assertions. Config-backed observers
  can prove `token` or `software_mtls`; config alone can never claim hardware attestation.
- **`event_visibility`** is independent from aggregate use and defaults to `private`.
  `public_redacted` contributes to a public detector without a station identity; `public`
  retains only attribution already allowed by `aggregate_use`. A private aggregate can never
  grant public events.
- **Raw/federation fields** default to `deny` and an empty peer set. `named_peers` requires at
  least one explicit collector-instance id. `public` means the receipt policy does not narrow
  by destination, but an enabled destination `ExportGrant` is still mandatory—there is no
  wildcard transmission. `publish_signals` narrows both public state and export by
  `"gnss:sig"`; empty means all supported signals.

### `[[manufacturer_authority]]` — what the push endpoint verifies about hardware

Normative in [`docs/COMMISSIONING.md` §10](../../../docs/COMMISSIONING.md). The section holds
public keys only, so it never makes the config file secret-bearing.

| Field | Meaning |
|---|---|
| `manufacturer_authority_id` | Required stable scope selecting the manufacturer authority whose keys, registry, product namespace and rollback floor are used. |
| `enabled` | Explicit enabled state; disabled registrations remain reserved but cannot admit hardware. |
| `manufacturer_keys` | P-256 PUBLIC KEY PEM slot-5 keys that may sign core and commissioning records. CA certificates are rejected. |
| `product_policy` | Required tables of exact `product` and `revision`. Scoped to this manufacturer. The RTC a commissioning record describes is history and is not a policy input. |
| `registry` | The signed registry file. It can only withdraw trust. |
| `registry_keys` | The operations keys that may sign the registry; a separate set, required with `registry`. |
| `registry_reload` | How often the registry file is checked for a change. Default `30s`. |
| `registry_state` | Absolute path of the file that records the newest registry sequence adopted, so a restart cannot accept an older registry. Written by the daemon, mode 0600. |
| `require_registry_entry` | Withhold trust from a board the registry does not list. Default `false`, for registry copies that lag behind newly commissioned boards. |

Validation is strict in both directions. Every key file must load as a P-256 key, and a
configured registry must verify against `registry_keys` at load, so `-check-config` fails on a
registry the daemon could not start with. A dependent setting without its prerequisite —
`registry` without `registry_keys`, or `registry_keys`, `registry_reload` or
`require_registry_entry` without `registry`, any of them without `manufacturer_keys`, or
`manufacturer_keys` without `manufacturer_authority_id` — is
an error rather than a silent no-op: an operator who set `require_registry_entry` with no
registry would otherwise believe unlisted boards were refused when nothing was. The section
also requires `[push].addr`, since evidence arrives only on a GNF1 session.

A registry only ever moves forward within its manufacturer authority. Within a
process that is enforced in memory; across a restart it needs `registry_state`.
The signed registry and state file both carry the configured authority id, so
neither can be substituted across authorities. `-check-config` reads that file without writing it and
applies the recorded sequence as a floor, so it refuses exactly the registry the daemon would
refuse at startup. A state file that is group- or world-writable, oversized or unparsable is an
error, because whoever can rewrite it can lower the floor. The file's directory must exist and
be writable by the checking user: the daemon records the adopted sequence through a temporary
file renamed into that directory on its first registry load, so the check probes the same
operation (and leaves nothing behind) rather than letting an unwritable directory pass the
preflight and fail the first start. The same probe covers `[updates].state_file`, whose
directory the daemon creates (so the nearest existing ancestor must be writable) and whose
existing file must be private (0600), a regular file, bounded and loadable; the daemon's
instance lock beside it is never taken by the check. A `registry` with no
`registry_state` is a `WARNING`, not an error: it is a legitimate mode for a collector whose
registry file is itself protected, but never a silent one.

`HardwareTrust.NewVerifier` pins the keys; the daemon then starts the registry watch. Nothing
here can grant trust: a static `[[push.observer]]` row has no field for it, and
`hardware_trust` on a receipt is always the result of a verified record and, for `trusted`, a
session proof.

### `[[operational_authority]]` — exact operational issuers

`id`, `enabled`, `roots`, `issuers` and `manufacturer_authorities` register an
operational namespace and its explicit manufacturer pairings. Roots and Issuing
certificates validate together; the exact verified Issuing SPKI, not a root or
display name, must match the authenticated enrollment. Cross-signed certificates
for the same key remain one registration. Keys cannot belong to two authorities
or cross operational/manufacturer/registry roles. Empty roots/issuers define a
token-only authority; the default bootstrap registration is `local`.

`[push].require_client_certificate = true` requires registered Issuing certificates
and enables mTLS. An optional combined `client_ca` handshake pool cannot bypass
the post-handshake SPKI/authority check. Customer operational credentials on A/B
hardware require an explicit pairing; do not combine customer manufacturer keys
with the A/B keys. Hardware enrollment uses [navcontrol](../../../docs/CONTROL-PLANE.md).

### `authority_file` — authorities shared with navcontrol

`authority_file` names a separate TOML file holding only the `[[operational_authority]]` and
`[[manufacturer_authority]]` tables, with the same keys and checks as inline tables. The
enrollment control plane loads that file alone through `LoadAuthorities`, so it registers
exactly the collector's authorities without reading the collector's DSNs or push TLS key. The
file holds certificate and public-key paths only. It must be a regular file that is not group-
or world-writable, because whoever can write it can register signing keys. Inline authority
tables beside `authority_file` are an error rather than a merge. An empty operational list keeps
the token-only `local` default, as it does inline. `LoadAuthorities` requires an operational
authority, skips the collector's push requirement and ignores `registry_state`: that file is the
collector's private rollback record, and the control plane keeps its own floor in PostgreSQL.

### `[fleet_report]` — the opt-in field report to the manufacturer

Off unless `url` is set; the other keys without `url` are an error rather than a quiet no-op.
`url` must be `https://` with a host and no credentials. `manufacturer_authority_id` must name a
configured `[[manufacturer_authority]]`, and only boards enrolled under it are reported.
`token_file` holds the manufacturer's token on one line and must not be group- or
world-accessible; it is read at load, so `-check-config` catches a bad one, and again for every
attempt, so it can be replaced without a restart. `interval` defaults to 24 hours and must be at
least one. `internal/fleetreport` builds and sends the report; the format, what it carries and
how each response is treated are in [docs/FLEET-REPORTS.md](../../../docs/FLEET-REPORTS.md).

### `[[federation.export_grant]]` — directed egress authorization

These rows do not start a peer connection. They are parsed into the transport-independent
`internal/federation.ExportGrant` gate now so a later transport cannot exist without the policy
edge already being testable. Every grant names one source collector and destination peer, at
least one organization/collection/observer selector, allowed signals/data classes, maximum
attribution and retention, one or more purposes, a required validity window, approver,
revision, and enabled state. A selector-free row is rejected rather than interpreted as a
wildcard.

The grant is only half the decision: each send must also pass the immutable receipt policy and
the current owner policy. A peer HELLO/subscription may narrow these values but never widen them.

### `[[integrity.station]]` — station installations

Every station's integrity checks run without configuration. An installation adds the checks
that depend on how the antenna is mounted ([proposal](../../../docs/proposals/STATION-ASSURANCE.md)):
a `fixed` station gets the static-position and stationary-velocity checks, and a `mobile` one the
motion bound, which needs `max_speed_mps`. A fixed station's surveyed `position` defaults to its
`[[reception.station]]` position; setting both to different values is rejected so the survey has
one home. A `[[reception.station]]` is a fixed site by definition, so one without an
`[[integrity.station]]` entry is resolved as a fixed installation at its position, and a mobile
installation cannot have one. `IntegrityStations` returns the resolved installations.

A surveyed installation supplies the public marker for an attributed fixed station.
The `coarse` metadata tier rounds both coordinates to 0.1° and omits height. The
`full` tier permits surveyed coordinates and height at their configured precision.
For a mobile installation, set `derived_location = true` in its
`[serve.public_station."<observer>"]` table to publish a receiver-derived 0.1° cell.
The default is off. Both tiers use the same coarse cell for derived locations.

`[[integrity.baseline]]` pairs two stations whose antennas are a known distance apart; the
pair is added to both installations. `distance_m` defaults to the distance between the two
surveyed positions and, when both are given, must agree with it within a metre. A station
belongs to at most one pair, and a pair needs no other installation.

`[integrity.station.barometer]` opts a surveyed fixed station into regional-pressure and
barometric-height checks. It must name the exact reported channel (`bmp388`, `bmp384`, `bmp580`,
`bmp581`, or `ms5607`), set `vented = true` only after the installed pressure path has been
qualified, and provide `relative_uncertainty_pa`. That uncertainty covers the installed
channel's repeatability, temperature behavior, vent response, mounting, and calibration; it is
not merely a data-sheet typical value. Omission disables both pressure checks. The collector
does not infer qualification from the presence of telemetry.

### The two identity validators

```go
func ValidObserverID(s string) bool
```

Whether a station name can serve as a canonical observer identity bindable to an mTLS
certificate. The push handshake compares the certificate's single DNS SAN **byte-for-byte**
against this name, so it must be nonempty, at most 253 bytes (the DNS name bound), and contain
only ASCII letters, digits, `.`, and `-` — **no case folding, no Unicode aliases.** Enforced at
config load whenever `push.client_ca` is set, so an unbindable station name fails
`-check-config` instead of locking the observer out at connect time.

The sibling `wire.ValidSession` uses a deliberately similar charset, so a session identity can
never smuggle JSON or SQL metacharacters into logs or the historian ledger.

```go
var IntervalRe = regexp.MustCompile(`^[1-9][0-9]* (minute|hour|day|week)s?$`)
```

The allowlist for `[store]`'s `raw_retention` and `compress_after` (`"7 days"`, `"1 hour"`). This
is the **sole definition** — `../store/store.go` references this one rather than keeping a copy
 — and it doubles as the **injection guard** for that string's later interpolation into
Timescale policy DDL. It must never be relaxed.

### Warnings vs errors

`Config.Warnings` carries non-fatal findings surfaced at startup and by `-check-config`
:

- a group- or world-readable config file holding credentials,
- a non-loopback bind of an unauthenticated surface.

These are warnings rather than errors because each has a legitimate deliberate mode — a
secret-less dev config, remote Prometheus scraping behind a firewall. But **never a silent one**.
A world-readable `tls_key`, by contrast, is rejected outright.

---

## Tests

`config_test.go` covers loading from explicit and default paths, defaults applied to each
duration field, the identity validators (including the case-fold and Unicode rejections), the
interval allowlist, and the warning-vs-error split. `hardware_trust_test.go` covers the
`[[manufacturer_authority]]` section with real key files and signed registries.

```sh
go test ./internal/config/
```

---

## See also

- `../../navlistener.toml.example` — the commented reference config.
- `../../deploy/freebsd/navlistener` — how rc.d invokes `-check-config` before starting.
- `../../../docs/DESIGN.md §5` — the optional-stage design.
- `../../../docs/COMMISSIONING.md` — commissioning records, the session proof and the registry.
