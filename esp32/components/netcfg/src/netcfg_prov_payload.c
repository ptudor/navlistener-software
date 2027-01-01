#include "netcfg_prov_payload.h"

#include <stdio.h>
#include <string.h>

#define REQUEST_HEADER_SIZE 10

static bool fail(char *error, size_t cap, const char *message)
{
    if (error && cap) snprintf(error, cap, "%s", message);
    return false;
}

static bool printable(const uint8_t *data, size_t size)
{
    for (size_t i = 0; i < size; i++)
        if (data[i] < 0x20 || data[i] > 0x7e) return false;
    return true;
}

bool netcfg_prov_decode(const uint8_t *data, size_t size, netcfg_t *out,
                        char *error, size_t error_cap)
{
    if (!data || !out) return fail(error, error_cap, "missing request");
    memset(out, 0, sizeof *out);
    if (size < REQUEST_HEADER_SIZE || (memcmp(data, "NVF1", 4) && memcmp(data, "NVF2", 4)))
        return fail(error, error_cap, "bad request header");
    bool sharing = data[3] == '2';
    if (data[4] > (sharing ? WITHHOLD_ALL : 0)) return fail(error, error_cap, "unsupported flags");

    const unsigned port = (unsigned)data[5] << 8 | data[6];
    const size_t host_len = data[7];
    const size_t station_len = data[8];
    const size_t token_len = data[9];
    // An empty station is how the app provisions a commissioned board, which names itself;
    // whether this board may take one is decided below, not by the framing.
    if (!host_len || host_len >= sizeof out->host ||
        station_len >= sizeof out->station ||
        !token_len || token_len >= sizeof out->token)
        return fail(error, error_cap, "invalid field length");
    if (size != REQUEST_HEADER_SIZE + host_len + station_len + token_len)
        return fail(error, error_cap, "request length mismatch");

    const uint8_t *host = data + REQUEST_HEADER_SIZE;
    const uint8_t *station = host + host_len;
    const uint8_t *token = station + station_len;
    if (!printable(host, host_len) || !printable(station, station_len) ||
        !printable(token, token_len))
        return fail(error, error_cap, "fields must be printable ASCII");

    memcpy(out->host, host, host_len);
    memcpy(out->station, station, station_len);
    memcpy(out->token, token, token_len);
    out->port = (int)port;
    out->insecure = false;
    out->withhold = sharing ? data[4] : NETCFG_KEEP_SHARING;

    if (!netcfg_station_input_ok(out->station, error, error_cap)) {
        memset(out, 0, sizeof *out);
        return false;
    }
    // Reuse the same completeness rule as the browser and boot paths. A local
    // placeholder isolates validation of the three app fields from Wi-Fi,
    // which arrives through the standard provisioning endpoint.
    netcfg_t complete = *out;
    snprintf(complete.wifi_ssid, sizeof complete.wifi_ssid, "pending");
    if (!netcfg_validate(&complete, error, error_cap)) {
        memset(out, 0, sizeof *out);
        return false;
    }
    return true;
}

void netcfg_prov_encode_response(uint8_t out[NETCFG_PROV_RESPONSE_SIZE],
                                 netcfg_prov_status_t status)
{
    memcpy(out, "NVR1", 4);
    out[4] = (uint8_t)status;
}

static bool reusable(const netcfg_t *saved)
{
    return saved && !saved->insecure && !saved->wifi_ssid[0] && !saved->wifi_pass[0] &&
           saved->withhold <= WITHHOLD_ALL &&
           memchr(saved->host, 0, sizeof saved->host) &&
           memchr(saved->station, 0, sizeof saved->station) &&
           memchr(saved->token, 0, sizeof saved->token) &&
           netcfg_station_input_ok(saved->station, NULL, 0) &&
           netcfg_validate_uplink(saved, true, NULL, 0);
}

size_t netcfg_prov_encode_enrollment(uint8_t out[NETCFG_PROV_ENROLLMENT_MAX],
                                     const netcfg_t *saved, uint64_t generation)
{
    if (!out) return 0;
    memcpy(out, "NVE1", 4);
    for (unsigned i = 0; i < 8; i++) out[4 + i] = (uint8_t)(generation >> (56 - 8 * i));
    if (!generation) return 12;
    if (!reusable(saved)) return 0;
    size_t h = strlen(saved->host), s = strlen(saved->station);
    if (17 + h + s > NETCFG_PROV_ENROLLMENT_MAX ||
        !printable((const uint8_t *)saved->host, h) ||
        !printable((const uint8_t *)saved->station, s)) return 0;
    out[12] = saved->withhold;
    out[13] = (uint8_t)(saved->port >> 8);
    out[14] = (uint8_t)saved->port;
    out[15] = (uint8_t)h;
    out[16] = (uint8_t)s;
    memcpy(out + 17, saved->host, h);
    memcpy(out + 17 + h, saved->station, s);
    return 17 + h + s;
}

bool netcfg_prov_config(const uint8_t *data, size_t size, const netcfg_t *saved,
                        uint64_t generation, netcfg_t *out, char *error, size_t error_cap)
{
    if (!out || !data) return false;
    if (generation && !reusable(saved)) return fail(error, error_cap, "invalid enrollment");
    if (size >= 4 && !memcmp(data, "NVF3", 4)) {
        if (!generation || size != 13 || data[4] > WITHHOLD_ALL)
            return fail(error, error_cap, "invalid resume request");
        uint64_t expected = 0;
        for (unsigned i = 5; i < 13; i++) expected = (expected << 8) | data[i];
        if (expected != generation) return fail(error, error_cap, "enrollment changed");
        *out = *saved;
        out->withhold = data[4];
        return true;
    }
    if (!netcfg_prov_decode(data, size, out, error, error_cap)) return false;
    if (generation) {
        if (saved->port != out->port || strcmp(saved->host, out->host) ||
            strcmp(saved->station, out->station) || strcmp(saved->token, out->token))
            return fail(error, error_cap, "enrollment mismatch");
        out->tunnel = saved->tunnel;
    }
    return true;
}

bool netcfg_prov_identity_request(const uint8_t *data, size_t size)
{
    return data && size == 4 && !memcmp(data, "NVI1", 4);
}

size_t netcfg_prov_encode_identity(uint8_t out[NETCFG_PROV_IDENTITY_MAX], const char *observer)
{
    if (!out || !observer) return 0;
    size_t n = 0;
    while (n < NVF_BOARD_OBSERVER_SIZE && observer[n]) n++;
    if (n >= NVF_BOARD_OBSERVER_SIZE || !printable((const uint8_t *)observer, n)) return 0;
    memcpy(out, "NVI1", 4);
    out[4] = (uint8_t)n;
    memcpy(out + 5, observer, n);
    return 5 + n;
}
