# Operating software updates

Firmware 1.0.0 uses one signed ESP32-S3 application on Open and Trusted
hardware. Both firmware hostnames serve each repository at its own path.
Each repository independently approves the exact same signed application
bytes. Bootloaders and factory commissioning remain specific to the board's
security state. An Open board retains attended USB flashing.

| Repository | Device state | Path |
| --- | --- | --- |
| Trusted | Secure Boot, release flash encryption and encrypted update storage | `/firmware/trusted/v1/` |
| Open | Secure Boot and flash encryption both off | `/firmware/open/v1/` |
| Test | Explicit bench build with throwaway keys | `/firmware/test/v1/` |

## During development

- Setup prints the persistent setup-AP password on the console each time
  setup starts, including after a configuration reset. This is the setup
  password, not the password of the Wi-Fi network the observer joins.
- Secure Boot builds and chips with Secure Boot already enabled suppress
  these console secrets. Ordinary development does not enable Secure Boot.
- S3 **layout 3** doubles the factory and both OTA slots to **4 MiB each**.
  It retains a 3.25 MiB unused spool reservation, 128 KiB update-state NVS and
  the 512 KiB journal. The partition table moves to `0x10000` to accommodate
  the secure bootloader. `partitions.csv` is retained for the unsupported C6's old 4 MB-flash layout;
  `partitions-s3.csv` describes the installed 16 MB S3 module.
- Moving an existing development board to this layout is a USB erase/reflash
  followed by fresh provisioning and a new setup label. Save the connection
  settings first; the erase also clears the journal. Use a fresh build directory
  as shown in the README. App-only OTA cannot change the partition table.
  Subsequent configuration resets reprint the same persistent setup password.
- A board keeps the root it first trusted in `update_meta`. Moving a board to a
  different profile or a recreated repository means erasing that partition (or
  the whole flash) over USB; an app update never changes a board's track.

Build/flash instructions remain in the [ESP32 README](../README.md). The
attended `first-boot-flash` command refuses builds that enable chip locking.
No updater or release command runs eFuse programming.

## Test an automatic update on one board

Use one unlocked ESP32-S3 with a readable hardware manifest. Pick two open-track
builds that trust the same root. The USB baseline must boot and collect on this
board. The Lab candidate must have a higher release number and include the
board's hardware revision. A local rebuild with the same number is already
current for OTA purposes.

**Check the candidate before it goes online.** From the software repository
root, point `CANDIDATE` at the prepared transaction's `candidate` directory and
`OPEN_ROOT` at the public bootstrap root used for the USB build. Set
`BOARD_FAMILY` and `BOARD_REVISION` from the board manifest, for example
`gnss-color-zed-x20` and `2` for X20 revision B. This runs the firmware's
metadata verifier on the host with layout 3 and today's clock. Expect
`refresh=0` and the intended release sequence.

```sh
make -C esp32/components/ota/test tuf-client
cmp "$OPEN_ROOT" "$CANDIDATE/metadata/1.root.json" &&
  esp32/components/ota/test/build/update_tuf_test "$CANDIDATE" 0 \
    --profile=open --family="$BOARD_FAMILY" --revision="$BOARD_REVISION" --now="$(date +%s)"
```

**Offline USB update of a commissioned Open board.** In the pinned ESP-IDF
environment, use the application SHA-256 from the authorized release manifest,
the trusted public firmware key, and the unit's ESP32 base MAC from its
commissioning report. Run from the software repository root.

```sh
python esp32/tools/usb_update.py --port "$PORT" --mac "$MCU_MAC" \
  --image "$SIGNED_IMAGE" --sha256 "$RELEASE_SHA256" --public-key "$FIRMWARE_PUBLIC_KEY"
```

The tool checks the device identity, Open security state and partition table.
It reads back the inactive application before selecting a trial boot. If a
sector repair fails verification, the ESP32-S3 ROM erases the complete image
range before programming it. The tool then resets the chip and compares every
byte with the signed image over a fresh connection. A reset during an
unconfirmed trial lets the bootloader recover. Allow the receiver to finish
startup before reopening a USB console that resets the chip on connection.
Use `commission report` and `update status` to verify the running build and
enrollment. The factory recovery image and device credentials are preserved.

