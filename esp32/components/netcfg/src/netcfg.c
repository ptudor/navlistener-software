// netcfg — NVS config + SoftAP browser and Station app provisioning. See include/netcfg.h.

#include "netcfg.h"
#include "netcfg_serial.h"
#include "netcfg_form.h"
#include "netcfg_portal.h"
#include "netcfg_page.h"
#include "netcfg_setup.h"
#include "sdkconfig.h"
#if CONFIG_NVF_BOARD_GNSS_COLOR
#include "netcfg_prov.h"
#endif
#include "sensor_settings.h"

#include <stdatomic.h>
#include <string.h>
#include <stdio.h>
#include <stdint.h>
#include "bootloader_random.h" // seed esp_random() before Wi-Fi is running

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "esp_wifi.h"
#include "esp_netif.h"
#include "esp_event.h"
#include "esp_mac.h"
#include "esp_random.h"
#include "esp_secure_boot.h"
#include "esp_system.h"
#include "esp_http_server.h"
#include "setup_ap.h"
#include "lwip/sockets.h"
#include "ota.h"
#include "esp_check.h"
#include "esp_log.h"

static const char *TAG = "netcfg";

// The setup form's sensor settings; an absent field keeps the stored setting. Sends the
// error response itself on a refusal.
static esp_err_t save_sensor_settings(httpd_req_t *req, const char *body)
{
    sensor_settings_t sensors;
    (void)sensor_settings_load(&sensors); // an unreadable record is replaced with valid values
    char choice[16] = {0};
    form_result_t mains = netcfg_form_field(body, "mains_hz", choice, sizeof choice);
    if (mains < 0 || (mains == FORM_OK && !sensor_settings_parse_mains(choice, &sensors.mains_hz))) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "invalid mains frequency");
        return ESP_FAIL;
    }
    memset(choice, 0, sizeof choice);
    form_result_t motion = netcfg_form_field(body, "motion", choice, sizeof choice);
    if (motion < 0 || (motion == FORM_OK && !sensor_settings_parse_motion(choice, &sensors.motion))) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "invalid motion profile");
        return ESP_FAIL;
    }
    if (sensor_settings_save(&sensors) != ESP_OK) {
        httpd_resp_send_err(req, HTTPD_500_INTERNAL_SERVER_ERROR, "sensor settings not saved");
        return ESP_FAIL;
    }
    ESP_LOGI(TAG, "sensor settings: %u Hz mains notch, %s motion profile", sensors.mains_hz,
             sensor_motion_name(sensors.motion));
    return ESP_OK;
}

static void restart_task(void *arg)
{
    (void)arg;
    vTaskDelay(pdMS_TO_TICKS(1500));
    esp_restart();
}

// The setup server only accepts sockets on the provisioning AP. Check the
// interface again per request, even for the two local, credential-free assets.
extern const char portal_html[] asm("_binary_portal_html_start");
extern const char setup_css[] asm("_binary_setup_css_start");
extern const char setup_js[] asm("_binary_setup_js_start");
static char portal_name[NETCFG_PROVISIONING_NAME_CAP];

static bool portal_request(httpd_req_t *req)
{
    if (!nvf_socket_on_setup_ap(httpd_req_to_sockfd(req))) {
        httpd_resp_send_err(req, HTTPD_403_FORBIDDEN, "setup requires the provisioning AP");
        return false;
    }
    httpd_resp_set_hdr(req, "Cache-Control", "no-store");
    if (req->method == HTTP_GET) httpd_resp_set_hdr(req, "Content-Security-Policy",
        "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; "
        "form-action 'self'; base-uri 'none'; frame-ancestors 'none'");
    return true;
}

static esp_err_t asset_get(httpd_req_t *req)
{
    if (!portal_request(req)) return ESP_FAIL;
    bool css = req->user_ctx == (void *)setup_css;
    httpd_resp_set_type(req, css ? "text/css" : "text/javascript; charset=utf-8");
    return httpd_resp_sendstr(req, (const char *)req->user_ctx);
}

