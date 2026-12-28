// One NVS blob is the configuration transaction, including the reset marker.
// ESP-IDF 6.0 NVS writes the alternate blob chunk generation, publishes its
// index, then retires the old index. Reboot recovery resolves duplicate indices.
// nvs_commit is NOT a rollback boundary: even a failed set/commit can leave the
// complete new blob durable. Never split credentials across independently set keys.
#include "netcfg.h"
#include "nvs.h"
#include "sdkconfig.h"
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/lock.h>

#ifndef CONFIG_NVF_INSECURE
#define CONFIG_NVF_INSECURE 0
#endif
#define NVS_NS "navfeeder"
// Older firmware will reject format 3 instead of reading credentials while
// ignoring restrictions. Unrestricted configurations retain format 2.
#define RECORD_KEY "config_v1"
#define RECORD_V1_SIZE 348
#define RECORD_V2_SIZE 522
#define RECORD_SIZE 523
#define SHARING_OFFSET 518
#define TUNNEL_OFFSET 344 // after the format-1 fields; 174 bytes, then the CRC
static _lock_t storage_lock;
static uint64_t loaded_generation;
static uint8_t setup_withhold = SHARING_DEFAULT;

uint8_t netcfg_setup_withhold(void)
{
    _lock_acquire(&storage_lock);
    uint8_t mask = setup_withhold;
    _lock_release(&storage_lock);
    return mask;
}

uint64_t netcfg_loaded_generation(void)
{
    _lock_acquire(&storage_lock);
    uint64_t generation = loaded_generation;
    _lock_release(&storage_lock);
    return generation;
}

#define MIRROR_KEY "mirror_v1"
typedef struct {
    uint64_t generation;
    char setting[NETCFG_MIRROR_CAP];
} permission_t;

bool netcfg_mirror_load(uint64_t generation, char setting[NETCFG_MIRROR_CAP])
{
    _lock_acquire(&storage_lock);
    nvs_handle_t h;
    bool valid = false;
    if (generation && generation == loaded_generation && nvs_open(NVS_NS, NVS_READONLY, &h) == ESP_OK) {
        permission_t p;
        size_t size = sizeof p;
        valid = nvs_get_blob(h, MIRROR_KEY, &p, &size) == ESP_OK && size == sizeof p &&
                p.generation == generation && memchr(p.setting, 0, sizeof p.setting);
        if (valid) memcpy(setting, p.setting, sizeof p.setting);
        nvs_close(h);
    }
    _lock_release(&storage_lock);
    return valid;
}

static esp_err_t revoke_mirror(nvs_handle_t h)
{
    esp_err_t err = nvs_erase_key(h, MIRROR_KEY);
    return err == ESP_ERR_NVS_NOT_FOUND ? ESP_OK : err;
}

esp_err_t netcfg_mirror_save(uint64_t generation, const char *setting)
{
    if (setting && strlen(setting) >= NETCFG_MIRROR_CAP) return ESP_ERR_INVALID_ARG;
    _lock_acquire(&storage_lock);
    nvs_handle_t h;
    esp_err_t err = ESP_ERR_INVALID_STATE;
    if (!setting || (generation && generation == loaded_generation)) {
        err = nvs_open(NVS_NS, NVS_READWRITE_PURGE, &h);
        if (err == ESP_OK) {
            if (setting) {
                permission_t p = {.generation = generation};
                strcpy(p.setting, setting);
                err = nvs_set_blob(h, MIRROR_KEY, &p, sizeof p);
            } else err = revoke_mirror(h);
            if (err == ESP_OK) err = nvs_commit(h);
            nvs_close(h);
        }
    }
    _lock_release(&storage_lock);
    return err;
}

