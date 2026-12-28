// navfeeder-esp — app entry point.
//
// Ties the pipeline together: uplink -> UART producer (u-blox bytes) -> ubx framer ->
// GNF1 record -> spool -> TLS pusher -> the navlistener collector. All decode + orbit math is
// central in the collector (docs/DESIGN.md §1); this box just frames and forwards. A UI task
// mirrors state to the LCD dashboard + the WS2812 status LED.
//
// The uplink is the Wi-Fi station and, on a board with an Ethernet port, the wired link,
// which carries the default route whenever it has an address.
//
// Config is NVS-first, with Kconfig values only as a development fallback. A board without a
// complete configuration starts encrypted BLE provisioning and a protected SoftAP browser
// fallback. Their persistent setup credential comes from the device label.

#include <stdatomic.h>
#include <stdio.h>
#include <string.h>
#include <time.h>

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "driver/gpio.h"
#include "driver/uart.h"
#include "esp_log.h"
#include "esp_mac.h"
#include "esp_random.h" // esp_fill_random (regression fix session identity)
#include "esp_system.h" // esp_restart
#include "esp_secure_boot.h"
#include "esp_ota_ops.h"
#if defined(CONFIG_MBEDTLS_CUSTOM_MEM_ALLOC) && defined(CONFIG_SPIRAM)
#include "esp_heap_caps.h"
#include "mbedtls/platform.h"
#endif
#include "esp_task_wdt.h" // task watchdog subscription
#include "esp_event.h"
#include "esp_netif.h"
#include "esp_wifi.h"
#include "nvs_flash.h"

#include "ubx.h"
#include "receiver.h"
#include "receiver_mirror.h"
#include "ota.h"
#include "update_runtime.h"
#include "spool.h"
#include "pusher.h"
#include "tunnel.h"
#include "display_st7789.h"
#include "status_led.h"
#include "netcfg.h"
#include "netcfg_serial.h"
#include "config_recovery.h"
#include "hardware_manifest.h"
#include "panel_control.h"
#include "board.h"
#include "journal.h"
#include "reception_runtime.h"
#include "mcu_identity.h"
#include "commission.h"
#include "observer_tls.h"
#include "observer_oled.h"
#include "observer_time.h"
#include "network_health.h"
#include "network_monitor.h"
#include "wifi_recovery.h"
#include "esp_timer.h"
#if CONFIG_NVF_ETHERNET_W5500
#include "esp_eth.h"
#include "ethernet.h"
#endif

static const char *TAG = "navfeeder";

// Each link with an address sets its bit; the observer is online while any is set.
enum { UPLINK_WIFI = 1u, UPLINK_ETHERNET = 2u };
static atomic_uint s_uplinks;
static void uplink_set(unsigned link, bool up)
{
    if (up) atomic_fetch_or_explicit(&s_uplinks, link, memory_order_relaxed);
    else atomic_fetch_and_explicit(&s_uplinks, ~link, memory_order_relaxed);
}
static uint64_t update_synced_time(void) {
    uint8_t source;
    uint64_t ns=observer_time_capture(&source);
    return source>1 ? ns/1000000000ULL : 0;
}
static bool uplink_online(void) { return atomic_load_explicit(&s_uplinks, memory_order_relaxed) != 0; }
static atomic_bool s_config_reset_armed;
static bool config_reset_armed(void) { return atomic_load_explicit(&s_config_reset_armed, memory_order_relaxed); }
static char s_collector[80];      // "host:port" once provisioned, else empty
static netcfg_t g_cfg;            // live config (NVS over Kconfig defaults)
static ubx_parser_t s_parser;     // static: its buffers are too large for a task stack

// Re-read every physical identity before each TLS session presents evidence. An installed
// record is not a permanent cache of trust: a replaced/missing component suppresses evidence.
static size_t session_evidence(const uint8_t *exported, uint8_t *out, size_t cap)
{
    observer_board_identity_t board;
    observer_board_identity(&board);
    nvf_live_identity_t live = {
        .atecc_valid = board.atecc_valid, .board_valid = board.board_valid,
        .revision_valid = board.revision_valid, .board_rev = board.revision,
        .attestation_valid = board.attestation_valid,
    };
    memcpy(live.atecc_serial, board.atecc_serial, sizeof live.atecc_serial);
    memcpy(live.board_uid, board.board_uid, sizeof live.board_uid);
    memcpy(live.attestation_record, board.attestation, sizeof live.attestation_record);
    live.mac_valid = esp_efuse_mac_get_default(live.mcu_mac) == ESP_OK;
    return nvf_mcu_identity_evidence(exported, out, cap, &live);
}

#ifndef CONFIG_NVF_CONFIG_RESET_GPIO
// Older generated sdkconfig files predate the option. Fail closed rather than treating an
// undefined preprocessor symbol as numeric zero and unexpectedly claiming GPIO0.
#define CONFIG_NVF_CONFIG_RESET_GPIO -1
#endif

