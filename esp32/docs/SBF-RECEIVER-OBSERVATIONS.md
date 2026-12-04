# mosaic-G5 P3: first-unit observations

A dated record of what the first P3 observer's receiver did where that differs from the
mosaic-G5 firmware reference guide v1.0.1, or from what [SBF-RECEIVER.md](SBF-RECEIVER.md)
assumed before any receiver had run. It is kept so that a report to the receiver's maker, or a
change to the observer, can say what was seen, on which firmware, and how to see it again. An
entry stays open until it is explained or has been checked again on newer receiver firmware.

## 1. Unit and versions

| Item | Value |
|---|---|
| Receiver | mosaic-G5 P3, engine GRB0060 |
| Receiver firmware | 1.0.0 of 2025-07-31 (g794c61); GNSS firmware 2025.04.1 |
| Receiver configuration | Boot file equal to RxDefault. Current differs from it only by the settings of SBF-RECEIVER.md section 4 |
| Permissions | One antenna; Measurement Availability available; every signal `getSignalTracking` lists is permitted |
| Front-end mode | `SingleAnt` |
| Observer | P3 revision A. Universal image built from `90656af` for everything below; `506912e`, which adds the 100 ms pulse, from the end of 2026-11-20 |
| Antennas | u-blox ANN-MB2 and ANN-MB5, each on its own cable |
| References | Firmware reference guide v1.0.1 ("the guide"); hardware manual v2.0.0 ("the manual") |

The receiver's serial number and the raw captures stay with the unit's bench records, outside
this repository.

## 2. How the readings are taken

- **Console.** The observer's log, as `tools/bench_check.py` captures it.
- **Antenna current.** INA3221 channel 2 measures the receiver rail across R75 (50 mΩ, 0.8 mA
  per count). R88 takes VANT from that rail after the shunt, so the antenna's bias current is
  part of the reading. The firmware logs it every 30 s. The bare board reads 173 to 176 mA
  with the receiver searching and nothing on the antenna jack.
- **Diagnostic build.** A temporary build of the same commit, never released. Every 10 s it
  logs a count of the SBF blocks received by number, revision and length; the raw
  ReceiverStatus fields with each AGCState sub-block; and the header fields of PVTGeodetic,
  MeasEpoch, ReceiverTime, SatVisibility and RFStatus. Once after configuration it sends
  read-only commands and logs the replies: `lstInternalFile` for Identification, Permissions,
  Error and SetupError; `getFrontendMode`, `getSignalTracking`, `getSatelliteTracking` and
  `getPVTMode`; `lstConfigFile` for Boot and Current. Reading the Error file clears the
  SOFTWARE bit (observation 4), so the first ReceiverStatus after a power-up is the one that
  shows it.

## 3. Differences from the guide

| # | First seen | The guide says | Observed | State |
|---|---|---|---|---|
| 1 | 2026-11-20 | RxState bit 1, ACTIVEANTENNA, "is set when an active GNSS antenna is sensed, i.e. when current is drawn from the antenna connector" (ReceiverStatus, p. 286) | The bit stayed clear with an antenna drawing about 14 mA, with a 100 Ω resistor at the jack drawing 33 mA, and while satellites were tracked through that antenna | open |
| 2 | 2026-11-20 | ReceiverSetup with OnChange is "generated every 60 seconds and each time a user-command is entered to change one or more values in the block" (p. 301) | Ten blocks a second, 424 bytes each, for as long as the receiver has no time. One a minute, as documented, from the second its time of week is set | open, narrowed |
| 3 | 2026-11-20 | SatVisibility has a 1 s interval (p. 289) | None received while the receiver has no time and tracks nothing; one a second once it does | closed: as intended |
| 4 | 2026-11-20 | RxError bit 3, SOFTWARE, is "set upon detection of a software warning or error" and reset by `lif, error` (p. 287) | Set in the ReceiverStatus blocks after power-up. The Error file's newest trace is an error loading `/config/permissions`, while `lstInternalFile, Permissions` lists a complete permission file | open |

### 3.1 ACTIVEANTENNA stays clear

Two loads were put on the antenna jack with the receiver running, and the receiver rail read
for each:

| On the jack | Receiver rail | Above the bare board | ACTIVEANTENNA |
|---|---:|---:|---|
| nothing | 173 to 176 mA | | clear |
| ANN-MB2 or ANN-MB5 | 186 to 191 mA | about 14 mA | clear |
| 100 Ω resistor, centre to shell | 205 to 208 mA | 32 to 34 mA (3.28 V across 100 Ω is 32.8 mA) | clear |

