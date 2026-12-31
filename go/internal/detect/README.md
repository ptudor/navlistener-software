# `internal/detect` — the integrity DETECT stage

**Headline:** a debounced state machine that turns the per-SV and per-station metrics computed in
`internal/state` into **confirmed, typed integrity events**. It is deliberately pure — `Tick`
takes a snapshot and returns events — so the daemon owns persistence, SSE broadcast, and ids, and
the detector can be tested by handing it a map.

---

## Index — what's in this folder

| File | What it is |
|---|---|
| `detect.go` | `Detector`, `Event`, and the per-SV / SBAS classifiers. |
| `thresholds.go` | Every SV operating point, and the station names aliasing `internal/integrity`'s defaults. |
| `rf.go` | The station RF classifiers: jamming, antenna fault, RF degradation, station offline. |
| `integrity.go` | `TickIntegrity`: station assurance plus environmental sensor-health and change events from each station's integrity assessment. |
| `capability.go` | The capability-plausibility classifiers. |
| `board.go` | `TickBoards`: the board-health classifier, from each station's latest board report. |
| `*_test.go` | Threshold behavior, debounce, flap suppression, and per-classifier transitions. |
| `README.md` | This file. |

Imports `internal/state` and `internal/integrity`, and `internal/ingest` for the names of a
board report's states — and only in that direction. None of them imports `detect`.

---

## Summary

```go
func New(debounce time.Duration) *Detector
func (d *Detector) Tick(now, svs map[string]state.FeedSV, sbas map[string]state.SBASEntry, liveReceivers int) []Event
func (d *Detector) TickStations(now, stations map[string]state.StationRF) []Event
func (d *Detector) TickIntegrity(now, stations map[string]integrity.Assessment) []Event
func (d *Detector) TickStationLiveness(now, lastSeen map[string]int) []Event
func (d *Detector) TickCapabilities(now, reports map[string]state.StationCapReport) []Event
func (d *Detector) TickOrbitReference(now, comparisons map[string]OrbitReferenceComparison) []Event
func (d *Detector) TickBoards(now, boards map[string]state.StationBoardHealth) []Event
func (d *Detector) Reset()

type Event struct {
    Time     time.Time
    SV       string
    Type     string
    OldValue string
    NewValue string
    Severity int              // SevInfo | SevWarning | SevCritical
    Message  string
    Params   map[string]any
}
```

**The split with `state` is the design.** `state` computes numbers; `detect` decides when a number
has *changed enough, for long enough, to be worth telling someone about.* That means every
classifier here is a state machine over transitions, not a threshold test over an instant.

Every classifier shares one debounce discipline (`DebounceDuration`, 60 s by default), so a
capability event and an orbit-disco event carry the same confirmation semantics and the same
event contract (`docs/OUTPUT.md §3`). The station RF family adds two rules on top. A return to
`ok` must hold for `StationClearDwell` (5 min), so an intermittent fault cannot alternate alarm
and recovery every minute. And a station whose first observation is already degraded is not
seeded silently: its machine starts at `unknown` and confirms the degradation after the onset
debounce, so a station that starts inside a jammed or spoofed environment still raises its
event. The independent-orbit family uses the same startup rule, so a collector that starts
while a gross orbit error is already present still alarms. A degraded first sighting that
clears before onset seeds the nominal state silently. Families without an explicit nominal
state seed their first observation silently, whatever it is.

---

## The event types

**Per-SV** (`Tick`): `orbit_disco`, `clock_jump`, `eph_aged`, `sisa_change`, `ura_alert`,
`wn_mismatch`, `leap_mismatch`, `bds_integrity_flag`, `galileo_sis_status_change`,
`galileo_alert_page`, `osnma_change`, `observation_lost`, `position_unknown`,
`xsig_divergence`.

**Independent orbit reference** (`TickOrbitReference`):
`reference_orbit_divergence` for each ephemeris signal and
`reference_almanac_divergence` for each physical-SV almanac. The daemon compares
positions at the exact same epoch and supplies no observations while the external
reference is delayed, so the detector holds rather than raising from coasted
geometry or falsely clearing.

**SBAS** (`Tick`): `sbas_lost`, `sbas_health`.

**Station RF** (`TickStations`): `jamming_detected`, `antenna_fault`, and `station_rf_degraded`.
Each raises at its warning or critical severity and clears at info, like the other integrity
alarms. A moderate AGC departure is jamming only when a CW tone, the receiver's jam flag, a
simultaneous C/N₀ drop (`StationRF.Cn0Drop`, from the integrity `cn0_drop` check) or a
neighbouring station's interference (`StationRF.Neighbours`, named in the event) corroborates
it; alone, each is a degradation. A Septentrio station is classified from its front ends
(`StationRF.FrontEnds`) on dB thresholds: a gain cut of 4 dB stands where the AGC departure
does and one of 10 dB where the collapse does, while a gain rise of 4 dB, which is less power
arriving, is only ever a degradation; the event that reports one carries `antenna_path` and
says to check the antenna, its amplifier and its cable. Such a station has no antenna status,
so its `antenna` machine is not observed.

