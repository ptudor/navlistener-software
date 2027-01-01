#ifndef NETCFG_PROV_PAYLOAD_H
#define NETCFG_PROV_PAYLOAD_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "netcfg_check.h"

#define NETCFG_PROV_RESPONSE_SIZE 5

typedef enum {
    NETCFG_PROV_WAITING_FOR_WIFI = 0,
    NETCFG_PROV_SAVED_REBOOTING = 1,
    NETCFG_PROV_INVALID_REQUEST = 2,
    NETCFG_PROV_STORAGE_FAILED = 3,
    NETCFG_PROV_SAVED_RESTART_REQUIRED = 4,
    // nav-tunnel only: the complete record was already saved (Wi-Fi verified first), so
    // the profile was not applied. The app must reset and provision again, tunnel first.
    NETCFG_PROV_ALREADY_SAVED = 5,
} netcfg_prov_status_t;

// Decodes the NVF1 or NVF2 nav-config request. Wi-Fi fields remain empty and are
// supplied later by the standard ESP provisioning endpoint.
bool netcfg_prov_decode(const uint8_t *data, size_t size, netcfg_t *out,
                        char *error, size_t error_cap);

void netcfg_prov_encode_response(uint8_t out[NETCFG_PROV_RESPONSE_SIZE],
                                 netcfg_prov_status_t status);

// nav-identity v1: the app asks with exactly "NVI1" and the observer answers "NVI1", one
// length byte, and its commissioned observer id: length 0 on a board with no commissioning
// record, which must then be given a station id. The endpoint is reachable only inside the
// Security 2 session, so the name goes to a holder of the device label, not to anyone in
// radio range or on the setup network.
#define NETCFG_PROV_IDENTITY_MAX (5 + NVF_BOARD_OBSERVER_SIZE - 1)
bool netcfg_prov_identity_request(const uint8_t *data, size_t size);
// Returns the response length, or 0 when observer is NULL, not printable ASCII, or too long.
size_t netcfg_prov_encode_identity(uint8_t out[NETCFG_PROV_IDENTITY_MAX], const char *observer);

// The encrypted NVE1 response contains only the saved destination, sharing
// selection and record generation. A commissioned board uses NVI1 for its name.
#define NETCFG_PROV_ENROLLMENT_MAX (17 + 63 + 32)
size_t netcfg_prov_encode_enrollment(uint8_t out[NETCFG_PROV_ENROLLMENT_MAX],
                                     const netcfg_t *saved, uint64_t generation);

// NVF3 can only resume the same enrollment. NVF1/2 still require a token.
bool netcfg_prov_config(const uint8_t *data, size_t size, const netcfg_t *saved,
                        uint64_t generation, netcfg_t *out, char *error, size_t error_cap);

#endif
