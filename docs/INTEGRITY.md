# navlistener — integrity monitoring

**Status: implemented monitoring, with additional plausibility gates planned.**
The collector computes integrity metrics and emits debounced events through
`go/internal/state` and `go/internal/detect`. Cross-receiver element comparison,
cryptographic OSNMA verification, and the remaining gates are identified in §§6–8.

This document explains how `navlistener` turns decoded navigation messages into
integrity signals and alerts. The *math* that produces the raw metrics is in `docs/MATH.md §9`;
this doc is the *detection* layer — thresholds, debouncing, severity, corroboration, and the
event contract — plus the spoofing/plausibility gates that are the reason the map is called
*Integrity*.

> The design rule, applied to orbits: **"verify physics, not signatures."** A cryptographic
> signature (successfully verified OSNMA, our own ATECC feeder auth) proves *provenance* — who sent the frame and that
> it wasn't altered in flight. It cannot prove the *signal* was honest: a receiver fed a spoofing
> transmitter, or a satellite broadcasting a bad ephemeris, emits perfectly-authentic wrong data.
> Integrity is the second, independent layer: does the broadcast agree with physics, with the
> previous broadcast, and with what *other* receivers heard? Provenance + plausibility, both.

---

## 1. Where integrity is computed vs. detected

Two responsibilities are kept separate within `navlistener`:

```
  DECODE ──▶ COMPUTE (internal/state)          ──▶ DETECT (internal/detect)         ──▶ EMIT
             derive raw metrics per SV:             debounced state machine:             SSE events,
             orbit-disco, time-disco, accuracy,     threshold + hysteresis + 60 s        gnss_events,
             health/URA/SISA/OSNMA, corroboration   confirmation → typed events          svs feed fields
```

- **Compute** runs on every new ephemeris / reception; it is pure and stateless-per-input given
  the ephemeris store. Its outputs are the numbers published in the svs feed (`orbit_disco_m`,
  `time_disco_ns`, `sisa_m`, `health_issue_level`, `eph_age_m`, …).
- **Detect** is a **debounced state machine**: a provisional state change must persist for the
  debounce window before it becomes a confirmed `Event`. This kills the flapping that a single
  noisy frame would otherwise generate.

**Authority:** **`navlistener` runs this detector itself** — computes the metrics, detects the
transitions, writes `gnss_events`, fires `pg_notify`. This document is the standard for all of
it. intsat today carries its own legacy detector (a galmonmon port); that code is retired when
intsat repoints to us — it is a consumer, not a designer. Its constants were cross-checked once
against this table (2026-07-07); from here on, changes are designed here and consumers align.

---

## 2. The thresholds (the standard)

These thresholds are **defined here.** The numeric values are retained from galmonmon/intsat
operational experience because they are proven operating points — cross-checked 2026-07-07
against intsat's as-built `go/internal/detect/{thresholds,detector}.go` — not because
compatibility demands them. Changes are designed in this table first; intsat and every other
consumer align to it.

