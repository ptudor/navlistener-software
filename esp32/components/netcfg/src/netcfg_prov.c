#include "netcfg_prov.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "bootloader_random.h"
#include "esp_log.h"
#include "esp_srp.h"
#include "esp_system.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"
#include "netcfg.h"
#include "netcfg_prov_payload.h"
#include "netcfg_tunnel.h"
#include "sdkconfig.h"
#include "network_provisioning/manager.h"
#if NETCFG_BLE_PROVISIONING
#include "network_provisioning/scheme_ble.h"
#else
#include "network_provisioning/scheme_softap.h"
#endif

#ifndef CONFIG_NVF_WIREGUARD
#define CONFIG_NVF_WIREGUARD 0
#endif

#define NAV_CONFIG_ENDPOINT "nav-config"
#define NAV_TUNNEL_ENDPOINT "nav-tunnel"
#define NAV_IDENTITY_ENDPOINT "nav-identity"
#define SECURITY2_SALT_LEN 16

static const char *TAG = "netcfg_prov";

#if NETCFG_BLE_PROVISIONING
#define TRANSPORT_NAME "BLE"
#else
#define TRANSPORT_NAME "the setup network"
#endif

typedef struct {
    SemaphoreHandle_t lock;
    netcfg_t app_config;
    uint64_t enrollment;
    netcfg_tunnel_t tunnel;   // nav-tunnel, optional; merged into the record at save time
    char wifi_ssid[33];
    char wifi_password[65];
    bool app_received;
    bool tunnel_received;
    bool wifi_received;
    bool wifi_connected;
    bool saved;
    bool restart_scheduled;
    char *salt;
    char *verifier;
    network_prov_security2_params_t security;
} prov_context_t;

static prov_context_t context;

bool netcfg_prov_browser_ready(void)
{
    if (!context.lock) return true;
    xSemaphoreTake(context.lock, portMAX_DELAY);
    bool ready = !context.wifi_received && !context.saved;
    xSemaphoreGive(context.lock);
    return ready;
}

static void restart_task(void *arg)
{
    (void)arg;
    // Let the encrypted custom-endpoint or Wi-Fi result response reach the
    // app before tearing down the provisioning session.
    vTaskDelay(pdMS_TO_TICKS(1000));
    esp_restart();
}

// Called with context.lock held. Both ordering choices work: the app may send
// nav-config before or after the standard Wi-Fi endpoint reports success.
static netcfg_prov_status_t finish_if_ready(void)
{
    if (context.saved)
        return context.restart_scheduled ? NETCFG_PROV_SAVED_REBOOTING
                                         : NETCFG_PROV_SAVED_RESTART_REQUIRED;
    if (!context.app_received || !context.wifi_received || !context.wifi_connected)
        return NETCFG_PROV_WAITING_FOR_WIFI;

    netcfg_t complete = context.app_config;
    memcpy(complete.wifi_ssid, context.wifi_ssid, sizeof complete.wifi_ssid);
    memcpy(complete.wifi_pass, context.wifi_password, sizeof complete.wifi_pass);
    // An explicit nav-tunnel profile supersedes a retained one in either order.
    if (context.tunnel_received) complete.tunnel = context.tunnel;
    if (!netcfg_validate(&complete, NULL, 0)) {
        ESP_LOGE(TAG, "complete app provisioning record failed validation");
        return NETCFG_PROV_INVALID_REQUEST;
    }
    esp_err_t err = netcfg_save_portal(&complete, context.enrollment);
    if (err != ESP_OK) {
        ESP_LOGE(TAG, "app provisioning record save failed: %s", esp_err_to_name(err));
        return NETCFG_PROV_STORAGE_FAILED;
    }

    context.saved = true;
    context.restart_scheduled =
        xTaskCreate(restart_task, "prov_restart", 2048, NULL, 5, NULL) == pdPASS;
    if (!context.restart_scheduled)
        ESP_LOGE(TAG, "configuration saved but restart task creation failed; power-cycle required");
    else
        ESP_LOGI(TAG, "app provisioning complete; rebooting into station mode");
    return context.restart_scheduled ? NETCFG_PROV_SAVED_REBOOTING
                                     : NETCFG_PROV_SAVED_RESTART_REQUIRED;
}

