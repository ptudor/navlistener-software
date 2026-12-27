# `gnss/frame` — raw broadcast navigation-frame decoders

**Headline:** this is the package that touches untrusted bytes. Everything else in `gnss` operates
on typed, already-validated structs; `frame` is where a stream of bits that arrived over the air
(or over the network, from a feeder we don't physically control) becomes those structs. Every
length is bounds-checked, every broadcast integrity check is verified rather than assumed, and
every decoder is fuzzed. It starts hardened, on purpose.

---

## Index — what's in this folder

### Shared primitives

| File | What it is |
|---|---|
| `bitreader.go` | `BitReader` — MSB-first, absolute-bit-offset, fully bounds-checked field extraction. `Bits`, `Signed`, `SignMag`, `Concat`, `ConcatSigned`. |
| `crc.go` | CRC-24Q (polynomial 0x1864CFB) in byte-aligned and arbitrary-bit-range forms. Used by GPS/QZSS CNAV, Galileo, BeiDou B-CNAV, NavIC, SBAS, RTCM3. |
| `parity.go` | GPS/QZSS LNAV Hamming parity (IS-GPS-200N §20.3.5), including the D30* data-complement rule. |
| `sow.go` | `sowDelta` — the domain-checked week-ring difference used by every broadcast-adjacency rule. |

### Per-constellation decoders

| File | Signal | Delivery | Integrity check |
|---|---|---|---|
| `gps_lnav.go` | GPS L1 C/A + QZSS L1 C/A LNAV | 10 × 30-bit words | word parity through the receiver's normalisation chain (or as transmitted), TLM preamble, TOW range, subframe id, toe/toc inside the week |
| `gps_cnav.go` | GPS/QZSS L2C·L5 CNAV | 10 × 32-bit words (300 bits) | preamble + CRC-24Q over all 300 bits |
| `galileo_inav.go` | Galileo E1-B I/NAV | 8 × 32-bit words (256-bit page) | page-type flags + CRC-24Q over the reconstructed 196 protected bits + their CRC |
| `galileo_fnav.go` | Galileo E5a F/NAV | 8 × 32-bit words | CRC-24Q over 238 bits |
| `galileo_cnav.go` | Galileo E6-B C/NAV page | 16 × 32-bit words (492-bit page) | CRC-24Q over 486 bits; reserved page ID |
| `galileo_has.go` | Galileo High Accuracy Service message | 1–32 pages of 53 octets | Reed-Solomon recovery from any k pages, field ranges, the closing padding |
| `beidou_d1.go` | BeiDou B1I D1 NAV (MEO/IGSO) | 10 × 30-bit words | BCH(15,11,1) on every code block |
| `beidou_bcnav2.go` | BeiDou B2a B-CNAV2 | 9 × 32-bit words (288 bits) | CRC-24Q |
| `beidou_bcnav1.go` | BeiDou B1C B-CNAV1 | three subframes of 3, 19 and 9 × 32-bit words (72 symbols, 600 and 264 bits) | subframe 1 an exact BCH(21,6) + BCH(51,8) codeword; CRC-24Q on subframes 2 and 3 |
| `beidou_bcnav_blocks.go` | the data blocks B-CNAV1 and B-CNAV2 share | — | field ranges: toe, toc, toa, reserved orbit type |
| `glonass_string.go` | GLONASS L1OF/L2OF strings + almanac | 4 × 32-bit words (85-bit string) | ICD §4.7 Hamming (detect-only) + field range gates |
| `sbas_l1.go` | SBAS L1 C/A | 8 × 32-bit words (250 bits) | CRC-24Q over 250 bits |
| `qzss_l1s.go` | QZSS L1S: SLAS and the disaster reports | 8 × 32-bit words (250 bits) | CRC-24Q over 250 bits, preamble, per-type limits |
| `navic.go` | NavIC L5 SPS | 10 words (292 bits) | CRC-24Q, tail, transmitter PRN, time and idle checks |
| `qzss_l6.go` | QZSS L6D and L6E | 63 words (2000 bits) | Preamble, PRN and all 32 Reed-Solomon syndromes |

### Tests

`primitives_test.go`, `bitreader_test.go`, `bitreader_signed_test.go`, `crc_test.go`,
`gps_lnav_test.go`, `gps_lnav_almanac_test.go`, `gps_cnav_test.go`, `galileo_inav_test.go`,
`galileo_inav_almanac_test.go`, `galileo_has_test.go` (with the ICD's vectors in
`galileo_has_vectors_test.go`), `beidou_d1_test.go`, `beidou_d1_almanac_test.go`,
`beidou_bcnav2_test.go`, `beidou_bcnav2_almanac_test.go`, `beidou_bcnav1_test.go`,
`glonass_string_test.go`, `glonass_almanac_guard_test.go`, `sbas_l1_test.go`,
`qzss_l1s_test.go`, `qzss_l6_test.go`, `navic_test.go`, and `fuzz_test.go`.
The fuzz targets exercise decoders, payloads inside valid frames and the bit primitives.

Imports: the root `gnss` package, `clock`, `kepler`, `glonass`, `physconst`, and `gnsstime`. It is
the top of the module's dependency graph — everything else imports *into* here.

---

## Summary

The job is narrow and the threat model is not. A navigation frame arrives as a handful of 32-bit
words from a receiver, or from a remote feeder over GNF1, or from a federation peer. It may be
truncated, corrupted, mis-tagged, replayed, or deliberately fabricated. The decoders turn it into
a `kepler.Ephemeris` + `clock.Model` (or a `glonass.Ephemeris`), or they return an error. They
never panic, never read out of bounds, and never pair a nil result with a nil error; a frame that
fails its integrity check is rejected outright rather than partially decoded.

Three principles run through every file:

**1. Verify the broadcast integrity check yourself.** Where the ICD defines a CRC, BCH, or
Hamming code, we compute it — including GPS/QZSS LNAV parity, which is verified through the
receiver's deterministic normalisation of the delivered words (explained below) rather than
trusted to the receiver.

**2. Reject out-of-range structural fields at the boundary.** A length-valid frame carrying a
subframe id of 6, a GLONASS string number of 0, a tb index of 120, or an FDMA channel of +9 is
mis-tagged or corrupt. It gets an error, so the caller counts a decode *error* rather than a
decode *success*, and no durable capability evidence is ever recorded off garbage. (This is the
regression fix idiom, applied in five places.)

**3. Never pair frames that don't belong together.** Each constellation has a different way of
saying "these parts are one data set" — IODE/IODC, IODnav, a shared toe, or nothing at all — and
each assembler enforces its own. Splicing across an ephemeris changeover fabricates an orbit that
belongs to no satellite, which then trips a *critical* integrity alert. Fake alerts are as
damaging as missed ones.

The per-constellation field *meanings* are `docs/MATH.md`; the frame *layouts* and the coverage
matrix are `docs/CONSTELLATIONS.md`. This README is about the code.

---

## Details — the shared primitives

### `BitReader`

```go
func NewBitReader(data []byte) *BitReader
func NewBitReaderN(data []byte, nbits int) *BitReader  // nbits clamped to the slice
func (r *BitReader) Len() int
func (r *BitReader) Bits(start, n int) (uint64, error)         // MSB-first, right-aligned
func (r *BitReader) Signed(start, n int) (int64, error)        // two's complement
func (r *BitReader) SignMag(start, n int) (int64, error)       // top bit = sign
func (r *BitReader) Concat(hiStart, hiN, loStart, loN int) (uint64, error)
func (r *BitReader) ConcatSigned(hiStart, hiN, loStart, loN int) (int64, error)
```

MSB-first bit order, because that's what the ICDs specify. Reads are by **absolute bit offset**,
because ICD field maps are naturally expressed that way and translating to a cursor model is just
an extra place to make an off-by-one.

`SignMag` exists because several GLONASS and BeiDou fields are sign-magnitude rather than two's
complement. Decoding a sign-magnitude field as two's complement produces garbage for exactly half
the domain, and it's the kind of error whose output still looks like a number.

**Three hardening fixes worth knowing about, because each one is a class of bug:**

- **regression fix — integer overflow in the bound check.** `start > r.nbits` is checked *before*
  `start + n` is ever computed, and it short-circuits. Without that, an attacker-supplied `start`
  near `math.MaxInt` overflows the signed addition, wraps negative, slips past the bound check,
  and indexes `r.data` out of bounds. Once `start <= r.nbits` is established, `start + n` cannot
  overflow (nbits is a real frame's bit length and n ≤ 64).
- **regression fix — sign extension at n = 63/64.** Sign-extending via `int64(u) - (1<<n)` overflows at
  n = 63, because `1<<63` is `math.MinInt64` and subtracting it from a positive value wraps. The
  shift form `int64(u<<(64-n)) >> (64-n)` is exact for every 1 ≤ n ≤ 64.
- **regression fix — silent truncation in `Concat`.** Go defines a shift by ≥ the operand width as
  yielding 0, not an error. So `hi << 64` silently becomes 0 and the result is just `lo`, with
  `hiN` bits dropped and no signal. `Concat` now rejects any total width > 64 up front, matching
  `Bits`'s own `n > 64` rejection.

### CRC-24Q

```go
func CRC24Q(data []byte) uint32
func CheckCRC24Q(data []byte) bool
func CRC24QBits(data []byte, bitOffset, bitLen int) uint32
func CheckCRC24QBits(data []byte, bitOffset, bitLen int) bool
```

Polynomial 0x1864CFB, init 0, no reflection, MSB-first. Used by GPS/QZSS CNAV, Galileo
I/NAV·F/NAV·C/NAV, BeiDou B-CNAV, NavIC SPS, SBAS, and RTCM3.

The `Check*` functions use the zero-remainder idiom: run the CRC over the message *including* its
own trailing checksum and the result is zero exactly when the checksum is right.

The bit-range variants exist because several ICDs don't put their CRC coverage on a byte
boundary. GPS/QZSS CNAV's 300-bit message has no byte-aligned split at all; SBAS's is 250
bits; Galileo I/NAV's protected region is non-contiguous in the delivered page and has to
be *reconstructed* before checking. `CRC24QBits` deliberately does **not** repeat
`BitReader`'s bounds checks — it's a low-level primitive called only with format constants, after
the frame length has been checked.

### GPS LNAV parity through the receiver's normalisation

```go
func GPSParity(word uint32, d29star, d30star uint32) (data uint32, ok bool)
func StampGPSLNAVParity(words []uint32)
```

`GPSParity` implements IS-GPS-200N §20.3.5 in full for a word as transmitted: each 30-bit word
carries 24 data bits and 6 parity bits computed over those data bits plus the previous word's
last two parity bits (D29*, D30*), and **when D30* is set the 24 data bits are transmitted
complemented** and must be inverted first.

u-blox UBX-RXM-SFRBX — the fleet's source — delivers LNAV words the receiver has already
parity-checked and D30*-normalised, so the naive re-run of the broadcast parity on delivered
words fails (which is why RTKLIB trusts u-blox SFRBX). The normalisation is deterministic,
though: measured on 3 130 of 3 130 words across two independent captures, the receiver
delivers `tx XOR (D30* ? 0x3FFFFFFF : 0)` — the whole word, parity bits included, inverted
when the previous *transmitted* D30 was 1. Carrying the transmitted D29*/D30* through the
subframe (word 1 starts from 0/0, which the ICD guarantees by solving words 2 and 10 to
D29 = D30 = 0) therefore verifies all 60 parity bits of a delivered subframe. `DecodeGPSLNAV`
does exactly that, and also accepts a frame delivered as transmitted (a raw-signal source)
through `GPSParity`'s chain; a frame that verifies under neither is `ErrParity`, which the
collector counts with the other integrity failures. Data bits are still extracted directly
from bits 29..6, so a raw-signal source would additionally need its D30*-complemented data
bits inverted before extraction — not done today, since no such source exists.
`StampGPSLNAVParity` writes the normalised parity into a fixture's words, as
`StampGalileoINAVCRC` does for I/NAV pages. Septentrio's SBF GPSRawCA documents the same
normalised delivery, and a mosaic-G5 capture bears it out: each of its 52 verified
subframes is the u-blox words of the same broadcast bit for bit
(`go/internal/ingest/testdata`).

Every format now verifies its own bit-level check: CRC-24Q, BCH, GLONASS Hamming, or the LNAV
parity above — which matters doubly because push-path frames arrive from remote feeders, not
just a directly-dialed receiver.

### `sowDelta`

```go
func sowDelta(a, b int) (int, bool)  // unexported
```

Wraps `gnsstime.SOWDelta` with a domain check: both inputs must be in [0, 604800). The decoders
don't range-check raw SOW fields, so an out-of-domain value from a corrupt frame must **fail
here** rather than be normalized into an apparently broadcast-adjacent delta. Every adjacency
rule in the package goes through it.

---

## Details — the decoders

### GPS/QZSS L1 C/A LNAV (`gps_lnav.go`)

QZSS L1 C/A shares this path entirely — IS-QZSS defers to IS-GPS-200 for the format, so gnssId 5
decodes here with PRN = svId + 192.

A subframe is 10 words × 30 bits. The 24 data bits of each word are packed contiguously into a
240-bit buffer, then fields are read at `field(word, bit)` offsets translated straight from the
ICD's 1-indexed word/bit notation.

**Validated at decode:** the 0x8B TLM preamble (`ErrBadTLMPreamble`); the HOW TOW count against
its §20.3.3.2 maximum of 100,799 (`errBadTOWCount`, regression fix — a larger count would scale past the
604,800 s week); and the subframe id ∈ 1..5 (`errBadSubframe`, regression fix).

**Decoded:** subframe 1 (WN, URA index, health, IODC, toc, af0/af1/af2, TGD), subframes 2 and 3
(the ephemeris elements, IODE, toe), and from *every* subframe's HOW the **Alert** and
**AntiSpoof** flags. Alert deserves attention: raised means "the signal URA may be
worse than indicated in subframe 1 and the SPS user shall use that SV at his own risk" — one of
the ICD's three §6.4.6.3 marginal conditions and a first-class integrity input, present in all
five subframes.

Also decoded from subframe 2 word 10 : **FitIntervalFlag** (0 = the nominal 4 h
curve-fit interval, 1 = greater — 6–26 h per the Table 20-XII IODC ranges; QZSS redefines the
values, 0 = 2 h, at the same bit position) and **AODO** (5 bits × 900 s; 27900 means "NMCT
unavailable," which is the value QZSS fixes it at).

Subframes 4 and 5: an **almanac page** sets `GPSSubframe.Almanac` (`LNAVAlmanac`, Table 20-VI
fields scaled to SI). Pages are told apart by word 3's data ID and SV ID: data ID 1 with SV ID
1..32 is a GPS almanac, data ID 3 with SV ID 1..10 a QZS almanac (QZSS-PNT-006 Table 4.1.2-2);
dummy SVs (ID 0), QZSS test mode, and the IDs 51..63 used by health, iono/UTC, NMCT and message
pages leave it nil and are not decoded further. A toa past its 602,112 s maximum is
`errBadEpoch`. **`LNAVAlmanac.Ephemeris(id)`** turns it into Kepler elements with `toe = toa`
and every omitted term zero. GPS adds `δi` to i₀ = 0.30 semicircles and enforces the Table
20-VI ranges for e, √A and Ω̇. QZSS adds `Δe` and `δi` to the orbit-type reference of the
SV ID (Table 5.7.1-3, Table 3.2.1-1) and refuses SV IDs with no assigned type. Real captures
in `go/internal/ingest/testdata` pin the layout: almanacs land within 3 km of the same
satellites' broadcast ephemerides.

**A documented trap for library users :** `GPSSubframe.TOW` is the HOW's truncated count ×
6, and per the ICD that is the seconds-of-week at the start of the **next** subframe, not this
one. Timing this frame's epoch means using TOW − 6. No internal consumer reads it today; it's
documented so an external one doesn't mis-time frames by 6 s.

**`AssembleGPS(id, svid, sf1, sf2, sf3)`** requires the IODE of subframes 2 and 3 to agree *and*
to equal the low 8 bits of subframe 1's IODC — the LNAV data-set consistency rule
(§20.3.4.4). It also asserts the arguments are actually in slots 1/2/3 (`ErrWrongMsgType`). The
IODE/IODC failure returns a locally-constructed error, not the shared `errIODMismatch` sentinel
the other assemblers use.

### GPS/QZSS L2C·L5 CNAV (`gps_cnav.go`)

Each 300-bit CNAV message arrives as one 10-word SFRBX packed MSB-first across full 32-bit words.
Both the preamble (`ErrBadPreamble`) and CRC-24Q over all 300 bits (`ErrBadCRC`) are verified
here.

Unlike LNAV, CNAV uses the **ΔA parameterization**: A = A_ref + ΔA, plus rate terms Ȧ and Δṅ₀.
A_ref differs by constellation — 26,559,710 m for GPS, 42,164,200 m for QZSS
(QZSS-PNT-006 §5.6.2 Table 5.6.2-2). The MT11 reference nodal rate is *not* redefined — the same
QZSS table lists Ω̇_REF = −2.6×10⁻⁹ semicircles/s, identical to GPS's — so GPS and QZSS
intentionally share `cnavOmgD = −2.6e-9 semicircles/s`.

Ephemeris is split across **MT10** (Ephemeris 1) and **MT11** (Ephemeris 2); the clock is in
**MT30–37**.

**Message-10-only integrity fields** : WN (13 bits — note this is *not* LNAV's 10-bit
field), the 3-bit L1/L2/L5 health, and URA_ED. **URA_ED is signed** two's complement, +15..−16
(§30.3.3.1.1.4) — decoding it unsigned mis-reads over half the domain, e.g. `11111` as 31 instead
of −1, and negative URA_ED (URA < 2.4 m) is routine for modern SVs. That was regression fix.

**Message-30-only** : TGD — 13 bits at 2⁻³⁵, **wider and differently scaled than LNAV's
8-bit TGD**, so do not assume they're the same field — plus the four ISCs (L1CA, L2C, L5I5,
L5Q5). None of the ISCs is applied automatically: which one applies is signal-pair-specific
(§30.3.3.3.1.1), so folding one into the generic clock polynomial would be wrong for every signal
that doesn't use it.

Settled and recorded so it isn't re-litigated : **neither IS-GPS-200N nor IS-GPS-705J
defines any "not available" sentinel bit-string for TGD or the ISCs.** The remembered
`1000000000000` (−4096) sentinel does not exist in the in-force editions. The raw two's-complement
decode is correct as-is and performs no sentinel screening.

The **Alert** flag is ICD bit 38 — the single bit between TOW (ending at 37) and MT10's
WN (starting at 39) — and rides every CNAV message type.

**`AssembleGPSCNAV(id, svid, m10, m11, mClk)`** enforces three things:

- **PRN match**. The header PRN is the SV discriminator; **toe equality deliberately is
  not.** The control segment routinely uploads batches of SVs sharing one toe, so SV A's MT10
  would pair with SV B's MT11 through a toe-only gate and assemble a cross-SV chimera. For GPS
  the 6-bit field is the PRN; for QZSS it carries the 6 LSBs of PRN 193–202, i.e. 1–10 — exactly
  this library's svid convention.
- **Shared toe** between MT10 and MT11.
- **Clock coherence**. §30.3.4.4 says "the toe shall be equal to the toc of the same CNAV
  CEI data set," so the clock attaches only when the cached MT30–37 carries this SV's PRN *and*
  its Toc matches. A returned `clkOK bool` distinguishes "no, wrong-SV, or stale clock" from a
  real one — necessary because a zero `clock.Model` (af0 = 0, Toc = 0) is otherwise
  indistinguishable from a decoded one. A wrong-SV or stale clock is dropped, not an assembly
  error: the ephemeris pair itself is still coherent.

### Galileo E1-B I/NAV (`galileo_inav.go`)

Each I/NAV nominal page arrives as 8 words = 256 bits: the even page part (words 0–3) then the
odd part (words 4–7), each beginning with Even/Odd(1) + PageType(1). The 128-bit nav word is the
even part's 112 data bits followed by the odd part's 16 — and since fields like √A straddle that
join, the content must be made contiguous before reading.

**Checks before any field is trusted:**

- **regression fix — page pairing.** Even-part bit 0 must be 0, odd-part bit 0 must be 1, and the
  two Page Type bits must agree. A mismatch is `ErrGalileoPagePair`, never operational evidence.
- **regression fix — CRC-24Q.** The protected message is non-contiguous in the delivered pair
  (even flags + 112 data, then odd flags + 16 data + 64 auxiliary/reserved, then the 24-bit CRC),
  so `galileoINAVCRCMessage` reconstructs the 196 protected bits followed by the transmitted CRC
  and the standard zero-remainder check runs over that 220-bit message. Nominal pages use a
  vertical same-frequency pair; alert pages use the combined E5b/E1 horizontal pair defined by
  the ICD, but the protected bit layout is the same.
- **regression fix — page type after integrity.** Page Type 1 is classified as
  `ErrGalileoAlertPage` only after pairing and CRC validation. Its fields are reserved rather than
  a navigation word, so the state layer records the live alert-page observation independently and
  never derives health from its payload. Page Type 0 continues to normal word decoding.

**Word types decoded:** 1–3 (ephemeris elements + SISA), 4 (Cic/Cis + the clock polynomial), 5
(BGDs, health, DVS, GST week/TOW), 7–10 (almanacs), and 10 (the GST-GPS conversion parameters).

Word 5 carries subtleties worth naming:

- **Bit 67 is E5b health; bit 69 is E1-B health.** Confusing them was regression fix. `E5bSHS` is a
  *separate field*, never folded into `Health`, so the `@0` entry's served health stays E1-B's
  own. A nice consequence: E5b health visibility needs no E5b-I dispatch at all.
- **WN is 12 bits and TOW is 20, both plain integer counts** (Table 69, scale factor 1) — never
  scaled like GPS's ×6 TOW. The 12-bit GST week must never be confused with GPS's 10-bit
  WN; it lives only on this Galileo-specific struct.
- **The clock's TGD is BGD(E1,E5b), not BGD(E1,E5a)**. I/NAV is the (E1,E5b) clock
  (Table 71). Both BGDs are decoded so each clock can pick its own pair.

**Word 10's GGTO** carries A0G/A1G/t0G/WN0G for Δt = t_Galileo − t_GPS. §5.1.8's
withdrawal sentinel — all four parameters all-ones — is checked on the **raw** patterns before
scaling, because all-ones is a legal −1 for A0G or A1G *alone*; only the four-field conjunction
is the sentinel. The leading almanac fields of word 10 (and their health bits at 82/84) describe
the almanac *subject* satellite SVID3, not the transmitter, so they go only into `Almanac`;
folding those into the transmitting SV's state would be exactly the cross-SV chimera the regression fix
family guards against.

**Almanacs (word types 7–10)** carry three satellites per batch, each split across two consecutive
almanac words at different points (Tables 48–51): SVID1 over words 7+8, SVID2 over 8+9, SVID3 over
9+10. `GalileoINAV.Almanac` holds a word's halves; **`CompleteGalileoAlmanac(first, second)`**
joins word types n and n+1 of one batch (IODa), takes t0a/WNa from word 7 or 9, applies the
nominal 29 600 km semi-major axis and 56° inclination (Table 1), and refuses unused entries
(SVID 0, `errUnusedAlmanac`) and reserved SVIDs above 36. The caller must supply two consecutive
almanac words from one transmitter; the collector joins only a relay's adjacent words within a
minute. A t0a past the week is `errBadEpoch`. Real E1-B captures pin the layout: completed
almanacs land within about 3 km of the same satellites' broadcast ephemerides.

**OSNMA** : the 40-bit protocol-data field rides every nominal page's odd part (bits
146..185) regardless of word type, and it *is* CRC-protected so it arrives integrity-checked.
Dummy words (type 63) are excluded — the OSNMA ICD directs that their OSNMA field be discarded —
and alert pages never get here because they return the explicit alert-page result after CRC validation.
Today's consumer distinguishes recent nonzero protocol data, recent all-zero fields, and stale
reception; none is an authentication result. TESLA/Merkle verification is a documented later phase.

**`AssembleGalileo(svid, w1, w2, w3, w4, w5)`** requires matching IODnav across words 1–4. `w5`
is nil-tolerant and deliberately *not* part of the IODnav-matched set — BGD lives outside the
covered data set — and when present it contributes the clock's TGD.

**A deliberate non-check, recorded so it isn't "fixed"** : t0G is 8 bits × 3600 s, so it
reaches 918,000 s and raw values 168–255 name an epoch beyond the 604,800 s week. That is **not**
rejected or clamped, because Table 76 specifies t0G by bits/scale/unit alone — no range column,
no stated restriction — and §5.1.8 defines exactly one GGTO sentinel. Inventing a tighter bound
would be precisely the "spec value from memory" this repo forbids. The numeric exposure is
negligible: worst case ~0.28 µs on the served `gps_offset_ns`.

### Galileo E5a F/NAV (`galileo_fnav.go`)

The same ephemeris as I/NAV, on a different signal — which is exactly why it's worth decoding:
comparing the two independently-decoded positions is a cross-signal integrity check.

Delivered as 8 words; CRC-24Q covers bits 0–237 (214 protected bits + the 24-bit checksum,
§4.2.2.3). Page 1 is the clock, SISA, E5a health/DVS, GST week/TOW, and BGD(E1,E5a); pages 2/3
are the ephemeris; page 4 is Cic/Cis plus the GST-UTC and GST-GPS blocks.

Every field offset here was pinned by decoding the same SV through the already-validated I/NAV
path and matching raw values bit-for-bit — and `TestRealGalileoFNAVAgreesWithINAV` (in the
daemon's ingest tests) requires the F/NAV position to agree with I/NAV to within 5 m, across at
least three SVs of the capture.

**The group-delay scaling is applied here, and only here**. `clock.Model.TGD`'s contract
is "group delay for the tracked signal, already scaled." The tracked signal on this path is E5a —
the **f2** user of the (E1,E5a) clock pair — so Eq. 19 applies and the assembled clock carries
BGD × `clock.E5aGroupDelayFactor`. (The I/NAV path's tracked E1 is the f1 user, Eq. 18, unscaled.)
The struct's `BGDE1E5a` field keeps the *unscaled* broadcast value for consumers who need the raw
parameter. Before this was fixed the field shipped 0, silently biasing the `@3` clock by the whole
group delay and arming the I/NAV-vs-F/NAV comparison with a built-in false offset.

`ClockTGD()` exposes the already-scaled value so the state layer can do a freshest-wins TGD fold
without re-assembling and without re-deriving the Eq. 19 policy that belongs in this decoder.

**Note the field-order difference from I/NAV:** F/NAV's Table 33 transmits **t0G before A0G**,
where I/NAV's Table 51 does the opposite. Same GGTO semantics, different layout.

Still undecoded and honestly so: the NeQuick ai0/ai1/ai2 coefficients (no NeQuick model exists in
`gnss/iono` yet) and the GST-UTC block (the standing regression fix broadcast-UTC work).

### Galileo E6-B C/NAV and the High Accuracy Service (`galileo_cnav.go`, `galileo_has.go`)

E6-B does not carry a navigation message about its own satellite. It carries the High Accuracy
Service (GAL-HAS-SIS-ICD 1.0): corrections to the broadcast orbits and clocks of GPS and Galileo
and biases for their signals. Decoding it is three steps, each its own function, because the
unit changes at each one.

**A page.** `DecodeGalileoCNAV(words)` takes the sixteen words of one one-second page: 14
reserved bits, a 24-bit header, a 424-bit encoded page, CRC-24Q, six tail bits and word padding.
The checksum covers the first 462 bits (§2.3.3), so it runs over bits 0–485. The header gives
the HAS Status, the message type, a five-bit message ID, the message's size in pages and this
page's ID. The header `0xAF3BC3` is a dummy page from a satellite with nothing to relay, and
is returned as `Dummy` with no other field. Page ID 0 is reserved and is `ErrHASReserved`.
The layout was taken from the ICD's own sample page, which Annex C prints in the same sixteen
words, and from pages a ZED-X20P delivered.

**A message.** A message of k pages is coded column by column with a systematic Reed-Solomon
code RS(255,32,224) over GF(256): its k rows become 255, and the satellites share those rows so
that a receiver hearing several of them completes the message sooner. Any k different rows
recover it. `RecoverHASMessage(size, pages)` solves the k×k system the received rows form
(§6.4). The generator matrix is computed from the generator polynomial at start-up and is not
vendored: `TestHASGeneratorMatchesICD` checks it against Table 42 and against the SHA-256 of
the matrix the ICD attaches as Annex B.

The code corrects erasures, not errors. Given a row of some other message it returns a wrong
message without complaint, and a message ID is five bits that come round again within minutes.
Keeping the pages of two messages apart is therefore the caller's job (the collector does it
per station and by reception time), and two checks catch what slips through:
`EncodeHASPage(message, id)` gives the row a recovered message encodes to, so every further page
of that message can be compared with it, and the parser's padding rule below. Rows k+1 to 32 are
the zero fill of the code's information vector. They are never transmitted and are refused.

**The content.** `ParseHASMessage(message, known)` reads Message Type 1: a 32-bit header (time
of hour, six block flags, Mask ID, IOD Set ID) and whichever of the mask, orbit, full clock,
clock subset, code bias and phase bias blocks the flags announce (§5). Every block after the
mask is a list whose length and meaning come from the mask, and most messages do not carry
one: they name it by its Mask ID. The caller passes the mask it holds under that ID, and a
message that needs one it was not given returns `ErrHASMaskUnknown`, which is not a fault in
the message. `ParseHASHeader` reads the header alone, to find which mask to look up.

- **The values that are not values.** A correction field at its most negative value means
  "data not available", and a clock correction at its most positive means "the satellite shall
  not be used" (Tables 25, 31, 37, 40). They are returned as states (`Available`,
  `HASClockNotAvailable`, `HASClockDoNotUse`), never as the −10.24 m they would scale to.
- **The clock multiplier.** A clock correction is the 13-bit field times 0.0025 m times a
  per-constellation multiplier of 1 to 4 (Table 29). `Correction` has it applied. Annex D
  prints the values before the multiplier, and its GPS multiplier is 3.
- **Only GPS and Galileo.** The other constellation IDs are reserved, and the length of a
  reserved constellation's reference issue of data is not defined, so a mask naming one cannot
  be used to find any later field. The message is `ErrHASMessage`.
- **The padding is a check.** A message is filled to whole pages with `0101…` (§4). When none
  of the four reserved flags is set, everything after the last block must be that pattern. A
  message read against a mask of another size ends in the wrong place and fails here; it is the
  only thing that tells a correctly recovered message read with the wrong mask from a good one.
  A reserved flag announces content a later issue may define, and then the rest is not checked.

Both worked examples of Annex D decode to the published values (`TestParseHASMessageICDExample1`
and `2`), and `TestHASCapturedPages` runs 62 pages captured over 36 seconds from three
satellites: an eleven-page mask and orbit message relayed by two of them, the clock messages
around it, and nine further pages that each match the recovered message.

### BeiDou B1I D1 NAV (`beidou_d1.go`)

For MEO/IGSO satellites. Each 300-bit subframe arrives as 10 × 30-bit words with the BCH(15,11,1)
parity in the low bits — four bits in word 1, eight bits (two de-interleaved blocks) in words
2–10. **Every code block is verified** (`ErrBadBCH`) before the 224-bit information stream is
assembled.

FraID must be 1..5 (`errBadFraID`, regression fix). FraID 1 is clock + Klobuchar; 2 and 3 are the
ephemeris halves; 4 and 5 carry almanacs, health, time offsets and WNa.

**Almanac pages** (Figure 5-11-1, Table 5-14) set `BeiDouSubframe.Almanac`. Subframe 4 page n
describes SV n and subframe 5 pages 1–6 SVs 25–30 (§5.2.4.13); these basic pages also carry
**AmEpID** (`HasAmEpID`). Subframe 5 pages 11–23 are **expanded** pages, almanacs only when the
broadcasting satellite's AmEpID is "11"; `ResolveExpanded(amEpID)` applies Table 5-13 (AmID
01/10/11 → SV 31–43, 44–56, 57–63) and refuses reserved combinations. A reserved page is never
range-checked at decode, so it cannot fail the frame. An all-zero entry (√A = 0) is unused.
Inactive expanded slots have also been observed carrying a repeated non-zero fill pattern. D1
almanacs are exposed only when their semi-major axis is within a generous bound of the BDS MEO
or IGSO/GEO reference shells (B1I §3.1; B2a Table 7-8); GEO PRNs must use the latter shell.
Subframe 5 page 8 sets `HasAlmanacRef` and supplies the set's eight-bit BDT week (`AlmanacWN`)
and toa (`AlmanacToa`), allowing callers to recover an absolute reference instant.
**`BeiDouD1Almanac.Ephemeris()`** uses i₀ = 0.30π, or 0 for a GEO by the `kepler.IsBeiDouGEO`
list, and sets `Almanac` so GEOs skip the ephemeris-only rotation (Table 5-15). D1 almanacs carry
toa on each orbit page and one week for the set on page 8. Real B1I captures pin the layout: the
GEO C05 lands within 0.2° of its 58.75°E slot.

