# Persistent diagnostic journal

The S3 records a bounded history of boots, firmware identity and health in a
dedicated 512 KiB NVS partition. It works before network provisioning and without
the optional EEPROM. It also retains reception assessments and the stationary
GPS C/N₀ model; it does not store continuous raw GNSS frames or make the PSRAM
transport spool durable.

## FIFO retention and failures

Four independent FIFO queues replace their **oldest** entries automatically:

| Queue | Capacity | Writes |
|---|---:|---|
| Lifecycle | 256 events | Boot, local startup confirmation, first usable time and first GNSS-qualified time, OTA selection/failure, a change of the collector's hardware-trust verdict, bench commissioning operations |
| Health | 1,024 checkpoints | After one minute of uptime, then hourly |
| Reception | 128 transitions | Availability alarm/recovery/coverage changes and material local/remote received-power changes |
| Network | 128 summaries | Changed event counters, at most once per minute; otherwise hourly |

Hourly checkpoints retain about 42 days of continuous operation. Lifecycle
retention depends on the number of events, not elapsed days; health records
cannot evict boot history. A board switched off for years writes nothing while
off, so its last records remain until subsequent FIFO turnover or explicit flash
erasure. Flash retention over that duration is a property of the actual hardware,
not a lifetime guarantee from this software.

Network summaries preserve link flags, sampled RSSI/minimum/channel, Ethernet
negotiation, all seventeen connection/link counters, the last Wi-Fi reason and
the last error's native codes and uptime. Queue depth, drops and boot identity
remain in the journal header. Read them with `tools/ota.py --device
observer.example.invalid journal --lane network --key-file device-update-key`.
The `--json` output includes a decoded `network` object. This lane retains about
two hours of continuous changes or five days of stable checkpoints. It does not
preserve every transition, IP address or packet; a power loss before the next
checkpoint can lose the most recent minute. Collector history retains the
complete delivered reports and their eight-event windows.

Event 13's 112-byte summary occupies record bytes 68–147 and 154–185, leaving
the existing header, event discriminator and CRC intact. It concatenates tag
22 bytes 0–11, 36–103, 104–107, 28–31, 116–135, 18–19 and two zero bytes, all
in their original big-endian order. The authenticated journal API returns this
as `network_summary` hex; the client decodes it. Network keys use the separate
`n` prefix, so earlier firmware ignores this lane on rollback and retains its
existing lifecycle and health records. No partition-table change is required.

