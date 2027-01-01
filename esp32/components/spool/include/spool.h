// Bounded RAM spool between the UBX producer and GNF1 TLS pusher.
// Metadata and variable-length records occupy fixed arenas: PSRAM when enabled
// and available, otherwise internal RAM. Reaching either the byte or record
// limit evicts the oldest unacked records. ACK removes a prefix; reconnect
// replays the retained suffix in order. Collector durability depends on its
// historian configuration, as specified in docs/DESIGN.md.
// All records are lost on ANY reboot, including OTA. Never persist the GNF1
// session across boots. The flash spool partition remains unused.
// Task context only: PSRAM cannot be accessed by a cache-disabled ISR.

#ifndef SPOOL_H
#define SPOOL_H

#include <stddef.h>
#include <stdint.h>

#include <stdbool.h>

#ifdef __cplusplus
extern "C" {
#endif

// Hold complete records at the enqueue boundary during safe installation.
// The caller that pauses must resume on every non-reboot path. ACKs keep flowing.
bool spool_pause_producers(uint64_t *final);
void spool_resume_producers(void);

// spool_frame is one collected record: the caller owns `data` and must free() it.
typedef struct {
    uint64_t seq;
    uint32_t len;
    uint8_t *data;
} spool_frame_t;

// Allocate storage once at boot; cap is the internal-RAM fallback record limit.
// PSRAM uses its configured frame/byte limits. Returns false on allocation failure.
bool spool_init(size_t cap);

// Before the provisioned upload settings are installed, nothing enters
// the replay buffer. A change takes a reboot and a fresh session.
bool spool_set_sharing(uint8_t withhold);

// spool_append copies a record in, assigns the next sequence, and returns it. On overflow it
// drops (and counts) the oldest records. Invalid/oversized records return 0 and
// increment dropped without assigning a sequence. Thread-safe.
uint64_t spool_append(const uint8_t *data, uint32_t len);
// Low-priority diagnostics: never wait for producer gates or evict a record.
// A refused attempt consumes neither sequence nor drop count; caller may retry.
uint64_t spool_try_append(const uint8_t *data,uint32_t len);

// spool_ack drops every record with seq <= n and advances the ack watermark.
void spool_ack(uint64_t n);

// Copy up to `max` records following `after`, oldest first, from the spool's
// configured heap. Each batch is bounded by SPOOL_COLLECT_BYTES, allowing one
// larger record. The caller frees each returned copy. An allocation failure
// ends the batch and leaves unacknowledged records available for retry.
#define SPOOL_COLLECT_BYTES (32 * 1024)
size_t spool_collect(uint64_t after, spool_frame_t *out, size_t max);

// spool_acked returns the highest sequence the collector has acked.
uint64_t spool_acked(void);

// spool_stats reads the counters (any pointer may be NULL).
void spool_stats(uint64_t *last_seq, uint64_t *dropped, size_t *count);

// Atomic since-boot limits and ingress counters, independent of replay.
typedef struct {
    uint32_t capacity, frames, peak_bytes, peak_frames, used, queued;
    uint64_t bytes_in, records_in;
} spool_budget_t;
void spool_budget(spool_budget_t *out);

// Ages are monotonic seconds within one boot. UINT32_MAX means no such
// event yet. A gateway probe records only the reply count, never addresses.
typedef struct {
    uint32_t uptime, oldest, peak, ack_age, probe_age;
    uint32_t used, bytes, queued, frames;
    uint64_t dropped, last_drops, active_drops;
    uint32_t last_duration, end_age, active;
    uint8_t replies;
} spool_delivery_t;
void spool_delivery(spool_delivery_t *out);
void spool_gateway_probe(uint8_t replies);

void spool_memory_stats(size_t *used, size_t *capacity, bool *psram);

#ifdef __cplusplus
}
#endif

#endif // SPOOL_H