The resistor was fitted and removed several times over six minutes; the status line, which the
observer prints on every change of this bit, never appeared again after the first. The
overcurrent bit (RxError bit 5) stayed clear throughout, as it should below 150 mA. Later, with
three satellites tracked through the ANN-MB5, RxState read `0x00000030`: time of week and week
number set, bit 1 still clear.

Until this is explained, the bit says nothing about whether an antenna is connected.

### 3.2 ReceiverSetup ten times a second without time

The observer asks for the block with `sso, Res2, COM2, ReceiverSetup, OnChange` and the
receiver confirms the stream as sent. ReceiverSetup has no flexible rate (appendix B), so an
interval in that command would be ignored.

| Receiver time | ReceiverSetup blocks per 10 s (revision 4, 424 bytes) |
|---|---:|
| unset (TOW and WNc at their Do-Not-Use values) | 100, every time, over more than an hour |
| the 10 s in which TOWSET first appeared | 89 |
| set | 0 or 1: one block every 60 s |

Without time the stream is 42,400 of the 44,680 bytes on the line in 10 s, about 39 % of what
115200 baud carries, and all of it is forwarded to the collector. A receiver with no antenna
stays in that state indefinitely.

### 3.3 SatVisibility needs time

The `Res1` stream is confirmed with SatVisibility in it. While the receiver had no time, the
other five blocks of that stream arrived every second and SatVisibility never did. It began in
the same 10 s as the first tracked satellites and arrived every second from then on. The
observer treats elevations as unknown without it, so nothing depends on an empty block.

### 3.4 SOFTWARE error after power-up

The first ReceiverStatus after a power-up carries RxError `0x00000008`. `lstInternalFile,
Error` then lists eight traces from start-up. Seven report files not yet present under
`/config` (`gnssinfo/version`, `gnssinfo/time`, `wad`, `trace_xevents`); the eighth is at error
level: `createPerms Load perms err11:Can't open '/config/permissions'`. The INVALIDCONFIG bit
(RxError bit 10) is clear, and the permission listing is complete. This unit had never had a
fix when the traces were read, so the absent `gnssinfo` files may be nothing more than that.
Read the file again after the unit has held a fix and been power-cycled.

## 4. Acquisition and the antenna's surroundings

For its first hours the receiver tracked nothing with either antenna attached and drawing its
bias current: MeasEpoch with N1 = 0, PVTGeodetic with Mode 0 and Error 1 (not enough
measurements), ReceiverTime with no synchronization bit set. The board and the receiver's
configuration were ruled out first:

- **Antenna bias.** 3.3 V at the jack's centre contact, and the loads of section 3.1 draw what
  they should, so the path from the receiver rail through R88, VANT and the receiver's bias
  feed to the jack carries current.
- **Receiver configuration.** Section 1: factory defaults, every constellation and signal
  enabled, single-antenna mode, permissions in place.
- **The observer's reading of the receiver.** The raw fields agree with the status the
  observer reports.

What settled it was the receiver's own account of its input: the AGCState gain of each front
end, in dB, steady to 1 dB over a minute or more in each case (SampleVar 89 to 109 against a
nominal 100):

| Front end | ANN-MB2, on the bench | ANN-MB5, on the bench | ANN-MB5, moved |
|---|---:|---:|---:|
| GPS L1 / E1 | 16 | 31 to 32 | 39 to 40 |
| GLONASS L1 | 17 to 18 | 33 to 34 | 38 to 44 |
| BeiDou B1 | 18 | 30 to 31 | 40 to 42 |
| GPS L2 | 23 | 43 | 50 to 51 |
| GLONASS L2 | 24 | 43 | 50 |
| BeiDou B3 | 25 to 26 | 43 | 50 to 51 |
| E6 | 26 | 43 | 51 |
| L5 / E5a / B2a | 21 to 22 | 29 to 30 | 36 to 37 |
| E5b / B2b | 21 to 22 | 38 to 39 | 46 to 47 |
| Satellites tracked | none in hours | none in 7 minutes | first in 3 minutes |

The manual gives the pre-amplification ahead of the module as 65 dB less the AGC gain, and
allows 15 to 50 dB of it on a single-antenna module (AGC gain 50 to 15 dB).

- **The RF path to the main input is sound.** The ANN-MB5 is an L1 and L5 antenna, and the
  receiver shows it as one: more noise on the L1 and L5 front ends than on L2, B3 and E6, all
  on antenna ID 0.
- **The bench was the problem.** Moving only the antenna, with the board where it was, took
  about 8 dB of noise off every front end, the bands the antenna does not pass included. The
  receiver tracked its first two satellites three minutes later. RFStatus reported no
  interference at either place (N = 0, Flags 0), so that block does not show a raised noise
  floor of this kind.