#ifndef CONFIG_NVF_MANIFEST_FACTORY_INIT
// Kconfig does not emit a C macro for a disabled bool. Keep the call site a
// literal false in ordinary builds instead of requiring scattered #ifdefs.
#define CONFIG_NVF_MANIFEST_FACTORY_INIT 0
#endif
#ifndef CONFIG_NVF_MANIFEST_FACTORY_CORRECT
#define CONFIG_NVF_MANIFEST_FACTORY_CORRECT 0
#endif

#if CONFIG_NVF_CONFIG_RESET_GPIO >= 0
#define CONFIG_RESET_POLL_MS 20u

// config_reset_task recognizes the destructive gesture independently of Wi-Fi/link state,
// so a complete-but-wrong configuration remains recoverable. GPIO0 is sampled only after
// ROM has already latched the S3 boot straps; holding it across reset still enters the ROM
// downloader and never reaches this task, which is the intended emergency fallback.
static esp_err_t configure_boot_button(void)
{
    const gpio_num_t pin = (gpio_num_t)CONFIG_NVF_CONFIG_RESET_GPIO;
    const gpio_config_t button = {
        .pin_bit_mask = 1ULL << pin,
        .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_DISABLE,   // the schematic supplies a 10 kΩ pull-up
        .pull_down_en = GPIO_PULLDOWN_DISABLE,
        .intr_type = GPIO_INTR_DISABLE,
    };
    return gpio_config(&button);
}

static void config_reset_task(void *arg)
{
    (void)arg;
    const gpio_num_t pin = (gpio_num_t)CONFIG_NVF_CONFIG_RESET_GPIO;
    esp_err_t err = configure_boot_button();
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "configuration-reset GPIO %d init failed: %s", (int)pin,
                 esp_err_to_name(err));
        vTaskDelete(NULL);
        return;
    }

    config_recovery_t gesture;
    config_recovery_init(&gesture);
    panel_button_t short_press = {0};
    // A short press steps the panel brightness on a board without its own preset button, and
    // on the others the status display's page, where one is fitted.
    const observer_board_t *board = observer_board_current();
    const bool steps_brightness = board && board->boot_steps_brightness;
    ESP_LOGI(TAG, "BOOT controls ready on GPIO%d", (int)pin);
    for (;;) {
        bool pressed = gpio_get_level(pin) == 0;
        if (panel_button_short_press(&short_press, pressed, CONFIG_RESET_POLL_MS)) {
            if (steps_brightness) observer_board_cycle_brightness();
            else observer_oled_next_page();
        }
        config_recovery_event_t event =
            config_recovery_update(&gesture, pressed, CONFIG_RESET_POLL_MS);
        if (event == CONFIG_RECOVERY_EVENT_ARMED) {
            atomic_store_explicit(&s_config_reset_armed, true, memory_order_relaxed);
            ESP_LOGW(TAG, "configuration reset armed; release BOOT to erase settings");
        } else if (event == CONFIG_RECOVERY_EVENT_CONFIRMED) {
            ESP_LOGW(TAG, "physical configuration reset confirmed; erasing navfeeder settings");
            err = netcfg_reset_provisioning();
            if (err != ESP_OK) {
                atomic_store_explicit(&s_config_reset_armed, false, memory_order_relaxed);
                ESP_LOGE(TAG, "configuration reset failed: %s", esp_err_to_name(err));
            } else {
                // Give the display/RMT transfer and the final log line time to complete. The
                // reset marker suppresses compiled defaults, so the next boot enters setup.
                vTaskDelay(pdMS_TO_TICKS(250));
                esp_restart();
            }
        }
        vTaskDelay(pdMS_TO_TICKS(CONFIG_RESET_POLL_MS));
    }
}

static void config_reset_start(void)
{
    // 4 KiB, not 3: since regression fix netcfg_reset_provisioning() encodes and
    // CRCs the 348-byte record on the stack (replace + read_record frames
    // ~1.4 KiB measured with -fstack-usage) on top of the ESP-IDF NVS write
    // path — and this is the recovery gesture an operator reaches for when
    // the unit is already misbehaving, so it must not be the task that
    // overflows.
    if (xTaskCreate(config_reset_task, "cfg_reset", 4096, NULL, 5, NULL) != pdPASS)
        ESP_LOGE(TAG, "failed to create configuration-reset task");
}
#else
static void config_reset_start(void)
{
    ESP_LOGI(TAG, "runtime configuration reset disabled for this board target");
}
#endif

// s_session is the GNF1 boot/session identity sent in every HELLO : 32 hex
// characters, the same shape navfeeder.c mints. Written once by session_init() during
// single-threaded startup, read-only afterwards (the pusher takes its own copy).
//
// WHY a NEW value every boot, unconditionally: the collector's replay-dedup key is
// (observer, session, seq), and it must change exactly when the feeder's DATA sequence space
// restarts from zero. The C feeder can *re-use* a session because it persists one in its disk
// spool header and resumes the sequence with it; navfeeder-esp cannot and must not — its
// spool is a RAM-only ring (regression fix / regression fix, spool.h), so every reboot both empties the
// ring and restarts seq at 0. Minting fresh here is precisely what makes that acceptable:
// post-reboot frames land in a brand-new sequence space instead of colliding with the
// previous boot's durable ledger rows and being silently discarded as replays. It is also
// mandatory on the wire — since the 2026-07-31 GNF1 contract revision the collector rejects a
// HELLO without a valid session (`{"ok":false,"error":"missing or invalid session"}`).
static char s_session[33];        // 32 hex chars + NUL (wire.SessionMaxLen is 64)

