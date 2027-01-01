// Only the network monitor initiates a recovery. The Wi-Fi event loop owns
// joining, including the fallback if the selected AP disappears mid-scan.
#include "wifi_recovery.h"
#include "esp_log.h"
#include "esp_netif.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "ping/ping_sock.h"
#include "spool.h"
#include <stdatomic.h>

static const char *TAG = "wifi-recovery";
static portMUX_TYPE lock = portMUX_INITIALIZER_UNLOCKED;
static uint8_t preferred[6];
static bool pending;

static bool exchange_target(uint8_t *out, const uint8_t *in)
{
    portENTER_CRITICAL(&lock);
    bool found = pending;
    if (out && found) memcpy(out, preferred, 6);
    pending = in != NULL;
    if (in) memcpy(preferred, in, 6);
    portEXIT_CRITICAL(&lock);
    return found;
}

void wifi_reconnect(void)
{
    uint8_t target[6];
    bool select = exchange_target(target, NULL);
    wifi_config_t config;
    esp_err_t err = esp_wifi_get_config(WIFI_IF_STA, &config);
    if (err == ESP_OK && (select || config.sta.bssid_set)) {
        config.sta.bssid_set = select;
        if (select) memcpy(config.sta.bssid, target, 6);
        else memset(config.sta.bssid, 0, 6);
        config.sta.channel = 0;
        err = esp_wifi_set_config(WIFI_IF_STA, &config);
    }
    if (err != ESP_OK) ESP_LOGW(TAG, "station selection: %s", esp_err_to_name(err));
    err = esp_wifi_connect();
    if (err != ESP_OK) ESP_LOGW(TAG, "connect: %s", esp_err_to_name(err));
}

// The ping task publishes just the result. No driver call runs with a lock
// held. A partial batch (including a local send failure) proves no loss.
enum { IDLE = -1, RUNNING = -2 };
static atomic_int replies = IDLE;
static void probe_end(esp_ping_handle_t handle, void *arg)
{
    (void)arg;
    uint32_t sent = 0, received = 0;
    bool valid = esp_ping_get_profile(handle, ESP_PING_PROF_REQUEST, &sent, sizeof sent) == ESP_OK &&
        esp_ping_get_profile(handle, ESP_PING_PROF_REPLY, &received, sizeof received) == ESP_OK &&
        sent == WIFI_PROBES && received <= sent;
    esp_ping_delete_session(handle);
    atomic_store(&replies, valid ? (int)received : IDLE);
}

static void probe_gateway(void)
{
    esp_netif_t *sta = esp_netif_get_handle_from_ifkey("WIFI_STA_DEF");
    esp_netif_ip_info_t info;
    if (!sta || esp_netif_get_default_netif() != sta || esp_netif_get_ip_info(sta, &info) != ESP_OK ||
        !info.gw.addr || !info.netmask.addr || info.gw.addr == info.ip.addr ||
        ((info.ip.addr ^ info.gw.addr) & info.netmask.addr)) return;
    int index = esp_netif_get_netif_impl_index(sta);
    if (index <= 0) return;
    esp_ping_config_t config = ESP_PING_DEFAULT_CONFIG();
    config.interface = index;
    config.count = WIFI_PROBES;
    config.interval_ms = 700;
    config.timeout_ms = 600;
    ip_addr_set_ip4_u32(&config.target_addr, info.gw.addr);
    esp_ping_callbacks_t callbacks = {.on_ping_end = probe_end};
    esp_ping_handle_t handle;
    if (esp_ping_new_session(&config, &callbacks, &handle) != ESP_OK) return;
    atomic_store(&replies, RUNNING);
    if (esp_ping_start(handle) != ESP_OK) {
        esp_ping_delete_session(handle);
        atomic_store(&replies, IDLE);
    }
}

static void consider_rejoin(wifi_watch_t *watch, uint64_t now, int received)
{
    wifi_ap_record_t current, ap;
    if (esp_wifi_sta_get_ap_info(&current) != ESP_OK || !current.ssid[0]) return;
    // A filtered all-channel scan keeps other networks out of consideration.
    wifi_scan_config_t scan = {.ssid = current.ssid};
    if (esp_wifi_scan_start(&scan, true) != ESP_OK) return;
    int best = -128;
    uint8_t target[6];
    while (esp_wifi_scan_get_ap_record(&ap) == ESP_OK) {
        if (wifi_candidate(current.bssid, ap.bssid, ap.rssi, best, ap.authmode == current.authmode)) {
            best = ap.rssi;
            memcpy(target, ap.bssid, 6);
        }
    }
    esp_wifi_clear_ap_list();
    if (!wifi_should_rejoin(WIFI_PROBES, received, current.rssi, best)) return;
    // The scan ran concurrently with the pusher and the event loop.
    static nh_report_t latest;
    network_health_read(&latest);
    size_t queued;
    spool_stats(NULL, NULL, &queued);
    if (!queued || !wifi_still_stalled(&latest, watch) ||
        esp_wifi_sta_get_ap_info(&ap) != ESP_OK || memcmp(current.bssid, ap.bssid, 6)) return;
    ESP_LOGW(TAG, "delivery stalled, gateway replies %d/%d, RSSI %d, %s", received, WIFI_PROBES,
             current.rssi, best > -128 ? "trying another AP" : "rejoining");
    exchange_target(NULL, best > -128 ? target : NULL);
    if (esp_wifi_disconnect() != ESP_OK) {
        exchange_target(NULL, NULL);
        return;
    }
    watch->next = now + WIFI_COOLDOWN_MS;
    watch->waiting = false;
}

void wifi_recovery_poll(const nh_report_t *r, uint64_t now)
{
    static wifi_watch_t watch;
    int received = atomic_load(&replies);
    if (received == RUNNING) return;
    if (received >= 0) {
        atomic_store(&replies, IDLE);
        spool_gateway_probe((uint8_t)received);
        if (received <= WIFI_PROBES / 2 && wifi_still_stalled(r, &watch))
            consider_rejoin(&watch, now, received);
    }
    if (wifi_probe_due(&watch, r, now)) probe_gateway();
}
