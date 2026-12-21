# `internal/state` — live per-SV state and the integrity *compute*

**Headline:** the part that's really ours. Every raw frame lands here, gets decoded by the `gnss`
library, folded into a per-satellite×signal record, propagated to now, and differenced against
the previous ephemeris to produce orbit-disco and time-disco. This is the stage that turns a
stream of bits into an opinion about whether a satellite is behaving.

---

## Index — what's in this folder

| File | What it is |
|---|---|
| `state.go` | The core: `Store`, `Key`, the sharded map, `Apply`'s per-constellation dispatch, the eight `applyXxx` folders, `computeDisco`/`computeGloDisco`, `Propagate`, `Expire`. |
| `feed.go` | The `Feed*` read models — the JSON shapes `serve` publishes. |
| `capability.go` | The empirical capability fingerprint and `CapabilityDiff`. |
| `rf.go` | PNT-defense Tier-0: RF telemetry → per-station jamming and spoof-gate metrics. |
| `integrity.go` | Per-station integrity checks: receiver solutions, board pulse timing, NAV-SAT fits and MON-RF reports feed `internal/integrity`; `FeedStationIntegrity` serves the assessments. |
| `iono.go` | The measured dual-frequency ionosphere per receiver. |
| `has.go` | The Galileo High Accuracy Service: E6-B pages assembled into messages per station, the corrections they carry, and the `has` feed. |
| `l1s.go`, `l1s_terms.go` | QZSS L1S: each satellite's SLAS augmentation messages, the disaster and crisis reports kept once each, the `l1s` feed, and the terms the reports are passed on under. |
| `beidou_bcnav1.go` | BeiDou B1C: the three B-CNAV1 subframes folded into the `C##@6` entry. |
| `snapshot.go` | The compact `/debug/state` diagnostic view. |
| `*_test.go` | The test files — per-constellation folding, disco computation, health, expiry, capability, RF, and the regression guards. |
| `README.md` | This file. |

Imports `github.com/ptudor/gnss` (all of it), `internal/ingest` (for `RawFrame`), and
`internal/metrics`.

---

## Summary

### The data model

```go
type Key struct {
    G   gnss.GNSSID
    Sv  int
    Sig int
}
func (k Key) Name() string  // "G05@0", "J03@0", "E14@3"
```

**One entry per satellite × signal**, not per satellite. That's deliberate and load-bearing:
Galileo's E1-B I/NAV and E5a F/NAV carry the same ephemeris on different signals, and keeping
them as separate entries (`E14@0` and `E14@3`) is what makes the cross-signal integrity
comparison possible at all. Same for GPS L1 C/A vs L2C CNAV, and BeiDou B1I vs B2a.

### Concurrency

The store is **sharded, and each shard is mutex-guarded.** Ingest goroutines fold frames
concurrently while the serve side reads race-free. No unlocked shared map anywhere — that's the
C1–C11 discipline, and `make race` is the enforcement.

Shard count comes from `[state].shards`.

### The public surface

```go
func New(n int) *Store
func (s *Store) Apply(f *ingest.RawFrame)          // fold one frame
func (s *Store) Propagate(now time.Time)           // re-propagate every current ephemeris
func (s *Store) Expire(now, ttl)                   // drop SVs unseen for ttl
func (s *Store) ExpireStations(now)                // drop stale sbas/rf/almanac/has/l1s entries

func (s *Store) FeedSVs(now) map[string]FeedSV     // the svs feed
func (s *Store) FeedGlobal(now) GlobalFeed
func (s *Store) FeedAlmanac(now) map[string]AlmanacEntry
func (s *Store) FeedAlmanacRecords(now) []AlmanacRecord
func (s *Store) FeedSBAS(now) map[string]SBASEntry
func (s *Store) FeedHAS(now) *HASFeed              // nil until a service page arrives
func (s *Store) FeedL1S(now) *L1SFeed              // nil until an L1S message arrives
func (s *Store) FeedStationRF(now) map[string]StationRF
func (s *Store) FeedStationCapabilities(now) map[string][]StationCapability
func (s *Store) FeedCapabilityReports(now) map[string]StationCapReport
func (s *Store) Snapshot(now) Snapshot             // /debug/state
func (s *Store) SBASDetect(now) map[string]SBASEntry
func (s *Store) LiveReceivers(now) int
func (s *Store) StationLastSeen(now) map[string]int
func (s *Store) SetDeclaredCapabilities(decl map[string][]CapSignal)
func CapabilityDiff(observed, declared) (unexpected, missing []CapSignal)
func SetLeapSeconds(n int)
```