static void session_init(void)
{
    // Called AFTER network_start(): esp_random()/esp_fill_random only guarantee true random
    // numbers while the RF subsystem is enabled (ESP-IDF "Random Number Generation"), and the
    // one property this value must have is that it differs from the previous boot's — a
    // deterministic pre-RF seed would silently reinstate the exact collision regression fix fixes.
    uint8_t b[16];
    esp_fill_random(b, sizeof b);
    for (size_t i = 0; i < sizeof b; i++)
        snprintf(s_session + 2 * i, 3, "%02x", b[i]);
}

// Use a plausible system clock for reception timestamps. The time service can
// bootstrap it from qualified GNSS or RTC continuity; SNTP also supplies time.
// Solution records separately carry their clock origin for replay evidence.
static uint64_t app_now_ns(void)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_REALTIME, &ts) == 0 && ts.tv_sec >= 1704067200 && ts.tv_sec < 4102444800LL)
        return (uint64_t)ts.tv_sec * 1000000000ull + (uint64_t)ts.tv_nsec;
    return 0;
}

// on_record hands each framed GNF1 record to the spool, which the pusher drains.
static void on_record(const uint8_t *record, size_t record_len, void *ctx)
{
    (void)ctx;
    spool_append(record, (uint32_t)record_len);
}

// ui_task refreshes the LCD dashboard + the status LED and logs a heartbeat every 2 s.
static void ui_task(void *arg)
{
    ubx_parser_t *p = arg;
    uint32_t last_nav = 0;
    led_state_t last_led = LED_BOOT;
    for (;;) {
        if (atomic_load_explicit(&s_config_reset_armed, memory_order_relaxed)) {
            // The erase happens only on release. Until then this persistent screen/color is
            // the operator's chance to cancel by power-cycling without releasing into the app.
            display_show_config_reset_armed();
            status_led_set_rgb(255, 0, 255); // magenta: deliberately unlike every run state
            vTaskDelay(pdMS_TO_TICKS(200));
            continue;
        }

        uint64_t dropped = 0;
        size_t depth = 0;
        spool_stats(NULL, &dropped, &depth);
        size_t used = 0, capacity = 0;
        bool psram = false;
        spool_memory_stats(&used, &capacity, &psram);
        // relaxed atomic loads — rx_task increments these concurrently.
        uint32_t nav = atomic_load_explicit(&p->frames_nav, memory_order_relaxed);
        uint32_t telem = atomic_load_explicit(&p->frames_telem, memory_order_relaxed);
        uint32_t bad_ck = atomic_load_explicit(&p->bad_checksum, memory_order_relaxed);
        bool link = pusher_connected();
        bool via_tunnel = pusher_via_tunnel();
        bool tunnel = tunnel_up();
        bool online = uplink_online();

        nvf_status_t st = {
            .station = netcfg_station(&g_cfg),
            .collector = s_collector[0] ? s_collector : NULL,
            .wifi_up = online,
            .link_up = link,
            .nav = nav,
            .nav_rate = nav - last_nav,
            .telem = telem,
            .bad_ck = bad_ck,
            .spool_depth = (unsigned)depth,
            .dropped = dropped,
        };
        display_render_status(&st);

        led_state_t ls = !online ? LED_NO_WIFI
                       : !link ? LED_NO_LINK
                       : depth > 0 ? LED_SPOOL_FILLING
                       : LED_STREAMING;
        if (ls != last_led) { status_led_state(ls); last_led = ls; }

        ESP_LOGI(TAG, "nav=%u (+%u) telem=%u bad_ck=%u spool=%u (%u/%u bytes %s) drop=%llu link=%s tunnel=%s",
                 (unsigned)nav, (unsigned)(nav - last_nav), (unsigned)telem,
                 (unsigned)bad_ck, (unsigned)depth, (unsigned)used, (unsigned)capacity,
                 psram ? "PSRAM" : "internal", (unsigned long long)dropped,
                 link ? (via_tunnel ? "up/tunnel" : "up/direct") : "down",
                 tunnel ? "up" : "down");
        last_nav = nav;
        vTaskDelay(pdMS_TO_TICKS(2000));
    }
}

// --- Uplink (NVS-first config; Kconfig values are the development fallback) --------------

// The station joins only a configured network. Without one (a wired-only board) it still
// runs: the RF subsystem is the RNG's entropy source, which TLS and the per-boot session
// need, and an idle station that never scans or associates does not transmit.
static bool s_wifi_joins;

