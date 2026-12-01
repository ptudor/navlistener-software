# navlistener — the GNSS math, laid out for the developer

**Status: implementation reference with planned extensions.** The reusable
[`gnss` module](../gnss/README.md) implements the propagation, clock, geometry,
accuracy, and ionosphere calculations identified below. NeQuick-G and BDGIM delay
evaluation and the TLE/SGP4 cross-check remain planned.

This reference explains the calculations for developers without a GNSS background.
**The ICD is the authority; this page is the map through it.** Equations cite their
sources; independent implementation comparisons are a validation method (§12).

Conventions: angles in **radians** unless noted; positions in **metres**, ECEF (Earth-Centered
Earth-Fixed) unless noted; time in **seconds** unless noted. Semi-circles (the unit many ICDs
use for broadcast angles) are converted on decode: `radians = semicircles × π`, using the
**ICD-defined** `π = 3.1415926535898`, not the language's `math.Pi`, so results match the ICD
bit-for-bit.

---

## 0. Physical constants (per constellation — do not average them)

`c = 299792458` m/s (exact), shared by all.

| Constellation | Datum | `μ` (GM, m³/s²) | `ωe` (rad/s) | Relativity `F = −2√μ/c²` (s/√m) | ICD |
|---|---|---|---|---|---|
| **GPS** | WGS-84 | `3.986005e14` | `7.2921151467e-5` | `−4.442807633e-10` | IS-GPS-200N, §20.3.3.4.3 |
| **QZSS** | (GPS-compat) | `3.986005e14` | `7.2921151467e-5` | `−4.442807633e-10` | QZSS-PNT-006, §5.3.3–§5.3.4, Table 5.6.2-2 |
| **NavIC** | WGS-84 | `3.986005e14` | `7.2921151467e-5` | `−4.442807633e-10` | NAVIC-SPS-L5S v1.1, App. A (F) + App. B (μ, ωe) |
| **Galileo** | GTRF | `3.986004418e14` | `7.2921151467e-5` | `−4.442807309e-10` | GAL-OS-SIS-ICD-2.2, Table 68 |
| **BeiDou** | CGCS2000 | `3.986004418e14` | `7.2921150e-5` | `−4.442807309e-10` | BDS-SIS-B1I-3.0, §5.2.4 |
| **GLONASS** | PZ-90.11 | `3.986004418e14` | `7.2921150e-5` | (Cartesian model; no F term) | GLO-ICD-5.1, App. |

GLONASS also needs `aₑ = 6378136 m` (PZ-90 equatorial radius) and `J₂ = 1.0826257e-3` (second
zonal harmonic; the ICD writes `C₂₀ = −J₂`).

Galileo's **GTRF** row names the broadcast *frame* (GAL-OS-SIS-ICD-2.2 Table 68: "GTRF
coordinates of the SV antenna phase centre"), not a conversion ellipsoid — the ICD defines no
ellipsoid for GTRF (Table 68 supplies only μ, ωe, c, and π). `gnss/physconst` therefore carries
the WGS-84 ellipsoid as Galileo's `Datum` for ECEF↔geodetic conversion.

> **Per-constellation constants.** GPS specifies `μ = 3.986005e14`; the
> Galileo and BeiDou ICDs specify `3.986004418e14`. The choice also changes the
> relativity constant `F`. Use each constellation's specified values and account
> for constant differences when comparing independent implementations (§12).

---

## 1. Time systems, week/TOW, and ephemeris age

Each constellation runs its own time scale, all steered near UTC but differing in epoch, leap
handling, and week rollover:

| System | Epoch | Week length | Leap seconds? | Rollover |
|---|---|---|---|---|
| GPS (GPST) | 1980-01-06 | 1024 (mod) | no (offset from UTC grows) | LNAV WN is 10-bit (1024-wk ambiguity, disambiguate by date); CNAV/CNAV-2 send a 13-bit WN |
| Galileo (GST) | 1999-08-22 | 4096 (mod) | no | 4096 wk |
| BeiDou (BDT) | 2006-01-01 | 8192 (mod) | no | 8192 wk (BDT = GPST − 14 s at epoch) |
| QZSS (QZSST) | = GPST | = GPST | no | shares GPST |
| NavIC (IRNWT) | 1999-08-22 | 1024 (mod) | no | 1024 wk |
| GLONASS | UTC(SU)+3h | *no week/TOW* | **yes (steps with UTC)** | 4-year `N4` + day `NT` |

`navlistener` keeps an internal monotonic **`GNSSTime`** (system + week + tow-seconds, or for
GLONASS `N4/NT/tod`) and converts to Unix/UTC for storage using the broadcast leap-second count
(`ΔtLS`) and the inter-system offsets in §8. Week-number rollover is disambiguated against the
ingest wall-clock (we always know roughly what year it is), never trusted blindly.

### 1.1 Ephemeris age — `ephAge(tow, toe)` — the most-used helper

The time elapsed since the ephemeris reference epoch `toe`:

```
tk = tow − toe
if tk >  half_week:  tk −= week_seconds     // straddled the week boundary forward
if tk < −half_week:  tk += week_seconds     // ...backward
```

with `week_seconds = 604800`, `half_week = 302400`. **This half-week correction is mandatory**
and appears in *every* propagation and clock call (`tk` for Kepler, `Δt` for the clock
polynomial, and the "age" reported to the integrity layer and the feeds as `eph_age_m` =
`tk/60`). For GLONASS,
where there is no TOW, "age" is `(t − tb)` in seconds of the day with the same wrap around the
86400 s day boundary.