**Compute is here; detection is next door.** This package produces metrics. `internal/detect`
turns them into debounced, typed events. Keeping the split clean is what lets `detect` be a pure
function of a snapshot.

---

## Details

### `Apply` — the dispatch

One frame in, one fold. The dispatch routes on `(gnssId, sigId)`:

| Constellation / signal | Folder | Notes |
|---|---|---|
| GPS or QZSS, L1 C/A | `applyGPSLNAV` | QZSS reuses the GPS decoder verbatim. |
| GPS or QZSS, L2C/L5 | `applyGPSCNAV` | Keyed to its own sigId entry. |
| Galileo sigId 0/1 (E1-B/C) | `applyGalileoINAV` | The `@0` entry. |
| Galileo sigId 3/4 (E5a-I/Q) | `applyGalileoFNAV` | A separate `E##@3` entry. |
| Galileo sigId 8 (E6-B) | `applyGalileoHAS` | Reception at `E##@8`; the page goes to the High Accuracy Service state. |
| BeiDou B1I | `applyBeiDouD1` | |
| BeiDou B2a | `applyBeiDouBCNAV2` | The `C##@8` entry. |
| BeiDou sigId 6 (B1C data) | `applyBeiDouBCNAV1` | The `C##@6` entry, served from its first subframe 2. |
| QZSS sigId 1 (L1S) | `applyQZSSL1S` | Reception at `J##@1`; the message goes to the L1S state. |
| GLONASS | `applyGLONASS` | Strings, plus almanac pairs. |
| SBAS | `applySBAS` | Message-type tracking and MT 0. |
| NavIC L5 | SBF 4093 | Clock, orbit and secondary messages. The u-blox mapping remains deferred. |
| QZSS L6D/E | SBF 4270/4271 | Service and first Compact SSR headers, complete masks, reception and capabilities. |

Two guards run before any decode:

- **`gnssId` range** — an id outside 0..7-minus-IMES is rejected and counted as
  `DecodeErrorsTotal{gnssid="out_of_range", kind="gnssid_range"}`. The raw byte is deliberately
  **not** printed, since an attacker-supplied id would otherwise mint an unbounded Prometheus
  label set.
- **`svId` range** — the SFRBX header's SV id is unauthenticated by the message's own CRC or
  parity, so per-constellation envelopes from vendored primary texts bound it. The **SBAS case is
  load-bearing**: `DecodeSBASL1` validates only the message's own CRC, so without this an
  out-of-range PRN would mint a bogus GEO entry. Rejects are counted under the `svid_range` label
  so a misbehaving receiver is visible rather than silently filtered.

### The integrity compute — `computeDisco`

This is the heart of it. When a new ephemeris arrives for an SV that already had one, the two are
compared **at a common instant**:

- **orbit-disco (metres)** — the distance between the position the *old* ephemeris predicts and
  the position the *new* one predicts.
- **time-disco (nanoseconds)** — the same difference for the clock correction.

Two design choices matter:

**Evaluate Kepler-family changes at the incoming Toe.** Both ephemerides and clocks
are evaluated at the new orbit's reference epoch, as specified in
[INTEGRITY.md §3](../../../docs/INTEGRITY.md). Only GLONASS uses the midpoint between
the outgoing and incoming reference epochs, with day-relative timing.

**Guard on freshness and prior state.** The outgoing set must actually be older than the
incoming one, and the SV must have had a prior ephemeris (`haveEph`). That second guard is why a
restart doesn't produce a wave of fake discos: after a restart there is no previous set, so the
first ephemeris establishes a baseline and the second one produces the first legitimate disco
.

`computeGloDisco` does the same thing for GLONASS, on the RK4 path with day-relative timing.

**Partial-state safety** : the disco computation is written so a panic or error partway
through cannot leave the entry holding a half-updated ephemeris that would produce a garbage
disco on the *next* frame.

### Health — harder than it looks

Health is not one bit, and this package refuses to pretend it is.

- **`HaveHealth`** — health is meaningful only when true. "Healthy" and "not yet decoded"
  are different states and the feed distinguishes them.
- **GPS/QZSS CNAV** carries a 3-bit L1/L2/L5 field (MT10 bits 52–54). `cnavCarrierHealth` maps it
  to the entry's own carrier — and **deliberately drops the L1 bit**, because this
  entry is the L2C/L5 sigId and the `@0` entry carries its own independently decoded LNAV health.
  Folding CNAV's L1 opinion into the L1 entry would destroy exactly the LNAV-vs-CNAV cross-signal
  comparison the integrity design wants.
- **Galileo** keeps E1-B health and E5b health as separate fields (bit 69 vs bit 67) — see
  `gnss/frame`'s regression fix.