static void wifi_event_handler(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    (void)arg;
    if (base == WIFI_EVENT && id == WIFI_EVENT_STA_START) {
        if (s_wifi_joins) esp_wifi_connect();
    } else if (base == WIFI_EVENT && id == WIFI_EVENT_STA_CONNECTED) {
        network_health_event(NH_ASSOCIATED,NH_WIFI,0,0,esp_timer_get_time()/1000);
    } else if (base == WIFI_EVENT && id == WIFI_EVENT_STA_DISCONNECTED) {
        const wifi_event_sta_disconnected_t *ev=data;
        network_health_event(NH_WIFI_DISCONNECTED,NH_WIFI,ev?ev->reason:0,ev?ev->rssi:127,esp_timer_get_time()/1000);
        uplink_set(UPLINK_WIFI, false);
        if (s_wifi_joins) {
            ESP_LOGW(TAG, "wifi disconnected: reason=%u RSSI=%d dBm; reconnecting",ev?ev->reason:0,ev?ev->rssi:127);
            wifi_reconnect();
        }
    } else if (base == IP_EVENT && id == IP_EVENT_STA_GOT_IP) {
        ip_event_got_ip_t *ev = data;
        uplink_set(UPLINK_WIFI, true);
        network_health_event(NH_WIFI_ADDRESS,NH_WIFI,0,0,esp_timer_get_time()/1000);
        ESP_LOGI(TAG, "wifi up: " IPSTR, IP2STR(&ev->ip_info.ip));
    } else if (base == IP_EVENT && id == IP_EVENT_STA_LOST_IP) {
        uplink_set(UPLINK_WIFI,false);
        network_health_event(NH_WIFI_LOST_IP,NH_WIFI,0,0,esp_timer_get_time()/1000);
    }
}

#if CONFIG_NVF_ETHERNET_W5500
static void ethernet_event_handler(void *arg, esp_event_base_t base, int32_t id, void *data)
{
    (void)arg;
    if (base == ETH_EVENT && id == ETHERNET_EVENT_CONNECTED) {
        network_health_event(NH_ETH_CONNECTED,NH_ETHERNET,0,0,esp_timer_get_time()/1000);
        ESP_LOGI(TAG, "ethernet link up");
    } else if (base == ETH_EVENT && id == ETHERNET_EVENT_DISCONNECTED) {
        network_health_event(NH_ETH_DISCONNECTED,NH_ETHERNET,0,0,esp_timer_get_time()/1000);
        uplink_set(UPLINK_ETHERNET, false);
        ESP_LOGW(TAG, "ethernet link down");
    } else if (base == IP_EVENT && id == IP_EVENT_ETH_GOT_IP) {
        network_health_event(NH_ETH_ADDRESS,NH_ETHERNET,0,0,esp_timer_get_time()/1000);
        ip_event_got_ip_t *ev = data;
        uplink_set(UPLINK_ETHERNET, true);
        ESP_LOGI(TAG, "ethernet up: " IPSTR, IP2STR(&ev->ip_info.ip));
    } else if (base == IP_EVENT && id == IP_EVENT_ETH_LOST_IP) {
        network_health_event(NH_ETH_LOST_IP,NH_ETHERNET,0,0,esp_timer_get_time()/1000);
        uplink_set(UPLINK_ETHERNET, false);
        ESP_LOGW(TAG, "ethernet lost its address");
    }
}

static void ethernet_uplink_start(void)
{
    ESP_ERROR_CHECK(esp_event_handler_instance_register(ETH_EVENT, ESP_EVENT_ANY_ID,
                                                        ethernet_event_handler, NULL, NULL));
    ESP_ERROR_CHECK(esp_event_handler_instance_register(IP_EVENT, IP_EVENT_ETH_GOT_IP,
                                                        ethernet_event_handler, NULL, NULL));
    ESP_ERROR_CHECK(esp_event_handler_instance_register(IP_EVENT, IP_EVENT_ETH_LOST_IP,
                                                        ethernet_event_handler, NULL, NULL));
    // A dead port leaves the unit on Wi-Fi, when one is configured.
    esp_err_t err = ethernet_start(observer_board_current());
    if(err!=ESP_OK)network_health_event(NH_ETH_FAILED,NH_ETHERNET,err,0,esp_timer_get_time()/1000);
    if (err != ESP_OK)
        ESP_LOGE(TAG, "ethernet unavailable (%s)%s", esp_err_to_name(err),
                 s_wifi_joins ? "; continuing on wifi" : "; no uplink until it is repaired");
}
#endif

