#pragma once

#include "esp_netif.h"

#ifdef __cplusplus
extern "C" {
#endif

// ESP-NETIF accepts hostnames up to 32 characters, excluding the terminator.
#define NETCFG_SERIAL_CAP 33

// The factory serial is a per-unit label. A network settings reset preserves it.
// A missing label reads as an empty string. A malformed label returns an error.
esp_err_t netcfg_load_serial(char serial[NETCFG_SERIAL_CAP]);
esp_err_t netcfg_save_serial(const char *serial);

// Call before starting a DHCP client. An unlabeled unit uses the SDK default.
esp_err_t netcfg_apply_dhcp_hostname(esp_netif_t *netif);

#ifdef __cplusplus
}
#endif
