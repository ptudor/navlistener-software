# Observer board telemetry

GNSS observations retain their receiver cadence and priority. Board telemetry
provides environmental context and diagnostics through GNF1 `ObserverDetails`
(`frame_type=0x04`). The S3 producer and Go collector implement version 1.
Upgrade the collector before deploying this firmware: older collectors discard
unknown telemetry and acknowledge it as permanently malformed.

Receiver-solution records (`frame_type=0x03`) separately support body version 2:
the unchanged version 1 block sequence is followed by one timestamp-source byte
(1 unknown, 2 RTC continuity, 3 qualified GNSS, 4 network, 5 factory reference).
Version 1 remains accepted. Deploy the matching collector before the new ESP32
producer. Raw persistence retains the original version and provenance. During
backlog replay, unknown, RTC and receiver-derived stamps cannot supply an
independent absolute UTC comparison. See [RTC service](../esp32/docs/RTC-SERVICE.md).

## Reporting policy

### Network diagnostics (tag 22, version 1)

Network health uses its own low-priority ObserverDetails report. Ordinary
reporting is passive. [Wi-Fi recovery](NETWORK-DIAGNOSTICS.md#automatic-wi-fi-recovery)
can test the local gateway and rescan after a delivery stall.
The producer samples link attributes every ten seconds, reports
every five minutes when stable, and coalesces changes to at most one report per
minute. The first report waits fifteen seconds for startup. Counters and the
eight most recent events survive reconnections within a boot. They are scoped
to the report's GNF1 session, not lifetime device counters.

Enqueue is nonblocking and never evicts another record. Reports defer when the
spool cannot retain a quarter of its byte and record capacity for navigation.
The reporter retries later; it does not accumulate a diagnostic backlog of its
own. The separate [persistent network journal](../esp32/docs/JOURNAL.md) keeps
bounded summaries through resets. See the [troubleshooting guide](NETWORK-DIAGNOSTICS.md).

The fixed 448-byte tag body uses big-endian integers. Reserved bytes are zero.
`common/network_health.h` defines the wire enums. The C producer and Go decoder
share `testdata/network_health_v1.hex` as a contract fixture.

| Offset | Contents |
|---|---|
| 0 | Version U8 = 1 |
| 1 | Flags U8: Wi-Fi configured, Ethernet present, Wi-Fi associated, Wi-Fi IPv4, Ethernet link, Ethernet IPv4, collector connected, collector via tunnel (bits 0–7) |
| 2–3 | Default interface, collector socket interface: 0 unknown, 1 Wi-Fi, 2 Ethernet, 3 tunnel, 4 other |
| 4–7 | RSSI I8 dBm, boot minimum RSSI I8 dBm, primary channel U8, secondary channel U8 (0 none, 1 above, 2 below) |
| 8–17 | Ethernet speed U16 Mbps (0 unknown); duplex U8 (0 unknown, 1 half, 2 full); autonegotiation U8 (0 unknown, 1 off, 2 on); BSSID six bytes |
| 18 | Validity U16: current RSSI/AP, minimum RSSI, Wi-Fi IPv4, Ethernet IPv4, DNS (bits 0–4) |
| 20 | Link sample uptime U64 ms |
| 28–35 | Total event sequence U32; overwritten event count U32 |
| 36–103 | Seventeen U32 counters in `NH_COUNTERS` order: Wi-Fi disconnects/associations, Ethernet ups/downs, Wi-Fi/Ethernet address events, IP losses, collector attempts/connections/disconnects, DNS/TCP/TLS/handshake failures, ACK stalls, read/write failures |
| 104–115 | Last Wi-Fi disconnect reason U16, reserved U16, disconnect uptime U64 ms |
| 116–135 | Last error kind/interface U8 each, reserved U16, native code/detail I32 each, error uptime U64 ms |
| 136–163 | Connected-since U64 ms, last advancing ACK uptime U64 ms (0 unavailable), maximum outstanding ACK gap U32 ms, last/max connection establishment duration U32 ms each |
| 164–187 | TLS plaintext bytes written/read and DATA records sent (including replay), U64 each |
| 188–223 | Wi-Fi address/netmask/gateway, Ethernet address/netmask/gateway, two DNS addresses, collector peer: IPv4 network-order octets; zero means unavailable |
| 224–239 | Sampled queue high-water U32 records, dropped U64 records, current queued U32 records; depth sampled every two seconds |
| 240–255 | Weak RSSI sample count U32 (≤ −75 dBm), total RSSI samples U32, sample failures U32, event count U8 (0–8), three reserved bytes |
| 256–447 | Eight event slots, oldest first: uptime U64 ms, kind U8, interface U8, RSSI I8 (127 unknown), flags U8, native code I32, detail I32, sequence U32. Unused slots are zero. |

The JSON projection keeps unsupported Wi-Fi retry and Ethernet frame-error
counters `null`. A null value does not mean zero errors. The W5500 port is
10/100 Mbps; its SPI clock is a separate bus speed. No current firmware driver
provides the NIC error counters this report would need. RSSI samples describe
the associated AP; they do not measure channel utilization or interference.
The −75 dBm bucket is a diagnostic count, not a GNSS or network alarm threshold.

ACK gaps include collector persistence delays and are **not network RTT**.
Byte counts are plaintext accepted by/read from TLS, not physical interface
traffic, and record counts include replay. Interface selection distinguishes
the current default route from the already-open collector socket. IP addresses
are IPv4-only in this version. SSIDs, credentials and packet contents are not
included. Like other board telemetry, network details are restricted to
authorized audiences; public station projections exclude them.

### Environmental reporting

The board task samples temperature, humidity and pressure every 30 seconds.
It queues a complete report at startup, at a five-minute check-in, or when a
measurement has changed from the last queued report by at least:

| Measurement | Change threshold |
|---|---:|
| Any individual temperature | 0.5 °C |
| Relative humidity | 2 percentage points |
| Local absolute pressure | 100 Pa (1 hPa) |
| Sensor validity/readiness or RTC status | Any change |
| Humidity-heater state or run count | Any change |
| MAX thermocouple | 1 °C; any change in its faults |
| MAX IMU or magnetometer availability, still/moving state, FIFO overflows or realignments | Any change |
| INA3221 rail voltage | 50 mV |
| INA3221 rail current | 25 mA or any change in the monitor's availability |
| Listed barometer part | Any change |

Ordinary change reports have a one-minute minimum interval. Comparing against
the last report accumulates slow drift instead of ignoring many small steps.
GNSS navigation and fast RF telemetry continue independently, in the higher
priority UART task; I2C conversion waits occur only in the board task.

Changes in receiver-reported jamming (MON-RF, or UBX-SEC-SIG on the ZED-X20P) or
NAV-STATUS spoofing state request a fresh environmental conversion and full report,
with a five-second minimum interval. Initial healthy/unknown readings establish state
without a transition; an initial alarm also requests a snapshot. Both alarm and recovery transitions
count. A monotonic event counter preserves evidence of transitions between board
polls. Closely spaced transitions are coalesced; the header carries the last
transition's time/type/states, not an exhaustive event log. Steady alarms do not
cause an environmental report on every GNSS epoch.

This trigger uses receiver indications, not the collector's learned detectors.
A collector-to-feeder request for an immediate report is not implemented. No
pressure/temperature threshold changes GNSS integrity decisions in this version.
The M9's "no spoofing indicated" state is not proof of authentic reception; see
[NAV-STATUS in the M9 interface description](https://content.u-blox.com/sites/default/files/u-blox-M9-SPG-4.04_InterfaceDescription_UBX-21022436.pdf).

## Measurements and identities

- MCP9808: signed ambient temperature, with alert bits excluded.
- HDC2080: fresh 14-bit temperature and humidity conversion. Its on-chip heater
  stays off except during the rare [condensation recovery](#humidity-sensor-heater-condensation-recovery).
  Temperature follows the Rev C formula, including nominal 3.3 V supply
  compensation: `raw × 165 / 65536 − 40.5 + 0.08 × (3.3 − 1.8)` °C.
  The supply is assumed, not measured. Humidity is `raw × 100 / 65536` %RH.
- HDC2022 alternate: the same fresh-conversion sequence and humidity formula,
  with the Rev A temperature formula `raw × 165 / 65536 − 40` °C. Both parts
  return manufacturer ID `0x5449` and device ID `0x07d0`, so only the manifest
  can say which is fitted: firmware measures the part the verified manifest lists
  at 0x40 (`SENSOR_HDC2080` or `SENSOR_HDC2022`) with that part's formula. It fails
  closed: without a usable manifest (an unconfigured board), or with a manifest
  that lists neither part or both, nothing at 0x40 is measured. The one exception
  is safety: if an HDC answers there with its heater left on by an earlier boot,
  firmware clears the heater bit and measures nothing. Tag 14 reports which part
  was used. At the same raw value the published formulas differ by 0.38 °C at
  nominal 3.3 V; this is a formula difference, not a measured calibration error.
- BMP388/BMP384: temperature and pressure compensated using the chip's factory
  trim and the pinned Bosch BMP3 SensorAPI. Fresh forced conversions use pressure
  8× and temperature 2× oversampling. Chip ID `0x50` does not distinguish these
  two variants, whose data sheets give one register map, trimming table and
  compensation formula; the manifest names the one fitted and tag 15 reports it.
  Pressure is local absolute pressure, without sea-level correction.
- ZED/X20 BMP581 (or BMP580) at `0x46`: the part compensates on chip. At each
  sample it is identified after a soft reset (CHIP_ID `0x50` at register `0x01`, NVM
  ready without error, reset reported), then makes one forced conversion at pressure
  16× and temperature 2× oversampling with the IIR filter bypassed, waited for
  through its data-ready status. Temperature is the 24-bit result / 2¹⁶ °C and
  pressure / 2⁶ Pa (Bosch BST-BMP581-DS004-13 §4.5). BMP580 and BMP581 share the
  chip ID too, so the manifest names the part; tag 15 reports it. Its readings fill
  the environment component's barometer slot. A conversion that fails, as after a
  `3V3_SENS` power cycle, sends the part through identification again.
- The ZED/X20 and mosaic P3 use an INA3221 at `0x41` (tag 16). It averages 64
  continuous 1.1 ms shunt and bus conversions per channel. Each reading is the
  mean of one completed 0.42 s cycle. Bus voltage is measured at the
  load side of each shunt, in 8 mV steps; shunt voltage in 40 µV steps, signed. The
  board's shunts give current: +5V after the input eFuse through 20 mΩ, `3V3_GNSS`
  after its regulator through 50 mΩ (the receiver and the antenna feed), and
  `3V3_SYS` through 20 mΩ. TI's worst-case offsets are ±80 µV and ±16 mV, with
  0.25 % gain error ([SBOS576B](https://www.ti.com/lit/ds/symlink/ina3221.pdf)):
  about ±4 mA on the 20 mΩ channels and ±1.6 mA on the 50 mΩ one. These are
  sustained values; transients shorter than the cycle are not captured.
- MAX board MS5607 (tag 11): the PROM coefficients pass their CRC-4 (TE AN520)
  before any reading is used. Each sample is one pressure and one temperature
  conversion at OSR 4096 with the datasheet's first- and second-order
  compensation. Full accuracy is specified from 300 to 1100 mbar; readings from 10
  to 300 mbar or 1100 to 1200 mbar are flagged extended-range, and any height
  derived from pressure is a model result. Pressure is local absolute pressure.
- MAX board per-unit settings: the mains frequency for the thermocouple notch (60 Hz
  by default, or 50 Hz) and the motion profile (surface by default, or aerial) are
  chosen on the setup page and kept in the `nvf_sensor` NVS namespace, which the
  network configuration reset leaves alone. One image serves every unit; the
  reports carry the values in use. The Station app's provisioning endpoints do
  not carry them, so a unit set up through the app keeps its stored values or the
  defaults.
- MAX board MAX31856 (tag 12): K type, 4-sample averaging, continuous conversion
  every 100 ms, open-circuit detection for a source below 5 kΩ, and the unit's
  mains notch. A reading is valid only when
  DRDY_N showed a new conversion and the fault register is clear; cold-junction
  faults also withhold the cold junction. The fault register is reported in every
  sample. The reading is a filtered conversion, not an instantaneous or
  PPS-synchronous probe temperature.
- MAX board ICM-45686 and MMC34160PJ (tag 13): the IMU's rate follows motion, like
  a CPU governor. It samples at 12.5 Hz while still and steps up from the first
  sample showing motion: to 50 Hz for the surface profile (vehicles and vessels,
  ±8 g and ±1000 °/s) or 100 Hz for the aerial profile (aircraft and drones, ±16 g
  and ±2000 °/s). It steps down after 30 s without motion. A sample shows motion when
  its acceleration is more than 0.1 g from 1 g in magnitude or from the tracked
  gravity vector (a 2 s average, so a unit parked on a new slope settles), or its
  rotation rate is above 5 °/s. The UI low-pass filters run at a quarter of the rate,
  so vibration above it, such as an idling engine's, is removed rather than aliased.
  The FIFO is drained on INT1, or after twice the watermark's time without it.
  Per AN-000364's workarounds in the [TDK reference driver](https://github.com/tdk-invn-oss/motion.mcu.icm45686.driver/tree/0a5bed6975b5cdeecb98f95db420f3058dd88547/icm45686/imu),
  the count is read twice and the newest packet is retained in stream mode. A flush
  is waited for. A failed transfer or unverified rate change requires reconfiguration;
  four seconds without a valid sample also triggers it. The latest sample is invalid
  after reconfiguration until new data arrives; counters and report windows persist.
  The report carries the latest sample (while it is under five seconds old),
  counters since boot, and a window covering every valid sample since the previous
  queued report: its time-weighted mean acceleration and rotation rate, and the
  extremes of their magnitudes. While the unit is not accelerating, the mean
  acceleration is the gravity direction in the sensor's axes, from which incline
  follows once the mounting is known; subtract the acceleration GNSS velocity
  implies when it is. The server receives only this summary, whatever the rate.
  The magnetometer is measured at each environmental sample as a SET/RESET pair,
  which removes the bridge offset and reports it. Vectors are in each sensor's own
  axes; mounting (hard- and soft-iron) calibration, attitude and heading are not
  computed. A raw sample stream is not implemented.
- The three temperatures remain separate. They measure different dies/locations;
  board heating can produce real differences. They are not averaged into an
  invented ambient temperature. There is no additional enclosure/site calibration.
- RTC flags and calendar describe the last hardware read, whose uptime is included.
  Battery backup enabled does not prove a battery is installed or retention works.
  What the RTC has shown of its backup, a power loss the clock counted through or one it
  came back from without its time, is the separate [RTC backup](#rtc-backup-tag-27-version-1)
  component.
  RTC time is not used for GNF1 timestamps. The GNSS-only initialization policy stays.
- ATECC revision, lock state and RNG screening are boot diagnostics, with their
  check uptime. A screening pass is not entropy certification. Repeating output
  remains explicitly untrusted. No provisioning, key writes or locking occurs.
- Manifest EEPROM `0x50`: boot inspection action, its independently validated 128-bit
  factory serial, and capability validation. Absent, unreadable, blank, invalid and
  replaced devices remain distinct. After fitting a chip, reboot to inspect it. Identity
  reporting does not initialize a blank chip or authorize replacement. The serial is the
  board identity the station is named after ([the hardware contract](HARDWARE-OBSERVER.md#4-identity-and-trust));
  it never replaces the authenticated station identity.
- Spool allocation, queue/drop counters and free heap are sampled at report time.
  These counters describe the RAM buffer, not collector delivery or persistence.
  Battery presence and voltage are not measured by any board: the RTC backup component
  reports what a loss of main power showed, and nothing between losses. RTC factory EUI
  and ATECC serial are not in this report version. The separate timing component below
  measures pulse inputs.

Sensor failures clear that sample's validity and values. Other sensors continue.
Listed environmental sensors retry failed identification/configuration on later
samples. The MCP9808 and barometers recover after failed reads; the magnetometer
is also reconfigured after a failed measurement. HDC initialization verifies that
the heater is off before enabling measurements; its retries remain separate from
the other sensors so their recovery does not interrupt a managed heater run.
Invalid trim and conversion timeouts are rejected. Sensor settling delays include
an extra scheduler tick so tick phase cannot shorten a datasheet minimum.
Source references:
[MCP9808 datasheet](https://ww1.microchip.com/downloads/en/DeviceDoc/25095A.pdf),
[HDC2080 Rev C](https://www.ti.com/lit/ds/symlink/hdc2080.pdf),
[HDC2022 Rev A](https://www.ti.com/lit/ds/symlink/hdc2022.pdf),
[BMP384 datasheet](https://www.bosch-sensortec.com/media/boschsensortec/downloads/datasheets/bst-bmp384-ds003.pdf),
[vendored Bosch source and license](../esp32/components/environment/vendor/bmp3/README.md).
Include the Bosch license with firmware binary distributions.

## Humidity-sensor heater (condensation recovery)

The HDC2080/HDC2022 has an on-chip heater, `HEAT_EN` (CONFIG register `0x0E`,
bit 3). [TI SNAS678C](https://www.ti.com/lit/ds/symlink/hdc2080.pdf) section
8.3.3 says to use it only when a condensing condition is detected, to keep
measuring humidity while it is on, to turn it off once humidity reads at or near
0 %RH, and to keep measuring temperature through a cool-down of minutes before
returning to normal service. The NEO observer firmware implements that as a
defined, deliberately rare policy. Initialization still clears `HEAT_EN` on every
boot, and the heater is never enabled outside a run.

The defaults are engineering choices aimed at roughly two runs a year on a site
that condenses. They are **not yet derived from fleet data**; the humidity-dwell
counters below exist so the thresholds can be tuned from telemetry. Each value is
a `menuconfig` option under **HDC humidity-sensor heater (condensation recovery)**.

| Stage | Rule (default) | Kconfig |
|---|---|---|
| Trigger | Every valid HDC sample ≥ 98.0 %RH, continuously for ≥ 4 h | `NVF_ENV_HEATER_TRIGGER_RH_TENTHS`, `NVF_ENV_HEATER_TRIGGER_MINUTES` |
| Trigger | More than 30 min without a valid sample restarts the count | `NVF_ENV_HEATER_GAP_MINUTES` |
| Trigger | HDC temperature −20 … +60 °C | `NVF_ENV_HEATER_MIN_TENTHS_C`, `NVF_ENV_HEATER_MAX_TENTHS_C` |
| Trigger | ≥ 14 days of trusted UTC since the previous automatic run | `NVF_ENV_HEATER_INTERVAL_DAYS` |
| Run | Manual HDC and MCP9808 conversions every 10 s | `NVF_ENV_HEATER_STEP_SECONDS` |
| Stop `dry` | Humidity ≤ 5.0 %RH | `NVF_ENV_HEATER_DRY_RH_TENTHS` |
| Stop `timeout` | 300 s on-time | `NVF_ENV_HEATER_MAX_ON_SECONDS` |
| Stop `overtemp` | HDC temperature ≥ 80.0 °C | `NVF_ENV_HEATER_OVERTEMP_TENTHS_C` |
| Stop `bus_error` | Any I2C error in a heater step | — |
| Stop `sensor_lost` | No valid HDC conversion, or `HEAT_EN` read back clear (the part reset) | — |
| Cool-down | ≥ 10 min, and HDC temperature changed < 0.2 °C over the last 5 min | `NVF_ENV_HEATER_SETTLE_MINUTES`, `NVF_ENV_HEATER_STABLE_MINUTES`, `NVF_ENV_HEATER_STABLE_TENTHS_C` |
| Cool-down | Normal service resumes after 60 min regardless | `NVF_ENV_HEATER_RECOVERY_MAX_MINUTES` |

Sources for the limits: the heater draws 90 mA at 3.3 V, and with it on the part
must stay below 85 °C (THEATER −40 to 85 °C), hence the 80 °C stop. The humidity
element operates from −20 to 70 °C. The +60 °C start limit keeps the `3V3_SENS`
regulator within its junction limit while it carries the heater
([hardware contract §6.4](HARDWARE-OBSERVER.md#64-humidity--a-diagnostic-not-a-gnss-input)).
Build-time assertions reject inconsistent settings, such as a start limit at or
above the over-temperature stop.

**Counting.** The board task samples every 30 seconds (sooner for interference
snapshots), so four hours is about 480 samples. Invalid samples do not count
toward the four hours and do not break it; any valid sample below the trigger,
or a gap longer than 30 minutes between valid samples, restarts it.

**Trusted time.** The 14-day interval uses only wall-clock time the firmware
already trusts, the same sources the journal labels: GNSS UTC after three
advancing NAV-PVT solutions (newest at most two seconds old), otherwise a
validated running RTC calendar read in the last 30 seconds; this firmware sets
that RTC only from qualified GNSS UTC. SNTP time is never used. Without
trusted UTC no automatic run starts. The run's start time is saved in NVS
(`nvf_env/heater_utc`) *before* `HEAT_EN` is set; if the save fails, the heater
is not started and the four-hour count restarts. An unreadable record disables
automatic runs for that boot rather than risk a repeat inside the interval. A
start whose `HEAT_EN` does not read back set still counts as a run.

**Heater control.** `HEAT_EN` is changed by read-modify-write that preserves the
interrupt and measurement-mode bits and never writes the self-clearing soft-reset
bit, then confirmed by read-back. While heating, a separate board-task poll takes
a conversion step every 10 seconds, independent of the 30-second environmental
cadence: fresh HDC and MCP9808 conversions, then a `HEAT_EN` read-back. Turning
the heater off is attempted three times; if the read-back still does not confirm
it, an error is logged and the attempt repeats at every step. Until confirmed,
the state is `stopping` and the heater is treated as possibly on.

**Marking during a run and cool-down.** Whenever the heater state is not
`normal`, the environment component (tag 1) reports the HDC temperature and
humidity as invalid (JSON `null`); they are heater and cool-down readings, not
ambient values. The ready bit stays set. MCP9808 and BMP388/BMP384 readings
continue, and tag 10's state marks every such snapshot as taken while the heater
was on or the sensor was recovering. The MCP9808 is kept for a reason: its rise
during a run independently confirms that the heater actually ran, and its
before/peak/end values are in the run record. The sample that ends the cool-down
is the first normal HDC sample published again. Serial logs mark the same samples.

**Run record.** Each run logs its start (UTC and uptime), on-time, stop reason,
humidity before and at stop, and HDC and MCP9808 temperatures before, at peak and
at the end of the cool-down, when the heater turns off and again when normal
service resumes. Tag 10 carries the latest run of the current boot.

**Tuning data.** Tag 10 and each HDC log line carry the time spent at ≥ 95 %RH
and at ≥ 98 %RH since boot, in normal service only. An interval between two
consecutive valid samples counts when both are at or above the bucket and they
are at most 30 minutes apart. These buckets are fixed, not tied to the trigger
setting, so fleet data stays comparable across builds.

The policy is plain C with injected time and samples
([`env_heater.c`](../esp32/components/environment/src/env_heater.c)), covered by
the host test in `esp32/components/environment/test`. It is wired only into the
NEO observer build; the MAX and ZED-X20P boards do not run it yet.

## Wire contract, version 1

The normal 13-byte GNF1 record envelope supplies the reception timestamp and
`frame_type=0x04`. All four GNSS/SV/signal/frequency bytes must be zero. The body
is at most 1024 bytes. All multibyte values below are **big-endian**; signed
temperatures are two's-complement. No floats cross the wire.

| Body offset | Bytes | Meaning |
|---:|---:|---|
| 0 | 1 | Version = 1 |
| 1 | 1 | Reason bits: boot=1, change=2, check-in=4, interference=8; nonzero |
| 2 | 8 | Snapshot uptime, milliseconds since ESP boot; fresh conversions finish before this stamp |
| 10 | 4 | Receiver interference transition counter, since ESP boot |
| 14 | 8 | Last transition uptime, milliseconds |
| 22 | 1 | Last transition type bits: jamming=1, spoofing=2 |
| 23 | 1 | Last transition states: jamming bits 1:0, spoofing bits 3:2 |
| 24… | variable | Component TLVs: tag U8, length U16, then exactly length bytes |

Tags cannot repeat, including unknown tags. Tag zero is invalid. At least one
known tag is required; unknown tags are length-checked and skipped. Each report
is a complete snapshot of its supplied components, not a patch to older values.
Missing tags mean unreported/unsupported, not success. Unknown body versions,
invalid lengths/enums/ranges, and trailing partial TLVs are rejected.

| Tag | Length | Fields in order |
|---:|---:|---|
| 1 environment | 14 | validity U8, ready U8, MCP temperature I16, HDC temperature I16, BMP temperature I16, RH U16, pressure U32 |
| 2 RTC | 17 | flags U8, Unix seconds U64, read uptime U64 |
| 3 ATECC | 16 | boot check uptime U64, revision-valid U8, revision bytes[4], config lock U8, data lock U8, RNG result U8 |
| 4 manifest EEPROM | 40 | action U8, UID-valid U8, board UID bytes[35] (the typed wire field of [BOARD-IDENTITY.md](BOARD-IDENTITY.md)), capabilities-valid U8, board revision U8, component count U8 |
| 5 resources | 29 | spool-in-PSRAM U8, used bytes U32, capacity bytes U32, queued records U32, dropped records U64, free internal bytes U32, free PSRAM bytes U32 |
| 6 receiver context | 29 | supported mask U8, expected mask U8, tracked counts[8], validity U8, jamming U8, spoofing U8, MON-RF uptime U64, NAV-STATUS uptime U64 |
| 7 firmware | 1–32 | Printable ASCII application version (build git description when available) |
| 8 timing | 196 | Versioned GNSS/RTC pulse snapshot; layout below |
| 10 humidity heater | 58 | Versioned condensation-recovery state, dwell counters and latest run; layout below |
| 11 barometer | 10 | MAX board MS5607; layout below |
| 12 thermocouple | 12 | MAX board MAX31856; layout below |
| 13 motion | 95 | MAX board ICM-45686 and MMC34160PJ summary; layout below |
| 14 humidity sensor | 2 | version U8 = 1, part U8: not listed=0, HDC2080=1, HDC2022=2, both listed=3 |
| 15 pressure sensor | 2 | version U8 = 1, part U8 in tag 1's barometer slot: not listed=0, BMP388=1, BMP580=2, BMP581=3, more than one listed=4, BMP384=5 |
| 16 rails | 27 | ZED/X20 and mosaic P3 INA3221 rail monitor |
| 17 reception | 76 | Current edge assessment against a collector forecast; [layout and rules](RECEPTION.md) |
| 18 reception event | 76 | A retained local journal transition; never advances the live evaluator |
| 19 snapshot result | 12 | Version, result status, completed scopes, reserved zero, request ID; [contract](RECEPTION.md#repoll-and-submit) |
| 20 reception power | 256 | Current C/N₀ observations plus local and delivered-model comparisons; [version 2 contract](RECEPTION.md#version-2-received-power-contract) |
| 21 reception power event | 68 | A retained local/remote/joint power transition; never advances the live evaluator |
| 23 regulator | 23 | The system regulator's spreader temperature and the Wi-Fi throttle it drives; layout below |
| 24 SHT3x | 7 | The SHT3x humidity sensor beside the HDC (the P3's SHT35); layout below |
| 25 HIH8121 | 8 | The HIH8121 humidity sensor beside the HDC; layout below |
| 26 RTC temperature | 5 | The DS3231M's (or MAX31328's) own temperature; layout below |
| 27 RTC backup | 18 | What the RTC has shown of its backup supply; layout below |
| 29 buffer budget | 41 | Version U8 = 1, capacity bytes and slots U32 each, peak bytes and slots U32 each, queued bytes and records U32 each, cumulative bytes and records appended U64 each |
| 31 ESP32 boot | 11 | Version U8 = 1, ESP-IDF reset code U8, consecutive fault resets U8, journal boot sequence U64 |

Tag 31 accompanies full board reports from firmware 38. The 128-bit boot ID
is already the GNF1 HELLO session, stable through reconnects. The tag adds
no second copy. Older collectors skip it. If the first report lacked a
timestamp, the first timed sensor poll queues a check-in for live monitoring.

The private sample's `session` matches the [journal](../esp32/docs/JOURNAL.md)
boot row's `boot_id`. Its `details.boot` includes `reset_code`, `reset_reason`,
`journal_boot` (decimal string) and `fault_streak` (0–255). A zero sequence
on the wire means no confirmed local record. The count must then be zero
on the wire, the API omits `journal_boot` and returns a null `fault_streak`.
For a recorded boot, a nonzero count requires a panic, interrupt/task/other
watchdog or CPU lockup (4, 5, 6, 7 or 15). Other resets carry zero. The
collector keeps unfamiliar numeric codes with reason `unknown`. An unsupported
version, size or inconsistent count leaves this extension unavailable while
preserving the rest of the report.

Tag 29 accompanies the tag 22 network sample. It takes one atomic snapshot
of the RAM queue. Both peaks and input counters cover the current boot.
Acknowledgements and replay leave the input counters unchanged. A report
can arrive after the queue drains. The peak remains available through that
drain. A missing or invalid budget leaves the network report usable.

Environment mask bits 0/1/2 identify MCP/HDC/BMP respectively; the BMP is the part
tag 15 names, which on the ZED/X20 is the BMP581. Valid requires
ready. Temperature units are 0.01 °C, RH units 0.01%, pressure units Pa. Invalid
measurements must be encoded as zero and are served as JSON `null`; valid zero
is preserved. Valid temperature ranges: MCP/HDC −40…125 °C, BMP −40…85 °C;
RH 0…100%, pressure 30000…125000 Pa.

RTC flag bits: readable=1, oscillator-running=2, backup-enabled=4,
power-fail=8, validated running calendar=16. Unix seconds must be zero without
the last flag; validated calendars cover 2000–2099. On an MCP79412, power-fail
means the part was found holding a record of a main-power loss at some read since
this start. It stays set until the next start, although the part's own flag is
cleared as soon as the record is saved, so that the next loss is stamped.
On the ZED/X20's DS3231M
(and the MAX31328 supported by the same driver),
backup switching is automatic, so backup-enabled is always set with readable;
oscillator-running means the oscillator is enabled and its stop flag (OSF) is clear;
power-fail is never set, because a lost calendar shows as OSF instead. Read/check/event uptimes
cannot exceed snapshot uptime. Last-read fields do not imply a fresh battery test.
A powered battery replacement can preserve the calendar without changing these
flags; they do not identify battery installation or replacement. See the
[RTC service guide](../esp32/docs/RTC-SERVICE.md).

ATECC lock enums: 0 unknown, 1 unlocked, 2 locked, 3 invalid lock byte.
RNG enums: 0 untested, 1 repetition-screening pass, 2 repeating output, 3 I/O error.
Manifest action enums: 0 I/O error, 1 initialization required, 2 recovery required,
3 replacement confirmation required, 4 invalid manifest, 5 use manifest, 6 absent.
A valid UID is a 128-bit kind (`serial128` or `st_uid128`) that is neither all-zero nor
all-FF; an invalid UID is all zero bytes. JSON gives `board_uid_kind` and `board_uid`.
Capability metadata is zero without validation, and capability validation requires a
valid UID.

Tag 10 accompanies the environment component whenever the HDC is ready; it is
absent without an HDC. Collectors that predate it skip it as a bounded unknown
extension; tag 1 still withholds heater-affected HDC values from them.

| Offset within tag | Bytes | Meaning |
|---:|---:|---|
| 0 | 1 | Heater version = 1 |
| 1 | 1 | State: normal=0, heating=1, stopping (off not yet confirmed)=2, recovering=3 |
| 2 | 1 | Flags: trusted UTC available=1, last-run record readable=2 |
| 3 | 1 | Runs since ESP boot, saturating at 255 |
| 4, 8 | 4 each | Seconds at ≥ 95 %RH and at ≥ 98 %RH since boot, normal service only |
| 12 | 4 | Current condensing streak in seconds; zero unless normal |
| 16 | 8 | Unix seconds of the last automatic run, including earlier boots; zero if none |
| 24 | 8 | Latest run's start uptime in milliseconds |
| 32 | 4 | On-time in milliseconds; still counting while heating or stopping |
| 36 | 4 | Cool-down in milliseconds; still counting while recovering |
| 40 | 1 | Stop reason: none yet=0, dry=1, timeout=2, overtemp=3, bus_error=4, sensor_lost=5 |
| 41 | 1 | Validity: humidity before=1, at stop=2, HDC before=4, peak=8, end=16, MCP9808 before=32, peak=64, end=128 |
| 42, 44 | 2 each | Humidity before and at stop, 0.01 % |
| 46, 48, 50 | 2 each | Signed HDC temperature before, peak and at the end of cool-down, 0.01 °C |
| 52, 54, 56 | 2 each | Signed MCP9808 temperature before, peak and at the end of cool-down, 0.01 °C |

With zero runs this boot, offsets 24–57 are zero and the state is normal. A run
always has humidity and HDC temperature before it and a nonzero last-run time;
the last-run time requires a readable record. Only heating has no stop reason.
End-of-cool-down values and a nonzero cool-down time appear only once the state
is normal again. Invalid measurements are zero. Start, on-time and cool-down
cannot extend past the snapshot uptime, and ≥ 98 %RH time cannot exceed
≥ 95 %RH time.

## MAX board sensors (tags 11-13, version 1)

Each environmental report carries a tag when the manifest lists its parts: tag 11 the
MS5607, tag 12 the MAX31856, tag 13 the ICM-45686 or MMC34160PJ (a part that is not
listed reads as not responding). A MAX lists all of them; other boards omit the tags.
Invalid measurements are zero. Multi-byte fields are big-endian.

Tag 11, barometer:

| Offset | Type | Meaning |
|---:|---|---|
| 0 | U8 | Version = 1 |
| 1 | U8 | State: absent=0, calibration PROM rejected=1, ready=2 |
| 2 | U8 | Validity: measurement=1 (requires ready) |
| 3 | U8 | Flags: outside the 30000-110000 Pa full-accuracy range=1 |
| 4 | I16 | Temperature, 0.01 °C, −40…85 °C |
| 6 | U32 | Local absolute pressure, Pa, 1000…120000 |

Tag 12, thermocouple:

| Offset | Type | Meaning |
|---:|---|---|
| 0 | U8 | Version = 1 |
| 1 | U8 | State: not responding=0, configured=1 |
| 2 | U8 | Validity: thermocouple=1, cold junction=2 |
| 3 | U8 | Flags: new conversion (DRDY_N low)=1 |
| 4 | U8 | MAX31856 fault status register: open=1, over/under voltage=2, thermocouple low=4, high=8, cold junction low=16, high=32, thermocouple range=64, cold-junction range=128 |
| 5 | U8 | Configuration: bits 3:0 thermocouple type (3 = K), bit 4 the 50 Hz notch |
| 6 | I32 | Linearized, cold-junction-compensated thermocouple temperature, 0.01 °C |
| 10 | I16 | Cold-junction temperature, 0.01 °C |

Validity needs a new conversion; the thermocouple also needs a clear fault
register, and the cold junction needs none of its three faults. A converter that
is not responding reports no validity, flags or faults.

Tag 13, motion:

| Offset | Type | Meaning |
|---:|---|---|
| 0 | U8 | Version = 1 |
| 1, 2 | U8 each | IMU state, magnetometer state: not responding=0, ready=1 |
| 3 | U8 | Validity: latest IMU sample=1, window=2, magnetometer=4 |
| 4 | U8 | Motion profile: surface=0, aerial=1 |
| 5 | U8 | Governor: still=0, moving=1 |
| 6 | U16 | IMU output data rate in force, 0.1 Hz |
| 8 | U8 | Accelerometer range, ±g |
| 9 | U16 | Gyroscope range, ±°/s |
| 11, 17 | I16×3 each | Latest accelerometer and gyroscope counts; one count is range/32768 |
| 23 | I16 | Latest IMU die temperature, 0.01 °C in 0.5 °C steps |
| 25, 29, 33, 37 | U32 each | FIFO packets decoded, FIFO-full events (samples overwritten), FIFO realignments, rate changes; since boot |
| 41 | U32 | Window: valid samples since the previous queued report |
| 45 | U32 | Window: the time those samples cover, ms |
| 49, 55 | I16×3 each | Window: time-weighted mean accelerometer and gyroscope counts |
| 61, 63 | U16 each | Window: minimum and maximum acceleration magnitude, mg |
| 65 | U16 | Window: maximum rotation-rate magnitude, 0.1 °/s |
| 67 | U64 | Uptime of the latest IMU sample, ms |
| 75 | I16×3 | Magnetic field with the bridge offset removed, 1/2048 G per count |
| 81 | U16×3 | Bridge offset, raw counts (null field reads 32768) |
| 87 | U64 | Uptime of the magnetometer measurement, ms |

Sample uptimes cannot exceed the report uptime. A valid window covers at least one
sample and some time; the window's time over its sample count gives the mix of
rates. Missing IMU samples can be estimated from the rate history, the packet
counter and uptime; overflow events mark when the FIFO filled.

Receiver masks/count indices use u-blox GNSS IDs. Validity bits: current satellite
counts=1, current position fix=2, current MON-RF=4, current NAV-STATUS=8. Current
means no more than 15 seconds old. Count values are zero when stale; RF/status
values retain their last reading and must be interpreted with validity/uptime.
Jamming: 0 unknown, 1 OK, 2 warning, 3 critical. Spoofing: 0 unknown/deactivated,
1 no indication, 2 indication, 3 multiple indications. This is receiver context,
not a replacement for high-rate ReceptionData/JammingStats.

The ZED-X20P's MON-RF jamming flag always reads 0 from HPG 2.00 on, so on that receiver the
firmware enables UBX-SEC-SIG and takes jamming from its jamState instead: 0 unknown, 1 OK,
2 warning (SEC-SIG has no critical state), 0 while its detector is disabled. The "current
MON-RF" validity bit and its uptime then describe the latest SEC-SIG. SEC-SIG readings that
are still unknown when the receiver starts set no baseline, so the first state it reports is
the baseline, as the first MON-RF reading is on other receivers.

### X20 RF evidence

For an X20 warning, read the current fix and satellites used alongside the
receiver's security assessment. A warning can persist through acquisition and
after a 3D fix returns. The affected centers identify GNSS signals the receiver
judges impaired. Finding the source of interference requires a comparison such
as a second receiver observing at the same time or a repeatable hardware change.
The antenna supervisor reports electrical faults. Its OK state is compatible
with RF interference. The u-blox *ZED-X20P integration manual*
(UBXDOC-963802114-12901, R05) explains detector sensitivity and security events
in §3.13.1 (pp. 62–64) and spectrum interpretation in §4.2.3 (pp. 79–80).

GNF1 `JammingStats` (0x05) continues to send the version 1 MON-RF counters.
Version 2 uses a separate record for each of the following measurements. All
offsets below are from the start of the telemetry body. Byte 0 is 2.

| Byte 1 | Source | Layout and meaning |
|---|---|---|
| 2 or 3 | SEC-SIG of that version | Byte 2 contains the native detector enable and state bits. Byte 3 counts assessed centers. From offset 4, each little-endian U4 carries kHz in bits 0–23 and the receiver's jamming flag in bit 24. A missing center has no assessment. |
| 0x10 | SEC-SIGLOG | From offset 2, the complete version 1 receiver payload, including the event count and up to 16 events. Detection 4 means jamming, with event 0 for onset and 1 for clearance. Subtract the reported age in seconds from the sample time. Age 0xffffffff means over 45 days. A receiver restart clears the log. |
| 0x31 | MON-SPAN | Bytes 2 and 3 give the zero-based RF path and total path count. One native 272-byte block follows, including 256 bins in quarter-dB steps, span, resolution and center in Hz, and programmable gain in dB. All paths from one sweep have the same sample timestamp. A ZED-X20P has three paths; a NEO-M9N sends this record alone, for its one path (centre 1583.4 MHz, span 128 MHz). |
| 0x51 | CFG-VALGET | Byte 2 gives the active RAM value of `CFG-SEC-JAMDET_SENSITIVITY_HI` (0 or 1). The observer reads this value. High sensitivity trades additional detections for a higher false-alarm rate. |

The ESP32 sends a fresh SEC-SIG assessment when its contents change and every
30 unchanged reports. It polls history, spectrum and sensitivity every minute,
on a receiver security transition, and on demand with `rf survey` or a remote
snapshot. A completed survey can contain a present, empty event log. Missing
messages remain unavailable. The standalone feeder and collector UBX reader
forward diagnostics present in their input stream.

The authorized observers feed exposes `rf.signal_security`, `rf.security_log`,
`rf.spectra` and `rf.jamming_high_sensitivity` with sample and receipt times.
The live view ages out the assessment after 45 seconds and the other readings
after 90 seconds. The historian keeps the exact bodies as private `jamming`
rows. A sweep's 256 unsigned bin values are encoded as base64 in JSON.
Bin `i` is centered at `center_hz + (i - 127) * span_hz / 256`.
`peak_above_median_db` compares the strongest bin with the median of the
whole path, including the filter shoulders. Compare the same path at the same
gain across surveys. Neither the bins nor the PGA include the gain of the
receiver's internal LNA, so a survey taken with the LNAs in normal gain is not
comparable in level with one taken in low gain. The mode is a setting of the unit
(`rf lna`) that the records do not carry: note it with a survey.
Absolute incident power, transmitter identity, location
and intent require independent evidence. The u-blox *X20 HPG 2.02 interface
description* (UBXDOC-304424225-19967, R03, protocol 50.10) defines the UBX
fields in §§3.14.8, 3.17.2–3 and the sensitivity setting in §6.9.21.

#### Isolate an X20 jamming warning

Read the receiver's gain before anything else. Each `MON-SPAN:` line of a survey ends
with the path's `PGA_dB`, and the AGC in the `RF:` line and in the console's `rf lna`
answer is the same gain as a share of its maximum. A ZED-X20P reporting a PGA of 3 dB
(an AGC of 7 %) on every path has no gain range left. Too much gain ahead of `RF_IN`
for its LNA mode puts it there as surely as interference does, and three boards in
that state flagged every assessed center for as long as they ran. The steps below
cannot separate causes in that state: moving the antenna changed which centers were
flagged and left the warning in place. The mode of the receiver's internal LNAs is a
setting of the unit, low gain (20 to 50 dB at `RF_IN`) unless `rf lna normal` has set
normal gain (17 to 40 dB); in low gain two of those boards held two paths at 11 dB with
no center of theirs flagged
([choosing the mode, and the measurements](../esp32/README.md#the-zed-x20ps-lna-mode)).
If every path is at 3 dB in low gain as well, reduce the gain ahead of the receiver (a
lower-gain antenna or an attenuator that passes the antenna's supply) before judging
the RF environment.

The steps apply to a warning with at least one path above that floor. The receiver
flags a path's own centers when that path runs out of gain: on the same bench, in low
gain, the path that carries L2, E6 and B3 fell to 3 dB for about a second every 12
seconds and its four centers were flagged in some of those seconds, while the other
paths stayed at 11 dB. A warning with such a period, or on one path's centers alone,
points at a signal in that band. Record the AGC of every block with the times of the
flags, and the spectra of that path taken in the same seconds. The observer recognises
warning flags of that kind itself: after four crossings a report long, whole turns of one
4-to-20-second period apart, its console names a `periodic source` with the period and the
centers, and from then on leaves timely warning-level crossings out of its ATTENTION lamp
and its interference events. Critical MON-RF indications always count
([the rule](../esp32/README.md#the-attention-lamp)). The records it sends are unchanged,
so a collector still sees every flag and must make the same judgement for itself.

1. While the warning is active, save the console and request `rf survey` several
   times over a minute. Record the time, antenna position and cable route. Check
   whether the fix is valid, how many satellites it uses and whether the antenna
   supervisor reports an open or short circuit. An electrical fault calls for
   checking the antenna, connector and cable first. A valid fix can coexist with
   impaired tracking.
2. With the receiver still powered, move the connected antenna away from the
   board and nearby electronics. Keep the case, supply and receiver fixed, and
   keep the antenna orientation and sky view as similar as practical. Mark when
   the antenna comes to rest. Take another minute of surveys, then return it to
   the original position and repeat. Record any unavoidable change in sky view
   or cable routing.
3. Compare the same frequencies on the same RF path with matching center and
   span. Record the gain at each position. A repeatable change in the receiver's
   gain is evidence that its front end is responding differently. Compare spectrum
   levels directly only at matching gain. Inspect each feature relative to nearby
   bins across multiple sweeps. Compare the assessed centers, event starts and
   stops, and reception quality over those same windows. Use tracking counts or
   per-satellite C/N₀ where available: `rf signals` on the USB console lists
   each signal's. A missing assessment or missing fix report is unknown.

One such move, measured: an ANN-MB2 lying beside a bare ZED/X20 board read a PGA of
3 / 5 / 5 dB in normal gain, with the two centers of the L1 path flagged and no signal
code-locked. Moved away from the bench it read 13 / 13 / 11 dB with no center flagged
and a fix. With each sweep's PGA taken off, the level beside the board had been 11 dB
higher across the L1 path (17 dB between 1590 and 1600 MHz), 7 dB across the L5 path
and 6 dB across the L2 path. The antenna was not returned, so what beside the board
radiated was not narrowed further
([the measurements](../esp32/README.md#the-zed-x20ps-lna-mode)).

From the `go` directory, run
`go run ./cmd/rfsurvey compare original.log moved.log returned.log` on USB logs
from the three resting windows. The report counts flags and assessments per
frequency, lists the measured gains and checks which centers changed and
reverted. With two logs it shows the initial comparison.

| Observation | What the operator can do next |
|---|---|
| Some centers clear at the new spot while ATTENTION stays lit | Check whether those same centers flag again on return. A repeatable change narrows the placement effect to those signals. The centers that stay flagged still need a separate test. |
| A peak weakens at the new spot and returns at the original spot, and the warning follows | This implicates pickup that depends on antenna or cable placement. Repeat a change to just the cable route or one nearby device to narrow the path. |
| Moving the antenna head changes the same flags on return, and rerouting just the loose coax leaves them unchanged | At the original spot, leave the receiver running and switch one nearby nonessential electronic device off, then on. Check for the same flags and gain change in both directions. A match provides a specific device and its cabling to test. |
| A peak follows the move while the same centers stay flagged | The move identifies a placement-sensitive feature. Investigate the remaining warning independently, including the other RF paths. |
| More satellites are used or their C/N₀ improves, with similar spectra and the same warning | Record the improved reception and any change in sky view. Compare the warning on a second receiver observing the same feed at the same time. |
| The warning and spectra persist at both positions | Try a known-good compatible antenna or cable at the same spot, changing one at a time. If they persist, compare receivers simultaneously. With an active antenna and a suitable GNSS splitter, arrange a single antenna-bias supply. A feature present at both independent receivers points toward their shared antenna, feed or RF environment. A feature confined to one warrants testing that receiver's power and board. |

Report the measured impact and which change reproduced or cleared it. Comparing
only the lamps on two receiver models leaves their detection thresholds and RF
conditions unresolved.

### Septentrio receiver context

On the P3 the mosaic-G5's SBF fills the same fields ([SBF-RECEIVER.md](../esp32/docs/SBF-RECEIVER.md)
§6). Counts come from MeasEpoch, and the fix from PVTGeodetic. Both RF fields and their uptimes
come from RFStatus: jamming is OK without detected interference, and with it warning while a fix
holds and critical without one; spoofing is an indication when either authenticity flag is set.
The receiver never reports multiple indications (3).

## INA3221 rail monitor (tag 16, version 1)

Each environmental report carries tag 16 when the manifest lists the INA3221
(`POWER_INA3221`) on a board with rail shunts; other boards omit it. Multi-byte
fields are big-endian.

| Offset | Type | Meaning |
|---:|---|---|
| 0 | U8 | Version = 1 |
| 1 | U8 | State: not responding=0, ready=1 |
| 2 | U8 | Validity: channel 1=1, channel 2=2, channel 3=4 (requires ready and a shunt) |
| 3, 11, 19 | I16 each | Channels 1-3 bus voltage, mV, in 8 mV steps |
| 5, 13, 21 | I32 each | Channels 1-3 shunt voltage, µV, in 40 µV steps, −163840…163800 |
| 9, 17, 25 | U16 each | Channels 1-3 shunt resistance, mΩ; 0 marks a channel the board does not use |

Current is shunt voltage divided by resistance (µV / mΩ = mA). An invalid
channel still reports its shunt resistance with both voltages set to zero.

The ZED/X20 and mosaic P3 share the same channel assignments.

| Channel | Rail | What it measures |
|---|---|---|
| CH1 | `+5V` | Whole-board input after the eFuse |
| CH2 | `3V3_GNSS` | GNSS receiver and antenna feed |
| CH3 | `3V3_SYS` | ESP32 and panel logic |

CH1 includes the loads on CH2 and CH3 as well as the separate sensor supply
(`3V3_SENS`). The INA3221 has no dedicated channel for that supply.

## Regulator spreader and Wi-Fi throttle (tag 23, version 1)

A board whose row names a sensor on its system regulator's heat spreader, and whose manifest
lists that MCP9808 at the row's address, carries tag 23 in each environmental report. On the
P3 it is U47 at `0x1F`, beside the LDL1117's tab; other boards omit the tag. The LDO dissipates
(VIN − 3.3 V) × the `3V3_SYS` current, which Wi-Fi transmission dominates, so the board lowers
the radio's maximum transmit power while the spreader is hot. This is the regulator's
temperature, not the air's: it never enters tag 1 and raises no alarm, and the panel's
ATTENTION lamp ignores it.

| Offset | Type | Meaning |
|---:|---|---|
| 0 | U8 | Version = 1 |
| 1 | U8 | State: not responding=0, ready=1 (a valid reading within the last 60 s) |
| 2 | U8 | Validity: latest temperature=1 (requires ready), peak=2 |
| 3 | U8 | Throttle level: 0 unthrottled, 1–4 |
| 4 | I16 | Latest spreader temperature, 0.01 °C, −40…125 °C |
| 6 | I16 | Highest reading since the previous queued report (or the last one seen), 0.01 °C |
| 8 | U8 | The level's Wi-Fi transmit cap in 0.25 dBm (66, 52, 44, 34: 16.5, 13, 11, 8.5 dBm); 0 at level 0, where the radio's own maximum stands |
| 9 | U32 | Throttle level changes since ESP boot |
| 13 | U32 | Seconds spent throttled since ESP boot, saturating |
| 17 | I16 | Throttle point, 0.01 °C: one level hotter every 30 s at or above it |
| 19 | I16 | Full point, 0.01 °C: the last level at once at or above it |
| 21 | I16 | Release point, 0.01 °C: one level cooler every 120 s at or below it |

The board samples the sensor every 5 s. A failed read never relaxes the throttle, because
without a reading there is no evidence the spreader has cooled; the level holds until the
sensor reads again. The P3's points are 95, 105 and 85 °C, chosen against the LDL1117's
125 °C operating junction and 15 °C/W junction-to-case: engineering values to be confirmed by
logging this tag under sustained Wi-Fi traffic in the closed enclosure. A report is due when
the level, the state or the latest reading's validity changes, or the reading moves 2 °C;
the peak and the counters ride along.

## Humidity sensors beside the HDC (tags 24 and 25, version 1)

The P3 carries two humidity sensors besides the HDC2080 at `0x40`: a Sensirion SHT35 (U45) at
`0x44` and a Honeywell HIH8121 (U44, filtered, through-hole) at `0x27`, for comparison and
for checking enclosure airflow and temperature bias. A board whose manifest lists the SHT35 at
`0x44` carries tag 24, and one that lists the HIH8121 at `0x27` carries tag 25, in each
environmental report. Both are ambient readings, kept out of tag 1 so that its fields mean the
same on every board.

| Offset | Tag 24 SHT3x | Tag 25 HIH8121 |
|---:|---|---|
| 0 | Version U8 = 1 | Version U8 = 1 |
| 1 | State U8: not identified=0, ready=1 | State U8: not answering=0, answering=1 |
| 2 | Validity U8: measurement=1 (requires ready) | Validity U8: measurement=1 (requires answering and fresh status) |
| 3 | Temperature I16, 0.01 °C, −40…125 °C | Status U8: the fetched status bits, fresh=0, stale=1, command mode=2, unused=3; zero when not answering |
| 4 | | Temperature I16, 0.01 °C, −40…125 °C |
| 5 | Relative humidity U16, 0.01 %RH, 0…10000 | |
| 6 | | Relative humidity U16, 0.01 %RH, 0…10000 |

The SHT3x has no identity register. Firmware stops any periodic acquisition, soft-resets the
part and reads its status word; one that passes its CRC with the heater off identifies it. Each
sample is a single-shot, high-repeatability conversion without clock stretching, both words
CRC-checked (SHT3x-DIS datasheet sections 4.3-4.13). The HIH8121 sleeps until a measurement
request, an address-only write; firmware fetches four bytes 60 ms later, the datasheet's
power-on-to-data-ready maximum, and uses only a fresh result (Honeywell technical note
009061-2-EN). A failed conversion or a non-fresh status leaves the values zero, served as
`null`. A report is due when a part's state, validity or status changes, or its reading moves
0.5 °C or 2 %RH, as for tag 1.

## RTC temperature (tag 26, version 1)

The ZED/X20's DS3231M, and the MAX31328 the same driver supports, measures its own temperature
to compensate its oscillator. A board whose manifest lists either carries tag 26 in each
environmental report, read with that sample. It is the RTC's reading, typically within 3 °C
(DS3231M datasheet, DC characteristics), kept out of tag 1 so that its fields mean the same on
every board; beside the MCP9808, HDC and BMP it shows whether one board's sensors agree.

| Offset | Meaning |
|---:|---|
| 0 | Version U8 = 1 |
| 1 | State U8: not answering=0, answering=1 |
| 2 | Validity U8: measurement=1 (requires answering) |
| 3 | Temperature I16, 0.01 °C, in 0.25 °C steps, −128…127.75 °C (the register's range) |

The temperature registers `0x11`-`0x12` hold a 10-bit two's-complement code (DS3231M datasheet
p16, MAX31328 p14); a pair whose unused low bits are set is withheld. A power-on reset loads
0 °C until the first conversion, about 2 s after VCC, and sets the oscillator-stop flag. A zero
is therefore withheld while that flag is set, unless the previous reading this boot lay within
0.5 °C of it. The parts are rated to −45 °C (DS3231M) or −40 °C (MAX31328) and +85 °C;
readings beyond are reported as read. A withheld or failed reading is zero, served as `null`.
A report is due when the state or validity changes, or the reading moves 0.5 °C, as for tag 1.

## RTC backup (tag 27, version 1)

No board can measure its RTC's backup cell. What a board can report is what the RTC showed at
the latest loss of main power it has evidence about, and tag 27 carries that verdict in each
environmental report once the RTC has been read. A board without an RTC sends no tag 27. A
collector that does not know the tag skips it, so this firmware needs no collector upgrade
first; the verdict is simply not served until the collector has one.

| Offset | Meaning |
|---:|---|
| 0 | Version U8 = 1 |
| 1 | State U8: unproven=1, proven=2, lost=3 |
| 2 | Power-down U64, Unix seconds: when main power was lost, for the loss that proved the backup; zero unless proven |
| 10 | Power-up U64, Unix seconds: when it returned; zero unless proven |

- **Unproven:** no loss has shown anything either way. This is the state of a new board, and of
  a board that has never lost main power for long enough to tell.
- **Proven:** the clock counted through a loss of main power. Only an MCP79412 records one, and
  its record must span at least two minutes; the two times bound that loss, on whole minutes
  of the RTC's own calendar, between 2000 and 2099.
- **Lost:** the clock came back from a loss of main power without its time, after this firmware
  had set it. Nothing carried it: no cell, a spent one or an open holder (and on a DS3231M or
  MAX31328, a supply that fell too fast for the switch to the cell).

The verdict is a dated fact about one loss, kept across restarts, and it stands until later
evidence answers it. A lost backup becomes proven when a later loss is counted through, and
unproven when an operator records a battery service or, on a DS3231M or MAX31328, when the
calendar is kept across a power-on. The rules, and what the verdict does not show, are in the
[RTC service guide](../esp32/docs/RTC-SERVICE.md#backup-proof). A station that never loses
power never tests its cell, and a cell that has died since its proof is found out at the next
loss. A report is due when the state or the proving loss changes.

## Timing component (tag 8, version 1)

S3 firmware sends a timing-only record once per second, with reason `check-in`
and zero interference header fields. It does not trigger sensor conversions or
replace the environmental event baseline. Upgrade collectors before firmware:
older collectors that know only tags 1–7 reject an all-unknown timing-only record.

| Offset within tag | Bytes | Meaning |
|---:|---:|---|
| 0 | 1 | Timing version = 1 |
| 1 | 1 | Capture clock = 1 (ESP APB) |
| 2 | 1 | RTC square-wave state: unknown=0, enabled 1 Hz=1, oscillator stopped/invalid calendar=2, alarm/coarse-trim conflict=3, I/O error=4 |
| 3, 4 | 1 each | RTC register readback: MCP79412 CONTROL and OSCTRIM, or MAX31328 control (`0x0e`) and aging offset (`0x10`) |
| 5 | 1 | Validity: relative phase=1, recent TIM-TP metadata=2 |
| 6, 7 | 1 each | Next-pulse TIM-TP flags and reference byte; zero when unavailable |
| 8 | 4 | Actual capture resolution in Hz; zero if unavailable |
| 12 | 4 | Dropped capture queue entries, saturating counter |
| 16 | 8 | Capture start uptime in milliseconds |
| 24 | 4 | Signed RTC minus GNSS phase in ticks, modulo one second in [−0.5, +0.5) seconds; zero when invalid |
| 28 | 8 | TIM-TP receipt uptime in milliseconds; zero when unavailable |
| 36, 116 | 80 each | GNSS, then RTC channel record |

Each channel has the following layout:

| Offset | Type | Meaning |
|---:|---|---|
| 0 | U32 | Flags: enabled=1, hardware count valid=2, fresh rising edge=4, period valid=8, width valid=16, continuous span valid=32 |
| 4, 8 | U32 each | Last period and high width, ticks; zero when invalid |
| 12, 16 | U32 each | Minimum/maximum accepted period since capture start |
| 20 | U32 | Capture discontinuities |
| 24 | U64 | Missing-pulse estimate from observed gaps; separate from actual counts |
| 32, 40 | U64 each | Captured rising-edge records; independent hardware pulse count |
| 48, 56 | U64 each | Continuous span ticks and number of complete rising-to-rising intervals |
| 64 | U64 | Last captured rising-edge uptime in milliseconds |
| 72 | U32 | Hardware counter discontinuities; any ambiguity clears count-valid for this boot |
| 76 | U32 | Reserved zero |

An edge is fresh for 1.5 seconds. Period/width/span validity clears when stale;
counts, extrema and previous span totals remain historical evidence. Zero counts
are valid for an enabled counter that has received no pulses. An unavailable
capture has zero channel flags. Units, clock assumptions, counter limits and
receiver metadata caveats are in [TIMING.md](../esp32/docs/TIMING.md).

## Collector output and retention

`/gnss/api/v2/observers` adds optional `board` in authorized operator,
organization and collection views. Public projections exclude the entire record,
including identifiers, and board-only stations never create public observer rows.
The authenticated GNF1 context selects station and scope; the payload cannot.

`board.latest` is omitted until an environmental/health sample arrives. It contains `received_at`, nullable `sample_time`, `session`,
`sequence`, `hardware_trust`, and `details`. Names/units inside `details.environment` are
`mcp9808_c`, `hdc2080_c`, `bmp388_bmp384_c`, `humidity_percent`, `pressure_pa`.
The existing `hdc2080_c` field carries the HDC2080 or HDC2022 temperature; the
top-level `humidity_sensor` (tag 14) says which part the manifest listed:
`hdc2080`, `hdc2022`, `not_listed` or `conflicting` (the last two measure nothing).
Likewise `bmp388_bmp384_c` and `pressure_pa` carry the barometer that the top-level
`pressure_sensor` (tag 15) names: `bmp388`, `bmp384`, `bmp580`, `bmp581`, `not_listed`
or `conflicting`. ZED/X20 and P3 boards add `rails` (tag 16): `state` and `channels`, each
with `channel`, `shunt_milliohms`, and nullable `bus_v`, `shunt_uv` and `current_a`. P3
boards add `regulator` (tag 23): `state`, nullable `spreader_c` and `peak_c`,
`throttle_level`, nullable `wifi_tx_cap_dbm` (null when unthrottled), `throttle_changes`,
`throttled_s`, and the board's `throttle_c`, `full_c` and `release_c`. It is the regulator's
temperature, separate from `environment`. P3 boards also add `sht3x` (tag 24) and `hih8121`
(tag 25), each with `state`, nullable `temperature_c` and `humidity_percent`, and for the
HIH8121 a `status` (`fresh`, `stale`, `command_mode` or `unused`) while it answers. Boards
whose RTC is a DS3231M or MAX31328 add `rtc_temperature` (tag 26): `state` (`answering` or
`not_answering`) and nullable `temperature_c`, the RTC's own reading, separate from
`environment`. Boards with an RTC add `rtc_backup` (tag 27): `state` (`unproven`, `proven` or
`lost`) and nullable `power_down_unix_seconds` and `power_up_unix_seconds`, set only when
proven. The collector raises the `rtc_backup` event from it ([INTEGRITY.md §5](INTEGRITY.md)).
Component health and identifiers appear under `rtc`, `atecc`, `eeprom`,
`resources`, `receiver`, and `firmware`. `humidity_heater` carries tag 10:
`state`, `trusted_utc`, `last_run_readable`, `runs_since_boot`,
`humidity_at_least_95_s`, `humidity_at_least_98_s`, `condensing_streak_s`,
nullable `last_run_unix_seconds`, and `latest_run` (omitted without a run this
boot) with `start_uptime_ms`, `on_ms`, `recovery_ms`, nullable `stop_reason`,
and nullable `humidity_before_percent`, `humidity_at_stop_percent`,
`hdc2080_before_c`, `hdc2080_peak_c`, `hdc2080_end_c`, `mcp9808_before_c`,
`mcp9808_peak_c` and `mcp9808_end_c`. MAX boards add `barometer` (`state`,
nullable `temperature_c` and `pressure_pa`, `extended_range`), `thermocouple`
(`state`, `type`, `mains_notch_hz`, `new_conversion`, `faults` as a list of
names, nullable `thermocouple_c` and `cold_junction_c`) and `motion`
(`imu_state`, `magnetometer_state`, `motion_profile`, `moving`, `imu_rate_hz`,
`accel_range_g`, `gyro_range_dps`, `imu_packets`, `imu_fifo_overflows`,
`imu_fifo_resyncs`, `imu_rate_changes`, and when valid `latest` with `uptime_ms`,
`accel_counts`, `gyro_counts`, `accel_g`, `gyro_dps` and `temperature_c`; `window`
with `samples`, `span_ms`, `accel_mean_g`, `gyro_mean_dps`, `accel_min_g`,
`accel_max_g` and `gyro_max_dps`; `magnetometer` with `uptime_ms`, `field_counts`,
`field_microtesla` and `bridge_offset_counts`). Hardware status is separate from
administrative identity and never changes receiver capability/liveness counts.

`hardware_trust` is `none`, `open`, `test` or `trusted`: what the collector
verified from the hardware evidence of the session that delivered the sample
([commissioning](COMMISSIONING.md)). It is the one field of a sample the device
did not write. The device supplies everything under `details`, including
`details.update.trust_profile`. Display Trusted hardware only when the
collector verified `hardware_trust=trusted` for that session. The value is `none`
for software feeders, for a collector that pins no manufacturer keys, and for
evidence that failed verification.

`sample_time` is null when the feeder had no accepted wall-clock timestamp.
`received_at` is collector receipt time, including after spool replay. Uptime
orders samples within a boot; it does not establish UTC or replay age. `stale`
becomes true after 11 minutes without a receipt, or when a known sample time is
older than 11 minutes. Unstamped replay age cannot be determined from receipt
time alone. Duplicate/older sequence numbers within the same session do not
replace live samples.

`board.timing` contains a separate `BoardSample`, with pulse data in
`details.timing`. Raw ticks/counts accompany derived `period_ns`, `width_ns`,
`span_phase_ns` and span-average `period_error_ppm`; invalid derived values are
JSON null. Positive period error means the input period is longer than a nominal
ESP second. `rtc_minus_gnss_phase_ns` is wrapped phase, not UTC offset.
`timing_stale` becomes true after five seconds without a receipt, or with an older
known sample timestamp. Individual channel freshness is separate. Next-pulse
TIM-TP metadata is not associated with a specific captured edge.

`board.reception` is an independently paced assessment stream, with
`details.reception` carrying the edge verdict and `collector_reception` carrying
the collector's recomputed counts, alarm, disagreement mask and `per_signal`
flag. `board.reception_stale` becomes true after 15 seconds.
`board.reception_events` retains up to 32 availability transitions, deduplicated
by persistent boot/event identity.
`board.reception_power` similarly carries `details.reception_power` and the
collector's `collector_reception_power` recomputation;
`board.reception_power_stale` becomes true after 15 seconds.
`board.reception_power_events` retains up to 32 tag 21 records in
`details.reception_power_event`, also deduplicated by boot/event identity.
`board.snapshot` retains the latest command result. These reports do not replace
environmental baselines or manufacture GNSS liveness. All use private board
audience rules. [Reception semantics and retention](RECEPTION.md).

`board.last_interference` retains the snapshot associated with the latest changed
event counter and, when available, the preceding report from the same boot as
`before`. That baseline can be up to a check-in interval old, and a report may
describe coalesced transitions. A new boot clears the preceding boot's context.
Retention is bounded live RAM state, evicted after one idle hour and cleared on
authorization-scope reset. This live cache is separate from the persistent
`observer_samples` historian described below. With the historian enabled, board
samples now hold the GNF1 durability watermark until their transaction commits;
without a database, acknowledgment still means receipt only.

The shared [binary fixture](../testdata/observer_details_v1.hex), which includes
a completed heater run in tag 10, is checked by the C encoder and Go decoder.
Host tests cover conversion faults, reporting cadence, receiver transitions,
malformed records, TLS delivery, replay, durability classification, baseline
retention, expiry and private output.

The [timing fixture](../testdata/observer_timing_v1.hex) is shared by the C encoder,
Go decoder and serial plot tests. Timing shares the same private audience rules
and bounded live retention; durable storage uses the separate table below.

## Persistent environmental and clock history

When `[store].dsn` is configured, every valid ObserverDetails sample enters the
existing bounded batch writer. `observer_samples` is a separate private TimescaleDB
hypertable; board samples never enter `nav_frames` or public feed projections.
It stores the original wire body, decoded JSON (including all three temperatures,
humidity, pressure, clock counts/ticks and validity), collector receipt time,
nullable feeder sample time, boot session/sequence and immutable receipt-time
ownership/publication context. Source uptime remains inside the JSON.

The `(source, session, sequence)` replay key is claimed in the **same transaction**
as navigation and board inserts. A failed transaction rolls back its claims;
reconnect replay can retry it. A committed sample is stored once within the ledger
retention window, including after a daemon restart. Queue overflow and exhausted
transient retries withhold acknowledgment. A deterministically invalid database
row follows the existing explicit quarantine policy. GNSS live processing remains
independent of database latency, and the board's finite PSRAM capacity still limits
outage survival. Records already acknowledged by older live-only collectors cannot
be recovered retroactively.

Board samples inherit `[store].raw_retention` (default `7 days`) and
`compress_after` (default `1 day`). The separate table compresses by organization,
source and sample kind. Time partitions use collector ingest time, so an unknown
or replayed feeder clock cannot immediately age a newly received sample out.
Retention deletes old chunks automatically; it is not a keep-forever archive.
[Timescale retention policies](https://github.com/timescale/Tiger-Data-Docs/blob/main/src/content/docs/reference/timescaledb/data-retention/add_retention_policy.mdx)

`navlistener_store_board_rows_total{kind="environment"|"timing"}` counts committed
samples. Existing writer queue/error/drop metrics and historian health apply.
`navlistener_store_rows_total` now counts navigation and board records together.
The live observer API stays separate. Authorized clients can query private
history through [`/gnss/api/v2/observer-samples`](SENSOR-HISTORY.md), with bounded
pages and an explicit current-policy history boundary. It requires native read
credentials and never serves public sensor history. Administrator database
access can inspect retained receipts outside that HTTP boundary.

For example, on an administrator's private database connection:

```sql
SELECT received_at, sample_time, source_session, source_seq, data
FROM observer_samples
WHERE source_id = 'observer-example'
  AND received_at >= now() - interval '1 hour'
ORDER BY received_at, source_seq
LIMIT 10000;
```

Use `kind = 'timing'` for clock history or `kind = 'environment'` for environmental
and health snapshots. Plot using sample uptime within a boot and preserve validity
flags; an unknown UTC sample time remains NULL. Grant access only to authorized
operators; GNSS publication permission does not authorize sharing sensor identities
or board clock history. Existing deployments add the table and policies at daemon
startup; no existing navigation rows are rewritten.

Each row also stores the enrolled `operational_authority_id` and nullable
`manufacturer_authority_id`, plus immutable `authority_evidence` signer/issuer
pins. Software stations have no manufacturer. These private historian fields do
not bypass metadata privacy in public projections. Each row stores the delivering
session's `hardware_trust` and the
`commissioning_fingerprint` of the record that established it, beside the other
receipt-time authority columns. Rows stored before those columns existed read
`none` and an empty fingerprint.
