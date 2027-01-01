// Synthetic GNF1 inputs. Exercise the real spool, including optional telemetry,
// boot gating, missing fields and the projection before replay.
#include "upload_filter.h"
#include "spool.h"
#include "sbf.h"
#include "../../../../common/network_health.h"
#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int64_t now;
int64_t esp_timer_get_time(void) { return now * 1000000; }
static upload_filter_t filter;
static uint8_t rec[GNF1_SBF_RECORD_MAX];
static const uint8_t *sent;
static const uint8_t *body;

static size_t apply(unsigned mask, size_t n)
{
    sent = rec;
    size_t result = upload_filter(&filter, mask, &sent, n);
    body = sent + GNF1_RECORD_HDR;
    if (!result) return 0;
    assert(result > GNF1_RECORD_HDR);
    if (!mask && rec[12] != GNF1_T_OBSERVER) assert(sent == rec && result == n);
    return result - GNF1_RECORD_HDR;
}

static void ubx(unsigned mask)
{
    const uint8_t nav[] = {2,0,1, 0,5,47,30,0,123,0xff,0xe1,13};
    size_t n = gnf1_encode_telem(rec, 1, GNF1_T_RECEPTION, nav, sizeof nav);
    size_t got = apply(mask, n);
    unsigned columns = mask & (WITHHOLD_GEOMETRY | WITHHOLD_RESIDUALS | WITHHOLD_CN0);
    if (!columns) assert(got == sizeof nav && !memcmp(body, nav, got));
    else if (columns == 0x26) assert(!got);
    else {
        assert(got >= 7 && body[0] == 3 && body[1] == columns && !body[2] && body[3] == 1);
        assert(body[4] == 0 && body[5] == 5 && body[6] == 13);
        size_t off = 7;
        if (!(mask & WITHHOLD_CN0)) assert(body[off++] == 47);
        if (!(mask & WITHHOLD_GEOMETRY)) { assert(!memcmp(body+off, nav+6, 3)); off += 3; }
        if (!(mask & WITHHOLD_RESIDUALS)) { assert(!memcmp(body+off, nav+9, 2)); off += 2; }
        assert(off == got);
    }
    assert(!memcmp(rec + GNF1_RECORD_HDR, nav, sizeof nav));
    uint8_t solution[103] = {2,7};
    memset(solution + 2, 0xac, 64);
    solution[66] = 12;
    solution[102] = 3;
    n = gnf1_encode_telem(rec, 2, GNF1_T_SOLUTION, solution, sizeof solution);
    got = apply(mask, n);
    if (mask & WITHHOLD_POSITION) {
        assert(got == 39 && body[1] == 6 && !memcmp(body+2, solution+66, 37));
    } else assert(got == sizeof solution && !memcmp(body, solution, got));
    uint8_t words[40] = {0};
    n = gnf1_encode_record(rec, 3, 7, 1, 0, 0, 0, words, sizeof words);
    assert(apply(mask, n) == sizeof words);
}

static size_t encode_block(uint8_t *b, size_t n, unsigned number)
{
    b[0] = '$'; b[1] = '@';
    b[4] = (uint8_t)number; b[5] = number >> 8;
    b[6] = n; b[7] = n >> 8;
    uint16_t crc = sbf_crc16(b + 4, n - 4, 0);
    b[2] = crc; b[3] = crc >> 8;
    return gnf1_encode_sbf(rec, 4, b, n);
}