Three layout quirks that will trip you up if you assume GPS shapes:

- **Crc/Crs use 2⁻⁶, not GPS's 2⁻⁵.**
- **Subframe 1 broadcasts a2 *before* a0 and a1** (a2@162, a0@173, a1@197), and the **Klobuchar
  α/β set rides subframe 1** (@98–161) rather than subframe 4 as in GPS.
- In subframe 3, **IDOT sits between Cis and Ω0** — the word-split fields are contiguous once
  parity is stripped, which is not the order a GPS reader expects.

`toe` is 17 bits split across subframes 2 (2 MSB) and 3 (15 LSB).

**`AssembleBeiDou(svid, sf1, sf2, sf3)`** asserts the arguments really are subframes 1/2/3
(`ErrWrongMsgType` — a transposed call whose SOWs still march +6/+6 passes the timing rule, so
slot identity rides FraID), then applies the adjacency rule : D1 carries **no IOD-style
pairing tag at all** — no IODE, no IODC, no IODnav. Broadcast adjacency is the only
valid rule, so sf1/sf2/sf3 must each be exactly 6 s apart within one 30 s D1 frame. Without it, a
stale sf2 (say, from before an hourly changeover after a subframe-2 loss) pairs with a fresh
sf1/sf3 — and since toe is *split across sf2 and sf3*, that splices a toe belonging to neither,
fabricating a garbage ephemeris that then sails through the toe-based IOD gate downstream and
fires a false **critical** orbit-disco event. The delta wraps mod 604800 so the one
legitimate frame per week straddling the BDT rollover (604794 → 0 → 6) still assembles.

