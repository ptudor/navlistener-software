# Locked observer manufacturing and service

**Deployment standard.** New monitoring stations require a locked ESP32-S3,
a current Trusted commissioning record, and a live collector verdict of
`trusted`. Keep existing Open stations online until their individual service
windows. By default, reserve an identified Open board of each design before
selecting targets. Signed OTA handles routine application updates. Open
boards let engineers test unsigned builds, use hardware debugging, and
exercise bootloader and partition changes with USB recovery. A design
without a reserve needs an explicit recorded waiver. Test shared changes
on a spare and plan for replacement hardware if that design needs low-level
debugging. Never lock a batch or change admission for the existing fleet
to enforce this standard.

**Qualification is in progress.** On an ESP32-S3 revision 0.2, the first
signed boot programmed the three digest blocks and one flash key. Secure
ROM status corroborated Secure Boot, the encryption count of 7, secure
download and disabled JTAG. The signed app reported security 15 with two
unused key blocks. It generated and verified NVS keys once, opened both
encrypted stores again after reset, and waited for the private label over
USB. A phone joined setup from the saved QR after a cold start. Device-key
generation and automatic sealing took about 36 seconds on that unit. Four
reports after a power cycle matched the original sealed report, including
the public key and encrypted context. The ROM confirmed the new key purpose.
The collector independently classified this NEO as `trusted` on two boots
and stored board samples with its current commissioning fingerprint. It
received navigation frames, valid 3D fixes and timing pulses on one boot.
The NEO also authenticated after starting on a charger without a USB host.
On charger power, factory 35 discovered Stable 37 and staged the signed
image without a local pairing key. The automatic updater checked again
one hour after discovery. A fresh Trusted session reported confirmed
37 with no staged or failed release. The gaps were 14.90 seconds between
board samples and 14.79 seconds between navigation frames. Valid 3D fixes,
UTC and both timing pulses returned. This trial used the collector's stored
reports. It did not verify a paired journal or change the factory slot.

Both sealed pilots passed signed record readback, USB enrollment and local
update pairing. Each installed signed Stable 37 from factory 36 over Wi-Fi
without forcing a backlog discard. Both confirmed the first OTA slot and
returned with fresh collector-verified Trusted sessions. The gap between
stored board samples was 14.54 seconds on X20 and 13.98 seconds on P3.
Both consoles refused a wrong MAC and accepted the Wi-Fi-only command for
the correct MAC. The original commissioning record, eFuses, encrypted
stores and OTA slot matched after restart. On charger power with USB
data detached, the X20's original QR opened setup with blank site Wi-Fi,
the enrolled ID and destination, and no token prompt. Repeat the same
post-reset check on the P3.

| Pilot | Receiver and mirror evidence | Still to verify |
| --- | --- | --- |
| X20 | 3D fixes with UTC, GNSS and RTC pulses, and stored UBX navigation. The mirror delivered 843 checksum-valid frames including 61 consecutive 1 Hz RAWX epochs with code, carrier phase and Doppler observations. A separate factory 37 unit verified wired forwarding. | NavIC L5 and Ethernet failover. The receiver acknowledged RAWX rate zero on restart. Capture that acknowledgement immediately after disabling the mirror as well. |
| P3 | Trusted sessions on both client certificates. Stored SBF navigation pages and nonempty measurements. The mirror delivered 687 valid SBF blocks, including 69 measured epochs. A later USB check on Stable 37 confirmed a position fix and GNSS pulses. | Investigate the [receiver warning](SBF-RECEIVER-OBSERVATIONS.md). |

On 2026-12-31 UTC the locked P3 reported seven consecutive valid fixes at
10-second intervals indoors. The eighth report showed no fix. The hardware
pulse counter and captured rising-edge count both advanced from 271 to 348
with no missing pulses or dropped captures. Pulse widths were about 100 ms.
Check the receiver's position validity separately from the PPS indicator.