static void sbf(unsigned mask)
{
    uint8_t b[100] = {0};
    assert(apply(mask, encode_block(b, 60, SBF_NAVIC_RAW)) == 60);
    assert(apply(mask, encode_block(b, 96, SBF_PVT_GEODETIC)) == (mask & WITHHOLD_POSITION ? 0 : 96));
    assert(apply(mask, encode_block(b, 96, SBF_RECEIVER_SETUP)) == (mask ? 0 : 96));
    assert(apply(mask, encode_block(b, 96, SBF_MEAS_EXTRA)) == (mask ? 0 : 96));
    bool projected = mask & (WITHHOLD_PSEUDORANGE | WITHHOLD_PHASE | WITHHOLD_CN0);
    b[14] = 1; b[15] = 8; b[16] = 5;
    b[18] = 0x0c; b[19] = 0x30; // 123 degrees
    b[20] = 0xb8; b[21] = 0x0b; // 30 degrees
    size_t got = apply(mask, encode_block(b, 24, SBF_SAT_VISIBILITY));
    assert(got == (projected || (mask & WITHHOLD_GEOMETRY) ? 0 : 24));
    memset(b, 0, sizeof b);
    b[14] = 1; b[15] = 20; b[16] = 12; b[22] = 5;
    memset(b+24, 0xcd, 11); // raw code, Doppler and carrier
    b[35] = 148; // 47 dB-Hz
    size_t n = encode_block(b, 40, SBF_MEAS_EPOCH);
    got = apply(mask, n);
    if (!projected) assert(got == 40 && !memcmp(body, b, 40));
    else if ((mask & WITHHOLD_CN0) && (mask & WITHHOLD_GEOMETRY)) assert(!got);
    else {
        assert(sent[12] == GNF1_T_RECEPTION && body[0] == 3 && body[1] == (0x84 | (mask & 0x22)));
        assert(!body[2] && body[3] == 1 && !body[4] && body[5] == 5);
        size_t off = 6;
        if (!(mask & WITHHOLD_CN0)) assert(body[off++] == 47);
        if (!(mask & WITHHOLD_GEOMETRY)) {
            assert(body[off] == 30 && !body[off+1] && body[off+2] == 123);
            off += 3;
        }
        assert(got == off && !memchr(body, 0xcd, got));
    }
    assert(!memcmp(rec + GNF1_RECORD_HDR, b, 40));
}

static void details(unsigned mask)
{
    uint8_t report[24+17+4+4+4+14] = {1,1};
    report[24] = 1; report[26] = 14; report[30] = 0x87;
    report[41] = 7; report[43] = 1; report[44] = '1';
    report[45] = 20; report[47] = 1; report[48] = 0x88;
    report[49] = 99; report[51] = 1; report[52] = 0x89;
    report[53] = 31; report[55] = 11; report[56] = 1; report[57] = 9;
    size_t n = gnf1_encode_telem(rec, 5, GNF1_T_OBSERVER, report, sizeof report);
    size_t got = apply(mask, n);
    if (!mask) assert(got == sizeof report + 5 && !memcmp(body, report, sizeof report));
    assert(got >= 33 && body[got-5] == 30 && body[got-1] == mask);
    assert((memchr(body, 0x87, got) == NULL) == !!(mask & WITHHOLD_ENVIRONMENT));
    assert((memchr(body, 0x88, got) == NULL) == !!(mask & WITHHOLD_CN0));
    assert(!mask || !memchr(body, 0x89, got));
    assert(!memcmp(body+got-19,report+53,14));
    assert(!apply(mask, n-1));
    report[56]=2;
    n=gnf1_encode_telem(rec,5,GNF1_T_OBSERVER,report,sizeof report);
    assert(apply(mask,n)==got-(mask ? 14 : 0));
}

static void diagnostics(void)
{
    // The optional network snapshot loses identifiers and addresses while
    // retaining counters, link status, spool figures and receiver uptime.
    uint8_t report[27 + NH_WIRE_SIZE] = {1,1};
    report[24] = NH_TAG;
    gnf1_be16(report + 25, NH_WIRE_SIZE);
    nh_report_t network = {.valid = NH_WIFI_IP_VALID | NH_ETH_IP_VALID | NH_DNS_VALID,
                           .bssid = {1,2,3,4,5,6}, .wifi_ipv4 = {192,0,2,8},
                           .dns_ipv4 = {192,0,2,9}, .peer_ipv4 = {192,0,2,10},
                           .max_spool_records = 31};
    assert(nh_encode(report + 27, NH_WIRE_SIZE, &network));
    size_t n = gnf1_encode_telem(rec, 1, GNF1_T_OBSERVER, report, sizeof report);
    assert(apply(SHARING_LIMITED, n) == sizeof report);
    const uint8_t *v = body + 27;
    assert(!memcmp(v+12, (uint8_t[6]){0}, 6) && v[19] == 0);
    assert(!memcmp(v+188, (uint8_t[36]){0}, 36) && gnf1_rd_be32(v+224) == 31);
    assert(apply(WITHHOLD_ENVIRONMENT, n) == sizeof report && !memcmp(body, report, sizeof report));
}

