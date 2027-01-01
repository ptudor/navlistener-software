#include "netcfg_prov_payload.h"

#include <assert.h>
#include <stdio.h>
#include <string.h>

static size_t request(uint8_t *out, size_t cap, unsigned port,
                      const char *host, const char *station, const char *token)
{
    size_t hl = strlen(host), sl = strlen(station), tl = strlen(token);
    size_t size = 10 + hl + sl + tl;
    assert(size <= cap && hl <= 255 && sl <= 255 && tl <= 255);
    memcpy(out, "NVF1", 4);
    out[4] = 0;
    out[5] = (uint8_t)(port >> 8);
    out[6] = (uint8_t)port;
    out[7] = (uint8_t)hl;
    out[8] = (uint8_t)sl;
    out[9] = (uint8_t)tl;
    memcpy(out + 10, host, hl);
    memcpy(out + 10 + hl, station, sl);
    memcpy(out + 10 + hl + sl, token, tl);
    return size;
}

static void test_resume(void)
{
    netcfg_t saved = {.host = "collector.example", .port = 5580, .station = "roof",
                      .token = "enrollment-token", .withhold = 25};
    saved.tunnel.private_key[0] = 0xfe;
    const uint64_t generation = UINT64_C(0x0102030405060708);
    const uint8_t header[] = {'N', 'V', 'E', '1', 1, 2, 3, 4, 5, 6, 7, 8, 25, 0x15, 0xcc, 17, 4};
    const char fields[] = "collector.exampleroof";
    uint8_t info[NETCFG_PROV_ENROLLMENT_MAX];
    assert(netcfg_prov_encode_enrollment(info, &saved, 0) == 12);
    assert(!memcmp(info, "NVE1\0\0\0\0\0\0\0\0", 12));
    assert(netcfg_prov_encode_enrollment(info, &saved, generation) == sizeof header + sizeof fields - 1);
    assert(!memcmp(info, header, sizeof header));
    assert(!memcmp(info + sizeof header, fields, sizeof fields - 1));
    uint8_t data[256] = {'N', 'V', 'F', '3', 0x7f, 1, 2, 3, 4, 5, 6, 7, 8};
    netcfg_t out;
    for (size_t n = 0; n <= 14; n++)
        assert(netcfg_prov_config(data, n, &saved, generation, &out, NULL, 0) == (n == 13));
    assert(!netcfg_prov_config(data, 13, &saved, 0, &out, NULL, 0));
    assert(!netcfg_prov_config(data, 13, &saved, generation + 1, &out, NULL, 0));
    netcfg_t invalid = saved;
    memset(invalid.host, 'x', sizeof invalid.host);
    assert(!netcfg_prov_encode_enrollment(info, &invalid, generation));
    assert(!netcfg_prov_config(data, 13, &invalid, generation, &out, NULL, 0));
    saved.wifi_ssid[0] = 'x';
    assert(!netcfg_prov_encode_enrollment(info, &saved, generation));
    assert(!netcfg_prov_config(data, 13, &saved, generation, &out, NULL, 0));
    saved.wifi_ssid[0] = 0;
    data[4] = 0x80;
    assert(!netcfg_prov_config(data, 13, &saved, generation, &out, NULL, 0));
    data[4] = 0x7f;
    assert(netcfg_prov_config(data, 13, &saved, generation, &out, NULL, 0));
    assert(!strcmp(saved.token, out.token) && !strcmp(out.station, "roof") &&
           out.tunnel.private_key[0] == 0xfe && out.withhold == 0x7f);
    size_t size = request(data, sizeof data, saved.port, saved.host, saved.station, saved.token);
    assert(netcfg_prov_config(data, size, &saved, generation, &out, NULL, 0));
    assert(out.tunnel.private_key[0] == 0xfe);
    data[size - 1] = 'X';
    assert(!netcfg_prov_config(data, size, &saved, generation, &out, NULL, 0));
    assert(netcfg_prov_config(data, size, &saved, 0, &out, NULL, 0));
    size = request(data, sizeof data, saved.port, saved.host, saved.station, "");
    assert(!netcfg_prov_config(data, size, &saved, generation, &out, NULL, 0));
    assert(!netcfg_prov_config(data, size, &saved, 0, &out, NULL, 0));
    netcfg_set_board((netcfg_board_t){.observer = "board-0003-00"});
    assert(!netcfg_prov_encode_enrollment(info, &saved, generation));
    saved.station[0] = 0;
    assert(netcfg_prov_encode_enrollment(info, &saved, generation) == 34 && !info[16]);
    netcfg_set_board((netcfg_board_t){0});
}