- **The ANN-MB2 ran the input near its limit on the bench.** 16 dB on L1 is one step from the
  15 dB floor, about 15 dB more power than the ANN-MB5 delivered in the same place. Its data
  sheet gives a total gain of 23 dB with its cable, which by the manual's formula should read
  near 42 dB. It has not been read in a quiet place yet.

The unit was indoors throughout. During this first acquisition it reached six satellites in
nine minutes away from the bench (three BeiDou, two Galileo, one GPS). It decoded the
leap-second count while PVTGeodetic still reported Error 1. The [bench log](#7-log) records
the later position fix, pulse and RTC synchronization. The settled gains with the jack empty
and the ANN-MB2 gains away from the bench are still open measurements.

## 5. Consequences for the observer

- The status line's "active antenna sensed / not sensed" cannot be relied on while observation
  1 stands. The AGC gains and the raw RxState and RxError words are the fields worth logging;
  the gains are what found the fault of section 4.
- A receiver without time sends ReceiverSetup ten times a second (observation 2), and the
  observer forwards every block. The line budget of SBF-RECEIVER.md section 7 holds once the
  receiver has time, but an observer whose antenna is missing would send the collector
  4.2 KB/s of identical blocks. Forwarding ReceiverSetup only when its contents change would
  bound that.
- Writing the ESP32's flash over USB restarted the receiver each time: its UpTime began again
  from zero, and satellites it was tracking were lost. A reset of the ESP32 alone did not. The
  cause has not been looked for; GPIO13 is the only line the ESP32 has on the receiver's reset.

## 6. Checking again

Read these again after any receiver firmware update and record here whether each open
observation still holds. Until the observer logs the raw fields itself (section 5), reading
them takes the diagnostic build of section 2:

1. ReceiverStatus RxState with an antenna attached and drawing current (observation 1).
2. The 10 s block count for ReceiverSetup before the receiver has time (observation 2).
3. RxError in the first ReceiverStatus after power-up, and the Error file, once the unit has
   held a fix (observation 4).

## 7. Log

| Date | Entry |
|---|---|
| 2026-11-20 | First power-up. Identity, configuration and flow control as SBF-RECEIVER.md section 9 expects (checks 1 and 2). No satellites with ANN-MB2 or ANN-MB5 on the bench. Bias path proved with a meter and a 100 Ω load. Observations 1 to 4 recorded from the diagnostic build. |
| 2026-11-20 | AGC gains read with each antenna. ANN-MB5 moved away from the bench: 8 dB less noise on every front end, first satellites after three minutes, six after nine. Observation 2 narrowed to a receiver without time; observation 3 closed. The receiver accepted `spps, , , , , , 100` and reported a 100 ms pulse. No fix indoors. The unit was left on the universal image of `506912e`, which sends that command at every configuration, with the bench check passing but for the unfitted HIH8121, waiting for its first fix and pulse. |
| 2026-11-20 | First fix and pulse at 05:33 local, 14 minutes after a receiver restart, indoors: up to 17 satellites, pulses 100.000 ms wide with none missing, RTC set from GNSS (SBF-RECEIVER.md section 9, check 5; the board's PPS lamp stayed dark and is a board matter). After a second restart the fix took nine and a half minutes. Front-end gains and receiver temperature logged from `9f8731e`. From `da40a42` the RTC's rate is disciplined: the crystal measured +3.032 ppm and OSCTRIM went from `0xff` to `0x03`, taking the once-a-minute step against GNSS from -7.78 ms to +0.18 ms. |
| 2026-11-20 | Seven and a quarter hours on one fix, indoors, 06:07 to 13:22 local: 12 to 24 satellites (mean 18), position valid in every report, 26,109 pulses with none missing and every width 100.000 ms, no CRC errors, no warnings. Front-end gains held within 1 dB on every band while the board went from 22 to 28.6 C and the receiver from 25 to 32 C; a disturbance at 13:00 moved three of them by 1 dB. The RTC discipline ran 42 windows, measured the crystal between +2.925 and +3.469 ppm as the temperature moved, and changed the trim once; the RTC drifted 5.3 ms against GNSS in seven hours, where the trim it started with would have cost 3.3 s. |
| 2026-11-20 | Receiver USB (USBC2), first attempts, at 14:30 and 14:37 local with the plug each way up: the host sees a device attach and resets the port, and the receiver answers none of eight address requests, either time. The receiver must be seeing VBUS and pulling D+ up for the host to see it at all. The board's USB pads (12 D+, 13 D-, 14 VBUS) agree with a published mosaic-G5 P3 breakout schematic. Not yet told apart: an open or bridged D- between the filter (L3) and the receiver, and the high-speed link, which that cable and hub port had only carried at the ESP32's full speed. A board matter until a direct connection or a meter says otherwise. |
