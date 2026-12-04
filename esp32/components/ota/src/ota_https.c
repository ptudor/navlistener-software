#include "ota_https.h"
#include "sdkconfig.h"
#if CONFIG_NVF_OTA
#include "update_api.h"
#include "update_runtime.h"
#include <string.h>
#include <strings.h>

const char *const nvf_ota_public_hosts[2] = {"firmware.intsat.net", "firmware.intsat.space"};
static unsigned preferred_credential;

static bool authorized_origin(const char *url)
{
    if (!url || strncmp(url, "https://", 8)) return false;
    const char *host = url + 8;
    size_t length = strcspn(host, "/:?#@");
    if (!length || (host[length] != '/' && strncmp(host + length, ":443/", 5))) return false;
    char mirror[NVF_UPDATE_HOST_CAP];
    if (nvf_update_get_mirror(mirror, sizeof mirror) != ESP_OK) return false;
    if (*mirror) return strlen(mirror) == length && !strncasecmp(mirror, host, length);
    for (unsigned i = 0; i < 2; ++i)
        if (strlen(nvf_ota_public_hosts[i]) == length && !strncasecmp(nvf_ota_public_hosts[i], host, length)) return true;
    return false;
}

static esp_err_t response_event(esp_http_client_event_t *event)
{
    nvf_ota_https_t *connection = event->user_data;
    // IDF dispatches CONNECTED after the handshake and before sending the GET.
    // A server-only handshake can succeed even when credentials were attached.
    if (event->event_id == HTTP_EVENT_ON_CONNECTED && !nvf_ota_tls_proved())
        esp_http_client_close(event->client);
    if (event->event_id == HTTP_EVENT_ON_HEADER && !strcasecmp(event->header_key, "Content-Encoding") &&
        strcasecmp(event->header_value, "identity"))
        connection->encoded = true;
    return ESP_OK;
}

void nvf_ota_https_close(nvf_ota_https_t *connection)
{
    if (connection->client) esp_http_client_cleanup(connection->client);
    connection->client = NULL;
    nvf_ota_tls_release();
}

esp_err_t nvf_ota_https_open(nvf_ota_https_t *connection, const char *url, int buffer_size)
{
    if (!authorized_origin(url)) return ESP_ERR_INVALID_ARG;
    esp_err_t err = ESP_FAIL;
    unsigned choices = 1;
    for (unsigned attempt = 0; attempt < choices; ++attempt) {
        unsigned choice = (preferred_credential + attempt) % 4;
        esp_http_client_config_t cfg = {
            .url = url, .transport_type = HTTP_TRANSPORT_OVER_SSL,
#if CONFIG_MBEDTLS_SSL_TLS1_3_KEY_EXCHANGE_GROUP_X25519MLKEM768
            .tls_version = ESP_HTTP_CLIENT_TLS_VER_ANY,
#else
            .tls_version = ESP_HTTP_CLIENT_TLS_VER_TLS_1_2,
#endif
            .disable_auto_redirect = true,
            .timeout_ms = 10000, .buffer_size = buffer_size,
            .event_handler = response_event, .user_data = connection,
        };
        int count = nvf_ota_tls_prepare(choice, &cfg);
        if (count == 0 || count < -4 || count > 4) break;
        choices = (unsigned)(count < 0 ? -count : count);
        if (count < 0 || !cfg.client_key || !cfg.client_cert_der || !cfg.client_cert_len || !cfg.crt_bundle_attach) continue;
        connection->encoded = false;
        connection->client = esp_http_client_init(&cfg);
        if (!connection->client) { err = ESP_ERR_NO_MEM; break; }
        err = esp_http_client_set_header(connection->client, "Accept-Encoding", "identity");
        if (err == ESP_OK) err = esp_http_client_open(connection->client, 0);
        if (err == ESP_OK && !nvf_ota_tls_proved()) err = ESP_FAIL;
        if (err == ESP_OK) {
            // A TLS 1.3 server judges the client certificate after this side's handshake has
            // finished, so a refused credential shows as a connection that closes before any
            // response. Prefer a credential only once its response headers have arrived. A
            // response that is merely slow says nothing about the credential.
            connection->length = esp_http_client_fetch_headers(connection->client);
            if (connection->length >= 0) {
                preferred_credential = choice;
                return ESP_OK;
            }
            err = connection->length == -ESP_ERR_HTTP_EAGAIN ? ESP_ERR_TIMEOUT : ESP_FAIL;
        }
        nvf_ota_https_close(connection);
        if (err == ESP_ERR_TIMEOUT) return err;
    }
    nvf_ota_https_close(connection);
    return err;
}
#endif
