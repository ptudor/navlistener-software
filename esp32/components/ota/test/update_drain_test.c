#include "update_runtime.h"
#include <assert.h>
#include <stddef.h>
#include <stdio.h>

static uint64_t produced, acked;
static int64_t elapsed;
static bool paused, reported, disconnected, stopped;
enum scenario { BUSY, NO_PREFIX_ACK, NO_FINAL_ACK, LOST_LINK, CANCELLED };
static enum scenario scenario;

void spool_stats(uint64_t *last, uint64_t *dropped, size_t *count)
{
    assert(last && !dropped && !count);
    *last = produced;
}
uint64_t spool_acked(void) { return acked; }
int64_t esp_timer_get_time(void) { return elapsed; }
void vTaskDelay(int ms)
{
    elapsed += ms * 1000;
    if (!paused) {
        if (scenario != NO_PREFIX_ACK) acked = produced;
        produced++; // New observations keep the live queue nonempty.
    } else if (scenario == LOST_LINK) disconnected = true;
    else if (scenario == CANCELLED) stopped = true;
    else if (scenario != NO_FINAL_ACK) acked = produced;
}
static bool connected(void) { return !disconnected; }
static bool cancelled(void) { return stopped; }
static bool pause_at_frame(uint64_t *final)
{
    assert(acked >= 10 && produced > acked);
    paused = true;
    *final = produced;
    return true;
}
static void resume(void) { assert(paused); paused = false; }
static void report(void) { assert(paused); reported = true; }

int main(void)
{
    nvf_update_hooks_t hooks = {.durable_link=connected, .pause=pause_at_frame, .resume=resume};
    for (scenario = BUSY; scenario <= CANCELLED; scenario++) {
        produced = 10; acked = 8; elapsed = 0;
        paused = reported = disconnected = stopped = false;
        bool success = nvf_update_pause_for_reboot(&hooks, false, cancelled, report);
        assert(success == (scenario == BUSY));
        assert(paused == success && reported == (scenario != NO_PREFIX_ACK));
        if (success) assert(acked == produced && produced > 10);
        assert(elapsed <= 5100000);
    }
    puts("Busy collector drain, stalled ACKs, lost link and cancellation passed");
    return 0;
}
