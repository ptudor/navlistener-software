// netcfg — NVS config + SoftAP browser and Station app provisioning. See include/netcfg.h.

#include "netcfg.h"
#include "netcfg_serial.h"
#include "netcfg_form.h"
#include "netcfg_portal.h"
#include "netcfg_setup.h"
#include "sdkconfig.h"
#if CONFIG_NVF_BOARD_GNSS_COLOR
#include "netcfg_prov.h"
#endif
#include "sensor_settings.h"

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

// A Kconfig bool left at 'n' emits no #define.
#ifndef CONFIG_NVF_INSECURE
#define CONFIG_NVF_INSECURE 0
#endif
#ifndef CONFIG_NVF_ALLOW_INSECURE_PORTAL
#define CONFIG_NVF_ALLOW_INSECURE_PORTAL 0
#endif
#ifndef CONFIG_NVF_WIREGUARD
#define CONFIG_NVF_WIREGUARD 0
#endif

// --- provisioning portal -----------------------------------------------------------------

// the "Skip TLS verify" checkbox is a permanent, field-settable MITM downgrade —
// anyone who can reach the SoftAP portal during provisioning could flip it. It is compiled
// into the shipped portal only for a dev/bench build (CONFIG_NVF_ALLOW_INSECURE_PORTAL);
// production builds (the default) never expose the control, though the underlying NVS
// field/config struct is unchanged for bench use via NVF_INSECURE or a direct NVS write.
#if CONFIG_NVF_ALLOW_INSECURE_PORTAL
#define PORTAL_INSECURE_FIELD \
    "<label><input type=checkbox name=insecure style='width:auto'> Skip TLS verify (dev only)</label>"
#else
#define PORTAL_INSECURE_FIELD ""
#endif

// The optional WireGuard profile (ESP32-S3): the operator pastes the wg-quick .conf their
// collector operator generated, and the device parses and validates it (netcfg_tunnel).
// An empty box leaves the tunnel off and clears a stored one; a POST without the field
// keeps whatever is stored. The C6 build has no tunnel, so it has no field either.
#if CONFIG_NVF_WIREGUARD
#define PORTAL_TUNNEL_FIELD \
    "<label>WireGuard profile (optional: paste the .conf; AllowedIPs is the collector's /32)" \
    "<textarea name=wg rows=10 maxlength=1000 spellcheck=false autocomplete=off " \
    "placeholder='[Interface]&#10;PrivateKey = ...&#10;Address = 10.77.0.12/24&#10;&#10;" \
    "[Peer]&#10;PublicKey = ...&#10;Endpoint = wg.collector.invalid:51820&#10;" \
    "AllowedIPs = 10.77.0.1/32&#10;PersistentKeepalive = 25'></textarea></label>"
#else
#define PORTAL_TUNNEL_FIELD ""
#endif

// A board with a wired uplink runs without a Wi-Fi network (netcfg_validate).
static const char PORTAL_SSID_WIRED[] = "<label>WiFi SSID (optional: leave empty to use Ethernet only)"
    "<input name=ssid maxlength=32></label>";
static const char PORTAL_SSID_REQUIRED[] = "<label>WiFi SSID<input name=ssid maxlength=32 required></label>";

static const char PORTAL_HTML_OPEN[] =
    "<!doctype html><meta name=viewport content='width=device-width,initial-scale=1'>"
    "<title>navfeeder-esp setup</title>"
    "<style>body{font-family:sans-serif;max-width:32em;margin:2em auto;padding:0 1em}"
    "label{display:block;margin:.8em 0 .2em}input,textarea{width:100%;padding:.5em;box-sizing:border-box}"
    "textarea{font-family:monospace}fieldset{margin:1.5em 0}input[type=checkbox]{width:auto}"
    "button{margin-top:1.2em;padding:.7em 1.4em}</style>"
    "<h2>navfeeder-esp setup</h2>"
#if CONFIG_NVF_OTA
    "<p><a href='/ota/settings'>Firmware updates and automatic installation</a></p>"
#endif
    "<form method=POST action=/save>";
static const char PORTAL_HTML_COLLECTOR[] =
    "<label>WiFi password<input name=pass type=password maxlength=64></label>"
    "<label>Collector host<input name=host maxlength=63 required placeholder='collector.host.invalid'></label>"
    "<label>Collector port<input name=port type=number value=5580></label>";