static void network_start(void)
{
    ESP_ERROR_CHECK(esp_event_loop_create_default());
    s_wifi_joins = netcfg_has_wifi(&g_cfg);
    network_health_configure(s_wifi_joins,observer_board_wired_uplink());
#if CONFIG_NVF_ETHERNET_W5500
    if (observer_board_wired_uplink()) ethernet_uplink_start();
#endif
    esp_netif_t *sta = esp_netif_create_default_wifi_sta();
    ESP_ERROR_CHECK_WITHOUT_ABORT(netcfg_apply_dhcp_hostname(sta));
    wifi_init_config_t ic = WIFI_INIT_CONFIG_DEFAULT();
    ESP_ERROR_CHECK(esp_wifi_init(&ic));
    ESP_ERROR_CHECK(esp_event_handler_instance_register(WIFI_EVENT, ESP_EVENT_ANY_ID,
                                                        wifi_event_handler, NULL, NULL));
    ESP_ERROR_CHECK(esp_event_handler_instance_register(IP_EVENT, IP_EVENT_STA_GOT_IP,
                                                        wifi_event_handler, NULL, NULL));
    ESP_ERROR_CHECK(esp_event_handler_instance_register(IP_EVENT, IP_EVENT_STA_LOST_IP,
                                                        wifi_event_handler, NULL, NULL));
    wifi_config_t wc = {0};
    // wifi_sta_config_t's ssid[32]/password[64] accept a full-length, non-NUL-
    // terminated value (a 32-byte SSID, a 64-hex-char raw PSK) -- strlcpy always reserves a
    // byte for its own trailing NUL, silently dropping the last byte of exactly such a value
    // and making that network permanently unjoinable. memcpy a strnlen-bounded length
    // instead; wc is zero-initialized above, so a shorter value is still correctly
    // zero-padded (equivalent to NUL-terminated) past its own length.
    if (s_wifi_joins) {
        size_t ssid_len = strnlen(g_cfg.wifi_ssid, sizeof wc.sta.ssid);
        memcpy(wc.sta.ssid, g_cfg.wifi_ssid, ssid_len);
        size_t pass_len = strnlen(g_cfg.wifi_pass, sizeof wc.sta.password);
        memcpy(wc.sta.password, g_cfg.wifi_pass, pass_len);
    }
    ESP_ERROR_CHECK(esp_wifi_set_mode(WIFI_MODE_STA));
    // The provisioning record owns the credentials. Recovery targets last
    // for one association attempt and must never be persisted by the driver.
    ESP_ERROR_CHECK(esp_wifi_set_storage(WIFI_STORAGE_RAM));
    wc.sta.scan_method = WIFI_ALL_CHANNEL_SCAN;
    wc.sta.sort_method = WIFI_CONNECT_AP_BY_SIGNAL;
    ESP_ERROR_CHECK(esp_wifi_set_config(WIFI_IF_STA, &wc));
    ESP_ERROR_CHECK(esp_wifi_start());
}

static void confirm_startup(void)
{
    // Confirm local operation even before provisioning and without a GPS fix,
    // EEPROM or reachable collector. A wedged UART reader is a firmware fault.
    for (int i = 0; i < 30 && !receiver_alive(); i++) vTaskDelay(pdMS_TO_TICKS(100));
    if (!receiver_alive()) {
        ESP_LOGE(TAG, "receiver task did not become ready; rebooting");
        esp_restart();
    }
    esp_err_t confirm = nvf_ota_confirm_boot();
    if (confirm != ESP_OK) {
        // Only a trial boot whose update state could not be confirmed gets here. Leaving the
        // slot unconfirmed and restarting lets the bootloader roll back to the previous image;
        // an already valid or factory image never fails this call, so there is no boot loop.
        ESP_LOGE(TAG, "trial boot not confirmed (%s); restarting for rollback", esp_err_to_name(confirm));
        vTaskDelay(pdMS_TO_TICKS(1000));
        esp_restart();
    }
    ESP_LOGI(TAG, "startup stack minimum free=%u bytes",
             (unsigned)uxTaskGetStackHighWaterMark(NULL));
}

#if defined(CONFIG_MBEDTLS_CUSTOM_MEM_ALLOC) && defined(CONFIG_SPIRAM)
// Concurrent handshakes allocate many small certificate and crypto objects.
// Keep internal RAM available for Wi-Fi DMA throughout the handshake.
static void *tls_calloc(size_t count, size_t size)
{
    if (count && size > SIZE_MAX / count) return NULL;
    const uint32_t internal = MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT;
    const uint32_t external = MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT;
    if (nvf_mcu_identity_needs_internal_ram()) return heap_caps_calloc(count, size, internal);
    return heap_caps_calloc_prefer(count, size, 2, external, internal);
}
#endif

void app_main(void)
{
#if defined(CONFIG_MBEDTLS_CUSTOM_MEM_ALLOC) && defined(CONFIG_SPIRAM)
    ESP_ERROR_CHECK(mbedtls_platform_set_calloc_free(tls_calloc, heap_caps_free));
#endif
    journal_start();
    esp_err_t err = nvf_update_init_default_nvs();
    if (err == ESP_ERR_NVS_NO_FREE_PAGES || err == ESP_ERR_NVS_NEW_VERSION_FOUND) {
#if CONFIG_NVF_BOARD_GNSS_COLOR
        // The default NVS partition also holds the last adopted board
        // UID. Erasing it automatically would turn a previously
        // known blank/replaced EEPROM into an apparent first boot. Preserve
        // that safety boundary and require an explicit service operation.
        ESP_LOGE(TAG, "NVS requires whole-partition erase; refusing automatic "
                      "erase because it contains hardware identity history");
        ESP_ERROR_CHECK(err);
#else
        ESP_ERROR_CHECK(nvs_flash_erase());
        err = nvs_flash_init();
#endif
    }
    ESP_ERROR_CHECK(err);

    ESP_LOGI(TAG, "navfeeder-esp starting (GNF1 edge feeder for navlistener)");

#if CONFIG_NVF_BOARD_GNSS_COLOR
    hardware_manifest_result_t manifest={0};
    err = hardware_manifest_boot(CONFIG_NVF_MANIFEST_FACTORY_INIT, CONFIG_NVF_MANIFEST_FACTORY_CORRECT, &manifest);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "hardware manifest inspection failed: %s", esp_err_to_name(err));
        manifest.action = HARDWARE_MANIFEST_ACTION_IO_ERROR;
    } else if (manifest.action == HARDWARE_MANIFEST_ACTION_USE) {
        const eeprom_ic_descriptor_t *gps =
            eeprom_find_category(&manifest.capabilities, CAT_GPS);
        ESP_LOGI(TAG, "discovered GNSS main board revision %u with %u components%s%s",
                 manifest.capabilities.revision,
                 manifest.capabilities.component_count,
                 gps ? "; receiver " : "",
                 gps ? eeprom_ic_name(gps) : "");
    } else {
        ESP_LOGW(TAG, "hardware manifest unavailable: %s",
                 hardware_manifest_action_name(manifest.action));
    }
    observer_board_manifest(&manifest, app_now_ns);
