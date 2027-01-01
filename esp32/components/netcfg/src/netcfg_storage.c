// One NVS blob is the configuration transaction, including the reset marker.
// ESP-IDF 6.1 NVS writes the alternate blob chunk generation, publishes its
// index, then retires the old index. Reboot recovery resolves duplicate indices.
// nvs_commit is NOT a rollback boundary: even a failed set/commit can leave the
// complete new blob durable. Never split credentials across independently set keys.
#include "netcfg.h"
#include "netcfg_setup.h"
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
#define RECORD_V3_SIZE 523
#define SHARING_OFFSET 518
#define OBSERVER_OFFSET 519
#define RECORD_SIZE (OBSERVER_OFFSET + NVF_BOARD_OBSERVER_SIZE + 4)
// Format 4 is used only while waiting for site Wi-Fi. Bind the retained
// credentials to the commissioning ID (empty on a manually named station).
typedef enum { ACTIVE, RESET, ENROLLED } record_kind_t;
#define TUNNEL_OFFSET 344 // after the format-1 fields; 174 bytes, then the CRC
static _lock_t storage_lock;
static uint64_t loaded_generation;
static bool loaded_unversioned;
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
static size_t encode(uint8_t data[RECORD_SIZE], const netcfg_t *cfg, uint64_t generation, record_kind_t kind, uint8_t mask)
{
    memset(data, 0, RECORD_SIZE);
    memcpy(data, "NFC1", 4);
    size_t size = kind == ENROLLED ? RECORD_SIZE : mask ? RECORD_V3_SIZE : RECORD_V2_SIZE;
    put_le(data + 4, kind == ENROLLED ? 4 : mask ? 3 : 2, 2);
    put_le(data + 6, size, 2);
    put_le(data + 8, generation, 8);
    data[16] = kind;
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
    if (kind == ENROLLED) {
        netcfg_board_t board = netcfg_board();
        memcpy(data + OBSERVER_OFFSET, board.observer, strlen(board.observer));
    }
    put_le(data + size - 4, record_crc(data, size - 4), 4);
    return size;
}
static bool valid_enrollment(const netcfg_t *cfg)
{
    return !cfg->insecure && !cfg->wifi_ssid[0] && !cfg->wifi_pass[0] &&
           (!netcfg_commissioned() || !cfg->station[0]) &&
           netcfg_validate_uplink(cfg, true, NULL, 0);
}