static const char PORTAL_STATION_FIELD[] = "<label>Station id<input name=station maxlength=32 required></label>";
static const char PORTAL_HTML_CREDENTIAL[] =
    "<label>Bearer token<input name=token maxlength=128 required></label>"
    PORTAL_TUNNEL_FIELD
    PORTAL_INSECURE_FIELD;

// A commissioned board names itself, so the form shows the name instead of asking for one.
// The id is board-<kind>-<hex> from nvf_uid_observer: nothing in it needs HTML escaping.
static void portal_station_name(char *out, size_t cap, const char *observer)
{
    snprintf(out, cap, "<label>Station id</label><p><code>%s</code><br>"
                       "Named by this board's commissioning record. Enroll this name.</p>", observer);
}
static const char PORTAL_HTML_TAIL[] = "<button type=submit>Save &amp; reboot</button></form>";

// Per-unit sensor settings for a board that lists the sensors (netcfg_board), with the
// stored values selected. They are kept apart from the network record, so a network reset
// leaves them.
static void portal_sensor_fields(char *out, size_t cap)
{
    sensor_settings_t s;
    if (sensor_settings_load(&s) != ESP_OK) s = SENSOR_SETTINGS_DEFAULT;
    const char *on = " selected";
    snprintf(out, cap,
        "<label>Mains frequency where the thermocouple is used<select name=mains_hz>"
        "<option value=60%s>60 Hz</option><option value=50%s>50 Hz</option></select></label>"
        "<label>Motion profile<select name=motion>"
        "<option value=surface%s>Surface: vehicles and vessels (12.5 Hz still, 50 Hz moving)</option>"
        "<option value=aerial%s>Aerial: aircraft and drones (12.5 Hz still, 100 Hz moving)</option>"
        "</select></label>",
        s.mains_hz == 60 ? on : "", s.mains_hz == 50 ? on : "",
        s.motion == SENSOR_MOTION_SURFACE ? on : "", s.motion == SENSOR_MOTION_AERIAL ? on : "");
}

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

static esp_err_t portal_sharing(httpd_req_t *req)
{
    static const char *const labels[] = {
        "Receiver position and height", "Satellite azimuth and elevation",
        "Pseudorange residuals", "Raw pseudoranges", "Carrier phase",
        "Signal strength (C/N0)", "Environmental sensors, including pressure",
    };
    uint8_t mask = netcfg_setup_withhold();
    char line[256];
    snprintf(line, sizeof line,
        "<fieldset id=uploads><legend>Share with the collector</legend>"
        "<input type=hidden name=sharing value=1>"
        "<button type=button onclick='preset(0)'>Full</button> "
        "<button type=button onclick='preset(%u)'>Limited</button>", SHARING_LIMITED);
    esp_err_t err = httpd_resp_send_chunk(req, line, HTTPD_RESP_USE_STRLEN);
    for (unsigned i = 0; err == ESP_OK && i < sizeof labels / sizeof labels[0]; i++) {
        snprintf(line, sizeof line, "<label><input type=checkbox name=share%u value=1%s> %s</label>",
                 i, mask & (1u << i) ? "" : " checked", labels[i]);
        err = httpd_resp_send_chunk(req, line, HTTPD_RESP_USE_STRLEN);
    }
    if (err != ESP_OK) return err;
    return httpd_resp_send_chunk(req,
        "<p>Limited keeps receiver coordinates, raw ranges and phase off the collector. "
        "Angles and residuals can still reveal location. Adjust individual checks as needed.</p>"
        "<p>Broadcast navigation and station health stay on. P3 raw measurements require pseudoranges, phase and signal strength together. "
        "The optional local recorder mirror is separate and unfiltered.</p></fieldset>"
        "<script>function preset(m){document.querySelectorAll('#uploads input[type=checkbox]')"
        ".forEach((box,i)=>box.checked=!(m&(1<<i)))}</script>", HTTPD_RESP_USE_STRLEN);
}