**Initial USB baseline.** From `esp32/`, in the pinned ESP-IDF environment, set
`OPEN_BUILD` to the saved open baseline build directory and `PORT` to the
bench board's USB port. On a board already using layout 3, the following
works with Wi-Fi and Ethernet disconnected. The generated flash arguments
write the bootloader, partition table, factory app and initial OTA selection.
The board boots the freshly written factory app and retains its network
settings, pairing key, update state and journal. A reset loses observations
still buffered in RAM. Older layouts require the [USB migration procedure](../README.md#build--flash).

```sh
(
  set -e
  python tools/production_profile.py --profile open "$OPEN_BUILD/sdkconfig"
  cd "$OPEN_BUILD"
  python -m esptool --chip esp32s3 --port "$PORT" --baud 460800 write_flash @flash_args
)
```

**Unattended Lab run.** Pair the local update key during setup, connect the
board over Wi-Fi or Ethernet, and use a test collector that advertises
`durable_ack`. Both firmware hosts must serve the Lab repository over HTTPS.
A published `metadata/timestamp.json` must return HTTP 200, and a request for
the next root version that does not exist must return HTTP 404. From `esp32/`,
set `DEVICE` to the board's network address and `PAIRING_KEY` to its key file.

```sh
python3 tools/ota.py --device "$DEVICE" status
python3 tools/ota.py --device "$DEVICE" set-policy --key-file "$PAIRING_KEY" --mode install --channel lab
python3 tools/ota.py --device "$DEVICE" status
```

Record the confirmed starting `running_release` and verify `trust_profile=open`
and `partition_layout_id=3`. Once status reports `mode=install` and
`channel=lab`, leave the update to the device. The policy schedules its first
check in 5–30 minutes with a valid clock. Poll status through the reboot.
The pass condition is the expected `running_release`, `confirmed=true`, the
same policy after reboot, and fresh observations at the collector. An HTTP
acceptance response only records that a command entered the queue.

| Bench exercise | Evidence to capture |
| --- | --- |
| Interrupt the uplink during download | The old release keeps running. The device retries and verifies the complete image before boot selection. |
| Keep the firmware origin reachable but withhold durable collector ACKs | The image stages, the board reports `waiting-safe`, and the old release keeps collecting. Restoring durable ACKs and draining the queue lets an automatic retry install. |
| Reset or cut power during an unconfirmed trial | The bootloader returns to the known-good image. Status records the failed release. A later check of the same candidate leaves the restored image running. |
| Run the receiver at its normal maximum rate across download and reboot | Compare receiver timestamps and the last acknowledged sequence before reboot with the first observations of the next session. Queued records have a drain gate. UART input can still arrive while producers are paused. |
| Disconnect both uplinks after a successful OTA and repeat the USB flash | The chosen USB image boots from factory with settings intact. Record its version on the console before reconnecting. |

For field commissioning after the Lab and Canary trials, set the paired
device to `--mode install --channel stable` and read the policy back. Stable
promotion can then expand from 1% to 10% to 100% using the tested image.
Monitor rollbacks and time to confirmation. Plan to run the track's
`make release-refresh-online` weekly and monitor its timestamp expiry.
Devices require fresh metadata even when the firmware stays on the same release.

## Store the test setup once

Run from the software repository root. These are persistent folders outside
Git, with private keys readable only by their owner:

```sh
python3 -m venv "$HOME/.local/share/navlisten/releases-venv"
"$HOME/.local/share/navlisten/releases-venv/bin/python" -m pip install \
  --require-hashes -r tools/releases/requirements.lock

make release-test-setup \
  RELEASE_PYTHON="$HOME/.local/share/navlisten/releases-venv/bin/python" \
  KEYS="$HOME/.config/navlisten/update-test-keys" \
  STATE="$HOME/.local/state/navlisten/update-test"
```

Run setup once; it refuses to overwrite existing keys or state. Keep the
whole key folder together. It contains `signers.json`, clearly named
`TEST-ONLY-…` keys, and a warning marker. `trust-root.json` in the state folder
contains public keys and may be embedded in an explicitly selected test build.
The trusted and open entry points reject this test configuration. A test setup
whose root lacks the `x_navlisten_profile` marker cannot be loaded; create
fresh key and state folders.

The routine host checks need no device, signing service or production key:

```sh
make release-tests \
  RELEASE_PYTHON="$HOME/.local/share/navlisten/releases-venv/bin/python"
make -C esp32/components/ota/test
```

To compile with test trust, activate the pinned ESP-IDF environment, then:

```sh
cd esp32
idf.py -B build/update-test \
  -D SDKCONFIG=build/update-test/sdkconfig \
  -D 'SDKCONFIG_DEFAULTS=sdkconfig.defaults;sdkconfig.defaults.s3;sdkconfig.defaults.update-test' \
  -D IDF_TARGET=esp32s3 \
  -D "NVF_TUF_ROOT_FILE=$HOME/.local/state/navlisten/update-test/trust-root.json" build
cd ..
```

Create a signed local fixture using that image's compiled build number:

```sh
make release-test \
  RELEASE_PYTHON="$HOME/.local/share/navlisten/releases-venv/bin/python" \
  KEYS="$HOME/.config/navlisten/update-test-keys/signers.json" \
  STATE="$HOME/.local/state/navlisten/update-test" \
  IMAGE=esp32/build/update-test/navfeeder-esp.bin RELEASE="$(cat BUILD_NUMBER)"
```

This signs locally and makes a TUF repository. It does not publish test
firmware to any origin. A test build asks only for `/firmware/test/v1/`, which
no tool publishes, so it never polls a release track. The host tests exercise
repository verification and interrupted publication locally. Network delivery
to real boards is exercised on the open track's Lab channel. Physical
power-loss, trial-boot rollback and observation timing tests remain necessary
before trusted approval.

## Hostnames and publishing

| Service | Hostname | Peer hostname |
| --- | --- | --- |
| Collector and app API | `in.intsat.net` | `in.intsat.space` |
| Firmware | `firmware.intsat.net` | `firmware.intsat.space` |
| Collector machine alias | `klax1-navlistener.intsat.net` | `klax1-navlistener.intsat.space` |

Both firmware origins serve each track below its own path on the existing
collector server, from one static directory per track:

| Track | Path | Static directory |
| --- | --- | --- |
| Trusted | `/firmware/trusted/v1/` | `/usr/local/www/navlistener-firmware/trusted` |
| Open | `/firmware/open/v1/` | `/usr/local/www/navlistener-firmware/open` |

A server configured for the older `/firmware/v1/` URL needs explicit mappings
for the track paths above. Before the first publication, a request for an empty
track's `metadata/timestamp.json` should reach its directory and return HTTP
404 on both hosts. After publication the same request must return HTTP 200 and
identical signed bytes on both hosts.

DNS aliases remain within their own domain, and TLS verifies the hostname
actually used. The second domain helps with domain-specific failures; both
names still share a server and network connection.

The C feeder, ESP pusher and Station app retry the approved collector alias
after connection/service failures. Authentication rejection is not a reason
to bypass credential checks. Firmware 1.0.0 gives the dedicated firmware
hostnames equal priority. Each check starts on a randomly selected host and
retries the full verification on its peer if necessary. An image download
starts on the host that supplied the verified metadata.

Both firmware hostnames require mutual TLS. The device presents its enrolled
operational leaf and signs the handshake with ATECC slot 0. The collector and
firmware connections can run concurrently. The updater tries the alternate
enrolled certificate when an issuer is unavailable. A missing credential or
a server that omits client authentication stops the transfer before flash is
written. Commission or renew the receiver's operational certificate before
its first network update. The attended Open USB installer works offline.

For an enterprise mirror, copy the signed repository to the same track path on
a dedicated HTTPS hostname. Keep immutable targets and versioned metadata,
then publish `metadata/timestamp.json` last. The hostname must present a valid
certificate trusted by the board and require the receiver's operational client
certificate. On a paired board, `ota.py --device DEVICE
set-mirror --key-file KEY --host updates.example.com` selects the mirror
across reboots and firmware updates. Use `--public` in place of `--host` to
restore the public pair. The embedded signing root and image checks apply on
every host.

On an open board running 1.0.0, the physical USB console accepts
`update status`, `update policy install lab`, `update check` and
`update postpone`. Set `update policy manual stable` to opt out.
The paired network tool also accepts `postpone`. Offline USB application
flashing remains available on open boards.

Other names were audited: the `traffic` pair has matching DNS records; apex
and `www` are separate websites and are not collector aliases. Custom receiver
addresses, explicit local DNS/NTP sources and tunnel endpoints remain their
own configured services. An arbitrary hostname is not rewritten by suffix.

### Release configuration

Keep one release configuration per track outside Git. The trusted track's
fields are:

```json
{
  "track": "trusted",
  "trusted_approved": false,
  "state_dir": "/secure/navlisten/releases",
  "signers": "/secure/navlisten/signers.json",
  "root": "/secure/navlisten/releases/trust-root.json",
  "origin_client": {
    "certificate": "/secure/navlisten/origin-reader.crt",
    "key": "/secure/navlisten/origin-reader.key"
  },
  "branch": "main",
  "remotes": ["origin", "github"],
  "build_command": ["python3", "/path/to/software/tools/releases/build_idf.py"],
  "publish_command": ["/secure/navlisten/publish-origin"],
  "hardware_min": 1,
  "hardware_max": 1
}
```

Replace the example paths. Leave `trusted_approved` false until keys,
hardware commissioning and rollback/soak testing have been reviewed. Initialize
trusted repository state with `release.py init-trusted --keys SIGNERS_JSON
--state STATE_DIRECTORY` after supplying the trusted adapters. The generated
public root is the one used by the firmware build and public verifier.

An open configuration names `"track": "open"` and `"open_approved"` in place
of those two fields, with its own `state_dir`, `signers`, `root` and
`publish_command`. A configuration serves one track: it is refused if it
carries the other track's approval, points at signers or a root marked for
another profile, or omits `track`.

Each track's publish wrapper uses the approved server transport to run the
origin adapter against that track's directory:

```text
/usr/local/bin/python3.12 /usr/local/libexec/navlisten-release-origin.py --track trusted --root /usr/local/www/navlistener-firmware/trusted
/usr/local/bin/python3.12 /usr/local/libexec/navlisten-release-origin.py --track open --root /usr/local/www/navlistener-firmware/open
```

Install that program from `tools/releases/origin.py`. It receives a JSON header
line and file bytes on stdin and returns a digest receipt. It has no signing
keys. It refuses path escapes, replacement of immutable objects, a timestamp
commit based on outdated state, an upload prepared for a different track and a
root marked for another profile. A wrapper pointed at the wrong directory
therefore stops at its first object and writes nothing. Publication uploads
immutable files, checks identical bytes through both hostnames, and publishes
timestamp last.

Activate the pinned ESP-IDF v5.5.4 environment and set these make variables:

```sh
export RELEASE_CONFIG=/secure/navlisten/release.json
export RELEASE_PYTHON="$HOME/.local/share/navlisten/releases-venv/bin/python"
make release-dry-run
make release NOTES=RELEASE-NOTES.md
```

`make release` reserves and commits `BUILD_NUMBER` and requires matching ELF
and application bytes from two isolated builds of that commit. Each pass
discards its source checkout, compiler objects and ELF after recording their
verification results. The first pass keeps the unsigned image, licenses and
provenance until the signed repository is ready. To put compiler work on
another disk, set `build_scratch_dir` in the release configuration to an
absolute directory on a filesystem that supports Unix permissions.

Both software remotes use one annotated tag, `firmware-N`, for a common field release.
It points to the reserved commit and records the SHA-256 of the signed image.
Open and Trusted use those same bytes. Each track separately signs its
metadata and selects its own rollout channel. Publishing a track starts its
release at 100% of Lab. A signed transaction records its progress. Every
command below acts on the track named by `RELEASE_CONFIG`.

```sh
make release-resume RELEASE=42
make release-check RELEASE=42
make release-promote RELEASE=42 CHANNEL=canary PERCENT=1
make release-promote RELEASE=42 CHANNEL=stable PERCENT=100
make release-withdraw RELEASE=42 CHANNEL=stable
make release-refresh-online
```

To prepare a signed candidate before the origins are ready, run
`"$RELEASE_PYTHON" tools/releases/release.py --config "$RELEASE_CONFIG" release --prepare-only --notes RELEASE-NOTES.md`.
This reserves a build number, builds twice and verifies the signed artifacts locally.
An open-track configuration can leave `open_approved` false and omit the publisher during preparation.
Use `resume --prepare-only --release N` to continue an interrupted build.
When ready to publish, supply the approved configuration and run `make release-resume RELEASE=N`.
The publisher checks both origins against the recorded starting timestamp before pushing the release.

A prepared candidate does not keep. Its timestamp was signed when it was prepared and
expires 14 days later, so publish within that time: `release-resume` prints the remaining
lifetimes, refuses a candidate whose timestamp, snapshot or channel metadata has expired,
and does so before any tag or push. Replace a candidate that is too old, or that testing
showed to be wrong, with a successor built on it:
`release.py --config "$RELEASE_CONFIG" release --prepare-only --supersede-prepared N --notes RELEASE-NOTES.md`.
The successor takes the next number and is the one to resume and publish. The replaced
candidate's files are published with it, because the successor's signed metadata was
built on them, and its release stays listed by the releases role; `release-promote`
refuses it, so no channel selects a build that was replaced before it reached a device.

`main` may move on between preparing and publishing. The publisher pushes the release tag
and leaves a branch that already contains the release commit as it is. It advances a
branch that is behind, and refuses one that does not contain the commit before creating
the tag.

Use the actual reserved number; metadata-only transactions print names such
as `metadata-7`, which `release-resume` also accepts. Do not edit or delete
published images or reduce metadata versions to undo an interrupted release.
Resume the transaction, or publish a higher-version correction. Withdrawal
prevents another install; it does not remotely downgrade running firmware.
The bounded release index retains channel-selected releases and recent releases;
older unselected entries leave the index when it would exceed 32 targets.
The published repository retains their immutable files. The release tool
removes a candidate's working directory after verified publication or once a
verified successor contains its objects. Transaction signatures, build hashes
and inventories remain available. The USB installer's signed image shares the
repository file on the same filesystem.

Renew online metadata regularly: timestamp expires after 14 days, the other
online roles after 45 days, and nothing runs `release-refresh-online` for you.
Every command first prints each role's remaining lifetime and warns 90 days
before an offline role expires; a collector that serves the catalog reports
the same through `navlistener_update_metadata_expiry_timestamp_seconds` and
its log. Freshness checks deliberately stop updates when metadata expires,
while normal collection continues.

### Renewing the offline roles

The top-level targets role is signed once at initialisation and the releases
role with each release; both expire after one year, root after two. Each
renewal is a signing ceremony with the offline adapters connected:

```sh
make release-renew-offline ROLES=targets            # or releases, or targets,releases
make release-rotate-root                            # the next root, same keys
make release-rotate-root NEW_SIGNERS=/secure/navlisten/next-signers.json
```

`release-renew-offline` re-signs the named roles unchanged, one version
higher, then publishes new snapshot and timestamp metadata exactly like a
promotion. `release-rotate-root` publishes the next `N.root.json`, signed by
the current root threshold and, with `NEW_SIGNERS`, by the new one as well:
that root names the new configuration's root, targets, snapshot and timestamp
keys, and the targets role is re-signed when its keys changed. The delegated
releases and channel keys are named by the targets role and cannot move in a
rotation. After a hand-over, point the release configuration's `signers` at
the new file before the next command; the old configuration no longer
satisfies the published root. Devices and the public verifier walk the root
chain from the root they trust, so the embedded bootstrap root stays as it is.

These two commands are the only ones that start from a repository whose
offline roles have already expired: rotate root first when it has lapsed, then
renew the targets or releases role, and include every expired role in the same
`ROLES`. Everything else refuses until the renewal is published. An expired
role only stops updates; renewing late harms no device.

### Preparing a common field application

Both external release configurations need a `common_application` object.
Its `roots` map names the absolute public bootstrap root paths under `open`
and `trusted`. Its `image_signers` entry names the Trusted firmware signer
configuration. Set `common_peer_config` in each release configuration to the
absolute path of the other configuration. The publisher verifies that both
metadata authorities signed transactions for the same source and image before
pushing a release tag. The release transaction pins both root hashes and the
first Secure Boot image key ID.

Reserve the build once with the Open configuration. After two reproducible
builds, the release tool signs the application once. Prepare the Trusted
repository from that immutable transaction with the same software checkout:

```sh
"$RELEASE_PYTHON" tools/releases/release.py --config "$OPEN_CONFIG" release --prepare-only --notes "$NOTES"
"$RELEASE_PYTHON" tools/releases/release.py --config "$TRUSTED_CONFIG" adopt-common --from-config "$OPEN_CONFIG" --release "$BUILD"
```

The two signed release manifests must have the same application SHA-256. Each
track still has its own release approvals, rollout channel and publication
transaction. Before publishing 1.0.0, trial the shared bytes on an unlocked
board and on a separately commissioned locked board. Check the running build,
collector-verified hardware evidence, confirmation and recovery on both.
For an offline USB upgrade of an Open board, use the signed application from
the transaction and its existing layout. A common application requires its
signature block even when it boots on unlocked hardware.

### Preparing firmware signing keys on removable media

The open and trusted tracks both verify signed firmware and signed update metadata. An open GPS board permits an attended USB reflash. A trusted board also enforces the approved firmware keys in hardware at boot. Track selection is independent of access to downloads and the visibility of observations.

The legacy track-specific image signers each have three independent RSA-3072 keys. Common applications use the Trusted image signer on both tracks. Record their roles as **active**, **rotation**, and **recovery**. Use a distinct set for the other track. The Factory CA appliance has its own firmware key, and its onboard CA keys issue device certificates. Keep those keys separate from both GPS firmware sets.

1. Mount an encrypted volume for the private keys. On a FAT-formatted removable drive, an AES-256 disk image with a filesystem that supports Unix permissions works. Set `umask 077`. Generate each private key as an encrypted PKCS#8 PEM using the OpenSSL commands below, with a unique filename for each track and slot. The file adapter also checks the PEM encryption and file permissions when the volume is unlocked.
2. Export each public PEM and record its track, slot, and Secure Boot key ID. From the software checkout, run `"$RELEASE_PYTHON" tools/releases/release.py signer-entry --firmware --public-key "$PUBLIC_PEM"`. The identifier hashes the ESP Secure Boot public-key representation. A SHA-256 checksum of the PEM file serves a different purpose. Compare all six IDs for uniqueness and keep the public record apart from the private vault.
3. Close the encrypted image before copying it. Compare the closed primary and backup files byte for byte. To verify recovery, unlock the backup, derive a public key from each recovered private key, and compare its signer ID with the independent record. Keep the unlock material available to the custodian. Two files on one card share a failure point, so keep a verified copy on separate physical media for production recovery.

The firmware signer authenticates an executable. Publishing an update also uses the track’s TUF metadata signers. Enrollment of the GPS device’s own certificate is a separate commissioning step.

### Bringing up the open track

The open track needs its own complete key set: fourteen P-256 metadata keys
(three each for root, targets and releases; one each for Stable, Canary, Lab,
snapshot and timestamp) and three RSA-3072 firmware keys. Never reuse a trusted
key here. Generate each as an encrypted PKCS#8 file, mode `0600`, outside Git,
with a generated passphrase that is backed up with the key:

```sh
umask 077
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -aes-256-cbc -out open-root-0.key
openssl pkey -in open-root-0.key -pubout -out open-root-0.pub
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -aes-256-cbc -out open-firmware-0.key
openssl pkey -in open-firmware-0.key -pubout -out open-firmware-0.pub
```

`release.py signer-entry --public-key FILE.pub` prints the `public` object for
a metadata key, and with `--firmware` the `key_id` for a firmware key. It reads
no private material. Assemble them into a `signers.json` whose `profile` is
`open`, as described under [signing adapters](#signing-adapters-and-the-dangerous-parts),
then:

```sh
"$RELEASE_PYTHON" tools/releases/release.py init-open \
  --keys /secure/navlisten-open/signers.json --state /secure/navlisten-open/releases
```

Create the open static directory on the server, install its publish wrapper,
and confirm both hostnames serve `/firmware/open/v1/` under the
[static origin requirements](SOFTWARE-UPDATES.md#static-origin-requirements).
An attended USB flash of an open build carrying the generated root enrolls
the board on this track. Build the USB baseline in its own directory.

```sh
cd esp32
idf.py -B build/open \
  -D SDKCONFIG=build/open/sdkconfig \
  -D 'SDKCONFIG_DEFAULTS=sdkconfig.defaults;sdkconfig.defaults.s3;sdkconfig.defaults.open' \
  -D IDF_TARGET=esp32s3 \
  -D NVF_TUF_ROOT_FILE=/secure/navlisten-open/releases/trust-root.json build
python tools/production_profile.py --profile open build/open/sdkconfig
cd ..
```

Set `open_approved` once the keys are backed up and the origin serves, then
release with `RELEASE_CONFIG` naming the open configuration. New releases start
in Lab. Select Lab on the development board using the paired key and the
[automatic update test procedure](#test-an-automatic-update-on-one-board),
then promote to Canary and Stable after testing. The updater needs a
readable hardware manifest: a board whose manifest EEPROM is unpopulated
reports `ELIGIBILITY_HARDWARE_UNKNOWN` and stays on its running app.

An open build never enables Secure Boot or flash encryption, and an open board
does not become a trusted one by updating. Open signing keys deserve the same
custody as trusted ones: they are the only thing standing between the network
and every unlocked board that follows the track.

The open profile also sets `CONFIG_NVF_SETUP_CONSOLE_PASSWORD=n`, as the
production profile does: a fielded open board prints its setup-AP
password on the USB console only on the boot that creates the label (the
`NEW SETUP LABEL` line), never again on a later unprovisioned boot or after the
eight-second configuration reset. Capture that first line at the bench as
[PROVISIONING.md](PROVISIONING.md) describes; afterwards the password is
available only from the physical label or the paired app.

## Signing adapters and the dangerous parts

There are two independent kinds of signing key:

- **Firmware keys** authorize code that can boot. Three separate RSA-3072
  public-key digests reserve the active and recovery slots.
- **Metadata keys** authorize releases and channel choices. Root, targets and
  releases each require two of three separate P-256 keys. Stable, Canary, Lab,
  snapshot and timestamp each use their own online key.

`signers.json` names its `profile` (`trusted`, `open` or `test`) and lists each
metadata role under `roles`, with `public` containing the TUF key (`keyid`,
`keytype`, `scheme`, `keyval.public`) and `command` containing an argument
array. A command reads canonical metadata bytes and returns a TUF signature
JSON object. `firmware` lists three entries with `public` PEM path, `key_id`
and optional `command`; `firmware_active` selects the active index. That
command reads padded image bytes and returns a 384-byte RSA-PSS signature.
Each track has its own separately created configuration; one marked for
another profile is refused, and only `test` may name unencrypted key files.
The unused third offline signer may be disconnected; two valid signatures are
still required. Adapter output is verified against its configured public key.

The supplied `file_signer.py` supports encrypted private PEM files outside Git,
with mode `0600`, for either release track. It prompts for the passphrase on
the terminal, or accepts the *name* of a private environment variable through
`--passphrase-env`. Add `--firmware` for the RSA adapter. A vault or hardware
signer can implement the same stdin/stdout interface. No private-key path
enters the firmware build.

**Do not flash a production bootloader onto an unlocked board yet.** Its first
boot can permanently enable Secure Boot and flash encryption and restrict USB
recovery. Normal update commands do not do this. The production profile is
provided for build verification; chip locking is a separate attended operation.

The production profile sets `CONFIG_SECURE_BOOT_V2_ALLOW_EFUSE_RD_DIS=y`. By
default the bootloader write-protects the eFuse read-protection field when it
enables Secure Boot; the microcontroller key is generated afterwards and its key
block must then be read-protected, so the field has to stay writable until
[`commission keygen`](COMMISSIONING.md#keygen) seals it as its last step. A locked
production module uses five of the six eFuse key blocks: three Secure Boot
digests, one XTS-AES-128 flash-encryption key, and one
`HMAC_DOWN_DIGITAL_SIGNATURE` key for the microcontroller. One remains. Confirm
that list against the ESP-IDF security guide for the pinned IDF version, on a
scrap module, before the first production burn.

Before locking a chip, retain encrypted backups of the production signing
keys and their passphrases, verify the three intended public-key digests and
recovery slots, and test a signed factory recovery image. Losing every trusted
signer can prevent future firmware updates. Disclosing signing keys can let
someone authorize firmware. Keep private keys off Git and the firmware server;
public roots, public key digests and signed images are safe to distribute.

## Device and collector controls

The local tool uses the separately paired per-device HMAC key:

```sh
python3 esp32/tools/ota.py --device DEVICE status
python3 esp32/tools/ota.py --device DEVICE check --key-file PRIVATE_PAIRING_KEY
python3 esp32/tools/ota.py --device DEVICE update --key-file PRIVATE_PAIRING_KEY
python3 esp32/tools/ota.py --device DEVICE set-policy --key-file PRIVATE_PAIRING_KEY --mode download --channel lab
```

Download, install and cancel are also separate commands. `service-recovery`
is the explicit attended image/URL path. It does not consult the repository, so
it applies no release sequence, withdrawal or channel: the pairing key alone
selects the image. A trusted board still boots only an image signed by a fused
Secure Boot key; an open board checks only that the image is built for it. It is
also the one way to replace a release that can no longer reach a collector, since
unattended installation waits for an acknowledged, empty queue. An install that discards backlog
requires the explicit `--discard-backlog` option; the response reports records
present when producers paused. Use normal safe install for unattended devices.

Collector controls are opt-in. `[updates]` requires an absolute `state_file`,
at least one published static tree (`repository_path` for the trusted track,
`open_repository_path` for the open track; they must differ), and
`[[updates.principal]]` entries with `id`, `token_sha256` and explicit
`[[updates.principal.device]]` grants containing `observer_id`, `enrollment_id`,
`organization_id` and `collector_instance_id`. A read credential gains no update
permission unless it is also explicitly granted here. Changes take effect when
the collector restarts. Do not expose its private request-state file. The state
holds one record and one session per device, at most 1024 distinct devices
across every principal (the same device granted to several principals counts
once); a configuration granting more fails validation rather than enrolling
devices that could never be commanded, and any refusal the state itself makes
is logged and counted in `navlistener_update_capacity_refusals_total`.

Each device reports the track it was built to follow as `trust_profile`
(`trusted`, `open`, `test`, or `unreported` from firmware that predates the
field) in `ota.py status`, the collector API and the app. The collector offers
a device only its own track's releases. Treat the report as a label for sorting
the fleet, not as proof: firmware on unlocked hardware can report anything, so
a device counts as trusted because it was commissioned and locked, never
because it says so.

That is now something the collector verifies. A commissioned board presents a
manufacturer-signed record on every connection and, when it was locked, a proof
from its own microcontroller key bound to the TLS session
([commissioning and hardware trust](../../docs/COMMISSIONING.md);
[the firmware's side](COMMISSIONING.md)). The collector's conclusion is
`hardware_trust`, which `ota.py status` shows beside `trust_profile` together
with `evidence_error` and whether a record is installed. `trust_profile` remains
the build's own claim; `hardware_trust` is what a collector established.

The app shows controls only when its current private-session credential has
that grant. Requested/accepted is a command receipt; downloaded, rebooting,
confirmed and rolled-back come from device telemetry. The collector retains
32 recent requests and 32 state transitions per device. UUID retries within
that retained history reuse the original command. Device command numbers are
monotonic and persist before side effects. Old connections cannot replace the
latest admitted session's updater state.

The app can check, download, safely install, update now or cancel. Mode/channel
changes use the paired local tool. Automatic installation requires a collector
configured for durable acknowledgments, an empty backlog, a record-boundary
producer pause and a final durable acknowledgment. A live-only collector makes
the device wait; the updater does not silently discard observations.

Metrics include update checks, errors, rollbacks, release adoption, the
reported track (`navlistener_update_trust_profile_info`), the verified hardware
trust of the session (`navlistener_update_hardware_trust_info{observer,trust}`),
reports in which a device's Secure Boot or TUF release key id differs from its
previous report (`navlistener_update_key_id_changes_total{observer,key}`, the
evidence wanted when a track or key rotation goes wrong),
security profile drift, last report time, staging time, time waiting for
safe reboot and, for each track the collector serves, when every catalog role
expires (`navlistener_update_metadata_expiry_timestamp_seconds{track,role}`,
checked at startup and every six hours, with a log line 90 days before an
offline role expires and a week before an online one). Drift is raised when security flags contradict the reported track:
a trusted build that is not fully locked, or an open or test build on a locked
chip. On a collector that verifies commissioning evidence it is also raised when
a device reports `trusted` while the session's verified `hardware_trust` is not
`trusted`; a collector that pins no manufacturer keys cannot tell and does not
raise it for that reason. An unlocked open device is expected and does not raise
it. The update record carries `hardware_trust` beside the device-reported
status, so the claim and what was established can be read together. Use report
freshness alongside staging/waiting timestamps when alerting.