Each record is one atomic NVS blob, with a format version, sequence and CRC.
The sequence is stored inside the record, avoiding a separately committed queue
head. Startup scans the bounded key set. NVS handles garbage collection and wear
distribution; the application never writes a continuous console log.
[ESP-IDF NVS recovery and storage behavior](https://docs.espressif.com/projects/esp-idf/en/v6.0.3/esp32s3/api-reference/storage/nvs_flash.html)

A failed initialization, incompatible record, full store or write error disables
journaling for that boot and reports an error. **GNSS collection continues.**
There is no automatic partition erase, retry loop, growing RAM backlog, or
requirement for an operator to clear a full queue. A failed write may nevertheless
have persisted; restarting rescans the records before assigning another sequence.
The journal is diagnostic evidence, not tamper-resistant storage. It cannot
record failures before the application reaches its journal startup call.

## Interpreting the records

Lifecycle and health records include the firmware version, application ELF SHA-256, running
partition, boot identity, monotonic uptime, reset reason and wall-clock source.
The ELF hash distinguishes binaries with the same version string; it is **not**
the download binary hash used to authorize OTA. Boot identity is the boot record's
lifecycle sequence, not a contiguous lifetime reboot count. Reception records
refer to that boot identity and use their payload for the assessment instead.

Firmware 38 adds `boot_id` to lifecycle event 1. The ESP32 draws 16 random
bytes with the early entropy source enabled before RF and ADC initialization.
This also covers offline and setup boots. The USB console's `update status`,
the journal export and each GNF1 HELLO on this boot use the same lowercase
hex string. Keep the numeric `boot` for joining other lanes to this entry.
Use the ID to match the boot to the collector even when UTC was unknown.
An older boot row has no ID. If the initial write fails, the console reports
`journal_boot=0` and the collector has no journal number or fault count.

Startup has no pulse sample. On boot rows only, byte 187 equal to 1 identifies
the extension, bytes 155–170 hold the ID in display order and byte 171 holds
`fault_streak`. Timing flags remain zero. The CRC, record size, event numbers
and write cadence stay the same. Old readers accept the row with timing
unavailable. Other event layouts and earlier boot records are unchanged.

A panic, watchdog or CPU lockup starts a count of one. Carry the preceding
boot's count forward only when its boot row has this extension, no health
checkpoint belongs to it and its latest lifecycle event was before 60 seconds.
The count saturates at 255. Other reset reasons start at zero. A missing
checkpoint can also mean a logging or board-task failure, so the count is
evidence of a possible loop. Boots that fail before journal startup leave no
entry. An interrupted log or journal erasure can break the chain.

Wall time starts unknown. Time-anchor events pair UTC with uptime once a valid
running RTC is read or GNSS passes the existing three-sample UTC checks. GNSS is
preferred; an RTC timestamp remains labeled RTC. Neither is authenticated or
PPS-qualified. Build time and SNTP are not used. Unknown timestamps remain zero;
later anchors can estimate the corresponding boot time as UTC minus uptime,
with the source clock's uncertainty. Older records are never rewritten.

Compare successive boot identities, versions, reset reasons and uptimes to find
reset loops or upgrades. Compare the previous checkpoint with a later valid time
anchor to detect a long unobserved interval. Missing records do not establish the
exact outage duration or cause: the last ordinary checkpoint can precede power
loss by almost an hour, and logging itself may have failed. A board that remains
powered but disconnected continues to record checkpoints with the link flag off.

Health is recorded as evidence, not one blanket success flag:

| `flags` bit | Meaning |
|---:|---|
| 0 (`0x01`) | Fresh receiver satellite report (within 15 seconds) |
| 1 (`0x02`) | Fresh valid GNSS position |
| 2 (`0x04`) | Collector session connected; not a claim of durable ACK progress |
| 3 (`0x08`) | WiFi associated |
| 4 (`0x10`) | Spool allocated in PSRAM |
| 5 (`0x20`) | Board task supplied a health snapshot |

Records also contain queued/dropped spool counts, free internal heap,
environmental validity bits, RTC flags and the boot-time ATECC RNG/EEPROM status
codes from [ObserverDetails](../../docs/OBSERVER-TELEMETRY.md). ATECC results are
startup diagnostics, not continuous entropy monitoring. Local startup confirmation
does not require enrollment, an EEPROM, a satellite fix or collector connectivity.

## Hardware trust and commissioning events

Two lifecycle events carry their detail in the record's `error` field;
`tools/ota.py journal` decodes it in the `DETAIL` column.

**Event 7, hardware trust.** Written when the collector's verdict on this
board's [evidence](COMMISSIONING.md#presenting-evidence) differs from the last
one journaled on this boot, never once per connection, so reconnects cannot
evict boot history. The low byte is the verdict and the next byte the reason:

| Verdict | Meaning | | Reason | Meaning |
|---:|---|---|---:|---|
| 0–3 | `none`, `open`, `test`, `trusted` | | 1–10 | the collector's `evidence_error`: `unconfigured`, `malformed`, `signature`, `identity`, `unlisted`, `revoked`, `superseded`, `proof_missing`, `proof`, `product` |
| `0x10` | the collector reported no verdict | | `0x0f` | a reason this firmware does not know |
| `0x20` | a trusted record was withheld | | `0x20`–`0x22` | why: no TLS keying material, key not ready, the peripheral did not sign |

**Event 8, commissioning.** One per bench operation that changes state; a
`keygen` that reaches its final step writes a `seal` event after its own. The low
byte is the operation (1 `keygen`, 2 `install`, 3 `restore`, 4 `seal`), the next
byte is nonzero on failure, and the third byte holds the spent eFuse key block
plus one for `keygen` (zero when nothing was burned) or the record's profile for
`install`.

## Reception evidence

System-clock changes use lifecycle event 11 and a typed payload in bytes 68–147:
source, old/new nanoseconds, source sample uptime, uncertainty-known flag and
reported uncertainty. The associated boot record supplies firmware identity.
The ordinary journal UTC/source fields stay separate and never adopt SNTP.
RTC service outcomes use lifecycle event 12; its `error` is the service result.
The complete before/write/readback record is in the separate 32-attempt NVS
service history. See [RTC service](RTC-SERVICE.md) for commands and limitations.
Older firmware cannot decode these new event kinds; its journal may be
unavailable after a downgrade, while collection continues. No partition layout
change or automatic evidence erasure is involved.

Events 9 and 10 use their own bounded reception queue, so reception incidents
cannot evict boot or health history. Event 9 retains expectation ID, observation
time and uptime, persistent boot/event IDs, coverage and alarm masks,
expected/observed counts and the matched expectation-entry bitmap. Firmware
identity comes from the associated boot record.
The event discriminator assigns bytes 68–143 of this event's 192-byte record to
the versioned reception sample; other event layouts are unchanged. CRC and atomic
NVS writes cover the entire record. No partition migration is needed.

Reception `sample_unix` is the model-comparison clock: system wall time anchored
to monotonic elapsed time, potentially initialized by SNTP. It is separate from
the journal header's qualified `utc` and `time_source`. `measurement_uptime_ms`
identifies the receiver measurement; the record's outer uptime is when the
transition was logged.

Read this lane with `tools/ota.py journal --lane reception --json`. Records remain
until the bounded queue wraps. Reconnect uploads never delete them. The stored
counts are readable without the forecast; the match bitmap needs the exact
expectation ID's entry list. See [edge analysis](../../docs/RECEPTION.md).

Event 10 shares that 128-record lane and sequence with event 9. It records the
availability of the local and delivered power models, their model IDs, local,
remote and joint valid/abnormal/alarm masks, disagreement between the two models,
measurement time, and persistent boot/event IDs. A routine forecast or model-ID
refresh does not create a record by itself. The outer record remains atomic and
CRC-protected; bytes 68–135 hold the versioned 68-byte power event. The management
JSON names these fields with `local_`, `remote_`, `joint_`, and
`model_conflict_mask` prefixes, and the default text output summarizes the four
alarm/conflict masks.

The local C/N₀ history is separate from the FIFO. Namespace `nvf_power` stores
alternating `model_a` and `model_b` blobs, each with its own version, site identity,
checkpoint generation and CRC. A changed site identity clears the in-memory model
and forces a checkpoint. Within a boot, later dirty checkpoints are limited to one
successful write per six hours, with one-minute retry spacing after a failure. The
newer valid slot wins at startup; a corrupt or interrupted slot leaves the older
valid slot available. Model storage is best effort: a failure leaves GNSS and the
alarm evaluator running and never erases the partition automatically.

## Installation and readout

Install the updated S3 partition table over USB once. It carves the journal out
of the previously unused end of the spool reservation: `journal` starts at
`0xf80000`; `spool` remains unmounted and is now 3.25 MiB. Layout 3 doubles the
application slots to 4 MiB and moves the partition table and configuration.
Migrate earlier layouts over USB and reprovision; app-only OTA cannot move them. Subsequent
ordinary flashes, OTA and configuration resets preserve journal data; whole-chip
erase does not. The C6 has no journal partition and its journal hooks are no-ops.
Firmware predating event 10 treats such a record as an unknown journal layout and
leaves journaling unavailable for that rollback boot; it does not erase the records,
and current firmware reads them again normally.

Startup prints the most recent lifecycle event and checkpoint, then new events,
on the physically trusted serial console. For complete paged readout, pair the
existing management key and provision station mode as described in the
[OTA instructions](../README.md#on-demand-ota-updates-esp32-s3):

```sh
python3 tools/ota.py --device observer.example.invalid journal \
  --key-file /path/to/private/observer-ota.key
python3 tools/ota.py --device observer.example.invalid journal \
  --key-file /path/to/private/observer-ota.key --lane health --limit 1024 --json
```

Readout is newest-first. `--json` includes all fields; decimal strings preserve
64-bit integers. `/journal` accepts authenticated POSTs with `life\n<cursor>`, `reception\n<cursor>`, `network\n<cursor>` or
`health\n<cursor>` bodies, using the `/ota` single-use nonce and a distinct
`navfeeder-journal-v1\n` HMAC domain. Cursor zero starts at the newest record;
subsequent cursors are exclusive sequence bounds, eight rows per page. Export
does not pause writes; entries overwritten during a long export can be absent.
The management connection is local HTTP, so authentication does not encrypt the
returned diagnostics. No network passwords, keys or location are journaled.

Host tests cover repeated mixed-event FIFO wrap, preservation of the independent
boot queue, full/write/commit failures before and after persistence, restart
recovery, power-model CRC restore and site reset, corruption refusal, long uptime
and hourly cadence. Physical flash interruption, multi-day model collection,
long-term endurance and management transport still require hardware validation.

## Pulse totals in checkpoints

Timing-capable firmware also records `timing_flags`, `timing_elapsed_s`,
`gnss_pulses`, `rtc_pulses`, `timing_dropped`, `rtc_minus_gnss_ticks` and `timing_hz`.
Flags identify a timing sample (1), valid GNSS hardware count (2), valid RTC
hardware count (4), valid relative phase (8), fresh GNSS edge (16) and fresh RTC
edge (32). Counts and elapsed capture time
restart with each ESP boot; compare differences only within the same boot.
A pulse near a checkpoint boundary can produce a one-count difference. The
phase is RTC minus GNSS, wrapped to half a second either side of zero, in capture
ticks. Divide by `timing_hz` for seconds. These are local-clock comparisons.

The fixed 192-byte `NVJ1` record uses previously reserved bytes 154–186 for this
extension. Existing records decode with zero timing flags, meaning unavailable;
CRC, FIFO capacities and write frequency stay the same. Pulse samples are not
written to flash every second. See [the timing contract](TIMING.md).
