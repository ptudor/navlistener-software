# Operating software updates

Open and Trusted hardware fetch the same signed ESP32-S3 application and the
same signed catalog. Stable, Canary and Lab are rollout channels within it.
Both firmware hostnames serve `/firmware/v1/`. An enterprise mirror serves
that same path. Each device authenticates with its enrolled ATECC certificate.

| Hardware | Verification at the receiver |
| --- | --- |
| Open | The running signed application supplies the update key. The bench USB installer can update an unlocked board offline. |
| Trusted | Secure Boot verifies the fused signing-key digest at boot. The board uses release flash encryption and encrypted update storage. |

## During development

- Setup prints the persistent setup-AP password on the console each time
  setup starts, including after a configuration reset. This is the setup
  password, not the password of the Wi-Fi network the observer joins.
- Secure Boot builds and chips with Secure Boot already enabled suppress
  these console secrets. Ordinary development does not enable Secure Boot.
- S3 **layout 3** doubles the factory and both OTA slots to **4 MiB each**.
  It retains a 3.25 MiB reservation for P3 firmware staging, 128 KiB update-state NVS and
  the 512 KiB journal. The partition table moves to `0x10000` to accommodate
  the secure bootloader. `partitions.csv` is retained for the unsupported C6's old 4 MB-flash layout;
  `partitions-s3.csv` describes the installed 16 MB S3 module.
- Moving an existing development board to this layout is a USB erase/reflash
  followed by fresh provisioning and a new setup label. Save the connection
  settings first; the erase also clears the journal. Use a fresh build directory
  as shown in the README. App-only OTA cannot change the partition table.
  Subsequent configuration resets reprint the same persistent setup password.
- The field application embeds one public bootstrap root and persists its
  verified rotations. Use the signed USB installer for an unlocked bench
  receiver with the supported partition layout. A fresh field catalog starts
  in automatic Stable on known field hardware. Select Lab explicitly for a trial.

Build/flash instructions remain in the [ESP32 README](../README.md). The
attended `first-boot-flash` command refuses builds that enable chip locking.
No updater or release command runs eFuse programming.

## Test an automatic update on one board

Use one unlocked ESP32-S3 with a readable hardware manifest. Pick two signed field
builds that trust the same root. The USB baseline must boot and collect on this
board. The Lab candidate must have a higher release number and include the
board's hardware revision. A local rebuild with the same number is already
current for OTA purposes.

**Check the candidate before it goes online.** From the software repository
root, point `CANDIDATE` at the prepared transaction's `candidate` directory and
`FIELD_ROOT` at the public bootstrap root used for the USB build. Set
`BOARD_FAMILY` and `BOARD_REVISION` from the board manifest, for example
`gnss-color-zed-x20` and `2` for X20 revision B. This runs the firmware's
metadata verifier on the host with layout 3 and today's clock. Expect
`refresh=0`, the intended release sequence and the signed channel generation.
The host verifier defaults to Lab. For a promotion, select each affected
channel explicitly with `--channel=stable`, `--channel=canary` or
`--channel=lab`. Test each supported board family and revision with both
`--hardware=open` and `--hardware=trusted`. Use the firmware family from the
board manifest, such as `gnss-color-mosaic-p3` for the P3. Omitting
`--family` selects a NEO. Channels can select the same image with
different generations.

