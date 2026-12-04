#include "netcfg_serial.h"

#include <ctype.h>
#include <stdbool.h>
#include <string.h>
#include "nvs.h"

#define UNIT_NAMESPACE "nvf_unit"
#define SERIAL_KEY "serial"

static bool valid_serial(const char *serial)
{
    if (!serial) return false;
    size_t prefix = strspn(serial, "ABCDEFGHIJKLMNOPQRSTUVWXYZ");
    if (!prefix || prefix > 8 || serial[prefix] != '-') return false;
    const char *number = serial + prefix + 1;
    size_t digits = strspn(number, "0123456789");
    return digits >= 6 && prefix + 1 + digits < NETCFG_SERIAL_CAP && number[digits] == '\0';
}

esp_err_t netcfg_save_serial(const char *serial)
{
    if (!valid_serial(serial)) return ESP_ERR_INVALID_ARG;
    nvs_handle_t h;
    esp_err_t err = nvs_open(UNIT_NAMESPACE, NVS_READWRITE, &h);
    if (err != ESP_OK) return err;
    err = nvs_set_str(h, SERIAL_KEY, serial);
    if (err == ESP_OK) err = nvs_commit(h);
    nvs_close(h);
    return err;
}

esp_err_t netcfg_load_serial(char serial[NETCFG_SERIAL_CAP])
{
    if (!serial) return ESP_ERR_INVALID_ARG;
    serial[0] = '\0';
    nvs_handle_t h;
    esp_err_t err = nvs_open(UNIT_NAMESPACE, NVS_READONLY, &h);
    if (err == ESP_OK) {
        size_t size = NETCFG_SERIAL_CAP;
        err = nvs_get_str(h, SERIAL_KEY, serial, &size);
        nvs_close(h);
        if (err == ESP_OK && (!size || size > NETCFG_SERIAL_CAP ||
                memchr(serial, '\0', size) != serial + size - 1 || !valid_serial(serial)))
            err = ESP_ERR_INVALID_STATE;
    }
    if (err != ESP_OK) serial[0] = '\0';
    return err == ESP_ERR_NVS_NOT_FOUND ? ESP_OK : err;
}

esp_err_t netcfg_apply_dhcp_hostname(esp_netif_t *netif)
{
    if (!netif) return ESP_ERR_INVALID_ARG;
    char name[NETCFG_SERIAL_CAP];
    esp_err_t err = netcfg_load_serial(name);
    if (err != ESP_OK || !name[0]) return err;
    for (char *p = name; *p; p++) *p = (char)tolower((unsigned char)*p);
    return esp_netif_set_hostname(netif, name);
}