| Metric | Threshold (constant) | Severity | Notes |
|---|---|---|---|
| **Ephemeris age (Galileo)** | `eph-age-m > 105` (`EphAgeThresholdGalileo`) | **warn** (`eph_aged`) | Galileo refreshes fastest; stale = suspect |
| **Ephemeris age (all non-Galileo)** | `eph-age-m > 140` (`EphAgeThresholdGPS`) | **warn** | despite the name, this constant is intsat's default for *every* non-Galileo constellation; QZSS/NavIC inherit it |
| **Orbit disco** | `> 1.45 m` (`OrbitDiscoThreshold`) → warn | `> 10 m` (`OrbitDiscoSevereThreshold`) → crit | GPS+Galileo only in intsat today; §3 |
| **Independent reference-orbit delta** | `> 1 km` (`ReferenceOrbitThreshold`) → warn | `> 10 km` (`ReferenceOrbitSevereThreshold`) → crit | Live broadcast ECEF vs independently downloaded merged-broadcast ECEF at the exact same epoch. Alarm-only: it never suppresses served data. Classified only while the external reference is current; delayed/coasted/missing references hold state rather than raising or clearing. These deliberately gross bands tolerate issue-of-data changeovers and are not a user-range-accuracy claim |
| **Independent reference-almanac delta** | `> 100 km` (`ReferenceAlmanacThreshold`) → warn | `> 1,000 km` (`ReferenceAlmanacSevereThreshold`) → crit | Decoded almanac ECEF vs the same current reference at the exact same epoch. The bands sit far above the documented few-kilometre / ~20 km coarse-orbit expectations: this detects wrong PRNs, epochs and orbital shells rather than grading almanac accuracy |
| **Time disco (clock jump)** | `> 2.5 ns` (`TimeDiscoThreshold`) → warn | `> 10 ns` (`TimeDiscoSevereThreshold`) → crit | Galileo only in intsat today; `ns/3.335 ≈ m`; §3 |
| **SISA / URA change** | crosses `3.0 m` (`SISAAlertThreshold`) | warn | accuracy degradation |
| **Silent SV** | unseen `> 3600 s` (`SilentThreshold`), classified only with `≥ 4` live receivers (`SilenceMinReceivers`) | warn (`observation_lost`) | **precondition : "always in view" is true of the constellation as seen by a globally distributed fleet, not of one station's sky** — from a sub-footprint fleet every MEO/IGSO SV sets once per orbital pass and the classifier manufactured a false warning pair per pass. Below the floor the classifier is suppressed (machines hold, regression fix); constellation-outage coverage there comes from `eph_aged`/`position_unknown`/`capability_signal_lost`. The floor is a necessary-not-sufficient proxy until the observer-geometry pass lands the real gate (propagated elevation > mask from ≥ 1 live station) |
| **Silent SBAS GEO** | PRN unseen `> 300 s` (`SBASSilentThreshold`) | warn (`sbas_lost`) | no visibility caveat — geostationary, ~1 Hz broadcast, never rise/set noise. Mirrors `sbasStaleAfter` (the feed's own staleness drop), so the event confirms one debounce after the entry leaves the sbas feed. Classified from the detector's **unfiltered** store view (`SBASDetect`); while a PRN is unseen past `SBASHealthCurrentWindow` (60 s, the regression fix MT0-latch horizon) its `sbas_health` machine holds rather than reading the decayed latch as a fabricated recovery |
| **Observer offline** | station unseen `> 300 s` (`ObserverOfflineThreshold`) | warn (`station_offline`) | operator-actionable; shorter than SV silence. Wired per regression fix (regression fix defined it but nothing emitted it): classified from the unfiltered caps ∪ rf liveness map, so a dark station stays observable indefinitely. The crit escalation tier is reserved until a second threshold is defined |
| **Fresh-receiver window** | `≤ 60 s` (`FreshReceiverThreshold`) | — | a receiver's vote only counts if it saw the SV this recently |
| **Debounce** | `60 s` (`DebounceDuration`) | — | provisional state must persist this long to confirm |
| **Environmental baseline** | six samples spanning ≥20 min, rolling six-hour median; a 24-hour retained reference uses samples ≥12 h old; environment input stale after 11 min | advisory only | station-specific; invalid, heated, or anomalous reports do not train it, and reference learning freezes during a departure |
| **Environmental magnitude** | 8/15 °C, 20/40 percentage points RH, 800/1600 Pa | warning event at inconsistent/unassured | transport pacing is separate; these values are carried in the profile hash and event evidence |
| **Environmental rate** | 6/12 °C/h, 20/40 percentage points RH/h, 300/600 Pa/h over 30 s–15 min | warning event at inconsistent/unassured | evaluated beside magnitude so gradual and sudden changes are both visible |
| **Environmental sensor health** | exact flatline ≥30 min and ≥7 reports; enclosure-sensor spread 5/10 °C or 10/20 percentage points RH; invalid, faulted, extended-range and 0/100 %RH rail states | warning | heater-withheld HDC values are intentional unknowns, not faults |
| **Dew-point spread** | air temperature minus calculated dew point ≤2/0.5 °C | warning environmental event | proximity to saturation at the sensor, not proof of surface condensation, clouds, RF interference or an attack |
| **Regional pressure residual** | 30 min log-pressure tendency; ≥2 qualified surveyed neighbours within 100 km; endpoints ≤11 min apart; regional spread ≤10 m pressure-equivalent; local residual 5/15 m | advisory warning at inconsistent/unassured | compares changes, not raw pressures, so station elevation and constant offset cancel; missing, stale or incoherent neighbours are unknown |
| **Barometric height consistency** | pressure and GNSS endpoints synchronized within 5 s; movement and divergence use 3σ/6σ, clamped to 10–50 m and 30–150 m; 3 m model floor | lower-only barometric-position physics domain | opt-in for one explicitly qualified vented sensor at a surveyed fixed station; pressure, regional spread, model, and GNSS vertical uncertainty are combined |

> **Dead-band note.** intsat's `thresholds.go` also defines `OrbitDiscoWarningThreshold = 5.0`
> and `TimeDiscoWarningThreshold = 5.0` ("emphasis" middle bands, a galmonmon inheritance), but
> its shipped detector never references them — only 1.45/10 m and 2.5/10 ns actually branch.
> **The standard is two bands (warn/crit); the 5.0 constants are not part of it.**

> **Pending calibration decision — regression fix (2026-08-08, not yet the standard).** The first
> live GLONASS calibration (125 routine tb changeovers, single site/session;
> measured with `go/cmd/gloreplay`) measured routine orbit-disco
> p95 1.75 m / max 4.13 m with **15.2% of routine changeovers ≥ the 1.45 m warn band**, and
> routine time-disco p95 1.86 ns / max **9.99 ns — 0.1% below the 10 ns crit band**. Proposed
> GLONASS-specific pair, awaiting ratification: orbit warn 1.45 → **5 m** (crit 10 m keeps),
> time crit 10 → **25 ns** (warn 2.5 ns keeps). Until this table changes, the detector
> applies the shared bands above to GLONASS unchanged.

Severity encoding (the SSE/`gnss_events` contract): `0 = info`, `1 = warning`, `2 = critical`.
The standard applies each event type across the **full monitored set** below. intsat's as-built
restrictions (orbit_disco: GPS+Galileo; clock_jump: Galileo-only; observation_lost:
GPS+Galileo) are consumer limitations to be lifted, not part of the standard.

**Monitored signals.** navlistener monitors GPS L1CA (`0,0`), Galileo E1 (`2,0` — E1-B is
u-blox sigId 1 on the wire but the feed keys it at the primary sigid 0, so cross-references use
`2,0`/`E##@0`, regression fix), BeiDou B1I (`3,0`), GLONASS L1 (`6,0`), **QZSS L1CA (`5,0`)**, and
**NavIC L5 (`7,0`)** — with the GPS-family thresholds (QZSS) and NavIC-appropriate staleness
(its SPS NAV refresh cadence). This is the integrity-layer counterpart of the CONSTELLATIONS.md
decoder coverage.

---

## 3. Orbit-disco and time-disco: computing the discontinuity

The two headline metrics are **discontinuities across an ephemeris changeover** — the thing a
single receiver cannot see but a historian can, because it remembers the *previous* ephemeris.

**Orbit-disco.** When a new IOD ephemeris `E_new` arrives for an SV that already had `E_old`:

```
t*        = E_new.toe                          // the changeover reference epoch
X_old     = Propagate(E_old, t*)               // docs/MATH.md §2 or §3
X_new     = Propagate(E_new, t*)
orbit-disco = |X_new − X_old|                  // metres
```

Guards: only record when **both** propagations
succeed and are non-zero/non-NaN, **both** ephemerides are `ephAge < 4 h` old, and this is **not**
the first-ever ephemeris for the SV (no `E_old` ⇒ no disco, not a huge phantom jump). A violated
guard leaves the field **absent** (unknown), never a garbage number or a magic sentinel that
trips an alert.

**Time-disco.** The clock-offset jump at the same changeover:

```
time-disco = |ClockOffset(E_new, t*) − ClockOffset(E_old, t*)|   // ns
```

with `ClockOffset` = `af0 + af1·Δt + af2·Δt² + Δtr` (docs/MATH.md §4), the relativistic term
computed consistently for both models. A legitimate ephemeris update has sub-nanosecond,
sub-metre discontinuities; a real orbit/clock event, an upload error, or a spoofer swapping the
broadcast shows up as metres / nanoseconds. This discontinuity measure is also used in galmon's Galileo integrity reporting.

**Independent reference-orbit delta.** While the BKG broadcast-navigation
catalogue is current, the collector propagates its orbit to the exact timestamp
that produced each live signal's cached ephemeris ECEF position and measures the
3-D difference. A sustained difference above 1 km warns and above 10 km is
critical. Every decoded almanac is compared independently, including almanacs for
satellites that also have a current ephemeris; its deliberately wider bands are
100 km and 1,000 km. These are gross decode/time-system/PRN/orbital-shell alarms,
not accuracy estimators. They are alarm-only: receiver-derived positions continue
to be served with their provenance, and an unavailable or delayed reference
produces no classification. Map-only coasting is never integrity evidence.
The BKG stream product used around UTC midnight also requires a valid
current-day RINEX generation timestamp no more than 35 minutes old. The
comparison records the source of the selected orbit, including when a series
contains both merged and stream-derived records.

**delta-Hz (planned)** (per receiver): observed Doppler − ephemeris-predicted Doppler (docs/MATH.md §2.2),
optionally clock-corrected (`delta_hz_corr`). A *coherent* delta-Hz across independent receivers
points at the broadcast (orbit/clock) or a wide-area spoofer; an *incoherent* one points at a
single receiver's oscillator. The `perrecv` fields are reserved until observer geometry is wired.

**RTCM precise-vs-broadcast (planned).** From SSR corrections (RTCM 1057–1068), the magnitude of the
radial/along/cross orbit correction is "how wrong the broadcast orbit is vs. the precise network
orbit" — an independent reference. The proposed output is `rtcm_eph_delta_cm` (+ components). A broadcast
that diverges from the SSR correction while claiming good SISA is a strong integrity flag.

**Measured-vs-model ionosphere `iono_resid_m` (planned)** (per receiver × SV): the carrier-leveled
geometry-free dual-frequency measurement minus the broadcast-model prediction (MATH.md §7.4).
The discriminator is coherence, same as delta-Hz: a residual that moves **coherently across
receivers and satellites** is an ionospheric storm or a broadcast-model failure — a space-
weather sensor the network gets for free; a **single receiver** diverging is local
multipath/interference and down-weights that receiver's votes rather than raising an SV alarm.
The current collector publishes uncalibrated `iono_delay_m` measurements; model evaluation,
residuals, and voting weights remain planned. The intended next step is to accumulate
residual baselines; alert thresholds and an event type are added to §2/§5 only once
quiet-time distributions are known (constants land in
this document first, per §authority).

---

## 4. The detector state machine

Per `(SV, metric)` the detector holds `{current_state, provisional_state, provisional_since}`:

```
on each update(metric_value):
    s = classify(metric_value)                 // e.g. healthy/unhealthy, or disco-band
    if s == current_state:
        provisional_state = none               // reset any pending change
    else if s == provisional_state:
        if now − provisional_since ≥ 60 s:     // DebounceDuration
            emit Event(old=current_state, new=s, severity, message, params)
            current_state = s
            provisional_state = none
    else:
        provisional_state = s                   // start a new pending change
        provisional_since = now
```

**Station RF machines** (`jamming_detected`, `spoofing_suspected`, `antenna_fault`,
`station_rf_degraded`) use separate onset and clear windows: a degradation confirms after the
60 s debounce, and the return to `ok` after `StationClearDwell` (5 min). Their first observation
seeds silently only when it is `ok`. A degraded first observation starts the machine at
`unknown` and confirms after the onset window with `old_value` `unknown`, so a station that is
already jammed when it (or the collector) starts still raises its event. The board machine
(`rtc_backup`) seeds the same way, with the 60 s debounce in both directions: its input is
the board's own kept verdict, which does not flicker. The SV, SBAS,
liveness and capability machines keep the symmetric window and silent first seed above.

`classify` applies §2's thresholds with **hysteresis** where a metric is continuous (e.g. SISA
must cross the band by a margin to flip and flip back, so a value dithering on the boundary
doesn't alternate). Each emitted `Event` carries `params` (the interpolation values — SV,
constellation, magnitudes, discriminators) so clients localize the headline; `message` is the
English fallback. This mirrors intsat's `Event`/`params` contract exactly (`docs/OUTPUT.md §3`).