static uint64_t get_le(const uint8_t *p, size_t n)
{
    uint64_t v = 0;
    for (size_t i = 0; i < n; i++) v |= (uint64_t)p[i] << (8 * i);
    return v;
}
static void put_le(uint8_t *p, uint64_t v, size_t n)
{
    for (size_t i = 0; i < n; i++) p[i] = (uint8_t)(v >> (8 * i));
}
static uint32_t record_crc(const uint8_t *p, size_t n)
{
    uint32_t crc = UINT32_MAX;
    for (size_t i = 0; i < n; i++) {
        crc ^= p[i];
        for (int j = 0; j < 8; j++) crc = (crc >> 1) ^ (0xedb88320u & (0u - (crc & 1u)));
    }
    return ~crc;
}
static bool terminated(const netcfg_t *c)
{
    return c && memchr(c->wifi_ssid, 0, sizeof c->wifi_ssid) &&
        memchr(c->wifi_pass, 0, sizeof c->wifi_pass) && memchr(c->host, 0, sizeof c->host) &&
        memchr(c->token, 0, sizeof c->token) && memchr(c->station, 0, sizeof c->station) &&
        memchr(c->tunnel.endpoint_host, 0, sizeof c->tunnel.endpoint_host);
}
// The format-2 tail: flags, three 32-byte keys, the endpoint, the two tunnel addresses.
// A disabled profile is written as zeros so no key material outlives the provisioning
// that removed it.
static void encode_tunnel(uint8_t *p, const netcfg_tunnel_t *t)
{
    if (!t->enabled) return;
    p[0] = 1;
    memcpy(p + 1, t->private_key, 32);
    memcpy(p + 33, t->peer_public_key, 32);
    memcpy(p + 65, t->preshared_key, 32);
    memcpy(p + 97, t->endpoint_host, strnlen(t->endpoint_host, sizeof t->endpoint_host));
    put_le(p + 161, (uint64_t)t->endpoint_port, 2);
    memcpy(p + 163, t->address, 4);
    p[167] = (uint8_t)t->prefix;
    memcpy(p + 168, t->collector, 4);
    put_le(p + 172, (uint64_t)t->keepalive, 2);
}
static bool decode_tunnel(const uint8_t *p, netcfg_tunnel_t *t)
{
    if (p[0] > 1) return false;
    t->enabled = p[0];
    memcpy(t->private_key, p + 1, 32);
    memcpy(t->peer_public_key, p + 33, 32);
    memcpy(t->preshared_key, p + 65, 32);
    memcpy(t->endpoint_host, p + 97, sizeof t->endpoint_host);
    t->endpoint_port = (int)get_le(p + 161, 2);
    memcpy(t->address, p + 163, 4);
    t->prefix = p[167];
    memcpy(t->collector, p + 168, 4);
    t->keepalive = (int)get_le(p + 172, 2);
    return true;
}
static size_t encode(uint8_t data[RECORD_SIZE], const netcfg_t *cfg, uint64_t generation, bool reset, uint8_t mask)
{
    memset(data, 0, RECORD_SIZE);
    memcpy(data, "NFC1", 4);
    size_t size = mask ? RECORD_SIZE : RECORD_V2_SIZE;
    put_le(data + 4, mask ? 3 : 2, 2);
    put_le(data + 6, size, 2);
    put_le(data + 8, generation, 8);
    data[16] = reset;
    data[17] = cfg->insecure;
    put_le(data + 18, cfg->port, 2);
    size_t offset = 20;
    // strnlen, not strlen: both callers check terminated(cfg) first, but the
    // encoder must be safe on its own terms — an unterminated field can never
    // read past its own storage into the next one.
#define FIELD(name) do { memcpy(data + offset, cfg->name, strnlen(cfg->name, sizeof cfg->name)); offset += sizeof cfg->name; } while (0)
    FIELD(wifi_ssid); FIELD(wifi_pass); FIELD(host); FIELD(token); FIELD(station);
#undef FIELD
    encode_tunnel(data + TUNNEL_OFFSET, &cfg->tunnel);
    if (mask) data[SHARING_OFFSET] = mask;
    put_le(data + size - 4, record_crc(data, size - 4), 4);
    return size;
}
static esp_err_t read_record(nvs_handle_t h, netcfg_t *out, uint64_t *generation, bool *reset)
{
    uint8_t data[RECORD_SIZE] = {0};
    size_t size = sizeof data;
    esp_err_t rc = nvs_get_blob(h, RECORD_KEY, data, &size);
    if (rc == ESP_ERR_NVS_INVALID_LENGTH) return ESP_ERR_INVALID_STATE;
    if (rc != ESP_OK) return rc;
    // The declared size is a property of the format version, and the blob must match
    // both, so a truncated or foreign-format record can never pass a CRC over the wrong
    // span.
    uint64_t version = size >= 8 ? get_le(data + 4, 2) : 0;
    size_t expect = version == 1 ? RECORD_V1_SIZE : version == 2 ? RECORD_V2_SIZE : version == 3 ? RECORD_SIZE : 0;
    if (!expect || size != expect || memcmp(data, "NFC1", 4) ||
        get_le(data + 6, 2) != expect || get_le(data + 8, 8) == 0 ||
        data[16] > 1 || data[17] > 1 ||
        get_le(data + expect - 4, 4) != record_crc(data, expect - 4)) return ESP_ERR_INVALID_STATE;
    memset(out, 0, sizeof *out);
    out->port = (int)get_le(data + 18, 2);
    out->insecure = data[17];
    size_t offset = 20;
#define FIELD(name) do { memcpy(out->name, data + offset, sizeof out->name); offset += sizeof out->name; } while (0)
    FIELD(wifi_ssid); FIELD(wifi_pass); FIELD(host); FIELD(token); FIELD(station);
#undef FIELD
    if (version >= 2 && !decode_tunnel(data + TUNNEL_OFFSET, &out->tunnel)) return ESP_ERR_INVALID_STATE;
    *generation = get_le(data + 8, 8);
    *reset = data[16];
    if (!terminated(out) || (!*reset && !netcfg_validate(out, NULL, 0))) return ESP_ERR_INVALID_STATE;
    if (*reset) memset(out, 0, sizeof *out);
    if (version == 3) {
        out->withhold = data[SHARING_OFFSET];
        if (!out->withhold || out->withhold > WITHHOLD_ALL) return ESP_ERR_INVALID_STATE;
    }
    return ESP_OK;
}