### BeiDou B2a B-CNAV2 (`beidou_bcnav2.go`)

The satellite LDPC(96,48)-encodes a 288-bit message to 576 symbols; the u-blox receiver decodes
the LDPC and delivers exactly the 288 information bits as one 9-word SFRBX. CRC-24Q over the
whole block; a failing frame is rejected, never partially decoded.

Like GPS CNAV it uses ΔA with rate terms: A(tk) = A_ref + ΔA + Ȧ·tk, n = n₀ + Δn₀ + ½Δṅ₀·tk.
A_ref depends on the broadcast **SatType** (Table 7-8): 27,906,100 m for MEO, 42,162,200 m for
IGSO/GEO. SatType 0 is reserved and rejected (`errBadSatType`).

Ephemeris splits across **MT10/MT11**; **MT30** carries clock + group delays + the nine BDGIM
ionosphere coefficients; **MT34** carries clock + the BDT-UTC parameter set; **MT40** carries the
midi almanac plus accuracy indices.

- **MT40's midi almanac** (`BeiDouBCNAV2.Almanac`, Table 7-13) describes the satellite PRNa,
  not the transmitter, and carries its own 13-bit week and SatType, so it needs no outside
  reference. PRNa 0 carries none; a toa past 602,112 s is `errBadEpoch`.
  **`BeiDouMidiAlmanac.Ephemeris()`** uses i₀ = 0.30π for IGSO/MEO and 0 for GEO, sets
  `kepler.Ephemeris.Almanac` so a GEO almanac skips the ephemeris-only GEO rotation
  (Table 7-15), and refuses the reserved SatType. Real B2a captures pin the layout: midi
  almanacs three days from toa land within 17 km of the same satellites' D1 ephemerides.