On factory 37 the collector verified a second locked X20 over Ethernet
and a second locked P3 over Wi-Fi. Separate two-minute windows matched
1,500 UBX navigation frames and 119 board samples on the X20, and 349
SBF navigation pages and 120 board samples on the P3. The X20 reported
a 100 Mbps Ethernet link and an active collector socket on that interface.
Wi-Fi was unconfigured, so this trial did not exercise failover.

Both mirror trials began and ended with permission off. The listener
refused an alternate source, disconnected a writer and dropped a stalled
reader while the other reader and collector continued receiving data.
Address changes, reprovisioning, interrupted updates, rollback and
recovery still require separate tests.

Qualify an S3 accepted at risk first, then one X20 and one mosaic-G5 P3
separately, then the remaining designs one station at a time.
A bare S3 can prove chip behavior. Final identity, feed,
and collector checks require the actual observer hardware. Do not spend an
Open development reserve to complete the first step.

## 1. Prepare a baseline offline

Start with a clean checkout. Use the ESP-IDF and esp-pqc revisions in the reviewed commit's
[toolchain pins](../../tools/releases/toolchain.json). Keep the ESP-IDF 6.0.3
environment for reproducing existing factory images. Firmware 40 moves the
field app to ESP-IDF 6.1.1. An app update leaves the commissioned bootloader
in place. Qualify any new factory bootloader separately before first use.

Record the revisions, clean build inputs, and hashes. Use a new
private build directory for each configuration. From the software root,
select the existing public field bootstrap root in `FIELD_ROOT`. Check its
SHA-256 against a separate release record and its signed metadata against
the current catalog. Retain the current root and rotation history. The
historical Open and Trusted catalogs are separate from the shared field
catalog. Set `BUILD` to an empty directory outside the checkout.

```sh
make -C esp32 host-test
python esp32/tools/test_locked_baseline.py
(
  set -e
  REVISION=$(git rev-parse HEAD)
  BUILD=$(cd "${BUILD:?}" && pwd -P)
  FLAGS=$(python -c '
from pathlib import Path
import shlex, sys
print(shlex.join([
    "-fdebug-prefix-map=" + sys.argv[1] + "=/IDF_BUILD",
    "-ffile-prefix-map=" + str(Path(sys.argv[2]).resolve()) + "=/ESP_PQC"
]))' "$BUILD" "${NVF_ESP_PQC_PATH:?}")
  cd esp32
  idf.py -B "$BUILD" -D SDKCONFIG="$BUILD/sdkconfig" \
    -D 'SDKCONFIG_DEFAULTS=sdkconfig.defaults;sdkconfig.defaults.s3;sdkconfig.defaults.production;sdkconfig.defaults.pqc' \
    -D IDF_TARGET=esp32s3 -D NVF_ESP_PQC_PATH="$NVF_ESP_PQC_PATH" \
    -D NVF_RELEASE_REVISION="$REVISION" -D CMAKE_C_FLAGS="$FLAGS" \
    -D CMAKE_CXX_FLAGS="$FLAGS" -D CMAKE_ASM_FLAGS="$FLAGS" \
    -D NVF_TUF_ROOT_FILE="$FIELD_ROOT" build
  python tools/build_provenance.py --build-dir "$BUILD"
  python tools/production_profile.py --profile trusted "$BUILD/sdkconfig"
)
```

Repeat the production build in a second empty directory at the same reviewed
revision. Recompute the flags for that directory. On macOS the compiler can
record the physical path in debug information even when ESP-IDF uses a
symlink. This changes the ELF digest embedded in the app. The flags above
use the release builder's path mappings. Require byte-for-byte agreement
on the ELF, bootloader, partition table, blank OTA selector and factory app
before signing. Check both provenance records against the dependency pins.