```sh
make -C esp32/components/ota/test tuf-client
cmp "$FIELD_ROOT" "$CANDIDATE/metadata/1.root.json" &&
  esp32/components/ota/test/build/update_tuf_test "$CANDIDATE" 0 \
    --channel=lab --hardware=open --family="$BOARD_FAMILY" --revision="$BOARD_REVISION" --now="$(date +%s)"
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

Use the factory commissioning procedure to install the bootloader and partition
table on new hardware. A commissioned Open board on layout 3 takes the signed
field application through the offline USB installer above.

**Unattended Lab run.** On the Open board's USB console, enter
`update policy install lab` and read it back with `update status`. Connect
Wi-Fi or Ethernet and use a collector that advertises `durable_ack` so the
receiver can drain its spool and reboot. An X20 initializes Ethernet during
setup and requests a DHCP lease when the link comes up.

Both firmware hosts must serve the Lab catalog over HTTPS. For an authorized
client, `metadata/timestamp.json` returns HTTP 200 after publication and a
missing next numbered root returns HTTP 404. For management over the LAN, use
the board's address and its previously paired local control key.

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
| Disconnect both uplinks after a successful OTA and install a signed image by USB | The board boots the selected OTA slot and retains its commissioning record. Read the running version and policy over USB before reconnecting. |

For field commissioning after the Lab and Canary trials, set the paired
device to `--mode install --channel stable` and read the policy back. Stable
promotion can then expand from 1% to 10% to 100% using the tested image.
Monitor rollbacks and time to confirmation. Run `make release-refresh-online`
for the shared field catalog before its timestamp expires.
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
The field release tooling rejects this test configuration. A test setup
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
to real boards is exercised on the field catalog's Lab channel. Physical
power-loss, trial-boot rollback and observation timing tests remain necessary
before a rollout to locked boards.

## Hostnames and publishing

| Service | Hostname | Peer hostname |
| --- | --- | --- |
| Collector and app API | `in.intsat.net` | `in.intsat.space` |
| Firmware | `firmware.intsat.net` | `firmware.intsat.space` |
| Collector machine alias | `klax1-navlistener.intsat.net` | `klax1-navlistener.intsat.space` |

The catalog base is `https://firmware.intsat.net/firmware/v1/` or
`https://firmware.intsat.space/firmware/v1/`. Both read one static tree,
`/usr/local/www/navlistener-firmware/field`. With an admitted client
certificate, `metadata/timestamp.json` returns HTTP 200 and identical bytes
on both hosts after publication. A missing next numbered root returns 404.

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

For an enterprise mirror, copy the signed repository to the same `/firmware/v1/` path on
a dedicated HTTPS hostname. Keep immutable targets and versioned metadata,
then publish `metadata/timestamp.json` last. The hostname must present a valid
certificate trusted by the board and require the receiver's operational client
certificate. On a paired board, `ota.py --device DEVICE
set-mirror --key-file KEY --host updates.example.com` selects the mirror
across reboots and firmware updates. Use `--public` in place of `--host` to
restore the public pair. The embedded signing root and image checks apply on
every host. A mirror operator can delay making a signed catalog available
while its metadata remains valid. Issuing a different channel selection
requires the channel signing authority trusted by the receivers.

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

Keep one field release configuration outside Git.

