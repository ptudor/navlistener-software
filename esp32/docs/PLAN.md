# navfeeder-esp — implementation status and roadmap

The ESP32 edge feeder for `navlistener`. It mirrors the C `feeder/navfeeder.c` over the
same GNF1 wire, adds a live status display, and stages toward a hardware-anchored identity.

**Status: P0–P5 core functionality, S3 PSRAM buffering and on-demand OTA implemented.** The firmware includes framing,
RAM spooling, TLS push, display, telemetry, and setup-AP/browser provisioning. Current builds
support the Waveshare ESP32-C6 and custom ESP32-S3 observer. Use the
[firmware guide](../README.md) to build, provision, and run it. This ledger retains
the original phase names and marks remaining extensions and validation work.

---

## P0 — scaffold + docs *(implemented)*

- `README.md` (product index and operator runbook), this plan.
- ESP-IDF project skeleton: top-level `CMakeLists.txt`, `sdkconfig.defaults` (target
  `esp32c6`), `partitions.csv` (factory + nvs + littlefs spool), `sdkconfig.defaults.s3` +
  `partitions-s3.csv` (the ESP32-S3 observer's 16 MB layout), `build-navfeeder-esp.sh`.
- `main/` app skeleton that boots, brings up NVS + the display banner, and logs a heartbeat.
- **Milestone:** `idf.py set-target esp32c6 && idf.py build` succeeds; a blank board shows
  the boot banner.

## P1 — the clean-room core: `gnf1` + `ubx` *(implemented; parity tests partial)*

The framing components, authored from `wire.go` + the u-blox interface description, byte-for-byte
matched to `feeder/navfeeder.c`. No I/O — pure encode/parse over buffers.

- `gnf1`: `MAGIC`, frame writer/reader, `HELLO`/`WELCOME` JSON, `RawRecord` encode
  (`[8B recv_ns][gnssId][svId][sigId][freqId][frame_type][raw BE]`), `ACK` decode, the
  `(gnssId,sigId) → frame_type` map (CONSTELLATIONS §6).
- `ubx`: sync-hunt + Fletcher-8 framer; `emit_sfrbx` (LE dwrd → BE nav word); `emit_monrf`,
  `emit_monhw`, `emit_navsat` telemetry (UBX LE → GNF1 BE), all bounds-checked (INTEGRITY
  §9 untrusted-input discipline).
- **Milestone (partially delivered — regression fix):** the host suite (`components/gnf1/test/`,
  `idf.py`-independent) pins `gnf1_frame_type` against the shared 8×16 golden matrix and
  `gnf1_build_hello` byte-for-byte against the C feeder's spelling. **Still open
  :** host tests for `gnf1_encode_record`/`gnf1_encode_telem`/`gnf1_encode_data`
  and the `ubx` emitters (`emit_sfrbx`/`emit_monrf`/`emit_monhw`/`emit_navsat`) against the
  Go `feeder_e2e_test.go` fixtures — the byte-identical-records differential that would
  catch an regression fix-class field transposition on this leg (Go↔C telemetry parity is already
  covered by `TestNavfeederTelemetryEndToEnd`; only the ESP32 leg lacks it).

## P2 — spool: bounded RAM ring + seq/ack/replay *(implemented)*

- Fixed payload and metadata arenas; appends allocate no heap memory. The C6
  and internal fallback default to 1024 records / 64 KiB payload. S3 defaults
  to 65536 records / 4 MiB payload in explicitly allocated PSRAM (5 MiB total).
- Drop the oldest unacked records on either byte or record overflow; retain
  monotonic sequences, clamp future ACKs and replay the remaining suffix.
- Host tests compare randomized append/ACK/replay operations with a reference
  queue across frame limits, byte limits and wrapped payloads. Existing pusher
  ACK-stall tests run against this implementation.
- **Bench checked (2026-09-14):** 8 MiB PSRAM detected, boot memory test passed,
  and the 65536-record / 4 MiB payload spool allocated on the S3.
- **Remaining validation:** on-target allocation-failure fallback, capture under
  simultaneous TLS and flash activity, and measured outage capacity. Both RAM
  tiers lose their entire backlog on reboot; the flash partition remains unused.

## P-OTA — on-demand HTTPS updates *(implemented; hardware validation pending)*

- S3 only: separate update-key pairing through the protected provisioning AP,
  HMAC-authenticated laptop requests, fresh one-use challenges, HTTPS download
  into the inactive slot and operator-approved SHA-256 verification.
- Reject wrong chip/project/board, oversized/truncated images, manufacturing
  images and applications without the boot-confirmation marker. Preserve
  factory recovery and data partitions. Enable bootloader rollback and confirm
  local startup without depending on EEPROM, GNSS reception or collector uptime.
- `tools/ota.py` provides pairing, update initiation and status. The operator
  runbook is in [the firmware guide](../README.md#on-demand-ota-updates-esp32-s3).
- The signed, staged, fleet-managed successor is specified in
  [SOFTWARE-UPDATES.md](SOFTWARE-UPDATES.md), including the release transaction,
  weekly policy, safe reboot, production security and recovery requirements.
- Host tests inject download, digest, flash and interruption failures around
  actual update code. **Still required:** bench HTTPS update, wrong-image and
  interrupted-download trials, crash-before-confirmation rollback, and real
  power-loss tests. The OTA-capable baseline needs an initial serial flash.

## P-tunnel — optional WireGuard uplink *(implemented; hardware validation pending)*

- S3 only (`NVF_WIREGUARD`): carry the GNF1/TLS push session inside a WireGuard
  tunnel to the collector whenever the peer session is up, falling back to the
  public collector endpoint otherwise, so the tunnel is an uplink upgrade and
  never a single point of failure. GNF1/TLS is unchanged inside it; the collector
  still authenticates the bearer token and the observer still verifies the
  collector certificate against its configured name. The C6 build has no tunnel.
- The profile is provisioned like the rest of the config: a pasted wg-quick
  `.conf` in the browser portal, or the Station app's `nav-tunnel` (NVT1)
  endpoint. One `[Interface]`/`[Peer]`, IPv4 only, `AllowedIPs` naming the
  collector's single `/32`. Parsing, validation and the NVT1 layout are pure and
  host-tested (`netcfg_tunnel`), and stored in the format-2 `netcfg` record that
  still reads the pre-tunnel format 1.
- The port is the BSD-3-Clause `esphome/wireguard` lwIP component, pinned in the
  `tunnel` component and gated to the `esp32s3` target so the C6 lock stays clean.
  The tunnel netif is never the default route: only the collector's tunnel
  address is routed through it; SNTP, OTA and DNS keep the ordinary uplink.
- The first handshake waits for a plausible wall clock (WireGuard's TAI64N
  timestamp is rejected by the peer otherwise); SNTP provides it today, hardware
  RTC time is P-hw. Keys are Curve25519, a software secret in NVS, separate from
  the planned ATECC P-256 identity.
- Host tests cover the profile parser/validator, the NVT1 frame, and the pusher's
  tunnel preference, certificate-name pinning, fallback and mid-session move-over.
  **Still required:** bench bring-up against a live collector WireGuard peer,
  reconnect and roaming behavior, and measured throughput and handshake latency
  under receiver load.

## P-receiver — board bring-up *(UART and satellite reception verified)*

- Missing never-adopted EEPROMs use compiled wiring and the provisioned station
  ID without fabricating an EUI. Known identity history and bus-error guards stay.
- The S3 probes standard baud rates and MON-VER; a confirmed NEO-M9N gets
  RAM-only baud/message configuration with ACK/NAK diagnostics. All UART bytes,
  valid UBX/NMEA and SFRBX are counted even before provisioning.
- Host tests cover fragmented UBX checksums, receiver model matching, NMEA
  validation and RAM-only command encoding.
- **Bench checked (2026-09-14):** boot without EEPROM, valid NMEA at 38400 baud,
  and MON-VER identifying NEO-M9N / SPG 4.04 / protocol 32.01. Communication
  then worked at 460800 baud; UBX, SFRBX, MON-RF, NAV-SAT and NAV-PVT configuration keys
  all returned ACK. With the same antenna moved between two boards, both
  produced valid fixes and SFRBX. The second board later tracked GPS, SBAS,
  Galileo, BeiDou and GLONASS; the dedicated PPS LED was observed operating.
  NAV-STATUS output is now requested for receiver-reported spoofing transitions.

## P-panel — constellation indicators and peripheral diagnostics *(implemented)*

- Drive the custom TLC5916 green/yellow rows in the PCB column order. Fresh,
  code-locked signals are green; expected but missing signals are yellow.
  Unsupported systems are off. The panel also runs before provisioning.
- A valid NAV-PVT position enables coarse regional expectation hints. NVS
  remembers regional reception at the same site across boots, overriding the
  map if a previously tracked constellation disappears. No fix means coverage
  is unknown and supported systems remain expected. Host tests cover stale
  data, malformed messages, coverage examples, learned overrides and movement.
- **Bench checked:** panel output mask `green=00/yellow=bf` visually confirmed;
  subsequent antenna tests produced green tracking columns and valid fixes. MCP9808 and
  HDC2080 IDs, RTC registers and BMP388/BMP384-family pressure ID respond.
  ATECC608C Info revision is `00006005`, both zones are unlocked and its RNG
  fails repeated-output screening. The initial RTC oscillator was stopped with
  battery backup disabled. No crypto provisioning is performed.
- RTC initialization now waits for qualified GNSS UTC: at least three fresh,
  consistent NAV-PVT reports spanning two seconds, with a valid position and
  resolved date/time. There is no build-time fallback. A valid running RTC is
  retained; backup switching is enabled without claiming a battery is present.
  Host tests cover calendar validation, GNSS qualification, failed I2C transfers,
  oscillator failures and readback. RTC time is not adopted as system time or
  used for observation timestamps. The second board subsequently retained a
  running calendar with backup enabled across an ESP-only reset after GNSS lock.
- Environmental measurements now use verified IDs, fresh conversions and factory
  pressure trim. ObserverDetails carries all three temperatures, humidity,
  pressure, RTC/ATECC/EEPROM health and spool resources to the private collector
  observer feed. A shared C/Go fixture pins units and wire layout; cadence and
  event snapshots are specified in [the report contract](../../docs/OBSERVER-TELEMETRY.md).
- Both panel rows default to 20% PWM brightness. Short BOOT presses cycle through
  20%, 10%, and 50%; the selected level persists across reboots.
- **Remaining:** battery retention with main power removed, extended PPS/time
  validation, environmental site calibration, end-to-end deployed collection and a
  separately reviewed secure-element provisioning policy. The collector stores
  environmental/timing samples in its private TimescaleDB historian when enabled.

## P-journal — persistent diagnostic history *(implemented)*

- A dedicated 512 KiB S3 NVS partition holds independent FIFO queues for 256
  lifecycle events and 1,024 hourly checkpoints. Automatic oldest-first eviction;
  a storage error disables journaling without stopping GNSS collection.
- Records bind version/ELF hash, reset reason and uptime to explicit RTC/GNSS
  time anchors, plus measured receiver/link/spool/environment health. Boot
  records start before default configuration NVS initialization.
- Serial startup summaries and authenticated laptop pagination are documented
  in [JOURNAL.md](JOURNAL.md). Earlier partition tables need a USB update once.
  Host tests exercise rollover and failed writes, including ambiguous commits.
- This is separate from persistent observation spooling. Hardware power-cut,
  long-term endurance and remote readout qualification remain service tests.

## P-PPS — pulse measurements *(implemented; extended load tests pending)*

- S3 MCPWM hardware capture records both edges of GNSS PPS on GPIO10 and RTC
  MFP on GPIO15. Independent hardware counters preserve pulse totals separately
  from the bounded timestamp queue. Both captures use the same APB clock.
- A valid running MCP79412 supplies a trim-adjusted 1 Hz reference. Calendar
  initialization still waits for qualified GNSS UTC; alarm/coarse-trim conflicts
  leave the control register unchanged. No automatic oscillator discipline.
- One-second timing-only ObserverDetails reports carry interval, width, counts,
  missing-pulse estimates, continuous-span drift and wrapped RTC/GNSS phase,
  with explicit freshness and loss flags. Hourly journal records preserve counts.
- The serial-log [plot tool and measurement contract](TIMING.md) explain relative
  errors, counter resolution, reset boundaries and the M9 SPG 4.04 limitation:
  TIM-TP quantization error is unavailable, so no correction sawtooth is reported.
- Host tests simulate 86,400 pulses per input, counter rollovers, missing pulses,
  stale signals and discontinuities. Full-day physical capture, concurrent TLS/
  OTA load, temperature characterization and independent time-reference accuracy
  remain validation work.

## P3 — pusher: the TLS push consumer *(implemented)*

- `pusher`: `esp-tls` client (TLS 1.2 pinned, CA-pinned or bundle), GNF1 `HELLO` with
  token/station/feed, `WELCOME` parse, drain-spool → `DATA`, reader path applies `ACK`
  (prunes spool), `PING` keepalive under the collector's idle timeout, backoff-reconnect
  forever, replay-from-`acked` on every reconnect.
- `netcfg`: `esp_wifi` STA join from NVS; `main` wires UART producer + pusher consumer.
- **Milestone (needs hardware or a laptop collector):** the board authenticates against a
  dev `navlistener` `[push]` endpoint and streams real SFRBX frames end-to-end; the dev
  collector decodes them and they appear in the v2 feed. This is the headline milestone.

## P4 — display: the live dashboard *(implemented; font upgrade planned)*

- `display_st7789`: native `esp_lcd` panel (port shepherd's init for this exact board) +
  `status_led` (RMT WS2812). A live panel: station id, WiFi/link state, frames/s,
  per-constellation counts, spool depth, last-ack lag, and RF/jam hints if MON-RF is on.
- **Planned font upgrade:** adopt **u8g2** (BSD-2, pure C)
  over the `esp_lcd` framebuffer for proportional/large text, replacing the 8×8 bring-up
  font. Keep the render layer behind a small text API so the font engine is swappable.
- **Milestone:** the board shows a legible, glanceable operational panel on the bench.

## P5 — telemetry + provisioning polish *(implemented; compression optional/planned)*

- MON-RF/MON-HW/NAV-SAT telemetry wired from `ubx` into the DATA stream (feeds the
  collector's PNT-defense layer); optional zstd request in the handshake (only if a small
  ESP32 zstd fits the SRAM budget — otherwise leave off and document).
- `netcfg` provisioning: the S3 raises a protected SoftAP that serves a browser
  form and, on the same web server, ESP-IDF Unified Provisioning with Security 2
  for the Station app. Running that provisioning over BLE
  (`NVF_BLE_PROVISIONING`) does not fit in internal RAM beside the SoftAP
  ([provisioning](PROVISIONING.md#ble-transport)). Both collect
  WiFi + collector + token and persist one validated NVS transaction. The random
  per-device setup password survives configuration reset and is recoverable from
  the physical QR/text label; the C6 retains the browser path.
- The custom `nav-config` endpoint has a bounded, versioned binary contract for
  the Swift Station app. Host tests cover setup-secret persistence/corruption and
  malformed or truncated endpoint messages.
- **Milestone:** a factory-fresh board is field-provisioned with no serial console.

## P-spool — the flash spill tier *(designed, DEFERRED by decision 2026-07-24)*

**Observation storage remains in RAM.** Every unacknowledged record is lost
on reboot. The S3's unmounted 3.25 MiB `spool` partition now supports
[mosaic-G5 P3 firmware staging](RECEIVER-FIRMWARE-UPDATE.md). A future
spill tier must account for that use before writing to flash. The current envelope is
stated to operators in `../README.md` §"Durability envelope", in `components/spool/include/spool.h`,
and in `partitions.csv` / `partitions-s3.csv`. Until this phase runs, **navfeeder-esp is loss-tolerant-only by
explicit design** and must not be deployed as the sole witness of anything forensically
required. The router/SBC fleet is unaffected — `feeder/navfeeder.c --spool-file` has its disk
tier.

The design is recorded here so the deferral is a decision with a plan, not an open question:

- **Spill on RAM overflow, not write-through.** Flash wear is the binding constraint on the
  C6's 1.5 MiB partition, so the tier must absorb only what the ring evicts. Write-through would
  multiply erase cycles by the full record rate for no benefit while the uplink is healthy.
  The S3's 3.25 MiB reservation spreads the same erase load over about 2.17x the sectors,
  which relaxes that budget but does not change the policy: the tier is still a spill tier.
- **Bounded append-only segments**, each record carrying its length, the existing monotonic
  seq, and a CRC. Sequence continuity across RAM and flash is what makes replay-on-reconnect
  correct. Follow the current session and durable-ACK contract in `../../docs/DESIGN.md`:
  with a historian, ACK advances only through durably resolved received sequences;
  live-only collectors acknowledge on receipt. Retain everything above that watermark.
- **Boot-time recovery scan** that truncates the torn tail at the first bad CRC — a power cut
  mid-append must cost the last record, never the segment.
- **Prune a segment only once it is entirely ≤ the acked watermark**, which keeps erases at
  segment granularity instead of per record.
- **Explicit failure fallback**: flash full or write error ⇒ revert to RAM-only, count it, and
  surface it on the LED/display. A silently degraded durability tier is worse than none.
- **Sync policy inherits `navfeeder.c` regression fix**: flush, don't fsync every record — the
  deliberate trade is "survives an orderly reboot/poweroff losslessly, not necessarily an
  unclean power cut". Carry the same words into the component header so the guarantee is not
  overstated.
- **Measure the wear budget before enabling by default**: records/day × record size vs.
  partition size × erase-cycle budget, written into the component header.
- **Implementation choice is open and consequential.** The reserved partition is declared
  `data, littlefs`, but ESP-IDF ships no in-tree LittleFS (it would mean adding the
  `joltwallet/littlefs` managed component), and a filesystem's metadata churn works against
  the wear constraint above. A raw `esp_partition` sector log — records with CRC, 4 KiB-sector
  erase/prune, boot scan — has minimal write amplification and no external dependency, at the
  cost of bespoke code and a partition subtype label that would want updating. Decide this
  first; do not start coding against the label.
- **Verification** (from the regression fix review): collector outages longer than RAM capacity;
  reboot with unacked records in both RAM and flash, then verify replay order and sequence
  continuity; injected torn writes, full flash, and delete/truncate failures; a power-cut rig
  if practical.

## P-hw — hardware identity

- ESP32-S3 board selection, manifest reading, and configuration-reset recovery are
  implemented. The collector's manufacturer-attestation verification and bench CLI
  are also implemented; these do not supply the firmware's operational key path.
- The USB console creates an operational CSR with the existing ATECC608C
  P-256 key. The pusher supports one or two client certificates. The remaining
  checks include physical TLS failover. Per-record `SIGNED_DATA(0x07)`
  transport is separate work.
- The board EEPROM's **128-bit factory serial** is the observer identity, rendered as
  `board-<kind>-<serial hex>`; the ATECC is the private identity. The RTC is not an
  identity. See [the hardware identity contract](../../docs/HARDWARE-OBSERVER.md#4-identity-and-trust).
- RTC timestamp and PPS integration must follow that contract's timing checks;
  an RTC or hardware credential alone does not authenticate GNSS time.

---

## Sizing note (SRAM budget, C6)

WiFi + mbedTLS + the panel framebuffer already claim a large share of the C6's 512 KB HP
SRAM. The spool ring must be sized against what's left, not against the C feeder's 65536
default. The internal default is 1024 frames with a 64 KiB payload arena; the S3
uses the PSRAM budget described in P2 when available. Measure `esp_get_free_heap_size()`
under load before increasing it, and document the measured budget in `spool`'s header.

**Caveat while P-spool is deferred:** there is no flash tier, so the ring *is* the whole
outage budget (~100 s at 1024 frames; see `../README.md` §"Durability envelope"). Sizing the
ring conservatively is therefore a deliberate acceptance of that limit, not a deferral of it
to a tier that exists.

## Testing methodology (keep using it)

Same as the collector: **differential agreement**. The C `feeder/navfeeder.c` over a real
capture (`../go/internal/ingest/testdata/f9t_capture.ubx`) is the oracle; the ESP32 `ubx` +
`gnf1` components must emit byte-identical GNF1 records over the same bytes. Where a host
build is possible (pure-buffer components), run it in CI; where it needs the radio, verify
on the bench against a dev collector.