Use absolute paths in the environment. For a separate field build, use the common
defaults in place of production in another directory for **app-only** OTA.
Check it with `--profile common`. Never install its bootloader on a locked unit.
The common application detects the existing protections. An older field
release can lack the label and inspection commands even on locked hardware.
A development build that shares a number with a published release has
different bytes. Never substitute it for that release. Use an independently
approved signed baseline and a compatible, higher signed OTA sequence for
the catalog trial.

For a new managed station, choose a reviewed production factory app with
build number **37 or later** and verify that revision supports USB enrollment
and USB Wi-Fi recovery. Keeping both commands in the factory slot also
makes them available after rollback to that image. Already sealed boards
on 36 support USB enrollment and can update through the signed catalog.
On those boards the factory slot stays at 36 and needs the physical BOOT
button for Wi-Fi recovery. Check the signed app descriptor before erasing the Open
board and check the running build again before key generation. The approved
lock installs the factory app, so an older Open arrival image needs no
intermediate update just for enrollment. A locked board on build 35 needs
supervised setup and a compatible signed OTA upgrade. An enrolled unit
on automatic Stable can take that upgrade without local pairing. Keep
it on a working network through discovery, the notice period, installation
and a fresh collector check. Verify the **running** version before using
recovery controls. Keep BOOT released on 35, including after a return
to that factory image, to avoid losing enrollment.

Recover the current encrypted firmware and metadata images from independent
media. Compare hashes to the custody records, open copies read-only, derive
each public key, and verify fresh non-image challenges against the independent
keys. Verify all metadata roles and thresholds. Close the images after use.
Keep unlock material recoverable separately. A hash alone cannot prove a
working signer. The Factory CA, observer pairing, device certificates, TUF
roles, and Secure Boot keys have different jobs. Do not create a new hierarchy
or rerun catalog initialization.

Use the existing **active, rotation, recovery** public PEMs in that order.
For each, compute the ESP Secure Boot v2 digest with the pinned
`espsecure digest-sbv2-public-key`. The aggregate pin is SHA-256 of the
three concatenated **binary** digests in slot order. Compare it to an
independent approved record. Review the unsigned inputs first.

```sh
python esp32/tools/locked_baseline.py --build "$BUILD" \
  --root "$FIELD_ROOT" --root-sha256 "$ROOT_PIN" --boot-keys "$BOOT_PIN" \
  --public "$ACTIVE" "$ROTATION" "$RECOVERY" --unsigned-review
```

