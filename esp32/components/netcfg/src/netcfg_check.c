// netcfg_check — see include/netcfg_check.h. Pure C: no ESP-IDF, host-testable
// (test/netcfg_validate_test.c).

#include "netcfg_check.h"
#include "netcfg_tunnel.h"

#include <stdio.h>
#include <string.h>

static netcfg_board_t board;
void netcfg_set_board(netcfg_board_t listed)
{
    board = listed;
    board.observer[sizeof board.observer - 1] = '\0';
}
netcfg_board_t netcfg_board(void) { return board; }

// set_err copies a reason, truncating cleanly. A NULL/zero-cap buffer is legal — callers that
// only want the boolean pass NULL.
static void set_err(char *err, size_t errcap, const char *msg)
{
    if (!err || errcap == 0) return;
    snprintf(err, errcap, "%s", msg);
}

// nonempty treats a field of only spaces as empty: a form POST of "   " for the station id
// would otherwise satisfy a bare [0] != '\0' check and produce a station the collector
// cannot match to any observer record.
static bool nonempty(const char *s)
{
    if (!s) return false;
    for (; *s; s++) {
        if (*s != ' ' && *s != '\t') return true;
    }
    return false;
}

bool netcfg_has_wifi(const netcfg_t *cfg) { return cfg && nonempty(cfg->wifi_ssid); }

bool netcfg_commissioned(void) { return board.observer[0] != '\0'; }

const char *netcfg_station(const netcfg_t *cfg)
{
    if (netcfg_commissioned()) return board.observer;
    return cfg ? cfg->station : "";
}

bool netcfg_station_input_ok(const char *station, char *err, size_t errcap)
{
    if (netcfg_commissioned() && station && station[0]) {
        set_err(err, errcap, "leave station id empty");
        return false;
    }
    set_err(err, errcap, "");
    return true;
}

bool netcfg_validate(const netcfg_t *cfg, char *err, size_t errcap)
{
    return netcfg_validate_uplink(cfg, board.wired_uplink, err, errcap);
}

bool netcfg_validate_uplink(const netcfg_t *cfg, bool wired, char *err, size_t errcap)
{
    if (!cfg) {
        set_err(err, errcap, "no config");
        return false;
    }
    // Order matters only for which reason the operator sees first; it follows the
    // provisioning form's field order so the message points at the field to fix.
    if (!wired && !nonempty(cfg->wifi_ssid)) {
        set_err(err, errcap, "wifi ssid is empty");
        return false;
    }
    if (!nonempty(cfg->host)) {
        set_err(err, errcap, "collector host is empty");
        return false;
    }
    if (cfg->port < 1 || cfg->port > 65535) {
        // NVS stores the port as i32 and Kconfig can carry any int, so this catches 0
        // (the "key absent, never set" value), negatives, and 99999-style typos that
        // would otherwise produce a permanently unconnectable unit.
        set_err(err, errcap, "port out of range 1-65535");
        return false;
    }
    // A commissioned board is named by its record, so only an uncommissioned one needs a
    // provisioned station id. Whatever a commissioned board has stored is left alone here:
    // failing it would make netcfg_load discard an otherwise complete record.
    if (!netcfg_commissioned() && !nonempty(cfg->station)) {
        set_err(err, errcap, "station id is empty");
        return false;
    }
    if (!nonempty(cfg->token)) {
        set_err(err, errcap, "bearer token is empty");
        return false;
    }
    if (cfg->withhold > WITHHOLD_ALL && cfg->withhold != NETCFG_KEEP_SHARING) {
        set_err(err, errcap, "invalid sharing choice");
        return false;
    }
    // The tunnel is optional: a disabled profile carries no requirement, an enabled one
    // must be whole, or the observer would boot into a permanently half-configured uplink.
    if (cfg->tunnel.enabled && !netcfg_tunnel_validate(&cfg->tunnel, err, errcap)) return false;
    set_err(err, errcap, "");
    return true;
}