static esp_err_t send_page(void *ctx, const char *data, size_t size)
{
    return httpd_resp_send_chunk(ctx, data, size);
}

static esp_err_t root_get(httpd_req_t *req)
{
    if (!portal_request(req)) return ESP_FAIL;
    httpd_resp_set_type(req, "text/html; charset=utf-8");
    sensor_settings_t sensors = SENSOR_SETTINGS_DEFAULT;
    if (netcfg_board().sensor_settings) (void)sensor_settings_load(&sensors);
    netcfg_t saved;
    bool enrolled = netcfg_setup_enrollment(&saved) != 0;
    netcfg_page_t page = {
        .name = portal_name, .enrolled = enrolled,
        .host = enrolled ? saved.host : NETCFG_COLLECTOR_HOST,
        .port = enrolled ? saved.port : NETCFG_COLLECTOR_PORT,
        .station = saved.station, .tunnel = saved.tunnel.enabled,
        .withhold = enrolled ? saved.withhold : netcfg_setup_withhold(),
        .hz50 = sensors.mains_hz == 50, .aerial = sensors.motion == SENSOR_MOTION_AERIAL,
    };
    netcfg_setup_clear(saved.token, sizeof saved.token);
    netcfg_setup_clear(&saved.tunnel, sizeof saved.tunnel);
    esp_err_t err = netcfg_page_render(&page, portal_html, send_page, req);
    if (err == ESP_OK) err = httpd_resp_send_chunk(req, NULL, 0);
    return err;
}

// The browser and the SoftAP provisioning endpoints share a single HTTP
// task. Test the submitted station in RAM only. Do not feed a browser join
// into the Station app's independent provisioning transaction.
static atomic_bool got_address;
static void station_address(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    (void)arg; (void)base; (void)id; (void)data;
    atomic_store(&got_address, true);
}

static bool verify_network(const netcfg_t *cfg)
{
    if (!netcfg_has_wifi(cfg)) return true; // validated wired-only configuration
    wifi_config_t station = {0};
    memcpy(station.sta.ssid, cfg->wifi_ssid, sizeof station.sta.ssid);
    memcpy(station.sta.password, cfg->wifi_pass, sizeof station.sta.password);
    station.sta.scan_method = WIFI_ALL_CHANNEL_SCAN;
    station.sta.sort_method = WIFI_CONNECT_AP_BY_SIGNAL;
    station.sta.failure_retry_cnt = 1;
    atomic_store(&got_address, false);
    bool started = esp_wifi_set_storage(WIFI_STORAGE_RAM) == ESP_OK &&
                   esp_wifi_set_config(WIFI_IF_STA, &station) == ESP_OK &&
                   esp_wifi_connect() == ESP_OK;
    netcfg_setup_clear(&station, sizeof station);
    if (started) {
        for (int i = 0; i < 150; i++) {
            vTaskDelay(pdMS_TO_TICKS(100));
            if (!atomic_load(&got_address)) continue;
            wifi_ap_record_t ap;
            if (esp_wifi_sta_get_ap_info(&ap) == ESP_OK &&
                !strncmp((const char *)ap.ssid, cfg->wifi_ssid, sizeof station.sta.ssid) &&
                esp_wifi_get_config(WIFI_IF_STA, &station) == ESP_OK) {
                bool match = !strncmp((const char *)station.sta.password, cfg->wifi_pass,
                                      sizeof station.sta.password);
                netcfg_setup_clear(&station, sizeof station);
                if (match) return true;
            }
        }
    }
    (void)esp_wifi_disconnect();
    netcfg_setup_clear(&station, sizeof station);
    (void)esp_wifi_set_config(WIFI_IF_STA, &station);
    return false;
}