For each of the two reviewed secure-padded inputs
(`bootloader/bootloader.bin` and `navfeeder-esp.bin` in the production build),
obtain three detached RSA-3072 PSS signatures through authorized offline
signers. Each receives the unchanged input bytes and returns 384 bytes with
SHA-256, MGF1-SHA256, and a 32-byte salt. The routine field adapter may only
have the active slot connected. Follow the [signer procedure](UPDATE-OPERATIONS.md#signing-adapters-and-the-dangerous-parts)
for each authorized slot. Keep private keys and unlock data outside the
build. Assemble each signed file separately with its three corresponding
signatures and a new output name.

```sh
python -m espsecure sign-data --version 2 \
  --pub-key "$ACTIVE" "$ROTATION" "$RECOVERY" \
  --signature "$SIG0" "$SIG1" "$SIG2" --output "$SIGNED" "$INPUT"
```

Review both resulting files together. Archive the JSON receipt privately.

```sh
python esp32/tools/locked_baseline.py --build "$BUILD" \
  --root "$FIELD_ROOT" --root-sha256 "$ROOT_PIN" --boot-keys "$BOOT_PIN" \
  --public "$ACTIVE" "$ROTATION" "$RECOVERY" \
  --bootloader "$SIGNED_LOADER" --app "$SIGNED_FACTORY"
```

This offline verifier checks the profiles, second-stage settings, S3 image
integrity, slot bounds, universal marker, embedded root, exact layout 3 table,
blank selector, equality to both inputs, and all six signatures individually.
It cannot establish build provenance, approve a device, or inspect silicon.
The generated flash arguments can omit the bootloader and name **unsigned**
images. Never run them as a commissioning operation.

## 2. Identify one target and stop for approval

Isolate the serial port. Record physical label, design, revision, native USB
path and serial, factory MAC, flash size (16 MiB), and octal PSRAM (8 MiB).
Match the application report, current signed registry, independent EEPROM and
ATECC read, slot-14 digest, and any fitted RTC. Confirm power, BOOT and reset
access, receiver setup, and a fresh passing assembly test. A missing panel
or unresolved assembly fault holds the unit. On a blank expendable module,
record which peripherals are absent. Do not create a production enrollment
for it.

**Opening native USB can reset the board.** This occurred on the bench even
with DTR and RTS requested low. Treat `--inspect` as a possible interruption.
Never attach a second reader or reopen a port during a burn, encryption,
trial or recovery. Keep one connection through each operation. The label
tool drains startup output for six seconds, spaces queries and reads in
blocks. Compare complete newline-terminated replies. Stop on an incomplete
response to a write and reconcile the actual state before taking any action.

On an isolated, reset-safe bench target inspect the ROM chip/flash IDs,
security information, and a private pre-burn eFuse summary. Recheck the MAC
after every re-enumeration. Stop on an unexpected revision, lock, key use,
read or write restriction, revocation, or marginal power. A console report
alone cannot establish a blank eFuse map. Record the six actual key blocks
and their intended allocation. Keep the identity manifest, existing record,
public certificate chains, authority and enrollment receipts, authorized
network settings, label recovery material, and update pairing information
in private custody. Plan for fresh credentials and deliberate reprovisioning.
Never migrate plaintext partition dumps into the locked image.

**Obtain approval for this physical board before erasing, writing any part
of the locking baseline, or burning any eFuse.** Show the identifier set,
exact image hashes, data loss, measured starting state, expected permanent
changes below, planned interruption tests, recovery limits, and replacement
plan. Record separately whether approval covers key generation and sealing.
A retry, spare block, revocation, changed target, or changed plan requires a
new decision. Protect other stations and arrange alternate coverage.

| Step | Expected permanent state on a fresh S3 |
| --- | --- |
| First controlled boots | Three write-protected, readable Secure Boot v2 digest blocks in order, no revocations, `SECURE_BOOT_EN`, one protected on-chip XTS-AES-128 key, and `SPI_BOOT_CRYPT_CNT=7` in Release mode. Two blocks remain. |
| Debug and ROM restrictions | Pad and USB JTAG disabled, software JTAG disable bits set, direct boot and manual download encryption disabled, download I/D caches disabled, shared cache/USB protection group write-locked, secure ROM download enabled. USB Serial/JTAG **serial** must remain usable. |
| Intermediate state | `WR_DIS_RD_DIS` clear for the device key, automatic aggressive revocation off, hardware anti-rollback off. Commissioning security 15. |
| Approved `commission keygen` | One read- and write-protected HMAC_DOWN_DIGITAL_SIGNATURE block with protected purpose. After peripheral self-test and durable storage, seal read protection with `WR_DIS_RD_DIS`. Security 31. One spare remains unused. |

Confirm the generated options and actual device results against Espressif's
[S3 Secure Boot](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/security/secure-boot-v2.html)
and [Release encryption](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/security/flash-encryption.html)
guides. Neither a hardware-encrypted flash image nor a device secret transfers
to a replacement MCU.

## 3. Install the approved baseline and verify storage

On that one approved **still Open** target, hold ROM download mode under
controlled power. Clear the approved old flash contents, including unused
OTA slots, old settings, keys, and update state. Verify erased ranges, including
`nvs`, `nvs_keys`, and `update_meta`. Program and verify the following bytes
with reset suppressed, signed bootloader last. Keep the original image
headers. Verify every programmed byte and the target identity before
allowing first boot. Stop on any mismatch. Do not override tool protections.

| Address | Input |
| --- | --- |
| `0x10000` | Checked layout 3 partition table |
| `0x18000` | Checked 8 KiB erased OTA selector |
| `0x20000` | Three-signature factory recovery application |
| `0x00000` | Three-signature second-stage bootloader, including its signature sector below `0x10000` |

Release BOOT, start once under stable power, and let encryption and all
automatic restarts finish. **Never inject a power cut during encryption,
eFuse programming, or sealing.** Reconnect by MAC. Check the secure ROM
status where available and capture `commission report`, `commission security`,
and `update status`. The latter two are diagnostics from the application.
Keep the independent pre-burn evidence and collector checks.

```sh
python esp32/tools/locked_label.py --port "$PORT" --mac "$MCU_MAC" \
  --boot-keys "$BOOT_PIN" --inspect
```

Require factory slot, layout 3, commissioning security 15, absent DS key,
and all three public digests and protections as reviewed. **Updater**
`storage_security=31` means Secure Boot, release encryption, NVS protection,
secure initialization, and layout. It does not prove an MCU signature.

Only the signed production factory app can initialize a missing NVS key
sector. It checks the pre-seal state, erased `nvs` and `update_meta`, and
the whole erased key sector (raw or decrypted after initial encryption).
It calls the pinned [IDF NVS encryption API](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/api-reference/storage/nvs_encryption.html),
reads back and compares the configuration, and securely opens both stores.
The 4 KiB `nvs_keys` sector is flash-encrypted. The two NVS partitions
use NVS encryption with the same configuration. The diagnostic journal
is separate and must contain no secrets. Check for one creation and
successful encrypted opens again on a second cold boot. Any I/O error,
partial sector, corrupt CRC, or missing key with existing data is a stop.
The common app never creates these keys. Never force regeneration or use
a plaintext fallback.

## 4. Recoverable setup and the device key

On an unprovisioned locked unit with no label, radio setup stays off and the
application waits on the native USB console. Use a trusted local workstation
without a serial monitor, terminal recording, or shared console. The password
crosses the USB cable in cleartext. It never belongs in command arguments,
logs, support tickets, or a commissioning report.

```sh
umask 077
mkdir -m 700 "$FRESH_LABEL_DIRECTORY"
python esp32/tools/locked_label.py --port "$PORT" --mac "$MCU_MAC" \
  --boot-keys "$BOOT_PIN" --label "$FRESH_LABEL_DIRECTORY/label.json" \
  --qr-svg "$FRESH_LABEL_DIRECTORY/setup.svg" --prepare-only
```

The tool checks the device, security, and storage before asking for the live
SoftAP name. It generates a random 12-character password and privately saves,
syncs, and checks the Wi-Fi payload, operation, full MAC, and key pin.
`--prepare-only` stops here. Verify the QR against the JSON locally. Keep
an independent encrypted copy of both, test read-only restoration, and
keep the unlock material separately. Protect the JSON as a credential.
Use the same record for installation. The tool repeats the live checks.

```sh
python esp32/tools/locked_label.py --port "$PORT" --mac "$MCU_MAC" \
  --boot-keys "$BOOT_PIN" --label "$FRESH_LABEL_DIRECTORY/label.json" --reuse
```

The S3 writes one versioned, CRC-checked credential in encrypted NVS and
verifies readback. A successful installation starts the AP only after
restart. Retire any old Open label. Print the QR and readable name/password
privately and verify the printed code with a separate reader. Reboot with
BOOT released. Join with the actual label, check that a wrong password
fails, and exercise both browser and Station app setup. No
password or QR payload may appear on the locked console or status display.

- After an uncertain label write, let the write finish before a controlled
  restart. Try the saved credential. If the
  same operation is still required, use `--reuse` with the original JSON.
  Omit the SVG option if the file already exists. Do not overwrite evidence
  or assume a failed acknowledgement means a failed commit.
- For network changes on firmware 36 or later, let the app start normally.
  Hold BOOT until the green row flashes, then release for [Wi-Fi
  recovery](PROVISIONING.md#wi-fi-recovery). Confirm the label, collector
  enrollment, commissioning record, device key and updater state survive.
  Enter the new Wi-Fi settings in the browser and verify a fresh collector
  session. Recheck local update pairing. Older releases can erase the token.
- For an enclosed unit on firmware 37 or later, exercise
  [USB Wi-Fi recovery](COMMISSIONING.md#collector-enrollment) separately.
  Check refusal with a mismatched MAC, then use the verified MAC and
  `WIFI-ONLY`. Check the same retained state after a cold restart.
  Confirm the previous recorder permission is gone and a stale setup
  submission cannot restore the old Wi-Fi. Never substitute enrollment
  erasure on firmware 36.
- For a lost label, first use the private copy. To replace it on a unit in
  setup mode, press BOOT **after** the ROM and second-stage button sampling
  but before application setup. Hold through both app samples one second
  apart. Confirm the USB label prompt, release BOOT, and use `--replace`
  on both commands with a fresh directory. Repeat the physical gesture if
  opening USB resets the unit between preparation and installation. The
  firmware requires an existing valid credential for replacement and
  disables service after one write attempt. Verify the
  previous label fails and remove obsolete printed copies. A corrupt record
  requires investigation. Never erase NVS to recover a password.

For the approved device-key step, isolate the board from the network and
recheck its MAC, trust pin, and intermediate state. Run `commission keygen`
once. Time the operation. Check for watchdog resets and wait for the
peripheral self-test. Save the complete post-operation report privately
using [commission report](COMMISSIONING.md), including the public key and
device-bound DS ciphertext. Compare with a second report, back up the
complete record under encryption, and verify a read-only restore. Repeat
`--inspect` on a cold boot. Require
security 31, ready key, sealed field, all original digests, and the expected
protected block. Stop if any state is partial. Review the
[interruption cases](COMMISSIONING.md#before-the-first-production-burn)
before considering a separate seal or restore. Never retry an orphan by
burning another block.

## 5. Recommission and verify one station

1. Keep the same board ID, slot-0 private key, locked slot-14 record,
   and MCU for an Open-to-Trusted conversion. Match a current complete
   report to registration and independent bench evidence. For physical
   qualification, read the fitted parts with the MCU held in reset. The
   service checks the independent read's contents without dating it. An
   archived lock readback can establish the original values on an unchanged
   assembly. Preserve its actual source and date. It cannot count as a new
   measurement. Repeat the read after repair or any doubt about custody.
   Stop on a mismatch. Never copy the ESP32's claims into the independent
   record.
   Submit through the factory service with a permanent reason for the new
   generation. Use the next generation allocated by the factory, including
   past cancelled attempts. Sign the Trusted statement with the existing
   manufacturer authority. Verify the signature independently and compare
   the exact installed record after `commission install` and cold boot.
2. Set and read back `commission serial`. Check the existing certificate
   authorities, SAN, validity, slot-0 CSR, and both enrolled public leaves.
   Reinstall the matching authorized leaves with `commission credentials`
   after conversion. Keep private enrollment tokens and pairing keys out of
   reports. A newly required certificate follows the existing issuance flow.
3. Verify the ledger, signed registry, generation, revocations, and sequence
   floor. Diff all other units. Deliver only the approved registry and
   reconcile its installed digest. Coordinate [service enrollment](../../docs/CONTROL-PLANE.md)
   using the current `replace_enrollment_id`, same observer and owner,
   mTLS requirement, and correct feed. Preserve the board core. Do not
   claim an ATECC or MCU replacement for an unchanged part. Record the new
   activation receipt. Do not reuse superseded credentials.
   Coordinate the registry and enrollment cutover during this unit's service
   window. Never lower sequence floors to undo a partial cutover.
4. After checking the installed serial and record, [load the new token over
   private USB](COMMISSIONING.md#collector-enrollment). Require the exact
   acknowledgement. If the response is lost, reconcile the outcome before
   another write. Cold-start and open the browser setup page from the
   private label. Check the commissioned name and fixed collector. A managed
   site should only need the label, networking details and sharing choices.
   Stop if the page still asks for a token.
5. While the protected setup AP is available, pair local update control
   separately. Verify the service computer is connected to the correct
   board and routes `192.168.4.1` to that AP. Use a private per-device key
   file with a verified encrypted backup. The command creates a key if
   the file is missing and replaces any paired key on the board. Review
   the path and obtain authorization before pairing.

   ```sh
   python esp32/tools/ota.py --device 192.168.4.1 pair --key-file "$PAIRING_KEY"
   ```

   If local control is required, complete pairing before saving site
   networking. Automatic signed updates can run without a local control key.
   On an Ethernet-only X20, use **Save & restart** in the browser even
   if DHCP already assigned an address. USB enrollment leaves the board
   in setup until this save. Verify station mode after a restart, the
   Wi-Fi or wired link, a usable clock and, for paired devices, authenticated
   journal access on the LAN. A browser may refill a form locally. Check
   the actual save response and boot diagnostics before re-entering secrets.
   On a wired-capable board without a cable, select Wi-Fi backup for
   the bench test. Record which interface carried the traffic. Verify
   wired operation and failover separately.

   Check access to the signed firmware catalog from the board while the
   bench network is available. The collector and firmware hosts authorize
   clients separately. If the updater reports a network error, check the
   client certificate result and HTTP status on the configured firmware
   hosts. For HTTP 403 after a verified handshake, check authorization of
   that station ID before changing any credentials. Confirm channel,
   release, check time and status on the board. A successful fetch by the
   release workstation only proves access for its own client identity.
6. Verify a new collector session directly. Require a healthy, matching
   registry, expected observer ID, current generation and fingerprint,
   hardware mTLS, **collector-computed `hardware_trust=trusted`**, and fresh
   durable observations. Check again after a power cycle, OTA, network reset,
   and recovery. Exercise direct and configured tunnel paths. The board's own
   profile, a certificate alone, an aggregate count, and an online dashboard
   cannot establish the verdict. Test replay, wrong-session proofs, missing
   proofs, and superseded records only on an isolated test collector.
7. Match both fresh board samples and navigation frames to that authentication
   time and boot session. Verify the same active enrollment, authorized leaf,
   commissioning fingerprint, feed and sharing policy on every receipt.
   If only board samples arrive, check receiver traffic and sky view before
   changing credentials. Leave native USB closed during acquisition if
   opening it resets the board. Watch uptime and session continuity from
   the collector. A valid tracking report with zero satellites differs
   from a missing or stale report.

   For SBF, counting rows in `nav_frames` also counts setup, status and
   measurement blocks, including empty epochs. Count receiver-verified
   navigation pages using the collector's
   [SBF page checks](../../go/internal/ingest/sbf_navigation.go). Check
   measured ranges, a position fix and pulses separately. A backlog can
   drain quickly after a reconnect. Compare sample uptime, reception and
   ingest times before declaring a steady live feed.

   If a USB restart leaves the receiver tracking and the queue growing,
   keep power applied. Review Wi-Fi association, address events, DNS errors,
   collector connections and drops in order. In one X20 trial the radio
   associated promptly but the address event and successful connection
   took about four minutes. Check the paired network journal after the
   link returns. Verify a fresh session, queue drainage and live cadence
   before restarting for service.
8. Record a fresh post-commissioning bench result and both independent
   evidence sources before returning this station to monitoring. Keep other
   stations reporting throughout. Pause rollout on a failure.

## 6. Acceptance and service checklist

Use separate evidence per physical target. Record time, operator, approval
scope, identities, firmware and bootloader hashes, test conditions, observed
values, and any skipped checks. Keep console captures, labels, and private
receipts under access control. An untested requirement remains open.

| Exercise | Pass condition |
| --- | --- |
| USB and power | Cold and warm boots, attached and detached USB, no stall or reset loop, read-only reports and long restore lines intact, debug access disabled. |
| Storage and identity | Two cold boots with stable label and trust state. Independent read matches the fitted parts. No plaintext reinitialization, missing-key generation in the common app, or password readback. |
| DS interruptions on sacrificial hardware | Use reviewed, isolated fault-injection builds or a fixture to pause at safe boundaries before burn, after burn, and after self-test. Demonstrate discard, staged recovery, and separately approved seal. A sealed chip cannot repeat the unsealed cases. Plan further expendable hardware if needed. |
| DS restore | On a test fixture with the boot chain and both stores intact, simulate loss of the identity namespace only. Confirm orphan status, rejection of a foreign context, same-chip restore, record reinstall, cold boot, and independent session proof. |
| Signed update | Use a paired operator, authorized Lab artifacts, and a known working starting slot. Check download, inactive slot, trial, confirmation, policy persistence, and a fresh trusted session. Test damaged, incompatible, and wrong-signer rejection without risking a live station. |
| Interrupted update | Interrupt download, staging, and selection at controlled boundaries on the bench. Confirm the original app or valid staged state resumes. Reset an unconfirmed trial and verify rejection of that slot, recorded failed sequence, previous app, intact NVS, and a subsequent successful upgrade. Capture actual feed gaps and backlog. |
| Signing recovery | Verify each signer independently. Use isolated signed test artifacts to prove rotation and recovery plus the Open transition before changing the shared signer. Keep the old path through confirmation. Digest revocation is a separate irreversible ceremony and changes the commissioning digest. |
| X20 | Check antenna, time, fix, UBX, navigation pages, RAWX rate and valid observations. Check decoded NavIC L5 with a real signal or a separately identified fixture. |
| P3 | Check antenna, time, fix, COM2 SBF, MeasEpoch, MeasExtra, navigation, and independent receiver USB. |
| TCP mirror | On X20 and P3 require default off, then use `rf mirror 192.0.2.20` with the real authorized local recorder IP. Verify complete checksum-checked frames on TCP 10110, wrong-source refusal, writer and slow-reader disconnect, uninterrupted collector traffic, address-change teardown, permission loss on reprovisioning, and `rf mirror off`. X20 enables RAWX in RAM and returns its rate to zero. P3 retains its schedule. The mirror has no transport encryption. |

### Recovery order

Allow [IDF trial rollback](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/api-reference/system/ota.html)
first. With a working app, use paired [signed service recovery](UPDATE-OPERATIONS.md#device-and-collector-controls)
on the authorized host after checking the image digest and backlog consequences.
If neither OTA image is usable, test the production bootloader's recovery
gesture on the expendable unit. Leave GPIO0 high at reset for normal ROM boot,
then assert it before the second stage samples it and hold for five seconds.
Use a timed fixture if needed. Release before application setup. Verify only
`otadata` was cleared and the signed factory app runs with the same trust
state, label, and credentials. Reconcile any interrupted update state before
installing a known-good signed app. Prove the timing and storage behavior on
silicon before counting this as a recovery route.

**Never erase a locked chip or install a plaintext USB baseline on it.**
Secure download does not restore the device's flash key. A DS context
recovers only the same chip's hardware identity while signed code and
encrypted storage still work. If those are unavailable, isolate the unit,
retain evidence, and use authorized module replacement and a new
commissioning generation. A failed test never authorizes consuming the spare
block, revoking a signer, or moving on to another station.
