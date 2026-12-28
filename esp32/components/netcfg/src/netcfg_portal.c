// netcfg_portal — see include/netcfg_portal.h. Pure C: no ESP-IDF, host-testable
// (test/netcfg_portal_test.c, built with and without the insecure checkbox).

#include "netcfg_portal.h"
#include "netcfg_form.h"
#include "netcfg_tunnel.h"
#include "netcfg_setup.h"
#include "sdkconfig.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

// A Kconfig bool left at 'n' emits no #define.
#ifndef CONFIG_NVF_WIREGUARD
#define CONFIG_NVF_WIREGUARD 0
#endif
#ifndef CONFIG_NVF_ALLOW_INSECURE_PORTAL
#define CONFIG_NVF_ALLOW_INSECURE_PORTAL 0
#endif

// refuse zeroes the record so a rejected POST leaves no half-decoded credential behind, and
// hands back a fixed reason that never contains submitted bytes.
static bool refuse(netcfg_t *out, char *err, size_t errcap, const char *why)
{
    memset(out, 0, sizeof *out);
    if (err && errcap) snprintf(err, errcap, "%s", why);
    return false;
}

// Only explicit checked boxes grant upload permission. A legacy form has
// no sharing section and retains the board's previous choice.
static bool sharing_fields(const char *body, uint8_t *mask)
{
    bool section = false;
    uint8_t allowed = 0;
    // The setup page emits literal sharing=1 and share0=1 ... share6=1.
    // Reject duplicates, unknown switches and partial sections rather
    // than interpreting an incomplete choice as a legacy grant.
    for (const char *field = body; *field;) {
        size_t n = strcspn(field, "&");
        if (!strncmp(field, "shar", 4)) {
            if (n == 9 && !memcmp(field, "sharing=1", 9)) {
                if (section) return false;
                section = true;
            } else {
                if (n != 8 || memcmp(field, "share", 5) || field[5] < '0' || field[5] > '6' ||
                    memcmp(field + 6, "=1", 2)) return false;
                uint8_t bit = 1u << (field[5] - '0');
                if (allowed & bit) return false;
                allowed |= bit;
            }
        }
        field += n;
        if (*field) field++;
    }
    if (!section && allowed) return false;
    *mask = section ? WITHHOLD_ALL & ~allowed : NETCFG_KEEP_SHARING;
    return true;
}

bool netcfg_portal_decode(const char *body, const netcfg_t *stored, netcfg_t *out,
                          char *err, size_t errcap)
{
    if (!out) {
        if (err && errcap) snprintf(err, errcap, "%s", "no record");
        return false;
    }
    memset(out, 0, sizeof *out);
    if (!body) return refuse(out, err, errcap, "no form");
    if (!sharing_fields(body, &out->withhold)) return refuse(out, err, errcap, "invalid sharing choice");

    // Every negative result — too long, or malformed percent-encoding / a control byte —
    // refuses the whole POST. An absent field leaves its zeroed destination alone.
    const struct { const char *name; char *dst; size_t cap; } text_fields[] = {
        { "ssid", out->wifi_ssid, sizeof out->wifi_ssid },
        { "pass", out->wifi_pass, sizeof out->wifi_pass },
        { "host", out->host, sizeof out->host },
        { "token", out->token, sizeof out->token },
    };
    for (size_t i = 0; i < sizeof text_fields / sizeof *text_fields; i++) {
        form_result_t r = netcfg_form_field(body, text_fields[i].name, text_fields[i].dst,
                                            text_fields[i].cap);
        if (r < 0) return refuse(out, err, errcap, netcfg_form_error(r));
    }
    char port[8] = {0};
    form_result_t port_result = netcfg_form_field(body, "port", port, sizeof port);
    if (port_result < 0) return refuse(out, err, errcap, netcfg_form_error(port_result));
    if (port_result == FORM_OK && strspn(port, "0123456789") == strlen(port)) out->port = atoi(port);

    // The station is decoded into its own buffer: on a commissioned board a submitted one is
    // checked, never stored, and an absent one must not be confused with a stored value.
    char station[sizeof out->station] = {0};
    form_result_t station_result = netcfg_form_field(body, "station", station, sizeof station);
    if (station_result < 0) return refuse(out, err, errcap, netcfg_form_error(station_result));
    if (netcfg_commissioned()) {
        // The form shows no station field here, so one arriving is a stale page or a crafted
        // request. The record carries no station: the board names itself.
        char why[NETCFG_ERR_CAP];
        if (!netcfg_station_input_ok(station, why, sizeof why)) return refuse(out, err, errcap, why);
    } else if (station_result == FORM_OK) {
        memcpy(out->station, station, sizeof out->station);
    }

#if CONFIG_NVF_ALLOW_INSECURE_PORTAL
    // The checkbox exists only in a dev/bench build; present means on.
    char ins[8] = {0};
    form_result_t ins_result = netcfg_form_field(body, "insecure", ins, sizeof ins);
    if (ins_result < 0) return refuse(out, err, errcap, netcfg_form_error(ins_result));
    out->insecure = ins[0] != '\0';
#endif
    // With the control compiled out (the shipped default) insecure stays false whatever the
    // body or the compiled NVF_INSECURE default says: the portal cannot store a downgrade.

    bool same = stored && !stored->insecure && !out->insecure && stored->port == out->port &&
                !strcmp(stored->host, out->host) && !strcmp(stored->station, out->station);
    char reuse[2] = {0};
    if (netcfg_form_field(body, "reuse", reuse, sizeof reuse) < 0)
        return refuse(out, err, errcap, "invalid enrollment choice");
    if (stored && stored->token[0] && (!same || out->token[0] || strcmp(reuse, "1")))
        return refuse(out, err, errcap, "Enrollment is saved. Reload setup or use USB service.");
    if (!strcmp(reuse, "1")) {
        if (!same) return refuse(out, err, errcap, "Enrollment changed. Reload setup.");
        memcpy(out->token, stored->token, sizeof out->token);
    }
#if CONFIG_NVF_WIREGUARD
    char profile[NETCFG_TUNNEL_CONF_CAP] = {0}, keep[2] = {0};
    if (netcfg_form_field(body, "keepwg", keep, sizeof keep) < 0)
        return refuse(out, err, errcap, "invalid WireGuard choice");
    form_result_t wg = netcfg_form_field_text(body, "wg", profile, sizeof profile);
    bool pasted = wg == FORM_OK && strspn(profile, " \t\r\n") != strlen(profile);
    char why[NETCFG_ERR_CAP];
    bool parsed = !pasted || netcfg_tunnel_parse_conf(profile, &out->tunnel, why, sizeof why);
    netcfg_setup_clear(profile, sizeof profile);
    if (wg < 0) return refuse(out, err, errcap, netcfg_form_error(wg));
    if (!parsed) return refuse(out, err, errcap, why);
    if (!pasted && same && (wg == FORM_ABSENT || !strcmp(keep, "1")))
        out->tunnel = stored->tunnel;
#endif

    // The rule netcfg_load applies at boot. Saving a config the boot path would reject is how
    // a unit ends up unprovisionable without a serial cable — refuse it here, with the field
    // named, while the operator still has the portal open.
    char reason[NETCFG_ERR_CAP];
    if (!netcfg_validate(out, reason, sizeof reason)) return refuse(out, err, errcap, reason);
    if (err && errcap) err[0] = '\0';
    return true;
}