// body_cap must exceed the worst-case URL-encoded form: token[129] + wifi_pass[65] +
// host[64] + wifi_ssid[33] + station[33] fields, each up to 3x under %XX-encoding, plus
// field names/delimiters — under 1024 — and, on the S3, the pasted WireGuard profile
// (up to NETCFG_TUNNEL_CONF_CAP, likewise up to 3x encoded). A silently truncated body
// would parse trailing fields wrong/empty rather than fail loudly, on a headless
// provisioning flow where nobody is watching the response.
#define SAVE_POST_BODY_CAP 4352

// origin_ok validates the request came from our own portal page, not a cross-origin page
// open in the operator's browser while it's joined to the provisioning AP : a plain
// HTML <form> POST needs no CORS preflight, so without this check any page open in a
// phone's browser during provisioning could silently POST to http://192.168.4.1/save in
// the background and rewrite the collector host/token. Origin (sent by browsers on
// cross-origin POSTs, and by modern browsers on same-origin ones too) must exactly match
// our own origin when present; when it's absent (older/simple form submits), Referer must
// at least point back at us. Rejecting when both are absent is the safe default — a
// legitimate browser POST from our own served form always sends one or the other.
static bool origin_ok(httpd_req_t *req)
{
    char buf[64];
    if (httpd_req_get_hdr_value_str(req, "Origin", buf, sizeof buf) == ESP_OK) {
        return strcmp(buf, "http://192.168.4.1") == 0;
    }
    if (httpd_req_get_hdr_value_str(req, "Referer", buf, sizeof buf) == ESP_OK) {
        return strncmp(buf, "http://192.168.4.1/", 19) == 0;
    }
    return false; // neither header present: fail closed
}

static esp_err_t save_record(httpd_req_t *req, const char *body, netcfg_t *cfg)
{
    netcfg_t stored;
    uint64_t generation = netcfg_setup_enrollment(&stored);
    char reason[NETCFG_PORTAL_ERR_CAP];
    bool decoded = netcfg_portal_decode(body, generation ? &stored : NULL, cfg, reason, sizeof reason);
    netcfg_setup_clear(&stored, sizeof stored);
    if (!decoded) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, reason);
        return ESP_FAIL;
    }
#if CONFIG_NVF_BOARD_GNSS_COLOR
    if (!netcfg_prov_browser_ready()) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "Station app setup is in progress. Finish there or restart the station.");
        return ESP_FAIL;
    }
#endif
    if (!verify_network(cfg)) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "Could not join Wi-Fi. Check the network name and password, then try again.");
        return ESP_FAIL;
    }
    if (netcfg_board().sensor_settings && save_sensor_settings(req, body) != ESP_OK) {
        (void)esp_wifi_disconnect();
        return ESP_FAIL;
    }
    esp_err_t err = netcfg_save_portal(cfg, generation);
    if (err != ESP_OK) {
        (void)esp_wifi_disconnect();
        httpd_resp_send_err(req, HTTPD_500_INTERNAL_SERVER_ERROR, "Could not confirm the save. Reload setup and try again.");
        return err;
    }
    BaseType_t started = xTaskCreate(restart_task, "restart", 2048, NULL, 5, NULL);
    const char *message = started == pdPASS
        ? "<h1>Restarting your station</h1><p>The setup network will close. Check the station for its collector connection.</p>"
        : "<h1>Settings saved</h1><p>Power-cycle the station to apply the new settings.</p>";
    ESP_LOGI(TAG, "provisioned, tunnel=%s, restart=%s", cfg->tunnel.enabled ? "on" : "off",
             started == pdPASS ? "scheduled" : "manual");
    httpd_resp_set_type(req, "text/html; charset=utf-8");
    // Inline a minimal result style since the AP may close before another request.
    httpd_resp_set_hdr(req, "Content-Security-Policy",
                       "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'");
    char page[560];
    snprintf(page, sizeof page, "<!doctype html><html lang=en><meta name=viewport content='width=device-width,initial-scale=1'>"
             "<title>NavListen</title><style>body{background:#0a0a1a;color:#e6edf3;font:17px/1.5 system-ui;"
             "margin:3em auto;padding:0 1.5em;max-width:26em}h1{font-size:1.5em;color:#bba6ff}</style>%s</html>", message);
    return httpd_resp_sendstr(req, page);
}


