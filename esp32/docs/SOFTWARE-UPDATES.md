# Software updates for the ESP32-S3 observer

**Status:** implemented development baseline; production commissioning and
hardware acceptance remain gated. See [UPDATE-OPERATIONS.md](UPDATE-OPERATIONS.md)
for current commands, key storage, hostname pairs and the layout 3 USB baseline.

**Scope:** custom ESP32-S3 observer hardware and its collector/operator surfaces

### Implementation boundary

This document defines the complete update contract. The development baseline
implements signed discovery, staging, local and collector controls, status,
and release tooling; it does not establish production acceptance of every
requirement below. In particular:

- Starting with firmware 1.0.0, a supported, identified board running the
  common field application starts with automatic installation on Stable
  when it has no saved updater record. An upgrade preserves its saved mode,
  including Manual. The protected setup page offers opt-out and postponement.
- Installation gates spool producers and drains already enqueued records. This
  is not yet a receiver-level pause: UART input can continue while the producer
  is blocked. Lossless receiver quiescence and physical power-cut/rollback
  acceptance remain prerequisites for claiming lossless automatic installation.
- Maintenance windows, update LED sweeps, and the complete advisory/release-note
  presentation described below remain follow-up work.

The supported board has 16 MiB flash and 8 MiB PSRAM. The earlier ESP32-C6
development board is unsupported; increasing its flash alone does not supply
the supported board's provisioning, peripheral and recovery configuration.

The observer should update like an appliance. An operator can leave it on
automatic updates, ask it to download without rebooting, or control every step.
Publishing one release is a resumable command. A failed download keeps the
current application running, a failed trial boot rolls back, and an incomplete
publication never becomes discoverable, trusted, or eligible through TUF.

This contract builds on the authenticated local OTA service, dual OTA
slots, factory image, HTTPS downloader, image checks, and ESP-IDF boot rollback.
The implementation adds signed release metadata,
scheduled checks, staged installation, safe rebooting, rollout control,
operator interfaces, and production device security.

## Outcomes

- `make release` increments the build number, validates the tree, builds the
  production image, signs it, publishes immutable files, verifies the public
  result, and publishes TUF timestamp metadata last. It starts the release in
  Lab; Canary and Stable move only through explicit promotions.
- Each observer has one update mode: **Manual**, **Download automatically**, or
  **Install automatically**. The recommended default is Install automatically.
- Devices check directly over HTTPS in a stable weekly slot. A collector can
  send a small hint so a newly published release is discovered sooner.
- Download and install are separate operations. A device may hold a verified
  image in its inactive OTA slot until an operator or policy asks it to reboot.
- Automatic installation waits until incoming data can be paused and every
  buffered record has a durable collector acknowledgment.
- Every accepted release has two independent proofs: TUF target metadata
  authorizes it, and ESP32 Secure Boot v2 authenticates the application image.
- Open and Trusted receivers use the same signed catalog and application.
  The ESP32 enforces its hardware profile locally.
- Operators see the current, available, downloaded, and trial versions, with
  progress, release notes, last check, and a stable error code.
- The factory application remains an offline recovery path.

## Changes from the current OTA service

| Current service baseline | Fleet update system |
| --- | --- |
| Operator supplies a local image, URL, and digest | Device discovers a release through authenticated TUF targets |
| Download and boot selection are one request | Download stages; install selects the slot later |
| Per-device HMAC authorizes one supplied URL and digest | HMAC authorizes the local action; TUF and Secure Boot authorize content |
| Reboot follows a short best-effort drain | Receiver pauses and every final sequence receives a durable ACK |
| Status is local and transient | Local, collector, app, telemetry, and journal share one persisted state |
| One device at a time | Stable weekly checks, collector hints, cohorts, promotion, and withdrawal |
| Development security configuration | One signed field image on Open and Trusted hardware, with a separate bench test profile |

Layout 3 uses 4 MiB OTA slots and a 4 MiB immutable factory slot. The
first production baseline still requires an attended full-device flash because
an app update cannot safely replace its own bootloader, partition table, or
eFuse trust state.

## Operator experience

The local command line and the collector-backed app expose the same model:

```text
Software Update

Current          0.1.0 (build 27)
Channel          Stable
Mode             Install automatically
Last checked     18 minutes ago
Available        0.1.1 (build 31) — Recommended
Download         Complete and verified
Install          Waiting for buffered observations to be acknowledged
```

The controls are deliberately small:

- **Check now** runs a fresh TUF metadata refresh.
- **Download** writes and verifies the inactive slot without changing the boot
  partition.
- **Install** finds a safe point, switches the boot partition, and reboots.
- **Update now** performs check, download, and safe install.
- **Cancel download** stops an active transfer or forgets a staged image.
- **Mode** selects Manual, Download automatically, or Install automatically.
- **Channel** defaults to Stable; Lab and Canary are explicit operator choices.

A security release may be labeled **Important** and may trigger an immediate
check hint. It still respects Manual mode and the safe-install rules. Release
metadata can carry a short, signed plain-text advisory for pushed information.
Long-form release notes live at an immutable HTTPS URL and are rendered by the
operator app from a bounded Markdown subset with raw HTML and remote images
disabled. They are never interpreted as device commands.

The observer has no text display. Its constellation LEDs show a brief symmetric
sweep when downloading starts and when a release becomes staged, then return to
their normal job. A persistent update failure appears in the app, telemetry,
local CLI, and diagnostic journal; it does not occupy the panel indefinitely.

## System shape

```mermaid
flowchart LR
    R[Release workstation] -->|signed immutable files| O[Static HTTPS origin]
    R -->|TUF timestamp, last| O
    O -->|weekly check or Check now| D[ESP32 observer]
    C[Collector] -->|small update hint or operator command| D
    D -->|update status in telemetry| C
    C --> A[Operator app]
    L[Authenticated local CLI] --> D
```

Signed TUF repository state plus the Secure Boot trust anchors are authoritative
for what may run. The static origin is untrusted transport and storage. The
collector improves latency and gives operators a central control surface, but
it is not required for weekly discovery. A collector hint contains no download
URL and grants no new signing authority: the observer always fetches and
verifies the signed metadata itself.

## Update policy and scheduling

### Modes

| Mode | Scheduled action | Operator action |
| --- | --- | --- |
| Manual | No network check | Check, download, and install on request |
| Download automatically | Weekly check, then stage | Install on request |
| Install automatically | Weekly check, stage, then install at a safe point | Check or update immediately |

The selected mode and channel survive reboots. The setup network's **Firmware
updates** page offers automatic installation, manual operation and a 24-hour
postponement. A paired owner can also use the local update API. Firmware 1.0.0
retains an existing selection when upgrading from an earlier version.

