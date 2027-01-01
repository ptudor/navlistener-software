# navlistener — Output Contract

**Status: implemented v2 API, event stream, and historian contract.** The collector
serves these feeds through `go/internal/serve`; Integrity Station consumes them.
Reserved fields and planned endpoints are identified below and may be absent from
current responses. Consumer migration requirements are recorded in §6.1. See
`docs/DESIGN.md` for the pipeline, `docs/MATH.md` for how the emitted numbers are computed,
`docs/CONSTELLATIONS.md` for signal/SV coverage, and `docs/INTEGRITY.md` for event detection.

> **Native API.** `navlistener` serves one versioned API. Consumers use the
> contract below. A differential-test harness may translate independent feed
> formats, including galmon's, to compare numerical outputs over identical
> captured frames (`docs/MATH.md §12`).

---

## 0. The contract at a glance

- **One API**, versioned: the `/gnss/api/v2/` feeds (`audiences`, `svs`, `global`,
  `observers`, `almanac`, `almanac-records`, `sbas`, `has`, `l1s`), the GPS YUMA download at
  `/gnss/api/v2/almanac/gps.yuma`, plus the operational endpoints (§2), event API,
  and SSE stream (§3).
- **Envelope** on every JSON response:

  ```json
  { "ok": true, "time": "2026-07-07T12:00:00Z",
    "data": { "schema": "2.0", "svs": { "E14@0": { "...": "..." } } } }
  ```

  Errors: `{ "ok": false, "error": "…", "code": … }`. `time` is RFC3339 UTC.
- **Keys** are `snake_case`. **Units are SI and explicit**: metres, seconds, nanoseconds —
  the same unit for the same quantity in every feed (the almanac is metres, like everything
  else). **Every field has exactly one JSON type** — no bool-or-int fields, no
  English-to-parse. Enums are numeric codes defined in §2.2.
- **SV keys** are `name@sigid` (e.g. `G05@0`, `E14@0`, `J03@0`, `I04@0`); SV names are the
  RINEX letter + zero-padded PRN. gnssid numbering is the single internal convention
  (u-blox order, `docs/CONSTELLATIONS.md §0`): GPS 0, SBAS 1, Galileo 2, BeiDou 3, QZSS 5,
  GLONASS 6, NavIC 7. **sigid 0 is the constellation's primary civil signal** (§1.1), so the
  key normalizes to `@0` even where the u-blox NAV-SAT/SFRBX sigId differs — e.g. Galileo
  E1-B (u-blox sigId 1) is keyed `E14@0`, not `E14@1`. Consumers key on the numeric
  gnssid + this normalized sigid, never the receiver's raw sigId.
- **GLONASS is a first-class constellation**: its `x_m/y_m/z_m` appear in `svs` like every
  other SV (from the PZ-90 RK4 propagator, MATH.md §3). No feed omits a constellation's
  position as a special case.

### 0.1 Audience discovery and selection

`GET /gnss/api/v2/audiences` returns `public` and its opaque policy revision without
credentials. With
`Authorization: Bearer <read-token>`, it additionally returns only the server-resolved,
currently materialized `operator:<instance>`, `organization:<id>`, and `collection:<id>`
grants for that principal, plus the principal id and an opaque discovery `revision`. The
revision covers the read-principal revision, visible grant set, process boundary, and current
policy epoch of every returned audience. Ingest credentials are not read credentials. An
authenticated example is:

```json
{"ok":true,"time":"2026-08-10T12:00:00Z","data":{"schema":"2.0","principal":"viewer-a","revision":"8b66e5b4b193719af7cbfa16e0613a555cf9d0f110dccec012fd6057793d6e5b","audiences":["public","organization:customer-a"]}}
```

A client selects one returned key with `X-GNSS-Audience` on every feed, events query, and SSE
request. The header is a selector, not authority: the collector validates it against the
principal before resolving the physically separate live state and detector/event cursor.
Unknown or ungranted values return `403`/`404`; the server never returns an operator superset
for client filtering. Every feed carries the effective key as `data.audience`.

Public responses remain shared-cacheable (`Cache-Control: public, max-age=30`). Every
response from an audience-selectable endpoint — feeds, `coverage`, `audiences`, the events
query/summary/conditions and the SSE stream, public bodies included — sends
`Vary: Authorization, X-GNSS-Audience`, so a shared cache keys the stored public body by those
selectors instead of answering a later credentialed, audience-selected request with it. Every
authenticated response additionally sends `Cache-Control: private, no-store`; private bodies
are rendered outside the shared public cache. Clients partition local caches and
`Last-Event-ID` by `(server, principal, audience, authorization revision)` and erase the
applicable private cache family on logout, revision change, audience loss, server/principal
change, or `401`/`403`.

Anonymous public JSON feed responses include a weak `ETag` for the rendered
bytes. A matching `If-None-Match` on GET or HEAD returns 304 only after the
same policy checks as a full response. Responses to feed requests carrying
`Authorization` use `private, no-store` even for a public selection.

Historical event windows are additionally clamped to the collector's current policy epoch.
The conservative epoch starts at process boot and advances for every audience affected by an
ingest-authorization change; older durable rows remain forensic evidence but are not silently
republished under a later policy. The affected SSE replay ring is cleared and connected clients
must reconnect/re-authorize across the same boundary.

Current consumer behaviors, pinned 2026-07-07 (migration facts, not design constraints):

- **mapintsat** (`dotnet/IntegrityMap/Services/FeedClient.cs`; converters/models in
  `IntegrityMap.Core`; Swift mirror `swift/IntegrityMap/Services/FeedClient.swift`) fetches
  `https://intsat.space/api/svs.json` and `https://intsat.space/gnss/api/v1.1/almanac`,
  multiplies almanac ECEF by 1000 (`AlmanacEntry.EcefMeters`), tolerates `healthissue` as
  bool-or-int (`FlexibleBoolConverter`), and resolves GLONASS positions from the almanac.
  The Swift and Windows maps now preserve NavIC ID 7 and omit terrestrial IMES (4).
- **intsat**: `gnss-history-collect` fetches the five galmon feeds via `internal/fetch`
  (upstream `[upstream] base_url`, **currently `http://localhost/api`** — an Apache
  `mod_cache` proxy fronting galmon.eu); its own detector is a galmonmon port; `serve/v11.go`
  re-emits a coded "schema 1.1" tier whose almanac passes galmon's hyphenated km fields
  through untouched.

All of that is what §6.1 migrates. None of it constrains this contract.

---

## 1. The feed set (`/gnss/api/v2/`)

### 1.1 `svs` — one entry per satellite×signal

Object keyed `name@sigid`. A receiver-verified Septentrio navigation page of a
message the collector decodes goes through the decoder a u-blox frame of the same
broadcast does, after the collector's own parity or CRC and identity checks
(CONSTELLATIONS.md §2.2). A verified page or u-blox frame of a signal the
collector does not decode still establishes reception (§3, reception only), and
a decoded one establishes it before an ephemeris is available. A page uses the
u-blox identifier of the component that carries its message, so one broadcast
heard by a u-blox and a Septentrio receiver is one row: GPS L2C is `@4`
(L2 CM), not the `0:3` its capability is named by. Each row reports
health from that signal's decoded broadcast when available. Otherwise its
`health_code` is 0. The global navigation totals count these same rows.

Optional fields are absent until known.

The collector exposes checked regional messages for up to 60 seconds on
the reception rows. Their `health_code` stays 0. They do not enter the
orbit or integrity calculations.