static esp_err_t nav_config_handler(uint32_t session_id,
                                    const uint8_t *inbuf, ssize_t inlen,
                                    uint8_t **outbuf, ssize_t *outlen,
                                    void *priv_data)
{
    (void)session_id;
    (void)priv_data;
    if (!outbuf || !outlen) return ESP_ERR_INVALID_ARG;

    uint8_t *response = malloc(NETCFG_PROV_RESPONSE_SIZE);
    if (!response) return ESP_ERR_NO_MEM;

    netcfg_t requested;
    char reason[NETCFG_ERR_CAP] = {0};
    netcfg_prov_status_t status = NETCFG_PROV_INVALID_REQUEST;
    netcfg_t saved;
    uint64_t generation = netcfg_setup_enrollment(&saved);
    if (inlen >= 0 && netcfg_prov_config(inbuf, (size_t)inlen, &saved, generation,
                                         &requested, reason, sizeof reason)) {
        xSemaphoreTake(context.lock, portMAX_DELAY);
        context.app_config = requested;
        context.enrollment = generation;
        context.app_received = true;
        status = finish_if_ready();
        xSemaphoreGive(context.lock);
    } else {
        ESP_LOGW(TAG, "rejected nav-config request: %s", reason[0] ? reason : "invalid length");
    }
    netcfg_setup_clear(&saved, sizeof saved);
    netcfg_setup_clear(&requested, sizeof requested);

    netcfg_prov_encode_response(response, status);
    *outbuf = response;
    *outlen = NETCFG_PROV_RESPONSE_SIZE;
    return ESP_OK;
}

// nav-identity tells the app whether this board names itself, and by what name, so it can
// leave the station id out of nav-config and confirm the observer at the collector under that
// name. NVE1 separately asks whether setup can reuse an existing enrollment.
static esp_err_t nav_identity_handler(uint32_t session_id,
                                      const uint8_t *inbuf, ssize_t inlen,
                                      uint8_t **outbuf, ssize_t *outlen,
                                      void *priv_data)
{
    (void)session_id;
    (void)priv_data;
    if (!outbuf || !outlen) return ESP_ERR_INVALID_ARG;
    if (inbuf && inlen == 4 && !memcmp(inbuf, "NVE1", 4)) {
        uint8_t *response = malloc(NETCFG_PROV_ENROLLMENT_MAX);
        if (!response) return ESP_ERR_NO_MEM;
        netcfg_t saved;
        uint64_t generation = netcfg_setup_enrollment(&saved);
        size_t size = netcfg_prov_encode_enrollment(response, &saved, generation);
        netcfg_setup_clear(&saved, sizeof saved);
        if (!size) {
            free(response);
            return ESP_ERR_INVALID_STATE;
        }
        *outbuf = response;
        *outlen = (ssize_t)size;
        return ESP_OK;
    }
    if (inlen < 0 || !netcfg_prov_identity_request(inbuf, (size_t)inlen)) {
        ESP_LOGW(TAG, "rejected nav-identity request");
        return ESP_ERR_INVALID_ARG;
    }
    uint8_t *response = malloc(NETCFG_PROV_IDENTITY_MAX);
    if (!response) return ESP_ERR_NO_MEM;
    const netcfg_board_t board = netcfg_board();
    const size_t size = netcfg_prov_encode_identity(response, board.observer);
    if (!size) {
        free(response);
        return ESP_ERR_INVALID_STATE;
    }
    *outbuf = response;
    *outlen = (ssize_t)size;
    return ESP_OK;
}

#if CONFIG_NVF_WIREGUARD
// nav-tunnel carries the optional WireGuard profile, private key included, inside the same
// Security 2 session as the enrollment token. It must arrive before the Wi-Fi credentials
// complete the save: once the record is durable the profile can no longer be applied and
// the app is told so (NETCFG_PROV_ALREADY_SAVED) rather than left to assume it was.
static esp_err_t nav_tunnel_handler(uint32_t session_id,
                                    const uint8_t *inbuf, ssize_t inlen,
                                    uint8_t **outbuf, ssize_t *outlen,
                                    void *priv_data)
{
    (void)session_id;
    (void)priv_data;
    if (!outbuf || !outlen) return ESP_ERR_INVALID_ARG;

    uint8_t *response = malloc(NETCFG_PROV_RESPONSE_SIZE);
    if (!response) return ESP_ERR_NO_MEM;

    netcfg_tunnel_t requested;
    char reason[NETCFG_ERR_CAP] = {0};
    netcfg_prov_status_t status = NETCFG_PROV_INVALID_REQUEST;
    if (inlen >= 0 && netcfg_tunnel_decode(inbuf, (size_t)inlen, &requested,
                                           reason, sizeof reason)) {
        xSemaphoreTake(context.lock, portMAX_DELAY);
        if (context.saved) {
            status = NETCFG_PROV_ALREADY_SAVED;
        } else {
            context.tunnel = requested;
            context.tunnel_received = true;
            status = finish_if_ready();
        }
        xSemaphoreGive(context.lock);
        if (status == NETCFG_PROV_ALREADY_SAVED)
            ESP_LOGW(TAG, "nav-tunnel arrived after the configuration was saved; not applied");
    } else {
        ESP_LOGW(TAG, "rejected nav-tunnel request: %s", reason[0] ? reason : "invalid length");
    }
    memset(&requested, 0, sizeof requested);

    netcfg_prov_encode_response(response, status);
    *outbuf = response;
    *outlen = NETCFG_PROV_RESPONSE_SIZE;
    return ESP_OK;
}
#endif