`antenna_fault` has two sources, named in the event's `cause`. `short` and `open` are the
receiver's own supervisor in MON-RF. `signal_loss` is a C/N₀ collapse with no jamming
signature (`StationRF.SignalsLost`): a station that has had five satellites locked now has
none, while its bands show no AGC departure, no CW tone and no jam flag. Any of those three
leaves the loss to the jamming and degradation machines. The supervisor is the stronger
evidence and names the cause when both stand. The collapse cannot tell a lost antenna from a
broken cable or a blocked sky, and its message says so.

An event that steps down (a clear, or a jamming claim
easing from `crit` to `warn`) within two clear dwells of a baseline being learned again
(`StationRF.BaselineRelearnedAt`) carries `baseline_relearned` and says so in its message:
it is the self-healing hold accepting the level, not the departure going away. An event that
steps up in that time is new evidence and carries no note. Station liveness comes separately
from `TickStationLiveness` → `station_offline`.

**Station integrity** (`TickIntegrity`): `spoofing_suspected`, `station_assurance`,
`environment_sensor_health`, `environmental_change`, `regional_pressure_anomaly`, and
`barometric_height_consistency`, from each station's assessment. All carry the whole assessment
as evidence. Environmental checks are advisory: their events make the context visible without
altering assurance or producing an attack classification. Barometric height is a lower-only
physics check and exists only for an explicitly qualified installation.

**Capability** (`TickCapabilities`): `capability_impossible`, `capability_signal_lost`.

**Board health** (`TickBoards`): `rtc_backup`, from the verdict a board's RTC keeps about its
backup supply (`state.FeedBoardHealth`, tag 27 of the board report). It is `lost` while the
board says its clock came back from a loss of main power without its time, and `ok` otherwise;
the clear names what answered the loss in `backup` (`proven`, with the loss that proved it, or
`unproven`). `ok` is the nominal state, so a station first seen `lost` earns its onset from
`unknown`. A board whose reports have stopped, or whose firmware does not send the verdict,
is not observed and holds its machine. Board reports are private, so a public view raises
nothing here. The debounce applies in both directions: the input is the board's own kept
verdict, which does not flicker.