| Field | Type | Meaning / source |
|---|---|---|
| `full_name` | string | human label, e.g. `"GPS-5"`, `"Galileo-14 (E1B)"` |
| `name` | string | SV name `"G05"` (RINEX letter + PRN) |
| `gnssid` | int | constellation id (`docs/CONSTELLATIONS.md §0`) |
| `svid` | int | PRN within constellation — except **QZSS**, which serves the u-blox svId 1–10 (`J03` = svid 3 = PRN 195; PRN = svid + 192). Intentional: see `docs/CONSTELLATIONS.md §3.1` ("svId, not PRN") and the `"J03@0"` example below |
| `sigid` | int | signal id (0 = the constellation's primary civil signal) |
| `qzss_l6` | object | SBF-only `J##@64` (L6D) or `J##@65` (L6E). Channel, PRN, service, type ID, header fields, start and service alert. Optional `compact_ssr` holds the first supported 4073 header at a subframe start. Its epoch is seconds of week for subtype 1 or seconds of hour otherwise. Complete subtype 1 masks give the GNSS, satellite, signal and cell selections. |
| `navic_l5` | object | UBX and SBF `I##@0`. Latest checked subframe, next start time in seconds of week, alert, AutoNav and idle status. A non-idle subframe carries `clock`, `orbit` or `message`. Week fields retain the ten transmitted bits. Text is a 25-octet array. |
| `navic_pair` | object | Matched SF1 clock and SF2 orbit from one receiver session. `received_at` is SF2 reception in Unix seconds. Expires within 48 seconds or on a break in the sequence. |
| `health_code` | int | §2.2 enum: 0 unknown · 1 OK · 2 not-ok · 3 do-not-use. **Galileo** is derived from the complete per-signal SIS decision, not SHS alone: Healthy → 1; Marginal or Extended Operations Mode → 2; Unhealthy/dummy → 3; a contradictory status combination → 2 with issue level 2. It remains 0 until enough CRC-valid SHS/DVS/SISA evidence has arrived |
| `health_issue_level` | int | 0 none · 1 warning · 2 error |
| `health_subcode` | int | raw broadcast health bits (0 when none). **Galileo**: the signal-specific two-bit SHS; use the explicit Galileo fields below for interpretation. **GLONASS**: a packed pair — low 3 bits = the raw Bn word (only its MSB, value 4, is the malfunction flag), bit 3 (value 8) = the GLONASS-M ℓn fast malfunction flag (regression fix; GLO-ICD-5.1 §4.4, Table 5.1) — so a Bn-vs-ℓn disagreement window is visible |
| `galileo_shs` | int | Galileo-only raw signal health status: 0 Signal OK · 1 out of service · 2 Extended Operations Mode · 3 in test. Signal-specific on E1-B `@0`, E5a `@3`, and E5b `@5`; absent until decoded |
| `galileo_dvs` | int | Galileo-only raw data-validity status: 0 navigation data valid · 1 Working Without Guarantee. It participates in the derived SIS status and is never hidden behind SHS |
| `galileo_sis_status` | string | Galileo-only derived per-signal status: `healthy`, `marginal`, `unhealthy`, `extended_operations`, or `inconsistent`. The first four are the GAL-OS-SDD-1.3 Table 6 states. `inconsistent` is NavListen's fail-closed label for a decoded combination that cannot be the specified EOM signature; raw SHS, DVS, and `acc_index` remain available for audit. Absent while the required status inputs are incomplete |
| `galileo_dummy` | bool | Galileo-only dummy-navigation latch. `true` makes the SIS immediately unhealthy; it clears only after fresh status and SISA fields arrive after the dummy page. `false` means a previous dummy condition has been superseded; absent means no dummy page has been observed for this row |
| `galileo_alert_page` | bool | Galileo I/NAV-only live alert-page observation. `true` means a structurally paired, CRC-valid alert page was received within 60 s; `false` means one was seen previously but the live window expired; absent means none observed. The alert payload remains reserved, so this is independent evidence and does not invent SIS health |
| `galileo_alert_page_age_s` | int | seconds since that CRC-valid Galileo alert page; emitted with `galileo_alert_page` |
| `eph_age_m` | float | ephemeris age, minutes = `ephAge(tow,t0e)/60` (MATH.md §1.1). **Sign convention :** legitimately **negative** while now precedes the reference epoch — for GLONASS that is the steady state for roughly the first half of every tb interval, because the immediate data are referred to the *middle* of the interval (GLO-ICD-5.1 §4.4); Kepler-family ages can likewise be briefly negative before toe. Consumers must not assert `eph_age_m ≥ 0`. Past the constellation's serving cap the value switches to the monotone wall-clock age since apply |
| `sisa_valid` | bool | true only when `sisa_m` is a meaningful metres conversion. False includes a "none/no accuracy" sentinel, a reserved/raw index with no metres mapping, and Galileo SISA 125 while `galileo_sis_status=extended_operations` because that EOM value is a mode marker rather than a ranging-accuracy estimate; inspect `acc_index` and constellation-specific status rather than equating every false value with NAPA |
| `sisa_m` | float | URA/SISA in metres (MATH.md §6); meaningful only when `sisa_valid` |
| `acc_index` | int | raw broadcast accuracy index (URA / URA_ED / SISA per constellation, MATH.md §6); present whenever an accuracy field has been decoded — including the "no accuracy prediction, use at own risk" sentinels (GPS/QZSS URA 15, IS-GPS-200N §20.3.3.3.1.3; CNAV URA_ED 15/−16; Galileo SISA 255) that `sisa_valid=false` alone can't distinguish from "not yet decoded". **Galileo:** 126–254 have no metres mapping but are explicitly *not NAPA* for the SIS decision; 125 in EOM is a mode marker, not a ranging-accuracy claim. **Signedness follows the signal's ICD accuracy field** : LNAV URA on `@0` rows is unsigned 0..15; CNAV URA_ED is signed −16..15 on every CNAV-family row — GPS `@3`/`@6`-family **and QZSS `@4`/`@5`/`@8`/`@9`** (QZSS CNAV rides QZSS's own sigIds; regression fix) — a consumer re-deriving metres must treat CNAV values as signed (prefer `sisa_m`, the decoded value). **BeiDou `C##@8` rows are a packed composite** : B-CNAV2's four SIS accuracy indices as `SISAIoe<<11 \| SISAIocb<<6 \| SISAIoc1<<3 \| SISAIoc2` (16 bits — SISAIoe's 5 bits end at bit 15, max 65535; the earlier "17 bits" was an arithmetic slip, regression fix), served with `sisa_valid` permanently `false` because the index→metres definitions are deferred by the B2a ICD itself (§7.16: "will be published in a future update") — do **not** push a `@8` `acc_index` through a URA/SISA table. BeiDou `C##@6` rows carry the same composite from B-CNAV1, whose ICD defers the definitions the same way |
| `alert` | bool | GPS/QZSS broadcast URA-alert flag (regression fix/regression fix; IS-GPS-200N §20.3.3.2 LNAV HOW bit 18, CNAV header bit 38): true = the SV declares its URA may be worse than broadcast — use at own risk; absent until decoded |
| `wn_mismatch` | bool | broadcast week number disagrees with the collector wall-clock week after rollover disambiguation; absent until a broadcast WN has been decoded |
| `iod` | int | issue-of-data (IODE/IODnav/AODE per constellation) |
| `orbit_disco_m` | float | position discontinuity at last ephemeris changeover, metres (INTEGRITY.md §3); **absent** when not yet computable (first ephemeris, stale, failed guard) — never a sentinel number |
| `orbit_disco_age_s` | float | seconds since that changeover |
| `time_disco_ns` | float | clock discontinuity at changeover, nanoseconds; absent like `orbit_disco_m` |
| `osnma` | bool | Legacy Galileo E1-B `@0` presence boolean: `true` means a nonzero 40-bit OSNMA protocol field was seen within 60 s. It is not an authentication result. `false` is retained for compatibility but is ambiguous between a recent all-zero field and stale reception; new consumers must use `osnma_data_status` |
| `osnma_data_status` | string | Galileo E1-B `@0` protocol-data observation: `distributing` = a nonzero 40-bit field was seen within 60 s; `not_distributing` = fields are arriving but have remained all-zero for that window; `stale` = this row has historical OSNMA-field evidence but no field arrived within 60 s. Absent for never-observed/non-E1 rows. None of these values verifies the Merkle root, TESLA chain, disclosed keys, MACK tags, or navigation data, and a non-distributing satellite may still be cross-authenticated by another SV |
| `alma_dist_m` | float | reserved for the planned broadcast-ephemeris vs almanac/TLE comparison; not currently emitted |
| `last_seen_s` | int | seconds since any receiver last reported this SV |
| `freq_ch` | int | GLONASS-only : the FDMA frequency channel k ∈ [−7,+6] the tracked signal was received on (receiver `freqId − 7`, boundary-validated). Cross-checkable against the almanac entry's `freq_ch` (HnA-derived) for the same slot — a mismatch means mis-identification or spoofing. Absent for other constellations |
| `x_m`,`y_m`,`z_m` | float | ECEF metres at `tow` — **all constellations, GLONASS included** |
| `tow` | int | time-of-week (s) of the solution |
| `wn` | int | week number (full, disambiguated) — **GPS-continuous** (GPS week number, no 1024-week rollover) for GPS, Galileo, QZSS, and NavIC; **BeiDou is the exception**, reported as its own native BDT week (GPS week − 1356, BDT epoch 2006-01-01) — regression fix. A consumer diffing `wn` against the broadcast WN sees a 1024-week offset for Galileo/NavIC but not for BeiDou; this is intentional, not a bug, and is not expected to change without a version bump. |
| `best_tle` | string | reserved for the planned TLE comparison (MATH.md §11); not currently emitted |
| `best_tle_dist_m` | float | reserved for metres to the matched SGP4 position; not currently emitted |
| `klob_alpha`, `klob_beta` | float[4] | raw broadcast ionosphere coefficient sets — today BeiDou B1I D1 subframe-1 α/β (BDS-SIS-ICD-B1I §5.2.4.7, a materially different model from GPS's Klobuchar — do not feed to a GPS evaluator); served for query/replay and evaluator; absent until decoded |
| `bdgim` | float[9] | BeiDou B-CNAV2 MT30's BDGIM α1..α9 (B2a Table 7-10, TECu), raw — evaluation is follow-up. A B1C row (`C##@6`) carries the same set from B-CNAV1 subframe 3 page 1 |
| `dif`, `sif`, `aif` | bool | BeiDou B-CNAV2 entries : the B2a signal's broadcast real-time integrity flags (BDS-SIS-ICD-B2a Table 7-23 — data/signal/accuracy integrity), refreshed ~every 3 s; absent until the flag block decodes. A B1C row (`C##@6`) carries the B1C signal's own flags from B-CNAV1, refreshed with each subframe 3 (18 s) |
| `sismai` | int | the raw 4-bit signal-in-space monitoring accuracy index accompanying them (§7.17 semantics deferred by the ICD — raw only) |
| `utc_offset_ns` | float | broadcast system→UTC offset (ns), from the UTC parameters (MATH.md §8), evaluated at the feed instant. Populated today for BeiDou B-CNAV2 entries from MT34's BDT-UTC set (regression fix, Eq. 7-25 with the post-event ΔtLSF arm); sign: t_system − t_UTC (positive = the system's scale is ahead of UTC). Absent until decoded |
| `dt_ls`, `dt_lsf`, `wn_lsf`, `dn` | int | raw broadcast leap schedule accompanying `utc_offset_ns` (current/post-event leap counts, event week, event day) so consumers can handle a pending leap themselves; absent with it |
| `leap_mismatch` | bool | the broadcast current leap count disagrees with this collector's configured GPS−UTC count (regression fix — the regression fix cross-check); absent until a UTC set has decoded |
| `utc_drift_ns_day` | float | its drift term, ns/day |
| `gps_offset_ns` | float | broadcast system→GPS offset (ns; GGTO for Galileo, τ_GPS for GLONASS…), evaluated at the feed instant. Sign: t_system − t_GPS (positive = the system's time scale is ahead of GPS — Galileo Eq. 24 Δt_systems, GAL-OS-SIS-ICD-2.2 §5.1.8). Absent until decoded, and absent again on Galileo's all-ones broadcast withdrawal (§5.1.8) — never a stale offset |
| `a0g`,`a1g`,`t0g`,`wn0g` | float/int | raw inter-system offset polynomial terms (Galileo: a0g s, a1g s/s, t0g s, wn0g raw 6-bit truncated week — consumers re-evaluating at their own epoch disambiguate wn0g mod-64, exact under §5.1.8's ±31-week bound) |
| `af0`,`af1`,`af2` | float | raw SV clock polynomial (MATH.md §4) |
| `aodc`,`aode` | int | BeiDou age-of-data (BeiDou only) |
| `conf` | int | corroboration count (INTEGRITY.md §6): distinct sources with a structurally-decoded nav frame for this satellite×signal within the 60 s fresh-receiver window. Always present — 0 = no current nav corroboration (e.g. an observation-only entry), 1 = a single receiver's testimony, ≥ 2 = independently corroborated. Also stamped into every **satellite×signal (svs-subject) event's** `params` — station-subject (`jamming_detected`/`station_offline`…), SBAS-subject (`S##`), and cross-signal (`xsig_divergence`, physical-name subject) events carry no `conf`. The §6 broadcast-agreement *divergence* detector (same SV/IOD, different bits → hard alarm) is tracked P7 work — conf counts presence, it does not yet compare element sets |
| `conf_weighted` | float | the same fresh sources counted by vote weight, 0 ≤ `conf_weighted` ≤ `conf`: a source whose front end shows an AGC departure counts by its `rf_trust` (0.3), one whose station assessment is `inconsistent` at most ½, and one that is `unassured` or indicates spoofing not at all; a source with no RF or integrity evidence counts 1. Weights come from the audience's own view of each station, so a public view, which carries no RF or receiver solution, reads `conf_weighted` = `conf`. Stamped beside `conf` in svs-subject event `params` |
| `perrecv` | object | per-observer reception, keyed by observer id (below) |

`perrecv[<observer_id>]`:

**Current output:** Fresh primary-signal range observations emit `cn0_db_hz` and
`last_seen_s`. A receiver satellite-status report adds `used`, `elev_deg`, and,
when its extended form supplies them, `azi_deg`, `qi`, and `prres_m`; because
that report identifies the satellite rather than a signal, it annotates the
canonical `@0` row only. For Septentrio, the collector pairs MeasEpoch
measurements with SatVisibility revision 0 or 1 from the same receiver
session. Both observation times and receiver epochs must agree within
five seconds. Visibility alone never establishes reception.
When a configured surveyed station position and an SV
ECEF position are both available, the collector derives `azi_deg` and
`elev_deg` itself and supersedes the receiver-reported angles. A usable
dual-frequency measurement adds `iono_delay_m`, `iono_pair_sigid`, and
`iono_cal=0` (uncalibrated). `delta_hz`, `delta_hz_corr`, `iono_model_m`, and
`iono_resid_m` remain reserved and are not currently emitted. An anonymous
public contributor never receives a `perrecv` identity; an attributed public
station may receive one subject to its `publish_signals` grant.

| Field | Type | Meaning |
|---|---|---|
| `azi_deg`, `elev_deg` | float | look angles from that observer (MATH.md §5.2) |
| `cn0_db_hz` | int | carrier-to-noise density |
| `qi` | int | receiver quality indicator (0–7, u-blox scale) |
| `prres_m` | float | pseudorange residual reported by the receiver PVT |
| `used` | bool | SV used in the receiver's own nav solution |
| `last_seen_s` | int | seconds since this receiver last reported the SV |
| `delta_hz` | float | observed − predicted Doppler (INTEGRITY.md §3) |
| `delta_hz_corr` | float | `delta_hz` after receiver clock-drift correction |
| `iono_delay_m` | float | **measured** slant ionospheric delay, carrier-leveled geometry-free dual-frequency (MATH.md §7.4); absent when the receiver tracks only one frequency of this SV |
| `iono_model_m` | float | broadcast-model slant delay for the same epoch/geometry (Klobuchar/NeQuick-G/BDGIM) |
| `iono_resid_m` | float | `iono_delay_m − iono_model_m` — the model-vs-reality integrity signal |
| `iono_pair_sigid` | int | sigid of the second signal in the measuring pair |
| `iono_cal` | int | receiver-DCB calibration method: 0 uncalibrated · 1 daily model fit · 2 external DCB product |

Illustrative current response (example values, abbreviated):

```json
{ "ok": true, "time": "2026-07-07T12:00:00Z", "data": { "schema": "2.0", "svs": {
  "G05@0": {
    "full_name": "GPS-5", "name": "G05", "gnssid": 0, "svid": 5, "sigid": 0,
    "health_code": 1, "health_issue_level": 0, "health_subcode": 0,
    "eph_age_m": 12.4, "sisa_valid": true, "sisa_m": 2.4, "iod": 61,
    "orbit_disco_m": 0.42, "orbit_disco_age_s": 733.0, "time_disco_ns": 0.9,
    "last_seen_s": 2, "conf": 1, "conf_weighted": 1,
    "x_m": -15637892.3, "y_m": 20984773.1, "z_m": 6512240.7, "tow": 453612, "wn": 2427,
    "af0": 0.000123, "af1": 1.1e-11, "af2": 0.0,
    "perrecv": {
      "observer-1": { "azi_deg": 142.6, "elev_deg": 37.9, "cn0_db_hz": 44,
        "last_seen_s": 1, "iono_delay_m": 4.2, "iono_pair_sigid": 3, "iono_cal": 0 } }
  }
} } }
```

### 1.2 `global` — system-wide counters and time offsets

Flat object inside the envelope: `last_seen` (epoch s), per-constellation `<c>_svs` /
`<c>_sigs` live counts for `gps, galileo, beidou, glonass, qzss, navic, sbas`,
`gps_utc_offset_ns`, `gst_utc_offset_ns`, `gst_gps_offset_ns`, `bdt_utc_offset_ns`,
`glonass_utc_su_offset_ns`, `leap_seconds`, `total_live_receivers`, `total_live_signals`,
`total_live_svs`. Offsets are transcribed broadcast values (MATH.md §8), not computed by us;
receiver disagreement on them is an integrity signal, not an averaging problem.

`total_live_receivers` counts the stations with a navigation frame, a Septentrio range
measurement or an RF sample in the last five minutes. In a public view those are the
stations whose `observers` row (§1.3) has a `last_seen_s` of at most 300, plus one for all
anonymous contributors together, which have no row. A private row's age also follows board
reports and receiver solutions; those do not make a station a reporting receiver.

### 1.3 `observers` — the station list

Array of station records: `id`, `vendor`, `remark`, `disabled`, the receiver
liveness `last_seen` (epoch seconds) and `last_seen_s` (age at serving time) —
the most recent input of any kind the collector has from the station, the same
read model the `station_offline` detector uses, present on every station the
collector has heard from and omitted for one it never has — the station RF
read model `rf` (DEFENSE-PNT.md §6), the demonstrated `capabilities`, and, when a
capability fingerprint is declared, `declared_capabilities`,
`unexpected_capabilities` and `missing_capabilities`. Configured dial sources and
push stations seen in live state share the shape; dial-only metadata is absent
for push stations, and a station that has gone dark stays listed with its
climbing `last_seen_s` after `rf` is withheld as stale. Every `sig` in those four
lists is the signal's canonical primary u-blox sigId, the same vocabulary the
`capabilities` and `publish_signals` configuration keys use: a receiver tags
Galileo E1-B pages as sigId 1 and GPS L2 CM as sigId 4, but the fingerprint
records them as `2:0` and `0:3` (CONSTELLATIONS.md §2.1 lists the pairs). GLONASS
L1OF (`6:0`) and L2OF (`6:2`) are separate bands and stay distinct. The per-SV
`svs` keys are not canonicalized: E5a F/NAV entries remain `E##@3`. `satellites` says how
much of the sky the station hears: `heard` is the number of distinct navigation satellites
(SBAS excluded) with a decoded frame or verified page from it in the last 60 seconds, the
evidence and window of the coverage map; `peak` is the largest value sampled over the past
`peak_window_s` seconds, which is 86400 once the collector has watched the station for a day
and less after a restart. The object is absent for a station that has heard none in that
time. A capability's `count`
is the number of distinct navigation frames, or verified Septentrio pages, received on that
signal since the collector started; a record a feeder sends again after a reconnect is
counted once. Operator-supplied strings (`vendor`,
`remark`) are sanitized before serialization (INTEGRITY.md §9). A public
attributed station with a configured surveyed position receives `lat_deg` and
`lon_deg` according to its metadata grant. `coarse` rounds each coordinate to
0.1° and emits `position_precision_deg: 0.1` while withholding height. `full`
emits the configured coordinates and `height_m` at their stored precision.
The field `position_source` identifies a `surveyed` or `derived` marker. An opted-in
mobile observer publishes only the confirmed 0.1° cell of recent accepted 3D fixes.
The cell expires ten minutes after its last supporting fix. Versions and clock
drift are not served here. Per-SV reception belongs in the `svs` feed's
`perrecv` (§1.1), not inside the observer row.

An attributed public station can also display its GNSS `receiver_model` and
`country_code`. Generate its TOML entry from a saved bench report with
`python3 esp32/tools/public_station_profile.py --country US --sensors report.json`.
The tool checks the EEPROM device tree against the receiver's own UBX MON-VER
or Septentrio ReceiverSetup result and binds the label to the report's board ID.
Install the generated entry in the collector configuration when publishing the
station. For a software feeder, the operator can set the model from its equipment
record. Country is an operator selection.

With `client_status = true`, an attributed public receiver row can include
`firmware_version` (release and build number) and `uptime_s` (seconds since
the observer booted, at its last report). The station metadata grant must be
coarse or full. After eleven minutes without a fresh sample both fields expire.
A new session clears the previous version until the new client reports it.
`hardware_trust` is the collector's verification of the session's hardware
evidence. The dashboard shows it on one line between the firmware version and
the uptime: Locked for a verified locked ESP32 and Unlocked for a board
commissioned as Open. Test or unverified sessions show their own text label.

An opted-in client that reports board status while its GNSS receiver is
silent appears with its configured model, country and current client status.
GNSS last-seen time and satellite counts come from receiver observations.
The client-only row expires eleven minutes after its last board report.

The optional `sensors` setting enables `sensor_reporting` on an existing public
row. Its `sensors` object carries `sample_time` and measured values with sensor
name, quantity and unit. Pressure is local absolute pressure in hPa. An empty or
expired sample omits the object. The collector accepts samples under the
station's current attributed grant and clears them on withdrawal. A sensor
report cannot create a public receiver or increase its GNSS station count.

INA3221 bus voltage, current and shunt voltage readings include the one-based
integer `channel`. The collector also supplies a stable `rail` identifier for
the ZED/X20 and mosaic P3 shunt layout.

| `channel` | `rail` | `sensor` |
|---|---|---|
| 1 | `+5V` | INA3221 CH1 (5 V input) |
| 2 | `3V3_GNSS` | INA3221 CH2 (GNSS + antenna) |
| 3 | `3V3_SYS` | INA3221 CH3 (ESP32 + panel logic) |

Clients can translate the description using `rail` and display it alongside
the channel number. Use `sensor` verbatim if either field is missing or
unrecognized. Other shunt layouts omit `rail`. Other sensor types omit both
fields.

After startup the collector asks each eligible station for one fresh
environment sample over its authenticated connection. The public feed
waits for live measurements and applies the same eleven-minute freshness
limit even when a station cannot answer that request.

`rf` holds `rf_trust`, the C/N₀ fit (`cn0_mean_db_hz`, `cn0_elev_resid_var`, `num_sats`)
and, by the station's receiver, `bands` or `front_ends`. A u-blox band has `block`, `agc`,
`agc_departure`, `cw_suppress`, `noise_level`, `jam_state` and `ant_status`. A Septentrio
front end has `id` (the receiver's FrontEndID), `name` (`GPSL1/E1`, `L5/E5a/B2a`, …, with
`aux1` or `aux2` before it on an auxiliary antenna), `antenna` (0 main, 1 and 2 auxiliary),
`locked`, `gain_db`, `gain_departure_db`, `sample_variance` (nominally 100; absent when the
receiver reports none) and `blanked_percent`. `gain_departure_db` is the learned baseline
less the current gain: positive when the gain has been cut, negative when it has risen, and
absent until a baseline exists. While `locked` is false the front end's PLL is not locked
and it has neither `gain_db` nor a departure. Front ends are listed in `id` order. A gain is
in dB and is never served as a u-blox AGC count, nor a count as a gain.

`rf.baseline_relearned_at` marks a station whose RF baseline healed itself (DEFENSE-PNT.md
§2): the epoch second a band or front end last started learning its baseline again at a level
that had held. It is present for 48 hours after that and then absent, so a client can show
the station as recently self-healed to an operator who missed the event. The band or front
end it happened to carries `baseline_relearned_at` too, and, once its new baseline stands
(about ten minutes later), the departure that became its normal: `agc_departure_accepted` in
counts on a band, `gain_departure_accepted_db` on a front end, each the baseline it replaced
less the new one, so positive for a gain cut that was accepted and negative for a rise. The
mark is information, not a state: it changes neither `rf_trust` nor any event.

Authorized operator, organization and collection rows add `integrity`, the
station's assurance assessment ([proposal](proposals/STATION-ASSURANCE.md)):
`state` (`unavailable`, `unassured`, `inconsistent` or `assured`), the fused
`score`, `unassured_domains`, `spoofing_indicated`, `engine_version`,
`config_hash`, the installation (`mode`, `surveyed_position`, `max_speed_mps`),
and `checks`. Each check has its served `state`, the filtered `candidate`
behind it, `since`, `recovering_since` while a recovery is held, `evaluated_at`,
and the latest `metrics`, `thresholds` and `reasons`. It carries offsets from a
surveyed position, never coordinates. Public views exclude it, as they exclude
board telemetry, because it is evaluated from the receiver's own solution and
the board's pulse timing. `environment_sensor_health`, `environment_change`, and
`regional_pressure` are advisory checks in the same list. They retain unknown/stale state and
emit their own events, but do not enter the fused station score, `unassured_domains` or
spoofing quorum. A configured `barometric_height` check is lower-only physical evidence: it
can lower assurance only when a synchronized GNSS height change diverges from an
uncertainty-bounded, regional-weather-corrected pressure change. Its metrics expose pressure
endpoints, interval, neighbour count/age/distance, regional spread, GNSS change and combined
uncertainty. Missing or incoherent context remains `unavailable`.

Implemented board telemetry adds optional `board` to authorized operator,
organization and collection observer rows. `board.latest.details.environment`
contains separate `mcp9808_c`, `hdc2080_c`, `bmp388_bmp384_c`,
`humidity_percent` and local absolute `pressure_pa`; failed measurements are
`null`. `rtc`, `atecc`, `eeprom`, `resources`, `receiver` and `firmware` carry
component health, identity and context. `humidity_heater` reports the humidity
sensor's rare condensation-recovery runs and humidity-dwell counters; while its
`state` is not `normal`, the HDC values are `null`. On a P3, `regulator` reports the system
regulator's spreader temperature and the Wi-Fi transmit throttle it drives; it is not an
environmental reading. A P3's `sht3x` and `hih8121` carry its two other humidity sensors, each
with its own temperature and humidity, apart from `environment`. On a ZED/X20, `rtc_temperature`
is the DS3231M RTC's own temperature, in 0.25 °C steps. On a board with an RTC, `rtc_backup`
is what the RTC has shown of its backup supply: `state` is `unproven`, `proven` or `lost`, and
a proven backup names the loss of main power that proved it in `power_down_unix_seconds` and
`power_up_unix_seconds`, null otherwise
([OBSERVER-TELEMETRY.md](OBSERVER-TELEMETRY.md#rtc-backup-tag-27-version-1)). A `lost` backup
raises the `rtc_backup` event (§3). `board.latest` separates collector
receipt time from nullable sample UTC and includes boot session/sequence.
On an ESP32, `board.latest.session` is the boot ID. Firmware 38 adds
`board.latest.details.boot` with the reported reset code and reason, journal
boot sequence and fault streak ([diagnostics](NETWORK-DIAGNOSTICS.md#identify-a-reboot)).
`board.stale` and `board.last_interference` expose freshness and the previous
report as interference context. `board.timing` carries independently paced GNSS
and RTC pulse measurements, with its own `timing_stale` flag. Public views exclude
board telemetry.

Independently paced network reports appear as `board.network.details.network`,
with `board.network_stale` after eleven minutes. They include passive link and
collector diagnostics, boot-scoped counters, and the last eight transitions.
They do not overwrite `board.latest`, refresh GNSS signal health, or appear in
public projections. Historical queries use `observer-samples?kind=network` with
the same authorization and receipt provenance as sensor history. See
[network telemetry](OBSERVER-TELEMETRY.md#network-diagnostics-tag-22-version-1).

Reception reports are also independently paced. `board.reception` contains the
latest availability result in `details.reception` and the collector's independent
interpretation in `collector_reception`; `board.reception_stale` becomes true
after 15 seconds. `board.reception_events` retains up to 32 journal replays,
each under `details.reception_event`. For reception-version-2 observers,
`board.reception_power` contains the current C/N₀ observations and edge verdict
in `details.reception_power`, beside the collector's recomputation in
`collector_reception_power`; `board.reception_power_stale` uses the same 15-second
bound. `board.reception_power_events` retains up to 32 power transitions under
`details.reception_power_event`. Both event arrays deduplicate on the observer's
persistent boot/event identity. See [the reception contract](RECEPTION.md) for
model, validity, dwell and replay semantics.

Every board sample (`latest`, `timing`, `update` and the `last_interference`
snapshots) carries `hardware_trust` beside `details`: `none`, `open`, `test` or
`trusted`, as the collector verified it from the hardware evidence of the session
that delivered the sample ([commissioning](COMMISSIONING.md)). It is deliberately
not inside `details`. Everything in `details`, including
`details.update.trust_profile`, is the device's own account and is a label for
sorting a fleet; `hardware_trust` is the collector's result and is the only one
of the two that is evidence. A client shows a device as trusted hardware only
when `hardware_trust` is `trusted`, whatever `trust_profile` says. The same value
appears as `record.hardware_trust`, and on each entry of `record.transitions`,
in the authorized `/gnss/api/v2/updates` response, again beside the
device-reported `status` rather than within it. A reconnect whose evidence
verifies differently is recorded as a transition even when the device's report
is unchanged. `navlistener_update_security_drift` is also raised, on a collector
that verifies evidence, for a device reporting the Trusted hardware profile whose session
did not verify as `trusted`. See [ObserverDetails](OBSERVER-TELEMETRY.md) for field definitions,
cadence, replay caveats and bounded live retention. With the historian enabled,
samples also persist privately in `observer_samples`. The authenticated
`GET /gnss/api/v2/observer-samples` endpoint returns bounded environmental or
timing history for one receiver and private audience. It requires a native read
principal and applies receipt-time scope plus the current audience policy epoch;
history before collector startup or the latest audience reset is unavailable
through HTTP. See [the sensor-history contract](SENSOR-HISTORY.md) for parameters,
pagination, sequence encoding, resource limits, and explicit history boundaries.

### 1.4 `almanac` — coarse orbits for every known SV

Object keyed by SV name (`"C01"`, `"R07"`, `"J02"`, `"I03"`). This is the long-life,
all-SV view (acquisition-grade); `svs` remains the precision view.

Current entries come from live broadcast ephemerides plus decoded GLONASS, GPS,
Galileo, QZSS and BeiDou almanacs, which also cover satellites no receiver hears. A
GPS or Galileo almanac is served while within 3.5 days of its reference time, a QZSS
almanac within 72 hours, and a BeiDou almanac (B2a or B1C midi, or B1I D1 pages) within 7
days. There is no TLE fallback.

| Field | Type | Meaning |
|---|---|---|
| `name` | string | SV name |
| `gnssid` | int | constellation id |
| `observed` | bool | currently heard by ≥1 receiver (vs. almanac-only) |
| `ecef_x_m`,`ecef_y_m`,`ecef_z_m` | float | almanac-propagated ECEF, **metres** (MATH.md §10) |
| `lat_deg`,`lon_deg` | float | sub-satellite point (fallback / display) |
| `inclination_rad` | float | orbital inclination, radians |
| `t0e` | int | constellation-native almanac reference: GPS-family `Toe` in seconds-of-week; GLONASS `t_lambda` in seconds-of-day |
| `t` | int | evaluation time as Unix UTC seconds |
| `position_source` | string | `ephemeris` when an observed SV's fresh broadcast ephemeris supplies the position; `almanac` when decoded broadcast almanac elements are propagated |
| `lambda_na`,`t_lambda_na` | float | GLONASS-only: ascending-node longitude and its epoch (MATH.md §3.1) |
| `operable` | bool | GLONASS-only : the almanac CnA ground-segment health flag, `true` = operable. **Polarity note:** the broadcast word is inverted vs Bn/ℓn — Cn = 0 means malfunction (GLO-ICD-5.1 §5.3); this field re-normalizes it so `true` is always healthy. For an out-of-view slot this is the SV's only broadcast health surface (the ground path reaches every SV's almanac within ~16 h, §5.3); an inoperable slot's entry is still served — it's the flag that matters, not suppression. Absent for other constellations and until the slot's almanac decodes. |
| `freq_ch` | int | GLONASS-only : the slot's FDMA channel k from the broadcast almanac word HnA (GLO-ICD-5.1 Table 4.10) — the almanac side of the eph-vs-almanac channel cross-check (see `svs.freq_ch`) |
| `eph_source` | int | compatibility enum for orbit provenance: 0 broadcast navigation data · 1 TLE/SGP4 fill; use `position_source` to distinguish broadcast ephemeris from broadcast almanac |

`t0e` and `t` deliberately use different time bases; `t - t0e` is **not** an almanac age.

#### 1.4.1 Sharing and interchange

There are three almanac sharing surfaces. The evaluated position feed remains
the compact choice for maps and current-geometry consumers:

```sh
curl -fsS https://collector.example/gnss/api/v2/almanac
curl -fsS https://collector.example/gnss/api/v2/almanac | jq '.data.almanac'
```

The native source-record feed retains the decoded message-family records rather
than attempting to recover elements from ECEF:

```sh
curl -fsS https://collector.example/gnss/api/v2/almanac-records
curl -fsS https://collector.example/gnss/api/v2/almanac-records \
  | jq '.data.almanac_records[] | select(.name == "G12")'
```

`data.almanac_records` is an array because one subject may legitimately have
more than one source record (currently BeiDou D1, B-CNAV1 and B-CNAV2). It is ordered by
`name`, then `source`. Every record has:

| Field | Meaning |
|---|---|
| `name`, `gnssid` | subject satellite |
| `source` | `gps_lnav`, `qzss_lnav`, `galileo_inav`, `beidou_bcnav1`, `beidou_bcnav2`, `beidou_d1`, or `glonass_fdma` |
| `transmitter` | satellite whose frame carried the record; an almanac normally describes another satellite |
| `received_at` | original feeder reception time, Unix UTC seconds |
| `time_system` | `GPST`, `GST`, `BDT`, or `GLONASST` |
| `reference_time` | resolved almanac reference instant, Unix UTC seconds; absent for GLONASS, whose cyclic `NA` remains in its payload |
| `reference_week` | full, rollover-resolved week in `time_system`; absent for GLONASS |
| `week_raw`, `week_bits` | the week field actually broadcast with the source record/set, when it has one; absent for GPS/QZSS LNAV pages, which carry only time-of-applicability |
| message-family object | exactly one of `lnav`, `galileo_inav`, `beidou_bcnav1`, `beidou_bcnav2`, `beidou_d1`, or `glonass_fdma` (`beidou_bcnav1` and `beidou_bcnav2` are the same midi almanac block, named for the message that carried it), with all decoded orbit, clock, health, reference, page/issue, and source-specific fields in named SI units |

This is the collector's complete normalized decoded representation. It preserves
the values the decoders consume, including clock and health fields that the
evaluated `almanac` feed does not need. It is not a bit-for-bit recording of the
navigation words; deployments that require parity bits and undecoded/reserved
fields should retain the historian's raw frames.

For standard GPS interchange, the collector also emits the YUMA `.alm` layout
from ICD-GPS-240D §40.5:

```sh
curl -fsS -o current.alm \
  https://collector.example/gnss/api/v2/almanac/gps.yuma
```

The YUMA file includes currently valid GPS LNAV records only. Angular values are
radians, inclination is the direct angle, and the week is the specified
modulo-1024 decimal value. LNAV's individual almanac page carries an eight-bit
health word while YUMA carries the corresponding six-bit form: the exporter
copies the five signal-health bits and reduces the three-bit LNAV-data status to
its one-bit healthy/unhealthy summary. Empty live state produces an empty file.

Private views use the same endpoints with the read principal's bearer token and an
`X-GNSS-Audience` value returned by `/gnss/api/v2/audiences`. Public responses are
shared-cacheable; private responses are `private, no-store`. In the JSON position
feed, the envelope's `time` is the snapshot time and every entry's `t` is the instant
at which its ECEF was evaluated. Consumers should use `position_source`, not
`observed`, to identify the orbit solution that produced a position.

The collector does not label its other constellations as YUMA: that format is a
GPS control-segment format, not a generic multi-GNSS container. It does not emit
SEM because a conforming control-segment SEM record also needs SVN, 730-hour
average URA, and page-25 configuration values that are not part of an individual
broadcast almanac orbit record. RINEX navigation and RTCM are observation/message
exchange families rather than generic current multi-constellation almanac
snapshots. Those formats should be added only with their actual required source
data and semantics, never synthesized from evaluated ECEF.

### 1.5 `sbas` — augmentation-system health

Object keyed by SBAS PRN (`"131"`, `"136"`, …): `provider` (string, e.g. `"WAAS"`,
`"EGNOS"`, `"MSAS"`, `"GAGAN"` — the §CONSTELLATIONS provider table), `health_code`,
`last_seen`, `last_seen_s`, `last_type` (the raw message type of the most recent decoded
message, 0–63 — regression fix), `last_type_0`, `last_type_0_s` (when the last MT0 was seen;
absent until one has been).

`health_code` is 1 (OK) or 3 (do-not-use) and **latches on MT0 recency** : it
reads 3 while the last MT0 ("do not use for safety applications") is younger than the
DO-229-family 60 s exclusion (`sbasType0Hold`, QZSS-L1S §4.1.2.3), because a system
under test interleaves MT0 with its normal stream (the MT0/2 pattern, EGNOS-SDD-OS
§4.1) and a DO-229 receiver excludes the GEO on any MT0 sighting — the last *message*
being MT≠0 does not mean the GEO is usable. Consumers wanting the raw recency read
`last_type_0_s`.

`perrecv` (observer id → `{last_seen, last_seen_s}`) is **contract-reserved, not yet
served** : the SBAS state is currently store-global per PRN, with no
per-observer reception map; the field will appear when per-station SBAS attribution
lands.

### 1.6 `has` — the Galileo High Accuracy Service

`has` is one object, or `null` until a High Accuracy Service data page has been received
(and again a day after the last one). HAS is Galileo's free correction service
(GAL-HAS-SIS-ICD 1.0): orbit and clock corrections and signal biases for GPS and Galileo,
sent on E6-B. It is one stream of messages, not a property of a satellite. Each second
every Galileo satellite connected to an uplink transmits one page, which is one row of a
Reed-Solomon coded message, and the others send a dummy page. The collector recovers each
message from the pages one station received (`docs/CONSTELLATIONS.md §2.1`) and serves the
corrections as broadcast. It does not apply them and makes no statement about their
accuracy.

| Field | Type | Meaning |
|---|---|---|
| `status` | string | the HAS Status of the newest data page: `operational`, `test`, `do_not_use` or `reserved`. `do_not_use` holds for 60 s after its last page, and while it holds no page is assembled and no correction is served |
| `last_page`, `last_page_s` | int | when the newest data page was received, as epoch seconds and as an age. `status` describes that moment: with an age over a few minutes it describes the past |
| `last_message`, `last_message_s` | int | when the newest message was decoded; absent until one has been |
| `relays` | object | the Galileo satellites heard on E6-B in the last five minutes, keyed by name (`"E36"`): `svid`, `last_seen_s`, `data` (true when the satellite sent HAS data in that time, false when every page was a dummy page) and, with data, `last_data_s` and the `status` of its newest data page |
| `mask_id`, `iod_set_id` | int | the Mask ID and IOD Set ID of the newest decoded message; absent until one has been |
| `orbit`, `clock`, `code_bias`, `phase_bias` | object | one per block of corrections being served: `time` (the message's reference time, epoch seconds), `age_s`, `validity_s` (how long the block holds from `time`) and its `mask_id` and `iod_set_id`. A block is absent once `age_s` passes `validity_s` |
| `systems` | array | the newest message's mask, when it has been received: per constellation `gnssid`, `satellites` (how many are corrected), `signals` (the names of the signals with biases, as the ICD's Table 20 names them) and `nav_message` (the index of the navigation message corrected: 0 is I/NAV for Galileo and LNAV for GPS) |
| `satellites` | object | the corrections being served, keyed by satellite name (`"G05"`, `"E36"`) |

Each entry of `satellites` has `gnssid` and `svid` and, from the blocks being served:

| Field | Type | Meaning |
|---|---|---|
| `iod_ref` | int | the issue of data of the broadcast navigation message the orbit and clock corrections apply to: IODnav for Galileo, IODE for GPS |
| `orbit_state` | string | `ok`, or `not_available` when the service sent the correction as not available |
| `radial_m`, `in_track_m`, `cross_track_m` | number | the orbit correction in metres, with `orbit_state` `ok` |
| `clock_state` | string | `ok`, `not_available`, or `do_not_use` when the service tells its users not to use the satellite |
| `clock_m` | number | the clock correction in metres with its multiplier applied, with `clock_state` `ok` |
| `code_bias_m` | object | code biases in metres, keyed by signal name |
| `phase_bias_cycles`, `phase_discontinuity` | object | phase biases in cycles and their discontinuity counters, keyed by signal name |

A correction is served only while it can be related to the others. Orbit and clock
corrections relate only within one Mask ID and one IOD Set ID (ICD §7.6.1), so when a
message of a new set is decoded, the orbit and clock corrections of the old one are
withdrawn, and the biases with them when the mask changed. A satellite can therefore have
a clock correction and no orbit correction for some seconds, or the reverse.

A message that only names its mask, as every clock message does, cannot be read until that
mask has been received, and a mask is trusted for 30 minutes, after which its ID may name
other satellites. A station that hears E6 intermittently therefore serves corrections
intermittently: `last_message_s` and the absence of blocks say so.

Like every feed, `has` is built per audience from the stations that audience may see.

### 1.7 `l1s` — QZSS L1S: augmentation and disaster reports

`l1s` is one object, or `null` until an L1S message has been received (and again a day
after the last one). Each QZSS satellite sends one 250-bit message a second on L1S
(IS-QZSS-L1S-009). Two services share them. The Sub-meter Level Augmentation Service
(SLAS) is differential corrections from monitoring stations in Japan, for receivers near
those stations. Message type 43 carries JMA disaster and crisis reports. Type 44 carries extended
reports (DCX) from Japanese and international providers. The collector serves the broadcasts
received from u-blox receivers and Septentrio QZSRawL1S blocks. It applies no correction, makes no
statement about accuracy, and is not a warning service.

| Field | Type | Meaning |
|---|---|---|
| `last_message`, `last_message_s` | int | when the newest message was received, as epoch seconds and as an age |
| `relays` | object | the QZSS satellites heard on L1S in the last five minutes, keyed by name (`"J02"`): `svid`, `last_seen_s`, `last_type` (the type of its newest message), `test_mode`, and the ages of its newest augmentation message (`slas_s`), disaster report (`dc_report_s`) and DCX message (`dcx_s`), each absent until one has been received. The latest type 44 also supplies `dcx_null` and `dcx_designation` (type and nine-bit satellite mask, highest bit for satellite 1) |
| `slas` | object | the augmentation set of one satellite, or `null` when no satellite has a current PRN mask |
| `reports` | array | the disaster and crisis reports relayed in the last day, the most recently relayed first, at most 64 |
| `dcx` | array | distinct DCX reports relayed in the last day, newest reception first, at most 64 |
| `dcx_source` | string | attribution for the DCX and CAMF definitions |
| `report_terms` | object | the terms the reports are passed on under: `source`, and `disclaimer_of_liability` and `additional_terms_of_use` as arrays of paragraphs |

**Test mode.** A satellite that sends a type 0 message has its L1S in test mode: what it
sent before is discarded, and nothing it sends in the next 60 s is used (ICD §4.1.2.3).
`test_mode` is true for that minute. Its messages are still counted and still show that the
signal was received.

**`slas`.** A receiver takes its augmentation messages from one satellite (ICD §5.5.1), so
the set is one satellite's and is never put together from two: `satellite` names it. With
several candidates it is the one with the newest mask. Each part is served only inside the
validity period of the message that carries it (ICD Table 4.1.1-2): the mask, the issue
numbers and a station's corrections for 60 s, a health message for 30 s, a station's
position for a day.

| Field | Type | Meaning |
|---|---|---|
| `satellite` | string | the QZSS satellite the set was received from |
| `iodp` | int | the issue of the PRN mask (type 48). The other messages name satellites only by their place in the mask, so one is read against it only when it carries the same `iodp` and selects no satellite the mask lacks |
| `iodi` | int | the issue of the issue message (type 49); absent without a current one |
| `mask_age_s` | int | the age of the mask |
| `satellites` | object | the satellites of the mask, keyed by name: `gnssid`, `svid`, and from a current issue message `augmented` (whether the satellite can be augmented now) and, when it can, `iod`, the IODE of the ephemeris its corrections apply to. `unhealthy` is true while a current health message (type 51) flags the satellite, and absent otherwise |
| `stations` | object | the monitoring stations, keyed by code |

Each station has `code` and, for the thirteen codes the ICD assigns, `name`. `lat`, `lon`
and `height_m` are the position the station broadcasts (type 47, in degrees and metres),
absent until that message has been received. From a current correction message (type 50)
it has `healthy`, `age_s`, the message's `iodi`, and, for a healthy station,
`corrections_m`: the pseudorange correction in metres for each augmented satellite, keyed
by name. `excluded` lists the satellites the station sent as not to be used (a correction
of −81.92 m). An unhealthy station's corrections are never served.

**`reports`.** A report is sent again and again, by every satellite relaying it, and is
listed once. Its header identifies the category and the version used to decode its body.

| Field | Type | Meaning |
|---|---|---|
| `classification`, `classification_code` | string, int | `maximum_priority`, `priority`, `regular` or `training_test`; `reserved` for a code the ICD does not assign |
| `category`, `category_code` | string, int | `earthquake_early_warning`, `hypocenter`, `seismic_intensity`, `nankai_trough_earthquake`, `tsunami`, `northwest_pacific_tsunami`, `volcano`, `ash_fall`, `weather`, `flood`, `typhoon` or `marine`; `unused` for a code the ICD does not assign |
| `info_type` | string | `issue`, `correction` or `cancellation`; `reserved` otherwise |
| `issued` | int | the report's own time of issue, epoch seconds. The message gives a month, day, hour and minute in UTC and no year: the year is the one that puts it nearest its reception. Absent when the fields are no date |
| `version` | int | the report's version number |
| `first_seen`, `last_seen`, `last_seen_s` | int | when a station first and last received it |
| `relays` | array | the satellites that relayed it |
| `data` | string | the newest transmission’s 212-bit data field as 27 hex-encoded bytes with four trailing zero bits |
| `body` | object | fields for the report’s category. Absent for an unassigned category or unsupported wire version |

Each of the twelve version 1 categories has its own fields. Coded places, warnings and
intensities carry the numeric `code` and the table’s `name` when available. Each `areas`
entry pairs a `region` with its own warning, intensity, height, or arrival. For example,
a received marine report pairs `{"code":2020,"name":"三陸沖西部"}` (western waters off Sanriku)
with `{"code":21,"name":"海上強風警報"}` (marine gale warning).

Earthquake reports can include `depth_km`, `magnitude`, an epicenter, and intensity
limits. A quantity’s `qualifier` distinguishes a bound, an assumed value, or missing
data. Event and reference times carry the broadcast UTC components, and tsunami arrivals
can carry a status such as `arrived`. Typhoon reports supply a center position, pressure
in hPa and available wind speeds in m/s. Nankai Trough headline pages carry their page
number, total, UTF-8 text when valid, and the unpadded fragment in `bytes_hex`. Page one
also has a top-level `headline` when the feed contains a complete, unambiguous set.
The final six reserved data bits can vary across retransmissions. [JMA report layouts and tables](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-dcr-017.pdf)

**Extended reports (`dcx`).** Each entry has the same `first_seen`, `last_seen`,
`last_seen_s`, `relays` and raw `data` as a JMA report. `message_type` distinguishes
`test`, `alert`, `update` and `all_clear`. Other fields identify the country, provider,
hazard, severity, onset, duration and instruction. `onset_minute` counts from Monday
00:00 UTC in `onset_week`, when the wire code is defined. The main `ellipse` has its
center in degrees, semi-axes in kilometers and azimuth in degrees from east toward north.
`specific_settings` carries the selected CAMF refinement, hazard position offsets,
secondary ellipse parameters or hazard-specific codes. [Common Alert Message Format](https://www.gsc-europa.eu/sites/default/files/sites/all/files/EWSS-CAMF_in_force.pdf)

The `extension` identifies the service and version and preserves all 68 extension bits
in `raw_hex`. Japanese version 1 extensions carry J-Alert prefectures or municipalities,
an L-Alert municipality, or a local-government municipality and optional evacuation
ellipse. Providers outside Japan define their own extension contents. MT44 NULL and
unassigned Japanese providers update relay status without creating reports. The
designation distinguishes `service_type` (set bits designate service outside Japan) from
`transmission_status` (set bits designate satellites transmitting MT44). The designation
and final reserved bits are excluded from report identity. Each report type
has its own 256-entry retention limit. A report’s presence records reception during the
last day. [DCX specification](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-dcx-004.pdf)

**`report_terms`.** The reports are information of the QZSS DC Report service. Its
Additional Terms of Use (IS-QZSS-DCR-017, front matter) allow that information to be
redistributed on two conditions: that the service's Disclaimer of Liability is displayed
to the users it is redistributed to, and that the Additional Terms of Use are. The feed
therefore carries both texts, word for word, with the reports. A client that shows the
reports to its own users shows the two texts with them; the collector page withholds the
reports from a feed that lacks either.

Every age is that of the reception, as the station stamped it: a message a station
delivers late from its spool is as old as when it was received. A message with no
reception time shows that the signal was received and is otherwise not used.

Like every feed, `l1s` is built per audience from the stations that audience may see.

---

## 2. Operational endpoints, enums

### 2.1 Operational API

Same envelope, non-versioned paths carried forward from intsat's serve role (verified
against its `server.go` route table): `/gnss/api/{sky, sky/history, sv/{sv},
constellations, events, events/summary, stations, station/{id}, availability, geolocate}`
and `/gnss/health`. When `navlistener` absorbs the serve role these move here unchanged in
shape; they are read-side conveniences over the same state and DB.

The `l1s` feed (§1.7) serves QZSS disaster and crisis reports. Individual
NavIC text blocks appear under `navic_l5.message.text` on the satellite row.
A separate stream of assembled NavIC text messages remains planned.

**Reported history clamp.** `/gnss/api/events` and `/gnss/api/events/summary` clamp the start
of the requested window to the audience's current policy epoch (§0.1) and say so: `data` carries
`visible_since` (the audience's current visibility boundary), `effective_since` (the window
start actually queried, after the window-size and policy clamps) and `history_limited` (`true`
when the caller's `since` — explicit or defaulted — was pulled forward to the boundary), the
same keys as `/gnss/api/v2/observer-samples`. A window that ends before `visible_since` is
answered without a database query as `total: 0`, `events: []`, `history_limited: true`, so a
historical request against a newer policy is visibly empty rather than confidently empty. The
keys are additive; existing consumers may ignore them.

### 2.2 Enums (frozen)

| Enum | Values |
|---|---|
| `health_code` | **0** unknown · **1** OK · **2** not-ok · **3** do-not-use. Matches the deployed `useHealth.js CODE_BY_NUM` / intsat `model.HealthCode` — retained because the numbering is already right; never reorder. |
| `health_issue_level` | 0 none · 1 warning · 2 error |
| `severity` (events) | 0 info · 1 warning · 2 critical |
| `eph_source` | 0 computed from broadcast navigation data · 1 filled from CelesTrak TLE via SGP4; the almanac feed's `position_source` distinguishes broadcast ephemeris from broadcast almanac |

---

## 3. Events: SSE + query API

Live integrity events (the namesake). SSE stream at **`GET /gnss/events`**; queryable at
`/gnss/api/events`, summarized at `/gnss/api/events/summary`.

Event object (SSE `data:` payload and API rows; the JSON key is `type` — the DB column is
`event_type`):

| Field | Type | Meaning |
|---|---|---|
| `id` | int64 | monotonic within the selected audience; not the internal BIGSERIAL row id |
| `time` | RFC3339 | confirmation time (post-debounce) |
| `sv` | string | `name@sigid` |
| `type` | string | event type (INTEGRITY.md §5 — the authoritative vocabulary) |
| `old_value`,`new_value` | string | pre/post state. A station RF event whose machine had no confirmed state reports `old_value` `unknown` ([INTEGRITY.md §4](INTEGRITY.md#4-the-detector-state-machine)) |
| `severity` | int | §2.2 |
| `message` | string | English fallback headline |
| `params` | object | interpolation values for client-side i18n |
| `raw` | object | raw discriminators (JSONB) |

SSE contract (defined here; intsat's shipped broker already matches it, verified 2026-07-07):
named events `event: gnss` (an integrity event, `id:` set), `event: status` (heartbeat,
default every 60 s), `event: resolved`; reconnect via `Last-Event-ID` replays from that id
(bounded), else the most recent N (default 20). `Content-Type: text/event-stream`,
`X-Accel-Buffering: no`.

A station event's `params` say what stood behind it, so that a client can word the cause
itself. `antenna_fault` carries `cause` while it is raised: `short` or `open` from the
receiver's antenna supervisor, or `signal_loss` when every locked signal went with no
interference signature. A `station_rf_degraded` that includes a Septentrio front end's gain rise
carries `antenna_path: true`. `rtc_backup` carries `backup` (`lost`, `proven` or `unproven`),
and on a clear by proof the `power_down` and `power_up` Unix seconds of the loss that proved it.
The `boot_loop` warning (`suspected` or `ok`) carries `boot_id`, `journal_boot`,
`reset_reason`, `fault_streak` and `uptime_ms`. Both `rtc_backup` and `boot_loop`
exist only in audiences that receive private board reports.

The query, summary, live detector, SSE ring, and `Last-Event-ID` cursor are all scoped to the
server-resolved audience. Each audience has an independent monotone sequence. Operator-only
events therefore create no observable gaps in public ids, and clients partition reconnect
cursors by `(server, principal, audience, authorization revision)`.

Event types and their thresholds/severities are defined once, in `docs/INTEGRITY.md §2/§5` —
this section is the wire shape only.

**Station event evidence.** For `spoofing_suspected`, `station_assurance`, `jamming_detected`,
`station_rf_degraded`, `antenna_fault`, `environment_sensor_health` and
`environmental_change`, `regional_pressure_anomaly` and `barometric_height_consistency`, the
collector captures the station's stored inputs
from ten minutes before to one minute after the confirmation: its `rf_samples` (NAV-SAT, MON-RF,
receiver solutions and Septentrio receiver status) and `observer_samples` (board timing and environment), scoped to the
event's audience. Capture starts about a minute after the event. The collector adds late receipts
on a persistent schedule until the retention horizon recorded in `reconcile_until`.
In `capture_version` 1, `capture_status` is `pending` until the last pass and
`late_or_missing_unverified` thereafter because the collector cannot prove every
receipt arrived. Existing sealed windows remain `legacy_unverified`. The separate
`truncated` flag reports the capacity limit. Sealed bundles never change. Authorized private audiences read it at
**`GET /gnss/api/v2/event-evidence?id=<event id>[&limit=1..500][&offset=n]`**, where `id` is the
event's own `id` in that audience. The response's `evidence` object holds the `event`,
`window_start`, `window_end`, `captured_at`, the `rf_samples` and `board_samples` counts,
`truncated` (more than 20,000 samples of one origin were in the window), `has_more`, and a page
of `samples`. Each sample has its `origin` (`rf` or `board`), `kind`, `received_at`,
`sample_time`, `session`, decimal `sequence`, `hardware_trust`, `local_received_at` and
`wall_clock_stamp` (the clocks the station checks used), the exact stored body as base64
`raw`, and its decoded `data`. An event without evidence, or one before the audience's current
policy epoch, returns 404. Public audiences have no evidence, since the samples carry the
receiver's coordinates.

**Physical-SV grouping.** Subjects are satellite×signal keys, so one physical SV with
two decoded signals (`E14@0` I/NAV and `E14@3` F/NAV, `C24@0` D1 and `C24@8` B-CNAV2) legitimately
emits SV-level event types twice, typically at slightly different instants — per-signal health
really is per-signal, so the duplication is information, not a bug. Consumers that want one alert
per physical satellite coalesce on **`params.sv`** (the physical name, no `@sig` — present on
every SV event) and disambiguate the emitting signal with **`params.sigid`**; no subject-string
parsing needed. Station/SBAS/cross-signal events use their own subject spaces (station id,
`S<prn>`, physical name).

`reference_orbit_divergence` is likewise satellite×signal. Its params add
`reference_orbit_delta_m`, `position_epoch`, `reference_orbit_epoch`, and
`reference_source`, with `position_source: "ephemeris"`.
`reference_almanac_divergence` uses the physical-SV subject because an almanac
describes a satellite rather than a tracked signal; it carries the same reference
fields plus `position_source: "almanac"`, and does not invent `sigid` or `conf`.
Both are absent—not healthy—while the independent reference is delayed, coasted,
missing that SV, or outside its orbit fit window.

**Signals the collector does not decode are served as reception only.** The BeiDou D2
message of the GEO satellites on B1I, B2I and B3I (u-blox sigId 1/3/10) and B2I D1 (sigId 2)
have no decoder here: their pages are carried raw and counted under a `…_deferred` decode
label, and nothing in them becomes health, orbit, clock or detector input. Galileo E5b
I/NAV (sigId 5/6) gives its `E##@5` entry the signal's status subset only
(CONSTELLATIONS.md §2.1); its ephemeris and clock stay deferred. A Septentrio page stays
reception only where CONSTELLATIONS.md §2.2 says so: a GEO's subframe, a B2I subframe, an
I/NAV page built from both bands that is not an alert page, and QZSS L1 C/B.
What such a page still proves is that a station received that signal from that satellite,
once it passes its own check: the I/NAV flags and CRC for E5b, the BCH parity for a BeiDou
subframe, or the verdict a Septentrio receiver attaches to its raw page. It gives
a reception-only row (§1.1) named by the canonical signal (`E##@5`, `C##@2`, a GEO
at `C##@0` or `C##@4`), the station's capability, a coverage witness, and a place in the
station's satellite count. GLONASS L2OF strings are decoded into the satellite's one
`R##@0` entry and also keep an `R##@2` row. That row carries no orbit; once an L2OF
string has carried the health words it serves the satellite's health, which is then its
own decoded broadcast. The rule is the same for both receiver
families, so signal and satellite totals do not depend on which receiver heard them.
The BeiDou B1C and B2a pilot components are still counted under their decode label only.
NavIC L5 uses the same broadcast CRC, tail, time and transmitting PRN checks for UBX and SBF.

---

## 4. Persistence contract

`navlistener` writes TimescaleDB directly and fires `NOTIFY`. The schema is a **superset of
intsat's `migrations/001_init.sql`** (verified 2026-07-07) so intsat's read path keeps
working while it is still the serve front; the additions are ours.

```sql
-- Events (navlistener writes; serve-side LISTENs)
CREATE TABLE gnss_events (
    id         BIGSERIAL,
    time       TIMESTAMPTZ NOT NULL,
    audience   TEXT        NOT NULL,
    audience_seq BIGINT    NOT NULL,
    redaction_class TEXT   NOT NULL,
    sv         TEXT        NOT NULL,
    event_type TEXT        NOT NULL,
    old_value  TEXT, new_value TEXT,
    severity   SMALLINT    NOT NULL DEFAULT 0,
    message    TEXT,
    raw        JSONB,
    dedupe_key TEXT, -- internal retry-idempotency key, never served
    collector_instance_id TEXT -- the collector that confirmed it; NULL on older rows
);
CREATE TABLE gnss_event_audience_cursors (
    audience TEXT PRIMARY KEY,
    last_seq BIGINT NOT NULL
);
SELECT create_hypertable('gnss_events','time', if_not_exists => TRUE);
CREATE INDEX idx_gnss_events_sv_time       ON gnss_events (sv, time DESC);
CREATE INDEX idx_gnss_events_type_time     ON gnss_events (event_type, time DESC);
CREATE INDEX idx_gnss_events_severity_time ON gnss_events (severity, time DESC);
-- the writer's INSERT is an upsert on (time, dedupe_key) — a retry after an
-- ambiguous commit (client saw a timeout, PostgreSQL committed) returns the committed
-- row's audience_seq instead of storing/notifying one real transition twice. NULL on legacy rows.
CREATE UNIQUE INDEX idx_gnss_events_dedupe ON gnss_events (time, dedupe_key);
CREATE INDEX idx_gnss_events_audience_seq ON gnss_events (audience, audience_seq DESC);
-- notify_gnss_event(): public rows only, on gnss_event_v2,
-- json{id=audience_seq,row_id,audience,sv,type,severity}. Migrated LISTENers use
-- gnss_events_public or (audience,audience_seq); the legacy unscoped channel is silent.
CREATE TRIGGER gnss_event_notify AFTER INSERT ON gnss_events
    FOR EACH ROW EXECUTE FUNCTION notify_gnss_event();

-- Endpoint snapshots (feed dumps for replay/backfill)
CREATE TABLE gnss_snapshots (
    time     TIMESTAMPTZ NOT NULL,
    audience TEXT        NOT NULL,
    endpoint TEXT        NOT NULL,   -- 'svs' | 'global' | 'observers' | 'almanac' | 'almanac-records' | 'sbas' | 'has'
    data     JSONB       NOT NULL
);
SELECT create_hypertable('gnss_snapshots','time', if_not_exists => TRUE);
-- compress after 7 days, drop after 90 days (add_compression_policy / add_retention_policy)
```

(intsat's migration also carries a small `daemon_state` key/value table; it stays intsat's.)

Plus the **raw-nav-frame hypertable** — the forensic system of record, following the
`radiolistener` `observations` discipline (raw bytes **+** decoded projection, organized on
the near-monotonic **ingest** clock, event time indexed; see `docs/DESIGN.md`):

```sql
CREATE TABLE nav_frames (
    ts          TIMESTAMPTZ NOT NULL,   -- ingest time (hypertable dimension)
    received_at TIMESTAMPTZ NOT NULL,   -- receiver reception time (indexed)
    source_id   TEXT        NOT NULL,   -- GNF1 sourceID (observer)
    organization_id TEXT NOT NULL,
    enrollment_id TEXT NOT NULL,
    collector_instance_id TEXT NOT NULL,
    collection_ids TEXT[] NOT NULL,
	feed_grants TEXT[] NOT NULL,
	declared_capabilities TEXT[] NOT NULL,
    provenance TEXT NOT NULL,
    credential_tier TEXT NOT NULL,
    credential_fingerprint TEXT NOT NULL,
    attestation_tier TEXT NOT NULL,
    hardware_trust TEXT NOT NULL,            -- verified session evidence: none | open | test | trusted
    operational_authority_id TEXT NOT NULL,  -- exact enrolled operational authority
    manufacturer_authority_id TEXT,          -- enrolled manufacturer; NULL for software
    authority_evidence JSONB NOT NULL,       -- receipt-time issuer/core/commissioning/registry pins and core fingerprint
    commissioning_fingerprint TEXT NOT NULL, -- SHA-256 of the verified record; '' when none
    aggregate_use TEXT NOT NULL,
    station_metadata TEXT NOT NULL,
    event_visibility TEXT NOT NULL,
    raw_export TEXT NOT NULL,
    federation_peers TEXT[] NOT NULL,
    publish_signals TEXT[] NOT NULL,
    policy_revision TEXT NOT NULL,
    gnssid      SMALLINT    NOT NULL,   -- gnssId (0..7, CONSTELLATIONS.md §0)
    svid        SMALLINT    NOT NULL,
    sigid       SMALLINT    NOT NULL,
    msg_type    SMALLINT    NOT NULL,   -- GNF1 nav message type (CONSTELLATIONS.md §6)
    raw         BYTEA       NOT NULL,   -- the broadcast nav frame, untouched (re-decodable)
    decoded     JSONB,                  -- normalized projection (ephemeris/almanac params)
    decoder_ver TEXT
);
SELECT create_hypertable('nav_frames','ts', chunk_time_interval => INTERVAL '1 day');
-- compress_segmentby = 'gnssid', compress_orderby = 'svid, ts DESC'; short raw retention,
-- long-term lives in per-SV continuous aggregates (ephemeris history).

-- Push-path replay-dedup ledger: the writer claims each frame's (session, feeder_seq)
-- in the same transaction that CopyFroms the rows, so reconnect replay cannot
-- duplicate and a failed commit rolls the claim back. The session is the feeder's
-- GNF1 boot identity (DESIGN.md §2): a rebooted feeder's fresh session makes its
-- restarted sequence space structurally collision-free against old claims. The
-- (source_id, session_id) pair is normalised to a BIGINT key so the ledger — one row
-- per sequenced frame — carries two integers per claim instead of two strings.
-- Dial-mode frames carry no sequence and always pass through.
CREATE TABLE nav_frames_sessions (
    session_key BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id   TEXT        NOT NULL,
    session_id  TEXT        NOT NULL,
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, session_id)
);
CREATE TABLE nav_frames_seq_seen (
    session_key BIGINT      NOT NULL,
    feeder_seq  BIGINT      NOT NULL,
    seen_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (session_key, feeder_seq)
);
```

Raw-plus-decoded means a decoder bug fix lets us **re-derive every historical ephemeris**
from `raw` without re-collecting — the same re-decodability guarantee `radiolistener` keeps.

Receiver RF telemetry has its own private `rf_samples` hypertable. Its `kind` is
`reception` (NAV-SAT), `jamming` (MON-RF/MON-HW), `solution` (the receiver's
own position, velocity, clock and status, telemetry `0x03`) or `receiver_status` (a
Septentrio ReceiverStatus block, SBF 4014: each front end's AGC gain with the receiver's
temperature, load, uptime and state). `local_received_at` is
the collector-local receipt instant (`received_at` is the observer's stamp when it sent
one) and `wall_clock_stamp` the independent stamp the receiver's UTC was compared with,
NULL when there was none; with them a replay feeds the station checks exactly the clocks
the live collector used. It stores the
exact versioned receiver body in `raw` (for `receiver_status`, the whole SBF block with
its header and CRC, since this table has no header column), its decoded JSON projection in `data`,
`sample_time`, evidence kind, decoder version, source session/sequence and the
same immutable receipt-time ownership, trust and publication scope as
`nav_frames`. This separation prevents receiver measurements from masquerading
as broadcast navigation words. Original ObserverDetails bodies, including live
and replayed availability and power reports, continue to use private
`observer_samples`.

Push-path `nav_frames`, `observer_samples` and `rf_samples` rows share the same
`nav_frames_seq_seen` claim and database transaction. The collector resolves the
claim before issuing its durable ACK: a reconnect replay either commits its
evidence and sequence together or finds the already committed sequence, rather
than duplicating only one evidence family.

`event_evidence` and `event_evidence_samples` hold the evidence behind station events (§3).
They are retention-less, like the events, so an event's inputs outlive raw retention.
`event_evidence` has one row per captured event, keyed by `(audience, audience_seq)`, with the
station, window, capture time, per-origin counts and the truncation flag; it exists even when
the window held no stored sample. `event_evidence_samples` copies the matching
`rf_samples`/`observer_samples` rows, every receipt and provenance column included, with the
event key and `origin`. It is a hypertable on the event time, compressed after 30 days.

`agc_baselines` is durable point state as well: one row per station with its learned AGC
baselines as JSON (per band: baseline, when it last moved, and the per-minute medians of the
last six hours) and the `power_model_epoch` they were learned under, checkpointed every five
minutes and at orderly shutdown. A Septentrio station's front-end gain baselines are entries
of the same list with `"front_end": true`: `block` is then the receiver's FrontEndID and the
values are in dB. An entry whose band or front end is being held away from its baseline has
`departed_for_ns`, how long it has been watched there, and `departed_below` when it is held
below, so the self-healing hold (DEFENSE-PNT.md §2) continues across a restart; `relearned_at` dates a baseline that was
learned again after such a hold and `relearned_from` is the baseline it replaced, so the
station's 48-hour mark (§1.3) survives one too. A checkpoint is restored when it was saved within the last
day, whatever the age of the baselines in it.

`reception_power_models` is durable point state, not a telemetry history. It
keeps the latest versioned model blob per `source_id`, its update time and the
decimal `model_id`; the text representation preserves the full unsigned 64-bit
identifier. The blob contains the stable site/configuration fingerprint used to
reject a model after an antenna epoch or station configuration change. The
collector checkpoints a changed model every five minutes and during orderly
shutdown; individual five-minute forecasts are not archived.

---

## 5. Serving topology

Read and write paths are **physically separate** (the `radiolistener` rule):

- **Ingest (write):** the GNF1 push endpoint (authenticated feeders → sharded state), a
  different listener/authz/DB pool. See `docs/DESIGN.md §1`.
- **Serve (read):** live feeds and SSE use **in-memory audience views and event
  brokers**. Historical queries use the optional historian; PostgreSQL notifications
  separately support external event consumers. Bind to loopback behind a TLS reverse
  proxy, with access controls for private audiences. Live feeds and SSE also work
  without a database.

Refresh cadence (satellites move slowly; over-polling wastes cache):

| Feed | Cadence |
|---|---|
| `svs`, `global`, `observers`, `sbas`, `has`, `l1s` | 30 s |
| `almanac`, `almanac-records` | 60–120 s |
| `/gnss/events` SSE | push-on-change (server-driven) |

A reverse-proxy cache must honor audience policy: only public feeds are cacheable.
Private responses use `Cache-Control: private, no-store`; SSE must stream without buffering.

The historian-backed endpoints (`/gnss/api/events`, `/gnss/api/events/summary`,
`/gnss/api/events/conditions`, `/gnss/api/v2/observer-samples`, `/gnss/api/v2/event-evidence`)
run under a small concurrency bound inside the collector and answer `503` with `Retry-After: 1`
once it is exhausted; the historian's writer keeps a reserved pool connection, so reads can never
starve the forensic record. The collector's caps are partitioned so one tenant cannot exhaust
them for everyone: the SSE stream ceiling is shared per audience (the credential-free public
audience may hold at most half of it, each private audience at most a quarter), and the
authenticated history/evidence bound is shared per read principal (half of it each); the global
ceilings remain the outer bound. Below the audience and principal the collector never sees the
client address, so **per-client fairness is the reverse proxy's job and is required, not
optional**: the proxy must enforce a per-client concurrent-connection limit (`limit_conn` or
its equivalent) on `/gnss/events` and a per-client request-rate limit (`limit_req` or its
equivalent) on `/gnss/api/` ahead of the collector — generous enough for a dashboard's polling
and its streams, tight enough that one client cannot hold every slot or every stream in its
audience's share. The proxy must also buffer request bodies before forwarding, so a slowly
trickled body never reaches the collector. `go/deploy/README.md` gives the sizing.

---

## 6. Migration

`navlistener` stands up serving **only this contract**. The consumers move to it; nothing
in the product bends toward what they parse today.

1. **Stand up `navlistener` on `collector-host`** serving `/gnss/api/v2/*` on loopback, fronted at a
   staging host. At least one real receiver feeding it via `navfeeder` (the `.91` u-blox,
   plus an F9T/Septentrio).
2. **Differential validation (CI, not production):** run galmon (`third_party/galmon`,
   `integrity` branch) and `navlistener` over the same captured raw frames; the harness maps
   galmon's `svs.json` fields onto §1.1 names and diffs the numbers (ECEF, clock, disco).
   Check the constants (MATH.md §0) and coordinate frames (MATH.md §3.1)
   used by each implementation when interpreting differences.
3. **Migrate intsat:** configure `gnss-history-collect` to use a v2 client
   (one envelope with typed fields),
   and retire its internal detector in favor of consuming our `gnss_events` (INTEGRITY.md).
   Run old and new side by side against separate DBs for a day; our stream must cover every
   event the old path caught, plus QZSS/NavIC events it never could.
4. **Migrate mapintsat:** point `FeedClient` (C# + Swift) at `/gnss/api/v2/{svs,almanac}`,
   apply the §6.1 fixes, delete the ×1000 and the flexible converters (typed fields make
   them dead code).
5. **Absorb serve:** `navlistener` (or its serve process) takes over the `/gnss/api/*`
   routes on `intsat.space`; `gnss-history-collect` retires; intsat's dependency on
   external feed providers ends for these consumers.

Rollback at each step: the previous upstream stays configured until the step after it
succeeds; reverting is a config change.

### 6.1 Consumer conformance (they align to this standard)

| Consumer | Required change |
|---|---|
| **mapintsat** constellation IDs | Implemented in both map clients. NavIC uses ID 7, QZSS uses 5, and IMES (4) has no orbit. KASS uses SBAS (1). |
| **mapintsat** `FeedClient`/models | Fetch v2; almanac is metres (drop `EcefMeters`'s ×1000); fields are single-typed (drop `FlexibleBoolConverter`/`FlexibleIntConverter` usage for this feed). |
| **intsat** collect | Use the v2 feed client; upstream stays one `base_url` config key. |
| **intsat** detect | Retire the galmonmon-port detector; consume `gnss_events` produced by us. Until then, its thresholds were verified equal to INTEGRITY.md §2 (2026-07-07). |
| **intsat** model/constants | QZSS (5) and NavIC (7) now retain their IDs. Remaining detector work includes monitoring (5,0) and (7,0) and handling `qzss_health` and `navic_health`. |
| **intsat** glonass TLE shim | Retire `internal/glonass` (CelesTrak SGP4 synthesis) — v2 carries real GLONASS positions from broadcast ephemeris/almanac. |
| **intsat** frontend / v1.1 | The v1.1 tier is intsat's to sunset; `useHealth.js` numbering already matches §2.2 (no change). |

For event links that only carry an SV name, resolve `J` to 5 and `I` to 7.
Keep the original signal ID when selecting the source record.

### Current station conditions and stream reconciliation

`GET /gnss/api/events/conditions` uses the same audience authorization as event
history. Its v2 envelope contains `schema`, `audience`, `complete: true`, `epoch`
(the current policy visibility boundary), an audience-local `cursor`, and `events`:
one latest committed transition per station/type/gnss/signal condition, including
resolution tombstones. The cursor and transitions come from one database snapshot.
Event history has no retention policy, so a condition need not have changed in the
last 24 hours to appear. The existing current-policy/startup boundary still applies;
this endpoint does not make earlier-process or withdrawn evidence visible again.

**The boundary includes the collector's own restart.** For an audience that has had
no policy transition the boundary is the process start, so a condition confirmed by
an earlier process is absent from the snapshot until a detector re-confirms it (at
least one debounce window, longer for held states). The envelope reports this the way
the sensor-history endpoint does: `visible_since` (the same instant as `epoch`) and
`history_limited: true` whenever a boundary applies. An empty `events` list after a
deploy is therefore "nothing confirmed since `visible_since`", never an all-clear for
the time before it; consumers that present fleet health must show the boundary (or
unknown health) rather than a clean fleet until conditions re-confirm.

The query has a five-second deadline and a 10,000-condition limit. Historian absence,
query failure, or excess conditions returns 503, never an incomplete success. Clients
must show unknown/reconnecting condition health until a complete snapshot succeeds.
A snapshot replaces transitions through its cursor; later live transitions survive
using audience-local IDs, and resolutions retain ordering tombstones. Changing
policy epochs clears the previous state and requires a fresh reconciliation.

SSE sends `status: replay_gap` before replay when the supplied cursor is absent from
the surviving ring, including after collector restart/reset or without a cursor.
It also signals a nonconsecutive sequence after a known cursor, during replay
or before the next live event. Duplicate and late IDs cannot rewind the stream.
Clients must reconcile current conditions on every gap.
Integrity Station reconciles on launch, polling, reconnect, and replay-gap status;
a recent history page supplies the history display only, never proof of complete
current state. A known-offline station can still display offline during reconciliation.

Integrity Station bounds HTTP JSON responses at 32 MiB and error bodies at 64 KiB,
counting received bytes incrementally even when Content-Length is absent. It
bounds SSE lines at 64 KiB, whole frames at 256 KiB, pending delivery at 64 events,
and condition/tombstone state at 10,000 entries. Exceeding a bound cancels the
request with an explicit error. A stalled cursor write cannot hide an overflow:
the producer immediately marks conditions unknown, then reconnect/reconciliation
recovers the authoritative state. The pending queue may drain its bounded prefix,
but cannot establish completeness itself. Auth denials remain denials even when
their error body exceeds its limit. These limits cover application-retained input;
platform networking buffers and decoded-object overhead are additional
transport/runtime costs, not measurements of total process RSS.

Station selection treats each API `observers[].id` as an opaque, nonempty JSON
string. Integrity Station preserves case, separators, Unicode, and whitespace,
with no certificate-name length/alphabet restriction on an already served ID.
Selection does not enroll a receiver. An empty ID produces a visible validation
error; selecting an existing ID is idempotent.

For new registrations, mTLS observer names retain the collector's 253-byte ASCII
letters/digits/dot/hyphen contract. Config-derived enrollment IDs use `config:`
plus the observer ID and the administrative 253-byte alphabet limit, leaving
246 bytes for a default-enrollment observer; choose that bound/alphabet for new
portable config registrations. Token/local registrations with an explicit valid
enrollment can admit other nonempty observer IDs under existing server policy.
The client does not rename them or apply certificate rules retrospectively;
request/response resource limits still apply.

Integrity Station notification delivery covers accepted live station
transitions after condition reconciliation while the application is active.
Initial snapshots, history pages and reconnect replay establish a baseline without
alerts. Raises, recoveries and severity changes use server-classified conditions;
raw RF measurements do not generate alarms. Offline and RF preferences select
those event categories, and the RF preference also covers `station_assurance`
transitions; the critical preference additionally selects severity-2
raises and recoveries, including critical offline/RF events. Overlapping categories
produce one notice. Only selected stations in the active read session are eligible.

System authorization is required and requested only through the explicit Allow
notifications control. Logout, audience changes and loss of foreground activity
invalidate pending work and remove the retired generation's pending/delivered
notices; the foreground presentation delegate also rejects retired identifiers.
Permission and delivery failures are visible in Settings. At most 64 notice jobs
may be pending; overflow is reported rather than growing an unbounded queue.
There is no background monitoring guarantee: suspended/terminated applications
cannot observe new transitions or notify, and reopening reconciles before resuming
live alerts. Notification tests use a mock center and send no real alerts.

SBF forensic captures, from a dial connector or an `sbf` push session (SBF record
format 1, [DESIGN.md §2](DESIGN.md#2-the-gnf1-wire-feeder--collector)), preserve the
unchanged block body in `nav_frames.raw` and its original eight-byte header in the
additive nullable `sbf_header` column
(sync, CRC, block/revision bits and length). `msg_type` remains the low-13-bit
block number. `StoredNavFrame.SBFHeader` and `ingest.RestoreSBF` retain this
metadata; `SBFRevision` explicitly reports whether it is known, and `SBFWire`
validates metadata/CRC before returning the exact recorded wire block.
A pushed block's row also carries its session and sequence like every push receipt.
Legacy rows remain readable with NULL header and unknown revision; reconstructing
an original header/CRC for them is unsupported. Apply the additive writer schema
before using the new reader (the read-only constructor never migrates). No raw
rows are rewritten/dropped. One block is decoded as well as stored: ReceiverStatus (4014)
is receiver telemetry, so a collector that decodes it stores it in `rf_samples` as kind
`receiver_status`, whole, instead of in `nav_frames`, and feeds its front-end gains to the
station RF state (DEFENSE-PNT.md §2). Rows a previous build stored in `nav_frames` under
`msg_type` 4014 stay where they are. Navigation pages stay in `nav_frames` and are also
decoded into live state (CONSTELLATIONS.md §2.2). Every other SBF block remains capture-only.

Raw replay ordering is now explicit. `received_at` still selects the half-open
`[Since, Until)` window, but new rows replay by `receipt_order`, a persistent
PostgreSQL sequence allocated at first successful storage admission. One
collector writer preserves its batch/queue order even when receiver timestamps
tie or move backwards. Across concurrent writers this is database allocation
order, not a claim of synchronized physical reception. Failed transactions may
leave sequence gaps. Reconnect duplicates retain the original row/order through
the existing atomic dedup claim plus COPY transaction; restarting the process
does not restart the sequence. Feeder `source_session` and nullable `source_seq`
are also retained; the latter preserves the uint64 wire bits in a signed BIGINT
just like the dedup ledger, and the Go reader restores uint64 plus a known flag.

The additive migration leaves existing `receipt_order`, session and sequence
NULL, then sets the sequence default for future inserts. It does not fabricate
old arrival IDs or rewrite compressed history. Legacy rows precede new rows in
a mixed query and sort by reception time, ingest time, then the complete
immutable forensic tuple under C collation (excluding mutable decoded projection
and decoder version). Exact duplicate legacy tuples are interchangeable; their
original relative arrival order cannot be recovered. This deterministic fallback
is not an assertion of original arrival. Streaming callbacks, source/constellation
filters, half-open windows and loud row-limit errors are unchanged. The read-only
replay tool never applies this migration; writer database roles need USAGE on
`nav_frames_receipt_order_seq` in addition to their existing table permissions.

Event summaries count every matching row in `total_events`, `by_type`, and its
severity bucket. `by_constellation` is a subset: only known satellite-scoped
event types with a completely valid canonical subject qualify. Signal events
use `G01@0`-style names (including three-digit SBAS PRNs); Galileo cross-signal
events use bare `E14`, reference-almanac events use a physical name such as
`C51`, and SBAS events use `S120` (signal-qualified historical forms are also
accepted). Station event families stay excluded even when an
opaque station ID is exactly `G01`, `S120` or `G01@0`. Unknown event types and
malformed subjects remain in totals/type/severity without guessed constellation
attribution. Thus constellation totals can legitimately sum to less than the
overall total. Audience filters and inclusive event-summary time bounds remain
unchanged; this differs from the raw replay API's half-open window.