- **MT34's BDT-UTC block** decodes into a `clock.UTCParams` including the A2 drift-rate
  term. ΔtLS/ΔtLSF are the BDT-**UTC** leap counts; BDT itself is leap-free.
- **SISAI indices** are decoded **raw and deliberately never converted to metres**,
  because ICD v1.0 defines only the bit layout — "the specific definitions … will be published in
  a future update of this ICD," verbatim. There is no index→metres table to transcribe, so
  inventing one would be a fabricated constant.
- **BDGIM α5 carries a negative scale** (−2⁻³) while the others are +2⁻³. That's the ICD's
  Table 7-10, not a typo.

**`AssembleBeiDouBCNAV2(svid, m10, m11, mClk)`**: MT11 carries no IODE, so pairing is validated by
broadcast adjacency (within one 3 s frame, wrapped mod 604800). The clock is treated differently
on purpose : a **stale mClk does not fail the assembly**, it's just dropped — an ephemeris
update must not be blocked forever because this SV's MT30/34 stopped decoding. `clkOK` reports
whether a fresh clock actually attached, and when it's false the caller must not serve the
returned zero model, difference it for a time-disco, or latch its IODC as applied.

**The TGD is TGD_B2ap + ISC_B2ad**, per §7.6.2 eq. 7-5, because the tracked signal is
the B2a **data** component (B-CNAV2 is itself carried on B2a-data; u-blox delivers it as sigId 8).
TGD_B2ap alone is eq. 7-4, the *pilot* component's correction — wrong for this stream by
ISC_B2ad, which is ns-scale, the same order as the 2.5 ns time-disco threshold.

