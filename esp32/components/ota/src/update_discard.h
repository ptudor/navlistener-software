#pragma once

#include <stdbool.h>
#include <stdint.h>

// Both participants hold the runtime view lock for each transition. The
// worker never holds it while waiting for the HTTP response or pausing capture.
typedef struct {
    uint64_t id;
    int64_t deadline;
    uint32_t depth;
    enum { DISCARD_IDLE, DISCARD_QUEUED, DISCARD_READY, DISCARD_SENDING, DISCARD_SENT } state;
} discard_transaction;

static inline bool discard_active(discard_transaction *d, uint64_t id, int64_t now)
{
    if (!id || id != d->id) return false;
    if (now >= d->deadline) d->state = DISCARD_IDLE;
    return d->state != DISCARD_IDLE;
}

static inline uint64_t discard_begin(discard_transaction *d, int64_t now)
{
    if (discard_active(d, d->id, now) || d->id == UINT64_MAX) return 0;
    d->deadline = now + 60000000;
    d->state = DISCARD_QUEUED;
    return ++d->id;
}

static inline bool discard_offer(discard_transaction *d, uint64_t id, int64_t now, uint32_t depth)
{
    if (!discard_active(d, id, now) || d->state != DISCARD_QUEUED) return false;
    d->depth = depth;
    d->state = DISCARD_READY;
    if (d->deadline > now + 5000000) d->deadline = now + 5000000;
    return true;
}

static inline bool discard_take(discard_transaction *d, uint64_t id, int64_t now, uint32_t *depth)
{
    if (!discard_active(d, id, now) || d->state != DISCARD_READY) return false;
    *depth = d->depth;
    d->state = DISCARD_SENDING;
    return true;
}

static inline void discard_reply(discard_transaction *d, uint64_t id, int64_t now, bool sent)
{
    if (!discard_active(d, id, now)) return;
    if (!sent) d->state = DISCARD_IDLE;
    else if (d->state == DISCARD_SENDING) d->state = DISCARD_SENT;
}

static inline bool discard_consume(discard_transaction *d, uint64_t id, int64_t now)
{
    if (!discard_active(d, id, now) || d->state != DISCARD_SENT) return false;
    d->state = DISCARD_IDLE;
    return true;
}
