#pragma once
#include "network_health.h"
#include <string.h>

// Monotonic, across collector sessions. A WELCOME without a subsequent ACK
// must not restart this timer. Keep the normal TCP retry independent.
enum { WIFI_STALL_MS = 120000, WIFI_RECHECK_MS = 60000, WIFI_COOLDOWN_MS = 300000,
       WIFI_PROBES = 6 };
typedef struct {
    uint64_t since, next, ack;
    uint32_t joins;
    bool waiting;
} wifi_watch_t;

static inline bool wifi_path_pending(const nh_report_t *r)
{
    return (r->flags & (NH_WIFI_UP | NH_WIFI_IP)) == (NH_WIFI_UP | NH_WIFI_IP) &&
        !(r->flags & (NH_ETH_IP | NH_TUNNEL)) && r->default_interface == NH_WIFI &&
        r->socket_interface != NH_ETHERNET && r->spool_records > 0;
}

static inline bool wifi_probe_due(wifi_watch_t *w, const nh_report_t *r, uint64_t now)
{
    if (!wifi_path_pending(r)) {
        w->waiting = false;
        return false;
    }
    if (!w->waiting || r->ack_ms != w->ack || w->joins != r->counters[NH_WIFI_JOINS]) {
        w->waiting = true;
        w->ack = r->ack_ms;
        w->joins = r->counters[NH_WIFI_JOINS];
        w->since = now;
    }
    if (now < w->next || now - w->since < WIFI_STALL_MS) return false;
    w->next = now + WIFI_RECHECK_MS;
    return true;
}

static inline bool wifi_still_stalled(const nh_report_t *r, const wifi_watch_t *w)
{
    return wifi_path_pending(r) && r->ack_ms == w->ack && r->counters[NH_WIFI_JOINS] == w->joins;
}

// A silent gateway may simply filter ICMP. Require a substantial improvement
// in that case. A responsive gateway with little loss points upstream.
static inline bool wifi_should_rejoin(unsigned sent, unsigned replies, int rssi, int alternative)
{
    if (sent != WIFI_PROBES || replies > WIFI_PROBES / 2) return false;
    return replies != 0 || (alternative >= -75 && alternative >= rssi + 12);
}

static inline bool wifi_candidate(const uint8_t current[6], const uint8_t candidate[6],
                                  int rssi, int best, bool same_security)
{
    return same_security && rssi >= -75 && rssi > best && memcmp(current, candidate, 6) != 0;
}

void wifi_recovery_poll(const nh_report_t *r, uint64_t now);
void wifi_reconnect(void);