Group delays ride MT30 only. MT34 is a complete clock polynomial with no group-delay field.

### BeiDou B1C B-CNAV1 (`beidou_bcnav1.go`, `beidou_bcnav_blocks.go`)

The collector also accepts Septentrio BDSRawB1C (4218). Each block carries one full frame.
The collector verifies the BCH satellite identity, then extracts each systematic LDPC data
portion whose receiver CRC flag passed and verifies its broadcast CRC.

A B-CNAV1 frame lasts 18 s and has three subframes (BDS-SIS-B1C-1.0 Figure 6-1). A u-blox
receiver delivers each as its own SFRBX on the data component (sigId 6), told apart by
length alone, and `DecodeBeiDouBCNAV1(words)` chooses by the number of words:

- **Subframe 1, three words**: the 72 symbols as broadcast, BCH(21,6) of the PRN then
  BCH(51,8) of the seconds of hour. Table 6-1 gives each code a polynomial of degree k, and
  Figure 6-2 a k-stage register: a codeword is the k information bits followed by the
  sequence the register generates from them. The decoder accepts only an exact codeword
  (`ErrBadBCH` otherwise) and corrects nothing. Every subframe 1 of the capture is one.
- **Subframe 2, nineteen words**: 600 bits, CRC-24Q over the first 576. The week, the hour of
  week, IODC and IODE, then one complete ephemeris and clock set and three group delays.
  Nothing is assembled across messages. **`Ephemeris(svid)`** returns the set; its clock's
  TGD is **TGD_B1Cp + ISC_B1Cd**, eq. 7-5, the data component's correction.