// The IP event task has only 2304 bytes of stack. Run the record comparison
// and NVS transaction on the same larger stack as browser and app requests.
static void finish_wifi(void *arg)
{
    (void)arg;
    xSemaphoreTake(context.lock, portMAX_DELAY);
    netcfg_prov_status_t status = finish_if_ready();
    xSemaphoreGive(context.lock);
    if (status == NETCFG_PROV_WAITING_FOR_WIFI)
        ESP_LOGI(TAG, "Wi-Fi verified, waiting for nav-config endpoint");
}

static void provisioning_event(void *user_data, network_prov_cb_event_t event,
                               void *event_data)
{
    if (event == NETWORK_PROV_WIFI_CRED_RECV) {
        const wifi_sta_config_t *wifi = event_data;
        if (!wifi) return;
        xSemaphoreTake(context.lock, portMAX_DELAY);
        memset(context.wifi_ssid, 0, sizeof context.wifi_ssid);
        memset(context.wifi_password, 0, sizeof context.wifi_password);
        memcpy(context.wifi_ssid, wifi->ssid,
               strnlen((const char *)wifi->ssid, sizeof wifi->ssid));
        memcpy(context.wifi_password, wifi->password,
               strnlen((const char *)wifi->password, sizeof wifi->password));
        context.wifi_received = context.wifi_ssid[0] != '\0';
        context.wifi_connected = false;
        xSemaphoreGive(context.lock);
        ESP_LOGI(TAG, "received Wi-Fi credentials through encrypted app provisioning");
    } else if (event == NETWORK_PROV_WIFI_CRED_SUCCESS) {
        xSemaphoreTake(context.lock, portMAX_DELAY);
        context.wifi_connected = true;
        xSemaphoreGive(context.lock);
        if (httpd_queue_work(user_data, finish_wifi, NULL) != ESP_OK)
            ESP_LOGE(TAG, "could not queue Wi-Fi completion, retry nav-config");
    } else if (event == NETWORK_PROV_WIFI_CRED_FAIL) {
        xSemaphoreTake(context.lock, portMAX_DELAY);
        context.wifi_connected = false;
        context.wifi_received = false;
        xSemaphoreGive(context.lock);
        esp_err_t err = network_prov_mgr_reset_wifi_sm_state_on_failure();
        if (err == ESP_OK)
            ESP_LOGW(TAG, "app-provided Wi-Fi credentials did not connect; client may retry");
        else
            ESP_LOGE(TAG, "failed to reset provisioning after Wi-Fi error: %s",
                     esp_err_to_name(err));
    }
}

static void cleanup_failed_start(bool manager_initialized)
{
    if (manager_initialized) network_prov_mgr_deinit();
    (void)esp_wifi_stop();
    free(context.salt);
    free(context.verifier);
    if (context.lock) vSemaphoreDelete(context.lock);
    memset(&context, 0, sizeof context);
}

