// Exercise the actual embedded page with each board capability set.
#include "netcfg_page.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>

static char html[32000], page[32000];
static size_t used;
static esp_err_t capture(void *ctx, const char *data, size_t length)
{
    assert(ctx == page && length && used + length < sizeof page);
    memcpy(page + used, data, length);
    used += length;
    page[used] = 0;
    return ESP_OK;
}

static void render(netcfg_page_t p, const char *path)
{
    used = 0;
    assert(netcfg_page_render(&p, html, capture, page) == ESP_OK);
    assert(!strstr(page, "{{") && strstr(page, "</html>"));
    assert(strstr(page, "name=\"ssid\"") && strstr(page, "name=\"pass\""));
    assert(strstr(page, "name=share6") && strstr(page, "name=\"sharing\""));
    assert(!!strstr(page, "name=\"token\"") == !p.enrolled);
    assert(!!strstr(page, "name=\"reuse\"") == p.enrolled);
    assert(!!strstr(page, "name=\"station\"") == !netcfg_commissioned());
    assert(!!strstr(page, "name=\"motion\"") == netcfg_board().sensor_settings);
    assert(!!strstr(page, "Use Ethernet") == netcfg_board().wired_uplink);
#if CONFIG_NVF_WIREGUARD
    assert(strstr(page, "name=\"wg\"") && strstr(page, "/ota/settings"));
    assert(!!strstr(page, "name=\"keepwg\"") == p.tunnel);
    assert(!strstr(page, "name=\"insecure\""));
#else
    assert(!strstr(page, "name=\"wg\"") && !strstr(page, "/ota/settings"));
    assert(!!strstr(page, "name=\"insecure\"") == !p.enrolled);
#endif
    if (path) {
        FILE *out = fopen(path, "w");
        assert(out && fwrite(page, 1, used, out) == used && fclose(out) == 0);
    }
}

int main(void)
{
    FILE *f = fopen("../portal.html", "r");
    assert(f && fread(html, 1, sizeof html, f) > 0 && feof(f));
    fclose(f);
    netcfg_page_t p = {.name = "navfeeder-A1B2C3", .host = NETCFG_COLLECTOR_HOST,
                       .port = NETCFG_COLLECTOR_PORT, .station = ""};
    render(p, "build/manual.html");
    assert(strstr(page, "value=\"in.intsat.net\"") && strstr(page, "value=\"5580\""));
    netcfg_set_board((netcfg_board_t){.sensor_settings = true});
    p.aerial = p.hz50 = true;
    render(p, "build/sensors.html");
    assert(strstr(page, "value=\"aerial\" selected") && strstr(page, "value=\"50\" selected"));
    netcfg_board_t b = {.observer = "board-0003-00112233445566778899aabbccddeeff"};
    netcfg_set_board(b);
    render(p, "build/named.html");
    assert(strstr(page, b.observer));
    p.enrolled = true;
    render(p, "build/enrolled.html");
    assert(strstr(page, "readonly") && !strstr(page, "Paste your token"));
    b.wired_uplink = true;
    netcfg_set_board(b);
    p.tunnel = true;
    p.withhold = SHARING_LIMITED;
    render(p, "build/wired.html");
    assert(strstr(page, "Limited") && !strstr(page, "name=share0 value=1 checked"));
    assert(strstr(page, "name=share1 value=1 checked"));
    netcfg_set_board((netcfg_board_t){0});
    p.host = "demo\"><script>test</script>";
    p.station = "x&y'";
    render(p, NULL);
    assert(!strstr(page, "<script>test") && strstr(page, "demo&quot;&gt;&lt;script&gt;") &&
           strstr(page, "x&amp;y&#39;"));
    puts("setup page rendering, enrollment, permissions and HTML escaping PASS");
}
