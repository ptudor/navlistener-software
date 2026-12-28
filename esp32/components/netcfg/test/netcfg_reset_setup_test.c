// A network settings reset preserves the setup password and the printed unit serial.
#include "netcfg.h"
#include "netcfg_serial.h"
#include "netcfg_setup.h"
#include "nvs.h"

#include <assert.h>
#include <stdio.h>
#include <string.h>

static uint8_t config_record[1024]; // format-2 records are 522 bytes
static size_t config_size;
static uint8_t setup_record[96];
static size_t setup_size;
static unsigned setup_writes;
static unsigned random_calls;
static char stored_serial[NETCFG_SERIAL_CAP + 1];

struct esp_netif_obj { char hostname[NETCFG_SERIAL_CAP]; };

esp_err_t esp_netif_set_hostname(esp_netif_t *netif, const char *hostname)
{
    assert(strlen(hostname) < sizeof netif->hostname);
    strcpy(netif->hostname, hostname);
    return ESP_OK;
}

esp_err_t nvs_open(const char *ns, int mode, nvs_handle_t *handle)
{
    assert(mode == NVS_READONLY || mode == NVS_READWRITE || mode == NVS_READWRITE_PURGE);
    if (!strcmp(ns, "navfeeder")) *handle = 1;
    else if (!strcmp(ns, "nvf_setup")) *handle = 2;
    else if (!strcmp(ns, "nvf_unit")) *handle = 3;
    else assert(!"unexpected NVS namespace");
    return ESP_OK;
}

void nvs_close(nvs_handle_t handle) { assert(handle >= 1 && handle <= 3); }

esp_err_t nvs_get_blob(nvs_handle_t handle, const char *key,
                       void *out, size_t *size)
{
    const uint8_t *record;
    size_t record_size;
    if (handle == 1) {
        assert(!strcmp(key, "config_v1"));
        record = config_record;
        record_size = config_size;
    } else {
        assert(handle == 2 && !strcmp(key, "credential_v1"));
        record = setup_record;
        record_size = setup_size;
    }
    if (!record_size) return ESP_ERR_NVS_NOT_FOUND;
    if (*size < record_size) return ESP_ERR_NVS_INVALID_LENGTH;
    memcpy(out, record, record_size);
    *size = record_size;
    return ESP_OK;
}

esp_err_t nvs_set_blob(nvs_handle_t handle, const char *key,
                       const void *data, size_t size)
{
    if (handle == 1) {
        assert(!strcmp(key, "config_v1") && size <= sizeof config_record);
        memcpy(config_record, data, size);
        config_size = size;
    } else {
        assert(handle == 2 && !strcmp(key, "credential_v1") &&
               size == sizeof setup_record);
        memcpy(setup_record, data, size);
        setup_size = size;
        setup_writes++;
    }
    return ESP_OK;
}

esp_err_t nvs_commit(nvs_handle_t handle)
{
    assert(handle >= 1 && handle <= 3);
    return ESP_OK;
}

esp_err_t nvs_get_str(nvs_handle_t handle, const char *key,
                      char *out, size_t *size)
{
    if (handle == 1) return ESP_ERR_NVS_NOT_FOUND;
    assert(handle == 3 && !strcmp(key, "serial"));
    if (!stored_serial[0]) return ESP_ERR_NVS_NOT_FOUND;
    size_t needed = strlen(stored_serial) + 1;
    if (*size < needed) return ESP_ERR_NVS_INVALID_LENGTH;
    memcpy(out, stored_serial, needed);
    *size = needed;
    return ESP_OK;
}

esp_err_t nvs_set_str(nvs_handle_t handle, const char *key, const char *value)
{
    assert(handle == 3 && !strcmp(key, "serial") && strlen(value) < sizeof stored_serial);
    strcpy(stored_serial, value);
    return ESP_OK;
}

esp_err_t nvs_get_u8(nvs_handle_t handle, const char *key, uint8_t *value)
{
    (void)key;
    (void)value;
    assert(handle == 1);
    return ESP_ERR_NVS_NOT_FOUND;
}