esp_err_t netcfg_prov_start(const netcfg_setup_credentials_t *credentials,
                            httpd_handle_t *portal)
{
    if (!credentials || !credentials->name[0] || !credentials->username[0] ||
        !credentials->password[0])
        return ESP_ERR_INVALID_ARG;
    if (!portal || !*portal) return ESP_ERR_INVALID_ARG;
    memset(&context, 0, sizeof context);
    context.lock = xSemaphoreCreateMutex();
    if (!context.lock) return ESP_ERR_NO_MEM;

    int verifier_len = 0;
    bootloader_random_enable();
    esp_err_t err = esp_srp_gen_salt_verifier(
        credentials->username, strlen(credentials->username),
        credentials->password, strlen(credentials->password),
        &context.salt, SECURITY2_SALT_LEN,
        &context.verifier, &verifier_len);
    bootloader_random_disable();
    if (err != ESP_OK || verifier_len <= 0 || verifier_len > UINT16_MAX) {
        ESP_LOGE(TAG, "Security 2 verifier generation failed: %s", esp_err_to_name(err));
        cleanup_failed_start(false);
        return err == ESP_OK ? ESP_ERR_INVALID_SIZE : err;
    }
    context.security = (network_prov_security2_params_t) {
        .salt = context.salt,
        .salt_len = SECURITY2_SALT_LEN,
        .verifier = context.verifier,
        .verifier_len = (uint16_t)verifier_len,
    };

    network_prov_mgr_config_t manager_config = {
#if NETCFG_BLE_PROVISIONING
        .scheme = network_prov_scheme_ble,
        .scheme_event_handler = NETWORK_PROV_SCHEME_BLE_EVENT_HANDLER_FREE_BTDM,
#else
        .scheme = network_prov_scheme_softap,
        .scheme_event_handler = NETWORK_PROV_EVENT_HANDLER_NONE,
#endif
        .app_event_handler = {
            .event_cb = provisioning_event,
            .user_data = *portal,
        },
        .network_prov_wifi_conn_cfg = {
            .wifi_conn_attempts = 3,
        },
    };
#if NETCFG_BLE_PROVISIONING
    // The stock BLE scheme switches to STA-only when credentials arrive. This
    // product also serves its protected browser form, so retain APSTA for
    // scans, connection attempts, and retries.
    manager_config.scheme.wifi_mode = WIFI_MODE_APSTA;
    const char *service_key = NULL;
#else
    // The endpoints are registered on the setup portal's server, beside the browser form,
    // and the scheme raises the AP named and keyed like the one the caller configured.
    network_prov_scheme_softap_set_httpd_handle(portal);
    const char *service_key = credentials->password;
#endif
    err = network_prov_mgr_init(manager_config);
    if (err != ESP_OK) {
        cleanup_failed_start(false);
        return err;
    }

    // The app checks these capabilities before sending anything: a build without tunnel
    // support advertises no nav-tunnel-v1, so a profile is refused app-side, never dropped.
    // nav-identity-v1 says the station id may be left to the board's commissioning record.
    static char sharing[24];
    snprintf(sharing, sizeof sharing, "nav-sharing-v1-%02x", netcfg_setup_withhold());
    const char *capabilities[] = { "nav-config-v1", "nav-identity-v1", sharing, "nav-enrollment-v1",
#if CONFIG_NVF_WIREGUARD
                                   "nav-tunnel-v1",
#endif
    };
    const uint8_t capability_count = sizeof capabilities / sizeof capabilities[0];
    if ((err = network_prov_mgr_set_app_info("navfeeder", "1", capabilities, capability_count)) != ESP_OK ||
        (err = network_prov_mgr_endpoint_create(NAV_CONFIG_ENDPOINT)) != ESP_OK ||
        (err = network_prov_mgr_endpoint_create(NAV_IDENTITY_ENDPOINT)) != ESP_OK ||
#if CONFIG_NVF_WIREGUARD
        (err = network_prov_mgr_endpoint_create(NAV_TUNNEL_ENDPOINT)) != ESP_OK ||
#endif
        (err = network_prov_mgr_disable_auto_stop(1000)) != ESP_OK ||
        (err = network_prov_mgr_start_provisioning(NETWORK_PROV_SECURITY_2,
                                                &context.security,
                                                credentials->name, service_key)) != ESP_OK ||
        (err = network_prov_mgr_endpoint_register(NAV_CONFIG_ENDPOINT,
                                               nav_config_handler, NULL)) != ESP_OK ||
        (err = network_prov_mgr_endpoint_register(NAV_IDENTITY_ENDPOINT,
                                               nav_identity_handler, NULL)) != ESP_OK ||
#if CONFIG_NVF_WIREGUARD
        (err = network_prov_mgr_endpoint_register(NAV_TUNNEL_ENDPOINT,
                                               nav_tunnel_handler, NULL)) != ESP_OK ||
#endif
        false) {
        ESP_LOGE(TAG, "app provisioning manager start failed: %s", esp_err_to_name(err));
        cleanup_failed_start(true);
        return err;
    }

    ESP_LOGI(TAG, "app provisioning ready over %s: name='%s', Security 2, endpoints='%s', '%s'%s",
             TRANSPORT_NAME, credentials->name, NAV_CONFIG_ENDPOINT, NAV_IDENTITY_ENDPOINT,
             CONFIG_NVF_WIREGUARD ? ", '" NAV_TUNNEL_ENDPOINT "'" : "");
    return ESP_OK;
}
