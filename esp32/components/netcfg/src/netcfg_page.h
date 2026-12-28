#pragma once

#include "netcfg.h"

// Only public fields cross into the page renderer. The setup AP name is
// generated locally. Operator-entered names still require HTML escaping.
typedef struct {
    const char *name;
    const char *host;
    const char *station;
    int port;
    uint8_t withhold;
    bool enrolled, tunnel, hz50, aerial;
} netcfg_page_t;

typedef esp_err_t (*netcfg_write_t)(void *ctx, const char *bytes, size_t size);

esp_err_t netcfg_page_render(const netcfg_page_t *page, const char *html,
                             netcfg_write_t write, void *ctx);