static esp_err_t root_get(httpd_req_t *req)
{
    if (!nvf_socket_on_setup_ap(httpd_req_to_sockfd(req))) {
        httpd_resp_send_err(req, HTTPD_403_FORBIDDEN,
                            "setup requires the provisioning AP");
        return ESP_FAIL;
    }
    httpd_resp_set_type(req, "text/html");
    const netcfg_board_t board = netcfg_board();
    esp_err_t err = httpd_resp_send_chunk(req, PORTAL_HTML_OPEN, HTTPD_RESP_USE_STRLEN);
    if (err == ESP_OK)
        err = httpd_resp_send_chunk(req, board.wired_uplink ? PORTAL_SSID_WIRED : PORTAL_SSID_REQUIRED,
                                    HTTPD_RESP_USE_STRLEN);
    if (err == ESP_OK) err = httpd_resp_send_chunk(req, PORTAL_HTML_COLLECTOR, HTTPD_RESP_USE_STRLEN);
    if (err == ESP_OK && board.observer[0]) {
        char station[sizeof board.observer + 128];
        portal_station_name(station, sizeof station, board.observer);
        err = httpd_resp_send_chunk(req, station, HTTPD_RESP_USE_STRLEN);
    } else if (err == ESP_OK) {
        err = httpd_resp_send_chunk(req, PORTAL_STATION_FIELD, HTTPD_RESP_USE_STRLEN);
    }
    if (err == ESP_OK) err = httpd_resp_send_chunk(req, PORTAL_HTML_CREDENTIAL, HTTPD_RESP_USE_STRLEN);
    if (err == ESP_OK) err = portal_sharing(req);
    if (err == ESP_OK && board.sensor_settings) {
        char sensors[640];
        portal_sensor_fields(sensors, sizeof sensors);
        err = httpd_resp_send_chunk(req, sensors, HTTPD_RESP_USE_STRLEN);
    }
    if (err == ESP_OK) err = httpd_resp_send_chunk(req, PORTAL_HTML_TAIL, HTTPD_RESP_USE_STRLEN);
    if (err == ESP_OK) err = httpd_resp_send_chunk(req, NULL, 0);
    return err;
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

static esp_err_t save_post(httpd_req_t *req)
{
    if (!nvf_socket_on_setup_ap(httpd_req_to_sockfd(req))) {
        httpd_resp_send_err(req, HTTPD_403_FORBIDDEN,
                            "setup requires the provisioning AP");
        return ESP_FAIL;
    }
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
    while (total < (int)sizeof(body) - 1) {
        int r = httpd_req_recv(req, body + total, sizeof(body) - 1 - total);
        if (r <= 0) break;
        total += r;
    }
    body[total > 0 ? total : 0] = '\0';

    // the read loop breaks on r<=0, which includes httpd's recv timeout and peer
    // disconnect — a lost TCP segment yields a body cut mid-value. Reject a short read before
    // parsing, or a truncated ssid+host could persist a provisioned-but-unconnectable config
    // that never re-raises the portal (recoverable only by an NVS erase).
    if (total != (int)req->content_len) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, "incomplete form body");
        return ESP_FAIL;
    }

    // Every field of the record starts empty (netcfg_portal_decode): a POST that omits one
    // — a crafted request, or a stale page — must not commit whatever the development
    // Kconfig holds, which is what seeding the record from netcfg_load() did, and the
    // compiled NVF_INSECURE default must not reach NVS. Older forms retain
    // the stored tunnel and sharing settings when those sections are absent.
    // The decoder refuses the whole POST before anything reaches
    // NVS, with the field named and no submitted bytes echoed, under the same rule
    // netcfg_load applies at boot — saving a config the boot path would reject is how a
    // unit ends up unprovisionable without a serial cable.
    netcfg_t stored, cfg;
    (void)netcfg_load(&stored, NULL, 0); // an INVALID stored config is the normal case here
    char reason[NETCFG_PORTAL_ERR_CAP];
    bool decoded = netcfg_portal_decode(body, &stored.tunnel, &cfg, reason, sizeof reason);
    memset(&stored, 0, sizeof stored);
    if (!decoded) {
        httpd_resp_send_err(req, HTTPD_400_BAD_REQUEST, reason);
        return ESP_FAIL;
    }
    // A board that lists no sensors with settings keeps its stored ones whatever the form
    // carries. They are saved before the network record, so a refused sensor setting leaves
    // the whole form to be submitted again.
    if (netcfg_board().sensor_settings && save_sensor_settings(req, body) != ESP_OK) return ESP_FAIL;

    esp_err_t err = netcfg_save(&cfg);
    if (err != ESP_OK) {
        httpd_resp_send_err(req, HTTPD_500_INTERNAL_SERVER_ERROR, "save failed");
        return err;
    }
    // schedule the reboot BEFORE promising it. The return value used
    // to be discarded, so under heap/task exhaustion the config was committed and
    // the operator was told the unit was rebooting while it sat in provisioning
    // mode indefinitely, waiting for a power cycle nobody knew to perform. The
    // save is atomic and already succeeded, so it is never rolled back; only the
    // message changes. restart_task's own delay is what lets the response flush.
    BaseType_t started = xTaskCreate(restart_task, "restart", 2048, NULL, 5, NULL);
    httpd_resp_set_type(req, "text/html");
    if (started != pdPASS) {
        ESP_LOGE(TAG, "configuration saved but the restart task could not be created; "
                      "power-cycle the device to apply it");
        httpd_resp_sendstr(req, "<meta name=viewport content='width=device-width'>"
                                "<h3>Saved, but the reboot could not be scheduled.</h3>"
                                "<p>Power-cycle the device to apply the new configuration.</p>");
        return ESP_OK;
    }
    httpd_resp_sendstr(req, "<meta name=viewport content='width=device-width'>"
                            "<h3>Saved. Rebooting into station mode...</h3>");
    ESP_LOGI(TAG, "provisioned: ssid='%s' host='%s:%d' station='%s'%s — rebooting",
             cfg.wifi_ssid, cfg.host, cfg.port, netcfg_station(&cfg),
             cfg.tunnel.enabled ? " tunnel=on" : "");
    return ESP_OK;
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
    hcfg.stack_size = 12288;
    // Two form routes, three OTA routes, five standard provisioning endpoints
    // and up to three station endpoints share the SoftAP HTTP server.
    hcfg.max_uri_handlers = 13;
    // A phone that leaves while the AP follows the station to another channel can strand
    // its sockets; reuse the oldest rather than refuse the next connection.
    hcfg.lru_purge_enable = true;
    ESP_RETURN_ON_ERROR(httpd_start(&s_portal, &hcfg), TAG, "start HTTP server");
    httpd_uri_t root = { .uri = "/", .method = HTTP_GET, .handler = root_get };
    httpd_uri_t save = { .uri = "/save", .method = HTTP_POST, .handler = save_post };
    ESP_RETURN_ON_ERROR(httpd_register_uri_handler(s_portal, &root), TAG, "register setup root");
    ESP_RETURN_ON_ERROR(httpd_register_uri_handler(s_portal, &save), TAG, "register setup save");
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
#if CONFIG_NVF_BOARD_GNSS_COLOR
    // App provisioning verifies the submitted network by joining it as a station.
    esp_netif_t *sta = esp_netif_create_default_wifi_sta();
    if (!sta) return ESP_ERR_NO_MEM;
    ESP_ERROR_CHECK_WITHOUT_ABORT(netcfg_apply_dhcp_hostname(sta));
#endif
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
    wifi_config_t ap = {0};
    snprintf((char *)ap.ap.ssid, sizeof ap.ap.ssid, "%s", setup.name);
    ap.ap.ssid_len = strlen(setup.name);
    snprintf((char *)ap.ap.password, sizeof ap.ap.password, "%s", setup.password);
    ap.ap.max_connection = 2;
    ap.ap.authmode = WIFI_AUTH_WPA2_PSK;
    ap.ap.channel = 1;
#if CONFIG_NVF_BOARD_GNSS_COLOR
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_APSTA), TAG, "select setup AP");
#else
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_AP), TAG, "select setup AP");
#endif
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
    // raised the AP, over BLE this raises it beside the station. Otherwise the AP-only mode is
    // applied to stopped Wi-Fi and started. The SoftAP scheme configures its AP as WPA/WPA2
    // for five clients, so this AP's own configuration is applied again either way.
    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(info->app_setup_active ? WIFI_MODE_APSTA : WIFI_MODE_AP),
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
