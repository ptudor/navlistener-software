#include "update_runtime.h"
#include "../src/update_discard.h"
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

static discard_transaction d;
static bool consume(uint64_t id,uint32_t depth)
{
    return d.depth == depth && discard_consume(&d, id, elapsed);
}

static void attended_install(void)
{
    nvf_update_hooks_t hooks = {.resume=resume};
    elapsed = 0;
    uint64_t a = discard_begin(&d, elapsed);
    assert(a && !discard_begin(&d, elapsed));
    elapsed += 60000000; // A is still behind a blocked download.
    uint64_t b = discard_begin(&d, elapsed);
    assert(b && b != a && !discard_offer(&d, a, elapsed, 75));
    assert(discard_offer(&d, b, elapsed, 11));
    uint32_t count;
    assert(!discard_take(&d, a, elapsed, &count));
    assert(discard_take(&d, b, elapsed, &count) && count == 11);
    assert(!discard_take(&d, b, elapsed, &count));
    discard_reply(&d, a, elapsed, true);
    assert(!discard_consume(&d, b, elapsed));
    discard_reply(&d, b, elapsed, true);
    assert(!discard_consume(&d, a, elapsed));
    paused = true;
    assert(nvf_update_confirm_discard(&hooks,b,11,consume,cancelled) && paused);
    assert(!discard_consume(&d, b, elapsed));
    for (int i = 0; i < 3; i++) {
        uint64_t id = discard_begin(&d, elapsed);
        paused = true;
        assert(discard_offer(&d, id, elapsed, 33));
        if (i != 1) assert(discard_take(&d, id, elapsed, &count));
        if (i == 2) elapsed += 5000000;
        discard_reply(&d, id, elapsed, i == 2); // failed send, cancellation, late response
        stopped = i == 1;
        assert(!nvf_update_confirm_discard(&hooks,id,33,consume,cancelled));
        assert(!paused && !discard_active(&d, id, elapsed));
    }
}

int main(void)
{
    attended_install();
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