static void defaults(netcfg_t *out)
{
    memset(out, 0, sizeof *out);
    snprintf(out->wifi_ssid, sizeof out->wifi_ssid, "%s", CONFIG_NVF_WIFI_SSID);
    snprintf(out->wifi_pass, sizeof out->wifi_pass, "%s", CONFIG_NVF_WIFI_PASS);
    snprintf(out->host, sizeof out->host, "%s", CONFIG_NVF_COLLECTOR_HOST);
    out->port = CONFIG_NVF_COLLECTOR_PORT;
    snprintf(out->token, sizeof out->token, "%s", CONFIG_NVF_TOKEN);
    snprintf(out->station, sizeof out->station, "%s", CONFIG_NVF_STATION);
    out->insecure = CONFIG_NVF_INSECURE;
}

// Migration reads the existing effective configuration once. Legacy keys remain
// untouched until a complete new blob is published; once present, that blob is
// authoritative, including reset state. Corrupt/unreadable blobs never fall back
// to stale per-field keys or compiled credentials.
static esp_err_t legacy(nvs_handle_t h, netcfg_t *out)
{
    uint8_t reset = 0;
    esp_err_t rc = nvs_get_u8(h, "reset", &reset);
    if (rc != ESP_OK && rc != ESP_ERR_NVS_NOT_FOUND) return rc;
    if (reset == 1) { memset(out, 0, sizeof *out); return ESP_OK; }
#define READ(call) do { rc = (call); if (rc != ESP_OK && rc != ESP_ERR_NVS_NOT_FOUND) return rc; } while (0)
#define FIELD(key, name) do { size_t cap = sizeof out->name; READ(nvs_get_str(h, key, out->name, &cap)); } while (0)
    FIELD("ssid", wifi_ssid); FIELD("pass", wifi_pass); FIELD("host", host);
    FIELD("token", token); FIELD("station", station);
#undef FIELD
    int32_t port = out->port;
    READ(nvs_get_i32(h, "port", &port));
    out->port = port;
    uint8_t insecure = out->insecure;
    READ(nvs_get_u8(h, "insecure", &insecure));
    if (insecure > 1) return ESP_ERR_INVALID_STATE;
    out->insecure = insecure;
#undef READ
    return ESP_OK;
}

bool netcfg_load(netcfg_t *out, char *err, size_t errcap)
{
    _lock_acquire(&storage_lock);
    loaded_generation = 0;
    defaults(out);
    nvs_handle_t h;
    esp_err_t rc = nvs_open(NVS_NS, NVS_READONLY, &h);
    if (rc == ESP_OK) {
        uint64_t generation;
        bool reset;
        rc = read_record(h, out, &generation, &reset);
        if (rc == ESP_OK && !reset) loaded_generation = generation;
        if (rc == ESP_ERR_NVS_NOT_FOUND) rc = legacy(h, out);
        nvs_close(h);
    } else if (rc == ESP_ERR_NVS_NOT_FOUND) rc = ESP_OK;
    if (rc != ESP_OK) {
        memset(out, 0, sizeof *out);
        if (err && errcap) snprintf(err, errcap, "stored config unreadable");
    }
    bool valid = rc == ESP_OK && netcfg_validate(out, err, errcap);
    if (!valid) loaded_generation = 0;
    if (rc != ESP_OK) setup_withhold = WITHHOLD_ALL;
    else if (valid || out->withhold) setup_withhold = out->withhold;
    else setup_withhold = SHARING_DEFAULT;
    _lock_release(&storage_lock);
    return valid;
}

