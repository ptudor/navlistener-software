# Constellations, Signals & Nav-Frame Decoding

**Status: current decoder coverage and planned extensions.** The per-constellation reference for
`navlistener`, the GNSS collector daemon serving the Integrity Constellation Map.
It records signal formats and implementation plans, including QZSS and NavIC.
The coverage matrix distinguishes implemented, capture-only, and planned paths.

> **Authorship and validation.** Decoders are written from the public ICDs cited
> in §1. Independent implementations, including galmon, can provide numerical
> cross-checks over the same captured frames. Source citations and external test
> fixtures document the provenance of the implementation and its validation.

**Division of labour with the other docs.** This document specifies **what** is decoded and
**how the raw frames are plumbed** from receiver to collector. It does **not** reproduce the
orbit/clock equations — those live in `docs/MATH.md`. Health/URA/integrity interpretation is
`docs/INTEGRITY.md`; the emitted feed shape is `docs/OUTPUT.md`; the pipeline and wire
transport are `docs/DESIGN.md`.

**The edge does not decode.** The C and ESP32 feeders forward UBX raw
navigation records over GNF1, and the ESP32 forwards a Septentrio receiver's SBF
blocks whole. The collector uses the UBX decoders for SBF navigation pages marked
*decoded* in §2.2. It also decodes ReceiverStatus. It retains the other SBF blocks
and all RTCM for replay. The feeders support a subset of the planned formats.
Navigation decoding, ephemeris assembly, and orbit propagation run centrally
in `navlistener`.

---

## 0. gnssId conventions (read this first)

**One numbering, everywhere** — the u-blox `gnssId` order, which UBX-RXM-SFRBX carries
natively (no remap on ingest) and which our feeds emit (`docs/OUTPUT.md §0`):

| GPS | SBAS | Galileo | BeiDou | IMES | QZSS | GLONASS | NavIC |
|---|---|---|---|---|---|---|---|
| 0 | 1 | 2 | 3 | 4 *(never emitted)* | **5** | 6 | **7** |

Use the numeric `gnssid` when present. For events carrying only an SV name, map the
RINEX prefix explicitly. The prefixes in ID order are `G`, `S`, `E`, `C`, a gap at
4 for terrestrial IMES, then `J` (QZSS), `R` (GLONASS), and `I` (NavIC).
For example, `I04` has `gnssid=7` and `svid=4`. KASS uses SBAS (`gnssid=1`, prefix `S`).