static esp_err_t save_post(httpd_req_t *req)
{
    if (!portal_request(req)) return ESP_FAIL;
    if (!origin_ok(req)) {
        httpd_resp_send_err(req, HTTPD_403_FORBIDDEN, "cross-origin request rejected");
        return ESP_FAIL;
    }
    if (req->content_len > SAVE_POST_BODY_CAP - 1) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "form too large");
        return ESP_FAIL;
    }

    char body[SAVE_POST_BODY_CAP];
    int total = 0;
    while (total < (int)req->content_len) {
        int r = httpd_req_recv(req, body + total, req->content_len - total);
        if (r <= 0) break;
        total += r;
    }
    body[total > 0 ? total : 0] = '\0';

    // Reject timeouts, disconnects and embedded NULs before parsing any fields.
    esp_err_t err;
    if (total != (int)req->content_len || memchr(body, 0, total)) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "incomplete form body");
        err = ESP_FAIL;
    } else {
        netcfg_t cfg;
        err = save_record(req, body, &cfg);
        netcfg_setup_clear(&cfg, sizeof cfg);
    }
    netcfg_setup_clear(body, sizeof body);
    return err;
}

// The setup web server. Over the SoftAP, app provisioning registers its endpoints here and
// keeps a pointer to this handle, so it lives for the rest of setup.
static httpd_handle_t s_portal;

static esp_err_t setup_connection(httpd_handle_t server, int fd)
{
    (void)server;
    esp_netif_t *ap = esp_netif_get_handle_from_ifkey("WIFI_AP_DEF");
    struct ifreq interface = {0};
    if (!ap || !nvf_socket_on_setup_ap(fd) ||
        esp_netif_get_netif_impl_name(ap, interface.ifr_name) != ESP_OK)
        return ESP_FAIL;
    return setsockopt(fd, SOL_SOCKET, SO_BINDTODEVICE, &interface, sizeof interface) == 0 ? ESP_OK : ESP_FAIL;
}

static esp_err_t portal_start(void)
{
    httpd_config_t hcfg = HTTPD_DEFAULT_CONFIG();
    // App provisioning adds routes to this server too. Apply the setup-AP
    // boundary when accepting the connection, before dispatching any route.
    hcfg.open_fn = setup_connection;
    // save_post keeps its locals on this task's stack: body[SAVE_POST_BODY_CAP] (4 KiB),
    // the decoder's pasted profile (1 KiB), two netcfg_t (~1.4 KiB) and scratch, and the
    // httpd default stack is 4096 — far too tight once httpd's own frames and the NVS/log
    // calls underneath the handler are added. Size it generously rather than heap-allocating
    // the body (the portal runs pre-provisioning, when RAM is otherwise idle). App
    // provisioning's Security 2 handshake runs on this task too.
    hcfg.stack_size = 14336;
    // Two form routes, CSS, JS, three OTA routes, five standard provisioning endpoints
    // and up to three station endpoints share the SoftAP HTTP server.
    hcfg.max_uri_handlers = 15;
    // A phone that leaves while the AP follows the station to another channel can strand
    // its sockets; reuse the oldest rather than refuse the next connection.
    hcfg.lru_purge_enable = true;
    ESP_RETURN_ON_ERROR(httpd_start(&s_portal, &hcfg), TAG, "start HTTP server");
    httpd_uri_t root = { .uri = "/", .method = HTTP_GET, .handler = root_get };
    httpd_uri_t save = { .uri = "/save", .method = HTTP_POST, .handler = save_post };
    ESP_RETURN_ON_ERROR(httpd_register_uri_handler(s_portal, &root), TAG, "register setup root");
    ESP_RETURN_ON_ERROR(httpd_register_uri_handler(s_portal, &save), TAG, "register setup save");
    httpd_uri_t css = { .uri = "/setup.css", .method = HTTP_GET, .handler = asset_get, .user_ctx = (void *)setup_css };
    httpd_uri_t js = { .uri = "/setup.js", .method = HTTP_GET, .handler = asset_get, .user_ctx = (void *)setup_js };
    ESP_RETURN_ON_ERROR(httpd_register_uri_handler(s_portal, &css), TAG, "register setup style");
    ESP_RETURN_ON_ERROR(httpd_register_uri_handler(s_portal, &js), TAG, "register setup script");
    return nvf_ota_register_pairing(s_portal);
}