The private `boot_loop` classifier uses the [ESP32 reset report](../../../docs/NETWORK-DIAGNOSTICS.md#identify-a-reboot).
It warns on a streak of at least three fault resets and requires a reported
uptime of at least five minutes to clear. Both transitions use the same
debounce. Missing evidence holds the last state.

---

## Details

### The thresholds, and the reasoning behind the awkward ones

All in `thresholds.go`, deliberately together so the whole detector is tuned in one place. The
values are the standard defined in `docs/INTEGRITY.md §2` (cross-checked against intsat's shipped
detector).

| Threshold | Value | Notes |
|---|---|---|
| `EphAgeThresholdGalileo` | 105 min | Galileo refreshes fastest, so it's stricter. |
| `EphAgeThresholdGPS` | 140 min | The default for every non-Galileo constellation; QZSS and NavIC inherit it. |
| `OrbitDiscoThreshold` / `Severe` | 1.45 m / 10 m | Warn band, then severe. |
| `ReferenceOrbitThreshold` / `Severe` | 1 km / 10 km | Gross-error bands for the independent merged broadcast reference; alarm-only, current-reference-only. |
| `ReferenceAlmanacThreshold` / `Severe` | 100 km / 1,000 km | Coarse-orbit gross-error bands; far above normal almanac error, and current-reference-only. |
| `TimeDiscoThreshold` / `Severe` | 2.5 ns / 10 ns | The number that makes `physconst`'s per-constellation μ matter. |
| `SISAAlertThreshold` / `SISAExitThreshold` | 3.0 m / 2.5 m | **Asymmetric on purpose** — see below. |
| `SilentThreshold` | 3600 s | An SV unseen this long is lost. |
| `ObserverOfflineThreshold` | 300 s | Shorter, because it's operator-actionable. |
| `SilenceMinReceivers` | 4 | A fleet-footprint floor — see below. |
| `FreshReceiverThreshold` | 60 s | How recently a receiver must have seen an SV for its vote to count. |
| `DebounceDuration` | 60 s | The shared confirmation window. |

**The asymmetric SISA band ** is the most instructive one. URA and SISA are *quantized* —
GPS URA steps 2.83 m and 4.0 m straddle 3.0 m — so a real, perfectly healthy SV dwells on both
sides of a plain threshold for minutes at a time. That's **longer than the debounce window**,
which means debouncing alone cannot suppress the repeated ok/degraded pairs. The exit band is the
actual flap filter for this metric. `SISAAlertThreshold` itself must not move.

**`SilenceMinReceivers = 4` ** is a floor below which the per-SV silence classifier
doesn't run at all, and the reasoning is worth reading in full because it's a genuine limitation
rather than a tuning choice. `observation_lost`'s premise is "the constellation is always in
view" — true of the constellation as seen by a *globally distributed fleet*, and emphatically not
true of any single station's sky. From one station, every MEO and IGSO satellite legitimately
sets below the horizon once per orbital pass; with `sv_ttl` (2 h) longer than `SilentThreshold`
(1 h), each pass produced a false lost/recovery warning pair — dozens per day of pure orbital
mechanics, which is exactly how you train an operator to ignore the events channel.

The real fix is per-station geometry (propagated elevation above a mask from at least one live
station), which is the observer-geometry pass. Until then, live-receiver count is the only
footprint signal available. **4 is a conservative *necessary-not-sufficient* proxy**: fewer than
4 stations cannot plausibly hold a MEO constellation in continuous view however they're placed,
while 4+ only *may* — they could all share one footprint. Operators with a concentrated 4+ fleet
should expect residual rise/set noise until the geometry gate lands.

Below the floor, constellation-outage coverage still exists, via the visibility-independent
detectors: `eph_aged`, `position_unknown`, and `capability_signal_lost` (a demonstrated signal
gone dark station-wide).

**`FreshReceiverThreshold` tunes nothing on its own.** `state.freshReceiverWindow` in
`../state/feed.go` is the constant that actually *computes* the served confirmation count; it's
duplicated there because `detect` depends on `state` and not the reverse. **Move both together**, or the
documented corroboration window stops describing the served one.

### The station RF classifiers

`detectStationRF` runs the station RF classifiers over one observer's RF read model
(`docs/DEFENSE-PNT.md §4`). The metrics — AGC departures from the learned baseline — are computed
in `internal/state`; this only classifies and debounces.

### The station integrity classifiers

`TickIntegrity` reads each station's assessment from `internal/integrity`, which has already
filtered every check, held its recoveries and fused the result. `spoofing_suspected` follows the
assessment's spoofing indication and `station_assurance` its fused state. The environmental and
regional-pressure events follow their advisory check states, preserve unavailable input as
`unknown`, and use warning severity for a departure, fault, incoherent context, or stale sensor
input and info on recovery. `barometric_height_consistency` reports `consistent`, `inconsistent`,
`diverged`, or `unknown`; only its qualified inconsistency enters fusion. A station with no
available physics check holds its spoofing machine, and an unavailable fused state holds the
assurance machine, so a lack of input is never a recovery. Because the checks hold recoveries
themselves, this family clears after the ordinary debounce rather than `StationClearDwell`.

**The design rule is explicit and non-negotiable: no single evidence domain fires a spoofing
alarm.** Two independent physics domains must agree (or one with the receiver's own flag), and a
lone domain is reported as a *degradation* — `station_assurance` `inconsistent` — not an attack.
`WiredSpoofGates` and `SpoofGateQuorum` mirror `internal/integrity`, and
`TestWiredSpoofGatesMatchesIntegrity` keeps them paired. Thresholds are conservative and
observational in v1.

That rule exists because the cost asymmetry is brutal. A missed jamming event is a gap in a log;
a false "you are being spoofed" is an operator scrambling a response for nothing, twice, before
they stop believing the system.

### Capability classifiers

`TickCapabilities` runs the capability-plausibility checks over the same debounced state machines
as everything else, so a capability event shares the confirmation discipline and the event
contract:

- **`capability_impossible`** — a station delivered a signal its declared silicon cannot produce.
- **`capability_signal_lost`** — a signal the station has *demonstrated* it can produce has gone
  dark.

The second one is more useful than it sounds: it's visibility-independent, so it keeps working
below `SilenceMinReceivers` where the per-SV silence classifier is suppressed.

### Purity, and why it matters

`Tick` takes a snapshot and returns events. It does not write, publish, log, or allocate ids.
That means:

- **Testing is trivial** — build a `map[string]state.FeedSV`, tick, assert on the returned slice.
- **The daemon controls ordering** — persist first (which assigns the monotonic id), then publish
  to SSE, with retry policy owned by `main`.
- **`Reset()` exists** for tests and for a clean restart of the state machines without rebuilding
  the detector.

---

## Tests

`detect_test.go`, `rf_test.go`, and `capability_test.go` cover, per classifier: the threshold
crossing in both directions, the debounce window (a transition that reverts inside the window
emits nothing), the flap suppression that debounce alone can't provide (the SISA band), the
`SilenceMinReceivers` floor, and the severity assignment across warn and severe bands.

```sh
go test ./internal/detect/
```

---

## See also

- `../state/README.md` — where every metric is computed.
- `../../cmd/navlistener/README.md` — the event pipeline that persists and publishes these.
- `../../../docs/INTEGRITY.md §1–§2` — the detector design and the threshold standard.
- `../../../docs/DEFENSE-PNT.md §4` — the RF classifiers and the fusion rule.
- `../../../docs/OUTPUT.md §3` — the event contract.