Signal numbers depend on the source. For Galileo, the collector emits E5a F/NAV
at `@3` and E5b I/NAV at `@5`. [Galmon](https://github.com/berthubert/galmon/blob/master/septool.cc#L28-L36)
uses `@6` and `@5` respectively. The u-blox receiver signal ID 6 denotes E5b Q.

---

## 1. Coverage matrix

**Implemented** means a current central decoder handles the signal. **Capture-only**
means raw data can be retained when received, without a live navigation decoder.
**Planned** identifies formats outside current decoder support. The message and
frequency columns include both current coverage and extensions; the status column
is the implementation boundary. RTCM remains capture-only even when the
equivalent UBX navigation signal is decoded; an SBF navigation page is decoded
where §2.2 marks its block decoded.

| Constellation | gnssId | Letter | Navigation formats | Signals / freqs | Source ICD (doc # / edition) | Status |
|---|---|---|---|---|---|---|
| **GPS** | 0 | G | L1 C/A **LNAV** (subframes 1–5); L2C/L5 **CNAV** (msg 10/11/30–37); L1C **CNAV-2** | L1 1575.42, L2 1227.60, L5 1176.45 MHz | IS-GPS-200 (Rev N, 2022); IS-GPS-705 (L5, Rev J); IS-GPS-800 (L1C, Rev J) | **LNAV and CNAV implemented**, including LNAV almanacs; CNAV-2 planned |
| **Galileo** | 2 | E | E1-B **I/NAV** (word types 0–10, 16 reduced-CED, 17–20 FEC2, 63 dummy); E5a **F/NAV**; E5b **I/NAV**; E6-B **C/NAV** | E1 1575.42, E5a 1176.45, E5b 1207.14, E6 1278.75 MHz | Galileo OS SIS ICD Issue 2.2 (Nov 2025); Galileo HAS SIS ICD 1.0 (E6) | **E1-B I/NAV (including almanacs) and E5a F/NAV implemented**; E5b has CRC, reception, and signal-specific SHS/DVS/SISA status decoding while its ephemeris/clock application remains deferred; **E6-B C/NAV implemented from u-blox frames**: the High Accuracy Service's messages are recovered and served as the `has` feed (`docs/OUTPUT.md §1.6`) |
| **BeiDou** | 3 | C | **D1** NAV (MEO/IGSO, subframes 1–5); **D2** NAV (GEO); **B-CNAV1** (B1C); **B-CNAV2** (B2a); **B-CNAV3** (B2b) | B1I 1561.098, B1C 1575.42, B2a 1176.45, B2b 1207.14, B3I 1268.52 MHz | BDS-SIS-ICD-B1I 3.0 (2019); -B1C 1.0 (2017); -B2a 1.0 (2017); -B2b 1.0 (2020) | D1 (B1I, and subframes 1–3 on B3I), B-CNAV1 (B1C, from u-blox and Septentrio) and B-CNAV2 (B2a) shipped, including D1 and midi almanacs; **D2/B-CNAV3 planned** |
| **GLONASS** | 6 | R | L1OF/L2OF **strings 1–15** (eph strings 1–4, time string 5, almanac 6–15) | L1 ~1602+k·0.5625, L2 ~1246+k·0.4375 MHz (FDMA, k=−7..+6); L3OC 1202.025 (CDMA, future) | GLONASS ICD Ed. 5.1 (2008, FDMA); GLONASS ICD CDMA Gen. Desc. Ed. 1.0 (L3OC) | **L1OF/L2OF implemented**, including almanacs; L3OC planned |
| **QZSS** 🇯🇵 | 5 | J | L1 C/A **LNAV** (GPS-compatible); L2C/L5 **CNAV**; L1C **CNAV-2**; **L1S** (SLAS, DC Report and DCX); **L6** (L6D/L6E CLAS/MADOCA) | L1 1575.42, L2 1227.60, L5 1176.45, L1S 1575.42, L6 1278.75 MHz | IS-QZSS-PNT-005 (2023); IS-QZSS-L1S-009; IS-QZSS-DCR-017; IS-QZSS-DCX-004; IS-QZSS-L6-008 | LNAV/CNAV validation shipped, including LNAV almanacs; **L1S from u-blox and Septentrio** supplies SLAS corrections, JMA report bodies and DCX reports in the `l1s` feed (`docs/OUTPUT.md §1.7`); **L6D/L6E framing and service headers on the P3**, CNAV-2 planned |
| **NavIC/IRNSS** 🇮🇳 | 7 | I | L5/S **SPS NAV** (master frame, subframes 1–4); **L1 SPS** NAV (NVS-01 onward) | L5 1176.45, S 2492.028, **L1 1575.42** (NVS-01+) MHz | IRNSS SPS ICD Version 1.1 (Aug 2017); NavIC L1 SPS ICD 1.0 (2023) | **L5 subframes decoded from UBX and SBF**, live confirmation pending |
| **SBAS** | 1 | S | L1 C/A **MT 0–63** (integrity, fast/long corrections, iono grid, almanac) | L1 1575.42, L5 1176.45 (DFMC, future) MHz | RTCA DO-229 (MOPS, D/E); ICAO Annex 10 SARPs; SBAS L5 DFMC ICD (L5) | **L1 headers, CRC, and MT0 health implemented**; correction payloads and L5 DFMC planned |

SBAS providers we name and geo-fence for coverage (the `sbas` feed, `docs/OUTPUT.md §1.5`): **WAAS**
(US, PRN 131/133/135/138), **EGNOS** (EU, 120/121/123/126/136 — PRN 120 = Inmarsat-3F2 AOR-E,
EGNOS's last holder of that code), **MSAS** (Japan, 129/137), **GAGAN** (India, 127/128/132),
**SDCM** (Russia, 125/140/141), **BDSBAS** (China, 130/143/144), **KASS** (Korea, 134),
**SouthPAN** (AU/NZ, 122/124 — PRN 124 reassigned from EGNOS to SouthPAN April 2024, regression fix; do
NOT move it back). Unknown PRNs degrade to the generic `"SBAS"` provider rather than being
dropped. **The shipped map + test are authoritative** (`gnss/frame/sbas_l1.go
SBASProvider`, locked by `TestSBASProviderAssignments`) — PRN assignments are an operational
registry, not an ICD constant, and this prose is synced to the code, not the other
way around. QZSS also broadcasts an SBAS-like service on L1S; see §3.

---

## 2. Nav-frame ingestion path

The collector accepts UBX, SBF, and RTCM streams. Supported UBX navigation signals and
the SBF pages marked *decoded* in §2.2 use `gnss/frame`. The historian retains each
checked SBF block and RTCM message in raw form. RTCM has no central decoder yet.
See §2.1–§2.3 for connector and feeder support.
The parser's contract: **untrusted input**
— every length, index, and bit-read is bounds-checked. A frame that fails parity/CRC is
counted (`navlistener_nav_crc_fail_total{gnssid,sigid,source}` — the `source` label is
per-link noise visibility) and dropped, never assembled.

### 2.1 u-blox — UBX-RXM-SFRBX

`navfeeder --source-mode ubx` reads the UBX stream from the receiver and forwards each
**UBX-RXM-SFRBX** (class 0x02, id 0x13) message. Its header carries `gnssId, svId, sigId,
freqId` (GLONASS FDMA channel, `k = freqId − 7`), `numWords`, and `numWords` little-endian
32-bit `dwrd[]`. The collector's `sfrbx.go`:

1. **De-interleaves** each word: u-blox stores every 32-bit word little-endian; the ICD bit
   order is MSB-first within the constellation's native word length. We reassemble the native
   bit stream (GPS/QZSS: 10×30-bit words per subframe; Galileo I/NAV: 8 words → a 240-bit
   page; F/NAV: a 244-bit page; C/NAV: a 492-bit page in 16 words; GLONASS: a 85-bit string
   in 3 words; BeiDou D1/D2: 10×30-bit; B-CNAV1: three subframes of 3, 19 and 9 words; SBAS
   and QZSS L1S: a 250-bit block in 8 words) into a big-endian `bitreader`.
2. **Checks integrity** using the coding actually present in SFRBX: GPS/QZSS CNAV, Galileo
   I/NAV, F/NAV and C/NAV, BeiDou B-CNAV1 subframes 2 and 3 and B-CNAV2, SBAS and QZSS L1S
   use central **CRC-24Q** checks (polynomial `0x1864CFB`); GLONASS uses its central ICD
   Hamming check; BeiDou D1 centrally verifies the delivered, de-interleaved
   **BCH(15,11,1)** blocks, and B-CNAV1 subframe 1 must be an exact codeword of its
   BCH(21,6) and BCH(51,8) codes. GPS/QZSS LNAV word parity is verified
   too: u-blox delivers each word D30*-normalised — the whole word, parity bits included,
   inverted when the previous transmitted D30 was 1 (3 130/3 130 words on two independent
   captures) — so carrying the transmitted D29*/D30* through the subframe checks all 60 parity
   bits of a delivered subframe, and a frame delivered as transmitted verifies under the ICD's
   raw parity chain instead; a frame passing neither is rejected and counted with the other
   integrity failures. Thus a GNF1 push has a central bit-level integrity gate for every
   shipped decoder. Every Kepler-family epoch field (toe, toc, t0e, t0c, the CNAV and Galileo
   TOW counts) must also lie inside the week; the bit fields code values past it that the
   half-week age wrap would alias into a plausible age. BeiDou D2 decoding remains pending.
   See §4.1 for NavIC L5 via UBX and SBF.
3. **Dispatches** on `(gnssId, sigId)` to the constellation decoder, which extracts the ICD
   parameter set (§below) and hands it to the ephemeris store.

**u-blox `(gnssId, sigId)` → our GNF1 nav type** (F9/F10 generation; `sfrbx.go` dispatch
table):

| gnssId | sigId | Signal | GNF1 type (§6) |
|---|---|---|---|
| 0 GPS | 0 | L1 C/A | `GpsLnav` |
| 0 GPS | 3,4 | L2 CL/CM | `GpsCnav` |
| 0 GPS | 6,7 | L5 I/Q | `GpsCnav` |
| 2 Gal | 0,1 | E1 C/B | `GalInav` |
| 2 Gal | 3,4 | E5a I/Q | `GalFnav` |
| 2 Gal | 5,6 | E5b I/Q | `GalInav` — the CRC-valid status subset is decoded on `E##@5`: word 3 SISA, word 5 E5b SHS/DVS/GST week, dummy pages, and alert-page evidence. Reception and the `2:5` capability are served. Ephemeris/clock application remains deferred until the E5b-specific group-delay path is capture-validated; E5b never fabricates E1-only OSNMA |
| 2 Gal | 8 | E6-B | `GalCnav` — every C/NAV page that passes its CRC-24Q is reception at `E##@8` and the `2:8` capability, a dummy page included. A data page is one row of a High Accuracy Service message; the message is recovered from the pages of one station and served as the `has` feed (`docs/OUTPUT.md §1.6`). The page carries no health of its own satellite and no Galileo message carries one for E6, so the row is served without health (`health_code` 0) for good; a client can say what the satellite is sending from the `has` feed's `relays`. E6-C (9) is a pilot and E6-A (10) is not public |
| 3 BDS | 0 | B1I D1 | `BdsD1` |
| 3 BDS | 1,3 | B1I/B2I D2 | not decoded (`BdsD2` reserved), counted `bds_d2_deferred`; a subframe that passes BCH parity is reception only, at the D1 signal's row (`C##@0`, `C##@2`) |
| 3 BDS | 2 | B2I D1 | not decoded (needs capture-verified ID mapping), counted `bds_b2i_deferred`; reception only at `C##@2` |
| 3 BDS | 4 | B3I D1 | `BdsD1`, on its own `C##@4` row: subframes 1–3 give health, URA, ephemeris and clock. They are the B1I subframes bit for bit (§2.2). The clock takes no group delay, because it is referenced to B3I (BDS-SIS-B3I-1.0 §5.2.4.10). Subframes 4–5 are not decoded from B3I: the almanac is taken from B1I |
| 3 BDS | 10 | B3I D2 | not decoded (`BdsD2` reserved), counted `bds_d2_deferred`; reception only at `C##@4` |
| 3 BDS | 6 | B1 Cd (B1C data) | `BdsCnav1`, on its own `C##@6` row. A B-CNAV1 frame arrives as three messages told apart by length. Subframe 1 (3 words) is the 72 symbols as broadcast: it names the satellite, which must be the receiver's satellite number, and gives reception. Subframe 2 (19 words) is one complete ephemeris and clock set with its IODE and IODC, and the row is served from the first one. Subframe 3 (9 words) is one page: health and the B1C integrity flags on every defined page, and by page the accuracy indices, the BDGIM coefficients and BDT-UTC offset (page 1) or a midi almanac (page 4). The blocks are those of B-CNAV2, and a satellite sends the same values in both. Not decoded: the reduced almanacs (page 2), the earth orientation and BDT-GNSS offset parameters (page 3), and page types the ICD does not define, which are received and counted. The capability is `3:5`, B1C as a whole |
| 3 BDS | 5 | B1 Cp (B1C pilot) | not decoded: the pilot carries no message. Counted `bds_b1c_pilot_deferred` |
| 3 BDS | 7 | B2 ap (B2a companion) | planned/unsupported (needs capture-verified ID mapping) |
| 3 BDS | 8 | B2 ad (B2a) | `BdsCnav2` |
| **5 QZSS** | 0 | L1 C/A | `QzsLnav` |
| **5 QZSS** | 1 | **L1S** | `QzsL1s` — every message that passes its CRC-24Q with a valid preamble is reception at `J##@1` and the `5:1` capability. The messages are the SLAS augmentation set and the disaster and crisis reports, served as the `l1s` feed (§3.2, `docs/OUTPUT.md §1.7`). L1S carries no health of the signal itself, so the row is served without health (`health_code` 0); a client can say what the satellite is sending from the `l1s` feed's `relays` |
| **5 QZSS** | 4,5 | L2 CM/CL | `QzsCnav` |
| **5 QZSS** | 8,9 | L5 I/Q | `QzsCnav` |
| 6 GLO | 0 | L1 OF | `GloNav` |
| 6 GLO | 2 | L2 OF | `GloNav` |
| **7 NavIC** | 0 | L5 A | SFRBX (ten words) and SBF 4093 share the L5 decoder. |
| **7 NavIC** | — | L1 (NVS-01+; no u-blox support yet — SBF only) | `NavicL1Nav` |
| 1 SBAS | 0 | L1 C/A | `SbasL1` |

QZSS uses gnssId 5 and NavIC uses gnssId 7. Each needs an explicit dispatch
policy and validation against the corresponding signal specification.

### 2.2 Septentrio — SBF raw-nav blocks

The collector's TCP dial connector (`[[ingest]]`, `type = "sbf"`) reads SBF
streams, and GNF1 push carries SBF blocks whole on an `sbf` feed (SBF record format 1,
[DESIGN.md §2](DESIGN.md#2-the-gnf1-wire-feeder--collector)). The standalone C feeder
currently implements only UBX input. The ESP32 configures and reads a P3's mosaic-G5 in SBF
for its own receiver status and forwards the blocks it configures to the collector
([SBF-RECEIVER.md](../esp32/docs/SBF-RECEIVER.md)). See the
[mosaic-G5 P3 integration proposal](proposals/OBSERVER-TIME-MOTION-AND-SEPTENTRIO.md#custom-mosaic-g5-p3-observer)
for the remaining telemetry work. SBF wraps
the *already-de-interleaved* ICD nav bits (Septentrio does the word unpacking on the
receiver), so central decoding skips step 1 above and goes straight to parity/CRC +
parameter extraction. Both dial and push paths retain the original CRC-checked blocks.

**Central decoding.** A page the receiver marked as passing its parity or CRC check, of a
block marked *decoded* below, is converted to the frame a u-blox receiver delivers for the
same broadcast (`ingest.SBFNavigationWords`) and goes through the §2.1 decoder for that
signal. It must pass the collector's own parity or CRC check and identity checks there
before it becomes health, orbit, clock or detector input, and one that fails gives nothing.
Checked on three minutes of a mosaic-G5 P3's output (966 verified pages,
`go/internal/ingest/testdata`): every page passes the collector's check, and every page a
u-blox receiver also delivered is the same message bit for bit (GPS L1 C/A 52, GPS L5 57,
GLONASS L1OF 70 and L2OF 90, Galileo E1 96 and E5a 18, BeiDou B1I 27 and B2a 134). The 245
E5b pages have no u-blox counterpart there and pass the I/NAV CRC. Of the 90 B3I
subframes, the 54 from subframes 1–3 that a u-blox receiver delivered on B1I are those B1I
subframes bit for bit; some subframe 5 pages differ between the two signals. No QZSS
satellite and no verified L2C page is in that capture, so those two paths rest on the
reference guide's layouts. Limits of the decoded blocks:

- `GALRawINAV`: the receiver also pairs one E1 and one E5b sub-page of the same epoch.
  Only an alert page is transmitted that way, with its CRC across both bands
  (GAL-OS-SIS-ICD-2.2 Table 39), so a pair that passes the collector's I/NAV CRC as an
  alert page is recorded as one: reception and the alert, never health. A nominal page
  and its CRC belong to one band, and any other verified pair stays reception only. In
  one day a P3 station sent 2,752 such pairs and verified none; the alert path is
  tested with a built page, since no alert page has been captured. E5b pages give the
  E5b status subset of §2.1.
- `BDSRaw`: the block does not mark D1 or D2. The ICD assigns each ranging code a
  satellite type (BDS-SIS-B3I-1.0 Table 4-1), and a GEO's page is D2, which stays reception
  only. B2I stays reception only.
- `QZSRawL1CA`: L1 C/A is decoded; L1 C/B stays reception only.

The receiver card counts each supported navigation page in the P3's Res3 stream once
when its SBF source, satellite, payload length and receiver-reported broadcast CRC or
parity status agree, and for a decoded block when the page has also passed the
collector's own check. Signal totals use the canonical receiver identifiers, including
BeiDou B3I (3:4). Mixed Galileo I/NAV pages count once under E1 and require permission
for both E1 and E5b. MeasEpoch can refresh the receiver's last-seen time. ReceiverStatus
(4014) supplies the front-end gains for the station RF state (`DEFENSE-PNT.md §2`).
The blocks (the block ID's low 13 bits, ignoring the 3-bit revision):

| SBF block | ID | Yields | Central decoding |
|---|---|---|---|
| `GPSRawCA` | 4017 | GPS L1 C/A LNAV subframe → `GpsLnav` | decoded |
| `GPSRawL2C` | 4018 | GPS L2C CNAV message → `GpsCnav` | decoded |
| `GPSRawL5` | 4019 | GPS L5 CNAV message → `GpsCnav` | decoded |
| `GPSRawL1C` | 4221 | GPS L1C CNAV-2 → `GpsCnav2` | planned |
| `GLORawCA` | 4026 | GLONASS L1/L2 OF string → `GloNav` | decoded |
| `GALRawFNAV` | 4022 | Galileo E5a F/NAV page → `GalFnav` | decoded |
| `GALRawINAV` | 4023 | Galileo E1-B/E5b I/NAV page → `GalInav` | decoded; a two-band pair only as an alert page |
| `GALRawCNAV` | 4024 | Galileo E6-B C/NAV page → `GalCnav` | planned; the u-blox frame of the same page is decoded |
| `BDSRaw` | 4047 | BeiDou B1I/B3I D1/D2 → `BdsD1`/`BdsD2` | D1 decoded; D2 planned |
| `BDSRawB1C` | 4218 | BeiDou B-CNAV1 → `BdsCnav1` | decoded with a BCH satellite check and independent subframe CRCs |
| `BDSRawB2a` | 4219 | BeiDou B-CNAV2 → `BdsCnav2` | decoded |
| `BDSRawB2b` | 4242 | BeiDou B-CNAV3 → `BdsCnav3` | planned |
| `QZSRawL1CA` | 4066 | **QZSS L1 C/A LNAV** → `QzsLnav` | decoded (L1 C/A) |
| `QZSRawL2C` | 4067 | QZSS L2C CNAV → `QzsCnav` | decoded |
| `QZSRawL5` | 4068 | QZSS L5 CNAV → `QzsCnav` | decoded |
| `QZSRawL6D` | 4270 | **QZSS L6D** message | decoded header and parity |
| `QZSRawL6E` | 4271 | **QZSS L6E** message | decoded header and parity |
| `QZSRawL1S` | 4228 | **QZSS L1S** SLAS, DC Report and DCX → `QzsL1s` | decoded after receiver and broadcast CRC checks |
| `QZSRawL1C` | 4227 | QZSS L1C CNAV-2 → `QzsCnav2` | planned |
| `NAVICRaw` | **4093** | **NavIC L5** SPS subframe | decoded, synthetic tests |
| `NAVICLNAVRaw` | 4259 | NavIC L1 SPS NAV → `NavicL1Nav` | planned |
| `GEORawL1` | 4020 | SBAS L1 C/A block → `SbasL1` | planned; pages are counted |
| `GEORawL5` | 4021 | SBAS L5 DFMC block → `SbasL5` ◇ | planned |

The [P3 observer](../esp32/docs/SBF-RECEIVER.md#4-configuration) forwards blocks
4270, 4271 and 4093 as whole SBF records. The receiver card counts a page
only after the receiver and collector checks agree. Their identifiers and layouts follow the mosaic-G5
firmware reference guide v1.0.1, pp. 189–190 and 194.

> **Block-ID provenance.** The established IDs (4017–4026, 4047, 4066–4068, 4093, 4218/4219,
> 4228, 4024) are confirmed against published SBF reference guides. The newest-generation entries —
> `QZSRawL1C`, `BDSRawB2b`, `GPSRawL1C`, and especially `NAVICLNAVRaw`
> (Septentrio may not yet emit a NavIC-L1 raw block at all) — must be re-verified against the
> receiver's *shipping* firmware SBF Reference Guide and actual capabilities before
> implementing live block decoders. Septentrio adds raw-nav blocks per firmware
> release; a row marked planned is a decoding plan, not an implemented dispatch or a
> guarantee that a particular module emits that block.

### 2.3 RTCM3 — ephemeris & SSR

`navfeeder --source-mode rtcm` forwards RTCM3 framed messages (used where a receiver or an
NTRIP caster exposes RTCM rather than raw frames, and as the source of *precise* orbits for
the future broadcast-vs-precise integrity check in `docs/INTEGRITY.md`). The current `rtcm.go`
validates framing/CRC and persists raw messages only; the following live decoders are planned:

| RTCM3 msg | Content |
|---|---|
| 1019 | GPS ephemeris (full Kepler set + clock + health + URA + IODE/IODC + TGD) |
| 1020 | GLONASS ephemeris (Cartesian state + freq channel + τ/γ + health) |
| 1041 | **NavIC/IRNSS** ephemeris |
| 1042 | BeiDou ephemeris |
| 1044 | **QZSS** ephemeris |
| 1045 | Galileo **F/NAV** ephemeris |
| 1046 | Galileo **I/NAV** ephemeris |
| 1057–1062 | GPS SSR orbit/clock/code-bias corrections |
| 1063–1068 | GLONASS SSR orbit/clock/code-bias |
| (SSR-4076) | Multi-GNSS SSR (Galileo/BeiDou/QZSS orbit/clock) |

The SSR radial/along/cross orbit deltas feed the *broadcast-vs-precise* discontinuity metric
(`rtcm_eph_delta_cm`, `docs/INTEGRITY.md`). Ephemeris messages 1041/1044 give a second,
receiver-independent path to NavIC/QZSS orbits.

---

## 3. QZSS decoder spec (Japan — first-class) 🇯🇵

QZSS is the flagship gap-closure. Four decode paths:

### 3.1 L1 C/A LNAV — reuse the GPS LNAV decoder
QZSS L1 C/A uses the **identical LNAV frame structure** as GPS (IS-QZSS-PNT-005 §5.2 defers to
IS-GPS-200): 5 subframes × 300 bits, subframe 1 clock/health, 2–3 ephemeris, 4–5
almanac/iono/UTC. `QzsLnav` therefore **shares the `GpsLnav` bit-field extractor**; only the
framing differs:

- **PRN mapping.** QZSS SVIDs are **193–202** (u-blox `svId` for gnssId 5 is 1–10; add 192 to
  get PRN). SV-name is `J01..J10` (`svId`, not PRN). The decoder tags `gnssId=5`.
- **QZSS-specific ephemeris/clock quirks** vs GPS (`docs/MATH.md` uses the same Kepler set):
  - **Larger eccentricity & inclination.** QZO (quasi-zenith, 3 of the constellation) fly a
    highly-elliptical, ~45° inclined, geosynchronous orbit: `e ≈ 0.075`, `i₀ ≈ 0.7 rad`,
    `√A` ≈ 6493 (a ≈ 42,164 km). The GEO member (QZS-3, PRN 199) sits at ~127°E. The math is
    unchanged — but range-checks tuned to GPS's near-circular MEO (`e < 0.03`) would wrongly
    reject valid QZO ephemerides; our validity gates (`docs/INTEGRITY.md`) use
    per-constellation bounds.
  - **Fit interval.** The `fitInterval` flag + `IODC` gate ephemeris validity exactly as GPS.
  - **Time base.** **QZSST = GPST** (same epoch, same leap-second handling; QZSS week number is
    the GPS week). No separate time-system offset for QZSS clock/orbit — but QZSS *does*
    broadcast GPS/Galileo/GLONASS inter-system offsets we surface in `global.json`.
  - **Health.** QZSS health is signalled in subframe 1 (like GPS) *and* per-signal in the
    almanac pages; `docs/INTEGRITY.md` details the composite.

### 3.2 L1S — SLAS, DC Report and DCX
QZSS L1S (1575.42 MHz, distinct signal, u-blox sigId 1) carries **250-bit messages at 1 Hz**
in the SBAS block format: an 8-bit preamble, a 6-bit message type, a 212-bit data field and
a 24-bit CRC-24Q. The receiver numbers an L1S frame by the satellite number it gives the
same satellite's L1 C/A signal. Two services share the stream, and both are served in the
`l1s` feed (`docs/OUTPUT.md §1.7`), apart from the SBAS layer: a QZSS satellite rises and
sets, which an SBAS satellite does not.

- **SLAS** (Sub-meter Level Augmentation Service) — differential corrections from thirteen
  monitoring stations in Japan (IS-QZSS-L1S-009). Type 47 gives the stations' positions,
  type 48 the mask of satellites augmented, type 49 the issue of the ephemeris each
  correction applies to, type 50 one station's pseudorange corrections and type 51 the
  satellites not to be used. Type 0 puts the sending satellite's L1S in test mode for a
  minute. The messages carry no time and only two-bit issue numbers, so they are kept per
  satellite and each is used only inside its validity period.
- **DC Report** (type 43) carries JMA reports covering earthquakes, tsunami, volcanoes,
  ash fall, weather, flooding, typhoons and marine conditions. All twelve version 1
  categories decode with their applicable times, places, quantities and warning codes. [DCR specification](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-dcr-017.pdf)
- **DCX** (type 44) carries the common alert and its country-specific extension. The
  collector identifies Japanese L-Alert, J-Alert and local-government reports and serves
  international alerts with the provider’s original extension. Idle MT44 NULL messages
  update the relay’s designation. [DCX specification](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-dcx-004.pdf)

Checked on 40 minutes of one receiver's L1S frames, 2,384 messages from one satellite:
every one passes its CRC, the thirteen stations of type 47 are the coordinates of the
ICD's table, and each issue number of type 49 is the IODE of the LNAV ephemeris the same
receiver decoded from that satellite (312 comparisons). No type 0, 51 or 63 was in that
capture: those rest on the ICD's layouts and on built messages.

### 3.3 L2C/L5 CNAV & L1C CNAV-2
Structurally identical to the GPS CNAV/CNAV-2 decoders (`QzsCnav`/`QzsCnav2` share the
`GpsCnav`/`GpsCnav2` extractors), PRN-mapped to 193–202. The shared L2C/L5 CNAV
extractor selects the constellation-specific MT10 reference semi-major axis: QZSS uses
`A_REF = 42,164,200 m` (IS-QZSS-PNT-005 Table 4.3.2-16), not GPS's 26,559,710 m.

### 3.4 L6 (1278.75 MHz)

L6D and L6E carry 2000 bits per second. The P3 includes the corrected
message and its parity symbols. The collector checks the preamble,
Reed-Solomon syndromes, channel and PRN against the SBF block. Its
SBF-specific signal selectors are `5:64` for L6D and `5:65` for L6E.
The vendor ID identifies the service. MADOCA-PPP can use either channel
([IS-QZSS-MDC-003 §4.2.1](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-mdc-003.pdf#page=17)).
At a subframe start, the collector reads the first supported Compact SSR
header and complete subtype 1 masks. Correction values and multi-page
assembly remain planned. The service alert supplies no ranging health.

**New GNF1 types for QZSS:** `QzsLnav`, `QzsCnav`, `QzsCnav2`, `QzsL1s`, `QzsL6` (§6).

---

## 4. NavIC/IRNSS decoder spec (India — first-class) 🇮🇳

NavIC's nav message is **structurally distinct from GPS** — do not assume GPS reuse here.
Source: **IRNSS SPS ICD Version 1.1 (Aug 2017)** for L5/S; **NavIC L1 SPS ICD 1.0 (2023)** for
the new L1 signal on NVS-01 and later spacecraft.

### 4.1 L5/S SPS NAV frame structure
- **Master frame = 2400 symbols**, split into **4 subframes of 600 symbols each**: a
  **16-symbol sync word** followed by **584 symbols** of rate-1/2 convolutionally coded +
  interleaved data carrying a **292-bit subframe payload** (which includes the 6 tail bits);
  the receiver removes the channel coding before reporting navigation bits.
- **Receiver formats.** Septentrio NAVICRaw (4093) requires a passing receiver
  CRC flag. The [ZED-X20P integration manual](https://content.u-blox.com/sites/default/files/documents/ZED-X20P_IntegrationManual_UBXDOC-963802114-12901.pdf#page=73)
  (§3.18.1, Table 59) identifies NavIC L5 A as RXM-SFRBX (7,0) with ten
  words every 12 seconds. It specifies receiver parity checks. For placement
  within those words, the [independent IRNSS format description](https://www.semuconsulting.com/pygnssutils/_modules/pygnssutils/rawnav_reader.html)
  places 28 padding bits at the end. The collector takes the first 292 bits
  MSB first, after reading the words little-endian from UBX or big-endian
  from GNF1. Existing type-zero GNF1 records retain the signal IDs and work
  without a firmware change. Tests use synthetic subframes. Confirmation
  against live L5 A recordings from both receivers is still pending.
- **Broadcast checks.** The collector checks the CRC-24Q
  over 262 data bits plus 24 check bits and requires six zero tail bits.
- **Subframes 1 and 2** supply clock, accuracy, L5 and S flags, harmonic
  corrections and orbit parameters. A pair requires the same satellite,
  source and session, consecutive time counts and matching clock and
  ephemeris epochs. Alert or idle data cannot form a pair. These fields
  are diagnostic pending capture validation. The collector does not
  propagate them or derive ranging health.
- **Subframes 3 and 4** identify the transmitting satellite. Message types
  5, 7, 9, 11, 14, 18 and 26 cover grid delays, almanac, time offsets,
  Earth orientation and ionosphere coefficients, differential corrections
  and text blocks. The collector checks the transmitting PRN separately
  from the subject of an almanac or correction.

### 4.2 System time & geometry
- **IRNWT** (IRNSS Network Time): steered to UTC; the broadcast gives IRNWT↔UTC and IRNWT↔GPST
  offsets (in the corresponding `navic_l5.message.time` fields). Week number is a NavIC week (10-bit, own rollover epoch
  22-Aug-1999).
- **Orbits:** 3 GEO (~34/83/132°E) + 4 GSO (inclined ~29°, ground tracks over the Indian
  region). Like QZSS QZO these are high-eccentricity/high-inclination relative to GPS MEO —
  the same per-constellation validity bounds apply.

### 4.3 L1 SPS (NVS-01 onward)
The modernized NavIC L1 signal (1575.42 MHz) uses an interoperable CNAV-2-like frame. Planned
as `NavicL1Nav`; ▲ extended-tier since only NVS-01+ spacecraft transmit it. Cite NavIC L1 SPS
ICD 1.0.

**New GNF1 types for NavIC:** `NavicNav` (L5/S), `NavicL1Nav` (L1) (§6).

---

## 5. GLONASS specifics

GLONASS uses **FDMA, Cartesian state vectors, numerical integration, and the
PZ-90.11 datum**. Source: **GLONASS ICD Edition 5.1 (2008)**.

- **FDMA channel, not code.** Satellites share codes and separate by frequency: L1 ≈
  `1602 + k·0.5625` MHz, L2 ≈ `1246 + k·0.4375` MHz, `k ∈ [−7,+6]`. UBX-RXM-SFRBX carries the
  channel as `freqId` (`k = freqId − 7`); it is **the** identifier — GLONASS nav strings carry
  **no week number and no full TOW**, only a time-of-day. `GloNav` records `k` and the slot
  number `n`.
- **Datum: PZ-90.11** (not WGS84). **As-built policy :** GLONASS positions are served
  **raw in PZ-90.11**, in the same `x_m/y_m/z_m` fields as the WGS-84-datum constellations,
  with **no datum field and no Helmert transform anywhere in the pipeline** — matching the
  `docs/OUTPUT.md` contract, which defines no datum marker. This is deliberate: PZ-90.11 has
  been aligned with ITRF to ~cm since 2014, far below broadcast-ephemeris accuracy, so a
  transform would move nothing a feed consumer can resolve. The per-constellation ellipsoid
  *is* correctly selected for geodetic (lat/lon) conversion. The ~cm shrug stops being valid
  exactly one place: the planned RTCM precise-vs-broadcast comparison (`docs/INTEGRITY.md
  §5`), where cm-level matters — a fixed 7-parameter Helmert belongs **there, when that
  lands**, not in the feeds. (An earlier revision of this bullet promised datum notation in
  the output; the contract decided otherwise — this text now records what the code does.)
- **Strings 1–15 (85 bits each, 2 s each; a frame is 15 strings = 30 s; a superframe is 5
  frames = 2.5 min):**
  - **Strings 1–4** — immediate **ephemeris**: broadcast **Cartesian position, velocity, and
    luni-solar acceleration** `(x,y,z, ẋ,ẏ,ż, ẍ,ÿ,z̈)` in PZ-90 at reference time `t_b`, plus
    clock `τ_n, γ_n, Δτ_n`, health `B_n`/`l_n`, `F_T`, `E_n`, `P1–P4`, `M`.
  - **String 5** — time: `τ_c` (GLONASST↔UTC(SU)), `τ_GPS` (GLONASST↔GPST), `N4` (4-year
    interval), `NA`. The `todKnown` gate (only trust the time-of-day once string 5 anchors it)
    is a correctness requirement.
  - **Strings 6–15** — **almanac** (5 satellites × 2 strings): Keplerian-style reduced
    almanac parameters `λ, t_λ, Δi, ΔT, ΔT′, ε, ω, τ, C, M, n` per slot.

- **Rotating-frame coordinates.** An inertial position mislabeled as PZ-90 ECEF
  introduces an Earth-rotation-sized longitude error. A single-instant test can
  miss this, so validation must compare positions at multiple times of day.
  The almanac propagator expresses the ascending node longitude directly in the
  rotating Greenwich frame, cancelling sidereal terms (`docs/MATH.md §3.1`).
  Immediate ephemerides use RK4 integration of the PZ-90 equations of motion,
  including the J₂/C₂₀ oblateness term, and reject zero or timeless states
  (`docs/MATH.md §3`).

- **GLONASS positions.** The svs feed carries `x_m/y_m/z_m` from RK4 ephemeris
  propagation. The almanac feed (`docs/OUTPUT.md §1.4`, metres) carries the
  longer-lived all-SV view. Consumer integration is described in
  `docs/OUTPUT.md §6.1`.

- **L3OC (CDMA, future).** New GLONASS-K satellites add a CDMA L3OC signal (1202.025 MHz) with
  a modern message. Carried-raw (◇) for now; a decoder is a later deliverable.

---

## 6. GNF1 nav message type registry

The `GNF1` wire (transport in `docs/DESIGN.md`) carries typed raw frames.
Its registry covers the constellation-specific navigation messages, augmentation
payloads, and receiver telemetry described below.

**The `(gnssId, sigId) → frame_type` mapping has exactly one authority: `testdata/gnf1_frame_type.tsv`**,
the golden matrix generated from Go's canonical `RawFrame.NavType` (`go/internal/ingest/rawframe.go`).
The tables below are the human-readable registry; the fixture is what the three
implementations are tested against — Go (`TestNavTypeMatchesGolden`), the C feeder
end-to-end through the real binary (`TestNavfeederFrameTypeMatrix`), and the ESP32
(`TestESP32Gnf1FrameTypeMatchesGolden`, also runnable as
`make -C esp32/components/gnf1/test`). They had drifted pairwise before the fixture existed
. **A pair with no shipped, capture-verified decoder maps to `0`, never to its
constellation's family byte** — an unverified label persists a frame that replay will
re-decode through the wrong layout. `frame_type` is forensic
metadata: the collector dispatches decode on `(gnssId, sigId)`, so `0` still decodes.

### 6.1 Raw-nav frame types

This registry reserves identifiers for planned formats as well as implemented
decoders. SBF block numbers describe receiver formats, not live central decoding;
use §1, §2.1 and §2.2 for current coverage.

| # | Name | Constellation / signal | Raw payload | Source |
|---|---|---|---|---|
| 0x10 | `GpsLnav` | GPS L1 C/A LNAV | 300-bit subframe (10×30b) | UBX (0,0) / SBF 4017 |
| 0x11 | `GpsCnav` | GPS L2C/L5 CNAV | 300-bit message | UBX (0,3/4/6/7) / SBF 4018,4019 |
| 0x12 | `GpsCnav2` (reserved/planned) | GPS L1C CNAV-2 | subframe 2 (600b / 1200 symbols) + TOI + sf3 | SBF 4221 |
| 0x20 | `GalInav` | Galileo E1-B / E5b I/NAV (same page layout; complete E1 navigation decode and E5b status-subset decode) | 240-bit page (2×120b half-pages) | UBX (2,0/1/5/6) / SBF 4023 |
| 0x21 | `GalFnav` | Galileo E5a F/NAV | 244-bit page | UBX (2,3/4) / SBF 4022 |
| 0x22 | `GalCnav` | Galileo E6-B C/NAV, the High Accuracy Service | 492-bit page in sixteen words (14 reserved bits, the 448-bit HAS page, CRC-24Q, tail) | UBX (2,8); SBF 4024 planned |
| 0x30 | `BdsD1` | BeiDou B1I and B3I D1 (MEO/IGSO) | 300-bit subframe | UBX (3,0/4) / SBF 4047 |
| 0x31 | `BdsD2` (reserved/planned) | BeiDou B1I D2 (GEO) | 300-bit subframe | raw capture only |
| 0x32 | `BdsCnav1` | BeiDou B1C B-CNAV1 | one subframe per record: subframe 1 as its 72 symbols in three words, subframe 2 as 600 bits in nineteen, subframe 3 as 264 bits in nine | UBX (3,6); SBF 4218 planned |
| 0x33 | `BdsCnav2` | BeiDou B2a B-CNAV2 | 600-symbol frame (288-bit message) | UBX (3,8) / SBF 4219 |
| 0x34 | `BdsCnav3` (reserved/planned) | BeiDou B2b B-CNAV3 | 1000-symbol frame (486-bit message) | SBF 4242 |
| 0x40 | `GloNav` | GLONASS L1OF/L2OF | 85-bit string (+ `k`, slot) | UBX (6,0/2) / SBF 4026 |
| **0x50** | **`QzsLnav`** | **QZSS L1 C/A LNAV** | 300-bit subframe | UBX (5,0) / SBF 4066 |
| **0x51** | **`QzsCnav`** | **QZSS L2C/L5 CNAV** | 300-bit message | UBX (5,4/5/8/9) / SBF 4067,4068 |
| **0x52** | **`QzsCnav2` (reserved/planned)** | **QZSS L1C CNAV-2** | subframe 2 + TOI | raw capture only |
| **0x53** | **`QzsL1s`** | **QZSS L1S SLAS / DC-report** | 250-bit message in eight words | UBX (5,1); SBF 4228 planned |
| **0x54** | **`QzsL6` (reserved/planned)** | **QZSS L6D/L6E CLAS/MADOCA** | 2000-bit frame | SBF transport, decoded header |
| **0x60** | **`NavicNav` (reserved/planned)** | **NavIC L5/S SPS NAV** | 292-bit subframe (post-FEC) | Current L5 records use GNF1 type zero or SBF 4093 |
| **0x61** | **`NavicL1Nav` (reserved/planned)** | **NavIC L1 SPS NAV** | frame (post-FEC) | raw capture only; not emitted as supported |
| 0x70 | `SbasL1` | SBAS L1 C/A | 250-bit block | UBX (1,0) / SBF 4020 |
| 0x71 | `SbasL5` (reserved/planned) | SBAS L5 DFMC | 250-bit block | SBF 4021 |

### 6.2 Telemetry types (receiver/board metadata, not broadcast navigation)

| # | Name | Content |
|---|---|---|
| 0x01 | `ReceptionData` | Body version 2 ([`common/reception_data.h`](../common/reception_data.h)): per satellite C/N₀, elevation, azimuth, pseudorange residual, quality indicator, health and used-in-solution, from UBX-NAV-SAT. Version 1 (C/N₀, elevation, used) remains accepted. Signal identity is not carried: NAV-SAT reports each satellite once |
| 0x02 | `RFData` | raw observables: pseudorange, carrier phase, Doppler, lock-time, cno, validity (UBX-RXM-RAWX). Dual-frequency observable pairs feed the measured-ionosphere cross-check (`docs/MATH.md §7.4`) |
| 0x03 | `ReceiverSolution` | Implemented v1: one navigation epoch of the receiver's own solution — position, velocity and their accuracies, fix state, UTC; clock bias and drift; status and spoofing state (UBX-NAV-PVT, NAV-CLOCK, NAV-STATUS). Private; feeds the station integrity checks. [Wire contract](proposals/STATION-ASSURANCE.md#2-receiver-solution-telemetry-gnf1-type-0x03) |
| 0x04 | `ObserverDetails` | Implemented v1 envelope: uptime, sensors, RTC/ATECC/EEPROM health and identity, spool resources, receiver interference context, firmware version, and reception/received-power assessments in versioned tags; [wire contract](OBSERVER-TELEMETRY.md) |
| 0x05 | `JammingStats` | v1 MON-HW/MON-RF front-end indicators, v2 [receiver security assessments, event history, spectrum and sensitivity](OBSERVER-TELEMETRY.md#x20-rf-evidence) |
| 0x06 | `TimeOffset` | per-GNSS inter-system offsets (GGTO, BGTO, GPS-UTC, …) → `global.json` |
| 0x07 | `RtcmMessage` | forwarded RTCM3 message (ephemeris 1019/1020/1041/1042/1044/1045/1046; SSR 1057-1068) |
| 0x08 | `QzssDcr` | QZSS L1S DC-report (disaster/crisis) — enrichment stream (derived from `QzsL1s`) |
| 0x09 | `NavicText` | NavIC special/regional text message — enrichment stream (derived from `NavicNav`) |

An ESP32 with [upload restrictions](../esp32/docs/PROVISIONING.md#collector-sharing)
can send **ReceptionData v3**. Its header is version `3`, a one-byte mask
and a big-endian 16-bit row count (at most 113). Each row starts with
`gnssId, svId`. The next fields occur in this order.

| Field | When present |
| --- | --- |
| v2 quality, health and used flags | Bit 7 clear (NAV-SAT) |
| C/N₀, unsigned byte | Bit 5 clear |
| Elevation, signed byte, and azimuth, signed big-endian 16-bit | Bit 1 clear |
| Pseudorange residual, signed big-endian 16-bit in tenths of a metre | Bit 2 clear |

No other mask bits are defined. At least one and at most two of bits 1, 2
and 5 must be set. Bit 7 denotes a projected SBF tracking sample and requires
bit 2. These samples and strength-free NAV-SAT rows carry display evidence
only. They do not signal loss of reception. An omitted field takes no bytes.
ObserverDetails tag 30 carries version `1` and the seven-bit upload mask
reported by the observer. The collector treats it as private device status.

Types `0x08`/`0x09` are reserved for *derived* enrichment records synthesized from the raw
L1S/NavIC frames; they are not sent by the feeder, and the collector does not write them
today: the disaster and crisis reports it reads from L1S are served in the `l1s` feed.

### 6.3 Receiver-native records

| # | Name | Content |
|---|---|---|
| 0x80 | `SbfBlock` | One whole Septentrio SBF block, header to padding, on an `sbf` feed only (SBF record format 1, [DESIGN.md §2](DESIGN.md#2-the-gnf1-wire-feeder--collector)). The block's own ID carries its number and revision; `gnssId`, `svId`, `sigId` and `freqId` are zero | They give Japan (disaster alerts) and India
(regional messaging) a visible, distinctive product surface beyond raw positioning — see
`docs/OUTPUT.md`.

---

## 7. Receiver capability awareness (tie-in)

Each observer node is a real receiver with real silicon limits (the `tudorgps` project exists
precisely because a `MON-VER` string does not determine capability — e.g. ZED-F9T-00B is L1+L2,
-10B is L1+L5, same `MOD`). `navlistener` records each node's **capability fingerprint** (which
`(gnssId,sigId)` it actually produces, from `UBX-NAV-SIG` / observed frame types) so the
integrity layer knows **what a node *should* be reporting**: a node whose silicon supports E5a
but which suddenly stops delivering `GalFnav` is a signal (jamming, spoofing, or fault), not
just "quiet." This is the GNSS analogue of `radiolistener`'s per-observer expectations and is
detailed in `docs/INTEGRITY.md §6` (capability plausibility). The fingerprint schema reuses
the `tudorgps` capability-tuple shape (`constellation_support`, `signal_support`) so the two
systems share vocabulary.
