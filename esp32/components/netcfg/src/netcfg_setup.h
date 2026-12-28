#ifndef NETCFG_SETUP_H
#define NETCFG_SETUP_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "esp_err.h"

#define NETCFG_SETUP_NAME_CAP 24
#define NETCFG_SETUP_PASSWORD_CAP 16
#define NETCFG_SETUP_QR_CAP 192

typedef struct {
    char name[NETCFG_SETUP_NAME_CAP];
    char username[NETCFG_SETUP_NAME_CAP];
    char password[NETCFG_SETUP_PASSWORD_CAP];
} netcfg_setup_credentials_t;

static inline void netcfg_setup_clear(void *data, size_t size)
{
    volatile uint8_t *p = data;
    while (size--) *p++ = 0;
}

// Loads the independent setup credential, or creates it exactly once. The MAC
// and RNG are parameters so persistence and corruption behavior remain
// host-testable without ESP-IDF radio hardware. NULL RNG means read only.
esp_err_t netcfg_setup_load_or_create(netcfg_setup_credentials_t *out,
                                      const uint8_t mac[6],
                                      uint32_t (*random_word)(void),
                                      bool *created);
esp_err_t netcfg_setup_name(const uint8_t mac[6], char out[NETCFG_SETUP_NAME_CAP]);
esp_err_t netcfg_setup_install(const uint8_t mac[6], const char *name, const char *password,
                               bool replace);

// Official ESP Provisioning QR payload for BLE + Security 2.
esp_err_t netcfg_setup_qr_payload(const netcfg_setup_credentials_t *credentials,
                                  char *out, size_t out_cap);

// Wi-Fi network QR payload for the WPA2 setup SoftAP, in the WIFI: form that
// phone cameras join directly.
esp_err_t netcfg_setup_wifi_qr_payload(const netcfg_setup_credentials_t *credentials,
                                       char *out, size_t out_cap);

#endif
