# `internal/metrics` — the Prometheus collectors

**Headline:** every metric navlistener exposes, registered with `promauto`
collectors so any pipeline stage can record without threading a registry through. Labels stay
low-cardinality by design — and there is exactly one, carefully bounded, exception.

---

## Index — what's in this folder

| File | What it is |
|---|---|
| `metrics.go` | Pipeline counters and gauges. |
| `capacity.go` | Active capacity, readiness and latency measurements. |
| `README.md` | This file. |

Exposed at `/metrics` by `internal/server`.

---

## Summary

Collectors are **package-level via `promauto`** — the same shape as the radiolistener sibling. The
alternative (plumbing a registry through ingest → state → detect → store) buys nothing here and
costs a parameter on every constructor.

**The reusable `github.com/ptudor/gnss` library never imports this package.** The math library is
I/O-free and dependency-free; the daemon records metrics from the typed results and errors the
library returns. That separation is what lets `gnss` be vendored on its own.

### Label discipline

Labels are: source name, numeric `gnssId` (0..7), signal id, and short fixed kinds. **Never a
per-SV identifier** — there are a few hundred satellite×signal combinations and they change over
time, which is exactly the shape that turns a metrics backend into a memory problem.

---

## The one bounded exception — read this before writing a query

**regression fix.** The regression fix defense-in-depth gate in `state.Apply` rejects a frame whose `gnssId` is
outside the valid domain and records it as:

```
navlistener_decode_errors_total{gnssid="out_of_range", kind="gnssid_range"}
```

The raw byte is deliberately **not** printed. An attacker-supplied id would otherwise mint an
unbounded label set — a metrics-cardinality denial of service via crafted frames, in a product
whose threat model explicitly includes crafted frames.

So the `gnssid` label's domain is *the numeric ids **plus** that one fixed sentinel*. Cardinality
stays bounded, but:

> **A query written against `gnssid=~"[0-7]"` silently drops the very series that flags id
> corruption.** Match the sentinel too.

`decode_errors_total` is the only collector whose `gnssid` label can carry a non-numeric value.

---

## The collectors

### Build and lifecycle

| Metric | Type | Labels |
|---|---|---|
| `navlistener_build_info` | gauge (always 1) | version, build_time |

### Capacity and routing

All names below have the `navlistener_` prefix. Compare rates and histogram
quantiles over a representative peak before changing capacity.

| Series | Interpretation |
|---|---|
| `collector_info`, `collector_ready{route}` | Stable instance and node IDs, and current API or push routing decision. Process IDs stay in logs and readiness responses. |
| `queue_depth`, `queue_capacity` | Waiting records by queue, `decode` or `historian`. |
| `store_queue_bytes`, `store_queue_limit_bytes` | Historian byte pressure independent of the record cap. |
| `pool_acquired`, `pool_capacity` | Checked out and maximum connections by pool. The dedicated owner session is outside both. |
| `decode_duration_seconds` | Processing per dequeued frame, including projections and historian enqueue. |
| `store_batch_duration_seconds`, `store_commit_duration_seconds` | Batch attempts including retries and failures, and time waiting for successful commits. |
| `durable_pending_records` | Unresolved receipts across retained sessions. Sequence gaps and duplicate deliveries add no backlog. |
| `push_ack_delay_seconds` | One sampled receipt per connection at a time, from admission until an ACK covering it is written. A stalled connection emits no new samples. |

A growing decode queue with an empty historian queue suggests processing pressure.
A growing historian queue alongside rising commit time points to the database.
Check pending receipts, drops and connected feeders alongside ACK latency.

### Ingest

| Metric | Type | Labels |
|---|---|---|
| `navlistener_frames_total` | counter | source, gnssid |
| `navlistener_ingest_errors_total` | counter | source, kind |
| `navlistener_source_up` | gauge | source, type |
| `navlistener_source_connects_total` | counter | source |
| `navlistener_source_last_frame_timestamp_seconds` | gauge | source |
| `navlistener_source_security_degraded` | gauge | source, reason |
| `navlistener_raw_observation_invalid_total` | counter | source, field |

**`source_last_frame_timestamp_seconds` ** is the one to alert on, paired with
`source_up == 1`: a receiver streaming bytes that never frame — an F9 reset to NMEA-only output, a
mis-pointed TCP port — keeps `source_up` at 1 and `frames_total` frozen. Byte silence trips the
idle timeout; *frame* silence trips the watchdog and shows here.

It is a **timestamp, not an age**, following the Prometheus idiom: an age computed at query time
cannot go stale between scrapes. Same shape as `serve_feed_refresh_timestamp_seconds`.

**Alerting caveat :** the regression fix connect-time seed means every watchdog-driven re-dial
resets this gauge, capping the observable age near `max_frame_silence + backoff`. So an age alert
only fires reliably for thresholds **below** `max_frame_silence`; the `frame_silence` error
counter is the unconditional signal for longer outages.

### Decode

