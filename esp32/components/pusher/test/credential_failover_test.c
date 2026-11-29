// Drive the firmware's actual connection and HELLO loop. A successful WELCOME
// ends the test session at the socket lookup, before it needs any data to spool.
#define _POSIX_C_SOURCE 200809L
#include <assert.h>
#include <stdio.h>
static int tls_error;
#define TEST_TLS_LAST_ERROR tls_error
#include "idf_stubs.h"
#include "../src/pusher.c"

enum outcome { ACCEPT, TLS_REJECT, NO_CLIENT_PROOF, HELLO_REJECT, DNS_FAILURE };
static enum outcome result[2];
static int credentials, attempts, connections, messages, welcomes, destroyed;
static unsigned requested[2], current;
static esp_tls_t transport;
static uint8_t welcome[64];
static size_t offset, length;

static int prepare(const char *station, const char *ca, unsigned selected, esp_tls_cfg_t *cfg)
{
    assert(!strcmp(station, "observer") && !ca && cfg && attempts < 2);
    requested[attempts++] = selected;
    current = selected;
    return credentials;
}
static bool proved(void) { return result[current] != NO_CLIENT_PROOF; }
static void scenario(int count, enum outcome primary, enum outcome alternate)
{
    credentials = count;
    result[0] = primary;
    result[1] = alternate;
    attempts = connections = messages = welcomes = destroyed = 0;
}
int esp_tls_conn_new_sync(const char *host, int len, int port, const esp_tls_cfg_t *cfg, esp_tls_t *tls)
{
    (void)tls;
    assert(!strcmp(host, "collector.invalid") && len == (int)strlen(host));
    assert(port == 5580 && cfg->common_name == NULL);
    connections++;
    offset = length = 0;
    tls_error = result[current] == DNS_FAILURE ? ESP_ERR_ESP_TLS_CANNOT_RESOLVE_HOSTNAME : ESP_FAIL;
    return result[current] != DNS_FAILURE && result[current] != TLS_REJECT;
}
ssize_t esp_tls_conn_write(esp_tls_t *tls, const void *buf, size_t n)
{
    (void)tls;
    if (n > GNF1_FRAME_HDR) {
        assert(strstr((const char *)buf, "\"token\":\"same-token\""));
        assert(strstr((const char *)buf, "\"session\":\"same-session\""));
        messages++;
        bool accept = result[current] == ACCEPT;
        const char *body = accept ? "{\"ok\":true}" : "{\"ok\":false}";
        gnf1_frame_header(welcome, GNF1_F_WELCOME, (uint32_t)strlen(body));
        memcpy(welcome + GNF1_FRAME_HDR, body, strlen(body));
        length = GNF1_FRAME_HDR + strlen(body);
        if (accept) welcomes++;
    }
    return (ssize_t)n;
}
ssize_t esp_tls_conn_read(esp_tls_t *tls, void *p, size_t n)
{
    (void)tls;
    assert(n <= length - offset);
    memcpy(p, welcome + offset, n);
    offset += n;
    return (ssize_t)n;
}
esp_err_t esp_tls_get_conn_sockfd(esp_tls_t *tls, int *fd) { (void)tls; *fd = -1; return ESP_FAIL; }
int esp_tls_get_bytes_avail(esp_tls_t *tls) { (void)tls; return (int)(length - offset); }
esp_tls_t *esp_tls_init(void) { return &transport; }
void esp_tls_conn_destroy(esp_tls_t *tls) { assert(tls == &transport); destroyed++; }
int esp_crt_bundle_attach(void *conf) { (void)conf; return ESP_OK; }
int64_t esp_timer_get_time(void) { return 0; }
uint32_t esp_random(void) { return 0; }
void vTaskDelay(int ticks) { (void)ticks; }
int xTaskCreate(void (*f)(void *), const char *name, int stack, void *arg, int prio, void *handle)
{ (void)f; (void)name; (void)stack; (void)arg; (void)prio; (void)handle; return pdPASS; }

static void run(void) { (void)serve("collector.invalid", NULL, false); assert(destroyed == connections); }

int main(void)
{
    s_cfg = (pusher_cfg_t){.station = "observer", .token = "same-token", .session = "same-session",
                           .feed = "ubx", .port = 5580, .prepare_client_tls = prepare, .client_tls_proved = proved};
    scenario(2, TLS_REJECT, ACCEPT);
    run();
    assert(attempts == 2 && requested[0] == 0 && requested[1] == 1 && messages == 1 && welcomes == 1);
    scenario(2, ACCEPT, ACCEPT);
    run();
    assert(attempts == 1 && requested[0] == 1 && welcomes == 1);
    scenario(2, ACCEPT, HELLO_REJECT);
    run();
    assert(attempts == 2 && requested[0] == 1 && requested[1] == 0 && messages == 2 && welcomes == 1);
    scenario(2, NO_CLIENT_PROOF, NO_CLIENT_PROOF);
    run();
    assert(attempts == 2 && connections == 2 && messages == 0);
    scenario(2, HELLO_REJECT, HELLO_REJECT);
    run();
    assert(attempts == 2 && messages == 2 && welcomes == 0);
    scenario(2, DNS_FAILURE, ACCEPT);
    run();
    assert(attempts == 1 && messages == 0);
    scenario(1, HELLO_REJECT, ACCEPT);
    run();
    assert(attempts == 1 && messages == 1 && welcomes == 0);
    scenario(-1, ACCEPT, ACCEPT);
    run();
    assert(attempts == 1 && connections == 0 && messages == 0);
    scenario(0, ACCEPT, ACCEPT);
    run();
    assert(attempts == 1 && messages == 1 && welcomes == 1);
    puts("dual client TLS credential selection, bounded failover and downgrade prevention PASS");
    return 0;
}