- **GLONASS** needs Bn's MSB, ℓn, and the almanac's Cn considered jointly per ICD Table 5.1, with
  Cn's **inverted** polarity (1 = operable) normalized on the way into the feed.
- **SBAS** health is not keyed on the last message: a GEO interleaves MT 0 with its normal stream
  (the DO-229 "MT0/2" pattern that EGNOS-SDD-OS §4.1 warns about), so naive last-message keying
  flapped OK ↔ do-not-use.

### The High Accuracy Service (`has.go`)

E6-B is the one signal here whose content is not about its own satellite. Every Galileo
satellite with an uplink relays rows of the same correction messages, so the service is
store-global, like SBAS health, and a page does two unrelated things: it is the station's
reception of that satellite's E6 signal (a capability and a reception-only row, dummy pages
included), and, if it carries data, it is one row of a message.

- **Pages are assembled per station.** A message is named only by a five-bit ID that is reused
  within minutes, so a page belongs to a message by arriving within 150 s of its other pages
  (ICD §6.4.1). Two stations' clocks can differ by more than the reuse period, and the code
  recovers a wrong message from mixed rows without an error, so rows from different stations
  are never combined. The key includes the observer behind the frame, because the anonymous
  public bucket gives several stations one source name.
- **A recovered message keeps being checked.** Later pages under its ID must be the rows it
  encodes to. One that is not starts a new message and is counted `inconsistent`.
- **Masks expire.** A clock message names its satellites through a Mask ID. The mask is used
  for 30 minutes from its reference time (ICD §7.6.1) and not after: read against the ID's
  previous definition, the corrections land on the wrong satellites.
- **One set is served.** Orbit and clock corrections relate only within one Mask ID and IOD
  Set ID. When a newer message names another set, the older set's corrections are dropped,
  and a late message of a superseded set contributes only its mask.
- **"Don't use" is a hold, and it ends.** A page with that status discards every correction
  and stops assembly for a minute after the last such page. Nothing latches.
- **Reference times follow the station's clock, tolerantly.** The time of hour is placed in
  the hour of reception, or the hour before when it would otherwise be in the future, except
  that a time up to five minutes ahead is taken as a slow station clock.

### The capability fingerprint

Every observer is a real receiver with real silicon limits — a ZED-F9T-00B is L1+L2, a -10B is
L1+L5, and they report the *same* MON-VER string. So a node's **demonstrated** signal set is what
the integrity layer needs, and this package learns it empirically: every successfully decoded nav
frame is evidence that station tracks that `(gnssId, sigId)`.

Crucially, **capability is recorded only after a structural decode succeeds** — never off
a frame that merely arrived with a tag. Otherwise a mis-tagged or crafted frame could arm the
capability detectors with a signal the station cannot produce.

`CapabilityDiff` then compares observed against the declared *tudorgps* fingerprint from config:

- **unexpected** = observed but not declared — a signal the silicon shouldn't be able to produce.
- **missing** = declared but never observed — a signal the node should produce and hasn't.

Both are nil when nothing is declared, because there's nothing to compare against. Output is
deterministically ordered by `(gnss, sig)`.

### PNT-defense Tier-0 (`rf.go`)

Turns the RF telemetry the fleet's receivers already produce — MON-RF/MON-HW AGC and jamming
indicators, a Septentrio receiver's front-end gains, NAV-SAT C/N₀ and elevation — into
per-station detection metrics:

- **jamming**: departures from a *learned per-station baseline*, not a fixed threshold. Every site
  has its own noise floor. The baseline is a six-hour median of per-minute medians with a
  ten-minute warm-up, a bounded drift rate and relearning after a jammed start
  (`docs/DEFENSE-PNT.md §2`); `AGCBaselines`/`RestoreAGCBaselines` checkpoint and restore it.
  One learner serves both receiver families under its own rules (`baselineRules`): a u-blox band's
  AGC in counts, and each Septentrio front end's gain in dB, where a gain above the baseline
  is served too, as a negative departure, because it is how a lost antenna shows. A level
  that holds away from the baseline for the profile's `BaselineRelearnAfter` (a day by
  default; zero never) is learned as the new baseline, so no station stays degraded for
  good. The hold is of watched time (silence counts for nothing) and is checkpointed with the
  baseline, and `StationRF` serves when a baseline was last learned again for two days
  afterwards (`baseline_relearned_at`, with the departure accepted on the band or front
  end), which is also how the detector knows a clear came from a relearn.
- **spoofing**: the C/N₀-vs-elevation gate. Real satellites show a characteristic C/N₀ rise with
  elevation; a ground transmitter doesn't. `Cn0Stats` carries the per-constellation fit.