`eph-age` also drives **staleness**: an ephemeris older than the per-constellation fit interval
(GPS ~4 h nominal, alert at 140 min; Galileo alert at 105 min — see `docs/INTEGRITY.md`) is
flagged. Discontinuity metrics (§9) are only trusted when `ephAge < 4 h`.

---

## 2. Keplerian ECEF propagation (GPS, Galileo, BeiDou MEO/IGSO, QZSS, NavIC)

These five share one algorithm (the "GPS-like" ephemeris). Implement it **once** as a generic
`kepler.Propagate(e Ephemeris, t GNSSTime) (Point, error)` over an interface that exposes the
broadcast elements; the only per-constellation inputs are the constants from §0 and the element
scalings from the frame decoder. Source: **IS-GPS-200 §20.3.3.4.3.1, Table 20-IV** (and the
identical algorithm in each other ICD).

**Broadcast elements** (after decode + scaling): `√A, e, M₀, Δn, i₀, IDOT, Ω₀, Ω̇, ω, Cuc, Cus,
Crc, Crs, Cic, Cis, toe`. The CNAV families (L2C/L5, B-CNAV2) add the rate terms `Ȧ` and `Δṅ`
and broadcast `ΔA` against a per-constellation `A_ref` instead of `√A` (IS-GPS-705J /
BDS-SIS-B2a-1.0 Table 7-9; the frame decoder reconstructs A₀). (BeiDou GEO adds a step — §2.1.)

```
A₀  = (√A)²                                   // semi-major axis at toe
n0  = √(μ / A₀³)                              // computed mean motion (μ per §0) — always from A₀
tk  = ephAge(t.tow, toe)                       // §1.1, half-week corrected
A   = A₀ + Ȧ·tk                                // CNAV-family rate terms; Ȧ = Δṅ = 0 for
n   = n0 + Δn + ½·Δṅ·tk                        //   LNAV/D1/I-NAV, collapsing to the classic
M   = M₀ + n·tk                                //   A = A₀, n = n0 + Δn

// Kepler's equation  M = E − e·sin E   — solve for eccentric anomaly E:
E = M
repeat (≤ 15 iters, until |ΔE| < 1e-12):
    ΔE = (M − E + e·sin E) / (1 − e·cos E)     // Newton–Raphson (faster than fixed-point)
    E += ΔE

// true anomaly ν, argument of latitude Φ:
ν   = atan2(√(1−e²)·sin E,  cos E − e)
Φ   = ν + ω

// second-harmonic perturbation corrections:
δu  = Cus·sin 2Φ + Cuc·cos 2Φ                  // argument of latitude
δr  = Crs·sin 2Φ + Crc·cos 2Φ                  // radius
δi  = Cis·sin 2Φ + Cic·cos 2Φ                  // inclination

u   = Φ + δu
r   = A·(1 − e·cos E) + δr
i   = i₀ + δi + IDOT·tk

// position in the orbital plane:
x′  = r·cos u
y′  = r·sin u

// corrected longitude of ascending node (Earth rotation folded in):
Ω   = Ω₀ + (Ω̇ − ωe)·tk − ωe·toe               // ωe per §0  (BeiDou GEO differs — §2.1)

// ECEF:
X = x′·cos Ω − y′·cos i·sin Ω
Y = x′·sin Ω + y′·cos i·cos Ω
Z = y′·sin i
```

The relativistic clock term `Δtr` uses `E` from this solve (§4) — compute `E` once, reuse it.

### 2.1 BeiDou GEO satellites (the one Kepler exception)