```json
{
  "field_approved": false,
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

Set the paths for the signing workstation. Initialize the catalog once with
`release.py init-field --keys SIGNERS_JSON --state STATE_DIRECTORY`.
The resulting public root goes into the common application. Set
`field_approved` for publication after the signing keys and origin are ready.
The origin wrapper runs the following command on the firmware server.

```sh
/usr/local/bin/python3.12 /usr/local/libexec/navlisten-release-origin.py --root /usr/local/www/navlistener-firmware/field
```

Install that program from `tools/releases/origin.py`. It receives a JSON header
line and file bytes on stdin and returns a digest receipt. It has no signing
keys. It refuses path escapes, replacement of immutable objects, a timestamp
commit based on outdated state, an upload prepared for a different track and a
root marked for another catalog.

Every publishing command sends the origin only the files it adds. A release
adds its image, provenance, licenses, notes, and manifest with the metadata
that lists them. A promotion adds one channel file with its metadata. The
publisher reads each of those files back through both hostnames and publishes
timestamp last. A file that an earlier publication sent and read back is not
sent again. Origins that hold no timestamp are sent every file.

A clean TUF client resolves all channel decisions and their selected manifests
locally, then through both hostnames using the proposed timestamp before
commit. It verifies the published result through both hostnames again,
including holds, withdrawals and channels without a release. After a
publication that signs an offline role (`make release`,
`release-renew-offline`, or `release-rotate-root`) it verifies every release
the releases role lists. After `release-promote`, `release-withdraw`, or
`release-refresh-online`, which sign online roles only, it verifies the
releases the channels select. `make release-check RELEASE=N` verifies any one
listed release at any time.

If the final verification fails, the timestamp is already public and the
transaction stays unfinished. Run `make release-resume` with its name. A
transaction resumed after its timestamp was published sends every repository
file again, reads each one back, and verifies every listed release. The origin
stores a file it has lost and refuses one whose bytes differ, so this restores
a missing file and stops on a changed one.

For firmware 40, use a fresh shell and the [pinned toolchain](../../tools/releases/toolchain.json).
Install ESP-IDF v6.1.1 in its own directory with a separate tools directory
and Python environment. Set `NVF_ESP_PQC_PATH` to the matching recursive
[esp-pqc checkout](../README.md#hybrid-tls-on-the-esp32-s3). This component
supplies Mbed TLS 4.1.2 in the field build. Upgrading ESP-IDF alone leaves
that library unchanged. Retain the previous environment to reproduce firmware 39.

Activate the environment and set the release variables.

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
Open and Trusted use those same bytes. Each new release starts at 100% of Lab.
Promotion and withdrawal apply to every device on the selected channel.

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
The field configuration can leave `field_approved` false and omit the publisher during preparation.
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

If root has expired, rotate it with the signers for all other expired roles
available in the same ceremony. Otherwise include every expired offline role
in `ROLES`. A rotation renews expired targets, releases and channels before
the timestamp can be published.

If a pending publication expires, run the release tool with
`resume --release TRANSACTION --recover-expired`. Both origins must agree on
the candidate timestamp or its recorded predecessor. A recorded commit must
still be present. The command signs higher versions, retains the previous
inventory and signed decision, and repeats the full proof. Use ordinary
resume after an interruption once the successor has been recorded.

### Building the common field application

The release tool builds `sdkconfig.defaults.common` with
`NVF_TUF_ROOT_FILE` pointing at the catalog's public root. It verifies two
independent builds, checks the root digest in their provenance, and signs
the executable once. Commissioning determines each receiver's bootloader,
storage protection and lock state.

### Preparing firmware signing keys on removable media

Protect the hardware image keys for the lifetime of the fleet. The active
public RSA digest must match a non-revoked eFuse digest on each locked
receiver. Provision backup keys and verify them before locking a chip.

1. Keep the existing active, rotation, and recovery image keys on encrypted
   media. Retain the encrypted RSA-3072 PKCS#8 PEMs with mode `0600`.
   The Factory CA and device certificate keys have separate purposes.
2. Export the three public keys and record the Secure Boot ID of each with
   `release.py signer-entry --firmware --public-key FILE.pub`. This hashes
   the ESP Secure Boot public-key representation. Verify all three IDs.
3. Close the encrypted volume and verify a copy on separate physical media.
   Test recovery by unlocking the copy, deriving the public keys and comparing
   their IDs with the independent record. Retain the unlock material.

### Initializing the field catalog

Supply the fourteen P-256 metadata keys and three RSA-3072 image keys
described below in a `signers.json` marked `field`. The workstation can
use the same hardware image keys already provisioned on the receivers.
`release.py signer-entry --public-key FILE.pub` prints a public metadata
entry. Add `--firmware` for an image key ID. Run `init-field` once and
retain that public root across releases. Follow the offline USB procedure
above to install the baseline on an unlocked bench receiver.

## Signing adapters and the dangerous parts

There are two independent kinds of signing key:

- **Firmware keys** authorize code that can boot. Three separate RSA-3072
  public-key digests reserve the active and recovery slots.
- **Metadata keys** authorize releases and channel choices. Root, targets and
  releases each require two of three separate P-256 keys. Stable, Canary, Lab,
  snapshot and timestamp each use their own online key.

`signers.json` names its `profile` (`field` or `test`) and lists each
metadata role under `roles`, with `public` containing the TUF key (`keyid`,
`keytype`, `scheme`, `keyval.public`) and `command` containing an argument
array. A command reads canonical metadata bytes and returns a TUF signature
JSON object. `firmware` lists three entries with `public` PEM path, `key_id`
and optional `command`; `firmware_active` selects the active index. That
command reads padded image bytes and returns a 384-byte RSA-PSS signature.
Field and test signers have separate configurations. Only test signers may name unencrypted key files.
The unused third offline signer may be disconnected; two valid signatures are
still required. Adapter output is verified against its configured public key.

The supplied `file_signer.py` supports encrypted private PEM files outside Git,
with mode `0600`, for field releases. It prompts for the passphrase on
the terminal, or accepts the *name* of a private environment variable through
`--passphrase-env`. Add `--firmware` for the RSA adapter. A vault or hardware
signer can implement the same stdin/stdout interface. No private-key path
enters the firmware build.

**Stop before writing a production bootloader.** Its first boot can permanently
enable Secure Boot and flash encryption and restrict USB recovery. Follow the
[locked observer procedure](LOCKED-OBSERVERS.md) for the offline checks,
physical qualification, and approval of one specific target. Ordinary
release and USB update commands cannot establish a locked baseline.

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

Download, install and cancel are also separate commands. For attended recovery
without a collector connection, `service-recovery` uses a paired operator's
explicit image URL and SHA-256 in place of catalog discovery. Use a signed
artifact on an authorized firmware host. On both hardware profiles the common
application verifies the image signature before selecting the new slot. An
Open ESP32 takes the signing-key digest from the running signed app. A Trusted
ESP32 takes it from eFuse and also verifies the signature at boot.

Direct recovery requires `--acknowledge-reboot-and-backlog-loss`. For a staged
catalog release, an attended `install --discard-backlog` reports the records
still queued when producers paused. Automatic installation waits for durable
collector acknowledgments and an empty queue.

Collector controls are opt-in. `[updates]` requires an absolute `state_file`,
the absolute `repository_path` of the field catalog, and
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

Preflight counts stored enrollments and active grants together. After reviewing
removed grants, set `archive_retired = true` in `[updates]` to move those records
at startup into a private directory alongside the state file with suffix
`.retired`. Preserve this directory with the state file in backups. Each archive
retains the enrollment identity, highest command, requests and transitions.
Startup restores a matching enrollment automatically. Replacing any identity
field creates a distinct record. Earlier retirement snapshots remain on disk.

The most recent eligible handshake owns both command delivery and update reports,
even when two connections have the same boot ID. When that connection closes,
a fresh handshake is required for control. Raw observations can continue on
other admitted connections.

Each receiver reports its local hardware profile in `trust_profile`. Open and
Trusted receivers see the same rollout choice. The dashboard's `hardware_trust`
comes from the collector's verification of the enrolled device.

A commissioned board presents a
manufacturer-signed record on every connection and, when it was locked, a proof
from its own microcontroller key bound to the TLS session
([commissioning and hardware trust](../../docs/COMMISSIONING.md);
[the firmware's side](COMMISSIONING.md)). The collector's conclusion is
`hardware_trust`, which `ota.py status` shows beside `trust_profile` together
with `evidence_error` and whether a record is installed. `trust_profile` remains
the device's own claim; `hardware_trust` is what a collector established.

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
reported hardware profile (`navlistener_update_trust_profile_info`), the verified hardware
trust of the session (`navlistener_update_hardware_trust_info{observer,trust}`),
reports in which a device's Secure Boot or TUF release key id differs from its
previous report (`navlistener_update_key_id_changes_total{observer,key}`, the
evidence wanted when a track or key rotation goes wrong),
security profile drift, last report time, staging time, time waiting for
safe reboot and when each role in the field catalog
expires (`navlistener_update_metadata_expiry_timestamp_seconds{track,role}`,
checked at startup and every six hours, with a log line 90 days before an
offline role expires and a week before an online one). Drift is raised when security flags contradict the reported hardware profile:
a receiver reporting Trusted with incomplete hardware protections, or a locked
chip reporting Open or Test. On a collector that verifies commissioning evidence it is also raised when
a device reports `trusted` while the session's verified `hardware_trust` is not
`trusted`; a collector that pins no manufacturer keys cannot tell and does not
raise it for that reason. An unlocked open device is expected and does not raise
it. The update record carries `hardware_trust` beside the device-reported
status, so the claim and what was established can be read together. Use report
freshness alongside staging/waiting timestamps when alerting.
