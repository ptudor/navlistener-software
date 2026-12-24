# Receiver firmware maintenance

## mosaic-G5 P3

The field observer supports an operator-initiated upgrade from 1.0.0 to 1.1.0
on a mosaic-G5 P3. The signed observer pins the regular SUF length and SHA-256.
The vendor image stays outside the source tree. Obtain the [P3 package from
Septentrio](https://www.septentrio.com/en/products/gnss-receivers/gnss-receiver-modules/mosaic-G5-P3#resources)
and extract the regular SUF. The failsafe package has a different purpose and
will fail verification.

1. Keep the board powered throughout. Preserve receiver settings and record
   the latest ReceiverSetup (5902), observer release and reception baseline.
   Plan for several minutes without receiver data and local USB recovery
   if the module does not restart.
2. On the authenticated field origin place the 2,951,209-byte image at
   `targets/receivers/<lowercase SHA-256>.bin` below the catalog base. Check
   the digest against `p3_digest` in the signed source. An ordinary ESP32
   update never downloads this file.
3. Set `receiver_firmware = true` on a dedicated `[[updates.principal]]`
   with the single intended enrollment grant. The ordinary [update controls](UPDATE-OPERATIONS.md)
   carry two additional actions. Use the running observer release and its
   signed channel generation for both. The board must have no staged ESP32 install.
4. Request `stage-mosaic-1.1.0`. The worker probes a recent live P3 identity,
   verifies the signed selection, writes in 4 KiB sectors and checks the image
   in flash. Layout 3 dedicates the first sector of its unmounted spool
   reservation to an ownership marker. The updater refuses an unrecognized
   nonempty partition. ESP32 app slots and the RAM observation buffer are
   independent of this transfer.
5. Wait for the check to finish without an error. Request
   `install-mosaic-1.1.0` with a new request ID. The worker repeats the
   checks, rehashes the flash copy and consumes the command before COM2
   enters upgrade mode. It requires the loader greeting before sending
   any binary data. A failed transfer must time out before configuration
   resumes. The worker never resets the receiver during that interval.
6. Command acceptance only records receipt. Confirm a fresh ReceiverSetup
   from the same receiver with version 1.1.0 and a fresh ReceiverStatus.
   Verify fixes and output statistics, remove the temporary grant and
   take down the origin copy. After interruption inspect the live version
   before issuing a fresh command. Never resume partway through a SUF.

`RECEIVER_VERSION_UNVERIFIED` means the post-transfer identity check
did not confirm the target. Build 32 also used `ARTIFACT_BAD_SIGNATURE`
for this case. If a live P3 already reports 1.1.0, restore its telemetry
and verify the serial number before closing maintenance. Do not reflash
on a missing report. The observer requests ReceiverSetup immediately
after configuration, independently of the recurring stream.

The [receiver reference guide, section 1.20](https://www.septentrio.com/resources/mosaic-G5+P3/mosaic-G5+Firmware+v1.1.0+Reference+Guide.pdf#page=37)
describes the loader and recovery timeout. An update can clear receiver
settings. The observer reapplies its volatile COM2 configuration on restart.

### Comparing reception before and after

Run this from the repository root for each stable window. Set `observer` to
one enrolled observer, `start` and `stop` to UTC timestamps with offsets,
and `report` to a different private output path for each run. Use a
read-only database connection with access to the raw retention interval.

```sh
set -euo pipefail
umask 077
python3 esp32/tools/mosaic_report.py --sql |
  psql -XAtq -v ON_ERROR_STOP=1 -v observer="$observer" -v start="$start" -v stop="$stop" |
  python3 esp32/tools/mosaic_report.py > "$report"
```

The interval includes the start and excludes the stop. Allow at least a
minute for ReceiverSetup and several minutes for a representative sample.
Check the product, version and timestamps in `receiver_setup`. A missing
report or a window spanning two versions cannot establish which firmware
produced a fix. Compare receiver serial numbers separately in the private
archive. The report omits serial numbers and position coordinates.

`matched_epochs` counts valid fixes paired with DOP and ChannelStatus in
the same observer session, GNSS week and millisecond. Compare it with
`valid_fixes` and `three_counts_agree`. The histogram uses the receiver's
PVTGeodetic count for matched fixes. Older collectors stored revision 3
position blocks in the raw navigation archive. The report also reads those
blocks and merges identical duplicates. `distinct_satellites_used` counts
contributors across the whole window. ChannelStatus counts each tracked
satellite once, in order of priority from used to rejected, waiting for
ephemeris and unused. The public count of satellites heard uses navigation
pages and answers a different question. Check the COM2 byte deltas for
output congestion. Counter resets and new sessions start new intervals.

## u-blox bridge design

The u-blox updater below is a design. The firmware does not put a u-blox
receiver into safeboot or write its flash.

## Why

u-blox releases receiver firmware rarely, and its flashing protocol is not published. The
interface descriptions document only UBX-UPD-SOS (backup and restore) in the UBX-UPD class,
and the ZED-X20P integration manual (UBXDOC-963802114-12901, 3.19) says only that an update
runs over UART1, I2C, SPI or USB in safeboot mode. An update is therefore something we must
be able to do once in a while, on the bench or in the field. We should not depend on a
vendor desktop tool being able to reach the receiver.

The plan has three steps:

1. A bridge mode that lets u-blox's own tool update a receiver through the ESP32.
2. Captures of those sessions with an in-line logic analyser, from which we describe the
   protocol in this repository.
3. Our own updater in the firmware, built from that description and fed by the signed
   update path.

Firmware versions belong to the exact module ordering code. The ZED/X20 boards fit the
ZED-X20P-00B, which runs HPG 2.02. HPG 2.10 is listed for the ZED-X20P-01B, a different
ordering code, and is not an update for the -00B. Read MON-VER (`MOD=` and `FWVER=`) before
choosing an image. The updater must refuse an image whose stated product does not match.

## What the vendor documents

- **Entering safeboot.** Hold `SAFEBOOT_N` low at power-up. On the ZED-X20P, sending
  UBX-UPD-SAFE also works (integration manual 3.17). In safeboot GNSS operation stops, and
  the ZED-X20P answers on UART1, I2C and SPI, but not USB.
- **UART1 training sequence.** On UART1 the host first sends the raw bytes `0x55 0x55` at
  9600 baud. These are not a UBX message. The host then waits at least 2 ms before anything
  else. These are the trigger bytes to watch for.
- **SAFEBOOT_N.**
  - ZED-X20P and MAX-M10S: an internal pull-up and an internal 1 kΩ series resistor.
  - NEO-M9N: a pull-up of 30–130 kΩ.
  - MAX-M10S: the pin is tied inside the module to TIMEPULSE through that 1 kΩ, so nothing
    may hold TIMEPULSE low at power-up. On the MAX board it drives the PPS path.
- **RESET_N.** On every one of these receivers it has a 7–13 kΩ pull-up and must not carry a
  capacitor to ground. On the M9 and M10 a reset clears the battery-backed configuration
  and forces a cold start, so treat it as a recovery tool.
- **Power.** Every board can switch the receiver's supply with `GNSS_EN`, and a power cycle is
  a full reset. The safeboot loader is in ROM, so a receiver whose flash image is bad still
  answers in safeboot on UART1. A failed update can be retried.

## Bridge mode

This mode lets u-blox's update tool, on a computer attached to the console USB port, talk
straight to the receiver's UART1 through the ESP32. It is a session, entered and left on
purpose:

- Entered by a commissioning-console command, `receiver bridge <maintenance reason>`, beside
  the `rtc` commands (`CONFIG_NVF_COMMISSION_CONSOLE`). It has no remote command path.
- The reason and the receiver's MON-VER, read just before entry, go into the journal.
- Left only by a reset or a power cycle. Nothing returns the board to normal operation
  mid-session, so a half-finished update is never read back as receiver traffic.

On entry the firmware:

1. stops the receiver task and its UART1 driver, and stops reporting receiver telemetry. It
   records, in the journal and the next ObserverDetails, that the receiver is being serviced,
   so the gap does not read as an outage or as interference;
2. silences the console log, because log text would corrupt the byte stream;
3. copies bytes both ways without interpreting them, at the rate the host asks for.

Copying bytes is easy. Following the host's line rate is the hard part. The tool may move
between 9600 baud (training) and a faster rate (the transfer). The S3's USB Serial/JTAG
console does not tell firmware what line coding the host set. So bridge mode switches the
port to the S3's native USB (TinyUSB CDC-ACM). That stack reports SET_LINE_CODING, so the
bridge sets UART1 to each rate the host chooses. The console returns to USB Serial/JTAG after
the reset that ends the session. If a capture shows the tool keeps one rate, a fixed-rate
bridge on the existing console is enough. In that case this is a build option, not a USB
stack change.

While bridging, the firmware also watches the host-to-receiver stream:

- **Training sequence.** It notes `0x55 0x55` at 9600 baud, and UBX-UPD frames once
  checksum-valid UBX framing is recognised. It journals when an update starts, so an
  interrupted session is visible later.
- **Capture.** It writes a timestamped copy of both directions to PSRAM, in fixed-size
  records of direction, time, rate and bytes. A `receiver capture` command dumps that copy
  after the session. This is a software logic analyser that needs no probe clips, and it
  sees exactly what the receiver saw. It cannot see line timing finer than its own buffer
  latency, which is what the in-line analyser is for.

## Capturing and describing the protocol

Capture with an in-line logic analyser on UART1 TX and RX (and `SAFEBOOT_N`, `RESET_N` and the
receiver's supply, where reachable), with u-blox's tool driving an update through the bridge.
For each receiver family (ZED-X20P, MAX-M10S, NEO-M9N) record:

- how safeboot is entered (pin or UBX-UPD-SAFE), and how long the host waits for the ROM;
- the training sequence, and every rate change with its timing;
- the identification the tool asks for and the answers (chip, flash, current image);
- the transfer: block size, framing, per-block acknowledgement or retry, erase and write
  order, and pauses for flash erase;
- verification and completion: what proves the image was written, and how the receiver
  leaves safeboot;
- one deliberately interrupted session, and the recovery that followed.

Write the description as a protocol document beside this one, with test vectors taken from
the captures. Keep the captures themselves out of Git: they contain u-blox's firmware image.
The description we write is our own work; the images and the vendor tool remain under their
licences. Check those terms before publishing the description.

## Our own updater

Once the description exists, the firmware updates the receiver itself. Only an operator
starts it: a commissioning-console command on the bench, or a signed update request in the
field. A field update is not applied unattended until it has been proven on the bench.

1. **Stage.** The image arrives through the existing signed update path
   ([SOFTWARE-UPDATES.md](SOFTWARE-UPDATES.md)). Its SHA-256, size and target product (the
   `MOD=` and the ordering code it applies to) are in the signed metadata. It is staged
   in the inactive application slot, 4 MiB and free between ESP32 updates, so it survives a
   reset. It is hashed again before use.
2. **Check.** Read MON-VER and compare `MOD=` and the current `FWVER=` with the metadata.
   Refuse a different product, and anything that is not a newer image unless the request
   says otherwise.
3. **Enter safeboot.**
   - On a board whose revision wires `SAFEBOOT_N` to the ESP32 or to an I/O expander: hold
     it low, power-cycle through `GNSS_EN`, release.
   - Otherwise send UBX-UPD-SAFE where the receiver supports it. Failing that, an operator
     holds the board's SAFEBOOT button while the firmware power-cycles the receiver.
   - Then send the training sequence.
4. **Write.** Run the protocol from the staged copy, block by block, with the
   acknowledgement and retry rules the captures show. Journal progress, so an interrupted
   update resumes from the start of the image, never from an assumed position.
5. **Verify.** Power-cycle, read MON-VER, and require the new `FWVER=`. Then run the normal
   receiver configuration and report the result in the update status. Note that the receiver's
   RAM settings are lost at every power cycle, so the firmware applies them again in any case.
6. **Recover.** A receiver left in safeboot still answers on UART1, so the updater retries from
   the staged copy. Power-cycling through `GNSS_EN` is the last resort before an operator
   visit.

## Hardware that makes this easier

On revision A boards the ESP32 drives only the receiver's UART1 and supply.
`SAFEBOOT_N` and `RESET_N` reach test points at best. The hardware repository's revision B
notes add a SAFEBOOT and a RESET button to each u-blox board, so an operator can force
safeboot with no firmware involved. Where a pin is free they also give the ESP32, or the
ZED/X20's I/O expander, a drive-low connection to the same nets.