| Metric | Type | Labels |
|---|---|---|
| `navlistener_nav_crc_fail_total` | counter | gnssid, sigid, source |
| `navlistener_decode_total` | counter | gnssid, msg_type |
| `navlistener_decode_errors_total` | counter | gnssid (+ sentinel), kind |
| `navlistener_decode_panics_total` | counter | gnssid |
| `navlistener_captured_only_frames_total` | counter | — |
| `navlistener_has_messages_total` | counter | result |
| `navlistener_l1s_messages_total` | counter | type |

**`frames_total`** counts navigation frames as they are received, before any decode: a
u-blox word frame under its constellation, and a Septentrio navigation page the receiver
marked as passing its parity or CRC check under the page's constellation. A station of
either receiver family therefore shows its navigation rate here.

**`nav_crc_fail_total`** counts frames dropped for a failed parity/CRC check. When the historian
is enabled, raw bytes are enqueued *before* live-state decode, so they remain available for
forensics even when this check rejects the frame. The `source` label is what makes a noisy
push/federation link visible — including the elevated reject rate that GLONASS's
detection-only Hamming policy deliberately accepts.

**`decode_panics_total` ** is the alertable signal for a failure class
`decode_errors_total` — which counts *rejections* — structurally cannot see. A decoder that panics
on a specific broadcast bit pattern panics on **every** recurrence: the same SV re-transmits it
every few seconds, or crafted frames replay it deliberately. Any nonzero value here is worth
investigating immediately.

**`captured_only_frames_total`** counts valid raw frames persisted but intentionally not decoded
into live state — RTCM messages, and the SBF blocks with no decoder. A verified
SBF navigation page is counted under `frames_total` instead, and under `decode_total` when
its message is decoded; one the receiver marked as failing its check stays here. An SBF
ReceiverStatus block is decoded and is not counted here; one that fails to decode is, and is
also counted as `sbf_receiver_status` under `ingest_errors_total` (dial) or
`push_errors_total` (push).

**`has_messages_total`** counts Galileo High Accuracy Service messages, which are not
frames: a message is one to 32 E6-B pages, relayed by several satellites. The pages are
counted with the frames, under `decode_total{gnssid="2"}` as `has_page` or `has_dummy` (a
satellite with nothing to relay), and a rejected page under `decode_errors_total` as `has`
(malformed), `has_reserved` (a reserved header value) or `has_page_id` (a row the code never
transmits). `result` says what became of a message once its pages were in: `decoded`;
`mask_pending`, recovered but naming a mask not received yet, which is routine in the first
minute and after each change of mask; `incomplete`, timed out short of its pages, which
tracks how well E6 is being received; `inconsistent`, pages that disagree with each other or
with the message already recovered; and `malformed`. The last two should stay at zero: they
mean pages of different messages were combined or a message did not read as the ICD defines.

**`l1s_messages_total`** counts QZSS L1S messages by what they are: `test` (type 0),
`dc_report` (43), `dcx` (44), `stations` (47), `mask` (48), `issue` (49), `correction` (50),
`health` (51), `null` (63) and `other`. Each is also a decoded frame, under
`decode_total{gnssid="5",msg_type="l1s"}`. A rejected one is under `nav_crc_fail_total` for a
failed CRC or a wrong preamble, and under `decode_errors_total` as `l1s` when it passes
both and breaks a rule of its type. `test` should stay at zero: a nonzero rate is a
satellite announcing that its L1S is under test.

BeiDou B1C frames are counted under `decode_total{gnssid="3",msg_type="bcnav1"}`, one per
subframe. A subframe 1 that names another satellite than the receiver did is under
`decode_errors_total` as `prn_mismatch`, a frame of no subframe's length or with a reserved
value as `bcnav1`, and a frame tagged as the B1C pilot component as
`bds_b1c_pilot_deferred`.

### Push ingest

| Metric | Type | Labels |
|---|---|---|
| `navlistener_push_connects_total` | counter | |
| `navlistener_push_errors_total` | counter | |
| `navlistener_push_auth_failures_total` | counter | |
| `navlistener_push_auth_failures_by_reason_total` | counter | reason |
| `navlistener_push_authorization_unavailable_total` | counter | path |
| `navlistener_push_connections_refused_total` | counter | reason |
| `navlistener_push_admission_refused_total` | counter | reason |
| `navlistener_push_update_status_rejected_total` | counter | observer |
| `navlistener_durable_sessions_evicted_total` | counter | source |
| `navlistener_push_observers_up` | gauge | |
| `navlistener_push_server_cert_not_after_seconds` | gauge | |

`push_server_cert_not_after_seconds` is the certificate-expiry gauge — alert on it well before it
matters, because an expired push certificate takes the entire fleet offline at once.

### State

| Metric | Type |
|---|---|
| `navlistener_live_svs` | gauge |
| `navlistener_svs_expired_total` | counter |
| `navlistener_spoof_gates_wired` | gauge |
| `navlistener_spoof_gate_quorum` | gauge |
| `navlistener_has_relaying_satellites` | gauge (content) |
| `navlistener_has_corrected_satellites` | gauge (constellation, block) |
| `navlistener_has_last_message_timestamp_seconds` | gauge |
| `navlistener_l1s_relaying_satellites` | gauge (mode) |
| `navlistener_l1s_dc_reports` | gauge (classification) |
| `navlistener_l1s_slas_satellites` | gauge (constellation) |

