#pragma once

#include "esp_tls.h"
#include <stdbool.h>

// Only the pusher calls prepare/proved, with its previous connection destroyed.
// Zero means unprovisioned. Otherwise the magnitude is the bounded number of credential choices,
// and a negative value means the selected credential could not be prepared.
int observer_tls_prepare(const char *station, const char *server_ca, unsigned preferred, esp_tls_cfg_t *cfg);
bool observer_tls_proved(void);

// Physical commissioning console. The CSR uses the already-provisioned slot 0.
bool observer_tls_csr(const char *station, char *pem, size_t capacity);
bool observer_tls_install(const char *station, char *certificates);

bool observer_tls_stage(const char *station, char *certificates);
bool observer_tls_confirm(void);
