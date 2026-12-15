#include "update_runtime.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "spool.h"

bool nvf_update_confirm_discard(const nvf_update_hooks_t *hooks,uint64_t id,uint32_t depth,
                                bool (*confirm)(uint64_t,uint32_t),bool (*cancelled)(void))
{
    if (!cancelled() && confirm(id, depth) && !cancelled()) return true;
    hooks->resume();
    return false;
}

static bool wait_for_ack(uint64_t watermark, const nvf_update_hooks_t *hooks, bool (*cancelled)(void))
{
    int64_t deadline = esp_timer_get_time() + 5000000;
    while (!cancelled() && hooks->durable_link && hooks->durable_link()) {
        if (spool_acked() >= watermark) return true;
        if (esp_timer_get_time() >= deadline) break;
        vTaskDelay(pdMS_TO_TICKS(100));
    }
    return false;
}

bool nvf_update_pause_for_reboot(const nvf_update_hooks_t *hooks, bool discard,
                                 bool (*cancelled)(void), void (*quiescing)(void))
{
    uint64_t sequence;
    if (!discard) {
        // Producers may append on every ACK tick. Wait for a fixed prefix while
        // capture continues so a slow collector never pauses a busy receiver.
        spool_stats(&sequence, NULL, NULL);
        if (!wait_for_ack(sequence, hooks, cancelled)) return false;
    }
    if (!hooks->pause || !hooks->resume || !hooks->pause(&sequence)) return false;
    quiescing();
    if (discard || wait_for_ack(sequence, hooks, cancelled)) return true;
    hooks->resume();
    return false;
}
