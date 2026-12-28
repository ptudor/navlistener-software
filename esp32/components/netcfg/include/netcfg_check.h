// netcfg_check — the device config record and its validation rule.
//
// Deliberately split out of netcfg.h and kept PURE (no ESP-IDF, no NVS, no httpd, no
// FreeRTOS): validation is the one part of netcfg that can be exhaustively unit-tested on a
// host, and regression fix is exactly the class of bug that happens when the rule lives inline in
// two places instead of one. netcfg.h includes this; nothing else changes for callers.

#ifndef NETCFG_CHECK_H
#define NETCFG_CHECK_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "../../../../common/board_uid.h" // NVF_BOARD_OBSERVER_SIZE
#include "../../../../common/sharing.h"

#ifdef __cplusplus
extern "C" {
#endif

#define NETCFG_TUNNEL_KEY_LEN 32
#define NETCFG_KEEP_SHARING 0x80 // older setup clients omit the choice, never stored

// netcfg_tunnel_t is the optional WireGuard profile (ESP32-S3, NVF_WIREGUARD). Keys are
// stored decoded so the record has one fixed layout and validation happens exactly once,
// at provisioning. An all-zero preshared key means none. Addresses are IPv4 in network
// byte order; the tunnel is IPv4-only. `collector` is the single AllowedIPs /32 — the
// collector's address inside the tunnel and the only destination it carries.
typedef struct {
    bool    enabled;
    uint8_t private_key[NETCFG_TUNNEL_KEY_LEN];
    uint8_t peer_public_key[NETCFG_TUNNEL_KEY_LEN];
    uint8_t preshared_key[NETCFG_TUNNEL_KEY_LEN];
    char    endpoint_host[64];   // DNS name or IPv4 literal of the WireGuard peer
    int     endpoint_port;
    uint8_t address[4];          // this observer's tunnel address
    int     prefix;              // 1..32
    uint8_t collector[4];        // the collector's tunnel address
    int     keepalive;           // persistent keepalive seconds, 0 = off
} netcfg_tunnel_t;

typedef struct {
    char wifi_ssid[33];
    char wifi_pass[65];  // may be empty: an open network is unusual but legal
    char host[64];       // collector hostname
    int  port;           // collector [push] port
    char token[129];     // bearer token
    char station[33];    // observer/station id; unused on a commissioned board (netcfg_station)
    bool insecure;       // skip TLS verification (dev only)
    uint8_t withhold;
    netcfg_tunnel_t tunnel; // optional WireGuard profile; ignored unless enabled
} netcfg_t;

// NETCFG_ERR_CAP bounds the reason buffer netcfg_validate fills. Messages are kept short
// enough (< 26 chars) to render on one line of the 320 px LCD at STATUS_SCALE 2, because the
// boot-time failure path shows the reason on the panel — the operator of a headless board
// otherwise has no way to tell "wrong password" from "no token was ever provisioned".
#define NETCFG_ERR_CAP 48

// What this board's manifest lists that provisioning depends on. wired_uplink: an Ethernet
// port the firmware drives, so the Wi-Fi network is optional. sensor_settings: sensors with
// per-unit settings (the MAX's thermocouple notch and motion profile), which the setup page
// then offers. observer: the observer id the board's installed commissioning record names
// (board-<kind>-<serial>), or empty. A commissioned board names itself with it, because a
// collector accepts its evidence only under that name. Set once at boot, before
// netcfg_load; the default is none of these.
typedef struct {
    bool wired_uplink, sensor_settings;
    char observer[NVF_BOARD_OBSERVER_SIZE];
} netcfg_board_t;
void netcfg_set_board(netcfg_board_t board);
netcfg_board_t netcfg_board(void);

// netcfg_commissioned reports whether the board names itself (netcfg_board_t.observer).
bool netcfg_commissioned(void);

// netcfg_station is the station id the unit connects as: the commissioned observer id on a
// commissioned board, otherwise cfg's provisioned station. A station stored on a commissioned
// board (provisioned before it was commissioned) is not an error, and is not used: the
// record is the only name a collector will accept evidence under.
const char *netcfg_station(const netcfg_t *cfg);

// netcfg_station_input_ok checks a station id offered through a provisioning path. A
// commissioned board accepts none, so an operator's typed name can never displace the
// record's; an uncommissioned board leaves the requirement to netcfg_validate.
bool netcfg_station_input_ok(const char *station, char *err, size_t errcap);

// netcfg_validate reports whether cfg is complete enough to run: non-empty SSID, collector
// host, bearer token, and station id, and a port in [1, 65535]. The WiFi password is NOT
// required (open networks are legal). A board with a wired uplink (netcfg_set_board) does
// not require the SSID either, and a commissioned board does not require the station id,
// which it takes from its record (netcfg_station). An enabled tunnel
// profile must also pass netcfg_tunnel_validate; a disabled one is never inspected.
//
// On failure it writes a short human-readable reason into err (NUL-terminated, truncated to
// errcap) when err is non-NULL and errcap > 0. This is THE definition of "provisioned" —
// netcfg_load returns it, and the portal checks it before saving, so the two can no longer
// disagree. It is a completeness check, not a reachability check: a valid config
// can still hold the wrong password or an unreachable host, which is a runtime failure and
// deliberately not a reason to drop out of station mode.
bool netcfg_validate(const netcfg_t *cfg, char *err, size_t errcap);

// netcfg_validate_uplink is netcfg_validate for an explicit uplink: wired says the board has
// an Ethernet port, so the Wi-Fi network is optional. The station rule still follows the
// board set by netcfg_set_board.
bool netcfg_validate_uplink(const netcfg_t *cfg, bool wired, char *err, size_t errcap);

// netcfg_has_wifi reports whether cfg names a Wi-Fi network to join. An SSID of only spaces
// or tabs is no network, the same rule validation applies.
bool netcfg_has_wifi(const netcfg_t *cfg);

#ifdef __cplusplus
}
#endif

#endif // NETCFG_CHECK_H
