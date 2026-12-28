// Stream the embedded template directly from flash. Sections are flat.
// Values are text or quoted HTML attributes, never JavaScript or CSS.
#include "netcfg_page.h"
#include <stdio.h>
#include <string.h>

static void escape(char *out, const char *value)
{
    while (*value) {
        const char *entity = NULL;
        switch (*value) {
        case '&': entity = "&amp;"; break;
        case '<': entity = "&lt;"; break;
        case '>': entity = "&gt;"; break;
        case '"': entity = "&quot;"; break;
        case '\'': entity = "&#39;"; break;
        }
        if (entity) { strcpy(out, entity); out += strlen(entity); }
        else *out++ = *value;
        value++;
    }
    *out = 0;
}

static esp_err_t checks(uint8_t mask, netcfg_write_t write, void *ctx)
{
    static const char *const labels[] = {
        "Receiver position and height", "Satellite azimuth and elevation",
        "Pseudorange residuals", "Raw pseudoranges", "Carrier phase",
        "Signal strength (C/N0)", "Environmental sensors, including pressure",
    };
    for (unsigned i = 0; i < sizeof labels / sizeof labels[0]; i++) {
        char line[180];
        int n = snprintf(line, sizeof line, "<label class=\"tick hstack\"><input type=checkbox "
            "name=share%u value=1%s>%s</label>", i, mask & (1u << i) ? "" : " checked", labels[i]);
        if (n < 0 || (size_t)n >= sizeof line || write(ctx, line, n) != ESP_OK) return ESP_FAIL;
    }
    return ESP_OK;
}

esp_err_t netcfg_page_render(const netcfg_page_t *p, const char *html,
                             netcfg_write_t write, void *ctx)
{
    const netcfg_board_t b = netcfg_board();
    char host[6 * sizeof ((netcfg_t *)0)->host], station[6 * sizeof ((netcfg_t *)0)->station];
    if (strlen(p->host) >= sizeof host / 6 || strlen(p->station) >= sizeof station / 6)
        return ESP_ERR_INVALID_SIZE;
    escape(host, p->host);
    escape(station, p->station);
    char port[12], limited[4], sharing[44];
    snprintf(port, sizeof port, "%d", p->port);
    snprintf(limited, sizeof limited, "%u", SHARING_LIMITED);
    snprintf(sharing, sizeof sharing, "%s · %s",
        !p->withhold ? "Full" : p->withhold == SHARING_LIMITED ? "Limited" : "Custom",
        p->withhold & WITHHOLD_POSITION ? "no coordinates" : "includes location");
    const struct { const char *key, *value; } values[] = {
        {"name", p->name}, {"host", host}, {"port", port}, {"station", station},
        {"observer", b.observer}, {"sharing", sharing}, {"limited", limited},
        {"title", b.wired_uplink ? "Use Ethernet" : "Connect to Wi-Fi"},
        {"intro", b.wired_uplink ? "Plug in a cable. Wi-Fi is optional." : "Use a 2.4 GHz network."},
        {"required", b.wired_uplink ? "" : "required"},
        {"lock", p->enrolled ? "readonly" : ""},
        {"profile", p->tunnel ? "Configured" : "Off"},
        {"hz50", p->hz50 ? "selected" : ""}, {"aerial", p->aerial ? "selected" : ""},
    };
    const struct { const char *key; bool show; } flags[] = {
        {"?manual", !p->enrolled && !b.observer[0]}, {"?named", b.observer[0]},
        {"?enrolled", p->enrolled}, {"?retained", p->enrolled && !b.observer[0]},
        {"?sensors", b.sensor_settings}, {"?fresh", !p->enrolled},
#if CONFIG_NVF_WIREGUARD
        {"?tunnel", true}, {"?hasTunnel", p->tunnel},
#else
        {"?tunnel", false}, {"?hasTunnel", false},
#endif
#if CONFIG_NVF_ALLOW_INSECURE_PORTAL
        {"?bench", !p->enrolled},
#else
        {"?bench", false},
#endif
#if CONFIG_NVF_OTA
        {"?ota", true},
#else
        {"?ota", false},
#endif
    };
    const char *open;
    while ((open = strstr(html, "{{"))) {
        if (open != html && write(ctx, html, open - html) != ESP_OK) return ESP_FAIL;
        const char *end = strstr(open + 2, "}}");
        char key[20];
        if (!end || (size_t)(end - (open + 2)) >= sizeof key) return ESP_FAIL;
        size_t n = end - (open + 2);
        memcpy(key, open + 2, n);
        key[n] = 0;
        html = end + 2;
        if (!strcmp(key, "/")) continue;
        if (*key == '?') {
            size_t i = 0;
            while (i < sizeof flags / sizeof *flags && strcmp(flags[i].key, key)) i++;
            if (i == sizeof flags / sizeof *flags) return ESP_FAIL;
            if (!flags[i].show) {
                const char *close = strstr(html, "{{/}}");
                if (!close) return ESP_FAIL;
                html = close + 5;
            }
        } else if (!strcmp(key, "checks")) {
            if (checks(p->withhold, write, ctx) != ESP_OK) return ESP_FAIL;
        } else {
            const char *value = NULL;
            for (size_t i = 0; i < sizeof values / sizeof *values; ++i)
                if (!strcmp(values[i].key, key)) value = values[i].value;
            if (!value || (*value && write(ctx, value, strlen(value)) != ESP_OK)) return ESP_FAIL;
        }
    }
    return *html ? write(ctx, html, strlen(html)) : ESP_OK;
}