#endif

    // Display + LED first, so the board shows life (and any problem) even if unprovisioned.
#if CONFIG_NVF_BOARD_GNSS_COLOR
    // This board has two TLC5916s and no LCD/WS2812. The Waveshare drivers'
    // GPIO6/GPIO7 pins conflict with this board's shared I2C bus.
    ESP_LOGI(TAG, "custom observer: Waveshare LCD/WS2812 drivers disabled");
#else
    if (display_init() != ESP_OK) ESP_LOGW(TAG, "display init failed — continuing headless");
    if (status_led_init() != ESP_OK) ESP_LOGW(TAG, "status LED init failed");
#endif

    if (!spool_init(CONFIG_NVF_SPOOL_FRAMES)) {
        ESP_LOGE(TAG, "spool init failed (cap=%d) — out of memory; rebooting", CONFIG_NVF_SPOOL_FRAMES);
        vTaskDelay(pdMS_TO_TICKS(250));
        esp_restart();
    }
    ubx_parser_init(&s_parser, on_record, app_now_ns, NULL);
    s_parser.solution_stamp=observer_time_capture;
    // The clock task can post an RTC or GNSS time to lwIP before a link is configured.
    ESP_ERROR_CHECK(esp_netif_init());
    // Priority 7 drains UART ahead of TLS work. Startup failure must not leave
    // a network-connected observer silently collecting no bytes.
    observer_time_start();
    ESP_ERROR_CHECK(receiver_start(&s_parser));
    if (observer_board_start() != ESP_OK)
        ESP_LOGW(TAG, "observer panel/diagnostics task unavailable");
    // The status display, on a board with a display header: fitted or not, the board runs.
    (void)observer_oled_start(config_reset_armed);
#if CONFIG_NVF_ETHERNET_W5500
    // Report the port identity at boot before starting its DHCP client.
    if (observer_board_wired_uplink()) (void)ethernet_identify(observer_board_current());
#endif

    nvf_update_hooks_t update_hooks={.online=uplink_online,.synced_time=update_synced_time,.durable_link=pusher_durable_connected,
        .pause=spool_pause_producers,.resume=spool_resume_producers,
        .mosaic=receiver_sbf()?receiver_mosaic_upgrade:NULL};
#if CONFIG_NVF_BOARD_GNSS_COLOR
    update_hooks.device.hardware_known=manifest.action==HARDWARE_MANIFEST_ACTION_USE && manifest.capabilities_valid && manifest.identity.board_valid;
    update_hooks.device.hardware_revision=manifest.capabilities.revision;
    memcpy(update_hooks.device.board_uid,manifest.identity.board_uid,NVF_BOARD_UID_SIZE);