static void malformed(void)
{
    uint8_t b[64] = {0};
    assert(!apply(SHARING_LIMITED, encode_block(b, 60, SBF_NAVIC_RAW | 1 << 13)));
    assert(!apply(SHARING_LIMITED, encode_block(b, 60, 1234)));
    assert(!apply(SHARING_LIMITED, encode_block(b, 56, SBF_NAVIC_RAW)));
    b[14] = 1; b[15] = 20; b[16] = 12;
    b[17] = SBF_MEAS_SCRAMBLED;
    assert(!apply(SHARING_LIMITED, encode_block(b, 40, SBF_MEAS_EPOCH)));
    b[17] = 0; b[39] = 1;
    assert(!apply(SHARING_LIMITED, encode_block(b, 40, SBF_MEAS_EPOCH)));
    uint8_t stale[] = {2,0,2, 0,5,47,30,0,123,0xff,0xe1,13};
    size_t n = gnf1_encode_telem(rec, 1, GNF1_T_RECEPTION, stale, sizeof stale);
    assert(!apply(SHARING_LIMITED, n));
    rec[GNF1_RECORD_HDR] = 99;
    assert(!apply(SHARING_LIMITED, n));
    assert(!apply(0x80, n));
}

static void replay(void)
{
    uint8_t pvt[66] = {1,1};
    size_t n = gnf1_encode_telem(rec, 7, GNF1_T_SOLUTION, pvt, sizeof pvt);
    assert(spool_init(32));
    assert(!spool_append(rec, n) && !spool_try_append(rec, n));
    assert(!spool_set_sharing(0x80) && spool_set_sharing(SHARING_LIMITED));
    assert(!spool_set_sharing(0) && !spool_append(rec, n) && !spool_try_append(rec, n));
    const uint8_t rf[10] = {1,1};
    n = gnf1_encode_telem(rec, 8, GNF1_T_JAMMING, rf, sizeof rf);
    assert(spool_try_append(rec, n) == 1);
    rec[12] = 0x02;
    assert(!spool_append(rec, n));
    rec[12] = GNF1_T_JAMMING;
    assert(spool_append(rec, n) == 2);
    for (int pass = 0; pass < 2; pass++) {
        spool_frame_t frames[3];
        assert(spool_collect(0, frames, 3) == 2);
        for (unsigned i = 0; i < 2; i++) {
            assert(frames[i].seq == i+1 && frames[i].len == n && !memcmp(frames[i].data, rec, n));
            free(frames[i].data);
        }
    }
    uint64_t dropped;
    spool_stats(NULL, &dropped, NULL);
    assert(!dropped);
    spool_delivery_t s;
    now = 119;
    spool_delivery(&s);
    assert(!s.active && s.oldest == 119 && s.ack_age == UINT32_MAX && s.replies == 255);
    spool_gateway_probe(0);
    now = 120;
    spool_ack(1);
    now = 133;
    spool_ack(1); // duplicate does not advance
    spool_delivery(&s);
    assert(s.active == 133 && s.oldest == 133 && s.ack_age == 13);
    assert(!s.replies && s.probe_age == 14 && s.queued == 1);
    for (int i = 0; i < 32; i++) assert(spool_append(rec, n));
    spool_delivery(&s);
    assert(s.active_drops == 1 && s.dropped == 1 && !s.oldest && s.peak == 133);
    now = 134;
    spool_ack(34);
    now = 150;
    spool_delivery(&s);
    assert(!s.active && s.last_duration == 134 && s.last_drops == 1 && s.end_age == 16);
    assert(s.ack_age == 16 && !s.queued && !s.used);
    assert(spool_append(rec, n));
    now = 300;
    spool_ack(35); // no intermediate poll
    spool_delivery(&s);
    assert(s.last_duration == 150 && !s.last_drops && !s.end_age && s.peak == 150);
}

int main(void)
{
    for (unsigned mask = 0; mask <= WITHHOLD_ALL; mask++) {
        memset(&filter, 0, sizeof filter);
        ubx(mask);
        sbf(mask);
        details(mask);
    }
    diagnostics();
    malformed();
    replay();
    puts("Collector sharing, all 128 choices, boot and replay PASS");
}