static esp_err_t read_record(nvs_handle_t h, netcfg_t *out, uint64_t *generation, record_kind_t *kind)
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
    size_t expect = version == 1 ? RECORD_V1_SIZE : version == 2 ? RECORD_V2_SIZE :
                    version == 3 ? RECORD_V3_SIZE : version == 4 ? RECORD_SIZE : 0;
    if (!expect || size != expect || memcmp(data, "NFC1", 4) ||
        get_le(data + 6, 2) != expect || get_le(data + 8, 8) == 0 ||
        (version == 4 ? data[16] != ENROLLED : data[16] > RESET) || data[17] > 1 ||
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
    *kind = data[16];
    if (!terminated(out) || (*kind == ACTIVE && !netcfg_validate(out, NULL, 0))) return ESP_ERR_INVALID_STATE;
    if (*kind == RESET) memset(out, 0, sizeof *out);
    if (version >= 3) {
        out->withhold = data[SHARING_OFFSET];
        if ((!out->withhold && version == 3) || out->withhold > WITHHOLD_ALL) return ESP_ERR_INVALID_STATE;
    }
    if (*kind == ENROLLED) {
        netcfg_board_t board = netcfg_board();
        if (strncmp((char *)data + OBSERVER_OFFSET, board.observer, sizeof board.observer) ||
            !valid_enrollment(out)) return ESP_ERR_INVALID_STATE;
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
        record_kind_t kind;
        rc = read_record(h, out, &generation, &kind);
        if (rc == ESP_OK && kind == ACTIVE) loaded_generation = generation;
        if (rc == ESP_OK && kind == ENROLLED) {
            uint8_t mask = out->withhold;
            netcfg_setup_clear(out, sizeof *out);
            out->withhold = mask;
        }
        if (rc == ESP_ERR_NVS_NOT_FOUND) rc = legacy(h, out);
        nvs_close(h);
    } else if (rc == ESP_ERR_NVS_NOT_FOUND) rc = ESP_OK;
    if (rc != ESP_OK) {
        memset(out, 0, sizeof *out);
        if (err && errcap) snprintf(err, errcap, "stored config unreadable");
    }
    bool valid = rc == ESP_OK && netcfg_validate(out, err, errcap);
    loaded_unversioned = valid && !loaded_generation;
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
static esp_err_t replace(const netcfg_t *cfg, record_kind_t kind, uint64_t expected, bool setup)
{
    nvs_handle_t h;
    esp_err_t rc = nvs_open(NVS_NS, NVS_READWRITE_PURGE, &h);
    if (rc != ESP_OK) return rc;
    netcfg_t prior;
    uint64_t generation = 0;
    record_kind_t previous = RESET;
    rc = read_record(h, &prior, &generation, &previous);
    // Serialize a physical reset, a bench installation and a browser save.
    // A delayed POST must not restore a token erased while Wi-Fi was joining.
    if ((setup && (rc == ESP_ERR_INVALID_STATE || (rc == ESP_OK && previous == ACTIVE))) ||
        (rc == ESP_OK && previous == ENROLLED && kind == ACTIVE &&
         (!expected || cfg->insecure || cfg->port != prior.port || strcmp(cfg->host, prior.host) ||
          strcmp(cfg->station, prior.station) || strcmp(cfg->token, prior.token))) ||
        (expected && (rc != ESP_OK || generation != expected ||
                      previous != (kind == ENROLLED ? ACTIVE : ENROLLED))) ||
        (kind == ENROLLED && !expected && rc != ESP_ERR_NVS_NOT_FOUND &&
         (rc != ESP_OK || previous != RESET))) {
        nvs_close(h);
        return ESP_ERR_INVALID_STATE;
    }
    // An explicitly supplied complete replacement or USB service reset can repair
    // an invalid versioned record, but never turns a transient read error into
    // permission to write. Unknown future formats fail closed in netcfg_load.
    uint8_t mask = cfg->withhold;
    if (kind != ACTIVE || mask == NETCFG_KEEP_SHARING) {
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
        size_t size = encode(data, cfg, generation + 1, kind, mask);
        loaded_generation = 0; // even a failed transaction can leave a new record durable
        loaded_unversioned = false;
        rc = nvs_set_blob(h, RECORD_KEY, data, size);
        netcfg_setup_clear(data, sizeof data);
        if (rc == ESP_OK) rc = nvs_commit(h);
    }
    nvs_close(h);
    return rc;
}
static esp_err_t save(const netcfg_t *cfg, uint64_t enrollment, bool setup)
{
    if (!terminated(cfg) || !netcfg_validate(cfg, NULL, 0)) return ESP_ERR_INVALID_ARG;
    _lock_acquire(&storage_lock);
    esp_err_t rc = replace(cfg, ACTIVE, enrollment, setup);
    _lock_release(&storage_lock);
    return rc;
}
esp_err_t netcfg_save(const netcfg_t *cfg)
{
    return save(cfg, 0, false);
}
esp_err_t netcfg_save_portal(const netcfg_t *cfg, uint64_t enrollment)
{
    return save(cfg, enrollment, true);
}
// Legacy per-field keys predate the atomic record. Once a reset record is
// durable they are unreachable (the blob takes precedence and its reset flag
// suppresses migration), but a USB service reset should not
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
static bool confirmed_target(const uint8_t mac[6], const char *confirmation, const char *action)
{
    if (!mac || !confirmation) return false;
    char target[sizeof "000000000000 WIFI-ONLY"];
    int n = snprintf(target, sizeof target, "%02x%02x%02x%02x%02x%02x %s",
                     mac[0], mac[1], mac[2], mac[3], mac[4], mac[5], action);
    return n > 0 && (size_t)n < sizeof target && !strcmp(confirmation, target);
}

esp_err_t netcfg_erase_enrollment(const uint8_t mac[6], const char *confirmation)
{
    if (!confirmed_target(mac, confirmation, "CONFIRM")) return ESP_ERR_INVALID_ARG;
    const netcfg_t empty = {0};
    _lock_acquire(&storage_lock);
    esp_err_t rc = replace(&empty, RESET, 0, false);
    if (rc == ESP_OK) scrub_retired_values();
    _lock_release(&storage_lock);
    return rc;
}

uint64_t netcfg_setup_enrollment(netcfg_t *out)
{
    _lock_acquire(&storage_lock);
    uint64_t generation = 0;
    nvs_handle_t h;
    if (nvs_open(NVS_NS, NVS_READONLY, &h) == ESP_OK) {
        record_kind_t kind;
        if (read_record(h, out, &generation, &kind) != ESP_OK || kind != ENROLLED)
            generation = 0;
        nvs_close(h);
    }
    if (!generation) netcfg_setup_clear(out, sizeof *out);
    _lock_release(&storage_lock);
    return generation;
}

esp_err_t netcfg_enroll(const char *observer, const char *token)
{
    netcfg_t cfg = {.host = NETCFG_COLLECTOR_HOST, .port = NETCFG_COLLECTOR_PORT};
    if (!observer || !netcfg_commissioned() || strcmp(observer, netcfg_board().observer) ||
        !token || !*token || strlen(token) >= sizeof cfg.token) return ESP_ERR_INVALID_ARG;
    for (const char *p = token; *p; ++p)
        if (*p < '!' || *p > '~') return ESP_ERR_INVALID_ARG;
    strcpy(cfg.token, token);
    _lock_acquire(&storage_lock);
    esp_err_t rc = loaded_generation || loaded_unversioned ? ESP_ERR_INVALID_STATE :
                   replace(&cfg, ENROLLED, 0, false);
    _lock_release(&storage_lock);
    netcfg_setup_clear(&cfg, sizeof cfg);
    return rc;
}

static esp_err_t reset_wifi(bool usb)
{
    _lock_acquire(&storage_lock);
    if (!loaded_generation && !loaded_unversioned) {
        // A repeated hold in setup is harmless. USB must not acknowledge a
        // change when the station has no active settings to preserve.
        _lock_release(&storage_lock);
        return usb ? ESP_ERR_INVALID_STATE : ESP_OK;
    }
    nvs_handle_t h;
    esp_err_t rc = nvs_open(NVS_NS, NVS_READONLY, &h);
    if (rc == ESP_OK) {
        netcfg_t cfg = {0};
        record_kind_t kind;
        uint64_t generation = 0;
        rc = read_record(h, &cfg, &generation, &kind);
        if (rc == ESP_ERR_NVS_NOT_FOUND && loaded_unversioned) {
            // Migrate complete legacy keys only. Never retain a bench default.
            rc = legacy(h, &cfg);
            kind = ACTIVE;
        }
        nvs_close(h);
        if (rc == ESP_OK) {
            memset(cfg.wifi_ssid, 0, sizeof cfg.wifi_ssid);
            memset(cfg.wifi_pass, 0, sizeof cfg.wifi_pass);
            // Only the commissioned name is in use on this board.
            if (netcfg_commissioned()) memset(cfg.station, 0, sizeof cfg.station);
            if (kind != ACTIVE || generation != loaded_generation || !valid_enrollment(&cfg))
                rc = ESP_ERR_INVALID_STATE;
            else rc = replace(&cfg, ENROLLED, generation, false);
            if (rc == ESP_OK) scrub_retired_values();
        }
        netcfg_setup_clear(&cfg, sizeof cfg);
    }
    _lock_release(&storage_lock);
    return rc;
}

esp_err_t netcfg_reset_wifi(void)
{
    return reset_wifi(false);
}

esp_err_t netcfg_usb_reset_wifi(const uint8_t mac[6], const char *confirmation)
{
    if (!confirmed_target(mac, confirmation, "WIFI-ONLY")) return ESP_ERR_INVALID_ARG;
    return reset_wifi(true);
}
