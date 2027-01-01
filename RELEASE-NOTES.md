# Unreleased

- Firmware 40 uses ESP-IDF 6.1.1 and the esp-pqc component with Mbed TLS
  4.1.2. A compatible Integrity Station app can set up Wi-Fi on an enrolled
  observer without asking for its token. The observer keeps the token private.
  First enrollment still requires a token. See [Station app setup](esp32/docs/PROVISIONING.md#station-app-setup).

- The private Delivery view separates real-time availability from the
  fraction of records received, including delayed uploads. Firmware 39
  reports the oldest unacknowledged record, ACK progress, gateway probe
  results and queue loss before replay. See [delivery history](docs/NETWORK-DIAGNOSTICS.md#delivery-history).

- The monitoring map uses BKG's stream-derived orbit file while the new UTC
  day's merged file is pending. Older orbits keep the map useful during
  rollover. Independent comparisons resume only with a fresh reference.
  See [the monitoring map](docs/MONITORING-MAP.md).

- The collector supports separate API and feeder readiness probes, draining,
  manual standby promotion and public feed revalidation. A historian now needs
  one extra PostgreSQL session for the active collector lock. Losing that
  session stops the collector. See [the takeover procedure](go/deploy/README.md#routing-and-collector-takeover)
  before upgrading. Event streams report skipped IDs during replay and live
  delivery. New metrics cover queues, processing, commits, pools and ACK delay.

- Firmware 38 gives every ESP32-S3 boot one ID across USB status, the
  persistent boot journal and the collector. The updated collector reports
  reset reasons separately from network reconnects and warns of possible
  boot loops, including faults logged while offline. See
  [network diagnostics](docs/NETWORK-DIAGNOSTICS.md#identify-a-reboot).

- Firmware 37 adds a USB command for enclosed ESP32 observers. Use
  `commission reset-wifi <mcu_mac> WIFI-ONLY` to forget site Wi-Fi and
  return to the protected setup page with enrollment intact. Check the
  [service steps](esp32/docs/COMMISSIONING.md#collector-enrollment) first.

- ESP32 observers have a dark setup page with an optional light theme.
  Enrolled stations need only site Wi-Fi in the browser. Setup checks the
  connection before saving. Hold BOOT until the green row flashes and release
  to change Wi-Fi. Enrollment survives every hold on firmware 36 and later.
  Removing it requires a confirmed USB command. See [Wi-Fi recovery](esp32/docs/PROVISIONING.md#wi-fi-recovery).

- The collector now decodes NavIC L5 from ZED-X20P RXM-SFRBX and existing
  GNF1 word records. It uses the same checks, clock and orbit pairing, and
  secondary messages as the mosaic-G5 P3 path. Tests cover synthetic
  subframes on both transports. Live NavIC validation remains pending.

- ZED-X20P and mosaic-G5 P3 observers can share a read-only TCP stream
  with one computer on a trusted LAN. The USB console command `rf mirror`
  controls access. Recording defaults to off. The X20 adds RAWX observations
  while enabled. The P3 shares its existing SBF measurements and navigation
  blocks. The Go tool `navcapture` records and checks both formats.
  See [local recording](esp32/README.md#record-native-receiver-data-on-the-lan).

- ESP32 observers check the local Wi-Fi path after 120 seconds of queued data
  without acknowledgment progress. A failing link can trigger reassociation
  with another access point while the receiver keeps collecting observations.
  The operator dashboard now shows the age of live observations independently
  of the collector session.

- The ESP32 mosaic-G5 P3 observer now requests and forwards QZSS L6D, QZSS L6E
  and NavIC L5 navigation messages. The collector preserves the raw Septentrio
  blocks for replay. It verifies L6 parity and decodes service headers and
  complete Compact SSR masks at subframe starts. It also checks NavIC CRC-24Q
  and reads clock, orbit and secondary messages. The `svs` feed exposes
  these diagnostics on `J##@64`, `J##@65` and `I##@0`. NavIC tests use
  synthetic data. No corrections are applied or health alerts inferred.

- The collector decodes BeiDou B1C. A u-blox receiver that tracks B1C delivers its B-CNAV1 message
  as three frames, one per subframe, and the collector counted them as `bds_b1c_deferred`.
  It now checks each one (subframe 1 must be an exact codeword and name the receiver's
  satellite; subframes 2 and 3 carry a CRC-24Q) and gives the satellite a `C##@6` row with
  its orbit, clock, health, the B1C signal's integrity flags, the raw accuracy indices, the
  BDGIM coefficients and the BDT-UTC offset. The row is an ordinary decoded row: it takes
  part in the health, discontinuity and `bds_integrity_flag` events, each of which now names
  its own signal. A midi almanac from B1C is kept as its own source, `beidou_bcnav1`, in
  `almanac-records`. Stations gain the `3:5` capability. The frames are stored as GNF1 type
  `0x32` (`BdsCnav1`), the same in the collector, the C feeder and the ESP32. B-CNAV1 carries
  the blocks B-CNAV2 does, and in 40 minutes of one station's frames every B1C ephemeris,
  clock and group delay equalled the B2a set of the same satellite and issue of data bit for
  bit (3,237 frames from 10 satellites, none rejected). Not decoded: the reduced almanacs,
  the earth orientation and BDT-GNSS offset parameters, a page type 60 that is on the air
  and not in the ICD. Septentrio `BDSRawB1C` (4218) now feeds the same decoder, with
  independent checks on the orbit and health subframes. A frame tagged as the B1C pilot is
  now counted as `bds_b1c_pilot_deferred`.
- The collector decodes QZSS L1S, which it counted as `unsupported`. L1S is one message a
  second from each QZSS satellite, carrying two services, and both are served in a new feed,
  `/gnss/api/v2/l1s` (`docs/OUTPUT.md §1.7`), and a new section of the collector page. The
  Sub-meter Level Augmentation Service is differential corrections from thirteen monitoring
  stations in Japan: the feed gives the satellites augmented with the issue of ephemeris
  each correction applies to, and each station's position, health and pseudorange
  corrections, every part only inside the validity period of its message and always from one
  satellite. The disaster and crisis reports are listed once each with their category,
  priority, type and time of issue. All twelve JMA report categories now expose their
  contents, including Japanese place names, warning codes and region-specific values.
  The feed also serves DCX tests, alerts, updates and all-clear messages with the
  issuing authority, instructions and target areas. MT44 NULL updates relay status.
  The raw data remains available for both report types. The reports are passed on under the QZSS DC
  Report service's terms, which ask that its Disclaimer of Liability and Additional Terms of
  Use be shown with them, so the feed carries both texts and the page shows them. A
  satellite that announces a test has its messages set aside for a minute. Every valid
  message also counts as reception: stations gain the `5:1` capability and satellites a
  `J##@1` row with no health (`health_code` 0), which the page labels by what the satellite
  is sending. QZSS satellites rise and set, so a station will raise `capability_signal_lost`
  for L1S between passes, as it does for the other QZSS signals. The frames are stored as
  GNF1 type `0x53` (`QzsL1s`). Checked on 40 minutes of one station's frames (2,384 messages
  from one satellite): the monitoring stations decode to the ICD's coordinates and each
  issue number is the IODE the same receiver decoded from that satellite's LNAV.
  Septentrio `QZSRawL1S` (4228) now feeds the same L1S decoder. The mosaic-G5 observer
  requests and forwards both new SBF blocks.

- The collector decodes the Galileo High Accuracy Service. A station with an E6-capable
  receiver (a ZED-X20P today) already delivered the E6-B C/NAV pages, and the collector
  counted them as `unsupported`. It now checks each page's CRC, recovers the service's
  messages from the pages the satellites relay (a Reed-Solomon code over 255 rows, any k of
  which rebuild a k-page message) and reads the corrections: per satellite, for GPS and
  Galileo, the orbit correction, the clock correction, code and phase biases, and the
  satellites the service says not to use. They are served as a new feed,
  `/gnss/api/v2/has` (`docs/OUTPUT.md §1.6`), with the service's status and the satellites
  relaying it, and shown in a new section of the collector page. The collector reports what
  was broadcast; it does not apply the corrections or judge their accuracy. Every page that
  passes its CRC also counts as reception of E6 from that satellite: stations gain the `2:8`
  capability and satellites an `E##@8` row with no health (`health_code` 0), which the
  collector page labels by what the satellite is sending: the service's messages or dummy
  pages. A station that receives E6 with gaps of more than 15 minutes will therefore raise
  `capability_signal_lost` for it, as for any other signal. E6-B frames are stored as GNF1
  type `0x22` (`GalCnav`); the mapping is
  the same in the collector, the C feeder and the ESP32, and frames from firmware that still
  sends type 0 are stored under `0x22` too. The decoder reproduces both worked examples of the
  ICD and its generator matrix, and was run on six hours of pages from one station (7,172
  pages, 157 messages read, none inconsistent). Not decoded: Septentrio's `GALRawCNAV` block.
- A station reports when its RTC's backup did not hold. No board can measure its cell, so
  the firmware judges it by what a loss of main power showed and keeps the verdict across
  restarts: `unproven`, `proven` (the clock counted through a loss, which an MCP79412
  records) or `lost` (the clock came back from one without its time, after the firmware had
  set it). A part that was never set is not a loss. The verdict rides in a new tag 27 of the
  board report; a collector that does not know the tag skips it, so this firmware needs no
  collector upgrade first. The collector serves it as `rtc_backup` in the board's details and
  raises an `rtc_backup` event while a station's backup is `lost`, in the audiences that
  receive board reports. The loss is answered by a later loss the clock counts through, by
  `rtc battery` on the console, or, on a DS3231M or MAX31328, by the calendar being kept
  across a power-on. That last is weaker than a proof: those parts keep no record of a loss,
  and a reset button reads as a power-on too (`esp32/docs/RTC-SERVICE.md`, Backup proof).
  Integrity Station shows the verdict with the board's real-time clock and counts a lost
  backup among the station's conditions. Tested on built inputs and host tests; no board has
  yet been taken through a power cut on this firmware.
- `antenna_fault` is raised for a C/N₀ collapse with no jamming signature, as the event
  table already said it was. A station that has had five satellites locked and now has none,
  while its receiver keeps reporting and shows no AGC departure, CW tone or jam flag, has
  lost its antenna path: the antenna, its cable or its view of the sky, which the event
  cannot tell apart. Any of those three signs leaves the loss to the jamming and degradation
  events. The event names its evidence in `cause`: `short` or `open` from the receiver's own
  supervisor, or `signal_loss`. It applies to stations that report MON-RF bands, and only to
  one the collector has seen tracking since it started. Tested with built inputs
  (`go/cmd/stationreplay`); not yet with a recorded disconnection.
- A `station_rf_degraded` event that includes a Septentrio front end's gain rise says where to
  look: its message adds that less power is arriving and to check the antenna, its amplifier
  and its cable, and its parameters carry `antenna_path`.
- A restart no longer replaces the historian's compression and retention policies when they
  already match the configuration. Every start used to remove and add all ten, which gave each
  job a new id, discarded its run history and made all ten due at once. A server with
  `timescaledb.max_background_workers = 8` then logged `failed to launch job ... out of
  background workers` for four of them on each start; those ran later, on retry. A policy is now
  replaced only when it is missing, unscheduled, duplicated or holding a different interval.
  Tested against TimescaleDB 2.25; on a 2.31 deployment the new comparison was run read-only
  and found all ten installed policies already as configured.
- The collector warns at startup when its database role's `CONNECTION LIMIT` is below what its
  pools can open. The historian pool and the authorization pool usually connect as one role,
  and PostgreSQL counts both against that role's limit, across databases. A limit of 8 under
  pools of 6 and 3 worked until both were busy together, then refused connections with `too
  many connections for role`, seen as retried event writes and failed authorization rechecks.
  The warning names the role, its limit and the pools' total.
- The independent reference-orbit check no longer warns about every satellite after a
  restart. A position is propagated for a whole second, the one the feed serves as `tow`,
  but it was stamped with the collector's tick, which falls at whatever fraction of a second
  the process started on. The check evaluates its reference orbit at the stamp, so each
  satellite read as far from its reference as it travels in that fraction: 2.0 to 2.5 km on
  a run whose tick fell 0.79 s into the second, over the 1 km bound, for all of them, and
  less than the bound on a run that happened to start early in a second. Positions and
  almanac positions are now stamped with the second they were computed for. No orbit was
  wrong; `reference_orbit_divergence` warnings from before this change are not evidence.
- A Septentrio receiver's Galileo alert page is recorded. An alert page is sent as one
  sub-page on each band at the same epoch, which the receiver delivers as a page built from
  both bands; the collector kept every such page as reception only. One that passes the
  I/NAV CRC as an alert page now gives the alert evidence a u-blox frame gives. Tested with
  a built page: no alert page has been captured.
- A Septentrio receiver's navigation pages are decoded centrally. Until now the collector
  kept them raw and counted them as reception, apart from GPS and QZSS L2C and L5, so a
  satellite heard only by a Septentrio station had no health, orbit or clock in the feed.
  Each verified page is now rebuilt as the frame a u-blox receiver delivers for the same
  broadcast and goes through the same decoder: GPS and QZSS L1 C/A, GLONASS L1OF and L2OF,
  Galileo E1 and E5a with the E5b status subset, BeiDou B1I and B2a. A page must pass the
  collector's own parity or CRC and identity checks, and one that fails gives nothing. On
  three minutes of a mosaic-G5 P3's output every one of 966 verified pages passes, and the
  598 that a u-blox receiver also delivered are the same messages bit for bit. Not decoded:
  an I/NAV page built from both bands, a BeiDou GEO's D2 message, B2I, QZSS L1 C/B and SBAS.
  No QZSS satellite was in that capture (`docs/CONSTELLATIONS.md §2.2`).
- BeiDou B3I D1 is decoded from both receiver families, on its own `C##@4` row. Its subframes
  1 to 3 are the B1I subframes bit for bit in the same capture, and its clock takes no group
  delay because the broadcast clock is referenced to B3I. The almanac is still taken from B1I
  only. A u-blox receiver's B3I D2 frames stay reception only and are now counted under
  `bds_d2_deferred`; the `bds_b3i_deferred` label is gone.
- A GLONASS `R##@2` row serves the satellite's health once an L2OF string has carried the
  health words. The strings were already decoded into the `R##@0` entry; the L2OF row still
  carries no orbit and is not detector input.
- Upgrade note: a dial `[[ingest]]` source of type `sbf` no longer takes `capture_only`,
  because its navigation pages are decoded into live state. Remove the key; `-check-config`
  rejects it. `rtcm` and `ntrip` sources still require it.
- A NEO observer reports a jamming state. The NEO-M9N's jamming and interference monitor is
  off by default, and MON-RF then says `unknown`, as every NEO did. The firmware now sets
  `CFG-ITFM-ANTSETTING` to an active antenna and `CFG-ITFM-ENABLE` in the receiver's RAM,
  with the receiver's own thresholds. On one board the receiver acknowledged both and the
  state read `OK` from its first fix on, about a minute after a restart; before a fix, and
  with no antenna, it stays `unknown`. No interference was present to show a warning.
- `rf survey` and the once-a-minute spectrum work on a NEO-M9N, which answers with one RF
  path (centre 1583.4 MHz, 128 MHz wide) and the gain of its amplifier. That gain is the
  reading that says how hard an antenna drives the receiver: the NEO-M9N takes at most 30 dB
  ahead of `RF_IN` and has no internal gain setting (`esp32/README.md`, The NEO-M9N's
  antenna gain).
- A u-blox receiver's NMEA output is turned off, unless the unit is set to allow it. The
  observer uses only UBX, and the sentences were most of the bytes on the receiver's line.
  `rf nmea` on the USB console reports the unit's choice and the sentences counted, and
  `rf nmea on` or `rf nmea off` saves it in the `nvf_rx` NVS namespace and applies it at
  once. Checked on a NEO-M9N: the count stopped, rose again with `on`, and stopped with
  `off`. The ZED-X20P's and the MAX-M10S's lists carry the same key and have not been run.
- The log no longer warns `no UART bytes observed; check GNSS power` at every start. The
  first status report comes as the receiver task begins, a tenth of a second before a
  healthy receiver's first bytes; the warning now waits five seconds.
- A NEO observer's manifest names its barometer exactly. The board's U2 is a BMP388 in the
  BOM and a BMP384 on the first-article lot; the two data sheets give one register map,
  chip ID, trimming table and compensation formula, so the driver is unchanged and only the
  manifest can say which is fitted. The discovery library gains `PRESSURE_BMP384` and its
  NEO list takes the barometer from the batch, with no default: a manifest-initialization
  build for a NEO needs `NVF_MANIFEST_BARO=bmp388|bmp384` beside `NVF_MANIFEST_HDC`. The
  firmware logs and reports the part the manifest names (`BMP384 temperature=…`, and
  `pressure chip ID=0x50; BMP388/BMP384 family verified (the manifest names the BMP384)`),
  ObserverDetails tag 15 sends the BMP384 as part 5 while part 1 now means the BMP388
  alone, and the collector's `pressure_sensor` is `bmp388` or `bmp384` where it was
  `bmp388_bmp384`, as is the name a station's barometer policy gives. No unit reporting to
  a collector had a manifest that named either part, so part 1 had not been sent.
  `bench_check.py --expect neo --barometer bmp384` holds a board's manifest to the part.
- A manufacturing image can correct a manifest that was written with the wrong batch part.
  `NVF_MANIFEST_CORRECT=1` beside `NVF_MANIFEST_INIT` builds the initialization image with
  `NVF_MANIFEST_FACTORY_CORRECT`: where the stored manifest is, byte for byte, the same
  board revision's list for the other humidity sensor or barometer, it writes the list for
  the selected parts and reads it back, and it leaves any other manifest as it is
  (`esp32/docs/COMMISSIONING.md`, A manifest written with the wrong batch part).
- `rf signals` on the USB console lists every healthy signal the receiver has code lock on,
  with its C/N0 and its satellite's elevation, as one `NVF-RF-SIGNALS {json}` line:
  `["G05","L1C/A",45,61]` for each, a data and pilot pair as one entry. The same signals
  read before and after a change of antenna, cable, place or LNA mode say what the change
  did to reception, a comparison that took a diagnostic build before. Checked on a
  ZED-X20P. A Septentrio receiver fills the same list and has not been tried.
- An observer no longer holds its ATTENTION lamp for a rotating radar. A long-range L-band
  radar turns once in 10 to 12 seconds inside the band of GPS L2, GLONASS L2, BeiDou B3 and
  Galileo E6, and a ZED-X20P in its sight flags that path's four frequencies as jammed for
  one report at each crossing of the beam: about 30 km from one, 148 of 152 turns were
  flagged, the lamp was lit 88 % of the time, and the receiver's lower detector sensitivity
  left 47 of 50 turns flagged. The firmware now learns such a source from the flags' timing:
  four warning-level crossings one report long, on the same frequencies, whole turns of one
  period of 4 to 20 seconds apart; adaptation remains in that range, and a source at its
  very edge keeps its place when a report comes some milliseconds early or late. Once it is known,
  warning flags that begin when a crossing is due on those frequencies are neither a cause
  for ATTENTION nor an interference event. They become unexplained after 3.5 seconds even
  without another RF report. Critical MON-RF indications always count and never train the
  tracker; warnings that outlast a crossing, come when none is due or name other frequencies
  count as before. Two
  misfits in a row or ten turns of silence forget the source, and so does a restart, after
  which the lamp lights for the first four crossings. The console logs `periodic source:
  warning flags for one report every 12.0 s on … MHz`, `rf lna` gives `periodic_ms`, and the
  display's GNSS page reads `PULSE 12s`. The telemetry is unchanged and still carries every
  flag (`esp32/README.md`, The ATTENTION lamp).
- A ZED/X20 observer sets the mode of its receiver's three internal LNAs, low gain unless
  the unit is set to normal gain. In normal gain, the ZED-X20P's default, the receiver takes
  17 to 40 dB of gain ahead of `RF_IN`, and in low gain 20 to 50 dB. With a survey antenna
  whose amplifier is given as 38 ± 2 dB, three boards on an indoor bench sat in normal gain
  at the lowest programmable gain they report (3 dB on all three RF paths, AGC 7 %) and the
  receiver flagged every frequency it assessed as jammed, through a 3D fix, so the ATTENTION
  lamp stayed lit. In low gain two of them read 11 dB on two paths with none of those
  paths' frequencies flagged, thirteen changes of mode on one board moved the flags with the
  mode each time, within about six seconds, and C/N0 was no lower (0.4 dB higher on average
  over 290 paired signals). The mode is kept per unit in the `nvf_rx` NVS namespace: `rf lna`
  on the USB console reports it with each RF block's AGC and the flagged frequencies, and
  `rf lna low` or `rf lna normal` saves it and applies it at once, for an antenna that
  brings less than low gain takes. The display's SYSTEM page shows it beside the receiver.
  The modes apply only from a restart of the GNSS subsystem, so the firmware reads the
  setting first: a receiver that holds it, as after a restart of the ESP32 alone, logs
  `already set` and keeps its fix, and otherwise the write is followed by a UBX-CFG-RST of
  the GNSS subsystem alone, a hot start that leaves the rest of the RAM configuration in
  place. The bench report's `receiver.config` counts 15 settings on a ZED-X20P, the three
  LNA keys as one, accepts `already set` and names the unit's mode. With its gain in range
  the third path, which carries L2, E6 and B3, showed what normal gain had hidden on that
  bench: a narrow signal near 1282.5 MHz that took the path to its floor for about a second
  every 12 seconds, when the receiver at times flagged that path's four frequencies alone.
  An RF survey taken in normal gain is not comparable in level with one taken in low gain,
  and a jamming warning with the PGA at 3 dB on every path points at the gain ahead of the
  receiver before it points at interference (`esp32/README.md`, The ZED-X20P's LNA mode;
  `docs/OBSERVER-TELEMETRY.md`, Isolate an X20 jamming warning). A u-blox ANN-MB2 (23 dB
  at the end of its 5 m cable) was in range in both modes: 13 / 13 / 11 dB in normal gain
  and 24 / 22 / 19 dB in low gain, with no frequency flagged and the same C/N0 (0.25 dB
  apart on average over 194 paired signals, standard error 0.23 dB). Lying beside the bare
  board the same antenna heard 6 to 11 dB more and no satellite, which the receiver
  flagged in normal gain, where the L1 path sat at its floor, and did not in low gain.
- A ZED/X20 observer drives a status display on its display header. H3 takes the common
  128×64 SSD1306 I2C module at `0x3c`, which the firmware looks for every two seconds, so
  it can be fitted or removed while the board runs; a board without one logs a single line
  and runs as before. Seven pages follow one another every six seconds: the UTC clock with
  its origin, the fix and its accuracy, the uplink, the collector link and the weather in
  the box; satellites per constellation with the antenna, jamming and spoofing states;
  signals per band with a C/N0 bar for each satellite; the network, or the setup network's
  name and address on a board not yet provisioned (the setup password stays on the label);
  the sensors and supply rails; the board, serial and firmware; and, while the ATTENTION
  lamp is lit, what it is lit for, shown at once when a cause joins. A short press of BOOT
  holds the next page for a minute, and the armed configuration reset takes the whole
  display. The display shares the I2C bus by writing only the bytes that changed, 32 to a
  transfer at most, and by staying off it while the panel chain is read back and while the
  secure element is in session; on the bench that came to about 200 bytes a second. Its contrast follows the panel brightness, the
  picture moves a pixel a minute to spare the panel, and `oled status`, `oled rotate`,
  `oled off`, `oled on` and `oled dump` on the USB console report on it, turn it for a
  module mounted the other way up, blank it and print its frame as text. The receiver
  status keeps a fix's horizontal accuracy estimate and PDOP from NAV-PVT for it
  (`esp32/README.md`, Status display).
- Reading a board's identity no longer fails while another part on the I2C bus is being
  spoken to. The ATECC wakes on any 60 µs of SDA held low, which a zero byte sent to another
  part is, and goes back to sleep when its watchdog ends, 0.7 to 1.7 seconds later. A session
  opened on a part already awake had only the rest of that time, and a read of its serial or
  its attestation record failed when the time ran out between commands. A session now puts
  the part to sleep first and wakes it afresh, so the whole watchdog period is its own.
  ESP-IDF 5.5 also refuses to remove an I2C device while any transfer is in flight on the
  bus, and leaves it allocated: the handles that were added and removed around each identity
  read are now added once and kept. With a display on the bus written to every second, two
  of 15 reads of the secure element's serial had failed before the first change and three
  of 30 reads of the board's serial before the second; after both, 45 of 45 were complete.
- An observer with the 162mm panel lights its red ATTENTION lamp for what the receiver
  itself reports. Until now the lamp followed only the reception alarm, the observer's check
  against the collector's forecast, so a receiver that reported jamming lit nothing. It is
  now lit while the receiver indicates jamming or spoofing, while an RF block's antenna
  supervisor reports a short or an open circuit, while the receiver has sent no navigation
  solution and no satellite list for 15 seconds (once the observer has run for a minute),
  while the INA3221 holds a rail alert, and while a reception alarm is active. For critical
  jamming, which is jamming with no fix, and for spoofing it flashes with the alarm
  pattern's 250 ms; otherwise it is steady. Each of the receiver's causes is held for ten
  seconds after its last report, and the console names the causes whenever they change
  (`attention: jamming warning; the panel's ATTENTION lamp is lit`). The lamp shows the
  receiver's own flags as it gives them and does not say where the energy comes from; the
  telemetry is unchanged. On the bench a ZED-X20P reported a jamming warning with its AGC
  at 7 % on all three RF paths, and the lamp lit with it (`esp32/README.md`, The ATTENTION
  lamp).
- An MCP79412 observer can show that its backup cell works. The part cannot sense its cell,
  but it stamps each loss of main power from its own calendar, when the power goes and when
  it returns. The firmware now saves each record it finds on a running clock and clears it,
  so that the part stamps the next loss; before, the first record stayed and later losses
  went unrecorded. Stamps at least two minutes apart are more than a minute counted on the
  backup input, which a board without a working cell cannot do. That record is kept as the
  backup's proof and named in the boot log and in `rtc status`, where the log used to say
  "battery presence unverified" for good. A shorter loss is logged and proves nothing, and
  the proof is withdrawn if the part later shows it lost its backup as well. The telemetry's
  power-fail flag now means a loss was found recorded since this start; it used to stay set
  from the first loss on (`esp32/docs/RTC-SERVICE.md`, Backup proof).
- A mosaic-G5 P3 observer tracks satellites down to the horizon and keeps the low ones out of
  its fix. The receiver has two elevation masks, both 5 degrees as shipped: below the
  tracking mask a satellite is not tracked, measured or read, and below the PVT mask it is
  tracked and left out of the position, the time and the pulse. The firmware now reads both
  and sets tracking to 0 degrees and PVT to 10, each only when it differs, so a repeated
  configuration sends the receiver nothing. Satellites near the horizon, which is where the
  distant regional ones are, appear in the forwarded blocks and in the console's list of
  names. The collector's reception checks keep their own mask (20 degrees by default), so
  they and the power baselines are unchanged (`esp32/docs/SBF-RECEIVER.md` §4).
- A mosaic-G5 P3 observer has its receiver track every signal it offers. The receiver starts
  with 20 of its 30 signals on. The firmware now asks which are tracked and adds each missing
  one by name: GPS L1C, GLONASS L2P and L3, Galileo E5 AltBOC, SBAS L5, BeiDou B2b and QZSS
  L6, L1C, L1S and L1C/B. Like the rest of the configuration this is in the receiver's RAM and
  repeated when needed. The command restarts the receiver's tracking loops, so it is sent only
  for a signal that is not on: an observer that restarts beside a running receiver sends
  none, and the receiver keeps its satellites. A signal the receiver does not offer is named
  once in the log and is not a command error. The added signals' measurements are in the
  forwarded MeasEpoch blocks, which grow by about a tenth; their navigation pages are not
  requested yet. A satellite's C/N0 is still its strongest signal's, so it can read a little
  higher where an added signal is the strongest. Once a minute the console names the tracked
  satellites, with elevation and C/N0, and counts the satellites on each signal
  (`esp32/docs/SBF-RECEIVER.md` §4 and §6).
- Station RF baselines heal themselves. A band or front end that has sat away from its
  learned baseline for a day without a break is now learned again at the level it holds:
  the departure is reported for that day, then `rf_trust` returns to 1 and the events clear,
  carrying `baseline_relearned` so a clear of that kind is not read as the interference
  going away. Before, a gain cut was never learned, so a changed antenna or a repair nobody
  announced left a station degraded until its `power_model_epoch` was changed. Set
  `rf_baseline_relearn = "never"` under `[integrity]` to keep that behaviour where the
  hardware is your own and an unannounced change should stay an alarm, or give it another
  duration of at least fifteen minutes. A u-blox band above its baseline still starts again
  after fifteen minutes; a Septentrio front end's risen gain is now held as long as a cut,
  so an antenna unplugged for an hour comes back to the baseline it left. The hold counts
  only time in which the station was reporting, so a station that falls silent while it is
  away from its baseline does not come back healed. The hold survives a collector restart,
  and a baseline checkpoint is now restored by when it was saved (within a day) instead of
  by when its baseline last moved. The setting is part of the operating profile, so every
  station's `config_hash` changes (`docs/DEFENSE-PNT.md §2`). A station that has healed is
  marked for 48 hours: `rf.baseline_relearned_at` in the `observers` feed, with the
  departure that was accepted on the band or front end it happened to, and Integrity
  Station shows it beside the station as recently self-healed. Its RF card now lists a
  Septentrio station's front ends too: gain, gain against the baseline, sample variance and
  pulse blanking.
- The collector decodes a Septentrio receiver's ReceiverStatus block (SBF 4014) and learns a
  baseline for each RF front end's AGC gain, by the AGC baseline's rules on a dB scale. A gain
  cut of 4 dB makes a front end interference-suspect and one of 10 dB is a gain collapse, with
  the same corroboration, `rf_trust` and `jamming_detected`/`station_rf_degraded` events as a
  u-blox AGC departure. A gain rise of 4 dB, which is the antenna path giving less, is a
  `station_rf_degraded` and never a jamming claim. The `observers` feed's `rf` lists such a
  station's `front_ends` (name, `gain_db`, `gain_departure_db`, `sample_variance`,
  `blanked_percent`), and the two events carry `gain_cut_db`, `gain_rise_db` and the front end
  showing each. The thresholds come from one mosaic-G5 P3 and are observational
  (`docs/DEFENSE-PNT.md §2`). Upgrade notes: the `agc` integrity check is version 5 and the
  operating profile gains two thresholds, so every station's `config_hash` changes;
  ReceiverStatus blocks are now stored whole in `rf_samples` as kind `receiver_status` instead
  of in `nav_frames`, and the schema migration widens that table's kind constraint in place
  (an older collector still runs against the migrated database); gain baselines are
  checkpointed in `agc_baselines` beside the AGC ones. Every other SBF block remains
  capture-only.
- The raw-frame historian now creates one-day rather than one-hour TimescaleDB chunks. Production
  measurements put a day of active indexes well inside the memory sizing target, while the wider
  interval avoids thousands of undersized relations and their planner and lock-table overhead.
  Existing chunks are unchanged; upgrades apply the interval to future chunks only.
- Surveyed fixed stations can opt one characterized, vented pressure sensor into regional
  weather context and barometric GNSS-height corroboration. The collector compares 30-minute
  log-pressure tendencies from at least two qualified neighbours within 100 km, exposes missing,
  stale or incoherent context as unknown, and emits `regional_pressure_anomaly` and
  `barometric_height_consistency`. Only an uncertainty-bounded height divergence while regional
  pressure is coherent contributes one lower-only physics domain; local pressure changes and
  ordinary weather do not claim jamming or spoofing. The initial operating points are documented
  in `docs/INTEGRITY.md`, carried in the configuration hash, and require explicit
  `[integrity.station.barometer]` installation qualification.
- Environmental telemetry now reaches two station checks instead of stopping at history.
  `environment_sensor_health` distinguishes invalid, stale, saturated, flatlined, disagreeing
  and calibration-failed sensors; `environment_change` tracks a station-specific temperature,
  humidity and local-pressure baseline, magnitude, rate, 24-hour sustained change and dew-point
  spread. Both are advisory:
  their durable warning events preserve context without changing GNSS assurance or claiming
  jamming or spoofing. The documented operating profile, filter and recovery state are included
  in event evidence and the station configuration hash.
- Integrity Station now decodes and displays the main environment, separately qualified
  barometer, SHT3x, HIH8121, humidity-heater, regulator, and RTC-temperature records. Sensor
  history keeps each physical temperature and humidity channel separate and labels enclosure,
  regulator, and oscillator readings without implying outdoor ambient conditions.
- A collector can send its boards' manufacturer a daily field report: each board
  enrolled under that manufacturer, with the collector's hardware-trust verdict,
  the firmware and update status the board reported, and the hour it was last
  seen. It is off unless the operator sets `[fleet_report]`; boards never report
  to their manufacturer themselves. The format is in docs/FLEET-REPORTS.md.
- `esp32/tools/bench_check.py` tests an assembled S3 board from its console and
  writes a bench report the manufacturer can record against the unit.
- Pre-enrollment QA: `bench_check.py --expect BOARD` holds a board to its
  revision A before it is signed or enrolled, with no Factory CA or network. Every
  part its manifest lists must answer as that part, the receiver must confirm its
  model, and the ZED/X20's W5500 must answer and its panel chain read back.
  `NVF_MANIFEST_INIT` and `NVF_MANIFEST_HDC` build the image that writes a blank
  manifest EEPROM for that sequence (esp32/docs/COMMISSIONING.md). A u-blox receiver
  must acknowledge every setting the firmware makes in its RAM (`receiver.config`), and the
  report gives the UART1 rate the link runs at beside the rate the receiver was found at.
  The console names each key. `receiver.uid` records the receiver's UBX-SEC-UNIQID chip
  ID, `receiver.antenna` fails an antenna SHORT or OPEN (and on the ZED/X20 anything but
  OK), and `receiver.signals` reports the bands tracked. The tool is version 5; its
  reports remain bench report v1.
- The S3 panel plays a boot sequence before it shows reception, the same at every boot.
  A lamp chase comes first: a run of five lit lamps moves along the top row from left to
  right, then along the bottom row, with RTK and ATTENTION at the ends of their rows on a
  24-bit panel, so every lamp is lit once and one that does not light is a gap in the
  run. It takes about three and a half seconds and never lights every lamp at once.
  Then the last 32 bits of the board's EEPROM serial are swept across the columns, green
  for 1 and amber for 0, so a board shows the same sweep at every boot and none when its
  identity was not read. Boots are counted in NVS and the console names the count, so a
  board that keeps restarting shows it (esp32/README.md, Custom-board status LEDs).
- The ZED/X20 console reports the receiver's RTK_STAT pin, which drives the panel's RTK
  lamp: high (no carrier-phase solution), low (RTK fixed) or toggling (corrections in use,
  no fix), one line whenever that changes over 10-second windows.
- The ZED-X20P enables QZSS and NavIC, which every X20 signal plan leaves off, so the
  panel's QZSS and NavIC columns can turn green inside their service regions. It also
  enables UBX-SEC-SIG and takes the jamming state from it: from HPG 2.00 on, MON-RF's
  jamming flag always reads 0, so ZED/X20 boards never reported jamming before. The
  JammingStats records the collector's RF detector reads carry it too: the ESP32, the
  feeder and the collector's UBX reader put SEC-SIG's state in each block's jamState while
  SEC-SIG is current.
- The MAX-M10S tracks GPS, Galileo, BeiDou and GLONASS together: one RAM setting turns
  BeiDou B1I off and B1C, GLONASS and BeiDou on, the combination the M10 needs for all
  four, where its defaults leave GLONASS (and in the SPG 5.10 table BeiDou) off.
- The receiver console logs the u-blox chip ID (UBX-SEC-UNIQID) once, and every 10
  seconds an `RF:` line (jamming and its source; each MON-RF block's antenna supervisor,
  power, AGC, noise and CW suppression) and a `signals:` line (code-locked signals per
  system and kind from NAV-SIG, and the bands they cover). Antenna supervisor changes are
  logged as they happen, SHORT and OPEN as warnings.
- The DS3231M (or MAX31328) RTC's own temperature is read with each environmental sample,
  printed on the console and reported as ObserverDetails tag 26 (`rtc_temperature`), in
  0.25 °C steps. A zero that may be the part's power-on default is withheld.
- The S3 observer sets up over its WPA2 setup network; Bluetooth is off. BLE
  provisioning beside the setup network exhausted internal RAM, so an
  unprovisioned board reset in a loop. The setup label is now a Wi-Fi network QR
  that a phone camera joins. BLE setup remains as the `NVF_BLE_PROVISIONING`
  build option, which does not fit beside the setup network, and the build
  refuses a configuration generated with Bluetooth on.
- The Station app sets an observer up over that network: it reads the Wi-Fi
  label, joins the network, and runs the same Security 2 provisioning and
  `nav-config`, `nav-identity` and `nav-tunnel` endpoints, now served by the
  observer on the browser form's web server.
- The collector reads its authority tables from an optional `authority_file`.
  `navcontrol -authorities` loads the same credential-free file, so the control
  plane no longer needs the collector's DSNs or push TLS key.
- `navcontrol` changes an active enrollment's collections and publication
  without a new device credential, and issues and disables read credentials,
  returning each token once and recording every change by digest.
- Enrollment `publication` and signal selectors use snake_case JSON names that
  match the `[[push.observer]]` keys.
- Collector and firmware clients can retry through matching secondary domains.
- Development setup boots show the persistent setup Wi-Fi credential again.
- The S3 updater verifies signed metadata and firmware, stages downloads, and
  waits for durable observation acknowledgments before unattended installation.
- Release tooling supports separate signing adapters, explicit test keys,
  reproducible builds, resumable publication, promotion, and withdrawal.
- Releases travel on separately rooted tracks: trusted for locked hardware and
  open for boards that are never locked. Devices report which they follow.
- The collector verifies hardware evidence itself. `[[manufacturer_authority]]` pins the
  manufacturer keys; a commissioned device's record and session-bound proof are
  checked in the GNF1 handshake, and every receipt carries the result as
  `hardware_trust` (`none`, `open`, `test`, `trusted`) with the verified
  record's fingerprint. Evidence labels data and never refuses a session.
- An optional signed registry can withdraw a board, including one that is
  connected, and `registry_state` keeps a restart from accepting an older one.
- Board and update output show the verified `hardware_trust` beside the
  device-reported `trust_profile`, and security drift also flags a device that
  reports the trusted track on a session that did not verify as trusted.
- `mfgattest commission-verify` and `registry-verify` check commissioning
  records and registry files offline with public keys only.
- The fresh v1 historian schema retains receipt-time hardware trust, both
  authority IDs, core/commissioning fingerprints and signer/issuer identities.
  Software observers have a null manufacturer authority.
- `navcontrol` provides dedicated Go/PostgreSQL enrollment and service APIs with
  exact Issuing-intermediate authorization, scoped manufacturer/registry policies,
  controlled certificate activation, immutable history and revocation. Explicit
  pairings permit customer-issued credentials on NavListen-manufactured hardware
  without changing manufacturer provenance. No prototype parser or schema
  migration is included.
- A commissioned observer names itself: it connects as the `board-<kind>-<serial>`
  observer ID its commissioning record names, and BLE or browser setup supplies
  only the collector and its token. The Station app reads the name over the
  encrypted `nav-identity` endpoint. Previously the 43-character board name did
  not fit the 32-character station field, so no commissioned board could be
  provisioned under the name its evidence requires.
- Observer IDs beginning `board-` are reserved for hardware enrollment. The
  control plane and its database refuse a software station with such a name, and
  an existing database that holds one stops its upgrade and names the station.
- The collector assesses each station's PNT integrity
  ([station assurance](docs/proposals/STATION-ASSURANCE.md)): position, velocity,
  receiver clock and time checks against the installation configured in
  `[[integrity.station]]`, beside the C/N₀, C/N₀-drop, AGC and receiver-flag checks.
  Authorized observer rows serve the assessment as `integrity`, with every
  check's evidence and the configuration hash. `station_assurance` reports
  confirmed changes, and `spoofing_suspected` now needs two independent physics
  domains, or one with the receiver's own flag.
- Observers and the C feeder send the receiver's solution as telemetry `0x03`
  (NAV-PVT, NAV-CLOCK and NAV-STATUS) and NAV-SAT reception as `0x01` body
  version 2, which adds azimuth, pseudorange residual, quality indicator and
  health. Upgrade the collector first: an older collector discards both as
  malformed. The collector still accepts version 1 reception records.
- A moderate AGC departure is reported as jamming when a simultaneous C/N₀ drop
  across the station's signals accompanies it, for as long as the departure
  lasts, or when a station within 30 km shows interference at the same time;
  the event names those neighbours. Station RF alarms clear at info severity, after five minutes.
- AGC baselines are learned over six hours and restored across collector
  restarts.
- `[[integrity.baseline]]` pairs two co-located stations whose antennas are a
  known distance apart. The `baseline` check compares the distance between
  their positions at each epoch with it, and names a collapse to one position,
  the signature of a single transmitter feeding both receivers.
- The `svs` feed adds `conf_weighted`: the fresh corroborating sources counted
  by vote weight, so a jammed, inconsistent or spoofed station's testimony
  counts for less or nothing. `conf` is unchanged.
- Station events keep a durable copy of the inputs behind them, served by the
  private `/gnss/api/v2/event-evidence`. `stationreplay` reruns the station checks
  over stored inputs or one event's evidence and compares the outcome with the
  stored events.
- Integrity Station shows the assessment on private station details and treats
  `station_assurance` as a station condition.
- The universal ESP32-S3 image recognizes the mosaic-G5 P3 board (`CAT_INTSAT` 5) and
  drives its panel, RTC, sensors, rail monitor and Wi-Fi uplink.
  Single-board P3 test images carry the `gnss-color-mosaic-p3` release family.
- On the P3, the MCP9808 on the LDL1117 regulator's heat spreader throttles Wi-Fi: the
  radio's maximum transmit power steps down from 16.5 to 8.5 dBm while the spreader is at or
  above 95 °C and recovers at or below 85 °C. ObserverDetails tag 23 reports the spreader
  temperature, throttle level and limits as `regulator`, apart from the environmental
  readings; it raises no alarm.
- The P3's SHT35 and HIH8121 humidity sensors are driven when the manifest lists them:
  ObserverDetails tags 24 and 25 report each one's temperature and humidity as `sht3x` and
  `hih8121`, apart from the environment component, with the HIH8121's status bits.
- On the P3, the INA3221's `PWR_ALERT_N` on GPIO41 interrupts on its falling edge: the
  board task reads and logs which rail tripped which limit at once, rather than at the next
  rail sample, and that read releases the latched line.
- The P3's mosaic-G5 is spoken to in SBF on COM2: RAM-only configuration with RTS/CTS flow
  control, 1 Hz PVT, time, measurement, visibility and RF status blocks into the receiver
  status the panel, tag 6, the reception assessment and the RTC use, identity and constellation
  discovery, and a GPIO13 reset pulse, at most every 10 minutes, for a receiver that stops
  answering.
- GNF1 gains the `sbf` push feed, SBF record format 1: the HELLO names the format, the
  WELCOME confirms it, and each Septentrio block travels whole with its own header. The
  collector checks each block's Length and CRC and stores it as it stores a dial-mode SBF
  capture, so it rebuilds byte for byte. `sbf` is a valid feed grant in configuration and the
  control plane. The P3 forwards every block it configures, navigation pages included, and
  pushes on `sbf`: upgrade the collector and grant `sbf` before this firmware reaches a P3,
  since an older collector refuses the session. Of these blocks the collector decodes
  ReceiverStatus only (above).

Trusted rollout remains gated by commissioning and hardware acceptance in
[Update operations](esp32/docs/UPDATE-OPERATIONS.md).