#endif
    err=nvf_update_start(&update_hooks);
    if(err!=ESP_OK && err!=ESP_ERR_NOT_SUPPORTED)
        ESP_LOGW(TAG,"signed update service unavailable: %s",esp_err_to_name(err));
    // The microcontroller key and the commissioning record live beside the update state,
    // which the call above has just initialised. Keep a locked board off the
    // network if either store is unavailable, including during a trial boot.
    esp_err_t identity_err = nvf_mcu_identity_start();
    if (esp_secure_boot_enabled() && (identity_err != ESP_OK || err != ESP_OK || !nvf_update_boot_ready())) {
        ESP_LOGE(TAG, "locked trust storage unavailable, network disabled");
        esp_ota_img_states_t state;
        const esp_partition_t *running = esp_ota_get_running_partition();
        if (running && esp_ota_get_state_partition(running, &state) == ESP_OK &&
            state == ESP_OTA_IMG_PENDING_VERIFY) esp_restart();
        commission_console_start(LABEL_DISABLED);
        return;
    }

    // Config precedence: NVS (field-provisioned) over Kconfig defaults.
    // netcfg_load now applies the full station-mode rule (ssid/host/port/station/
    // token), not just "ssid and host are set", and names the field that failed. A unit
    // half-provisioned via Kconfig or external NVS tooling raises the portal instead of
    // looping forever on WiFi/TLS/auth with no way back except a serial cable.
    //
    // A commissioned board names itself: the collector accepts its evidence only under the
    // observer id its record names (board-<kind>-<serial>), so that is the station it connects
    // as, never a typed-in one. The name comes from the installed record rather than a live
    // EEPROM read, so a failed bus read cannot rename the unit; each session's evidence still
    // re-checks the live board before anything is presented.
    char cfg_err[NETCFG_ERR_CAP] = {0};
    netcfg_board_t board = {.wired_uplink = observer_board_wired_uplink(),
                            .sensor_settings = observer_board_sensor_settings()};
    uint8_t commissioning[NVF_COMMISSION_RECORD_SIZE];
    nvf_commission_statement_t commissioned;
    if (nvf_mcu_identity_record(commissioning) &&
        nvf_commission_record_parse(commissioning, sizeof commissioning, &commissioned))
        nvf_commission_observer_id(commissioned.board_uid, board.observer);
    netcfg_set_board(board);
    bool provisioned = netcfg_load(&g_cfg, cfg_err, sizeof cfg_err);
    if (provisioned) {
        if (!spool_set_sharing(g_cfg.withhold)) {
            ESP_LOGE(TAG, "cannot install upload settings, network disabled");
            return;
        }
        ESP_LOGI(TAG, "collector sharing %s (withheld 0x%02x), local recorder independent",
                 !g_cfg.withhold ? "Full" : g_cfg.withhold == SHARING_LIMITED ? "Limited" : "Custom",
                 g_cfg.withhold);
    }
    // A locked board never starts a portal with an unknown password. A
    // replacement additionally requires BOOT held during application startup
    // on an already unprovisioned board. Neither path runs a network service.
    if (!provisioned && esp_secure_boot_enabled()) {
        char name[NETCFG_PROVISIONING_NAME_CAP];
        esp_err_t label = netcfg_label_status(name);
        commission_label_mode_t mode = label == ESP_ERR_NVS_NOT_FOUND ? LABEL_INITIAL : LABEL_DISABLED;
#if CONFIG_NVF_CONFIG_RESET_GPIO >= 0
        if (label == ESP_OK && configure_boot_button() == ESP_OK &&
            !gpio_get_level(CONFIG_NVF_CONFIG_RESET_GPIO)) {
            vTaskDelay(pdMS_TO_TICKS(1000));
            if (!gpio_get_level(CONFIG_NVF_CONFIG_RESET_GPIO)) mode = LABEL_REPLACE;
        }
#endif
        if (mode != LABEL_DISABLED || label != ESP_OK) {
            if (mode == LABEL_DISABLED) {
                ESP_LOGE(TAG, "locked setup storage unavailable, USB diagnostics only");
            } else {
                ESP_LOGW(TAG, "setup AP off, release BOOT and install the private label for %s over USB", name);
            }
            commission_console_start(mode);
            return;
        }
    }
    commission_console_start(LABEL_DISABLED);
    // Where the BOOT button steps the panel brightness, it does so in setup mode too.
    // Start its task before the unprovisioned path returns to the portal.
    config_reset_start();
    if (!provisioned) {
        // Setup raises the WPA2 SoftAP, named and keyed by the persistent setup credential on
        // the physical label, with its browser portal and the Station app's encrypted
        // provisioning. A BLE build runs the app's provisioning over BLE instead.
        netcfg_provisioning_info_t setup;
        if (netcfg_start_provisioning(&setup) == ESP_OK) {
#if CONFIG_NVF_ETHERNET_W5500
            // The setup portal has created the event loop. A manifest-listed
            // Ethernet port can obtain its lease before collector enrollment.
            if (observer_board_wired_uplink()) {
                network_health_configure(false, true);
                ethernet_uplink_start();
            }
#endif
            // The status display names the setup network and the reason. The password stays
            // on the device label and in the paired app.
            observer_oled_setup(setup.name, cfg_err);
            status_led_state(LED_BOOT);
            // The reason goes on the panel too: "wifi ssid is empty" (a factory-fresh board)
            // and "bearer token is empty" (a half-provisioned one) are the same screen
            // otherwise, and the second is the one an operator would never guess.
            display_show_portal(setup.name, setup.password, cfg_err);
#if NETCFG_BLE_PROVISIONING
            ESP_LOGW(TAG, "unprovisioned (%s): %s; browser fallback AP '%s' at http://192.168.4.1/",
                     cfg_err, setup.app_setup_active ? "scan the device label in the Station app"
                                                     : "BLE unavailable",
                     setup.name);
#else
            ESP_LOGW(TAG, "unprovisioned (%s): scan the device label in the Station app, or join "
                          "setup AP '%s' with the label password and open http://192.168.4.1/%s",
                     cfg_err, setup.name,
                     setup.app_setup_active ? "" : " (Station app setup unavailable)");
#endif
#if !defined(CONFIG_SECURE_BOOT) || !CONFIG_SECURE_BOOT
            if (!esp_secure_boot_enabled() && setup.credential_created) {
                ESP_LOGW(TAG, "NEW SETUP LABEL — print and attach before deployment: %s",
                         setup.qr_payload);
#if CONFIG_NVF_SETUP_CONSOLE_PASSWORD
            } else if (!esp_secure_boot_enabled()) {
                ESP_LOGW(TAG, "DEVELOPMENT SETUP LABEL — persistent setup password: %s",
                         setup.qr_payload);
#endif
            }
#endif
            if (!display_is_ready()) {
                ESP_LOGW(TAG, "setup password is available from the physical label or paired app");
            }
            confirm_startup();
        } else {
            observer_oled_setup(NULL, cfg_err);
            ESP_LOGE(TAG, "provisioning portal failed to start");
        }
        return; // rx_task keeps counting frames; reboots into station mode after provisioning
    }

    // fill s_collector BEFORE ui_task starts reading it — otherwise the write races
    // the reader (formally UB; in practice a partial/empty collector string on one frame).
    snprintf(s_collector, sizeof s_collector, "%s:%d", g_cfg.host, g_cfg.port);
    observer_oled_provisioned(s_collector, netcfg_station(&g_cfg), netcfg_has_wifi(&g_cfg));
    // A station provisioned before the board was commissioned is left in NVS but never used.
    // Its enrollment token was issued for that name, so say which name is used instead.
    if (netcfg_commissioned()) {
        if (g_cfg.station[0])
            ESP_LOGW(TAG, "ignoring provisioned station '%s': this board is commissioned as '%s'; "
                          "provision it again with that name's enrollment token",
                     g_cfg.station, netcfg_station(&g_cfg));
        else
            ESP_LOGI(TAG, "station '%s' from the commissioning record", netcfg_station(&g_cfg));
    }
    // the UI is non-essential — log a create failure but keep forwarding.
    if (xTaskCreate(ui_task, "ui", 4096, &s_parser, 4, NULL) != pdPASS)
        ESP_LOGW(TAG, "failed to create ui task; continuing without the dashboard");
    network_start();
    err = nvf_ota_start();
    if (err != ESP_OK && err != ESP_ERR_NOT_SUPPORTED)
        ESP_LOGW(TAG, "OTA control unavailable (%s); pair through the provisioning AP", esp_err_to_name(err));

    // The optional WireGuard uplink. It waits for the uplink and time sync on its own; if it
    // cannot start (or this build has no tunnel support) the pusher simply keeps using the
    // public collector endpoint, which remains valid for every provisioned unit.
    if (g_cfg.tunnel.enabled) {
        err = tunnel_start(&g_cfg.tunnel, uplink_online);
        if (err != ESP_OK)
            ESP_LOGW(TAG, "WireGuard tunnel not started (%s); using the public collector endpoint",
                     esp_err_to_name(err));
    }

    // mint the boot session before the pusher can send its first HELLO (see
    // s_session). Logged because it is the field-side handle for "which boot's sequence space
    // is this?" when reading the collector's ingest log — it is an opaque per-boot label, not
    // a credential, so unlike the bearer token it is safe to print.
    session_init();
    ESP_LOGI(TAG, "session %s", s_session);

    pusher_cfg_t pc = {
        .host = g_cfg.host,
        .port = g_cfg.port,
        .token = g_cfg.token,
        .station = netcfg_station(&g_cfg),
        .feed = receiver_sbf() ? "sbf" : "ubx",
        .sbf_format = receiver_sbf() ? GNF1_SBF_FORMAT : 0,
        .session = s_session,
        .ca_pem = NULL, // P-hw: pin the collector CA; today rely on the Mozilla bundle or insecure
        .insecure = g_cfg.insecure,
        .prepare_client_tls = observer_tls_prepare,
        .client_tls_proved = observer_tls_proved,
        .renewal_csr = observer_tls_csr,
        .renewal_stage = observer_tls_stage,
        .renewal_confirm = observer_tls_confirm,
        .tunnel_host = tunnel_collector_address(), // NULL without a started tunnel
        .tunnel_up = tunnel_up,
        .update_control = nvf_update_control,
#if CONFIG_NVF_BOARD_GNSS_COLOR
        .attention_control = observer_attention_control,
        .reception_control = reception_control,
#endif
        .evidence = session_evidence,
        .hardware_trust = nvf_mcu_identity_verdict,
        .socket_interface = network_monitor_socket,
    };
    // retry pusher_start with backoff rather than spooling-until-overflow-and-never-
    // pushing on a transient boot OOM. pusher_cfg_free (fa67e92) leaves s_cfg zeroed, so
    // retry is safe. Bounded so a persistent failure eventually reboots to a clean slate.
    int delay_ms = 500;
    for (int attempt = 0; !pusher_start(&pc); attempt++) {
        ESP_LOGE(TAG, "failed to start pusher task (attempt %d)", attempt + 1);
        if (attempt >= 5) {
            ESP_LOGE(TAG, "pusher task will not start; rebooting");
            esp_restart();
        }
        vTaskDelay(pdMS_TO_TICKS(delay_ms));
        if ((delay_ms *= 2) > 8000) delay_ms = 8000;
    }
    network_monitor_start(app_now_ns);
    receiver_mirror_start();
    confirm_startup();
}