The three L1S gauges describe the last five minutes: `l1s_relaying_satellites` is the QZSS
satellites heard on L1S, by `mode` (`normal`, or `test` for a minute after a type 0);
`l1s_dc_reports` is the distinct disaster and crisis reports relayed, by `classification`
(`maximum_priority`, `priority`, `regular`, `training_test`, `reserved`), so a
`maximum_priority` value above zero is an earthquake or tsunami warning on the air; and
`l1s_slas_satellites` is the satellites in the PRN mask of the augmentation set being
served, by constellation, zero when no mask is current.

The two spoof-gate metrics make the PNT-defense fusion rule observable: `spoof_gates_wired` is
how many independent physics domains are actually implemented (the maximum the fusion can count),
and `spoof_gate_quorum` is how many must agree before `spoofing_suspected` fires. **`wired <
quorum` would mean the detector is dormant** — it could not fire at all. That is exactly the kind of
silently-disabled state a fusion rule needs to expose, and it's why both gauges exist rather than
just one.

The three `has_` gauges describe the Galileo High Accuracy Service as the collector holds it,
refreshed on the expiry tick: how many Galileo satellites were heard on E6-B in the last five
minutes, split by `content` into those relaying `data` and those sending only `dummy` pages; how
many satellites hold a correction inside its validity, by `constellation` and `block` (`orbit`,
`clock`); and when the last message was decoded. With satellites relaying data and the timestamp
standing still, the pages are arriving and the messages are not completing.

### Store

| Metric | Type |
|---|---|
| `navlistener_store_rows_total` | counter |
| `navlistener_store_dropped_total` | counter |
| `navlistener_store_errors_total` | counter |
| `navlistener_store_quarantined_total` | counter |
| `navlistener_store_quarantined_rows_total{table}` | counter |
| `navlistener_store_retry_dropped_total` | counter |
| `navlistener_store_empty_raw_total` | counter |
| `navlistener_evidence_bundles_total` | counter |
| `navlistener_evidence_capture_errors_total` | counter |

`store_dropped_total` is the bounded-queue overflow policy made visible — the historian degrading
so live decode doesn't. A sustained rise means the database can't keep up.

`store_quarantined_total` keeps its original meaning (every row a flush gave up on) for existing
dashboards; the two counters beside it split it by what happened to the row. `quarantined_rows_total`,
labelled by table (`nav_frames`, `observer_samples`, `rf_samples`), counts rows whose own content
failed deterministically — they are acked to the feeder and gone, and the quarantine log line
carries their identity. `retry_dropped_total` counts rows dropped **unacked** after retries, the
wall budget, or a constraint every row trips: the feeder's spool still holds them for replay.

### Serve and events

| Metric | Type | Labels |
|---|---|---|
| `navlistener_serve_feed_refresh_timestamp_seconds` | gauge | feed |
| `navlistener_serve_feed_marshal_errors_total` | counter | feed |
| `navlistener_sse_clients` | gauge | |
| `navlistener_sse_events_dropped_total` | counter | |
| `navlistener_sse_subscribe_rejected_total` | counter | |
| `navlistener_events_total` | counter | Operator detector confirmations including recovery, once across audience views |
| `navlistener_receiver_indications_total` | counter | Per-station reports, highest state per sampled UTC second (`observed_second`) and detector edges (`transition`) |
| `navlistener_station_resets_total` | counter | ESP32 boot ID changes between live reports by `station` and `cause` (power_on, brownout, power_glitch, software, panic, watchdog, cpu_lockup, other). First sighting seeds the baseline. IDs stay out of metric labels. |
| `navlistener_station_network_events_total` | counter | Per-station increments of device counters between same-boot check-ins, including failures and queue drops |
| `navlistener_receiver_reading` | gauge | Expiring private measurements. Board network and buffer samples expire after 11 minutes or on a new boot |
| `navlistener_event_write_errors_total` | counter | |

`sse_subscribe_rejected_total` rising means the `sseMaxClients` cap is being hit — either
a buggy reconnect loop or someone probing. `serve_feed_marshal_errors_total` rising with a frozen
`serve_feed_refresh_timestamp_seconds` means a feed is serving a stale body.

---

## Adding a collector

1. **Check the label cardinality first.** Source names, numeric constellation ids, signal ids, and
   short fixed kinds are fine. Anything derived from untrusted input needs a bounded sentinel, the
   way `gnssid` does.
2. **Prefer a timestamp gauge over an age gauge** for "when did X last happen."
3. **Write the reasoning in the doc comment**, not just the `Help` string — the `Help` text goes
   to Prometheus, the comment goes to the next person changing the code.
4. **Don't record from `gnss`.** The library returns typed results and errors; the daemon does the
   counting.

---

## See also

- `../server/README.md` — the listener that exposes `/metrics`.
- `../../../docs/DESIGN.md` — the observability design.
- `../../../docs/DEFENSE-PNT.md` — the spoof-gate fusion rule the two gauges expose.