### Signed automatic updates and the EU Cyber Resilience Act

An internet-connected observer in Install automatically mode can discover a
release over HTTPS, verify signed TUF metadata and the application signature,
and boot the verified image after the collector acknowledges the queued data.
The display alerts the operator when a newer eligible release is available.
Automatic installation waits at least an hour after discovery on Stable and
Canary, or five minutes on Lab. The owner can turn automatic updates off or
postpone installation for 24 hours at a time. The postponement survives a reboot.

These are implementation controls for Annex I, Part I, point 2(c) and Part II,
point 7. Product conformity also requires the applicable risk assessment,
field evidence of timely delivery, and the manufacturer's vulnerability-handling
and support processes. [Regulation (EU) 2024/2847](https://eur-lex.europa.eu/eli/reg/2024/2847/oj/eng)

The Radio Equipment Directive also matters for internet-connected radio equipment
placed on the EU market from 1 August 2025 through 10 December 2027. The EU lists
EN 18031-1:2024 for the network-protection requirement, with conditions on its
use. The product assessment can draw on signed release records, an observed OTA
installation and a hardware rollback test. [Implementing Decision (EU) 2025/138](https://eur-lex.europa.eu/eli/dec_impl/2025/138/oj/eng)
and [Delegated Regulation (EU) 2026/339](https://eur-lex.europa.eu/eli/reg_del/2026/339/oj/eng)

Automatic modes require a valid hardware manifest with a stable typed board UID and board
revision. A missing or corrupt manifest reports `ELIGIBILITY_HARDWARE_UNKNOWN`
and keeps the device on its running app. The authenticated local service path
remains available for diagnosis and signed recovery images.

### Weekly checks

Each device derives one stable second of the UTC week from a hash of its complete
35-byte typed board UID, channel, and schedule version. It adds a small random delay at runtime.
This spreads requests evenly without sending an explicit UID or cohort parameter
to the update origin. The origin still sees ordinary network metadata and can
observe artifact requests. If the slot was missed while offline, the device
checks 5–30 minutes after connectivity returns.

If the firmware service is unreachable or a transfer is interrupted, the first
scheduled retry is 60–120 seconds later. Continued outages use randomized
1 hour, 6 hour, and then 24 hour delays. Other retryable failures start at
1 hour. A manual check is immediate. The device keeps its weekly slot when a
completed check excludes it from a rollout, finds incompatible or unknown
hardware, or selects a release it already rolled back. Each public check picks either firmware hostname with equal
probability and verifies the full metadata chain there. A 404 for the next
numbered root ends root rotation normally. A missing required file, transport
failure or invalid metadata retries the refresh on the other hostname.
Timestamp and channel metadata are small enough to fetch in full,
which avoids stale-validator and missing-cache ambiguity.

When a channel changes, the collector may send an `UPDATE_CONTROL` CHECK with
the HINT flag over the device's existing outbound TLS connection. The hint
carries only the channel generation and release sequence. The device waits a
random 0–30 minutes and performs its normal TUF refresh. This gives fast
discovery without a polling storm or a new inbound service.

### Channels and rollout cohorts

An authenticated channel target contains a rollout salt and percentage. Each
device computes its cohort locally from the 32-byte salt, its complete 35-byte
typed board UID, and the eight-byte big-endian release sequence. Devices fetch
the same metadata URLs and evaluate the cohort locally. The firmware origin
authenticates the observer through its operational client certificate. Both
official hostnames and a configured enterprise mirror must request that
certificate. The hardware key stays in the receiver.

Lab, Canary, and Stable are channels. Percentage cohorts exist independently
within each channel. A new release begins at 100% of Lab while Canary and Stable
remain unchanged. Promotion then selects the same immutable release for an
explicit percentage of Canary and, after its soak gates pass, for explicit
1%, 10%, and 100% Stable cohorts. Promotion signs only new channel, snapshot,
and timestamp metadata; it never rebuilds the firmware. The rollout salt stays
fixed for a release within a channel so increasing the percentage only adds
devices to its cohort.

## Device state machine

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> Checking
    Checking --> Available: newer eligible release
    Checking --> Idle: current / ineligible
    Available --> Downloading: policy or operator
    Downloading --> Staged: hash and signatures valid
    Downloading --> Idle: cancelled or failed
    Staged --> WaitingSafe: install requested
    WaitingSafe --> Quiescing
    Quiescing --> RebootPending: spool durably acknowledged
    Quiescing --> WaitingSafe: timeout or link loss
    RebootPending --> TrialBoot
    TrialBoot --> Confirmed: local health checks pass
    TrialBoot --> RolledBack: reset, crash, or timeout
    Confirmed --> Idle
    RolledBack --> Idle
```

State, release sequence, channel generation, trusted TUF role versions,
expected image digest, byte progress, attempt count, last error, and the last
accepted collector command ID, action, arguments, and result are committed to a
dedicated encrypted update-metadata NVS partition at transition boundaries.
Progress writes are rate-limited to avoid flash wear. On boot, the updater
reconciles stored state with the running and configured OTA partitions before
accepting another command.

An update is idempotent. Repeating check, download, install, or a collector
command with the same command ID produces the stored result and does not consume
another OTA slot or reboot twice.

### Check

1. Establish trusted wall time from retained RTC state, GNSS, or SNTP, never by
   accepting time from update metadata.
2. Fetch sequential TUF root rotations, then `timestamp.json`, using
   `Accept-Encoding: identity` with strict response limits, TLS validation, and
   no redirects.
3. Run the TUF client workflow: signature thresholds, role versions, expiry,
   rollback checks, snapshot hashes, and consistent-snapshot names.
4. Fetch the versioned targets metadata roles and resolve the configured channel
   target file.
5. Fetch the immutable release-manifest target file and verify its TUF length
   and SHA-256.
6. Match chip, board family, hardware revision, partition layout, minimum
   updater version, release sequence, and rollout cohort. A `gnss-color` release
   (the universal image) fits every board; `gnss-color-neo`, `gnss-color-zed-x20`,
   `gnss-color-max` and `gnss-color-mosaic-p3` releases (single-board test images) fit
   only a device whose manifest names that board.
7. Record availability and its authenticated short advisory.

Semantic version strings are for people. Eligibility and ordering use unsigned
64-bit release and build numbers covered by the signatures. For this repository,
the firmware release sequence is `BUILD_NUMBER`; TUF role versions are separate
protocol counters.

### Download and stage

The updater checks the response length against the signed release manifest and
validates the application header. It erases the image range in the inactive OTA
slot before writing the first byte, then streams the application into that range.
The updater validates size bounds, the complete artifact SHA-256, the ESP image
metadata, project and board markers, and the Secure Boot signature. It then
records the staged release but does **not** call `esp_ota_set_boot_partition()`.
The current application continues running normally.

Collection remains the primary workload. The updater yields between flash
writes and, while a collector session is draining the spool, pauses network
reads whenever spool pressure crosses a tested high-water mark. It waits up to
30 seconds for the pressure to fall and abandons the attempt if it does not.
Without a collector session the spool cannot drain however long the transfer
waits, so the transfer continues: a release that lost its collector session is
replaced by this very download. Download policy must never turn receiver loss
into an update side effect.

A resumed download starts again from byte zero. With a 4 MiB limit this is simpler
and safer than persisting partial-block state, and it avoids trusting range
responses or a torn hash checkpoint.

One attempt is bounded by a no-progress deadline and by a cap on the whole
transfer, and time spent paused for spool pressure counts against neither:

- 30 seconds without a byte declares the link dead. A socket timeout that
  delivers nothing is waited out until then rather than failing the attempt.
- 30 minutes for the complete transfer, however slowly it keeps progressing. A
  4 MiB artifact therefore needs roughly 2.4 KB/s (19 kbit/s) sustained; a
  slower link never completes an attempt.

The image download starts on the hostname that supplied the verified metadata.
A field receiver can have collector and firmware TLS sessions active together.
The ESP32-S3 uses software AES for these sessions. The image transfer buffer
and TLS allocations, including certificate parsing during each handshake,
prefer PSRAM to keep internal DMA memory available for Wi-Fi.
A failed transfer retries from byte zero on the other public hostname.
A configured enterprise mirror retries on its own hostname. If both public
names or the enterprise mirror are unavailable, the device saves its next
attempt time. The running application keeps collecting while it waits. A reboot
during a download discards partial progress and schedules a fresh check after
reconnection.

Before installation, the device fetches the current channel again. A withdrawn,
superseded, expired, or newly ineligible staged release is forgotten without
booting it. A network outage does not invalidate an already verified release,
but automatic installation waits until freshness can be re-established. An
explicit local install may use the previously trusted release-manifest target
file when the last accepted channel state has not declared the release
withdrawn. That fallback also requires the staged image's channel generation
to equal the last accepted generation; an incomplete refresh of a newer channel
requires another successful check before installation, including after reboot.

### Find a safe reboot point

The present spool is memory-backed, so an ordinary reboot can discard unacked
observations. Automatic installation therefore uses this sequence:

1. With a healthy collector connection, capture the latest queued sequence and
   wait for its durable ACK while new observations continue to enter the spool.
2. Pause the receiver producer at a complete frame boundary.
3. Capture the final sequence watermark and let the pusher drain through it.
4. Require a durable ACK at or beyond that watermark.
5. Stop update-facing services, write `reboot_pending`, select the staged OTA
   partition, and restart.

If the connection drops or the acknowledgment deadline expires, resume the
receiver and return to `waiting_safe`. The device remains useful and retries in
its next allowed install window. A remotely configured maintenance window may
narrow when this happens; the default is any safe time.

The local CLI offers `--discard-backlog` for an attended emergency install. It
prints the number of records that will be lost and requires an explicit flag.
The automatic and one-click normal paths never use it.

The collector advertises `"durable_ack":true` in its GNF1 `WELCOME` only when
ACKs are backed by the historian's durable-resolution watermark. A missing or
false capability, including an old or live-only collector, prevents unattended
installation with `SAFETY_DURABILITY_UNAVAILABLE`. Collection and staging
continue normally. Only the attended local `--discard-backlog` path may override
that requirement. An automatic install held by a safety gate retries 5 minutes
after the first attempt and then on the 1 hour, 6 hour and 24 hour ladder for
the same staged release; while no check is due and the staged release is still
the channel's verified choice, a retry on the same boot may reuse the verdict
from that installation attempt until the earliest signed role expiry. It checks
the channel, generation and artifact again and
re-verifies the partition signature locally instead of refreshing the
repository again. An operator-requested install always refreshes first.

### Trial boot and rollback

ESP-IDF application rollback marks the new slot pending verification. The trial
application performs bounded local checks:

- running partition and signed release identity agree;
- NVS settings and update-state migrations are readable;
- the spool can allocate its configured tier;
- the receiver and pusher tasks reach their local ready points;
- the update component can append a diagnostic record.

The checks do not require a GNSS fix, hardware-manifest EEPROM, Internet access,
or collector availability. Those dependencies may be absent for legitimate
reasons. Once local health passes, the app marks itself valid quickly and
reports network and peripheral health separately.

Any configuration migration executed before confirmation must be backward
readable or copy-on-write. A reset, crash, watchdog, or failed health check
before confirmation lets the bootloader return to the previous OTA slot. The
next status report records both the failed and restored versions.

## Field catalog and hardware trust

Both firmware hostnames serve `/firmware/v1/` with one TUF root, one set of
channel decisions and one signed application image. A receiver uses the same
path at an enterprise mirror. The application reads the chip's security state
locally. On an unlocked ESP32, ESP-IDF verifies an update with the signing key
from the running signed app. On a locked ESP32 it uses a non-revoked eFuse
digest, and the bootloader verifies the image on every boot. The common app
also verifies the artifact hash and image key ID in the signed manifest.

An incomplete hardware security state prevents automatic updates. Trusted
commissioning installs the bootloader and initializes encrypted storage in an
attended operation. Only manufacturing changes the lock state. The collector
verifies commissioning evidence for the dashboard's hardware trust display.

## TUF publication format

The metadata layer follows the pinned [TUF 1.0.36
specification](https://github.com/theupdateframework/specification/blob/v1.0.36/tuf-spec.md),
including threshold root trust, delegated targets, version and expiry checks,
and consistent snapshots. This uses a reviewed update-security model for key
rotation and rollback, freeze, mix-and-match, and partial-publication attacks.
Secure Boot remains an independent, chip-enforced signature check on the
selected application.

Both hosts expose the following static catalog.

```text
/firmware/v1/metadata/1.root.json
/firmware/v1/metadata/2.root.json
/firmware/v1/metadata/timestamp.json
/firmware/v1/metadata/42.snapshot.json
/firmware/v1/metadata/17.targets.json
/firmware/v1/metadata/9.releases.json
/firmware/v1/metadata/23.stable.json
/firmware/v1/targets/channels/<sha256>.stable.json
/firmware/v1/targets/releases/<sha256>.31.json
/firmware/v1/targets/artifacts/<sha256>.navfeeder-esp.bin
/firmware/v1/targets/artifacts/<sha256>.provenance.json
/firmware/v1/targets/artifacts/<sha256>.licenses.json
/firmware/v1/targets/notes/<sha256>.31.md
```

The names illustrate TUF consistent snapshots; the publisher derives their
exact names according to the pinned specification and metadata format. Root,
versioned metadata, channel targets, release manifests, images, provenance,
licenses, and notes are immutable. Only unversioned `timestamp.json` changes in
place, and the publisher replaces it last.

### Fixed device profile

This subsection is the normative fixed profile for the embedded client. It
deliberately narrows TUF 1.0.36 to:

- TUF 1.0 JSON metadata, with signatures calculated over the canonical JSON
  encoding of the signed portion;
- `ecdsa-sha2-nistp256` metadata signatures and SHA-256 file hashes;
- consistent snapshots enabled;
- fixed `releases`, `stable`, `canary`, and `lab` target delegations;
- root metadata at most 8 KiB, timestamp 4 KiB, snapshot 8 KiB, and each
  top-level or delegated targets role 12 KiB;
- channel target files at most 4 KiB and release-manifest target files at most
  8 KiB;
- at most 32 target entries per role, one delegation level beneath top-level
  targets, and three delegated roles visited or loaded during one refresh;
- at most 32 sequential root rotations per check, with trusted progress
  persisted so a later check can continue;
- target paths at most 192 bytes, any metadata string at most 512 bytes, and an
  application artifact no larger than the 4 MiB inactive OTA slot;
- integer-only release fields, duplicate-key rejection, valid UTF-8, and no
  dynamic mirror or arbitrary delegated-role discovery;
- a fixed update start time and a persisted last-trusted time that never moves
  backward for expiry decisions. The board's GNSS- or RTC-qualified UTC is
  preferred over SNTP for that clock; an SNTP-only clock may move the
  last-trusted time forward by at most 400 days in one check, and a larger jump
  is reported as `NETWORK_TIME_UNAVAILABLE` and retried rather than persisted.
  A release manifest's `published` stamp is the publisher's wall clock at
  signing and informational: it may run up to five minutes ahead of the device
  clock (a check within seconds of a publish, or a lagging SNTP clock); one
  further ahead is `META_MALFORMED`.

Unsupported algorithms, roles, extensions, or limits fail closed. The device
implementation must pass repository fixtures produced by the official
[python-tuf 7.0.1 reference
implementation](https://github.com/theupdateframework/python-tuf/tree/v7.0.1)
and independent malformed-input tests. The fixture environment locks python-tuf
and every transitive dependency, including securesystemslib, by exact version
and hash. Build-time assertions and NVS capacity tests prove that the bounded
trusted metadata set and transactional state fit the proposed 128 KiB
partition. TUF compatibility is an acceptance claim backed by those vectors
and conformance checks.

### Roles and targets

Initial trusted root metadata is embedded in the signed factory and OTA
applications. The root role uses a 2-of-3 offline threshold and authorizes the
top-level targets, snapshot, and timestamp roles. Clients fetch numbered root
versions sequentially and require the old and new root thresholds during
rotation.

Top-level targets uses a separate 2-of-3 offline threshold and changes only
when a delegation or its key changes. The delegated `releases` role uses a
2-of-3 offline/HSM threshold. The Stable, Canary, and Lab roles each use a
separate 1-of-1 narrow online/HSM promotion key. Snapshot and timestamp each use
a separate 1-of-1 online key.

Top-level targets delegates these disjoint paths:

- `releases/*`, `artifacts/*`, and `notes/*` to the offline `releases` role;
- `channels/stable.json` to the Stable promotion role;
- equivalent channel paths to the Lab and Canary promotion roles.

The offline release role authenticates each immutable release manifest and its
artifact, provenance, license, and notes targets. A channel promotion key can
select, stage, pause, or withdraw an already authorized release. It cannot add
a new release artifact. Snapshot prevents role mix-and-match; the short-lived
online timestamp identifies the current snapshot and limits freeze attacks.

Metadata lifetimes balance a weekly client schedule with useful freeze
detection:

| Role | Refresh | Expiry |
| --- | --- | --- |
| Timestamp | Every publishing command, and `make release-refresh-online` at least every 14 days; nothing schedules it | 14 days |
| Snapshot and channel roles | On change, and by `make release-refresh-online` | 45 days |
| Release targets | Each release, or `make release-renew-offline ROLES=releases` | 1 year |
| Top-level targets | `make release-renew-offline` (otherwise signed once, at initialisation) | 1 year |
| Root | `make release-rotate-root`, renewing the same keys or handing over to new ones | 2 years |

The release tool prints every role's remaining lifetime with each command and
warns 90 days before an offline role expires; `make release-dry-run` is the
cheapest way to ask. A collector that serves the catalog exports
`navlistener_update_metadata_expiry_timestamp_seconds{track,role}` and logs
offline roles 90 days ahead and online roles a week ahead. The online refresh
renews timestamp, snapshot and unchanged channel metadata; it cannot extend
root or release authority, which is what the two offline ceremonies in
[UPDATE-OPERATIONS](UPDATE-OPERATIONS.md#renewing-the-offline-roles) are for.
An expired offline role stops updates until its renewal is published.

Each channel target file contains:

- schema and monotonically increasing channel generation;
- release-manifest target path, release sequence, and priority;
- rollout salt and percentage within that channel;
- withdrawn release sequences;
- a bounded advisory classification and plain-text summary.

Each immutable release-manifest target file contains:

- release sequence, `VERSION`, `BUILD_NUMBER`, source revision, and publish time;
- the catalog marker (`field` for a field release);
- target chip, board family, hardware revision range, partition-layout ID, and
  minimum updater version;
- application target path, byte length, final signed-image SHA-256, and Secure
  Boot key identity;
- ESP security version, provenance target and digest, and immutable notes target;
- required collector protocol capability, if a release truly needs one.

The device persists the highest trusted version for every TUF role, the channel
generation, installed release sequence, and last trusted time. A check requires
each verified metadata role to be committed before fetching its descendants;
a later missing file or failed verification must not erase a rollback floor,
including across reboot. Only the root can restart a floor: a new root that
replaces the timestamp keys restarts the timestamp floor, and one that replaces
the snapshot keys restarts the snapshot floor, the floor of every targets-family
role and each channel generation, since the snapshot is what binds those
versions. That is the recovery from online keys that published a role or a
channel at a number nothing can exceed; renewing a root under the same keys
restarts nothing. A signed withdrawal takes effect even when the
withdrawn release's manifest cannot be downloaded. A check also requires
trusted time; the current firmware already needs it for HTTPS certificate
validation. A verified, staged image may survive metadata expiry, but automatic
installation refreshes the current channel metadata first. An attended local
install can use the previously trusted staged release-manifest target file and
reports that freshness could not be re-established.

### Key roles

| Key | Purpose | Storage and authority |
| --- | --- | --- |
| Secure Boot RSA-3072 key set | Authenticate the field application and the locked bootloader | Offline signers or HSMs. A locked board verifies against its fused digests. On an Open board, the running signed application supplies the accepted OTA key digests. |
| TUF root threshold | Authorize and rotate TUF roles and keys | 2-of-3 offline keys; initial trusted root metadata embedded in authenticated firmware |
| TUF release targets | Authorize immutable release files | 2-of-3 offline/HSM keys; cannot change a channel or manufacture a Secure Boot signature |
| TUF channel targets | Promote, pause, or withdraw authorized releases | Separate 1-of-1 narrow online/HSM key for each channel |
| TUF snapshot/timestamp | Bind a consistent repository view and freshness | Separate 1-of-1 online publisher keys with short expiry and limited roles |
| Device update HMAC key | Authorize local service requests | Per-device NVS secret, encrypted on a locked board. Attended direct recovery can select an older compatible image. The common field application still requires an image signed by a key the board accepts. |
| Device identity key | Authenticate the observer to its collector and the firmware hosts | Non-extractable ATECC608C key on the enrolled receiver. |

The TLS certificate protects transport and privacy. Firmware authorization
requires an authorized TUF release-manifest target file and a Secure Boot
signature. Compromise of the origin or collector cannot produce a valid new
application without both. Compromise of a promotion or timestamp key can
disrupt availability, so the app reports expired or invalid metadata distinctly
and the offline root can replace the snapshot and timestamp keys, which also
restarts the version floors those keys could have run forward. A channel key is
named by the targets role and stays delegated after that; without the snapshot
key it can no longer place anything in a snapshot. Replacing a delegated key
itself is not yet a release command.

The locked commissioning profile provisions exactly three independently generated
RSA-3072 Secure Boot keys and digest slots: active, rotation, and recovery. The
baseline bootloader and immutable factory application carry signatures from all
three before Secure Boot is enabled; routine OTA applications carry only the
active signature. Provisioning verifies each digest eFuse in sequence and
write-protects it. No slot is left unused for first boot to revoke implicitly.

A locked board can rotate to another provisioned signing key. For an Open
board, the incoming image must carry a signature accepted by the running
application. Check this signing-key transition on both hardware profiles before
rotating the field signer. A locked board may revoke a retired or compromised
digest only after the new application is rollback-safe, confirmed, and recovery
images have been proved bootable through a remaining key. Automatic
aggressive key revocation stays disabled. Private signing material is never
stored in this repository, a firmware build directory, a CI variable, or
release logs.

## Production ESP32 security

Locked observers use all three controls.

1. **Secure Boot v2** with RSA-PSS/RSA-3072 verifies the bootloader and every app
   at boot and during OTA.
2. **Flash encryption in Release mode** protects the confidentiality of
   encrypted regions with a unique per-device key. Secure Boot authenticates
   executable images.
3. **NVS encryption** protects Wi-Fi, collector, update-control, and other NVS
   credentials with its separate XTS scheme and protected `nvs_keys` partition.

The factory bootloader establishes these protections during commissioning. The
common field application detects them on the running ESP32. Firmware 40 uses
ESP-IDF 6.1.1 and updates only the application. Keep the commissioned ESP-IDF
6.0.3 bootloader for OTA and rollback tests. The locked factory profile enables
the following options.

```text
CONFIG_SECURE_BOOT=y
CONFIG_SECURE_BOOT_V2_ENABLED=y
CONFIG_SECURE_BOOT_BUILD_SIGNED_BINARIES=n
CONFIG_SECURE_BOOT_ENABLE_AGGRESSIVE_KEY_REVOKE=n
CONFIG_SECURE_FLASH_ENC_ENABLED=y
CONFIG_SECURE_FLASH_ENCRYPTION_MODE_RELEASE=y
CONFIG_SECURE_ENABLE_SECURE_ROM_DL_MODE=y
CONFIG_NVS_ENCRYPTION=y
CONFIG_NVS_SEC_KEY_PROTECT_USING_FLASH_ENC=y
CONFIG_BOOTLOADER_APP_ROLLBACK_ENABLE=y
CONFIG_BOOTLOADER_APP_ANTI_ROLLBACK=n
CONFIG_APP_REPRODUCIBLE_BUILD=y
```

Disabling build-time signing is intentional: it produces the secure-padded
input for the remote/HSM signer without placing its private key on the build
machine. The generated configuration is pinned and reviewed against the chosen
ESP-IDF release because some derived option names vary by target and SDK
version.

Layout 3 puts the partition table at `0x10000`, leaving room for the secure
bootloader. Configuration NVS, PHY data, OTA selection and encrypted NVS keys
move to `0x11000`, `0x17000`, `0x18000` and `0x1a000` respectively. Factory,
OTA 0 and OTA 1 each occupy 4 MiB, at `0x20000`, `0x420000` and `0x820000`.
The 128 KiB `update_meta` NVS partition starts at `0xc20000`. The 3.25 MiB
`spool` partition at `0xc40000` serves as [mosaic-G5 P3 firmware staging
space](RECEIVER-FIRMWARE-UPDATE.md) on that receiver. No filesystem is
mounted. The journal remains at `0xf80000`. Earlier layouts require attended USB migration and
reprovisioning. Image-marker schema 2 prevents older OTA handlers accepting
these images under the old partition assumptions.

On locked hardware the factory app checks first-use conditions before it
creates the NVS keys. Both factory and field apps explicitly call
`nvs_flash_secure_init_partition()` for `nvs` and `update_meta`. A read
failure must never trigger rekeying or plaintext fallback. Provisioning and boot tests
fail if either encrypted initialization or the expected partition-layout ID is
absent. The partition holds bounded trusted TUF metadata and the update
transaction without crowding device-configuration NVS.

Secure Boot and flash encryption can enlarge the bootloader, so the production
build must also prove that it fits before the partition-table offset. If that
check fails, move the table and small data partitions within the pre-factory
space, then assign a new partition-layout ID and install it only through the
service baseline. The device generates its unique flash and NVS keys on-chip
during controlled production provisioning.

Keep development builds on unfused boards. The
[manufacturing procedure](LOCKED-OBSERVERS.md) separates offline signature
checks, the approved per-board installation, eFuse inspection, two cold
boots, and physical OTA acceptance. `make release` never changes eFuses.

Keep Secure ROM Download mode available in its restricted form because the
board intentionally exposes service USB and UART paths. Production validation
must prove what operations remain possible before locking a manufacturing
profile. JTAG and unrestricted download paths are disabled by the production
security configuration.

Do not enable eFuse hardware anti-rollback while the immutable factory recovery
partition exists. ESP-IDF's application anti-rollback does not support factory
or test partitions, so this is an architectural incompatibility rather than a
factory-refresh ordering problem. ESP-IDF trial-boot rollback remains enabled,
and signed monotonic release sequences initially block ordinary downgrade.
Enabling hardware anti-rollback later requires an attended migration to an
OTA-only recovery design, or an equivalently reviewed custom recovery
architecture, plus power-loss and rollback testing of that migration.

Existing provisioned devices cannot gain this complete security state through
an app-only OTA: the bootloader, partition table, encrypted NVS key partition,
and eFuses are part of the baseline. They require one attended USB/service
conversion, backup of permitted identity history, reprovisioning, and the same
recovery tests as a new production unit.

Official ESP-IDF references:

- [Secure Boot v2](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/security/secure-boot-v2.html)
- [Flash encryption](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/security/flash-encryption.html)
- [NVS encryption](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/api-reference/storage/nvs_encryption.html)
- [OTA rollback](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/api-reference/system/ota.html)

## Recovery model

The normal update changes only an application slot. It never replaces the
bootloader or partition table. The signed, encrypted factory application stays
untouched and can provide provisioning plus a local signed-image upload.

Recovery levels are:

1. A failed download leaves the running app unchanged.
2. A failed trial boot returns to the previous OTA app automatically.
3. An attended local action clears OTA selection and boots the factory app.
4. Cover-off BOOT and RESET access the restricted Secure ROM Download mode for
   a documented depot procedure.
5. A module with destroyed bootloader/app ciphertext and a non-escrowed on-chip
   flash key is replaced.

Erasing ordinary NVS intentionally returns the factory app to provisioning; it
does not weaken signature verification. An optional depot manufacturing profile
may generate and securely escrow each device's unique flash key if full-flash
repair is worth the added key-custody burden. The default field design relies on
the untouched factory partition and module replacement for catastrophic damage.

## One-command release workflow

The repository root owns the release interface:

```text
make release                         # build and select the release for 100% of Lab
make release-dry-run                 # validate without reserving or publishing
make release-resume RELEASE=31       # continue an interrupted transaction
make release-promote RELEASE=31 CHANNEL=canary PERCENT=1
make release-promote RELEASE=31 CHANNEL=stable PERCENT=1
make release-withdraw RELEASE=31 CHANNEL=canary
make release-check RELEASE=31        # verify the public files and signatures
make release-refresh-online          # renew short-lived TUF metadata
make release-renew-offline ROLES=targets,releases   # re-sign offline roles under a new expiry
make release-rotate-root             # publish the next root; NEW_SIGNERS=... hands the keys over
```

`make release` is one transaction with a durable local state directory:

1. Acquire a release lock. Require the expected branch, a clean tracked tree,
   configured push remotes, pinned toolchain, and available signer adapters.
2. Increment and commit `BUILD_NUMBER`. A reserved number is never reused, even
   if a later step fails. `VERSION` changes only through an explicit version
   command.
3. Run the repository checks and two isolated, reproducible ESP32-S3 production
   builds from the exact clean commit. Require both ELFs and both secure-padded
   app inputs to match byte-for-byte before signing.
4. Generate provenance and license documents, including source revision,
   ESP-IDF revision, dependency lock, ELF SHA-256, and unsigned-image SHA-256.
5. Send the padded app to the configured offline/HSM Secure Boot signer. Receive
   the signed app, verify it with the expected public key, and calculate the
   final artifact digest and length.
6. Construct the immutable release manifest, add the manifest and artifacts to
   the delegated TUF release role, and sign that role offline. Validate schemas,
   targets, hashes, sizes, sequence, updater floor, and key IDs locally.
7. Construct a 100% Lab channel target and sign its delegated targets metadata;
   Canary and Stable remain unchanged. Generate candidate snapshot and
   timestamp metadata.
8. Create the annotated release tag and push the source commit and tag to every
   configured software remote.
9. Upload the new artifacts, provenance, licenses, notes, release manifest, and
   versioned TUF metadata under their immutable names. A file that an earlier
   publication uploaded and fetched is not sent again. The origin refuses
   different bytes under an existing name.
10. Fetch each uploaded file's public URL over HTTPS through both hostnames.
    Require no redirect, exact content length, identity encoding, expected
    media type, matching hashes, and valid signatures.
11. Atomically replace unversioned TUF `timestamp.json` **last**, then run a
    clean client refresh from the public path and verify the entire chain for
    every release the releases role lists.
12. Print the release sequence, initial Lab percentage, public digest, status
    command, explicit Canary promotion command, and withdrawal command.

The other publishing commands follow steps 9 to 11 for the files they add.
`release-renew-offline` and `release-rotate-root` sign an offline role, so the
clean client verifies every listed release, as it does after a release.
`release-promote`, `release-withdraw`, and `release-refresh-online` sign online
roles only, so it verifies the releases the channels select.
`make release-check RELEASE=N` verifies any one listed release on request.

Timestamp replacement is the publication commit point. If any earlier step
fails, the candidate never becomes discoverable, trusted, or eligible through
TUF. Rerunning `release-resume` reads the signed transaction record, checks
completed outputs byte-for-byte, and continues. It never rebuilds a different
artifact under an existing release sequence.

If the clean public refresh after the commit point fails, the publisher must not
restore older timestamp metadata or reuse its version. It alerts operators and
publishes higher-version repair or withdrawal metadata. `release-resume`
continues from the committed state and verifies that repair. A transaction
resumed after its commit point uploads and fetches every repository file, not
only the new ones, and verifies every listed release. That restores a file the
origin has lost and stops on one whose bytes differ.

The signer and publisher are adapters configured outside the repository. A
fully offline signer can use explicit export/import directories while retaining
the same resumable command. Logs contain public keys, key IDs, digests, and
signer receipts, never private material or device credentials.

## Static origin requirements

The firmware hosts serve one static tree at `/firmware/v1/` outside the website deployment directory. The HTTPS service provides the following.

- direct HTTPS URLs with no redirect on any device-facing path;
- `application/json` for metadata, `application/octet-stream` for images, and
  `text/markdown; charset=utf-8` for release notes;
- a correct `Content-Length` and no content transformation or compression;
- `Cache-Control: no-store` for unversioned `timestamp.json`;
- `Cache-Control: public, max-age=31536000, immutable` for release content;
- disabled directory listings and content negotiation;
- atomic same-filesystem rename when replacing `timestamp.json`;
- access logs and rate limits that do not require a device identifier.

Publisher credentials may create immutable files and atomically replace
`timestamp.json`, but cannot rewrite or delete an existing immutable object.
Site deployment must not prune the firmware tree. Release preflight checks
these properties from the public endpoint before promotion.

## Collector protocol and APIs

Add `UPDATE_CONTROL` as collector-to-device GNF1 frame type `0x09`; `0x08`
remains reserved for `JOURNAL`. Its 36-byte payload fits the existing 64-byte
inbound buffer, and old firmware ignores the unknown frame type. All multibyte
integers are big-endian:

| Offset | Bytes | Field |
| ---: | ---: | --- |
| 0 | 1 | Version, exactly `1` |
| 1 | 1 | Action: `1` CHECK, `2` STAGE, `3` APPLY, `4` CANCEL, `5` stage P3 1.1.0, `6` install P3 1.1.0 |
| 2 | 2 | Flags; bit 0 is HINT and all other bits are zero |
| 4 | 8 | Nonzero `command_id` |
| 12 | 8 | `channel_generation` |
| 20 | 8 | `release_sequence` |
| 28 | 8 | Nonzero expiry as Unix UTC seconds |

HINT is valid only with CHECK and is ignored in Manual mode. For CHECK, zero
generation or release means no corresponding hint. STAGE and APPLY require both
values nonzero and still pass device signature, eligibility, withdrawal,
freshness, and safe-reboot checks. CANCEL accepts release zero for the current
transaction or a nonzero sequence for only that release. An explicit operator
CHECK works in every mode.

Actions 5 and 6 require a separate receiver firmware grant and a nonzero release
and generation matching the running observer and its current signed channel.
The device rejects hints for either action. Neither can be scheduled or replayed
after a reset. See [P3 maintenance](RECEIVER-FIRMWARE-UPDATE.md).

Command IDs increase monotonically per enrolled device and never wrap. An
expired command, unknown version or action, invalid flag combination, or zero
required field is rejected without changing update state. The device persists a
new command and its arguments before applying it. An ID below the persisted ID
is stale; the same ID with different arguments is a protocol error; the same ID
with identical arguments republishes the stored result; and a higher ID is
applied exactly once. This rule survives reboot and collector retries. Without
trusted wall time, the device cannot accept the expiry and rejects the command.

A remote APPLY waits for the persisted notice or postponement in every mode.
The accepted command ID acknowledges durable receipt. A waiting device reports
`waiting-safe` and retries a closed durability gate. If the due time is at or
past expiry, `SAFETY_COMMAND_DEADLINE` reports refusal. An elapsed command
reports `SAFETY_COMMAND_EXPIRED`. Only subsequent boot confirmation establishes
installation. A remote request cannot use the attended offline or discard paths.

The collector adds optional Boolean `durable_ack` to the GNF1 `WELCOME` JSON.
Only literal `true` asserts historian-backed durable ACKs. Missing, false, or a
live-only configuration has the compatibility behavior described under safe
installation: automatic APPLY waits and reports
`SAFETY_DURABILITY_UNAVAILABLE`.

The collector stores the authenticated actor, command ID, creation and expiry
times, requested release, and observed result. The app distinguishes Requested,
Accepted, Downloaded, Rebooting, Confirmed, and Rolled back; it never reports a
desired state as completed before device telemetry confirms it. Expired commands
are not delivered to a device that reconnects much later.

Update status travels in GNF1 `ObserverDetails` as skippable tag 9 with exactly
140 value bytes. It is appended to a report containing a pre-existing known tag,
so older collectors can skip it. Implementation raises `OBSERVER_REPORT_MAX`
from 256 to 384 bytes; the largest timing-plus-update report is 366 bytes and
remains below the existing 1024-byte wire limit. All multibyte values are
big-endian:

| Offset | Bytes | Field |
| ---: | ---: | --- |
| 0 | 1 | Version, exactly `1` |
| 1 | 1 | Policy: `1` manual, `2` download, `3` install |
| 2 | 1 | Channel: `1` stable, `2` canary, `3` lab |
| 3 | 1 | State: `0` idle, `1` checking, `2` available, `3` downloading, `4` staged, `5` waiting-safe, `6` quiescing, `7` reboot-pending, `8` trial-boot, `9` confirmed, `10` rolled-back, `11` failed |
| 4 | 1 | Security flags |
| 5 | 1 | Reported trust profile: 1 trusted, 2 open, 3 test; 0 predates the field |
| 6 | 2 | Partition-layout ID |
| 8 | 8 | Running release sequence |
| 16 | 8 | Available release sequence |
| 24 | 8 | Staged release sequence |
| 32 | 8 | Failed release sequence |
| 40 | 4 | Bytes received |
| 44 | 4 | Total artifact bytes |
| 48 | 8 | Last successful check, Unix UTC seconds |
| 56 | 8 | Next retry, Unix UTC seconds |
| 64 | 8 | Last accepted collector command ID |
| 72 | 2 | Stable error domain |
| 74 | 2 | Stable error reason |
| 76 | 32 | Secure Boot key ID, SHA-256 bytes |
| 108 | 32 | TUF release-key ID, SHA-256 bytes |

Zero means absent for optional numeric values and key IDs. Security flags are
bit 0 Secure Boot active, bit 1 flash encryption in Release mode, bit 2 default
NVS encrypted, bit 3 `update_meta` securely initialized, and bit 4 recognized
partition layout; bits 5–7 are zero. Unknown enum values, nonzero reserved bits,
and invalid lengths reject the tag, while the enclosing telemetry parser retains
its normal unknown-tag behavior: the collector keeps the rest of the report
(timing, firmware, environment and the other tags), records no update state from
it, counts the rejection in `navlistener_push_update_status_rejected_total`
(per observer) and logs it once per session. A rising counter therefore means
the collector is older than the firmware, not that telemetry was lost.

Collector storage retains transitions rather than every repeated status sample.
It exposes current state to the operator API and metrics for check failures,
download failures, staged age, install delay, trial rollback, version adoption,
the reported hardware profile, and security-profile drift. Drift is reported
when a receiver claims Trusted with incomplete hardware protections, or a
locked chip reports Open or Test.

The local service evolves without removing current pairing, and every mutation
remains authenticated. JSON uses UTF-8, rejects duplicate or unknown members,
and represents unsigned 64-bit values as decimal strings:

| Request | Exact request body |
| --- | --- |
| `GET /ota/v1/status` | Empty |
| `POST /ota/v1/check` | `{}` |
| `POST /ota/v1/download` | `{"release_sequence":"<u64>"}` |
| `POST /ota/v1/install` | `{"release_sequence":"<u64>","discard_backlog":false}` |
| `POST /ota/v1/cancel` | `{"release_sequence":"<u64>"}`; `"0"` means current transaction |
| `PUT /ota/v1/policy` | `{"mode":"manual|download|install","channel":"stable|canary|lab"}` |
| `PUT /ota/v1/mirror` | `{"host":"updates.example.com"}` or `{"host":""}` to restore the public pair |
| `POST /ota/v1/postpone` | `{}` postpones automatic installation for 24 hours |

`GET /ota/v1/status` returns status plus a fresh 64-character lowercase-hex
single-use nonce, as the current service does. POST and PUT reuse the existing
pairing secret but bind the new request surface explicitly. Their authorization
is lowercase-hex HMAC-SHA-256 over
`"navfeeder-ota-api-v1\n" || nonce || "\n" || method || "\n" || path || "\n" || body`,
using the exact uppercase ASCII method, path without a query, and UTF-8 body
bytes. Mutation requests require `application/json`. `discard_backlog:true` is
accepted only for an attended local install and returns the explicit record-loss
count before reboot selection.

The local tool maps these to `ota.py status`, `check`, `download`, `install`,
`update`, `cancel`, and `set-policy`. Normal use no longer asks the operator for
a firmware URL, local binary, or SHA-256. A separate service-only command retains
that capability for recovery while still requiring valid firmware signatures.

## Stable errors

Errors are machine-readable and keep their last human explanation:

The wire and NVS record store a 16-bit domain plus 16-bit reason. Domain IDs are
`1` Network, `2` Metadata, `3` Eligibility, `4` Artifact, `5` Storage, `6`
Safety, and `7` Trial; zero means no error. Domain-local reason IDs and names
live in one checked-in registry, are generated into firmware and collector
code, and are never reused. CLI and app strings use stable names such as
`META_EXPIRED`, `ARTIFACT_BAD_SIGNATURE`, `SAFETY_ACK_TIMEOUT`, and
`SAFETY_DURABILITY_UNAVAILABLE`; prose may improve without changing IDs.

| Domain | Examples | Automatic result |
| --- | --- | --- |
| Network | DNS, TLS, timeout, offline | Keep current state and retry with backoff |
| Metadata | bad signature, replay, malformed, expired | Reject, journal, and retry only after new metadata |
| Eligibility | wrong board, old updater, rollout excluded | Do not download; report exact reason |
| Artifact | size, hash, image marker, Secure Boot signature | Forget the staged release, retain the current app and download again on the retry ladder |
| Storage | OTA write or flash readback mismatch, NVS state, insufficient partition, memory exhausted during a check | Retry with backoff. Only an update record or boot data that cannot be written stops automatic attempts and returns the device to Manual |
| Safety | spool not drained, collector unavailable | Resume collection and wait |
| Trial | crash, watchdog, health failure | Bootloader rollback and report restored version |

An error never collapses to only “update failed.” The CLI and app show the stage,
stable code, occurrence time, retry time, and one useful next action.

Nothing the origin sends can change a device's update mode. Metadata is bounded
before any signature is checked (12 KiB, 16 levels, 128 members to an object,
512-byte strings), and a document outside those bounds is malformed metadata,
never a storage fault. A failed download reports the network unless bytes that
arrived were wrong. The next check is never more than eight days away: a slot
further out was written under a different clock and is replaced, so one check
that failed while the clock read years ahead cannot hold checks until then.

## Withdrawal and downgrade

Withdrawal adds a release sequence to the authenticated channel target and
publishes a new TUF snapshot. Devices cancel its download or staged install. A
device already running it reports the withdrawn state and waits for a higher signed
release; unattended downgrade is not attempted.

Emergency rollback is a new forward-numbered release built from the last known
good source. This keeps migrations, replay protection, and future hardware
anti-rollback coherent. An attended factory recovery remains available when the
running app cannot participate.

## Acceptance gates

The system is ready for default automatic installation only after these pass:

- official and adversarial TUF workflow tests for thresholds, strict parsing,
  expiry, replay, mix-and-match, partial publication, and key rotation;
- injected disconnects, truncation, corrupt blocks, incorrect lengths, bad
  hashes, wrong images, and power cuts throughout download and NVS transitions;
- on-target interruption at every state boundary, including repeated commands;
- shared C and Go binary fixtures for the 36-byte control payload and 140-byte
  status tag, including wrong lengths, endianness, reserved bits, expiry,
  stale IDs, duplicate IDs, and reboot idempotency;
- crash, watchdog, and power-cut trials before and after app confirmation,
  proving bootloader rollback and status reconciliation;
- a collector outage during install, proving the receiver resumes and no
  automatic path discards unacknowledged records;
- an old or live-only collector omitting `durable_ack`, proving staging works but
  automatic installation fails closed with the stable durability error;
- maximum-rate receiver input while HTTPS download writes encrypted OTA flash,
  including PSRAM spooling, cache stalls, spool high-water throttling, and timing
  interrupts, proving no observation or timing loss;
- compatibility with an old collector, old device firmware, and the factory app,
  including unknown control-frame and telemetry-tag behavior;
- simulated fleet scheduling and rollout distributions without sending an
  explicit device or cohort identifier in update URLs or parameters;
- public-origin tests for headers, cache policy, redirects, byte identity,
  atomic publication, partial uploads, and stale intermediaries;
- production-board checks for eFuse state, Secure Boot rejection, encrypted
  flash readout, encrypted NVS credentials, signed OTA, restricted service-mode
  recovery, an untouched factory image, and three-key rotation/revocation with
  a remaining bootable recovery signature;
- a 1% Canary soak followed by explicit Canary expansion and Stable 1%, 10%, and
  100% promotion gates on rollback rate, check success, download success, and
  time-to-confirm.

Bench evidence is attached to the release transaction by test name, board
revision, running release, and non-secret security state. “Built successfully”
is not a production security or recovery test.

## Delivery order

1. **Metadata and state core:** constrained TUF verifier, persisted state
   machine, separated stage/apply operations, and local CLI.
2. **Safe installation:** receiver quiesce/drain handshake, trial reconciliation,
   rollback reporting, and power-loss tests.
3. **Publisher:** schemas, signer adapters, resumable release transaction,
   immutable static tree, server rules, and public preflight.
4. **Fleet controls:** weekly scheduler, rollout cohorts, collector hint/control
   frame, status telemetry, metrics, and operator app.
5. **Production baseline:** Secure Boot v2, flash and NVS encryption, factory
   recovery, service conversion, and manufacturing verification.
6. **Default automatic mode:** Canary soak, explicit Stable promotion gates,
   recovery rehearsal, and then factory-default enablement.

A locked receiver requires the commissioned production bootloader and
security settings before its first field deployment. An unlocked receiver
uses the same field release with the verification described under
[Field catalog and hardware trust](#field-catalog-and-hardware-trust).