Thresholding is **not** done here — `internal/detect` classifies, and the design rule is that no
single gate fires a spoofing alarm (a ≥2-gate fusion is required, and a lone metric departure is
reported as a degradation, not an attack).

### Measured ionosphere (`iono.go`)

Where a receiver reports dual-frequency observables, the geometry-free combination from
`gnss/iono` gives the *actual* slant delay on that line of sight, per receiver — the
`FeedPerRecv.IonoDelayM` field, with `IonoCal` flagging that the receiver DCB has not been
separated. Comparing measured against broadcast-model delay is a spoofing tell.

### Feed models vs `/debug/state`

`feed.go` builds the rich read models that `serve` publishes. `snapshot.go` is a deliberately
smaller diagnostic view for `/debug/state`, and it stays a subset on purpose.

`snapshot.go` also records the design fact worth repeating : **satellite state has no
cross-restart persistence.** Every restart rebuilds it from live ingest — positions absent until
each SV re-broadcasts a full set, discos absent until a second post-restart ephemeris. That's
consistent with the "re-decode from raw frames" design: `nav_frames` is the durable record and
offline replay is the recovery path. Station models learned over hours are the exception: the
daemon checkpoints the received-power models and AGC baselines as durable point state and
restores them at startup, because relearning them would blind those detectors for hours.

`Reset()` is the privacy-withdrawal counterpart: it drops a complete audience materialization
and advances its generation. Whole-view reset is intentional because merged ephemeris,
confidence, RF, capability, and almanac state cannot subtract one withdrawn source exactly.
Feed rendering retries if the generation changes mid-build, preventing a mixed pre/post-policy
body.

### Optional fields are pointers

Throughout the feed models, an unknown or not-yet-computable value is a `nil` pointer and is
**absent from the JSON** rather than a zero or a sentinel (`docs/OUTPUT.md §1.1`). "Absent =
unknown" is the contract, and it's why a withdrawn broadcast GGTO clears the field instead of
leaving a stale offset.

### `SetLeapSeconds`

`[state].leap_seconds` overrides the compiled-in ΔtLS (GPS−UTC) used for every wall-clock →
GNSS-time-of-week conversion. The design mandate is "transcribe, don't invent": BeiDou
B-CNAV2 UTC parameters are decoded and cross-checked against this value (surfacing as
`leap_mismatch`), but the daemon deliberately does **not** derive a fleet-wide consensus or
auto-replace the process-wide value. Set it explicitly after a leap event — otherwise every
conversion shifts by 1 s, which is about 3.9 km of satellite motion.

### Expiry, and keeping it in sync with detect

`Expire` drops SVs unseen for `[state].sv_ttl`; `ExpireStations` drops stale SBAS, RF,
GLONASS-almanac, and Kepler-family almanac/source-record entries, and the High Accuracy
Service's expired corrections, masks and idle page assemblies.

**regression fix is a standing coupling to respect:** the expiry window must stay comfortably longer
than the detector's silence thresholds. If state expires an SV before `detect` can observe it
going silent, the silence event never fires — a constellation would simply vanish from the
dashboard while reporting "live." Today's margin is roughly 10×, and both sides carry the
cross-reference comment.

---

## Tests

The largest test surface in the daemon, roughly grouped:

- **Per-constellation folding** — one file per signal family, exercising the fold, IOD handling,
  health, and the assembler pairing rules from the collector's side.
- **Disco computation** — incoming-Toe evaluation for Kepler-family changes, midpoint
  evaluation for GLONASS, the freshness and prior-state guards, day-relative timing,
  and the no-fake-disco-after-restart property.
- **Health semantics** — `HaveHealth`, the CNAV L1-bit drop, GLONASS's joint Bn/ℓn/Cn rule, the
  SBAS MT0-interleave regression.
- **Capability** — decode-then-record ordering, and `CapabilityDiff` in both directions.
- **RF and iono** — baseline learning, the C/N₀-vs-elevation fit, geometry-free measurement.
- **Lifecycle** — expiry windows, station expiry, and the regression fix threshold coupling.

```sh
go test ./internal/state/
go test -race ./internal/state/     # the C1–C11 discipline
```

---

## See also

- `../../../gnss/README.md` — the math library this package drives.
- `../detect/README.md` — what consumes these metrics.
- `../serve/README.md` — what publishes these feed models.
- `../../../docs/INTEGRITY.md` — the integrity design; `../../../docs/DEFENSE-PNT.md` — Tier-0.
- `../../../docs/OUTPUT.md §1` — the served field contract.
