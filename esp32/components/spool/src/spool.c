#include "spool.h"
#include "spool_ring.h"
#include "upload_filter.h"
#include <stdlib.h>
#include "sdkconfig.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
static spool_ring_t g;
static SemaphoreHandle_t mu;
static SemaphoreHandle_t producer_gate;
static bool external;
static upload_filter_t filter;
static uint8_t withheld = UINT8_MAX;

// Protected by mu, including snapshots taken just before replay. Sample
// before pruning or eviction so the oldest outstanding age is never lost.
static struct {
    uint32_t peak, ack, probe, start, end, last_duration;
    uint64_t baseline, last_drops;
    bool active, completed, probed;
    uint8_t replies;
} timing;

static uint32_t seconds(void) { return (uint32_t)(esp_timer_get_time() / 1000000); }

static uint32_t sample(uint32_t now)
{
    uint32_t age = g.count ? now - g.slots[g.head].queued_s : 0;
    if (age > timing.peak) timing.peak = age;
    if (!timing.active && age >= 120) {
        timing.active = true;
        timing.start = now - age;
        timing.baseline = g.dropped;
    }
    return age;
}

void spool_gateway_probe(uint8_t replies)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    timing.replies = replies;
    timing.probe = seconds();
    timing.probed = true;
    xSemaphoreGive(mu);
}

void spool_delivery(spool_delivery_t *out)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    uint32_t now = seconds(), oldest = sample(now);
    *out = (spool_delivery_t){
        .uptime = now, .oldest = oldest, .peak = timing.peak,
        .ack_age = g.acked ? now - timing.ack : UINT32_MAX,
        .probe_age = timing.probed ? now - timing.probe : UINT32_MAX,
        .replies = timing.probed ? timing.replies : UINT8_MAX,
        .used = g.used, .bytes = g.byte_capacity, .queued = g.count, .frames = g.capacity,
        .dropped = g.dropped, .last_duration = timing.last_duration,
        .end_age = timing.completed ? now - timing.end : UINT32_MAX,
        .last_drops = timing.last_drops, .active = timing.active ? now - timing.start : 0,
        .active_drops = timing.active ? g.dropped - timing.baseline : 0
    };
    xSemaphoreGive(mu);
}

bool spool_set_sharing(uint8_t mask)
{
    if (!mu || mask > WITHHOLD_ALL) return false;
    xSemaphoreTake(mu, portMAX_DELAY);
    bool first = withheld == UINT8_MAX;
    if (first) withheld = mask;
    xSemaphoreGive(mu);
    return first;
}

// Both enqueue paths hold mu. No withheld bytes or sequence gaps can
// reach a reconnect, a compressed batch or a different transport.
static uint64_t enqueue(const uint8_t *data, uint32_t len, bool optional)
{
    if (data && len) {
        len = upload_filter(&filter, withheld, &data, len);
        if (!len) return 0;
    }
    uint32_t now = seconds(), age = sample(now);
    uint64_t before = g.dropped;
    uint64_t seq = optional ? spool_ring_try_append(&g, data, len) : spool_ring_append(&g, data, len);
    if (seq) g.slots[(g.head + g.count - 1) % g.capacity].queued_s = now;
    if (!timing.active && g.dropped > before) {
        timing.active = true;
        timing.start = now - age;
        timing.baseline = before;
    }
    return seq;
}