// NVS marks a replaced or erased value as erased and leaves its bytes in flash until the
// page is recycled. A purging handle overwrites them, so a replaced Wi-Fi password, bearer
// token, or tunnel key cannot be read back from the chip.
static esp_err_t replace(const netcfg_t *cfg, bool reset)
{
    nvs_handle_t h;
    esp_err_t rc = nvs_open(NVS_NS, NVS_READWRITE_PURGE, &h);
    if (rc != ESP_OK) return rc;
    netcfg_t prior;
    uint64_t generation = 0;
    bool prior_reset;
    rc = read_record(h, &prior, &generation, &prior_reset);
    // An explicitly supplied complete replacement or physical reset can repair
    // an invalid versioned record, but never turns a transient read error into
    // permission to write. Unknown future formats fail closed in netcfg_load.
    uint8_t mask = cfg->withhold;
    if (reset || mask == NETCFG_KEEP_SHARING) {
        // No implicit grant on a corrupt record or when an older client
        // re-enrolls a restricted board after a network reset.
        if (rc == ESP_ERR_INVALID_STATE) mask = WITHHOLD_ALL;
        else if (rc == ESP_OK) mask = prior.withhold;
        else mask = SHARING_DEFAULT;
    }
    if (rc == ESP_ERR_NVS_NOT_FOUND || rc == ESP_ERR_INVALID_STATE) { generation = 0; rc = ESP_OK; }
    // A missing or corrupt record restarts the generation counter. Remove
    // any older permission before a generation number can be reused.
    if (rc == ESP_OK && generation == 0) rc = revoke_mirror(h);
    if (rc == ESP_OK && generation == UINT64_MAX) rc = ESP_ERR_INVALID_STATE;
    if (rc == ESP_OK) {
        uint8_t data[RECORD_SIZE];
        size_t size = encode(data, cfg, generation + 1, reset, mask);
        loaded_generation = 0; // even a failed transaction can leave a new record durable
        rc = nvs_set_blob(h, RECORD_KEY, data, size);
        if (rc == ESP_OK) rc = nvs_commit(h);
    }
    nvs_close(h);
    return rc;
}
esp_err_t netcfg_save(const netcfg_t *cfg)
{
    if (!terminated(cfg) || !netcfg_validate(cfg, NULL, 0)) return ESP_ERR_INVALID_ARG;
    _lock_acquire(&storage_lock);
    esp_err_t rc = replace(cfg, false);
    _lock_release(&storage_lock);
    return rc;
}
// Legacy per-field keys predate the atomic record. Once a reset record is
// durable they are unreachable (the blob takes precedence and its reset flag
// suppresses migration), but a physical "erase settings" gesture should not
// leave a bearer token readable in flash either. Neither should the records
// that firmware without a purging handle replaced: nvs_purge_all overwrites
// every value this namespace has already erased. Best effort, after the reset
// is already published: the blob is authoritative, so a failure part-way can
// never produce a mixed configuration, and never changes the reset's result.
static void scrub_retired_values(void)
{
    static const char *const keys[] = {"ssid", "pass", "host", "token", "station", "port", "insecure", "reset"};
    nvs_handle_t h;
    if (nvs_open(NVS_NS, NVS_READWRITE_PURGE, &h) != ESP_OK) return;
    for (size_t i = 0; i < sizeof keys / sizeof keys[0]; i++) (void)nvs_erase_key(h, keys[i]);
    (void)nvs_purge_all(h);
    (void)nvs_commit(h);
    nvs_close(h);
}
esp_err_t netcfg_reset_provisioning(void)
{
    const netcfg_t empty = {0};
    _lock_acquire(&storage_lock);
    esp_err_t rc = replace(&empty, true);
    if (rc == ESP_OK) scrub_retired_values();
    _lock_release(&storage_lock);
    return rc;
}