esp_err_t netcfg_label_status(char name[NETCFG_PROVISIONING_NAME_CAP])
{
    uint8_t mac[6];
    netcfg_setup_credentials_t setup;
    bool created;
    ESP_RETURN_ON_ERROR(esp_read_mac(mac, ESP_MAC_WIFI_SOFTAP), TAG, "read setup MAC");
    ESP_RETURN_ON_ERROR(netcfg_setup_name(mac, name), TAG, "format setup name");
    esp_err_t err = netcfg_setup_load_or_create(&setup, mac, NULL, &created);
    netcfg_setup_clear(&setup, sizeof setup);
    return err;
}

esp_err_t netcfg_label_install(const char *name, const char *password, bool replace)
{
    uint8_t mac[6];
    ESP_RETURN_ON_ERROR(esp_read_mac(mac, ESP_MAC_WIFI_SOFTAP), TAG, "read setup MAC");
    return netcfg_setup_install(mac, name, password, replace);
}

esp_err_t netcfg_start_provisioning(netcfg_provisioning_info_t *info)
{
    if (!info) return ESP_ERR_INVALID_ARG;
    memset(info, 0, sizeof *info);

    uint8_t mac[6] = {0};
    ESP_RETURN_ON_ERROR(esp_read_mac(mac, ESP_MAC_WIFI_SOFTAP), TAG, "read setup MAC");
    netcfg_setup_credentials_t setup;
    bool created = false;
    // The RF drivers are not running yet. Enable their boot-time entropy source
    // while a missing credential may be generated, and always disable it before
    // Wi-Fi or BLE starts.
    bool locked = esp_secure_boot_enabled();
    if (!locked) bootloader_random_enable();
    esp_err_t err = netcfg_setup_load_or_create(&setup, mac, locked ? NULL : esp_random, &created);
    if (!locked) bootloader_random_disable();
    ESP_RETURN_ON_ERROR(err, TAG, "load persistent setup credential");
#if NETCFG_BLE_PROVISIONING
    err = netcfg_setup_qr_payload(&setup, info->qr_payload, sizeof info->qr_payload);
#else
    err = netcfg_setup_wifi_qr_payload(&setup, info->qr_payload, sizeof info->qr_payload);
#endif
    ESP_RETURN_ON_ERROR(err, TAG, "format setup QR payload");
    snprintf(info->name, sizeof info->name, "%s", setup.name);
    snprintf(info->password, sizeof info->password, "%s", setup.password);
    info->credential_created = created;

    ESP_RETURN_ON_ERROR(esp_netif_init(), TAG, "initialize network stack");
    ESP_RETURN_ON_ERROR(esp_event_loop_create_default(), TAG, "create event loop");
    memcpy(portal_name, info->name, sizeof portal_name);
    // Both setup paths verify the submitted network before saving.
    esp_netif_t *sta = esp_netif_create_default_wifi_sta();
    if (!sta) return ESP_ERR_NO_MEM;
    ESP_ERROR_CHECK_WITHOUT_ABORT(netcfg_apply_dhcp_hostname(sta));
    ESP_RETURN_ON_ERROR(esp_event_handler_register(IP_EVENT, IP_EVENT_STA_GOT_IP,
                        station_address, NULL), TAG, "register setup address event");
    if (!esp_netif_create_default_wifi_ap()) return ESP_ERR_NO_MEM;
    wifi_init_config_t ic = WIFI_INIT_CONFIG_DEFAULT();
    ESP_RETURN_ON_ERROR(esp_wifi_init(&ic), TAG, "initialize Wi-Fi");

    // The SoftAP is configured before anything starts Wi-Fi. A factory-fresh board's Wi-Fi
    // NVS holds ESP-IDF's open "ESP_xxxxxx" default, which the interface would beacon from
    // the moment it is raised until this configuration landed. The driver accepts an
    // interface's configuration only while the mode includes that interface, and a mode
    // applied to stopped Wi-Fi raises nothing, so the order is mode, configuration, start.
    // App provisioning starts Wi-Fi station-only and clears only the station credentials;
    // the AP configuration stays in the driver until APSTA raises it.
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_APSTA), TAG, "select setup AP");
    // App provisioning can leave a second copy of the previous station
    // credentials in driver NVS. An observer in setup no longer uses them.
    wifi_config_t ap = {0};
    ESP_RETURN_ON_ERROR(esp_wifi_set_config(WIFI_IF_STA, &ap), TAG, "forget previous Wi-Fi");
    ESP_RETURN_ON_ERROR(esp_wifi_set_storage(WIFI_STORAGE_RAM), TAG, "keep setup AP in RAM");
    memset(&ap, 0, sizeof ap);
    snprintf((char *)ap.ap.ssid, sizeof ap.ap.ssid, "%s", setup.name);
    ap.ap.ssid_len = strlen(setup.name);
    snprintf((char *)ap.ap.password, sizeof ap.ap.password, "%s", setup.password);
    ap.ap.max_connection = 2;
    ap.ap.authmode = WIFI_AUTH_WPA2_PSK;
    ap.ap.channel = 1;
    ESP_RETURN_ON_ERROR(esp_wifi_set_config(WIFI_IF_AP, &ap), TAG, "configure setup AP");

    // The portal starts first: over the SoftAP, app provisioning adds its endpoints to it.
    ESP_RETURN_ON_ERROR(portal_start(), TAG, "start setup HTTP server");

