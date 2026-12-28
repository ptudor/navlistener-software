#include "spool.h"
#include "spool_ring.h"
#include "upload_filter.h"
#include <stdlib.h>
#include "sdkconfig.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
static spool_ring_t g;
static SemaphoreHandle_t mu;
static SemaphoreHandle_t producer_gate;
static bool external;
static upload_filter_t filter;
static uint8_t withheld = UINT8_MAX;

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
    return optional ? spool_ring_try_append(&g, data, len) : spool_ring_append(&g, data, len);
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
    spool_ring_ack(&g, seq);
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
        if (n && bytes + slot->len > SPOOL_COLLECT_BYTES) break;
        // Keep transport copies on the same heap as the spool. On PSRAM
        // boards AES still needs internal DMA buffers while a batch is sent.
        uint8_t *copy = heap_caps_malloc(slot->len, caps);
        if (!copy) break;
        spool_ring_copy(&g, slot, copy);
        out[n++] = (spool_frame_t){.seq = sequence, .len = slot->len, .data = copy};
        bytes += slot->len;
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
