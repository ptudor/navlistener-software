# navlistener — the GNSS collector architecture

**Status: implemented and ready to configure and deploy.** This document describes
the current `navlistener` collector and feeder architecture, with planned extensions
marked separately. Start with the [build and run guide](../README.md#build-and-run-locally)
and [deployment notes](../go/deploy/README.md). The [coverage matrix](CONSTELLATIONS.md#1-coverage-matrix)
records which signals are decoded, captured only, or deferred.

It is written for developers who know Go and networking but not GNSS internals.
GNSS terms are defined on first use; the equations are in [MATH.md](MATH.md).

> Receivers ship raw broadcast navigation frames over an authenticated,
> spooled, acked TLS link to a central Go daemon that decodes supported navigation signals,
> propagates orbits and clocks, monitors integrity, optionally stores raw frames and decoded
> data in TimescaleDB, and serves versioned JSON feeds and an event stream.
> ESP32 observers also compare local reception with collector forecasts and own
> their alarm state and persistent incident history. Stationary GPS observers
> keep a local sidereal C/N₀ reference and compare it with the collector's
> reference before raising the received-power alarm; the historian makes the
> collector reference durable across restarts.

---

## 0. What GNSS collection actually is (orientation)

A GNSS satellite continuously broadcasts a low-rate **navigation message** interleaved with
its ranging signal. That message contains, per satellite (SV):

- **Ephemeris** — a compact orbit model (Keplerian elements + perturbation terms, or for
  GLONASS a Cartesian state vector) valid for a couple of hours, from which a receiver
  computes the SV's precise position at any instant. Re-broadcast every ~30 s, refreshed
  every ~2 h with a new **IODE/IOD** (issue-of-data) tag.
- **Clock correction** — polynomial coefficients (`af0, af1, af2`) that map SV time to
  system time, plus group-delay terms per signal.
- **Almanac** — a coarse, long-life orbit model for *all* SVs (for acquisition).
- **Health, accuracy (URA/SISA), ionospheric coefficients, time-system offsets,** and
  constellation-specific extras (Galileo OSNMA protocol data, SBAS corrections, QZSS
  disaster messages, …).

A commercial receiver (u-blox F9P/F9T, Septentrio mosaic) demodulates the signal and can
hand us the **raw broadcast bits** of each navigation frame *before* it interprets them —
u-blox as **UBX-RXM-SFRBX**, Septentrio as **SBF** nav-bit blocks, or as **RTCM3** captured
ephemeris messages. `navlistener` collects those raw frames from many receivers, decodes them
itself, and does something no single receiver can: compares what *different* receivers heard,
and compares each new ephemeris against the last, to catch orbit/clock discontinuities,
spoofing, and unhealthy satellites — the **integrity** mission.

Why collect raw frames instead of the receiver's already-computed positions? Because (a) a
decoder bug must be fixable in *one* place and replayable over stored history, (b) the raw
bits are the forensic system of record, and (c) integrity monitoring needs the *broadcast*
values, not a receiver's smoothed solution. This is galmon's central insight and we keep it.

---

## 1. The five-stage pipeline

`navlistener` is one long-running Go process, five in-process stages — the same skeleton as
`radiolistener`, so the two are structurally familiar:

```
  INGEST (N receivers)  →  DECODE  →  PROPAGATE + INTEGRITY  →  PERSIST   →   SERVE
  raw nav frames over      gnss module      per-SV ephemeris store;   TimescaleDB    the native v2 API:
  GNF1 (authenticated      frame decoders   Kepler/RK4 ECEF; orbit-   (raw frames +  svs/global/observers/
  push) + dev-LAN pull     → typed nav      disco + clock-disco vs    decoded +      almanac/sbas feeds,
  from our own receivers   messages         last eph; health/URA;     events)        events + SSE
                                            capability + RF checks
```

(Radiolistener's NORMALIZE and FUSE stages are GNSS-specific here — DECODE and
PROPAGATE+INTEGRITY — but the skeleton and the stage boundaries are the same.)

### Stage 1 — Ingest: forward raw navigation frames

Mature receivers already demodulated the signal on the observer's box; we read their raw
nav-frame output and forward it untouched. Per source:

| Source | Producer (on the receiver) | Raw frames `navlistener` consumes |
|---|---|---|
| **u-blox** | the F9P/F9T/F10 itself | **UBX-RXM-SFRBX** (raw nav words, per gnssId/sigId) + **UBX-RXM-RAWX** (pseudorange/Doppler/carrier-phase) + **UBX-NAV-SAT/SIG** (C/N0, el/az, prRes) + **UBX-NAV-HPPOSECEF/PVT** (receiver position) + **UBX-MON-HW/MON-RF** (jamming; MON-RF on F9+). |
| **Septentrio** | mosaic-X5 / PolaRx / mosaic-G5 | SBF blocks are framed, CRC-checked, and raw-persisted. **Navigation pages are decoded centrally:** the GPS, QZSS, GLONASS, Galileo and BeiDou raw-navigation blocks marked decoded in [CONSTELLATIONS.md §2.2](CONSTELLATIONS.md) are converted to the equivalent UBX frame and go through the same decoders. One block of receiver telemetry is decoded: ReceiverStatus, for its front-end gains ([DEFENSE-PNT.md §2](DEFENSE-PNT.md)). Every other block is capture-only. |
| **RTCM3** | any RTCM source / caster | **Capture-only:** ephemeris/SSR messages are framed, CRC-checked, and raw-persisted; live navigation/SSR decode is planned. |

The `gnss/frame` navigation decoders and orbit propagation live centrally. ESP32
observers parse receiver telemetry locally for reception comparison, received-power
history, and alarms
([RECEPTION.md](RECEPTION.md)). Ingest is a **registry
of thin connectors** — read a local feed → frame → ship — so a new receiver type (Unicore,
Quectel, a bare NMEA+RTCM caster) is one connector, not a rewrite.

Two ingest modes, exactly as radiolistener:
- **Dial** (dev / our own boxes): `navlistener` opens a TCP connection to a known receiver's
  UBX/SBF port on the LAN. Trusted RF, unauthenticated (we control the box).
- **Push** (the fleet): the C `navfeeder` on each receiver connects *out* to the collector's
  authenticated push endpoint over TLS (GNF1). This is the production path.

### Stage 2 — Decode: the `gnss` library (top-level module)

Each raw frame is dispatched by `(gnssId, sigId)` to its ICD decoder, which reverses the
receiver's word packing back to ICD bit order, checks parity/CRC, and fills a typed nav
message (ephemeris / almanac / iono / time-offset / health). See `docs/CONSTELLATIONS.md` for
the per-constellation frame layouts and `docs/MATH.md` for what the fields *mean*. A frame that
fails CRC is dropped from decode but its raw bytes are still persisted (forensic record).

### Stage 3 — Propagate + integrity: the part that's really ours

- **Per-SV state** (`internal/state`): a sharded `map[SVKey]*SVState` keyed by `name@sigid`,
  holding the current + previous ephemeris (the **ephemeris store**), clock model, health,
  URA/SISA, per-receiver reception (`perrecv`), and derived integrity signals.
- **Propagation:** propagate supported ephemerides to the current epoch via the Kepler or
  GLONASS-RK4 propagator → ECEF position. RF monitoring uses receiver-reported elevations;
  per-observer geometry in the satellite feed remains planned.
- **Integrity computation** (`docs/INTEGRITY.md`): when a *new* ephemeris (new IOD) arrives,
  propagate **both** the old and new sets to the same epoch and record `orbit-disco =
  |Δposition|`; record `time-disco =` the clock-offset jump; track health, accuracy, OSNMA
  data presence, receiver capabilities, and RF telemetry. Fresh decoded receptions supply
  a per-source confidence count; Galileo cross-signal comparisons check broadcast agreement.
  Per-receiver **delta-Hz**, RTCM SSR comparisons, cross-receiver element comparisons, and
  cryptographic OSNMA verification remain planned. See [INTEGRITY.md](INTEGRITY.md) and
  [DEFENSE-PNT.md](DEFENSE-PNT.md) for the implemented detectors and remaining gates.

### Stage 4 — Persist: raw + decoded, TimescaleDB, ingest-time organized

Same discipline as radiolistener (see `docs/OUTPUT.md §4` for the schema): a `nav_frames`
hypertable holds the **raw frame bytes + the decoded jsonb** side by side, organized on the
near-monotonic ingest clock, tagged with `decoder`/`decoder_ver` so a decoder fix can re-run
history. `gnss_snapshots` stores periodic feed dumps; `gnss_events` stores confirmed integrity
transitions. Raw frames are batched with `pgx CopyFrom`; compression and retention follow
configured policy. Persistence is enabled when `[store].dsn` is set.

### Stage 5 — Serve: the native API

Live feeds and SSE are served from in-memory audience views and event brokers; historical
queries use the optional database. Persisted events also notify external PostgreSQL listeners.
Ingest and serving use separate listeners and authorization. Public and authorized private
audiences have separate state, events, and caches. Enable the read API with `[serve].addr`
and configure its TLS front and access policy as described in [OUTPUT.md](OUTPUT.md).

---

## 2. The GNF1 wire (feeder ↔ collector)

`navfeeder` speaks **`GNF1`** — the same length-prefixed, TLS, zstd-negotiated, acked framing
as radiolistener's `RLF1`, carrying **raw nav frames** instead of decoder text. Reusing the
shape means one mental model and a near-verbatim port of `radiolistener/feeder/feeder.c`.

```
  "GNF1"  then  [1B type][4B big-endian length][payload …]      (over TLS 1.2/1.3)
```

| Frame | Dir | Payload |
|---|---|---|
| `HELLO` (0x01) | feeder→collector | JSON `{token, station, feed, sw, session, zstd?, evidence?, reception?, sbf?}` — `feed ∈ {ubx, rtcm, sbf}`; an `sbf` feed must name its record format, `"sbf":1` (SBF record format 1, below), and no other feed may; NMEA is unimplemented. **`session` is REQUIRED** (regression fix, contract revision 2026-07-31): an opaque boot identity (1..64 chars of `[A-Za-z0-9._-]`; reference implementations use 32 hex chars) minted fresh whenever the feeder's DATA sequence space restarts from zero and reused while it continues — the C feeder persists it in each disk-spool header and replays prior-run files on separate connections under their original sessions; every process uses a fresh session for new captures; the ESP32's RAM-only ring mints one per boot. The collector's replay-dedup identity is (canonical authenticated observer, session, seq); the session is never trusted as observer identity. A HELLO without a valid session is rejected before WELCOME |
| `WELCOME` (0x02) | collector→feeder | JSON `{ok, error?, ack_interval_ms?, zstd?, durable_ack?, hardware_trust?, evidence_error?, sbf?}`; `sbf` confirms the record format of an `sbf` session, and a HELLO naming no format or an unknown one is refused with `"unsupported sbf format"`. **Normative: the compact Go `encoding/json` spelling** — servers MUST emit `"ok":true` / `"zstd":true` with no space after the colon (see the note below) |
| `DATA` (0x03) | feeder→collector | `[8B seq][framed raw record]` — see the record shape below |
| `ACK` (0x04) | collector→feeder | `[8B seq]` the **durable watermark** for this session (regression fix, revised by regression fix 2026-07-31): the highest seq through which every *received* sequenced frame has been durably resolved — committed by the historian (or deduped against an already-committed ledger claim), quarantined as unfixable, or classified never-persistable (raw observables or malformed input). Navigation, board and receiver-RF rows share the ledger claim. The feeder prunes its spool up to the ack, so the ack stalls — rather than data being lost — while the collector's database is down; the feeder's ack-stall watchdog (10 min) cycles stalled connections for replay. If the collector loses its dedicated historian ownership session, it shuts down and the feeder reconnects after recovery. A collector running **without** a historian acks on receipt (the explicit live-only mode; the spool contract is then best-effort by configuration). The gap rule is unchanged: never-received sequences are skipped past, not waited for; reconnect replay makes any resulting duplicate harmless |
| `PING`/`PONG` (0x05/0x06) | both | keepalive |
| `UPDATE_CONTROL` (0x09) | collector→feeder | a versioned 36-byte update command ([software updates](../esp32/docs/SOFTWARE-UPDATES.md)) |
| `EVIDENCE` (0x0A) | feeder→collector | a commissioned device's hardware evidence — its manufacturer-signed commissioning record and, for a locked board, its microcontroller key and a proof bound to this TLS session. Sent once, straight after a `HELLO` with `"evidence":true` and before `WELCOME`; never valid later. Layout and evaluation are normative in [COMMISSIONING.md §6](COMMISSIONING.md) |
| `RECEPTION_EXPECTATION` (0x0B) | collector→feeder | Five-minute station forecast, up to 552 bytes; negotiated by HELLO `"reception":1` or newer. [Contract](RECEPTION.md) |
| `SNAPSHOT_REQUEST` (0x0C) | collector→feeder | Expiring, scoped repoll-and-submit request, 20 bytes. [Contract](RECEPTION.md) |
| `RECEPTION_POWER` (0x0D) | collector→feeder | Received-power companion for the exact 0x0B entry order, up to 2,088 bytes; HELLO `"reception":2`. [Contract](RECEPTION.md#version-2-received-power-contract) |
| `SIGNED_DATA` (0x07) | feeder→collector | *(hardware tier, vNext)* a `DATA` batch + trailing ATECC ECDSA signature over `board_uid ‖ rtc_unix_ns ‖ sha256(payload) ‖ counter` |

**`WELCOME`'s compact spelling is part of the wire contract, not an implementation detail**
. The edge feeders — `feeder/navfeeder.c` on OpenWrt routers, `esp32/components/gnf1`
on an ESP32-C6 — accept the handshake by matching the literal byte sequences `"ok":true` and
`"zstd":true`, deliberately trading a JSON parser they cannot afford for a substring match.
Whitespace-formatted-but-equivalent JSON (`"ok": true`) is therefore *rejected*: a second
collector implementation, or a proxy that re-serializes the payload, would leave every feeder
in a permanent reconnect loop with no accepted welcome. Emit compact JSON. The constraint is
repeated at the write site (`wire.MarshalWelcome`) and regression-guarded end-to-end by the
`TestNavfeeder*` suite, which runs the real C feeder against the real collector.

**The raw record inside a `DATA` frame** carries just enough envelope for the collector to
dispatch without decoding: `{recv_unix_ns (from the observer/RTC), gnssId, svId, sigId,
freqId (GLONASS FDMA channel, `k = freqId − 7`; 0 otherwise), frame_type (GNF1 nav-type from
the registry in CONSTELLATIONS.md), raw_bytes}`. For UBX the
feeder can forward the whole SFRBX message verbatim and let the collector split it; the record
envelope is what lets a Septentrio and a u-blox feeder converge on one collector code path.

**SBF record format 1.** The one-byte `frame_type` cannot name an SBF block number, so a
Septentrio feeder carries each block whole. Its HELLO says `"feed":"sbf","sbf":1`, and it sends
SBF records only after a WELCOME that accepts the session and repeats `"sbf":1`; a collector
that does not know the format refuses the HELLO, so neither side guesses. On such a session every
record that is not telemetry (`frame_type` 0x01–0x0F, unchanged on every feed) has `frame_type`
0x80 (`SbfBlock`, [CONSTELLATIONS.md §6.3](CONSTELLATIONS.md#63-receiver-native-records)), zero
`gnssId`/`svId`/`sigId`/`freqId`, and as its raw bytes one complete block exactly as the
receiver sent it: the `$@` sync, CRC, ID (block number and revision) and Length, then the body
and padding, Length bytes in all. The collector checks the sync, that Length equals the record's
size and is a multiple of four, and the CRC, and then stores the block as a dial-mode SBF capture
is stored: the block number, the eight original header bytes and the body, so it rebuilds byte
for byte ([OUTPUT.md](OUTPUT.md)). A record that fails is dropped under `sbf_block` and acked as
permanently malformed. A later format would take a new `sbf` value, offered in the HELLO and
confirmed in the WELCOME the same way.

Resilience (galmon's "never go down," radiolistener-proven): a bounded RAM ring with monotonic
sequence numbers; replay all unacked frames on reconnect; spill the oldest to a disk spool on
overflow (`--spool-file`, with `--spool-disk-mb` cap) that survives reboot; backoff-reconnect
forever (exponential, 30 s cap), never exit. zstd (feeder→collector direction only, ACKs stay
plaintext) gives ~3–4× on the repetitive nav bitstream. TLS: the collector floor is 1.2, and
the C feeder **pins TLS 1.2 exactly** — radiolistener's regression fix finding: its split reader/writer
threads on one SSL object are unsafe under TLS 1.3 KeyUpdate — a constraint `navfeeder`
inherits with the port. Every frame length is validated against `MaxFrameLen` (1 MiB, RLF1
parity) before allocation; that bound is shared with HELLO and telemetry, so the collector
additionally refuses a navigation record body over 4 KiB on the `ubx` and `rtcm` feeds (the
largest legitimate frame of either is well below that), and an SBF block over 65,532 bytes, the
most its 16-bit Length can describe, under the acked permanent-malformation policy; its
historian queue is bounded by bytes as well as by frame count.

**Wire implementation.** GNF1 uses a fixed record header that can be implemented
in a small C binary or ESP-IDF firmware. Adapters for other wire formats run
as separate programs.

---

## 3. Node identity & the hardware observer

`navlistener` supports configured observer credentials for standalone deployments
and the dedicated Go [`navcontrol`](CONTROL-PLANE.md) enrollment API. The database
provider reads versioned SQL views for active credentials, ownership, memberships,
feed grants, capabilities, and publication policy; it does not join application
tables directly. Cache invalidation and active-session rechecks enforce policy
changes. See the [authorization guide](../go/internal/authorization/README.md) for
the required views and [GROUPS-AND-FEDERATION.md](GROUPS-AND-FEDERATION.md) for
implemented collector behavior and the remaining federation work.

The collector's credential tiers are:

1. **Bearer token** (bootstrap) — SHA-256 stored, shown once.
2. **Software mTLS cert** — a single DNS SAN = `receiver_id` (see the note below; the *SAN*, not
   the CN, is what the collector matches).
3. **Hardware-backed mTLS cert** — the collector requires verified manufacturer
   attestation and credential binding before assigning this tier. Core attestation v1
   formatting, signing, verification, and the [`mfgattest` CLI](../go/cmd/mfgattest/README.md)
   are implemented. The ESP32 ATECC key/enrollment path and `SIGNED_DATA` transport
   remain planned; current ESP32 firmware uses bearer authentication. The hardware
   identity contract is in [HARDWARE-OBSERVER.md](HARDWARE-OBSERVER.md), and firmware
   implementation status is in [esp32/docs/PLAN.md](../esp32/docs/PLAN.md).

Each enrollment selects separate operational and manufacturer authorities. The
verified immediate Issuing-intermediate SPKI must map to the operational
authority; a shared root or issuer name is insufficient. Manufacturer keys,
registry keys/floors and product policies are selected from the enrolled
manufacturer before examining evidence. Explicit policy can pair a customer's
operational authority with NavListen-manufactured hardware without changing its
provenance. No flat cross-customer trust list exists.

**The exact certificate shape is enforced, not conventional** (`matchPeerIdentity`,
`go/internal/ingest/push.go`): the chain's leaf must carry **exactly one DNS SAN**, byte-equal
to the canonical observer id, and that id must satisfy `config.ValidObserverID` — `[A-Za-z0-9.-]`
only. The comparison is byte-exact rather than DNS-case-insensitive, so the rendering is fixed by
convention and not negotiable per device: a hardware observer is
**`board-<four lowercase hex kind digits>-<full lowercase UID hex>`**
(`board-0003-00112233445566778899aabbccddeeff`), defined in [BOARD-IDENTITY.md](BOARD-IDENTITY.md).
Names beginning `board-` are reserved for hardware enrollment. Rationale and the rejected
alternatives are in `docs/HARDWARE-OBSERVER.md §4.2`. A CSR that sets only a CN is rejected at
handshake.

> Authentication binds a connection to an observer. It does not establish that
> the received signal or the observer's timestamp is correct. Orbit, clock, and RF
> checks provide separate evidence about plausibility.

**Hardware evidence is a separate, optional step of the same handshake.** The credential above
says *which observer* is connected; it says nothing about what is running on the board, and a
device's own `trust_profile` report is only a label. A commissioned device therefore also
presents evidence, which the collector verifies itself against pinned manufacturer keys and
stamps on every receipt of the session as `hardware_trust` — `none`, `open`, `test` or
`trusted` ([COMMISSIONING.md](COMMISSIONING.md)). Three properties shape the implementation:

- **Evidence is read only after the HELLO authenticates**, under the handshake deadline and a
  2048-byte cap, so an unauthenticated connection can never make the collector parse a record
  or verify a signature. A `HELLO` that announces evidence and sends something else is a
  protocol error and the session is refused, because the stream cannot be resynchronised.
- **Evidence labels data and never gates admission.** Evidence that proves nothing leaves the
  session at `none`; `WELCOME` carries the result and the rejection reason for the device's
  journal. Refusing the session would discard observations an unattended station cannot send
  again.
- **It is not part of the authorization context.** No authorization source resolves it, the
  periodic session recheck ignores it, and a difference between two sessions of one observer
  is not a policy change and resets no audience. The signed registry can withdraw a board
  while it is connected; that session is closed at the next recheck so the reconnect is
  evaluated against the registry then in force.

**Capability monitoring is implemented.** Configured sources and authorized push
observers carry declared signal capabilities. The collector compares them with
decoded receptions to flag impossible or missing signals. Receiver capability
probes can supply these declarations; control-plane integration must expose them
through the authorization contract.

---

## 4. GPL isolation — the `galmon-bridge` adapter

The Apache-2.0 core must never link GPL code. Interop lives entirely in an **optional,
separate, out-of-process** binary:

```text
galmon.eu <--> optional RNIE/protobuf adapter <--> GNF1 socket <--> navlistener
```

- The planned `galmon-bridge` adapter translates RNIE/protobuf and GNF1 over a
  local socket, allowing observations to be shared between systems.
- The adapter is a separate optional program with its own licensing requirements.
  The Apache-2.0 core does not link its code or import its protocol schema.
- An import-graph test enforces this separation.
- Numerical validation can compare captured outputs from independent
  implementations without incorporating their code into the core.

**Independent numerical comparison.** A separately obtained galmon executable can
serve as a differential-test oracle over the same captured frames. It and the
runtime bridge are not bundled in this checkout. Current validation uses the tests
and fixtures described in [MATH.md §12](MATH.md#12-validation-strategy-how-we-know-the-math-is-right).

---

## 5. Configuration & deployment

TOML at `/usr/local/etc/navlistener/navlistener.toml` (never `.env`), `-config` flag, FreeBSD
**rc.d** deployment is provided in `go/deploy/freebsd`. Configuration covers logging,
metrics, state, persistence, serving, identity, authorization, and ingest. Each `[[ingest]]`
is a connector (`type = ubx|sbf|rtcm|ntrip`, `addr`). `[push]` is the authenticated fleet
endpoint (token + optional mTLS
`client_ca`), separate listener from `[serve]`. Prometheus `/metrics` + `/healthz` on
loopback; counters for SVs tracked, frames/s/constellation, decode failures, receiver up/down,
integrity events, DB lag, per-observer drops — so it slots into the same Zabbix/Prometheus
monitoring as radiolistener.

`navlistener -check-config` validates the config with full startup parity : it
stat/loads the `[push]` TLS keypair and `client_ca`, parses the `[store]` DSN, and
PEM-validates every ntrip `ca_file` — so it **fails on a host whose certs are not yet
provisioned**. That is deliberate (a config that passes `-check-config` must also start), but
it means the check belongs *after* cert provisioning in any deploy runbook, not before.

---

## 6. Engineering priorities

**Architecture:** central navigation decoding and orbit propagation, local reception
analysis with network forecasts and local/server sidereal C/N₀ history; raw-frame-as-record;
spool+ack+replay resilience; the generic Keplerian propagator abstraction; the integrity
signal set (orbit-disco, time-disco, delta-Hz, health/SISA, RTCM precise-vs-broadcast); the
debounced alert state machine; the compact live-feed contract
(svs/global/observers/almanac/almanac-records/sbas/has/l1s — reshaped to our own contract,
`docs/OUTPUT.md`).

**Implementation priorities:**
- **Signal coverage** with explicit implemented and deferred status (`docs/CONSTELLATIONS.md`).
- **Consistent propagation** using per-constellation constants, rotating-frame GLONASS
  coordinates, and the required epoch-wrap corrections.
- **Untrusted-input checks:** bound frame reads and allocations, validate strings,
  synchronize shared state, and fuzz decoders (`go test -fuzz`).
- **A reusable math library** with independent numerical validation.

---

## 7. Non-goals

- **We do not demodulate raw RF.** The receiver's correlator does that; we start at the
  demodulated nav frame. (An SDR front-end is out of scope, same as radiolistener's Rust note.)
- **We do not compute PVT/RTK solutions.** That's the receiver's job and `tudorgps`'s lab; we
  monitor the *broadcast*, we don't navigate.
- **We do not gold-plate.** Every civil signal we can decode, decoded well; no speculative
  support for signals no receiver in the fleet can hear.

### C spool recovery and migration

The feeder holds an exclusive sibling lock for the lifetime of the process.
An open, seek or read failure that stalls the same record for 30 seconds releases
the delivery loop while preserving the file. A damaged record or a short file
within a previously complete extent leaves a hidden `.filename.repair` marker
beside the spool. Remove the marker only after repairing the file, then restart
the feeder to retry recovery.

The NAVSPO01 bytes are unchanged. At startup, a valid prior-run `--spool-file F` is moved to `F.replay.<session>` with a hard link and directory fsync before the old name is removed. Existing replay files are discovered on every restart. They are immutable and sent on separate GNF1 connections under their original session; after durable ACK and removal, the consumer advances to the next file and finally the current capture session. New captures always start a fresh random session, including while old files wait for the collector. Missing entropy delays startup instead of deriving a repeatable identity from an RTC-less clock. Older builds must not be used to drain this new multi-file layout.

Retained files share the configured disk byte budget with the current file, and at most 256 replay files are admitted at startup (at that cap the current file is preserved but not archived, disk overflow is disabled for the run, and live delivery waits behind the admitted files). A fully acknowledged replay file that cannot be removed (permissions, an immutable flag) is retired from the replay list anyway after 30 seconds of failed removal, with one log line: its records are durably acknowledged, so the re-delivery after the next restart is dedup-safe, and the live session is never blocked behind it. Failures to read, validate, archive, or enumerate evidence disable new disk overflow for that run while fresh RAM capture continues. Original uncertain files remain for filesystem repair and a restart; they are never overwritten. Only a clean EOF permits discarding a torn final record; corrupt lengths, nonincreasing sequences, short session headers, and read errors preserve the file. Recognizable pre-session headerless records remain unsupported and are discarded with a diagnostic.

A crash between archive linking and unlinking can leave both names; recovery recognizes the same inode, and collector deduplication makes repeat delivery harmless. Append rollback can lose a torn tail but cannot make a new observation reuse an old identity. Orderly shutdown flushes only the current session's unacked RAM records and fsyncs them; existing replay files retain their original bytes. When that flush cannot spool (disk appends disabled after an incomplete recovery, or the live budget consumed by retained replay files) the dropped count is logged before exit rather than silently lost behind the "flushing" line. As before, unclean power loss may lose a page-cache/RAM tail, and configured overflow limits may drop records. Neither case extends a recovered session with new content.

Durable receipt tracking is capped at 1,024 sessions, 64 sessions per observer, 4,096 unresolved received sequences per session, and 65,536 unresolved sequences overall. A frame that would exceed these budgets closes the push stream before decoder handoff and is counted under `navlistener_durable_receipts_rejected_total{reason}`; it is not added to the watermark. Reconnects can always re-admit an already tracked hole, allowing historian recovery to release space. Fully resolved sessions idle for seven days are reclaimed. A session with unresolved holes is never acknowledged, but once it has been silent for one hour — far past every feeder's ACK-stall/reconnect window, so its replay copy is gone (a power-cut feeder restarts under a new session) — its holes are abandoned and counted under `navlistener_durable_holes_abandoned_total{source}`; a feeder that reappears with that session simply re-tracks what it replays. Without this, unrecoverable holes consumed the budget permanently and one crash-looping observer could fill the session table for every other feeder. Capacity sweeps are rate-limited to once per minute. The indexed per-session minimum makes ACK lookup constant time, while receipt and commit bookkeeping take logarithmic time within the fixed per-session budget. Live-only collectors retain receipt-based ACK behavior.

Audience projection stores suppress receiver-level decode, validation, CRC, capture-only, ionosphere-pair, and expiry counters, and do not write process-wide live-SV gauges. The operator store processes each physical input once and owns those metrics. Public event, public feed, organization, and collection stores still decode independently for disclosure isolation; no tenant identifiers are added to metric labels.