- **Subframe 3, nine words**: 264 bits, CRC-24Q over the first 240. One page: its type, the
  health and the B1C integrity flags, then by page the accuracy indices (raw, as in
  B-CNAV2), the BDGIM coefficients and BDT-UTC offset (page 1) or a midi almanac (page 4).
  The reduced almanacs of page 2 and the earth orientation and BDT-GNSS offset parameters
  of page 3 are not decoded.

The bits after the last message bit of subframes 2 and 3 are the receiver's and are
ignored. Subframes 2 and 3 carry no satellite identity: the caller attributes them by the
receiver's satellite number, as it does a GPS LNAV subframe, and checks subframe 1's PRN
against it.

**Page types the ICD does not define are on the air.** The capture holds a page type 60.
Such a page passes its CRC, so it was received, and `Defined()` is false: it is returned
with its page type and nothing else, because reading flags from an undefined layout would
invent them.

**The blocks are B-CNAV2's.** Ephemeris I and II, the clock, the BDGIM coefficients, the
BDT-UTC offset and the midi almanac have the same bit allocations and scale factors in both
ICDs, so one set of readers in `beidou_bcnav_blocks.go` serves both decoders, each passing
the offset of the block in its message. A satellite also sends the same values in both: in
40 minutes of one receiver's B1C and B2a frames every B-CNAV1 ephemeris, clock and group
delay equalled the B-CNAV2 set with the same IODE bit for bit, which
`TestBCNAV1AgreesWithBCNAV2` holds for two satellites. No IGSO or GEO satellite is in the
capture: the 42,162,200 m reference axis is tested with a built frame.

`EncodeBeiDouBCNAV1Subframe1(prn, soh)` builds a subframe 1 for tests.

### GLONASS strings and almanac (`glonass_string.go`)

Each 85-bit string arrives as 4 words = a 128-bit block. The mapping is **block bit = 85 − (ICD
bit number)** — so an ICD field spanning bits [lo..hi] is read at block offset 85−hi with width
hi−lo+1. Every offset in the file is pre-computed that way, and the arithmetic is shown in the
comment beside each one.

**GLONASS fields are sign-magnitude, not two's complement** — `SignMag`, not `Signed`.

**The §4.7 Hamming check is verified** (regression fix, `ErrGLONASSHamming`) before any field is trusted:
seven check equations C1..C7 plus the whole-string parity CΣ, all of which must be zero.

**It is detection-only, by deliberate decision**. §4.7 rule (b) additionally defines
single-bit-error *correction* from the syndrome, and the machinery here computes everything
correction would need. It was considered and declined: an (8,4)-class check cannot distinguish a
correctable single-bit error from a miscorrectable multi-bit one, and for an integrity monitor a
silently miscorrected string trusted into live state is strictly worse than a dropped one that
re-broadcasts within 30 s (immediate data) or 2.5 min (almanac). The cost is a slightly elevated
reject rate on noisy links, visible per source via the `nav_crc_fail` metric. Implement rule (b)
only if a real feeder shows meaningful loss — and then only with a corrected-vs-rejected split.

Because the Hamming code is 8-bit detect-only rather than a strong CRC, three **range gates** back
it up:

| Gate | Rule | Why |
|---|---|---|
| `errBadStringNum` | string number ∈ 1..15 | regression fix — a mis-tagged block. |
| `errBadTb` | tb index ∈ 1..95 | regression fix — the 7-bit codespace (0..127 ≈ 31.75 h) exceeds a day, but Table 4.5 bounds the effective range to 15…1425 min. An out-of-range tb decodes to a garbage epoch that `EphAgeDay`'s single ±43,200 s wrap then aliases *back into* an in-domain RK4 interval, defeating the regression fix domain guard and silently mis-epoching the served position. |
| `errBadFreqCh` | FDMA channel k ∈ [−7, +6] | regression fix — the post-2005 frequency plan. HnA values 7..24 encode no valid channel at all. Corrupt identity metadata would otherwise ride into FDMA frequency math and federation wire records. |

**Positional field gating :** strings 1–3 share coordinate/velocity/acceleration field
positions, but for strings 4–15 those same bit spans hold entirely different fields. The reads are
gated on m ∈ 1..3, so an external library consumer decoding a string 4 doesn't get
plausible-looking garbage in `Coord`/`Vel`/`Accel` with no error. In-repo callers were already
safe; the exported struct doc promises those are the axis component, so honor it.

**Health is not a boolean, and the raw field over-flags**. Only the MSB of string 2's
3-bit Bn word is the malfunction flag — the ICD says user equipment "does not consider both second
and third bits of this word." So the natural `Health != 0` test flags a healthy SV on a benign low
bit. **Call `Unhealthy()`**, which checks Bn's MSB and the ℓn fast flag together.

**ℓn** is the GLONASS-M low-latency self-flag, present on strings 3, 5, 7, 9, 11, 13, 15
— 7 of the 15 strings refresh it. It exists precisely to cut the onboard malfunction-to-flag delay
from ≤1 min (Bn) to ≤10 s. On a legacy-GLONASS message the position is reserved; callers should
still treat a set bit as a malfunction, because the conservative failure is a spurious not-ok
worth investigating, never a silent wrong OK.

**Almanac decoding** (`DecodeGLONASSAlmanac`) assembles one satellite from its two-string pair —
first ∈ {6,8,10,12,14}, second must be first+1 — plus the frame's NA day number from string 5
(`DecodeGLONASSFrameNA`). Angles convert from semicircles to radians; the result is a
`glonass.Almanac` ready for the analytic propagator.

**`AssembleGLONASS(slot, freqID, s1, s2, s3, s4)`** asserts the string numbers are really 1/2/3
(regression fix, defense-in-depth against a mis-wired caller silently combining x/y/z from the wrong
strings), validates freqID ∈ 0..13, and takes `s4` nil-tolerantly : when present it must
really be a string 4, and contributes τn/Δτn and `ClockKnown = true`; without it, the ephemeris
assembles clockless, which is fine because position math needs none of those terms (γn rides
string 3 either way).

regression fix also *decoded* two long-ignored words that had a consumer waiting: string 1's **P1** (the
raw 2-bit tb-update-interval flag, the broadcast input to any adaptive validity window over tb)
and string 4's **En** (the SV-declared age of the immediate data in whole days — a large En at a
fresh tb is an upload anomaly).

**Deliberate deferrals, documented rather than forgotten** : tk (string 1 — a tk-vs-tb
plausibility gate), P2, P4, M (satellite type), n (the broadcast slot number, which would enable
svId-vs-n cross-checks), and FT (accuracy, tracked as regression fix). Each is broadcast in a string this
decoder already parses and each awaits a concrete consumer.

### SBAS L1 (`sbas_l1.go`)

250-bit messages delivered as 8 words: an 8-bit preamble (one of 0x53/0x9A/0xC6, cycling), a 6-bit
message type, a 212-bit body, and a 24-bit CRC.

**The CRC is checked** over the 250 bits — not byte-aligned, hence `CRC24QBits`. That fix
mattered more than it sounds: a single corrupted bit flipping the 6-bit type field to 0 fabricated
a "do not use for safety applications" alarm — the exact event this feed exists to report.
`TestDecodeSBASL1FabricatedDoNotUseNowRejected` is that regression.

Note the preamble is reported as a `PreambleOK` **flag**, not an error — it cycles across three
values and a single message can't tell you where in the cycle it is.