---

## 5. Event types (the SSE / `gnss_events` contract)

The baseline vocabulary and severities below are **verified against intsat's shipped detector
(2026-07-07)**; the two `*_health` types are our extensions.

| `event_type` | Fires when | Severity |
|---|---|---|
| `health_change` | broadcast health transition (`health_code`/`health_issue_level`) | 1–2 (severity follows `health_issue_level` — marginal component codes warn, do-not-use/nav-data-bad is critical) |
| `eph_aged` | ephemeris age crosses the constellation threshold (§2) | 1 |
| `orbit_disco` | orbit-disco band change (§2) | 1, → 2 above 10 m |
| `reference_orbit_divergence` | live broadcast position differs from the current independent reference by >1 km for the debounce window; >10 km is the gross-error band. Subject is satellite×signal and params include both epochs, source, delta and corroboration. Delayed/coasted reference geometry is never classified | 1, → 2 above 10 km; 0 on clear |
| `reference_almanac_divergence` | decoded almanac position differs from the current independent reference by >100 km for the debounce window; >1,000 km is the wrong-shell band. Subject is the physical satellite and params identify `position_source: "almanac"`; no signal id is invented | 1, → 2 above 1,000 km; 0 on clear |
| `clock_jump` | time-disco band change | 1, → 2 above 10 ns |
| `sisa_change` | SISA/URA crosses 3 m, or the broadcast index decodes to the "no accuracy prediction — use at own risk" sentinel (`new_value` `no_accuracy`, regression fix). Galileo EOM's SISA 125 mode marker (`eom_indicator`) and spare SISA 126–254 (`raw_<index>`, explicitly not NAPA) are info-only. BeiDou `C##@8` (packed B-CNAV2 SISAI, OUTPUT.md §1.1 `acc_index`): no metres decode exists, so transitions carry `raw_<packed>` values at **info** severity instead of the 3 m band | 1 for threshold/NAPA; 0 for raw/EOM indicators |
| `observation_lost` | SV silent > 3600 s — classified only while `≥ SilenceMinReceivers` stations are live (below the fleet-footprint floor, silence is orbital mechanics, not an outage; §2) | 1 |
| `station_offline` | observer unseen > 300 s — wired per regression fix (definition, from the unfiltered station-liveness map) | 1 |
| `sbas_lost` | SBAS PRN unseen > 300 s — the augmentation mirror of `observation_lost`, with no visibility caveat (GEOs never set); subject `S<prn>` | 1 |
| `position_unknown` | a monitored SV has no computable position | 1 |
| `galileo_sis_status_change` | exact Galileo per-signal SIS state changes among Healthy, Marginal, Unhealthy, Extended Operations Mode, and the collector's fail-closed inconsistent-combination state; params retain SHS, DVS, SISA and dummy evidence | 0 Healthy; 1 Marginal/EOM; 2 Unhealthy/inconsistent |
| `galileo_alert_page` | a structurally paired, CRC-valid Galileo I/NAV alert page enters or leaves the 60 s live window. The reserved payload is not interpreted and does not alter SIS health | 1 on observation; 0 on expiry |
| `osnma_change` | Galileo E1-B OSNMA protocol-data observation changes among `distributing`, `not_distributing`, and `stale`; this is explicitly not an authentication result | 0 |
| `sbas_health` | SBAS message-type-0 / health change (do-not-use is latched on MT0 recency — `sbasType0Hold` — not the last message, so a test-mode MT0/2 interleave reads do-not-use, as a DO-229 receiver would) | sev 0 (info), → sev 2 (critical) on do-not-use — these are event *severities*; the served SBAS `health_code` itself is only ever 1 (OK) or 3 (do-not-use), per the §OUTPUT 2.2 enum |
| `qzss_health` | QZSS navigation health transition. The L1S disaster and crisis reports raise no event: they are served in the `l1s` feed (`OUTPUT.md §1.7`) | 1–2 |
| `navic_health` *(planned)* | NavIC SPS health transition; unavailable until the NavIC decoder lands | 1–2 |
| `jamming_detected` | station AGC departure (or a Septentrio front end's gain cut of 4 dB) corroborated by CW, the receiver's jam flag, a simultaneous C/N₀ drop or a neighbouring station's own corroborated interference (`params.neighbours` names the nearest eight, `params.neighbour_count` the total), or a near-total AGC collapse (a gain cut of 10 dB), confirms jamming (`DEFENSE-PNT.md §2`, `§4`) | 1, → 2 on severe/full-lock-loss evidence; 0 on clear |
| `spoofing_suspected` | ≥2 independent station physics domains are unassured together, or one with the receiver's own spoofing flag (`DEFENSE-PNT.md §3–4`); see §8 | 2; 0 on clear |
| `station_assurance` | a station's fused integrity state changes among `assured`, `inconsistent` and `unassured`; carries every check's evidence ([proposal](proposals/STATION-ASSURANCE.md)) | 2 unassured, 1 inconsistent, 0 assured |
| `environment_sensor_health` | environmental instrumentation changes among `ok`, `degraded`, `fault`, `stale` and `unknown`; includes validity, disagreement, saturation, flatline and calibration evidence | 1 on degradation/fault/stale/unknown; 0 on recovery |
| `environmental_change` | the station-specific temperature, RH, pressure, rate or dew-point-spread check changes among `normal`, `changed`, `severe` and `unknown` after filtering | 1 on changed/severe or stale unknown; 0 on recovery. Advisory only; never an attack classification |
| `regional_pressure_anomaly` | a qualified station's pressure tendency changes among `coherent`, `local_change`, `severe` and `unknown` relative to fresh surveyed neighbours | 1 on local/severe, incoherent, sensor-fault or stale context; 0 on coherent. Advisory only |
| `barometric_height_consistency` | regional-weather-corrected barometric height and synchronized GNSS height change among `consistent`, `inconsistent`, `diverged` and `unknown` | 1 on inconsistent/diverged or ambiguous/fault/stale context; 0 on consistent. Only qualified inconsistency enters fusion |
| `station_rf_degraded` | one station RF metric departs its baseline, a Septentrio front end's gain rises 4 dB above its baseline (less power arriving: the antenna path), or every signal's C/N₀ drops with a quiet front end; early warning, not an attack claim. For a Septentrio station `params.gain_cut_db` and `params.gain_rise_db` give the largest cut and rise, and `params.gain_cut_front_end` and `params.gain_rise_front_end` the front end showing each. A degradation that includes such a rise carries `params.antenna_path: true`, and its message says to check the antenna, its amplifier and its cable. `params.baseline_relearned` on a clear of this event, or on a clear or an easing of `jamming_detected`, means a baseline was learned again in the last ten minutes: the self-healing hold accepted the level as the station's normal, and the departure did not go away (`DEFENSE-PNT.md §2`) | 1; 0 on clear |
| `antenna_fault` | a u-blox receiver's antenna supervisor reports a short or an open (`params.cause` `short` or `open`), or the station shows a C/N₀ collapse with no jamming signature (`params.cause` `signal_loss`): it had at least five satellites locked and now has none, while its receiver keeps reporting satellite lists and shows no AGC departure, no CW tone and no jam flag (`DEFENSE-PNT.md §4`). The collapse cannot tell a lost antenna from a broken cable or a blocked sky, and it is claimed only of a station the collector has seen tracking since it started | 1; 0 on clear |
| `boot_loop` | Private ESP32 evidence of three or more consecutive fault resets (`suspected`). A new report showing five minutes of uptime clears it (`ok`). Both use the 60 s debounce. See [reset evidence and limits](NETWORK-DIAGNOSTICS.md#identify-a-reboot). | 1 on warning, 0 on clear |
| `rtc_backup` | a station's board reports that its RTC came back from a loss of main power without its time (`lost`), so its backup supply did not carry it: no cell, a spent one or an open holder. It returns to `ok` when the board reports the loss answered: by a later loss the clock counted through (`params.backup` `proven`, with `params.power_down` and `params.power_up`), by an operator's battery service, or by a DS3231M or MAX31328 keeping its calendar across a power-on (`params.backup` `unproven`). No board measures its cell, so nothing is learned between losses ([RTC service](../esp32/docs/RTC-SERVICE.md#backup-proof)). Raised from board reports, which only private audiences receive | 1; 0 on clear |
| `capability_signal_lost` | a demonstrated `(gnssId,sigId)` is unseen past `CapSignalLostAfter` while its station remains alive | 1 |
| `capability_impossible` | an observed signal lies outside the station's declared tudorgps capability set | 2 |
| `ura_alert` | GPS/QZSS URA-alert flag transition : LNAV HOW bit 18 / CNAV bit 38 — the SV's own "use at own risk" declaration (IS-GPS-200N §20.3.3.2, a §6.4.6.3 marginal condition) | 1 on raise, 0 on clear |
| `wn_mismatch` | broadcast week number (LNAV 10-bit / CNAV 13-bit, rollover-disambiguated) disagrees with the collector wall-clock week — the cheapest time-domain anomaly: upload error, SV clock fault, or a replayed/spoofed signal carrying a wrong week | 2 on mismatch, 0 on recovery |
| `bds_integrity_flag` | a BeiDou SV's broadcast per-signal integrity flags (DIF/SIF/AIF, Table 7-23 of BDS-SIS-ICD-B2a and -B1C) change state: the B2a signal's on its `C##@8` row from B-CNAV2, the B1C signal's on its `C##@6` row from B-CNAV1, each its own event naming its signal — the constellation's own real-time integrity channel, e.g. DIF=1 "the error of message parameters broadcasted in this signal exceeds the predictive accuracy". Warning on any raise (the ICD defers the flags' numeric thresholds), info on clear | 1 on raise, 0 on clear |
| `xsig_divergence` | one physical SV's two independently-decoded signals (Galileo E1-B I/NAV `E##@0` vs E5a F/NAV `E##@3`) broadcast diverging ephemerides under one IODnav — a signal-selective fault or spoof; the cross-signal agreement evidence F/NAV was wired to provide. Subject is the physical SV name (`E14`, no `@sig`); Galileo-only (same-IODnav I/NAV and F/NAV carry the same CED per GAL-OS-SIS-ICD §5.1.9.2, so agreeing signals differ by exactly 0 m — GPS LNAV-vs-CNAV / BDS D1-vs-B-CNAV2 are independent curve fits needing their own tolerance analysis). Warning in v1: a single-collector observation corroborates rather than convicts | 1 on divergence, 0 on clear |
| `leap_mismatch` | an SV's broadcast current leap-second count (BeiDou B-CNAV2 MT34's BDT-UTC ΔtLS today, via the fixed BDT = GPST − 14 s alignment) disagrees with the collector's configured GPS−UTC count (regression fix — the regression fix cross-check): a stale config after a real leap event, or a bogus broadcast. GNSS-side axes are unaffected; UTC-facing output is shifted by whole seconds | 1 on mismatch, 0 on recovery |

The two `*_health` types cover QZSS and NavIC. QZSS L1S also carries **DC Report**
disaster/crisis messages (earthquake/tsunami), a messages stream for Japan that the
collector relays in the `l1s` feed and raises no event from.

---

## 6. Corroboration & trust (the "Integrity" namesake)

Provenance and plausibility combine into a per-observation trust picture, reusing radiolistener's
tiers (`Source.Tier()`): our own dialed RF > authenticated edge push (ATECC > software cert >
token) > unauthenticated LAN > third-party. But GNSS adds cross-receiver corroboration that is
uniquely strong because *every* receiver in view should hear the *same* broadcast:

- **Broadcast agreement.** The navigation message for a given SV/IOD is identical for every
  receiver on Earth in view. If two authenticated receivers decode the *same* SV/IOD to
  *different* ephemeris bits, one is faulty or one is being spoofed — a hard integrity alarm that
  needs no external truth. (Store raw frames from all receivers; compare the decoded element sets,
  not just positions.)
- **Coverage plausibility.** An SV that *should* be visible to N receivers (by geometry) but is
  reported by only one is suspect; an SV reported by a receiver from a position where it is below
  the horizon is impossible (a physics gate).
- **Capability plausibility (tudorgps).** Each observer's decoded-signal capability is known from
  its `tudorgps` fingerprint (`docs/DESIGN.md §3`). A node whose silicon *cannot* track L5
  reporting L5 frames is a forged/proxied feed; a node that *can* track E6/L5 but never does is a
  config/antenna fault. The fingerprint sets the expectation; deviation is the signal.
- **Confidence** (`conf` in the feeds) = number of independent authenticated chains corroborating
  an SV's state — a render cue in the map (solid vs. hollow/dimmed/badged), exactly as
  radiolistener does for aircraft/ships.

**As-built status :** `conf` is served on every `svs` entry and stamped into every
**satellite×signal (svs-subject) event's** `params` — the station-subject, SBAS-subject
(`S##`), and cross-signal (`xsig_divergence`) event families deliberately carry no `conf`
(their subjects are not satellite×signal keys; regression fix) — counted from per-source
decoded-nav-frame recency inside the 60 s
fresh-receiver window (§2), so consumers can distinguish multiple recent witnesses
from one source. This counts reception, not agreement on decoded elements.
The **broadcast-agreement divergence detector** (same SV/IOD decoded to different bits by
different receivers → hard alarm) additionally needs per-source element hashes and
remains planned. Authenticated per-observer push identity is already implemented;
the missing piece is retaining and comparing those element hashes.

---

## 7. Galileo OSNMA protocol-data evidence

Galileo's Open Service Navigation Message Authentication (OSNMA) gives a conforming receiver the
material needed to authenticate I/NAV data using a Merkle-root trust anchor, a delayed-disclosure
TESLA key chain, and MACK tags. NavListen does **not** perform that verification today. It decodes
the 40-bit E1-B field and reports only whether nonzero protocol data was seen recently, whether
recent fields remained all-zero, or whether reception is stale. `osnma_change` tracks those three
observation states. It must never be described as authentication succeeding or failing: nonzero
bits can still be invalid, and a satellite with an all-zero field may be authenticated through
cross-authentication from another satellite. Full verification requires a trusted root/public-key
update path, time checks, DSM reconstruction, TESLA-chain validation, and navigation-tag checks.
Even a successful authentication result would establish provenance, not guarantee orbit quality;
the independent continuity and reference-orbit checks remain separate evidence.

---

## 8. Spoofing & plausibility gates (physics first)

Cheap, always-on gates that catch the common attacks and gross errors without any crypto. **Each
gate below carries its as-built status ** — this section is the design set, not a claim
of coverage:

- **No teleports / continuity** — *implemented as the per-SV disco detectors* (`orbit_disco`/
  `clock_jump`, §3): an SV ECEF that jumps beyond orbital dynamics between consecutive
  ephemerides → flag.
- **Below-horizon impossibility** — *planned; blocked on station positions (the
  observer-geometry pass)*: a receiver reporting an SV at negative geometric elevation for its
  known position → flag the *receiver*, not the SV.
- **Doppler sanity / coherent delta-Hz** — *planned; blocked on station positions for the
  predicted range-rate*: observed Doppler outside the physically possible range for the SV's
  range-rate (docs/MATH.md §2.2) → flag. This is the named NEXT station-fusion gate.
- **Valid-range checks** — *partially implemented as per-SV classifiers and ingest gates*:
  SV id / PRN envelopes, week number vs wall-clock (`wn_mismatch`, regression fix/
  regression fix), URA/SISA table-bounded decode. IOD monotonicity — *planned*.
- **Cross-constellation clock coherence** — *planned; input decode partial*: the broadcast
  inter-system offsets (docs/MATH.md §8) should be mutually consistent across receivers.
  Galileo GGTO and BeiDou BDT-UTC now decode; the coherence detector itself
  is tracked P6+ work.
- **Jamming context** — *implemented* (`jamming_detected`/`station_rf_degraded`, DEFENSE-PNT
  §2/§4): u-blox MON-HW/MON-RF jamming/AGC indicators, and a Septentrio receiver's
  front-end gains, raise the prior on a receiver's
  environment being hostile, down-weighting its votes (`rf_trust`). With the station's
  assessment, that weight gives `conf_weighted` (`OUTPUT.md §1.1`).
- **Station solution, clock and time consistency** — *implemented* (station integrity checks,
  DEFENSE-PNT §3): the receiver's position against its surveyed antenna and its own velocity,
  its clock bias against its drift, and its time against independent clocks, from telemetry
  `0x03` and the board's pulse timing. These form the position, receiver-clock and
  time-reference domains of the spoofing fusion.
- **Cross-signal broadcast agreement** — *implemented for Galileo (regression fix,
  `xsig_divergence`)*: one SV's independently-decoded I/NAV and F/NAV positions compared under
  one IODnav at one propagation epoch — the intra-SV analogue of §6's cross-receiver
  broadcast-agreement check, catching a signal-selective fault/spoof.

Every gate is a *plausibility* judgement, cheap and independent of signatures — the failures they
catch (a replayed constellation, a lifted-and-shifted receiver, a bad upload) are exactly the ones
signatures miss.

> **Fusion coverage.** The station-level *fusion* (`spoofing_suspected`) requires
> `SpoofGateQuorum` (2) independent physics domains unassured together, or one with the
> receiver's own spoofing flag. Five domains are wired (`WiredSpoofGates = 5`): signal power,
> position, receiver clock, time reference and qualified barometric position. A station contributes the domains its receiver
> reports — one that sends only NAV-SAT and MON-RF has signal power alone and cannot reach the
> quorum — and its integrity assessment says which are available. A single domain is a
> degradation signal, not an attack claim, and surfaces as `station_assurance` `inconsistent`.
> Environmental sensor-health, change and regional-pressure checks are explicitly advisory and
> do not enter this count, the fused score or `unassured_domains`. Barometric position can enter
> only after explicit installation qualification and a coherent regional comparison. It shares
> the GNSS height observation with static position, but adds an independent pressure-derived
> displacement model; temperature, RH and multiple pressure channels do not add extra votes.
> The daemon exports `navlistener_spoof_gates_wired` and `navlistener_spoof_gate_quorum` gauges
> (alert on `wired < quorum`). The per-SV plausibility gates above (`wn_mismatch`, discos,
> envelopes) fire independently of the quorum.

---

## 9. Hardening (the C1–C11 discipline)

Integrity code parses untrusted broadcast and receiver data. Its security
requirements cover bounded reads and allocations, safe serialization, and
synchronized access to shared state:

- Every frame decoder is **bounds-checked** and **fuzzed** (`go test -fuzz`); a short/oversized
  frame is dropped, never read past.
- All shared integrity state is **race-clean** (Go race detector in CI; counters are
  `atomic` or mutex-guarded).
- Feed serialization **sanitizes** any string field (receiver-supplied `remark`/`owner`/vendor)
  before JSON encoding — no untrusted bytes reach the encoder.
- The push endpoint validates every length prefix against `MaxFrameLen` before allocating.

---

## 10. What we report and where

| Signal | Feed field (`docs/OUTPUT.md §1`) | Event |
|---|---|---|
| health | `health_code`, `health_issue_level`, `health_subcode` | `health_change`, `qzss_health`, `navic_health`, `sbas_health` |
| ephemeris age | `eph_age_m` | `eph_aged` |
| orbit disco | `orbit_disco_m`, `orbit_disco_age_s` | `orbit_disco` |
| clock jump | `time_disco_ns` | `clock_jump` |
| accuracy | `sisa_valid`, `sisa_m`, `acc_index` | `sisa_change` |
| per-receiver Doppler (planned) | reserved `perrecv.delta_hz(_corr)` | coherent-delta detection planned |
| Galileo SIS status | `galileo_shs`, `galileo_dvs`, `galileo_sis_status`, `galileo_dummy`, `acc_index` | `galileo_sis_status_change` |
| Galileo I/NAV alert mode | `galileo_alert_page`, `galileo_alert_page_age_s` | `galileo_alert_page` |
| OSNMA protocol data | `osnma`, `osnma_data_status` | `osnma_change` |
| silence | `last_seen_s` | `observation_lost` (SV), `station_offline` (observer), `sbas_lost` (SBAS PRN; regression fix) |
| corroboration | `conf`, `perrecv` | — |

**Scope :** this table maps the core per-SV integrity signals to their primary feed
fields; it is deliberately **not** the full event vocabulary. The authoritative, complete event
list — including `ura_alert`, `wn_mismatch`, `leap_mismatch`, `bds_integrity_flag`,
`galileo_sis_status_change`, `galileo_alert_page`, `position_unknown`, `xsig_divergence`, the two capability events, the station-RF and
environmental events, and `station_assurance` — is §5's table, which is kept matched to the
shipped `Type:` literals.

Field names and event vocabulary are defined once, in `docs/OUTPUT.md`; the integrity layer
emits to that standard and consumers read it from there.
