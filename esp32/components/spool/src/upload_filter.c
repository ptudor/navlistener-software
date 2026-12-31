#include "upload_filter.h"
#include "sbf.h"
#include "../../../../common/network_health.h"
#include "../../../../common/receiver_solution.h"
#include "../../../../common/reception_data.h"
#include <string.h>

#define SKY_FIELDS (WITHHOLD_GEOMETRY | WITHHOLD_RESIDUALS | WITHHOLD_CN0)
#define SKY_SBF 0x80
#define RAW_FIELDS (WITHHOLD_PSEUDORANGE | WITHHOLD_PHASE | WITHHOLD_CN0)

static uint16_t be16(const uint8_t *p) { return (uint16_t)(p[0] << 8 | p[1]); }

// Keep clock and status when the receiver's position block is private.
static size_t solution(uint8_t *out, uint8_t mask, const uint8_t *b, size_t n)
{
    if (n < 2 || (b[0] != RS_VERSION && b[0] != RS_VERSION_TIME) || !b[1] || b[1] > 7) return 0;
    size_t expected = 2 + (b[0] == RS_VERSION_TIME) + ((b[1] & RS_HAS_PVT) ? RS_PVT_LEN : 0) +
        ((b[1] & RS_HAS_CLOCK) ? RS_CLOCK_LEN : 0) + ((b[1] & RS_HAS_STATUS) ? RS_STATUS_LEN : 0);
    if (expected != n) return 0;
    if ((mask & WITHHOLD_POSITION) && (b[1] & RS_HAS_PVT)) {
        if (b[1] == RS_HAS_PVT) return 0;
        out[0] = b[0];
        out[1] = b[1] & ~RS_HAS_PVT;
        memcpy(out + 2, b + 2 + RS_PVT_LEN, n - 2 - RS_PVT_LEN);
        return n - RS_PVT_LEN;
    }
    memcpy(out, b, n);
    return n;
}

// ReceptionData v3 physically omits disabled columns. Each row starts
// with the system and satellite. Only NAV-SAT has a quality/used byte.
static size_t sky_row(uint8_t *out, uint8_t flags, const uint8_t *row)
{
    size_t n = 0;
    out[n++] = row[0];
    out[n++] = row[1];
    if (!(flags & SKY_SBF)) out[n++] = row[8];
    if (!(flags & WITHHOLD_CN0)) out[n++] = row[2];
    if (!(flags & WITHHOLD_GEOMETRY)) {
        memcpy(out + n, row + 3, 3);
        n += 3;
    }
    if (!(flags & WITHHOLD_RESIDUALS)) {
        memcpy(out + n, row + 6, 2);
        n += 2;
    }
    return n;
}

static size_t reception(uint8_t *out, uint8_t mask, const uint8_t *b, size_t n)
{
    if (n < 3 || b[0] != RD_VERSION || be16(b + 1) > RD_MAX_SATS ||
        n != 3u + RD_ENTRY_LEN * be16(b + 1)) return 0;
    uint8_t flags = mask & SKY_FIELDS;
    if (!flags) {
        memcpy(out, b, n);
        return n;
    }
    if (flags == SKY_FIELDS) return 0;
    out[0] = 3;
    out[1] = flags;
    size_t used = 4;
    unsigned count = 0;
    for (size_t off = 3; off < n; off += RD_ENTRY_LEN) {
        const uint8_t *row = b + off;
        if ((flags & WITHHOLD_CN0) && !row[2]) continue;
        used += sky_row(out + used, flags, row);
        count++;
    }
    gnf1_be16(out + 2, count);
    return used;
}

static void direction(const sbf_sat_t *sat, void *ctx)
{
    upload_filter_t *f = ctx;
    if (sat->azimuth >= 36000 || sat->elevation < -9000 || sat->elevation > 9000) return;
    f->azimuth[sat->svid] = ((sat->azimuth + 50) / 100) % 360;
    int el = sat->elevation;
    f->elevation[sat->svid] = (el + (el < 0 ? -50 : 50)) / 100;
}

static void measurement(const sbf_meas_t *sig, void *ctx)
{
    upload_filter_t *f = ctx;
    if (sig->antenna || !sig->code_valid) return;
    int cn0 = sbf_cn0_centi_dbhz(sig->cn0, sig->signal);
    if (cn0 < 100) return;
    int rounded = (cn0 + 50) / 100;
    if (rounded > f->strength[sig->svid]) f->strength[sig->svid] = rounded;
}