Correction bodies (fast/long/iono) aren't decoded; they're augmentation payloads, and this feed
tracks message type per GEO and flags MT 0.

`SBASProvider(prn)` maps PRN to augmentation system. Two assignments carry explicit warnings
: **PRN 124 was reassigned from EGNOS to SouthPAN in April 2024** — do not move it back —
and PRN 120 is EGNOS's last holder of that code.

### QZSS L1S (`qzss_l1s.go`)

L1S uses the SBAS block format: 250 bits in 8 words, an 8-bit preamble, a 6-bit type, a
212-bit data field and a CRC-24Q. `DecodeQZSSL1S(words)` checks the CRC and then the
preamble, here an error (`ErrBadPreamble`) because nothing else of a message with another
first byte is trusted. It returns the type, the data field, and for the types it reads:

- **47, monitoring stations**: up to five of code, latitude, longitude and height. Code 63 is
  an empty slot. Longitude is sent as an offset from 115° east and height from −100 m.
- **48, PRN mask**: the issue number IODP and the satellites augmented, in the order every
  type 49 and 50 with that IODP refers to them. More than 23 is `ErrL1SMessage`.
- **49, issue numbers**: 23 selection bits and the IODE each selected satellite's corrections
  apply to. The numbers belong to the set bits in order (ICD §4.1.2.8 (3)).
- **50, corrections**: one station's pseudorange corrections, 0.04 m each, for the selected
  satellites in order. −81.92 m means do not use the satellite. More than 14 selected is
  `ErrL1SMessage`: a message holds no more.
- **51, satellite health**: the satellites flagged unhealthy, in the mask's layout.
- **43, disaster and crisis report.** The header gives the classification, category, UTC issue
  time, information type and version. `ReportBody()` decodes all twelve JMA category layouts
  for wire version 1. It returns place names, warnings, quantities and the areas they apply
  to, including 40-bit river codes. Unknown values keep their broadcast codes. [DCR specification](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-dcr-017.pdf)
