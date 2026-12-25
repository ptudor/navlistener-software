#include "wifi_recovery.h"
#include <assert.h>

int main(void)
{
    wifi_watch_t w = {0};
    nh_report_t r = {.flags = NH_WIFI_UP | NH_WIFI_IP, .default_interface = NH_WIFI,
                     .spool_records = 5, .ack_ms = 100};
    assert(!wifi_probe_due(&w, &r, 200));
    // A server accepted the handshake but delivery has not advanced.
    r.flags |= NH_CONNECTED;
    r.connected_ms = 119900;
    assert(!wifi_probe_due(&w, &r, 120199));
    assert(wifi_probe_due(&w, &r, 120200));
    assert(!wifi_probe_due(&w, &r, 120201));
    assert(wifi_still_stalled(&r, &w));
    assert(!wifi_should_rejoin(6, 6, -70, -45)); // upstream outage
    assert(!wifi_should_rejoin(6, 4, -70, -45));
    assert(!wifi_should_rejoin(3, 1, -70, -45)); // incomplete test
    assert(!wifi_should_rejoin(6, 0, -60, -61)); // filtered ICMP
    assert(wifi_should_rejoin(6, 0, -60, -40));
    assert(wifi_should_rejoin(6, 2, -61, -40));
    assert(wifi_should_rejoin(6, 3, -61, -128));
    uint8_t a[] = {2,0,0,0,0,1}, b[] = {2,0,0,0,0,2};
    assert(!wifi_candidate(a, a, -40, -128, true));
    assert(!wifi_candidate(a, b, -40, -128, false));
    assert(!wifi_candidate(a, b, -78, -128, true));
    assert(!wifi_candidate(a, b, -60, -40, true));
    assert(wifi_candidate(a, b, -40, -60, true));
    r.ack_ms++; // ACK while scanning cancels the move.
    assert(!wifi_still_stalled(&r, &w));
    assert(!wifi_probe_due(&w, &r, 125000));
    assert(!wifi_probe_due(&w, &r, 244999));
    assert(wifi_probe_due(&w, &r, 245000));
    r.counters[NH_WIFI_JOINS]++;
    assert(!wifi_still_stalled(&r, &w));
    w.next = 245000 + WIFI_COOLDOWN_MS;
    assert(!wifi_probe_due(&w, &r, 246000));
    assert(!wifi_probe_due(&w, &r, 544999));
    assert(wifi_probe_due(&w, &r, 545000));
    r.spool_records = 0;
    assert(!wifi_probe_due(&w, &r, 700000));
    r.spool_records = 1;
    assert(!wifi_probe_due(&w, &r, 900000));
    r.flags |= NH_ETH_IP;
    assert(!wifi_probe_due(&w, &r, 1100000));
    r.flags = NH_WIFI_UP | NH_WIFI_IP | NH_TUNNEL;
    assert(!wifi_path_pending(&r));
    r.flags = NH_WIFI_UP;
    assert(!wifi_path_pending(&r));
    return 0;
}