static bool allocate(size_t frames, size_t bytes, uint32_t caps)
{
    if (!frames || frames > SIZE_MAX / sizeof(spool_slot_t) || !bytes || bytes > UINT32_MAX)
        return false;
    spool_slot_t *slots = heap_caps_malloc(frames * sizeof(*slots), caps);
    uint8_t *arena = heap_caps_malloc(bytes, caps);
    if (!slots || !arena) { free(slots); free(arena); return false; }
    spool_ring_init(&g, slots, frames, arena, bytes);
    return true;
}
bool spool_init(size_t cap)
{
    if (mu) return false;
    mu = xSemaphoreCreateMutex();
    if (!mu) return false;
    producer_gate = xSemaphoreCreateMutex();
    if (!producer_gate) { vSemaphoreDelete(mu); mu = 0; return false; }
#if CONFIG_NVF_SPOOL_PSRAM
    // Keep room for TLS, replay batches and OTA. Retry smaller arenas on
    // fragmented heaps before falling back to the small internal buffer.
    const uint32_t caps = MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT;
    const size_t mib = 1024 * 1024, frames = CONFIG_NVF_SPOOL_PSRAM_FRAMES;
    const size_t free_bytes = heap_caps_get_free_size(caps);
    for (size_t bytes = CONFIG_NVF_SPOOL_PSRAM_BYTES; ; bytes -= mib) {
        if (free_bytes >= frames * sizeof(spool_slot_t) + bytes + mib &&
            allocate(frames, bytes, caps)) {
            external = true;
            break;
        }
        if (bytes <= mib) break;
    }
    if (!external) ESP_LOGW("spool", "PSRAM spool unavailable; using internal RAM budget");
#endif
    if (!external && !allocate(cap, CONFIG_NVF_SPOOL_BYTES, MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT)) {
        vSemaphoreDelete(mu);
        vSemaphoreDelete(producer_gate);
        producer_gate = 0;
        mu = 0;
        return false;
    }
    ESP_LOGI("spool", "%s: %u frames, %u payload bytes; volatile across reboot",
             external ? "PSRAM" : "internal RAM", (unsigned)g.capacity, (unsigned)g.byte_capacity);
    return true;
}
uint64_t spool_append(const uint8_t *data, uint32_t len)
{
    xSemaphoreTake(producer_gate, portMAX_DELAY);
    xSemaphoreTake(mu, portMAX_DELAY);
    uint64_t seq = enqueue(data, len, false);
    xSemaphoreGive(mu);
    xSemaphoreGive(producer_gate);
    return seq;
}
uint64_t spool_try_append(const uint8_t *data,uint32_t len)
{
    if(!producer_gate || !mu || xSemaphoreTake(producer_gate,0)!=pdTRUE)return 0;
    if(xSemaphoreTake(mu,0)!=pdTRUE){xSemaphoreGive(producer_gate);return 0;}
    uint64_t seq=enqueue(data, len, true);
    xSemaphoreGive(mu);xSemaphoreGive(producer_gate);return seq;
}
bool spool_pause_producers(uint64_t *final)
{
    if (!producer_gate || !final || xSemaphoreTake(producer_gate, pdMS_TO_TICKS(500)) != pdTRUE) return false;
    spool_stats(final, NULL, NULL);
    return true;
}
void spool_resume_producers(void) { xSemaphoreGive(producer_gate); }
void spool_ack(uint64_t seq)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    uint32_t now = seconds();
    sample(now);
    uint64_t before = g.acked;
    spool_ring_ack(&g, seq);
    if (g.acked > before) {
        timing.ack = now;
        if (timing.active && sample(now) < 10) {
            timing.active = false;
            timing.completed = true;
            timing.end = now;
            timing.last_duration = now - timing.start;
            timing.last_drops = g.dropped - timing.baseline;
        }
    }
    xSemaphoreGive(mu);
}
size_t spool_collect(uint64_t after, spool_frame_t *out, size_t max)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    size_t n = 0, bytes = 0;
    const uint32_t caps = MALLOC_CAP_8BIT | (external ? MALLOC_CAP_SPIRAM : MALLOC_CAP_INTERNAL);
    const spool_slot_t *slot;
    uint64_t sequence;
    while (out && n < max && (slot = spool_ring_after(&g, after, n, &sequence))) {
        size_t len = spool_ring_length(&g, slot);
        if (n && bytes + len > SPOOL_COLLECT_BYTES) break;
        // Keep transport copies on the same heap as the spool. On PSRAM
        // boards AES still needs internal DMA buffers while a batch is sent.
        uint8_t *copy = heap_caps_malloc(len, caps);
        if (!copy) break;
        spool_ring_copy(&g, slot, copy);
        out[n++] = (spool_frame_t){.seq = sequence, .len = len, .data = copy};
        bytes += len;
    }
    xSemaphoreGive(mu);
    return n;
}
uint64_t spool_acked(void)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    uint64_t seq = g.acked;
    xSemaphoreGive(mu);
    return seq;
}
void spool_stats(uint64_t *last_seq, uint64_t *dropped, size_t *count)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    if (last_seq) *last_seq = g.seq;
    if (dropped) *dropped = g.dropped;
    if (count) *count = g.count;
    xSemaphoreGive(mu);
}
void spool_budget(spool_budget_t *out)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    *out = (spool_budget_t){.capacity=g.byte_capacity, .frames=g.capacity,
        .peak_bytes=g.peak_bytes, .peak_frames=g.peak_frames, .used=g.used,
        .queued=g.count, .bytes_in=g.appended_bytes, .records_in=g.seq};
    xSemaphoreGive(mu);
}
void spool_memory_stats(size_t *used, size_t *capacity, bool *psram)
{
    xSemaphoreTake(mu, portMAX_DELAY);
    if (used) *used = g.used;
    if (capacity) *capacity = g.byte_capacity;
    if (psram) *psram = external;
    xSemaphoreGive(mu);
}