- **44, extended disaster and crisis report.** `DCXDesignation()` reads the satellite status,
  including on MT44 NULL. `DCXMessage()` decodes the common alert, instruction library,
  target geometry and applicable Japanese extension. The foreign organization-specific
  extension is available as raw bits. `IsDCXNull()` tests the complete idle-message pattern.
  [DCX specification](https://qzss.go.jp/en/technical/download/pdf/ps-is-qzss/is-qzss-dcx-004.pdf)

`ReportContent()` gives the deduplication key within a message type. It masks the six
reserved bits for both services and the ten designation bits for DCX. `Data` preserves the
entire 212-bit field. Both report accessors decode on demand.

A mask or health satellite is a `SLASSatellite`: the constellation and the receiver's
satellite number, so a QZSS PRN of 193 to 201 is 1 to 9. `SLASStationName(code)` names the
thirteen stations of the ICD's Table 4.1.2-4.

Checked on 40 minutes of one receiver's frames, 2,384 messages of types 43, 44 and 47 to
50 from one satellite. The thirteen stations decode to the table's coordinates, and each
type 49 issue number is the IODE of the LNAV ephemeris the same receiver decoded from that
satellite (312 comparisons). Every satellite of those masks was selected, so the capture
does not tell "the numbers follow the set bits" from "one number per mask position": that
rule is the ICD's text. No type 0, 51 or 63 was captured.

### QZSS L6 and NavIC L5

`DecodeQZSSL6` checks the corrected message including the 32 parity octets. It
converts the dual-basis symbols from IS-QZSS-L6-008 §4.1.3 before evaluating
the codeword at each root. The header identifies the channel, satellite,
service, subframe boundary and service alert. For a supported Compact SSR
message starting at that boundary, it reads the first header and any complete
subtype 1 mask. It does not assemble or apply multi-page corrections.

An independent replay used the [QZSS Strategy Office CLAS data](https://github.com/QZSS-Strategy-Office/claslib/tree/main/data).
All 10,800 pages of `2023044J.l6d`, `2023044J.l6e` and `2025157U_ch1.l6`
passed the preamble and parity checks. The two L6D files yielded 240 complete
mask messages. Files with missing parity cannot be used for this check.

`DecodeNavICL5` takes ten MSB-first words from SBF 4093 or ZED-X20P RXM-SFRBX
(7,0) after Viterbi decoding. It ignores 28 trailing padding bits and checks the
CRC over bits 1–286 and the six tail bits. In subframes 1 and 2 it reads the
clock and orbit parameters or identifies idle data. In subframes 3 and 4 it
reads the message and transmitter IDs and the fields of messages 5, 7, 9,
11, 14, 18 and 26 (IRNSS SPS ICD 1.1, figures 13–22). Null and reserved
messages supply their headers only. `DecodeNavICSPS` retains the validation-only
signature. Tests use synthetic subframes. Live NavIC validation is outstanding.

---

## The assembler pairing rules, side by side

Every constellation says "these parts are one data set" differently. This table is the summary;
each rule's failure mode is described in its section above.

| Format | Pairing rule | Error |
|---|---|---|
| GPS/QZSS LNAV | IODE(sf2) = IODE(sf3) = IODC(sf1) & 0xFF | IODE/IODC mismatch |
| GPS/QZSS CNAV | header PRN match **and** shared toe; clock attaches only if Toc = toe | `errPRNMismatch`, `errIODMismatch` |
| Galileo I/NAV | matching IODnav across words 1–4 (word 5 excluded) | `errIODMismatch` |
| Galileo F/NAV | matching IODnav across pages 1–4 | `errIODMismatch` |
| BeiDou D1 | **broadcast adjacency** — sf1/sf2/sf3 exactly 6 s apart (no IOD tag exists) | `errBeiDouSOWGap` |
| BeiDou B-CNAV2 | **broadcast adjacency** — MT10/MT11 within 3 s; clock within 10 × 300 s or dropped | `errPairSOW` |
| GLONASS | string numbers 1/2/3 asserted; same-frame window enforced by the caller | `errGLONASSStringOrder` |

Every adjacency delta wraps mod 604800 through `sowDelta`, so the once-a-week rollover straddle
still assembles while an out-of-domain SOW fails rather than being normalized.

---

## The error taxonomy

**Exported** — callers can `errors.Is` these to distinguish causes and count them under separate
metric labels:

| Error | Meaning |
|---|---|
| `ErrOutOfRange` | A `BitReader` read fell outside the frame. |
| `ErrShortFrame` | Too few words/bytes handed to a decoder or assembler. |
| `ErrWrongMsgType` | A valid object in the wrong positional slot — an argument transposition, distinguishable from an IOD mismatch. |
| `ErrBadTLMPreamble` | LNAV word 1 lacks the 0x8B preamble. |
| `ErrBadPreamble` | A CNAV message's leading byte isn't 0x8B. |
| `ErrBadCRC` | CRC-24Q failed (CNAV, I/NAV, F/NAV, C/NAV, B-CNAV2, SBAS). |
| `ErrBadBCH` | A BeiDou D1 BCH(15,11,1) block failed. |
| `ErrGLONASSHamming` | A GLONASS string failed the §4.7 check. |
| `ErrGalileoAlertPage` | A structurally paired, CRC-valid Galileo I/NAV alert page — a transmission mode, not corruption. |
| `ErrGalileoPagePair` | Galileo I/NAV Even/Odd or Page Type halves do not form one pair; malformed input, not an alert. |
| `ErrHASReserved` | A CRC-valid C/NAV page with the reserved page ID 0. |
| `ErrHASPages` | A set of HAS pages that cannot recover a message: the wrong number, a repeated or impossible page ID. |
| `ErrHASMaskUnknown` | A HAS message that names a mask the caller did not supply. The message is intact. |
| `ErrHASMessage` | A recovered HAS message that is not a well-formed Message Type 1. |
| `ErrNavICFormat` | Invalid NavIC subframe structure or transmitter. |
| `ErrL6Parity`, `ErrL6PRN` | Failed L6 parity or invalid PRN. |
| `ErrParity` | Declared for the future raw-signal path; **no decoder returns it today.** |

**Unexported** — internal precision, surfaced to callers as decode errors:
`errIODMismatch`, `errBadSubframe`, `errBadTOWCount`, `errPRNMismatch`, `errBeiDouSOWGap`,
`errBadFraID`, `errBadSatType`, `errPairSOW`, `errGLONASSStringOrder`, `errBadStringNum`,
`errBadTb`, `errBadFreqCh`.

## The `Stamp*` helpers

```go
func StampGalileoINAVCRC(words []uint32)
func StampGalileoFNAVCRC(words []uint32)
func StampBeiDouD1BCH(words []uint32)
func StampGLONASSHamming(words []uint32)
```

These compute and write the correct check bits into a **synthetic** frame, so tests can build one
that a hardened decoder will actually accept. They exist because verifying integrity checks means
every test fixture must carry a valid one. Live decode paths should never call them — they're used
by this package's tests and by the daemon's `internal/state` and `internal/serve` tests.

All four stampers leave a short slice unchanged. `StampGLONASSHamming` needs at least
four words to write its check bits. Production ingest never synthesizes strings.

C/NAV has a builder in place of a stamper: `EncodeGalileoCNAV(page)` returns the sixteen words
of a page with its checksum, and with `EncodeHASPage` a test can relay any rows of a message.

---

## Tests and fuzzing

Every exported decoder has a fuzz target covering unchecked lengths, out-of-bounds
reads, and arithmetic underflows. The contract is: **arbitrary input never panics;
malformed input returns an error; a nil result never accompanies a nil error.**

```
FuzzBitReader   FuzzCRC24Q   FuzzGPSParity   FuzzSignedAgainstReference
FuzzGPSLNAV     FuzzDecodeGPSCNAV
FuzzDecodeGalileoINAV   FuzzDecodeGalileoFNAV
FuzzDecodeGalileoCNAV   FuzzRecoverHASMessage     FuzzParseHASMessage
FuzzDecodeBeiDouD1      FuzzDecodeBeiDouBCNAV2    FuzzDecodeBeiDouBCNAV1
FuzzDecodeGLONASSString FuzzDecodeGLONASSFrameNA  FuzzGLONASSAlmanac
FuzzDecodeSBASL1        FuzzDecodeQZSSL1S
```

`FuzzSignedAgainstReference` is the differential one: `Signed` is checked against an independent
reference implementation across the whole width range, which is how the regression fix n = 63 overflow was
pinned shut.

Unit coverage highlights, by theme rather than exhaustively:

- **Primitives:** MSB-first ordering, cross-byte reads, sign-magnitude, `Concat`, bounds,
  the regression fix overflow (`TestBitsRejectsOverflowingStart`), the regression fix over-wide `Concat`, CRC
  known-answer and round-trip, and `TestCRC24QBitsMatchesByteWiseCRC24Q` (the bit and byte forms
  agree on byte-aligned input).
- **Integrity rejection:** `TestBCNAV2RejectsBadCRC`, `TestDecodeGPSCNAVRejectsBadPreambleAndCRC`,
  `TestDecodeGalileoINAVRejectsAlertPage`, `TestDecodeGLONASSStringHammingReject`,
  `TestDecodeSBASL1RejectsBadCRC`, `TestCheckCRC24QBitsRejectsFlippedBit`.
- **Range gates:** `TestGPSLNAVRejectsOutOfRangeSubframe`, `TestGPSLNAVRejectsTOWOverflow`,
  `TestDecodeGLONASSStringRejectsZeroNumber`, `TestDecodeGLONASSStringTbRange`,
  `TestGLONASSFreqChValidation`, `TestBCNAV2RejectsReservedSatType`.
- **Pairing:** `TestGPSLNAVIODEMismatch`, `TestAssembleGPSCNAVRejectsCrossSVPair` (the regression fix
  chimera), `TestAssembleBeiDouSOWAdjacency` + `TestAssembleBeiDouSOWWeekRollover`,
  `TestBCNAV2PairAdjacency` + `TestBCNAV2PairAndClockWeekRollover`, and the stale-clock drops on
  both CNAV families (`TestAssembleGPSCNAVStaleClockDropped`, `TestBCNAV2StaleClockDropped`).
  Five wrong-slot tests cover `ErrWrongMsgType` argument transposition (LNAV, CNAV, Galileo,
  B-CNAV2, D1); GLONASS's string-order equivalent rides `TestAssembleGLONASSClock`.
- **Field-level regressions:** `TestDecodeGPSCNAVMsg10Integrity` (signed URA_ED),
  `TestDecodeGalileoINAVWord5Health` (bit 67 vs 69), `TestAssembleGalileoBGD` /
  `TestAssembleGalileoFNAVBGD` (the right BGD on the right clock),
  `TestAssembleBCNAV2ClockCarriesDataComponentTGD` (eq. 7-5),
  `TestDecodeGLONASSStringNonPositionalZeroed`,
  `TestDecodeSBASL1FabricatedDoNotUseNowRejected`.

```sh
go test ./frame/                                   # unit tests
go test ./frame/ -run Fuzz -fuzz FuzzDecodeGPSCNAV # one target, extended
```

**Real-frame validation lives outside this package**, in the daemon:
`go/internal/ingest/realframes_test.go` replays the committed live-receiver UBX captures
(`f9t_capture.ubx`, `f9p_capture.ubx`, `glo_superframe_capture.ubx`) through these decoders and
cross-validates constellations against themselves —
`TestRealBeiDouD1AgreesWithBCNAV2` (B1I vs B2a), `TestRealGalileoFNAVAgreesWithINAV` (E5a vs
E1-B), and `TestRealGPSCNAVAgreesWithLNAV` (L2C vs L1 C/A) are the three that would catch a
wrong offset that still produces a plausible number.

---

## Sources

`docs/CONSTELLATIONS.md` (frame layouts and the coverage matrix), `docs/MATH.md` (field
meanings), `docs/INTEGRITY.md §9` (the untrusted-input contract). Primary ICDs:

- **IS-GPS-200N** §20.3.2/§20.3.3 (LNAV), §20.3.5 (parity), §30.3.3 (CNAV), Tables 20-XII/XIV,
  30-I/II/III/IV.
- **IS-GPS-705J** — L5 CNAV.
- **GAL-OS-SIS-ICD-2.2** §4.2 (F/NAV), §4.3 (I/NAV), §5.1.5/§5.1.8/§5.1.12, Tables 30, 33, 38, 39,
  46, 51, 69, 71, 72, 76, 79, 81, 83, 84, 91.
- **GAL-OSNMA-SIS-ICD** §2 — the OSNMA field structure.
- **GAL-HAS-SIS-ICD 1.0** §2.3 (the C/NAV page), §3 (the page header), §5 (Message Type 1),
  §6 (the Reed-Solomon code), Annexes B, C and D.
- **BDS-SIS-B1I-3.0** §5.1.3 (BCH), §5.2 / §5.2.4 with Figures 5-8…5-10 and Tables 5-5…5-10.
- **BDS-SIS-B2a-1.0** §6.2 Figures 6-1…6-16, §7 Tables 7-2…7-20, §7.6.2, §7.16.
- **GLO-ICD-5.1** §3.3.1.1 (the FDMA plan), §4.1/§4.4/§4.5 (the message), §4.7 + Table 4.13
  (Hamming), Tables 4.3, 4.5, 4.6, 4.9, 4.10, 4.11, 5.1.
- **QZSS-PNT-006** §4.1.2.4, §4.3.1 — the QZSS redefinitions at GPS bit positions.
- **RTCA-DO-229 / ICAO-ANNEX-10** — SBAS L1 (cited, not vendored; both are paid standards).
- **UBX-PROTOCOL** — the RXM-SFRBX delivery shapes.

See `reference/REFERENCES.md` for what's vendored, what's local-only, and the redistribution terms
on each.