BeiDou GEO SVs (C01–C05, C59–C63; PRN ≤ 5 or the ICD's GEO set) use a **different final
rotation**. Compute up to `(x′, y′, i)` as above but with BeiDou's `Ω`:

```
Ω_GEO = Ω₀ + Ω̇·tk − ωe·toe                    // note: NOT (Ω̇ − ωe)·tk
X_GK  = x′·cos Ω_GEO − y′·cos i·sin Ω_GEO
Y_GK  = x′·sin Ω_GEO + y′·cos i·cos Ω_GEO
Z_GK  = y′·sin i
```

then rotate by `−5°` about X and then by `ωe·tk` about Z into CGCS2000 ECEF (BDS-SIS-ICD-B1I
§5.2.4.12: `[X,Y,Z]ᵀ = Rz(ωe·tk)·Rx(−5°)·[X_GK,Y_GK,Z_GK]ᵀ` — Rx applied first, Rz last).
MEO/IGSO BeiDou SVs use the plain §2 algorithm.
Detect GEO by SV id, not by inclination. Getting this wrong swings the GEO belt off by ωe·tk —
about 15° per hour of ephemeris age, thousands of km at GEO radius — an error a differential
test against galmon catches immediately.

**Provenance and scope of the −5° rotation :** the GEO branch above is sourced from
**B1I** (BDS-SIS-ICD-B1I §5.2.4.12, whose user algorithm covers the D1/D2 message family).
The **B2a ICD defines no GEO branch at all** — its Table 7-9 user algorithm ends at "coordinate
of the MEO/IGSO satellite antenna phase center in BDCS", and no Rz·Rx(−5°) form appears anywhere
in that document. Today this is moot: BDS-3 GEOs do not broadcast B2a, so no GEO ephemeris can
arrive via B-CNAV2. But two latent edges are on record: (a) if a GEO (or test transmission)
ever appears on B2a, `kepler` would apply the B1I rotation to it on the strength of the PRN
list alone — behavior the B2a ICD neither prescribes nor forbids; resolving it needs a newer
BDS ICD revision (the B2b/B1C ICDs define GEO handling) or CSNO clarification before code
changes. (b) The C01–C05/C59–C63 list is an **operational fact, not an ICD constant** — a
future GEO at a PRN outside it would get MEO math (a ~km constant error firing false critical
orbit-disco) once a D2 decoder lands. The broadcast **SatType** (B2a Table 7-8: 01 GEO /
10 IGSO / 11 MEO) is the authoritative per-ephemeris orbit type; carrying it into
`kepler.Ephemeris` — overriding the PRN list when present, alerting on disagreement — is the
planned fix, scheduled with the first second orbit-message source (D2 / B-CNAV1 / B-CNAV3,
build-out), where it stops being dead plumbing.

### 2.2 Velocity and Doppler (needed for the delta-Hz integrity check, §9)

Analytic velocity is available (IS-GPS-200 has the derivative form), but a **central finite
difference** at `t ± 0.5 s` is simpler and accurate to mm/s:

```
v = (Propagate(e, t+0.5) − Propagate(e, t−0.5)) / 1.0     // ECEF m/s
```

For a receiver at ECEF `R`, the **line-of-sight unit vector** `û = (X_sv − R)/|X_sv − R|`, the
range-rate `ρ̇ = (v_sv − v_recv)·û` (receiver static ⇒ `v_recv = 0`), and the **predicted
Doppler** on carrier frequency `f`:

```
f_D_predicted = −f · ρ̇ / c
```

Compare against the receiver's *observed* Doppler (UBX-RXM-RAWX / SBF MeasEpoch) to get
`delta_hz` — a broadcast-vs-observed integrity signal (§9, `docs/INTEGRITY.md`). We evaluate
the SV state at the receive epoch, consciously ignoring the ~70 ms signal transit time and
Sagnac effect: with line-of-sight acceleration ≤ ~0.05 m/s² that contributes < ~0.02 Hz at
L1, far below the receiver-clock-drift noise floor `delta_hz_corr` exists to remove. Carrier `f` per
signal: GPS/Gal/QZSS/NavIC L1≈1575.42 MHz, L5/E5a≈1176.45, L2≈1227.60, E5b≈1207.14, E6≈1278.75,
B1I≈1561.098, B2a≈1176.45, B3I≈1268.52; GLONASS FDMA L1 = 1602 + k·0.5625 MHz (channel `k`).

---

## 3. GLONASS ECEF propagation (PZ-90, numerical)

GLONASS broadcasts **not** Keplerian elements but a **Cartesian state** in PZ-90.11 at reference
time `tb`: position `(x,y,z)` km, velocity `(ẋ,ẏ,ż)` km/s, and luni-solar acceleration
`(ẍ,ÿ,z̈)` km/s². Propagation is **numerical integration** of the equations of motion with the
J₂ oblateness term. Source: **GLONASS ICD Ed. 5.1, Appendix (algorithms J.1/J.2)**.

Integrate from `tb` to the target time (step `h = ±30…60 s`, Runge–Kutta 4th order) the state
`s = (x, y, z, ẋ, ẏ, ż)` with the derivative:

```
r   = √(x² + y² + z²)             // work in km: μ = 398600.4418 km³/s²
ρ   = aₑ / r                      // aₑ = 6378.136 km

ax = −μ·x/r³ · (1 + 1.5·J₂·ρ²·(1 − 5z²/r²)) + ωe²·x + 2·ωe·ẏ + jx
ay = −μ·y/r³ · (1 + 1.5·J₂·ρ²·(1 − 5z²/r²)) + ωe²·y − 2·ωe·ẋ + jy
az = −μ·z/r³ · (1 + 1.5·J₂·ρ²·(3 − 5z²/r²))                     + jz
```

where `(jx, jy, jz)` are the broadcast luni-solar accelerations (constant over the short
integration span), and the `ωe²` and `2ωe` terms are the centrifugal + Coriolis terms **because
we integrate directly in the PZ-90 rotating (ECEF) frame** — no inertial↔rotating transform is
needed or wanted. RK4 the state to the target epoch; the resulting `(x,y,z)·1000` is metres ECEF.

**Guards:** refuse to integrate a zero or timeless state (`|r|≈0` or `tb`
unknown ⇒ return an error); require parsed time-of-day (`todKnown`) before trusting
`tb`; initialize every decoded field.

### 3.1 GLONASS almanac propagation (coordinate frames)

The almanac gives long-life orbital *elements* (not a state vector): `λ` (longitude of ascending
node), `i`, `ω`, `ε` (eccentricity), `ΔT` (draconic period correction), `tλ` (time of ascending
node). The analytic propagator (GLONASS ICD Appendix 3.2.2 / A.3.2.2) produces PZ-90 ECEF.

> **Frame validation.** Inertial coordinates mislabeled as PZ-90 ECEF produce
> a longitude error that varies with Earth rotation. A single same-day sample
> can mistake this for a constant bias. Express the node longitude directly in
> the rotating Greenwich frame: `Ω = λ − ωe·(t − tλ)`, rather than `λ + GMST`.
> Validate almanac positions at multiple times of day and check that the
> sub-satellite longitude follows the expected ground trace.

GLONASS is served **first-class, like every other constellation**: the numerical §3
propagator (from broadcast ephemeris strings) fills the svs feed's ECEF and drives
az-el/integrity, while this analytic almanac propagator fills the all-SV almanac feed
(metres, `docs/OUTPUT.md §1.4`) — including GLONASS SVs currently out of ephemeris view.

---

## 4. Satellite clock correction

The broadcast clock polynomial maps SV time to system time. Source: IS-GPS-200 §20.3.3.3.3.1.

```
Δtsv = af0 + af1·Δt + af2·Δt²  +  Δtr  −  TGD_signal
Δt   = ephAge(tow, toc)                       // half-week corrected against clock ref toc
Δtr  = F · e · √A · sin E                      // relativistic; F per §0, E from §2 solve
```

- `af0, af1, af2` — broadcast, already scaled to seconds / s·s⁻¹ / s·s⁻² by the frame decoder.
- **Relativistic correction `Δtr`** — periodic term from orbital eccentricity; reuse `E` from the
  §2 Kepler solve. Use `F·e·√A·sin E` with the per-constellation `F` (§0). Report as `time-disco` input
  in ns.
- **Group delay `TGD`/`BGD`** — per-signal hardware bias, so the clock correction depends on
  which signal the user tracks:
  - GPS single-freq L1 or L2: subtract `TGD` (L1) or `γ·TGD` with `γ=(f_L1/f_L2)²` (L2).
  - Galileo dual `BGD(E1,E5a)` and `BGD(E1,E5b)` — apply per the tracked pair (OS-SIS-ICD §5.1.5).
  - BeiDou `TGD1`/`TGD2` for B1I/B2I; B-CNAV uses `T_GDB1Cp`, `ISC` terms.
  - NavIC broadcasts `TGD`; QZSS mirrors GPS.
  A dual-frequency ionosphere-free user cancels `TGD`; we record the broadcast `TGD` values and
  apply the correct one per `sigId`.

**`getAtomicOffset` and `getUTCOffset`** (feeds' `delta-gps`, `delta-utc`): the SV-to-system
offset above, and the system-to-UTC offset `a0 + a1·Δt + ΔtLS` (+ scheduled leap `ΔtLSF, WNLSF,
DN`) from the broadcast UTC parameters (IS-GPS-200 §20.3.3.5.2.4).

---

## 5. Geometry: ECEF ↔ geodetic, azimuth, elevation

### 5.1 ECEF → geodetic (lat, lon, height) — Bowring/closed-form

Per datum ellipsoid `(a, f)`: WGS-84 `a=6378137, 1/f=298.257223563`; PZ-90.11 `a=6378136,
1/f=298.25784`; CGCS2000 `a=6378137, 1/f=298.257222101`. The differences are small — a metre of
semi-major axis at worst, about a metre of geodetic height if the wrong one is used — and we
carry the right ellipsoid per constellation for correctness.

```
e²  = 2f − f²
lon = atan2(Y, X)
p   = √(X² + Y²)
// iterate (or Bowring closed form) for lat, h:
lat = atan2(Z, p·(1 − e²))          // seed
repeat until Δlat < 1e-12:
    N   = a / √(1 − e²·sin²lat)
    h   = p/cos lat − N
    lat = atan2(Z, p·(1 − e²·N/(N+h)))
```

### 5.2 Topocentric azimuth / elevation (for `perrecv` az/el and delta-Hz)

Given SV ECEF `S` and receiver geodetic `(φ, λ, h)` with ECEF `R`, the ENU rotation:

```
d = S − R                                     // ECEF vector receiver→SV
e_hat = [−sin λ,           cos λ,          0      ]
n_hat = [−sin φ·cos λ,  −sin φ·sin λ,   cos φ ]
u_hat = [ cos φ·cos λ,   cos φ·sin λ,   sin φ ]
E = d·e_hat ;  N = d·n_hat ;  U = d·u_hat
azimuth   = atan2(E, N)            // 0=N, clockwise; wrap to [0,2π)
elevation = asin(U / |d|)          // or atan2(U, √(E²+N²))
```

Elevation gates most integrity checks (low-elevation SVs have unreliable Doppler/pseudorange);
a receiver's vote only counts above a configured elevation mask (e.g. `elev > 10°`) — this is
separate from the *freshness* gate (the 60 s fresh-receiver window in `docs/INTEGRITY.md §2`).

---

## 6. Signal-in-space accuracy: URA / SISA / F_T

Each constellation broadcasts a coarse accuracy index; we decode to metres and expose
`sisa_valid` / `sisa_m` (feeds) and use it for integrity (`docs/INTEGRITY.md`, SISA-change
alert at 3 m):

- **GPS/QZSS/NavIC URA index `N` (0–15)** → metres by the IS-GPS-200 Table 20-XII step function:
  `N≤6 ⇒ 2^(1+N/2)` (rounded per table), `N≥7 ⇒ 2^(N−2)`; `N=15` = "no accuracy / do not use".
- **Galileo SISA (0–255)** → metres in four linear bands (OS-SIS-ICD §5.1.12): `0–49: 0–0.49 m`
  (1 cm step), `50–74: 0.5–0.98 m` (2 cm), `75–99: 1–1.96 m` (4 cm), `100–125: 2–6 m` (16 cm),
  `126–254` spare, `255` = **"NO SISA AVAILABLE"**. Spare values have no metres mapping but are
  explicitly *not NAPA* for Galileo SIS status. During Extended Operations Mode, 125 is a fixed
  mode marker rather than a ranging-accuracy value, so the feed retains `acc_index=125` with
  `sisa_valid=false` instead of serving a misleading 6 m.
- **GLONASS F_T (0–15)** → metres by the ICD F_T table (GLO-ICD-5.1 Table 4.4) — **mapping
  implemented (`accuracy.GlonassFT`) but deliberately unserved** (regression fix, pending calibration:
  serve as `sisa_m` vs declare P6+ scope; the string-4 F_T field, bits 30–33, is not yet
  decoded — see `gnss/frame/glonass_string.go`'s deferral ledger). `NONE`/absent ⇒
  `sisa_valid=false` once served.
- **BeiDou** — B1I URAI table (like GPS). B-CNAV2 broadcasts four SIS accuracy indices
  (SISAIoe/SISAIocb/SISAIoc1/SISAIoc2); **their index→metres mapping is deliberately
  deferred** : the B2a ICD's §7.16 tables have not been implemented, so `C##@8`
  entries serve the raw packed composite in `acc_index` (bit layout in OUTPUT.md §1.1)
  with `sisa_valid=false` and never a metres value.

`sisa_valid` captures the "no accuracy available" sentinels and `sisa_m` carries the metres —
clients never parse English accuracy strings (`docs/OUTPUT.md §1.1`).

---

## 7. Ionospheric delay models

Broadcast ionosphere models support calculating signal delay for clients and
modeling a single-frequency user's expected pseudorange. Delay is per signal frequency `f`:
`delay(f) = delay(f_ref)·(f_ref/f)²` for the frequency-scaled models, where `f_ref` is the
frequency the broadcast coefficients are referred to — **L1 for GPS/QZSS, L5 for NavIC**
(NAVIC-SPS-L5S App. H: "Tiono is referred to the L5 frequency").

### 7.1 Klobuchar (GPS L1, QZSS, and NavIC) — full algorithm

`gnss/iono.Klobuchar` implements the evaluator; callers must supply coefficients.
The GPS/QZSS frame decoders do not yet decode LNAV subframe 4 page 18 or CNAV
MT30 ionosphere coefficients, nor UTC parameters from that LNAV page or CNAV MT33.
The collector does not currently call this evaluator. BeiDou D1 coefficients are
decoded, but belong to the different model described below and cannot supply GPS
Klobuchar.

8 coefficients `α0..α3, β0..β3` (broadcast). Inputs: user geodetic `(φu, λu)` and SV
elevation `E` in semicircles; SV azimuth `A` **in radians** — IS-GPS-200 lists `A` among the
semicircle inputs, but every `cos A`/`sin A` in the algorithm below is evaluated with `A` in
radians (the universal reading, and what `iono.go` does; regression fix). NavIC's ICD states that
reading outright where IS-GPS-200 is silent — NAVIC-SPS-L5S App. H: "All the parameters used
in trigonometric functions are converted to radians before applying the specific operation."
Only `E` and the latitudes/longitudes are semicircles. Source: IS-GPS-200 §20.3.3.5.2.5.

```
ψ    = 0.0137/(E + 0.11) − 0.022                     // earth-centred angle (semicircles)
φi   = clamp(φu + ψ·cos A, ±0.416)                    // IPP geomag lat
λi   = λu + ψ·sin A / cos(φi·π)
φm   = φi + 0.064·cos((λi − 1.617)·π)                 // geomagnetic lat
t    = 43200·λi + GPS_tow ;  t = mod(t, 86400)        // local time at IPP
AMP  = Σ αn·φmⁿ  (n=0..3) ; if AMP<0: AMP=0
PER  = Σ βn·φmⁿ  (n=0..3) ; if PER<72000: PER=72000
x    = 2π·(t − 50400)/PER
F    = 1 + 16·(0.53 − E)³                             // obliquity
Tiono = F·(5e-9 + AMP·(1 − x²/2 + x⁴/24))   if |x|<1.57
        F·5e-9                                if |x|≥1.57      // seconds of L1 delay
```

**NavIC — verified to prescribe the identical form** (full side-by-side against the primary
PDFs, 2026-08-02). NAVIC-SPS-L5S v1.1 **Appendix H** is this exact algorithm, term for term:
the same `ψ = 0.0137/(El+0.11) − 0.022` → `φi` (±0.416 clamp) → `λi` → `φm` (0.064/1.617
geomagnetic terms, 350 km assumed mean ionospheric height) pierce-point chain, the same
AMP/PER cubics with the 0 and 72000 floors, the same `x = 2π(t−50400)/PER`, the same
obliquity `1 + 16(0.53 − El)³`, and the same `|x| < 1.57` day branch over the `5·10⁻⁹ s`
night floor. Two presentation notes from the comparison: App. H prints the cosine series as
`1 − x²/2! + x⁴/4!` — the same numbers Figure 20-4 writes as `x²/2`, `x⁴/24` — and **both**
PDFs carry the absolute-value bars on `|x|` (pdftotext silently drops them; verified on the
rendered pages, so don't re-litigate from a text extraction). The coefficient encoding is
identical too: α/β are 8-bit two's-complement with scale factors `2⁻³⁰ 2⁻²⁷ 2⁻²⁴ 2⁻²⁴` /
`2¹¹ 2¹⁴ 2¹⁶ 2¹⁶` and the same units — NAVIC-SPS-L5S Table 17 (MT11) ≡ IS-GPS-200N
Table 20-X. Two application differences, neither a change of algorithm form:

- **The reference frequency is L5, not L1.** App. H: "Tiono is referred to the L5 frequency";
  an S-band user multiplies by `(f_L5/f_S)²`. NavIC coefficients therefore yield L5 delay
  directly — scale NavIC results with `f_ref = L5`, never `(f_L1/f)²`. (Distinct from
  §6.2.1.5's TGD factor `γ = (f_S/f_L5)²` — different correction, inverse ratio, both as
  printed.)
- **Local time uses IRNSS system time**: `t = 4.32·10⁴·λi + IRNSS time`, same
  `0 ≤ t < 86400` wrap — i.e. the constellation's own TOW, exactly as GPS uses GPS time.

`gnss/iono.Klobuchar` therefore computes the NavIC model as-is: pass IRNSS TOW and read the
result as **L5** delay. Wiring awaits the deferred NavIC frame decoder (MT11 carries the
α/β). NavIC additionally broadcasts a regional **grid** iono model for Indian-region L5
users (MT5 GIVD/GIVEI over IGPs, algorithm in App. D — SBAS-style IPP interpolation); that
is a separate model and a separate follow-up, not a Klobuchar variant.

BeiDou B1I broadcasts eight `α/β` coefficients, but BDS-SIS-ICD-B1I §5.2.4.7 specifies a
different model: spherical-trigonometric IPP geometry with `R=6378 km` and `h=375 km`,
geographic (not geomagnetic) IPP latitude, a true cosine daytime curve, period clamping to
`[72000,172800]`, exact secant obliquity, and BDT-SOW local time. A separate
`KlobucharBDS` implementation and independent truth vectors are follow-up work alongside
NeQuick-G/BDGIM; the GPS/QZSS function is not a compatible substitute.

### 7.2 NeQuick-G (Galileo)

**Current implementation:** coefficient storage and `EffectiveIonisation` only.
The slant-delay profile integration, grids, and reference-vector suite below are planned.

Galileo broadcasts three **effective ionisation** coefficients `a₀, a₁, a₂` (not Klobuchar).
The delay is computed by the full **NeQuick-G** profile integration along the ray, driven by the
effective ionisation level `Az = a₀ + a₁·MODIP + a₂·MODIP²` (MODIP from the modip grid) and
month/solar inputs. This is a substantial model — implement per the **"European GNSS (Galileo)
Open Service NeQuick-G" (JRC, EU 2016)** specification and its reference code description; ship
the modip grid and the ITU-R coefficient tables as data assets. Cross-check against the JRC test
vectors when the evaluator is implemented.

### 7.3 BDGIM (BeiDou B-CNAV)

**Current implementation:** B-CNAV2 coefficient decoding and storage. The delay
evaluator and its reference-vector tests remain planned.

BeiDou's modern signals carry the **BeiDou Global Ionospheric delay correction Model** — 9
broadcast coefficients `α1..α9` over a spherical-harmonic basis with predicted coefficients from
an embedded model. Implement per **BDS-SIS-B1C-1.0 §7.8** (the B2a ICD prints the identical
model chapter as its own §7.8); cross-check against BeiDou's published examples.

### 7.4 Measured slant ionosphere — the geometry-free dual-frequency combination

The models above *predict*; a dual-frequency receiver lets us **measure**. Every observer that
tracks two frequencies of one SV hands us the actual first-order ionospheric delay on that
line of sight — the geometry (orbit, clocks, troposphere) is common to both signals and
cancels. This turns §7 from "transcribe and model" into a **measured integrity cross-check**:
the planned model comparison will score the broadcast model against the measured
ionosphere per receiver and satellite. Current feeds publish uncalibrated slant
measurements; model delay and residual fields remain reserved.

**Code (pseudorange) combination.** For pseudoranges `P₁, P₂` on frequencies `f₁, f₂` from
the same SV, with `γ = (f₁/f₂)²` and `I₁` the slant delay at `f₁` (metres):

```
P_GF = P₂ − P₁ = I₁·(γ − 1) + c·(DCB_sat + DCB_rx)
Î₁   = (P₂ − P₁)/(γ − 1) − bias terms
```

**Carrier leveling.** The phase geometry-free combination `Φ_GF = Φ₁ − Φ₂` (metres) has the
same `I₁·(γ−1)` scale but is far less noisy — at the cost of an unknown per-arc ambiguity
constant. Standard carrier-leveled measurement: over a continuous tracking arc (reset on
loss-of-lock / cycle slip, detected via the receiver's lock-time counter), level the phase to
the code —

```
b_arc = mean(P_GF − Φ_GF)  over the arc          // ambiguity + noise average
Î₁    = (Φ_GF + b_arc)/(γ − 1) − bias terms       // smooth slant delay at f₁
```

**Bias calibration (planned).** Current measurements are uncalibrated (`iono_cal = 0`).
A calibrated comparison needs satellite differential code-bias corrections for the
tracked pair and a receiver bias estimate. Broadcast group delays (§4) and external
DCB products are possible inputs; a daily model fit is another proposed calibration
method. These methods must be validated before the collector reports calibrated delay.

**Vertical mapping (thin shell).** For elevation `E`, shell height `h = 350 km`,
`sin χ = R_E/(R_E + h)·cos E`; the obliquity `M(E) = 1/cos χ`; `VTEC = slant/M(E)`.
Conversion: `I₁[m] = 40.308×10¹⁶·TEC/f₁²` — **1 TECU = 0.162 m at GPS L1**.

**Published per `(SV, receiver)`** (`docs/OUTPUT.md §1.1 perrecv`): `iono_delay_m` (leveled
measured slant at the pair's primary frequency), `iono_pair_sigid` (the second signal),
and `iono_cal` (currently 0). `iono_model_m` and `iono_resid_m` remain reserved for
the planned model comparison. **Intended integrity reading** (`docs/INTEGRITY.md §3`): a residual
that jumps *coherently* across receivers and SVs is an ionospheric storm or a broadcast-model
failure (a space-weather sensor we get for free); a *single* receiver diverging is local
multipath/interference — down-weight that receiver, don't blame the ionosphere.

**Planned independent validation:** compare calibrated VTEC with IGS global
ionosphere maps (IONEX), using documented geometry, time, and error tolerances.
This complete-chain comparison is not part of the current test suite.

---

## 8. Time-system offsets (feeds' `a0g/a1g/t0g/wn0g`, the `global` feed offsets)

Broadcast inter-system and UTC offsets, decoded and republished:

- **GNSS–UTC**: `A0, A1, ΔtLS, tot, WNt, ΔtLSF, WNLSF, DN` → UTC(k) offset + pending leap.
- **GGTO** (Galileo–GPS Time Offset): `A0G, A1G, t0G, WN0G` → `ΔtGGTO = A0G + A1G·(t − t0G)`
  (OS-SIS-ICD §5.1.7). Surfaced as `a0g/a1g/t0g/wn0g` and `gst_gps_offset_ns`.
- **BGTO** (BeiDou–GPS/Galileo), **QZSS–GPS** (≈0 by design), **GLONASS–GPS/UTC(SU)**.
- The `global` feed aggregates: `gps_utc_offset_ns`, `gst_utc_offset_ns`, `gst_gps_offset_ns`,
  `leap_seconds`. These come from the `TimeOffset` decode, not computed by us — we transcribe the
  broadcast values (and flag when receivers disagree, an integrity signal).

---

## 9. Integrity math (summary — full treatment in `docs/INTEGRITY.md`)

The integrity signals are *derived* here and *thresholded/alerted* in INTEGRITY.md:

- **Orbit discontinuity `orbit-disco`** — when a new IOD ephemeris arrives, propagate the **old**
  and **new** ephemeris to the **same epoch** (the changeover TOW) and take
  `orbit-disco = |X_new − X_old|` (metres). Only trusted if `ephAge < 4 h` and both positions are
  non-zero/non-NaN. This is the single most important integrity metric.
- **Clock discontinuity `time-disco`** — the jump in `Δtsv` (§4, evaluated at the changeover, with
  `Δtr` consistent) between old and new clock models, in ns. `ns/3.335` ≈ metres.
- **delta-Hz (collector integration planned)** — per receiver, observed Doppler − predicted Doppler (§2.2). A coherent nonzero
  delta-Hz across receivers can indicate a clock/orbit error or spoofing.
- **RTCM precise-vs-broadcast (planned)** — magnitude of the SSR radial/along/cross correction (RTCM
  1057–1068), i.e. how far the broadcast orbit is from the precise network orbit. Decoded scale:
  radial 0.1 mm, along/cross 0.4 mm (RTCM-3 SSR).
- **Health / URA / OSNMA / SISA** transitions.

---

## 10. Almanac (coarse orbit) propagation

Reduced-precision Kepler for all-SV acquisition data. GPS/QZSS/NavIC/Galileo/BeiDou almanacs are
the §2 algorithm with almanac scalings, `toe = toa` (`toa·2¹²` for GPS). **The broadcast `δi` is
an offset from a per-constellation reference inclination — do not hardcode GPS's:** GPS/NavIC
`i₀ = 0.3 semicircles (54°) + δi` (IS-GPS-200N Table 20-VI). QZSS sends both `e` and `δi` as
differences from an orbit-type reference (QZSS-PNT-006 Table 5.7.1-3): QZO `e = 0.06 + Δe`,
`i₀ = 0.25 semicircles (45°) + δi`; GEO and QGEO references are 0. The SV ID in the page selects
the type (Table 3.2.1-1: 2–5 QZO, 7–8 GEO, 9 QGEO); a GPS-hardcoded reference silently corrupts
QZSS almanacs. Galileo sends `Δ(√A)` from the nominal 29 600 km semi-major axis and `δi` from
the nominal 56° (GAL-OS-SIS-ICD-2.2 Table 1, Table 86). BeiDou references i₀ = 0.30π for MEO/IGSO
and 0 for GEO; the B-CNAV2 midi almanac names the orbit type in its SatType and its own 13-bit
week (BDS-SIS-B2a-1.0 Table 7-13), and **GEO almanacs use the standard algorithm, not the §2.1
rotation** (Table 7-15; B1I Table 5-15 likewise). The propagator wraps `t − toa` at half a week
as every ICD does; BeiDou almanacs are refreshed within 7 days (BDS-SIS-B1I-3.0 Table 5-1), so
the collector moves an almanac's reference by whole weeks first — exact for almanac elements,
which carry no rate or harmonic terms: M₀ += n₀·kW and Ω₀ += (Ω̇ − ωe)·kW.
GLONASS almanac uses §3.1. We publish
almanac-derived ECEF in the almanac feed (**metres**, `docs/OUTPUT.md §1.4`) for GLONASS, GPS,
Galileo, QZSS and BeiDou. BeiDou has two sources: the B-CNAV2 midi almanac, whose own week fixes
toa, and the D1 almanac pages, the only source for the GEOs, whose subframe 5 page 8 supplies an
eight-bit week and toa for the constellation-wide set. Every D1 page waits for that exact anchor.
Expanded pages additionally require AmEpID "11" observed from that transmitter under the same
anchored set; no arbitrary freshness timer or half-week fallback decides the association. The
reserved `alma_dist_m` field is
for a planned cross-check (distance between the ephemeris ECEF and the almanac/TLE ECEF, a
coarse sanity check).
Inactive D1 expanded slots can carry a non-zero fill pattern rather than an all-zero unused
entry. Before propagation, the decoder requires the resulting semi-major axis to lie near one
of BDS's MEO or IGSO/GEO reference shells (B1I §3.1; B2a Table 7-8), and requires a GEO PRN
to use the GEO/IGSO shell. This is an orbit-family validity check, not an almanac accuracy claim.

---

## 11. TLE cross-check (`best-tle`, `best-tle-dist`)

**Planned; no `gnss/tle` package or live TLE comparison is included.** The output
fields are reserved. The proposed comparison matches each SV against public TLEs
(CelesTrak GNSS catalogue), propagates with **SGP4**, and reports the best match (`best_tle`) and the distance
`best_tle_dist_m` between our broadcast-ephemeris ECEF and the SGP4 ECEF. SGP4 is a standard,
independently-implemented algorithm (using a permissively licensed implementation); the TLE match is a coarse gross-error detector, not a precision reference.

> ⚠️ **SGP4 outputs TEME, not ECEF.** SGP4 positions are in the **TEME** (True Equator, Mean
> Equinox) quasi-inertial frame. Comparing them to our ECEF without rotating **TEME → ECEF
> (rotate by GMST about Z;** polar motion is negligible at this check's km-scale tolerance**)**
> introduces an Earth-rotation-sized longitude error that a
> single-instant test cannot catch. The TEME→ECEF rotation is mandatory, and its test is the
> same multi-time-of-day ground-trace check as §3.1.

---

## 12. Validation strategy (how we know the math is right)

The current test suite combines analytic, property, regression, and fuzz tests with
captured-frame tests and five independent broadcast-ephemeris/precise-orbit fixtures.
See [the GNSS tests](../gnss/README.md#testing) and
[fixture provenance and tolerances](../gnss/testdata/README.md). These validate
selected inputs and epochs, not every signal or every proposed calculation.

Validation methods and remaining coverage:

1. **Published ICD test vectors.** Add worked reference cases alongside analytic
   tests as coverage grows. NeQuick-G and BDGIM reference-vector suites belong with
   their planned evaluators; they are not part of the current checks.
2. **RINEX broadcast navigation (BRDC) files.** `gnss/truth_test.go` propagates the
   committed GPS, Galileo, BeiDou, QZSS, and GLONASS broadcast records and compares
   them with independent **SP3 precise orbits** at the fixture epochs. Broader daily
   comparisons and additional signal fixtures remain extensions to this bounded set.
   **Reference-point caveat:** broadcast ephemerides describe the satellite's **antenna phase
   centre (APC)**; SP3 orbits describe its **centre of mass (CoM)**. The difference is the
   satellite phase-centre offset — up to ~1–3 m, mostly radial. Either apply the IGS ANTEX
   PCO (CoM→APC) before differencing, or set the pass tolerance to absorb the documented
   radial bias; silently differencing APC against CoM would "fail" a correct propagator at
   exactly the metre scale this check is supposed to certify.
3. **Independent implementation comparison (optional development workflow).** Run
   separately obtained implementations, including galmon, over the same captured
   frame stream and compare ECEF, clock, and discontinuity values. A runtime bridge
   and an automated galmon comparison harness are not included in the build checks.
   **Agreement cross-validates both implementations**; a disagreement
   is a bug in one of us worth root-causing. Check units, reference frames, signal conventions, and constants
   before interpreting a numerical difference. The comparison uses numerical
   outputs from independently authored implementations.

Every `gnss/frame` decoder is **fuzzed** (`go test -fuzz`) against malformed frames, including
invalid lengths, out-of-bounds reads, and arithmetic underflows,
and every propagator has property tests (energy/momentum sanity, continuity across the week
boundary, non-NaN under degenerate input).

---

## Appendix A — file map

| Package | Responsibility | Key ICD |
|---|---|---|
| `gnss/gnsstime` | GNSSTime, leap seconds, `ephAge`, week rollover, inter-system offsets | all §5-time |
| `gnss/physconst` | constellation datums and physical constants | per constellation |
| `gnss/kepler` | §2 generic propagator + §2.1 BeiDou GEO + §2.2 velocity | IS-GPS-200 §20.3.3.4.3 |
| `gnss/glonass` | §3 RK4 numerical + §3.1 almanac (rotating-frame-correct) | GLONASS ICD App. |
| `gnss/clock` | §4 clock polynomial + relativity + TGD/BGD/ISC | IS-GPS-200 §20.3.3.3.3 |
| `gnss/geo` | §5 ECEF↔geodetic, az/el, per-datum ellipsoids | — |
| `gnss/accuracy` | §6 URA/SISA/F_T decode | IS-GPS-200 Tbl 20-XII, OS-SIS-ICD §5.1.12 |
| `gnss/iono` | §7 GPS/QZSS Klobuchar; NeQuick-G / BDS models planned | IS-GPS-200 §20.3.3.5.2.5, NeQuick-G, B-CNAV §7.4 |
| `gnss/frame` | raw-frame bit decoders (see `docs/CONSTELLATIONS.md`) | per constellation |
| `gnss/tle` *(planned; not yet present)* | §11 SGP4 cross-check | — |