esp_err_t nvs_get_i32(nvs_handle_t handle, const char *key, int32_t *value)
{
    (void)key;
    (void)value;
    assert(handle == 1);
    return ESP_ERR_NVS_NOT_FOUND;
}

esp_err_t nvs_erase_key(nvs_handle_t handle, const char *key)
{
    (void)key;
    assert(handle == 1);
    return ESP_ERR_NVS_NOT_FOUND;
}

esp_err_t nvs_purge_all(nvs_handle_t handle)
{
    assert(handle == 1);
    return ESP_OK;
}

static uint32_t deterministic_random(void)
{
    return 0x31415926u + 104729u * random_calls++;
}

static void test_serial_hostname(void)
{
    esp_netif_t netif = { .hostname = "sdk-default" };
    char serial[NETCFG_SERIAL_CAP];
    assert(netcfg_load_serial(serial) == ESP_OK && !serial[0]);
    assert(netcfg_apply_dhcp_hostname(&netif) == ESP_OK && !strcmp(netif.hostname, "sdk-default"));

    strcpy(stored_serial, "malformed");
    assert(netcfg_apply_dhcp_hostname(&netif) == ESP_ERR_INVALID_STATE);
    memset(stored_serial, 'X', sizeof stored_serial - 1);
    stored_serial[sizeof stored_serial - 1] = '\0';
    assert(netcfg_apply_dhcp_hostname(&netif) == ESP_ERR_NVS_INVALID_LENGTH);
    assert(!strcmp(netif.hostname, "sdk-default"));

    const char longest[] = "ABCDEFGH-12345678901234567890123";
    _Static_assert(sizeof longest == NETCFG_SERIAL_CAP, "exercise the longest DHCP hostname");
    assert(netcfg_save_serial(longest) == ESP_OK);
    assert(netcfg_apply_dhcp_hostname(&netif) == ESP_OK);
    assert(!strcmp(netif.hostname, "abcdefgh-12345678901234567890123"));

    const char *invalid[] = { "", "123456", "-000123", "ex-000123", "A2-000123", "ABCDEFGHI-000123",
                              "EX-00123", "EX-00012x", "EX-000123 ", "ABCDEFGH-123456789012345678901234" };
    for (size_t i = 0; i < sizeof invalid / sizeof invalid[0]; i++)
        assert(netcfg_save_serial(invalid[i]) == ESP_ERR_INVALID_ARG);
    assert(netcfg_load_serial(serial) == ESP_OK && !strcmp(serial, longest));
}

int main(void)
{
    test_serial_hostname();
    assert(netcfg_save_serial("EX-000123") == ESP_OK);
    const uint8_t mac[] = {0x02, 0, 0, 0xA1, 0xB2, 0xC3};
    netcfg_setup_credentials_t before, after;
    bool created = false;
    assert(netcfg_setup_load_or_create(&before, mac, deterministic_random,
                                       &created) == ESP_OK);
    assert(created && setup_writes == 1);

    const netcfg_t config = {
        .wifi_ssid = "field-network",
        .wifi_pass = "field-password",
        .host = "collector.example",
        .port = 5580,
        .token = "enrollment-token",
        .station = "station-123",
        .insecure = false,
    };
    assert(netcfg_save(&config) == ESP_OK);
    assert(netcfg_erase_enrollment(mac, "020000a1b2c3 CONFIRM") == ESP_OK);

    char serial[NETCFG_SERIAL_CAP];
    esp_netif_t netif = {0};
    assert(netcfg_load_serial(serial) == ESP_OK && !strcmp(serial, "EX-000123"));
    assert(netcfg_apply_dhcp_hostname(&netif) == ESP_OK && !strcmp(netif.hostname, "ex-000123"));

    unsigned calls_after_create = random_calls;
    created = true;
    assert(netcfg_setup_load_or_create(&after, mac, deterministic_random,
                                       &created) == ESP_OK);
    assert(!created && setup_writes == 1 && random_calls == calls_after_create);
    assert(!memcmp(&before, &after, sizeof before));

    netcfg_t loaded;
    assert(!netcfg_load(&loaded, NULL, 0));
    assert(!loaded.wifi_ssid[0] && !loaded.token[0]);
    puts("netcfg reset: setup credential and DHCP serial survive PASS");
    return 0;
}