#if CONFIG_NVF_BOARD_GNSS_COLOR
    err = netcfg_prov_start(&setup, &s_portal);
    if (err == ESP_OK) {
        info->app_setup_active = true;
    } else {
        // The browser form remains usable even if app provisioning cannot allocate
        // resources or start. netcfg_prov_start leaves Wi-Fi stopped, and may leave routes
        // on the portal that lead into its freed state: replace the server.
        ESP_LOGE(TAG, "Station app setup unavailable (%s); continuing with the browser form",
                 esp_err_to_name(err));
        httpd_stop(s_portal);
        s_portal = NULL;
        ESP_RETURN_ON_ERROR(portal_start(), TAG, "restart setup HTTP server");
    }
#endif

    // With app provisioning active Wi-Fi is already running: over the SoftAP its scheme has
    // raised the AP, over BLE this raises it beside the station. Otherwise APSTA mode is
    // applied to stopped Wi-Fi and started. The SoftAP scheme configures its AP as WPA/WPA2
    // for five clients, so this AP's own configuration is applied again either way.
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_APSTA),
                        TAG, "enable setup AP");
    ESP_RETURN_ON_ERROR(esp_wifi_set_config(WIFI_IF_AP, &ap), TAG, "configure setup AP");
    if (!info->app_setup_active)
        ESP_RETURN_ON_ERROR(esp_wifi_start(), TAG, "start setup AP");

    // The password is returned for the local display and app_main's configured
    // setup-label logging policy. Development setup boots can reprint it.
    ESP_LOGI(TAG, "browser provisioning ready: SSID='%s' (pass %d chars) -> http://192.168.4.1/",
             setup.name, (int)strlen(setup.password));
    return ESP_OK;
}