int main(void)
{
    test_resume();
    uint8_t data[256];
    size_t size = request(data, sizeof data, 5580,
                          "collector.example", "roof", "enrollment-token");
    netcfg_t config;
    char reason[NETCFG_ERR_CAP];
    assert(netcfg_prov_decode(data, size, &config, reason, sizeof reason));
    assert(!strcmp(config.host, "collector.example") && config.port == 5580);
    assert(!strcmp(config.station, "roof") && !strcmp(config.token, "enrollment-token"));
    assert(!config.wifi_ssid[0] && !config.wifi_pass[0] && !config.insecure);

    assert(config.withhold == NETCFG_KEEP_SHARING);
    data[3] = '2';
    for (unsigned mask = 0; mask < 256; mask++) {
        data[4] = mask;
        assert(netcfg_prov_decode(data, size, &config, reason, sizeof reason) == (mask <= WITHHOLD_ALL));
        if (mask <= WITHHOLD_ALL) assert(config.withhold == mask);
    }
    data[3] = '1';
    data[4] = 0;
    // Every truncated prefix is rejected; the handler cannot accept a frame
    // whose length bytes refer beyond the encrypted BLE message.
    for (size_t n = 0; n < size; n++)
        assert(!netcfg_prov_decode(data, n, &config, reason, sizeof reason));

    uint8_t saved;
    saved = data[0]; data[0] = 'X';
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason)); data[0] = saved;
    saved = data[4]; data[4] = 1;
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason)); data[4] = saved;
    saved = data[7]; data[7]++;
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason)); data[7] = saved;
    saved = data[10]; data[10] = 0;
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason)); data[10] = saved;
    saved = data[10]; data[10] = 0x80;
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason)); data[10] = saved;
    saved = data[5]; data[5] = 0; data[6] = 0;
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason));
    data[5] = saved; data[6] = (uint8_t)5580;

    // Maximum legal field widths fit below the transport's 480-byte Security 2
    // message limit and round-trip without truncation.
    char host[64], station[33], token[129];
    memset(host, 'h', 63); host[63] = 0;
    memset(station, 's', 32); station[32] = 0;
    memset(token, 't', 128); token[128] = 0;
    size = request(data, sizeof data, 65535, host, station, token);
    assert(size == 233 && netcfg_prov_decode(data, size, &config, reason, sizeof reason));
    assert(strlen(config.host) == 63 && strlen(config.station) == 32 &&
           strlen(config.token) == 128 && config.port == 65535);

    // An uncommissioned board needs the operator's station id. A commissioned one names
    // itself: the app sends an empty station, and a typed one is refused rather than stored.
    size = request(data, sizeof data, 5580, "collector.example", "", "enrollment-token");
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason));
    assert(strstr(reason, "station") && !config.token[0]);
    netcfg_board_t board = {0};
    snprintf(board.observer, sizeof board.observer, "%s", "board-0003-00112233445566778899aabbccddeeff");
    netcfg_set_board(board);
    assert(netcfg_prov_decode(data, size, &config, reason, sizeof reason));
    assert(!config.station[0] && !strcmp(config.token, "enrollment-token"));
    size = request(data, sizeof data, 5580, "collector.example", "roof", "enrollment-token");
    assert(!netcfg_prov_decode(data, size, &config, reason, sizeof reason));
    assert(strstr(reason, "station") && !config.token[0] && !config.station[0]);
    netcfg_set_board((netcfg_board_t){0});

    uint8_t response[NETCFG_PROV_RESPONSE_SIZE];
    for (int status = NETCFG_PROV_WAITING_FOR_WIFI;
         status <= NETCFG_PROV_SAVED_RESTART_REQUIRED; status++) {
        netcfg_prov_encode_response(response, (netcfg_prov_status_t)status);
        assert(!memcmp(response, "NVR1", 4) && response[4] == status);
    }

    // nav-identity: exactly "NVI1" asks; the answer carries the commissioned name, or an
    // empty one from a board that must be given a station id.
    assert(netcfg_prov_identity_request((const uint8_t *)"NVI1", 4));
    assert(!netcfg_prov_identity_request((const uint8_t *)"NVI1", 3) &&
           !netcfg_prov_identity_request((const uint8_t *)"NVI1x", 5) &&
           !netcfg_prov_identity_request((const uint8_t *)"NVI2", 4) &&
           !netcfg_prov_identity_request(NULL, 4));
    uint8_t identity[NETCFG_PROV_IDENTITY_MAX];
    const char *observer = "board-0003-00112233445566778899aabbccddeeff";
    size = netcfg_prov_encode_identity(identity, observer);
    assert(size == 5 + strlen(observer) && !memcmp(identity, "NVI1", 4) &&
           identity[4] == strlen(observer) && !memcmp(identity + 5, observer, strlen(observer)));
    assert(netcfg_prov_encode_identity(identity, "") == 5 && identity[4] == 0);
    char longest[NVF_BOARD_OBSERVER_SIZE + 1];
    memset(longest, 'b', sizeof longest - 1); longest[sizeof longest - 1] = 0;
    assert(!netcfg_prov_encode_identity(identity, longest));
    longest[NVF_BOARD_OBSERVER_SIZE - 1] = 0;
    assert(netcfg_prov_encode_identity(identity, longest) == NETCFG_PROV_IDENTITY_MAX);
    assert(!netcfg_prov_encode_identity(identity, "board\n") && !netcfg_prov_encode_identity(identity, NULL));

    puts("netcfg BLE payload: bounds, truncation, text, port, maxima, commissioned station, identity, and responses PASS");
    return 0;
}