// MeasEpoch packs ranges, phase offsets and C/N0 together. Rebuild a
// display sample from positively tracked signals only. Never send a
// modified block under a native block ID or copy its padding.
static size_t sbf_sky(upload_filter_t *f, uint8_t mask, const uint8_t *b, size_t n)
{
    if (sbf_revision(b) > 1 || sbf_tow(b) >= 604800000 || sbf_wnc(b) == SBF_WNC_UNKNOWN) return 0;
    uint64_t epoch = sbf_wnc(b) * 604800000ULL + sbf_tow(b);
    if (sbf_number(b) == SBF_SAT_VISIBILITY) {
        if (mask & WITHHOLD_GEOMETRY) return 0;
        memset(f->elevation, 127, sizeof f->elevation);
        memset(f->azimuth, 0xff, sizeof f->azimuth);
        f->have_visibility = sbf_sat_visibility(b, n, direction, f);
        f->visibility_ms = epoch;
        return 0;
    }
    if ((mask & WITHHOLD_GEOMETRY) && (mask & WITHHOLD_CN0)) return 0;
    memset(f->strength, 0, sizeof f->strength);
    uint8_t common;
    if (!sbf_meas_epoch(b, n, &common, measurement, f) || (common & SBF_MEAS_SCRAMBLED)) return 0;
    bool aligned = f->have_visibility && epoch <= f->visibility_ms + 5000 && f->visibility_ms <= epoch + 5000;
    uint8_t *out = f->record + GNF1_RECORD_HDR;
    out[0] = 3;
    out[1] = SKY_SBF | WITHHOLD_RESIDUALS | (mask & SKY_FIELDS);
    size_t used = 4;
    unsigned count = 0;
    for (unsigned id = 1; id < 256 && count < RD_MAX_SATS; id++) {
        uint8_t row[RD_ENTRY_LEN] = {0};
        if (!f->strength[id] || !sbf_svid(id, row, row + 1)) continue;
        row[2] = f->strength[id];
        row[3] = aligned ? (uint8_t)f->elevation[id] : 127;
        gnf1_be16(row + 4, aligned ? f->azimuth[id] : UINT16_MAX);
        used += sky_row(out + used, out[1], row);
        count++;
    }
    gnf1_be16(out + 2, count);
    f->record[12] = GNF1_T_RECEPTION;
    return used;
}

static bool native_block(const uint8_t *b, size_t n, uint8_t mask)
{
    unsigned rev = sbf_revision(b);
    switch (sbf_number(b)) {
    case SBF_PVT_GEODETIC: return !(mask & WITHHOLD_POSITION) && rev <= 3 && n >= 88;
    case SBF_RECEIVER_TIME: return !rev && n == 24;
    case SBF_RECEIVER_STATUS: return rev <= 2 && n >= 32;
    case SBF_RF_STATUS: return !rev && n >= 20;
    case SBF_SAT_VISIBILITY: return !(mask & WITHHOLD_GEOMETRY) && rev <= 1 && n >= 16;
    case SBF_MEAS_EPOCH: return !(mask & RAW_FIELDS) && rev <= 1 && sbf_meas_epoch(b, n, NULL, NULL, NULL);
    case SBF_GPS_RAW_CA: case SBF_GPS_RAW_L2C: case SBF_GPS_RAW_L5:
    case SBF_QZS_RAW_L1CA: case SBF_QZS_RAW_L2C: case SBF_QZS_RAW_L5:
    case SBF_NAVIC_RAW: case SBF_BDS_RAW: return !rev && n == 60;
    case SBF_GAL_RAW_FNAV: case SBF_GAL_RAW_INAV: case SBF_GEO_RAW_L1:
    case SBF_QZS_RAW_L1S: return !rev && n == 52;
    case SBF_GLO_RAW_CA: return !rev && n == 32;
    case SBF_BDS_RAW_B1C: return !rev && n == 248;
    case SBF_BDS_RAW_B2A: return !rev && n == 92;
    case SBF_QZS_RAW_L6D: case SBF_QZS_RAW_L6E: return !rev && n == 272;
    default: return false; // includes ReceiverSetup, ChannelStatus and MeasExtra
    }
}

