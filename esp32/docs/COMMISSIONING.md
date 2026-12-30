# Commissioning an ESP32-S3 observer

The firmware's side of [commissioning and hardware trust](../../docs/COMMISSIONING.md):
the microcontroller's own key, the record the manufacturer signs for the board,
and the evidence the feeder presents to a collector. That document is normative
for every format named here. This one describes what the firmware does at the
bench, what is irreversible, and how each step fails.

**Status.** An ESP32-S3 has reached security 15 on its signed factory boot
and security 31 after device-key generation, self-test and automatic sealing.
The complete sealed report persisted across a power cycle. A collector
verified session proofs from locked NEO and mosaic P3 observers and
stored matching board samples and navigation data for each. The P3
also retained its USB enrollment through a power cycle. Deployment
qualification remains open. Follow the
[locked manufacturing and service procedure](LOCKED-OBSERVERS.md) and
[first-burn checklist](#before-the-first-production-burn). A passing
`make -C esp32 host-test` covers the portable logic only.

## What the firmware holds

| Item | Where | Notes |
|---|---|---|
| HMAC key for the Digital Signature peripheral | one eFuse key block, purpose `HMAC_DOWN_DIGITAL_SIGNATURE` | read-protected and write-protected in hardware; software never sees it again |
| RSA-3072 private key | NVS, as ciphertext only the peripheral can use | namespace `hwtrust` in the `update_meta` partition |
| RSA-3072 public key | same namespace, DER SubjectPublicKeyInfo | its SHA-256 names the microcontroller in the commissioning statement |
| commissioning record | same namespace, 252 bytes | signed by the manufacturer; installed at the bench |

`update_meta` is the updater's NVS partition. It is encrypted on a production
build and remains intact during Wi-Fi recovery and enrollment changes.
Keep the copy of the ciphertext in `commission report` for same-chip
restore. Never erase a locked chip. Recovery needs a working signed app,
the original eFuse key, and intact encrypted storage.

Commissioning an open board reads its identifiers, installs its record and can
set its DHCP hostname. In an open build `keygen` and `seal` compile to refusals,
and the built `mcu_identity` component references no eFuse write function and no
key generation (checked with `nm` on the open-profile build).

## Bench commands

The commands exist only on the USB Serial/JTAG console. No HTTP, BLE, SoftAP or
GNF1 path reaches them. A locked unit cannot be reflashed over USB, so the
common field firmware carries them. Its build checks require
`CONFIG_NVF_COMMISSION_CONSOLE`.

Opening a serial port can reset the chip even with DTR and RTS low. Connect
only on a reset-safe bench. Let startup finish and keep the same port open
until the operation completes. A partial line or timeout never authorizes
a second key generation, a separate seal or an immediate power cycle.

Send one line per command. The reply starts with `NVF-COMMISSION-`. A successful
CSR reply also prints the PEM request on the following lines.

| Command | Effect |
|---|---|
| `commission report` | print `NVF-COMMISSION-REPORT {json}` |
| `commission security` | read S3 protection flags, key purposes, and public boot digests |
| `commission label` | query attended setup mode, MAC, and AP name. Use the [private label tool](LOCKED-OBSERVERS.md#4-recoverable-setup-and-the-device-key) for installation |
| `commission enroll <observer-id> <token>` | [prepare an observer](#collector-enrollment) for Wi-Fi-only setup |
| `commission reset-wifi <mcu_mac> WIFI-ONLY` | firmware 37 and later, forget site Wi-Fi, keep enrollment and restart setup |
| `commission erase-enrollment <mcu_mac> CONFIRM` | retire local enrollment and network credentials and restart setup |
| `update status` | read the running slot, layout, updater protections, and update state |
| `commission serial [FACTORY-SERIAL]` | read or set the printed unit serial used for DHCP |
| `commission csr` | sign a CSR for the live observer ID with the existing ATECC slot-0 key |
| `commission credentials <leaf> [<alternate>]` | store one or two base64 DER client certificates for that same key |
| `commission keygen` | **irreversible**: generate the key, burn one eFuse key block, then seal eFuse read protection |
| `commission install <base64 record>` | store the manufacturer-signed record |
| `commission restore <base64 ds context> <base64 public key>` | return the saved ciphertext and public key to the original functioning MCU |
| `commission seal` | **irreversible**: the seal alone, for a board whose `keygen` could not finish it |

To identify a unit in a router's lease table, enter its printed label over USB,
for example `commission serial EX-000123`. Read it back with `commission serial`
and reboot. Ethernet and Wi-Fi then advertise `ex-000123` as the DHCP hostname
(option 12). Each interface uses its own MAC-based client identifier (option 61).
The serial survives a network settings reset. A unit with no serial uses the
SDK's default hostname. Collector enrollment uses the observer ID in the signed record.

`tools/commission_report.py console.log -o report.json` extracts the newest
report from a captured console log and checks its shape. It reads files only; it
never opens a serial port.

The same console carries the RTC's service commands (`rtc ...`,
[RTC-SERVICE.md](RTC-SERVICE.md)) and, on a board with a display header, the status
display's (`oled status`, `oled rotate <0|180>`, `oled off`, `oled on`, `oled dump [page]`,
[Status display](../README.md#status-display)), answered with `NVF-RTC-` and `NVF-OLED-`
lines. On a ZED/X20, `rf lna` reports the mode the unit's receiver is set to for its
internal LNAs and `rf lna low` or `rf lna normal` sets it for the antenna the unit is
installed with ([The ZED-X20P's LNA mode](../README.md#the-zed-x20ps-lna-mode)), answered
with `NVF-RF-LNA` lines; `rf survey` asks the receiver for its RF diagnostics. `rf signals`
lists the healthy signals a receiver has code lock on, each with its C/N0 and its
satellite's elevation, as one `NVF-RF-SIGNALS` line
([README](../README.md#finding-the-onboard-gnss-receiver)).

### Operational client certificates

1. On the GPS USB console, run `commission csr`. Save the text from
   `-----BEGIN CERTIFICATE REQUEST-----` through the matching end line.
   Confirm the sole DNS SAN matches the observer ID from the live board.
2. Give the same CSR and observer ID to both registered Observer Factories.
   Retain each signed leaf and issuance receipt. Submit the CSR and both public
   leaves in one [control-plane enrollment](../../docs/CONTROL-PLANE.md#controlled-enrollment-and-certificate-issuance).
   One available issuer can also supply a single leaf.
3. Encode each public leaf separately, for example
   `openssl x509 -in first.pem -outform DER | openssl base64 -A`. On the GPS
   console send `commission credentials <first-base64> <second-base64>` as one
   line. Wait for `NVF-COMMISSION-OK credentials`. A single argument installs
   a single leaf. The install atomically replaces the previous set in
   `update_meta`. Slot 0 retains the private key. Install the enrollment token
   over USB or with the provisioning form and reconnect.

   The collector and firmware HTTPS clients pass the selected leaf and an
   opaque PSA slot-0 key reference to ESP-TLS. Each connection records its
   own hardware signature. With hybrid TLS 1.3, X25519MLKEM768 establishes
   the session secret and the station authenticates with ECDSA P-256.
4. On a test collector, admit both leaves, then withdraw the preferred issuer
   from the test listener and reconnect the GPS. Confirm a new observation under
   the same enrollment and the other issuer and leaf fingerprint. Repeat with
   the issuers reversed. With neither issuer accepted, the GPS must receive
   no positive WELCOME. Issuing units can stay powered off throughout the test.

### Collector enrollment

Hardware commissioning establishes the observer ID. Collector enrollment
separately authorizes uploads. On firmware 36 and later, after installing
the signed record and setup label, boot normally. To prepare an observer
for Wi-Fi-only setup, send this line over the private USB console.

```text
commission enroll <observer-id> <token>
```

Use the exact commissioned ID and the unique token issued for it by
`in.intsat.net` on port `5580`. Keep terminal logging off. The command
accepts a single token of up to 128 printable ASCII characters without
spaces. It refuses an existing enrollment. Wait for `NVF-COMMISSION-OK
enroll`, then reload setup. The station stays in setup until the site
network is saved. Confirm a collector session after installation. A token
can be stored locally even if the collector would reject it.

**Change site Wi-Fi over USB on firmware 37 and later.** Allow a service
window. Opening USB can restart the observer. A restart loses unsent samples
in RAM. Check the queue and the active enrollment first. Run
`commission serial` and `commission report` on the attached station.
Match the serial, observer and MCU MAC to the service record.
Use `update status` to check the build
and slot. Wait for confirmed firmware with no active or staged update.
Use the twelve lowercase hex digits of `mcu_mac` without separators.

```text
commission reset-wifi <mcu_mac> WIFI-ONLY
```

Expect `NVF-COMMISSION-OK reset-wifi` and a restart. The command requires
active settings. It uses the same storage operation as BOOT recovery and
expires recorder access. Join with the existing label, open a fresh setup
page and verify the enrolled ID and fixed destination without a token
field. For delivery leave site Wi-Fi blank and disconnect. For a site
change save the new network and check a fresh collector session and
paired journal read. If the acknowledgement is missing, inspect the
actual boot and setup state before any retry. Firmware 36 requires
[physical BOOT recovery](PROVISIONING.md#wi-fi-recovery) for this operation.

To retire or replace enrollment, first arrange any replacement token.
Check `mcu_mac` in `commission report` on the attached device. Use its
12 lowercase hex digits without separators and the literal uppercase
confirmation on the same line.

```text
commission erase-enrollment <mcu_mac> CONFIRM
```

This removes the local collector, token, manual name, tunnel, Wi-Fi and
recorder permission, then restarts setup. It preserves the hardware identity,
certificates, signed commissioning record, label, sharing choice and updater.
Revoke the old token separately at the collector. Never use this retirement
command to change Wi-Fi.

### The report

```json
{"v":1,"product":1,"identity_flags":3,"rtc_model_id":1,
 "rtc_present":true,"identity_complete":true,
 "atecc_serial":"…","rtc_eui64":"…","board_uid":"…","board_rev":1,
 "mcu_family":1,"mcu_mac":"…","security":31,"secure_boot_keys_sha256":"…",
 "attestation_record":"…","mcu_key_alg":1,"mcu_public_key_der":"<base64>",
 "mcu_key_sha256":"…","ds_context":"<base64>","key_state":"ready","key_block":4,
 "rd_dis_sealed":true,"record":"…","firmware":"…","trust_profile":"trusted"}
```

- Identifiers are lowercase hex and are read live from the parts: the ATECC
  serial from its configuration zone, the typed board UID from the manifest
  EEPROM, the factory base MAC from eFuse, and an MCP79412's EUI-64 from its
  protected EEPROM block. **An identifier that could not be read is JSON
  `null`, as is an unreadable `board_rev`; nothing is guessed.**
- The RTC is recorded as found, for the unit record. `rtc_present` says the
  board's RTC answered; `rtc_model_id` is then its model, otherwise 0.
  `rtc_eui64` is `null` unless an MCP79412 returned its EUI-64, and
  `identity_flags` matches. The RTC is not part of the board's identity, so
  `identity_complete` covers the board UID, ATECC serial, revision, slot-14
  record and MAC only.
- `attestation_record` is the 72-byte slot-14 record. The ATECC refuses that
  read until its data zone is locked, so an unprovisioned part reports it empty.
- `security` is the statement's security bit field as this chip reports it now.
  **Bit 4 is set only when the key is ready, its block is read- and
  write-protected, and eFuse read protection is sealed.** A keyed but unsealed
  chip reports `key_state: ready` with bit 4 clear (`security` 15, not 31), so no
  trusted statement can be prepared for it; `rd_dis_sealed` says which it is.
  `tools/commission_report.py` rejects a report that sets bit 4 any other way.
- `mcu_key_alg`, `mcu_public_key_der`, `mcu_key_sha256` and `ds_context` are
  populated only when `key_state` is `ready`.
- `record` is the installed record in hex, or empty.

The factory should treat the report as the firmware's account of the board.
Identifiers read independently, with the microcontroller held in reset, are the
check on it.

### `keygen`

Refused unless all of the following hold:

1. Secure Boot is enabled and flash encryption is in release mode. A
   test-profile build may opt out with `CONFIG_NVF_MCU_KEY_UNLOCKED_TEST`; that
   still burns a key block permanently, and the resulting key says nothing about
   what firmware runs on the board. The common field application forbids this option.
2. The chip has no usable or restorable key: no key that is ready, no burned
   Digital Signature block awaiting its ciphertext (`orphaned`; use `restore`),
   and no burned block whose self-test has yet to complete. A block recorded as a
   **fault** does not count: it is spent, and another free block may be tried.
3. A free eFuse key block exists.
4. The eFuse read-protection field is still writable. The bootloader
   write-protects it when it enables Secure Boot unless it was built with
   `CONFIG_SECURE_BOOT_V2_ALLOW_EFUSE_RD_DIS=y`, which the production profile now
   requires. Without it a new key block could not be read-protected, so the
   firmware refuses before anything is burned. A chip that is already sealed and
   has no key can therefore never be given one.

The rules are `nvf_mcu_keygen_refusal()` in the portable core and are host-tested;
every one of them is decided before any eFuse is written.

Then, in order:

1. Generate a 3072-bit RSA key (`e = 65537`) and a 256-bit HMAC key from a DRBG
   seeded by the hardware random number generator. The radio is the entropy
   source whenever Wi-Fi is up, which is the normal state in both setup and
   station mode; otherwise the SAR ADC source is enabled for the duration.
   Expect tens of seconds to a few minutes. The console task drops to the idle
   priority while it works so the task watchdog stays fed, and the identity
   lock is not held during this step: a mutex held for minutes at the idle
   priority would inherit the pusher's priority the moment it asked for session
   evidence, starve the idle task and trip the watchdog mid-burn. Run `keygen`
   on an unprovisioned unit, or stop the pusher first: a session that starts
   while the key is being made has its evidence built from the state before
   the burn, and the key is only re-checked for refusal, stored and burned
   once generation is complete.
2. Derive the peripheral's operands and encrypt them under the HMAC key.
3. **Store** the ciphertext and the public key, marked *staged*.
4. **Burn** the HMAC key into the first free key block. The eFuse API writes the
   key, its purpose and its read and write protection as one batch.
5. Confirm the block's purpose and protection, sign a test message through the
   peripheral, and verify it with mbedTLS under the public key using the same
   RSASSA-PSS parameters a collector uses. Mark the key *ready* and store that.
6. **Seal**: write-protect the eFuse read-protection field, the state the
   bootloader would have left by default. This happens only after steps 4 and 5
   have fully succeeded, and it is not optional: until it holds, the chip does
   not report security bit 4.

Every plaintext buffer is erased as soon as the burn has been attempted,
whichever way the attempt ends.

The commissioning task keeps plaintext RSA parameters, the HMAC key, and Mbed TLS
key-generation allocations in internal RAM. Concurrent TLS handshakes can use PSRAM.
An incomplete self-test leaves the protected key available for another test at boot.

| Interrupted or failed at | Result |
|---|---|
| steps 1–3 | nothing burned; retry |
| step 4, refused while the batch is prepared | the batch is cancelled and the block is still unused; the staged ciphertext is discarded; retry after fixing the cause |
| step 4, error while the batch is committed | the block may be partly burned and is treated as spent; step 5 decides, and normally ends in the hard fault below |
| reset between 3 and 4 | next boot finds a staged key and an unused block, discards the staged data; retry |
| reset between 4 and 5 | next boot finds a staged key and a burned block and runs step 5 |
| step 5 | **fault**: the block is spent and unusable. The firmware reports the block number and records it as a fault. **Nothing is sealed**, so `keygen` may be run again while a free key block remains — a production module has exactly one. A failed self-test is more likely a defect in the firmware or the procedure than in the silicon: find the cause before spending the last block. |
| reset or failure between 5 and 6 | the key is ready and the field unsealed: `security` stays 15 and `rd_dis_sealed` false. Run `commission seal`. The firmware also says so in the log at every boot until it is done. |

A production module uses five of its six key blocks: three Secure Boot digests,
one flash-encryption key (XTS-AES-128, the configured size), and this key. One
remains.

### `seal`

`keygen` seals by itself. This command is the recovery path for a board that
lost power between the self-test and the seal, or whose ready state could not be
stored. It burns the write-protect bit of the eFuse read-protection field; after
it, no further block on the chip can ever be read-protected.

It is refused unless a committed key exists **and passes its self-test at that
moment**: the key is signed with and verified again, its ready state is stored,
and only then is the field sealed. It is a no-op on a chip that is already
sealed and keyed. A chip with a recorded fault and no good key is never sealed,
because sealing it would end any chance of a second key.

An unsealed chip leaves signed firmware able to read-protect a Secure Boot
digest block, which would stop the chip booting. That is why the seal is tied to
the one bit a trusted statement cannot do without.

### `install`

Accepts a 252-byte record and stores it only if its statement:

- is for the observer product;
- exactly names this product, board revision, typed board UID, ATECC serial,
  this chip's factory MAC, and the live 72-byte slot-14 record digest, **all of
  which must have been read successfully**; the recorded RTC is not compared;
- names the key this chip holds, when it names a key at all; and
- claims no lock state the chip does not have.

**The manufacturer signature is not checked on the device.** The firmware holds
no trust root for it, and a collector verifies it on every session. The checks
above exist to catch the wrong board's record at the bench, not to establish
trust.

Installing a new record replaces the old one; this is how a re-commissioned
board receives its next generation.

### `restore`

For a unit that lost its DS context but can still boot and open encrypted
storage. It requires a burned, fully protected Digital
Signature key block, and stores the supplied ciphertext and public key only
after a signature made with them verifies on this chip. Every protected Digital
Signature block is tried, so a recorded fault in a lower block does not hide the
good key above it. A context from another chip, or a mismatched public key,
fails that test and changes nothing. A restored key on a chip that was never
sealed still needs `commission seal`.

### What the commands can do to a unit in the field

Someone with physical access to the USB port can read the report, which holds
only public values and ciphertext. Protect physical access. An operator in
setup service mode can replace a lost label after clearing network settings.
A sealed unit cannot generate a second device key. Local record checks
reject a different identity. A collector holding the current registry
rejects a superseded record, even if it has a valid signature.

The display's commands read what the display shows and change how it shows it:
its rotation, which is saved, and whether its panel is on, until the next start.
The display never shows the setup password, so `oled dump` cannot print it.

## Presenting evidence

When a record is installed, every connection to a collector carries evidence
([§6](../../docs/COMMISSIONING.md#6-gnf1-evidence-exchange)):

1. The firmware re-reads the permanent and declared replaceable identities,
   slot-14 record, MCU security state, Secure Boot key digest, and MCU key, then
   compares all of them with the installed statement. Any mismatch suppresses
   the entire evidence exchange for that session.
2. After the TLS handshake the pusher exports 32 bytes of keying material with
   `mbedtls_ssl_export_keying_material` under the label
   `EXPERIMENTAL-navlistener-mcu-proof-v1`
   (`CONFIG_MBEDTLS_SSL_KEYING_MATERIAL_EXPORT`). Verify the negotiated TLS
   version and the session export. TLS 1.2 requires the extended master
   secret. Exercise the field TLS 1.3 profile separately.
3. For a record that names a key, the firmware signs the proof digest through
   the peripheral with RSASSA-PSS (SHA-256, MGF1-SHA-256, 32-byte salt).
4. The HELLO carries `"evidence":true` and one EVIDENCE frame (`0x0A`) follows
   it immediately, before anything is read.

An existing build directory keeps its generated `sdkconfig`, so it does not pick up
the export option by itself; the build wrapper warns about the difference. Build in a
fresh directory. A build without the option still runs, and behaves as below.

If the keying material cannot be exported, the key is not ready, or the
peripheral does not sign:

- an **open or test** record is presented alone, without a key or a proof;
- a **trusted** record is not presented at all. A trusted record without its
  proof would only be rejected, so the HELLO carries no flag and the collector
  answers `none`.

Either case is logged, and a withheld trusted record is journaled.

The collector's answer arrives in WELCOME as `hardware_trust` and, when the
evidence was rejected, `evidence_error`. They are informational: the session
continues whatever they say. The firmware logs a change of verdict, writes it to
the [journal](JOURNAL.md#hardware-trust-and-commissioning-events), and reports
the latest values as `hardware_trust`, `evidence_error` and
`commissioning_record` in `tools/ota.py status`.

A collector accepts evidence only for the observer it names, so a commissioned
board names itself: from the boot after `install`, it connects as the observer ID
its record names, such as `board-0003-00112233445566778899aabbccddeeff`, whatever
station was provisioned. The name comes from the installed record rather than a
live EEPROM read, so a failed bus read cannot rename the unit; each session still
re-checks the live board before presenting evidence. Provisioning a commissioned
board supplies only the collector and its enrollment token
([provisioning](PROVISIONING.md#browser-setup)). A station provisioned before
commissioning is ignored, with a warning at boot naming the observer ID in use.

## Bench test

`tools/bench_check.py` tests an assembled board and writes its
[bench report](../../docs/FLEET-REPORTS.md#bench-report-v1). Run it in the
ESP-IDF Python environment, from `esp32/`:

```sh
python tools/bench_check.py --port /dev/cu.usbmodem… --build-dir build/s3-idf6-layout3 \
    --station bench-1 --flash
```

`--flash` writes what the build's `flash_args` lists first: the bootloader,
partition table, application and initial OTA data, which makes the board boot the
application just written. It never erases, so NVS, with the setup credential and
configuration, survives. The tool prints
each check, exits 0 when the board passed and 1 when it failed, and writes
`report.json` and the console capture, both mode 0600, into a new directory under
the build directory. The capture can hold the setup password and stays on the
bench; keep the report with the unit's manufacturing record.

Until the hardware manifest names the board, the firmware runs no board-specific
code: `manifest` fails and the secure element and parts go unchecked. Test again
after initializing the manifest.

### Pre-enrollment QA

A board can be proven before it is registered, signed or enrolled. This sequence
needs no Factory CA, signature, enrollment, collector or network, so it serves a
newly assembled lot, a repaired board and a returned one alike. The board is known
throughout by its manifest EEPROM's 128-bit serial, `board-0003-…` or
`board-0004-…`, which every bench report records; registration later assigns the
unit to that same identity.

1. Power the board as it is powered in service (on the 162mm boards the console
   port does not power the board) and connect the console USB.
2. Build the ordinary image, and the manifest-initialization image for the board
   model and the humidity sensor the lot's BOM fits (`hdc2080` or `hdc2022`):

   ```sh
   ./build-navfeeder-esp.sh
   NVF_MANIFEST_INIT=zed-x20 NVF_MANIFEST_HDC=hdc2080 ./build-navfeeder-esp.sh
   ```

   The second is the universal image with `NVF_MANIFEST_FACTORY_INIT`, built in
   `build/s3-manifest-init-zed-x20-hdc2080-idf6-layout3`. The wrapper refuses to build
   it without both settings and fails it if the generated configuration differs.
   A NEO lot names its barometer too, because a BMP388 and a BMP384 answer alike
   on the bus and the lot's BOM is the only record of which was fitted:

   ```sh
   NVF_MANIFEST_INIT=neo NVF_MANIFEST_HDC=hdc2080 NVF_MANIFEST_BARO=bmp384 ./build-navfeeder-esp.sh
   ```

   That one is built in `build/s3-manifest-init-neo-hdc2080-bmp384-idf6-layout3`, and the
   wrapper refuses a NEO build without the setting, or the setting for another board.
3. A board whose manifest EEPROM is blank: flash the initialization image. Its
   first boot writes the selected board revision's list, reads it back and adopts the
   identity; `manifest` then reports the board, "programmed this boot". Keep this
   report as the record of programming. Skip this step on a board already
   programmed: the image never writes to a programmed EEPROM or one the board has
   adopted before.

   ```sh
   python tools/bench_check.py --port /dev/cu.usbmodem… --station bench-1 --flash \
       --build-dir build/s3-manifest-init-zed-x20-hdc2080-idf6-layout3
   ```

4. Flash the ordinary image and run the QA test. Keep this report with the unit:
   it is the evidence that the assembly works.

   ```sh
   python tools/bench_check.py --port /dev/cu.usbmodem… --station bench-1 --flash \
       --build-dir build/s3-idf6-layout3 --expect zed-x20
   ```

5. Watch the panel during these boots. Every boot starts with the lamp chase
   ([Custom-board status LEDs](../README.md#custom-board-status-leds)): a run of
   five lit lamps along the top row from left to right, then along the bottom row,
   RTK and ATTENTION included on the 162mm panel. A lamp that stays dark is a gap
   in the run as it passes; that, or a misplaced or wrong-colour lamp, is a panel
   or driver fault the console cannot show. The identity sweep that follows shows
   the serial's last eight hex digits, which the console names (`panel boot 2:
   lamp chase, identity sweep of serial ...89abcdef`), so it confirms the serial
   was read over I2C.

For an X20 revision-B assembly, use `NVF_MANIFEST_INIT=zed-x20-b` above and
`--expect zed-x20-b` for QA; plain `zed-x20` remains revision A.

`--expect` takes `neo`, `zed-x20`, `zed-x20-b`, `max` or `mosaic-p3` and holds the board to that
exact revision: the manifest must name it, every part its list carries that the
firmware reports at boot must answer and, where the firmware reads one, show the
right identity. The receiver must stream and confirm its model, and a missing verdict
fails rather than skips. A u-blox receiver must also acknowledge every setting the
firmware changes from its defaults, all in its RAM: the report names the UART1 rate it
runs at (on a ZED-X20P, 460800 baud, moved from the 38400 it powers up at) and any key it
refused. The ZED-X20P's LNA modes are read first and count when the receiver holds them
already, as after a restart of the ESP32 alone; the report names the mode the unit is set
to. It must answer with its chip ID and report its antenna supervisor without a short
or open (on the ZED/X20, OK on every RF block). The bands it tracks are reported but never
fail the test: put the antenna where it sees the sky to see all of them pass. The
ZED/X20's W5500 must answer its version read, which the firmware makes at every boot,
setup mode included, and the board must read the panel chain back, so fit the panel. The
checks are listed in
[FLEET-REPORTS.md](../../docs/FLEET-REPORTS.md#pre-enrollment-qa---expect). Raise
`--seconds` if a cold receiver has not answered within the 30 s window.

What the test does not prove:

- which HDC variant is fitted: the HDC2080 and HDC2022 share their ID registers,
  so the manifest's entry is what the build in step 2 wrote;
- which barometer a NEO carries: the BMP388 and BMP384 share their chip ID, so
  that entry too is what the build in step 2 wrote. The report gives the part the
  manifest names, and `--barometer bmp388|bmp384` with `--expect neo` fails a board
  whose manifest names the other;
- the P3's second MCP9808 at `0x1F` and the MAX's thermocouple converter, which
  the firmware does not report at boot;
- an Ethernet link, Wi-Fi range, RTC accuracy, backup batteries, power rails or
  the antenna supply: the hand bring-up checks of each board's review stay;
- the LEDs themselves: the report reads only the console, so the lamp chase in
  step 5 is checked by eye;
- anything a collector would see.

When the Factory CA's registration later names the same board, revision and
humidity sensor, it finds exactly the manifest it would write and leaves it alone,
reporting it `unchanged`.

### A manifest written with the wrong batch part

The initialization image never writes to a programmed EEPROM, so a board that was
initialized with the wrong batch setting (the other humidity sensor, or on a NEO the
other barometer) keeps that entry. Build the image for the parts the board carries
with `NVF_MANIFEST_CORRECT=1` added, flash it, then flash the ordinary image and run
the QA test again:

```sh
NVF_MANIFEST_INIT=neo NVF_MANIFEST_HDC=hdc2080 NVF_MANIFEST_BARO=bmp384 NVF_MANIFEST_CORRECT=1 \
    ./build-navfeeder-esp.sh
python tools/bench_check.py --port /dev/cu.usbmodem… --station bench-1 --flash \
    --build-dir build/s3-manifest-init-neo-hdc2080-bmp384-correct-idf6-layout3
python tools/bench_check.py --port /dev/cu.usbmodem… --station bench-1 --flash \
    --build-dir build/s3-idf6-layout3 --expect neo --barometer bmp384
```

It is `NVF_MANIFEST_FACTORY_CORRECT`, a second manufacturing-only permission. The
image rewrites a manifest only when what is stored is, byte for byte, the same board
revision's list for other batch parts; it reads the result back, and `manifest` in its
report ends `; batch parts corrected this boot: HDC2080 and BMP388 became HDC2080 and
BMP384`. A manifest that already lists the selected parts is left alone (`; batch
correction found … already listed`). One that is anything else, such as another board's
list, a list with a part's status changed in the field, or a hand-written one, is left
as it is and fails the report. A blank EEPROM is initialized as by the ordinary
initialization image. Keep the correcting image for the boards that need it: on any
other board of that model it would write its own batch parts over correct ones.

## Bench sequence

Trusted board, after the attested secure element is fitted and the board has
passed test:

1. Complete the [per-board approval, signed baseline, storage, and private
   label checks](LOCKED-OBSERVERS.md). The bootloader can burn eFuses on its
   first boot. Never use the development flash targets for this step.
2. `commission report` — confirm `security` is 15 and every identifier is present.
3. `commission keygen` — it seals as its last step and prints a fresh report
   whichever way it went.
4. Check that report: `security` is 31, `key_state` is `ready`, `rd_dis_sealed`
   is true. If the key is ready but `security` is 15, stop, verify the
   self-test after restart, and obtain approval for a separate `commission seal`.
   Collect a fresh `commission report` and keep the extracted JSON, including
   `ds_context`, with the unit's record.
5. The manufacturer signs the commissioning statement built from that report. A
   trusted statement needs `security` 31; nothing less validates.
6. `commission install <record>`. The firmware refuses a record that claims a
   lock state the chip does not report, so a trusted record cannot be installed
   on an unsealed chip either. Set the printed label with
   `commission serial <FACTORY-SERIAL>`, then reset the board. It reads its
   observer ID from the signed record and its DHCP hostname from the label.
7. Enroll the observer ID the record names, provision the board with the
   collector and that enrollment's token (no station ID), and confirm the
   collector answers `trusted`.

Open board: steps 2, 5 (an open statement), 6 and 7, on an open build. No eFuse
changes at any point.

## Before the first production burn

Run these checks on an ESP32-S3 accepted at risk of replacement. Keep a
separate result for each check. A normal boot cannot qualify recovery from
an interrupted burn.

1. **Locking with `SECURE_BOOT_V2_ALLOW_EFUSE_RD_DIS`.** Confirm the first boots
   leave the read-protection field writable and everything else as the
   production profile intends.
2. **Key generation.** Time it; confirm the watchdog stays quiet; confirm the
   chosen block is the expected free one, that `keygen` alone takes the report's
   `security` from 15 to 31, and that `rd_dis_sealed` turns true only after the
   self-test has passed.
3. **The signature itself.** Verify a proof independently of the firmware's own
   self-test: capture the public key and have the Go collector accept the
   session (`hardware_trust: trusted`). This is the first time the byte order of
   the peripheral's operands and result is checked against an outside verifier.
4. **Interrupted generation.** Use controlled pauses on a dedicated test
   fixture. Never cut power while an eFuse write is in progress. Reset between
   the store and the burn, between the completed burn and the self-test,
   and between the self-test and the seal, and confirm
   the documented recovery. For the last: the report must show `key_state: ready`
   with `security` 15 and `rd_dis_sealed` false, a trusted record must be refused
   by `install`, and `commission seal` must then take `security` to 31.
5. **Restore.** Use an isolated test fixture to simulate loss of the device
   key context while preserving bootability, NVS keys, and metadata. Confirm
   `orphaned`, reject a foreign context, restore from the saved report,
   and confirm fresh proofs. Never erase and reflash a release-encrypted unit.
6. **Seal and faults.** Confirm `commission seal` is refused with no key and is a
   no-op once sealed; that `keygen` on an already-sealed chip with no key is
   refused before any burn; and, if a module can be spared for it, that a forced
   self-test failure records a fault, leaves the field unsealed, and lets a
   second `keygen` use the remaining free block.
7. **Identifier reads.** Compare `atecc_serial`, `board_uid` and, on an
   MCP79412 board, `rtc_eui64` with values read by an independent I²C master, and `attestation_record` with
   the slot-14 contents of a part whose data zone is locked.
8. **USB console.** Confirm commands are accepted on a locked chip, that lines of
   the `restore` length arrive intact, and that logging does not stall with no
   USB host attached.
9. **TLS export.** Confirm both the direct and the tunnelled connection export
   keying material, and that a collector requiring the extended master secret
   agrees on it.
