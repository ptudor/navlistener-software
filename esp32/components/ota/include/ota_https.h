#pragma once

#include "esp_err.h"
#include "esp_http_client.h"
#include <stdbool.h>

// The OTA exclusion gate permits one live firmware connection. Keep this
// context alive until the HTTP client and its TLS credential are closed.
typedef struct {
    esp_http_client_handle_t client;
    bool encoded;
    int64_t length; // the response's Content-Length, or 0 when it carries none
} nvf_ota_https_t;

extern const char *const nvf_ota_public_hosts[2];
// Opens the connection, sends the request and reads the response headers. Read the status
// from the client and the length from the connection; do not fetch the headers again.
esp_err_t nvf_ota_https_open(nvf_ota_https_t *connection, const char *url, int buffer_size);
void nvf_ota_https_close(nvf_ota_https_t *connection);

// Board-provided ATECC credential. The magnitude of prepare's result gives
// the number of choices. Only a positive result supplies a usable credential.
int nvf_ota_tls_prepare(unsigned choice, esp_http_client_config_t *cfg);
bool nvf_ota_tls_proved(void);
void nvf_ota_tls_release(void);