// ObserverDetails comprises independent, bounded TLVs. A new tag requires
// review before any restricted configuration exports it.
static size_t observer(uint8_t *out, uint8_t mask, const uint8_t *b, size_t n)
{
    if (n < 24 || b[0] != 1) return 0;
    memcpy(out, b, 24);
    size_t used = 24;
    bool board = false;
    for (size_t off = 24; off < n;) {
        if (n - off < 3) return 0;
        unsigned tag = b[off];
        size_t size = be16(b + off + 1);
        const uint8_t *tlv = b + off;
        off += 3;
        if (!size || size > n - off) return 0;
        off += size;
        switch (tag) {
        case 1: case 10: case 11: case 12: case 13: case 14: case 15:
        case 24: case 25: case 26:
            if (mask & WITHHOLD_ENVIRONMENT) continue;
            break;
        case 20: case 21:
            if (mask & WITHHOLD_CN0) continue;
            break;
        case NH_TAG:
            if (size != NH_WIRE_SIZE || tlv[3] != 1) return 0;
            break;
        case 7: board = true; break;
        case 2: case 3: case 4: case 5: case 6: case 8: case 9: case 16:
        case 17: case 18: case 19: case 23: case 27: case 28: case 29:
            break;
        case 30: continue; // only the installed setting may supply this tag
        case 31: // Reset evidence only. Review future layouts before restricted upload.
            if (mask && (size != 11 || tlv[3] != 1)) continue;
            break;
        default:
            if (mask) continue;
            break;
        }
        memcpy(out + used, tlv, 3 + size);
        if (tag == NH_TAG && (mask & WITHHOLD_POSITION)) {
            uint8_t *network = out + used + 3;
            memset(network + 12, 0, 6); // BSSID
            network[19] &= ~(NH_WIFI_IP_VALID | NH_ETH_IP_VALID | NH_DNS_VALID);
            memset(network + 188, 0, 36); // local addresses, resolvers and peer
        }
        used += 3 + size;
    }
    if (board && used + 5 <= GNF1_MAX_RAW) {
        const uint8_t policy[] = {30, 0, 2, 1, mask};
        memcpy(out + used, policy, sizeof policy);
        used += sizeof policy;
    }
    return used == 24 ? 0 : used;
}

static bool rf_status(const uint8_t *b, size_t n)
{
    if (n < 2) return false;
    if (b[0] == 1) return n == 2u + 8u * b[1];
    if (b[0] != 2) return false;
    switch (b[1]) {
    case 2: case 3: return n >= 4 && n == 4u + 4u * b[3];
    case 0x10: return n >= 10 && n == 10u + 8u * b[3];
    case 0x31: return n == 276;
    case 0x51: return n == 3;
    default: return false;
    }
}

size_t upload_filter(upload_filter_t *f, uint8_t mask, const uint8_t **record, size_t length)
{
    if (!f || !record || !*record || mask > WITHHOLD_ALL) return 0;
    if (!mask && (length <= GNF1_RECORD_HDR || (*record)[12] != GNF1_T_OBSERVER)) return length;
    if (length <= GNF1_RECORD_HDR) return 0;
    const uint8_t *r = *record, *b = r + GNF1_RECORD_HDR;
    size_t n = length - GNF1_RECORD_HDR;
    if (r[12] != GNF1_T_SBF_BLOCK && n > GNF1_MAX_RAW) return 0;
    if (r[12] == 0 || (r[12] >= 0x10 && r[12] < 0x80)) {
        if (!r[9] || n % 4 || gnf1_frame_type(r[8], r[10]) != r[12]) return 0;
        if (!r[12] && !(r[8] == 7 && !r[10] && n == 40)) return 0;
        return length;
    }
    if (r[8] || r[9] || r[10] || r[11]) return 0;
    memcpy(f->record, r, GNF1_RECORD_HDR);
    uint8_t *out = f->record + GNF1_RECORD_HDR;
    size_t used;
    switch (r[12]) {
    case GNF1_T_SBF_BLOCK:
        // The receiver reader has already checked the CRC.
        if (n < 16 || n > SBF_MAX_BLOCK || n % 4 || b[0] != '$' || b[1] != '@' || sbf_u16(b + 6) != n) return 0;
        if ((mask & RAW_FIELDS) && (sbf_number(b) == SBF_MEAS_EPOCH || sbf_number(b) == SBF_SAT_VISIBILITY))
            used = sbf_sky(f, mask, b, n);
        else return native_block(b, n, mask) ? length : 0;
        break;
    case GNF1_T_JAMMING: return rf_status(b, n) ? length : 0;
    case GNF1_T_RECEPTION: used = reception(out, mask, b, n); break;
    case GNF1_T_OBSERVER: used = observer(out, mask, b, n); break;
    case GNF1_T_SOLUTION: used = solution(out, mask, b, n); break;
    default: return 0;
    }
    if (!used) return 0;
    *record = f->record;
    return GNF1_RECORD_HDR + used;
}
