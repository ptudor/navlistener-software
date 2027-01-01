// pusher — GNF1/TLS push consumer. See include/pusher.h.
// Mirrors navfeeder.c serve_collector(), single-task (select-gated ACK reads).

#include "pusher.h"
#include "network_health.h"
#include <errno.h>
#include <limits.h>
#include "ack_progress.h"
#include "update_json.h"
#include "../../../../common/endpoint_fallback.h"
#include "../../../../common/reception_power.h"

#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <sys/socket.h>
#include <sys/select.h>

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "esp_log.h"
#include "esp_random.h"
#include "esp_tls.h"
#include "esp_crt_bundle.h"
#include "esp_timer.h"
#include "mbedtls/ssl.h"

#include "gnf1.h"
#include "spool.h"

// Hybrid TLS left less than 1 KiB on the collector stack during client authentication.
#if CONFIG_MBEDTLS_SSL_TLS1_3_KEY_EXCHANGE_GROUP_X25519MLKEM768
#define PUSHER_STACK_BYTES 10240
#else
#define PUSHER_STACK_BYTES 8192
#endif

static const char *TAG = "pusher";

#define DRAIN_BATCH   64
#define KEEPALIVE_S   30   // PING when idle this long (under the collector's idle timeout)
#define BACKOFF_MAX_S 30
// regression fix (ESP32 half): a post-handshake session must run this long to count as
// "useful" and reset the reconnect backoff ladder. Mirrors navfeeder.c's USEFUL_CONN_S
// and the collector's usefulConnectionDuration : without the reset,
// backoff climbs monotonically to BACKOFF_MAX_S over the process lifetime, so a routine
// collector redeploy weeks into uptime waits the full 30 s on every future reconnect.
#define USEFUL_CONN_S 3

// esp-tls maps a socket timeout to WANT_READ/WANT_WRITE; on a half-open link (no
// RST ever arrives) tls_write_all/tls_read_full retried that forever with no bound. Fail
// the operation -- and so the whole connection, via the normal error-return path -- after
// this long without any actual progress (a partial read/write resets the clock).
#define OP_DEADLINE_S 30

// TCP-level keepalive (distinct from the GNF1 PING above, which is application-level and
// requires the peer to be GNF1-aware): detects a link the OS itself can determine is dead
// (no ACK to repeated probes) even when nothing at the TLS layer is trying to talk, so a
// silently vanished collector is found without waiting for OP_DEADLINE_S to elapse on some
// future write.
#define TCP_KEEPIDLE_S  10
#define TCP_KEEPINTVL_S 5
#define NVF_TCP_KEEP_COUNT     3

// The Kconfig bool is undefined (not 0) when off; give the preprocessor a value
// so #if works under -Wundef, mirroring netcfg.c.
#ifndef CONFIG_NVF_INSECURE
#define CONFIG_NVF_INSECURE 0
#endif

static pusher_cfg_t s_cfg;   // owned copy (strings duplicated)
static atomic_bool s_connected;
static atomic_bool s_via_tunnel;
// A WireGuard session can be healthy while the collector's private TCP/TLS
// listener is unavailable. Give the public endpoint a useful interval before
// trying that path again. Accessed only by the pusher task.
static int64_t s_tunnel_retry_us;
#define TUNNEL_RETRY_US (60LL * 1000000)
static atomic_bool s_durable;
// The pusher has one task. Keep the largest authenticated control payload out
// of its TLS call stack, which is also responsible for reconnect and replay.
_Static_assert(NRP_MAX_WIRE <= GNF1_RENEW_OFFER, "control frame capacity");
static uint8_t s_control_frame[GNF1_RENEW_OFFER + 1]; // trailing NUL for the certificate decoder
static bool s_renewal, s_delivery;
static unsigned preferred_certificate;
static int64_t retry_trial_us;
#define RENEW_POLL_US (INT64_C(300) * 1000000)
// The HELLO, sized to the collector's cap (GNF1_HELLO_MAX, the C feeder's HELLO_CAP too) and
// kept off the same stack for the same reason: the handshake already runs the TLS handshake
// and the evidence builder there.
static char s_hello[GNF1_HELLO_MAX];
static uint8_t s_diag_interface;
static uint64_t s_outstanding_ms;
static bool s_outstanding;
static bool s_io_failed;
static uint64_t diag_now(void) { return (uint64_t)(esp_timer_get_time()/1000); }
static uint32_t diag_duration(uint64_t start,uint64_t end)
{ return end<start ? 0 : end-start>UINT32_MAX ? UINT32_MAX : (uint32_t)(end-start); }
static void diagnostic(uint8_t kind,int32_t code,int32_t detail)
{ if(kind==NH_READ_FAILED || kind==NH_WRITE_FAILED)s_io_failed=true;
  network_health_event(kind,s_diag_interface,code,detail,diag_now()); }

bool pusher_connected(void) { return atomic_load_explicit(&s_connected, memory_order_relaxed); }
bool pusher_via_tunnel(void) { return atomic_load_explicit(&s_via_tunnel, memory_order_relaxed); }

// tunnel_preferred reports whether the next connection should run inside the WireGuard
// tunnel: one is configured and its peer session is valid right now. Cheap; consulted per
// connection attempt and once per idle turn of a direct session.
static bool tunnel_preferred(void)
{
    return s_cfg.tunnel_host && s_cfg.tunnel_up && s_cfg.tunnel_up() &&
           esp_timer_get_time() >= s_tunnel_retry_us;
}
bool pusher_durable_connected(void) { return pusher_connected() && atomic_load(&s_durable); }

// pusher_cfg_free releases the owned config copies and zeroes s_cfg. The struct
// fields are const char * (the caller's view is borrowed/immutable), so the owned
// duplicates are cast back to the mutable pointers dup_or_null returned;
// free(NULL) is safe for the never-populated ones.
static void pusher_cfg_free(void)
{
    free((char *)s_cfg.host);
    free((char *)s_cfg.token);
    free((char *)s_cfg.station);
    free((char *)s_cfg.feed);
    free((char *)s_cfg.session);
    free((char *)s_cfg.ca_pem);
    free((char *)s_cfg.tunnel_host);
    memset(&s_cfg, 0, sizeof s_cfg);
}

// --- TLS frame I/O -----------------------------------------------------------------------

// TLS_WANT_WAIT_MS bounds one readiness wait. It is short enough that the
// no-progress deadline below still trips at OP_DEADLINE_S, and long enough that a
// flow-controlled or half-open connection costs a few hundred wakeups over that
// window instead of millions of spins.
#define TLS_WANT_WAIT_MS 10

// tls_wait_ready blocks until the connection's socket is ready in the direction
// esp-tls asked for, or until TLS_WANT_WAIT_MS elapses.
//
// both I/O loops used to `continue` immediately on
// WANT_READ/WANT_WRITE, spinning at full speed for as long as OP_DEADLINE_S. On
// the single-core C6 the priority-6 pusher then owned the core between
// higher-priority interrupts, starving provisioning, display and housekeeping
// work and burning power on a connection making no progress. The producer's
// higher priority protected the producer, not the rest of the firmware.
//
// The direction comes from the WANT code, not from which loop we are in: TLS
// renegotiation makes a write need readability and a read need writability.
// A select() error is not fatal here — the caller re-issues the operation and its
// own deadline decides when the link is dead — but it must still yield, so the
// tick delay is the fallback whenever readiness cannot be waited on.
static void tls_wait_ready(esp_tls_t *tls, int want_write)
{
    int fd = -1;
    if (esp_tls_get_conn_sockfd(tls, &fd) == ESP_OK && fd >= 0 && fd < FD_SETSIZE) {
        fd_set ready;
        FD_ZERO(&ready);
        FD_SET(fd, &ready);
        struct timeval tv = { .tv_sec = 0, .tv_usec = TLS_WANT_WAIT_MS * 1000 };
        if (select(fd + 1, want_write ? NULL : &ready, want_write ? &ready : NULL, NULL, &tv) >= 0) {
            return;
        }
    }
    TickType_t ticks = pdMS_TO_TICKS(TLS_WANT_WAIT_MS);
    vTaskDelay(ticks ? ticks : 1); // never 0: a 0-tick delay does not yield
}

static int tls_write_all(esp_tls_t *tls, const uint8_t *buf, size_t n)
{
    size_t off = 0;
    int64_t deadline_start_us = esp_timer_get_time();
    while (off < n) {
        errno=0;
        ssize_t w = esp_tls_conn_write(tls, buf + off, n - off);
        if (w == ESP_TLS_ERR_SSL_WANT_WRITE || w == ESP_TLS_ERR_SSL_WANT_READ) {
            if (esp_timer_get_time() - deadline_start_us > (int64_t)OP_DEADLINE_S * 1000000) {
                diagnostic(NH_WRITE_FAILED,ETIMEDOUT,(int32_t)w);
                return -1; // no progress for OP_DEADLINE_S -- declare the link dead
            }
            tls_wait_ready(tls, w == ESP_TLS_ERR_SSL_WANT_WRITE); // always yield
            continue;
        }
        if (w <= 0) { diagnostic(NH_WRITE_FAILED,(int32_t)w,errno);return -1; }
        network_health_io((uint64_t)w,0,0);
        off += (size_t)w;
        deadline_start_us = esp_timer_get_time(); // progress made; restart the deadline
    }
    return 0;
}

static int tls_read_full(esp_tls_t *tls, uint8_t *buf, size_t n)
{
    size_t off = 0;
    int64_t deadline_start_us = esp_timer_get_time();
    while (off < n) {
        errno=0;
        ssize_t r = esp_tls_conn_read(tls, buf + off, n - off);
        if (r == ESP_TLS_ERR_SSL_WANT_READ || r == ESP_TLS_ERR_SSL_WANT_WRITE) {
            if (esp_timer_get_time() - deadline_start_us > (int64_t)OP_DEADLINE_S * 1000000) {
                diagnostic(NH_READ_FAILED,ETIMEDOUT,(int32_t)r);
                return -1; // no progress for OP_DEADLINE_S -- declare the link dead
            }
            tls_wait_ready(tls, r == ESP_TLS_ERR_SSL_WANT_WRITE); // always yield
            continue;
        }
        if (r <= 0) { diagnostic(NH_READ_FAILED,(int32_t)r,errno);return -1; }
        network_health_io(0,(uint64_t)r,0);
        off += (size_t)r;
        deadline_start_us = esp_timer_get_time(); // progress made; restart the deadline
    }
    return 0;
}

// read_frame reads one GNF1 frame [type][4B len][payload]. Inbound frames (ACK/PONG/WELCOME)
// are small; a payload over cap is a protocol error.
static int read_frame(esp_tls_t *tls, uint8_t *type, uint8_t *buf, size_t cap, size_t *len)
{
    uint8_t hdr[GNF1_FRAME_HDR];
    if (tls_read_full(tls, hdr, sizeof hdr) != 0) return -1;
    uint32_t n = gnf1_rd_be32(hdr + 1);
    if (n > GNF1_MAX_FRAME || n > cap) return -1;
    if (n && tls_read_full(tls, buf, n) != 0) return -1;
    *type = hdr[0];
    *len = n;
    return 0;
}

// readable reports whether the connection has an inbound frame waiting, without blocking
// longer than timeout_ms. mbedTLS may hold decrypted bytes past what select() sees, so check
// the TLS buffer first.
static bool readable(esp_tls_t *tls, int fd, int timeout_ms)
{
    if (esp_tls_get_bytes_avail(tls) > 0) return true;
    if (fd < 0) {
        // regression fix defense-in-depth: serve() rejects a connection whose fd it cannot get,
        // so this branch is unreachable today. If it ever regresses, burn the caller's
        // timeout as a real delay instead of returning instantly — an immediate false
        // here turns serve()'s idle loop into a hot spin on an unwatched task.
        if (timeout_ms > 0) vTaskDelay(pdMS_TO_TICKS(timeout_ms));
        return false;
    }
    fd_set rd;
    FD_ZERO(&rd);
    FD_SET(fd, &rd);
    struct timeval tv = { timeout_ms / 1000, (timeout_ms % 1000) * 1000 };
    return select(fd + 1, &rd, NULL, NULL, &tv) > 0;
}

static bool send_renewal(esp_tls_t *tls, const uint8_t *payload, size_t length)
{
    uint8_t header[GNF1_FRAME_HDR];
    gnf1_frame_header(header, GNF1_F_RENEW_REQUEST, (uint32_t)length);
    return tls_write_all(tls, header, sizeof header) == 0 && tls_write_all(tls, payload, length) == 0;
}

// Only the authenticated collector's negotiated renewal stream reaches here.
static bool renewal_reply(esp_tls_t *tls, size_t length)
{
    if (length < 1 + GNF1_RENEW_ID || length > GNF1_RENEW_OFFER) return true;
    for (size_t i = 1; i <= GNF1_RENEW_ID; i++) {
        uint8_t b = s_control_frame[i];
        if (!((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f'))) return true;
    }
    if (s_control_frame[0] == 'R' && length == 1 + GNF1_RENEW_ID) {
        char *reply = malloc(length + GNF1_RENEW_CSR);
        if (!reply) return true;
        memcpy(reply, s_control_frame, length);
        reply[0] = 'S';
        bool ok = true;
        if (s_cfg.renewal_csr(s_cfg.station, reply + length, GNF1_RENEW_CSR))
            ok = send_renewal(tls, (uint8_t *)reply, length + strlen(reply + length));
        free(reply);
        return ok;
    }
    if (s_control_frame[0] == 'D' && length > 1 + GNF1_RENEW_ID) {
        char *leaves = (char *)s_control_frame + 1 + GNF1_RENEW_ID;
        if (memchr(leaves, 0, length - 1 - GNF1_RENEW_ID)) return true;
        s_control_frame[length] = 0;
        int64_t now = esp_timer_get_time();
        if (now >= retry_trial_us && s_cfg.renewal_stage(s_cfg.station, leaves)) {
            preferred_certificate = 0;
            retry_trial_us = now + RENEW_POLL_US;
            return false; // reconnect, trying the staged pair first
        }
    }
    return true;
}

// drain_acks applies every pending ACK (pruning the spool). Returns false on disconnect.
static bool drain_acks(esp_tls_t *tls, int fd, uint64_t sent_upto)
{
    // Bound each drain so a stream of unchanged ACKs/PONGs cannot starve the
    // durability watchdog in the outer loop.
    for (unsigned n = 0; n < DRAIN_BATCH && readable(tls, fd, 0); n++) {
        uint8_t type;
        size_t len;
        if (read_frame(tls, &type, s_control_frame, sizeof s_control_frame - 1, &len) != 0) return false;
        if (type == GNF1_F_ACK) {
            uint64_t seq;
            if (gnf1_decode_ack(s_control_frame, len, &seq)) {
                if (seq > sent_upto) return false;
                uint64_t previous=spool_acked();spool_ack(seq);
                if(spool_acked()>previous){uint64_t now=diag_now();
                    network_health_ack(now,s_outstanding?diag_duration(s_outstanding_ms,now):0);
                    s_outstanding_ms=now;
                }
            }
        } else if (type == GNF1_F_RENEW_REPLY && s_renewal) {
            if (!renewal_reply(tls, len)) return false;
        } else if (type == 0x09 && s_cfg.update_control) {
            s_cfg.update_control(s_control_frame,len);
        } else if (type == 0x10 && s_cfg.attention_control) {
            s_cfg.attention_control(s_control_frame,len);
        } else if((type==0x0b || type==0x0c || type==0x0d) && s_cfg.reception_control) {
            s_cfg.reception_control(type,s_control_frame,len);
        }
        // PONG and anything else: ignore.
    }
    return true;
}

// --- connect + handshake -----------------------------------------------------------------

// static storage -- esp_tls_cfg_t.keep_alive_cfg is a pointer, and while
// esp_tls_conn_new_sync is synchronous (so even a stack lifetime would technically survive
// the call), a static avoids any doubt about esp-tls retaining the pointer past setup.
static const tls_keep_alive_cfg_t s_keep_alive_cfg = {
    .keep_alive_enable = true,
    .keep_alive_idle = TCP_KEEPIDLE_S,
    .keep_alive_interval = TCP_KEEPINTVL_S,
    .keep_alive_count = NVF_TCP_KEEP_COUNT,
};

// connect_collector opens TLS to host. verify, when non-NULL, is the name the certificate
// must carry (and the SNI sent) instead of host: through the tunnel the TCP peer is an
// address inside it, while the collector's certificate still names its public hostname.
static esp_tls_t *connect_collector(const char *host, const char *verify, unsigned selected, unsigned *choices)
{
    esp_tls_cfg_t tls_cfg = {
#if CONFIG_MBEDTLS_SSL_TLS1_3_KEY_EXCHANGE_GROUP_X25519MLKEM768
        .tls_version = ESP_TLS_VER_ANY,
#else
        .tls_version = ESP_TLS_VER_TLS_1_2,
#endif
        .timeout_ms = 10000,
        .keep_alive_cfg = (tls_keep_alive_cfg_t *)&s_keep_alive_cfg, // regression fix
        .common_name = verify,
    };
    if (s_cfg.ca_pem) {
        tls_cfg.cacert_buf = (const unsigned char *)s_cfg.ca_pem;
        tls_cfg.cacert_bytes = strlen(s_cfg.ca_pem) + 1;
    } else {
#if CONFIG_NVF_INSECURE
        // insecure: neither CA nor bundle -> the collector is not authenticated (dev
        // only). this only actually skips verification (instead of esp-tls
        // hard-failing the connection with neither option set) because NVF_INSECURE's
        // Kconfig selects CONFIG_ESP_TLS_INSECURE +
        // CONFIG_ESP_TLS_SKIP_SERVER_CERT_VERIFY (Kconfig.projbuild).
        if (!s_cfg.insecure) {
            tls_cfg.crt_bundle_attach = esp_crt_bundle_attach;
        }
#else
        // regression fix follow-up: on a production build the skip-verify support is not
        // compiled in, so honoring a stored insecure=1 (e.g. written by an old
        // portal build's checkbox) would make esp-tls hard-fail every connect —
        // an unrecoverable reconnect-loop brick until an NVS erase. Ignore the
        // flag, verify with the bundle, and say so.
        if (s_cfg.insecure) {
            ESP_LOGW(TAG, "ignoring stored insecure=1: built without NVF_INSECURE; verifying the collector against the certificate bundle");
        }
        tls_cfg.crt_bundle_attach = esp_crt_bundle_attach;
#endif
    }

    int count = s_cfg.prepare_client_tls ? s_cfg.prepare_client_tls(s_cfg.station, s_cfg.ca_pem, selected, &tls_cfg) : 0;
    *choices = (count == 4 || count == -4) ? 4 : ((count == 2 || count == -2) ? 2 : 1);
    if (count < 0 || (count > 0 && !s_cfg.client_tls_proved)) {
        diagnostic(NH_TLS_FAILED, ESP_FAIL, 0);
        return NULL;
    }
    esp_tls_t *tls = esp_tls_init();
    if (!tls) { diagnostic(NH_TLS_FAILED,ENOMEM,0);return NULL; }
    int r = esp_tls_conn_new_sync(host, (int)strlen(host), s_cfg.port, &tls_cfg, tls);
    if (r != 1) {
        esp_tls_error_handle_t handle=NULL;int tls_code=0,tls_flags=0;
        esp_err_t code=0;
        if(esp_tls_get_error_handle(tls,&handle)==ESP_OK)
            code=esp_tls_get_and_clear_last_error(handle,&tls_code,&tls_flags);
        uint8_t kind=code==ESP_ERR_ESP_TLS_CANNOT_RESOLVE_HOSTNAME ? NH_DNS_FAILED :
            (code>=ESP_ERR_ESP_TLS_CANNOT_CREATE_SOCKET && code<=ESP_ERR_ESP_TLS_CONNECTION_TIMEOUT) ? NH_TCP_FAILED : NH_TLS_FAILED;
        diagnostic(kind,code,tls_code);
        if (kind != NH_TLS_FAILED) *choices = 1;
        ESP_LOGW(TAG,"connect failure: stage=%u code=%d tls=%d verify_flags=0x%x",kind,(int)code,tls_code,tls_flags);
        esp_tls_conn_destroy(tls);
        return NULL;
    }
    if (count && !s_cfg.client_tls_proved()) {
        diagnostic(NH_TLS_FAILED, ESP_FAIL, 0);
        esp_tls_conn_destroy(tls);
        return NULL;
    }
    return tls;
}

// session_keying_material exports the value a session proof signs. It exists only inside
// this TLS session and is never sent; the collector derives the same bytes on its side. A
// TLS 1.2 session exports it only with the extended master secret, which mbedTLS offers and
// the collector requires.
static bool session_keying_material(esp_tls_t *tls, uint8_t out[GNF1_EVIDENCE_EXPORTED_SIZE])
{
#if defined(MBEDTLS_SSL_KEYING_MATERIAL_EXPORT)
    mbedtls_ssl_context *ssl = esp_tls_get_ssl_context(tls);
    return ssl && mbedtls_ssl_export_keying_material(ssl, out, GNF1_EVIDENCE_EXPORTED_SIZE,
               GNF1_EVIDENCE_EXPORTER_LABEL, sizeof GNF1_EVIDENCE_EXPORTER_LABEL - 1, NULL, 0, 0) == 0;
#else
    (void)tls; (void)out;
    return false; // built without CONFIG_MBEDTLS_SSL_KEYING_MATERIAL_EXPORT
#endif
}

// handshake sends MAGIC + HELLO (+ EVIDENCE) and checks the WELCOME. Returns 0 on accept,
// -1 on error, -2 on an explicit rejection (back off hard, like navfeeder).
static int handshake(esp_tls_t *tls)
{
    if (tls_write_all(tls, (const uint8_t *)GNF1_MAGIC, 4) != 0) return -1;

    // The evidence is built first because the HELLO has to announce it: the collector reads
    // an EVIDENCE frame exactly when the flag says one follows. Heap, not this task's stack.
    uint8_t *evidence = NULL;
    size_t evidence_len = 0;
    if (s_cfg.evidence && (evidence = malloc(GNF1_EVIDENCE_MAX)) != NULL) {
        uint8_t exported[GNF1_EVIDENCE_EXPORTED_SIZE];
        bool have = session_keying_material(tls, exported);
        evidence_len = s_cfg.evidence(have ? exported : NULL, evidence, GNF1_EVIDENCE_MAX);
        memset(exported, 0, sizeof exported);
        if (evidence_len > GNF1_EVIDENCE_MAX) evidence_len = 0;
    }

    // s_cfg.session is validated once in pusher_start, so the only way this build can fail is
    // a token/station whose escaped form overflows the collector's own HELLO cap.
    char *hello = s_hello;
    int hn = gnf1_build_hello(hello, sizeof s_hello, s_cfg.token, s_cfg.station, s_cfg.feed,
                              s_cfg.session, false, evidence_len > 0, s_cfg.sbf_format);
    if(hn>0) {
        int extra=snprintf(hello+hn-1,sizeof s_hello-(size_t)hn+1,",\"delivery\":1%s}",
                           s_cfg.reception_control ? ",\"reception\":2" : "");
        hn=extra<0 || (size_t)extra>=sizeof s_hello-(size_t)hn+1 ? -1 : hn-1+extra;
    }
    if (hn < 0) {
        ESP_LOGE(TAG, "could not build HELLO (token/station too long?); dropping connection");
        free(evidence);
        return -1;
    }
    uint8_t hdr[GNF1_FRAME_HDR];
    gnf1_frame_header(hdr, GNF1_F_HELLO, (uint32_t)hn);
    int sent = tls_write_all(tls, hdr, sizeof hdr);
    if (sent == 0) sent = tls_write_all(tls, (const uint8_t *)hello, (size_t)hn);
    if (sent == 0 && evidence_len) {
        // Sent straight after the HELLO, without waiting: the collector authenticates the
        // HELLO and only then reads this frame, so an unauthenticated peer costs it nothing.
        gnf1_frame_header(hdr, GNF1_F_EVIDENCE, (uint32_t)evidence_len);
        sent = tls_write_all(tls, hdr, sizeof hdr);
        if (sent == 0) sent = tls_write_all(tls, evidence, evidence_len);
    }
    free(evidence);
    if (sent != 0) return -1;

    uint8_t buf[512];
    uint8_t type;
    size_t len;
    if (read_frame(tls, &type, buf, sizeof buf - 1, &len) != 0) return -1;
    if (type != GNF1_F_WELCOME) return -1;
    buf[len] = 0;
    uj_doc welcome;
    if (!uj_parse(&welcome,(const char *)buf,len)) return -1;
    const uj_node *accepted=uj_get(&welcome,uj_root(&welcome),"ok");
    const uj_node *durable=uj_get(&welcome,uj_root(&welcome),"durable_ack");
    const uj_node *sbf=uj_get(&welcome,uj_root(&welcome),"sbf");
    bool ok=accepted && accepted->kind==UJ_BOOL && accepted->number==1;
    // An sbf session sends nothing until the collector confirms the record format it asked
    // for; a collector that accepts the session without it would read no block correctly.
    if (ok && s_cfg.sbf_format && !(sbf && sbf->kind==UJ_UINT && sbf->number==s_cfg.sbf_format)) {
        ESP_LOGW(TAG, "collector accepted the session without confirming SBF record format %u: %.*s",
                 s_cfg.sbf_format, (int)len, (const char *)buf);
        uj_free(&welcome);
        return -2;
    }
    const uj_node *delivery = uj_get(&welcome, uj_root(&welcome), "delivery");
    s_delivery = ok && delivery && delivery->kind == UJ_UINT && delivery->number == 1;
    const uj_node *renew = uj_get(&welcome, uj_root(&welcome), "renewal");
    s_renewal = ok && renew && renew->kind == UJ_BOOL && renew->number == 1 &&
                s_cfg.renewal_csr && s_cfg.renewal_stage && s_cfg.renewal_confirm &&
                s_cfg.client_tls_proved && s_cfg.client_tls_proved();
    atomic_store(&s_durable,ok && durable && durable->kind==UJ_BOOL && durable->number==1);
    // The collector's verdict on the evidence is informational: it labels the data this
    // session sends and never decides whether the session continues.
    if (ok && evidence_len && s_cfg.hardware_trust)
        s_cfg.hardware_trust(uj_string(uj_get(&welcome,uj_root(&welcome),"hardware_trust")),
                             uj_string(uj_get(&welcome,uj_root(&welcome),"evidence_error")));
    uj_free(&welcome);
    if (!ok) {
        ESP_LOGW(TAG, "collector rejected handshake: %.*s", (int)len, (const char *)buf);
        return -2;
    }
    return 0;
}

// Send outside DATA so a reconnect can describe the current queue before
// replaying it. It never consumes a sequence number or advances an ACK.
static int send_delivery(esp_tls_t *tls)
{
    uint8_t frame[GNF1_FRAME_HDR + 76] = {0};
    uint8_t *b = frame + GNF1_FRAME_HDR;
    spool_delivery_t s;
    spool_delivery(&s);
    gnf1_frame_header(frame, GNF1_F_DELIVERY, 76);
    b[0] = 1;
    b[1] = s.replies;
    gnf1_be32(b+4, s.uptime);
    gnf1_be32(b+8, s.oldest);
    gnf1_be32(b+12, s.peak);
    gnf1_be32(b+16, s.ack_age);
    gnf1_be32(b+20, s.probe_age);
    gnf1_be32(b+24, s.used);
    gnf1_be32(b+28, s.bytes);
    gnf1_be32(b+32, s.queued);
    gnf1_be32(b+36, s.frames);
    gnf1_be64(b+40, s.dropped);
    gnf1_be32(b+48, s.last_duration);
    gnf1_be32(b+52, s.end_age);
    gnf1_be64(b+56, s.last_drops);
    gnf1_be32(b+64, s.active);
    gnf1_be64(b+68, s.active_drops);
    return tls_write_all(tls, frame, sizeof frame);
}

// send_record writes one spooled record as a DATA frame. A record that fits GNF1_RECORD_MAX goes
// out in one write; a larger one (an SBF block) as the DATA header and then the record itself,
// never cut short. Returns 0 on success.
static int send_record(esp_tls_t *tls, uint8_t frame[GNF1_DATA_MAX], const spool_frame_t *r)
{
    size_t flen = gnf1_encode_data(frame, r->seq, r->data, r->len);
    if (flen) return tls_write_all(tls, frame, flen);
    gnf1_data_header(frame, r->seq, r->len);
    int rc = tls_write_all(tls, frame, GNF1_DATA_HDR);
    return rc ? rc : tls_write_all(tls, r->data, r->len);
}

// --- one connection lifetime -------------------------------------------------------------

static int send_ping(esp_tls_t *tls)
{
    uint8_t f[GNF1_FRAME_HDR];
    gnf1_frame_header(f, GNF1_F_PING, 0);
    return tls_write_all(tls, f, sizeof f);
}

// serve drains the spool over one connection until it drops. Returns 0 when the session
// authenticated and then ran for at least USEFUL_CONN_S (a "useful" session — pusher_task
// resets the backoff ladder, regression fix), -2 on an auth rejection (back off hard), -1
// otherwise. The usefulness clock deliberately starts AFTER the handshake: a slow-FAILING
// connect (connect_collector's timeout_ms is 10 s, over USEFUL_CONN_S) must never count as
// useful, or an unreachable collector would reset backoff on every attempt and the ladder
// would never grow.
static int serve(const char *host, const char *verify, bool via_tunnel)
{
    s_diag_interface=via_tunnel?NH_VPN:NH_UNKNOWN;s_outstanding=false;s_io_failed=false;
    uint64_t attempt_ms=diag_now();diagnostic(NH_CONNECT_ATTEMPT,0,via_tunnel);
    esp_tls_t *tls = NULL;
    unsigned choices = 1;
    for (unsigned attempt = 0; attempt < choices; attempt++) {
        unsigned selected = preferred_certificate ^ attempt;
        s_io_failed = false;
        tls = connect_collector(host, verify, selected, &choices);
        int hs = tls ? handshake(tls) : -1;
        if (hs == 0) {
            preferred_certificate = selected;
            break;
        }
        if (tls) {
            if (hs == -2 || !s_io_failed) diagnostic(hs == -2 ? NH_AUTH_REJECTED : NH_HANDSHAKE_FAILED, hs, 0);
            esp_tls_conn_destroy(tls);
        }
        if (attempt + 1 >= choices) return hs;
        ESP_LOGI(TAG, "retrying this collector with another stored client certificate");
    }
    int64_t session_start_us = esp_timer_get_time(); // monotonic since boot

    int fd = -1;
    esp_err_t fdrc = esp_tls_get_conn_sockfd(tls, &fd);
    if (fdrc != ESP_OK || fd < 0) {
        // without a valid fd, readable() cannot actually wait (select needs the
        // fd), so the idle loop would degenerate into a 100% busy-spin on a task that is
        // deliberately NOT task-WDT-subscribed — a single-core C6 burning hot
        // indefinitely with no watchdog backstop and no self-heal. A connection we cannot
        // poll is a failed connection: tear it down and let the backoff loop reconnect.
        ESP_LOGW(TAG, "esp_tls_get_conn_sockfd failed (err=%d fd=%d); dropping connection",
                 (int)fdrc, fd);
        diagnostic(NH_TCP_FAILED,fdrc,fd);
        esp_tls_conn_destroy(tls);
        return -1;
    }
    atomic_store_explicit(&s_via_tunnel, via_tunnel, memory_order_relaxed);
    atomic_store_explicit(&s_connected, true, memory_order_relaxed);
    uint8_t peer[4]={0};
    if(s_cfg.socket_interface){uint8_t interface=s_cfg.socket_interface(fd,peer);if(!via_tunnel)s_diag_interface=interface;}
    network_health_path(s_diag_interface,peer);
    diagnostic(NH_COLLECTOR_CONNECTED,(int32_t)diag_duration(attempt_ms,diag_now()),via_tunnel);
    ESP_LOGI(TAG, "connected: station=%s feed=%s -> %s:%d%s", s_cfg.station, s_cfg.feed,
             host, s_cfg.port, via_tunnel ? " via tunnel" : "");
    // Stack evidence: the TLS handshake and the evidence builder have both run by the first
    // WELCOME, and they are this task's deepest path.
    static bool stack_logged;
    if (!stack_logged) {
        stack_logged = true;
        ESP_LOGI(TAG, "pusher stack minimum free=%u bytes after the first WELCOME",
                 (unsigned)uxTaskGetStackHighWaterMark(NULL));
    }

    uint64_t sent_upto = spool_acked(); // replay-on-reconnect: resume from the last ack
    spool_frame_t batch[DRAIN_BATCH];
    uint8_t frame[GNF1_DATA_MAX];
    int64_t last_tx_us = esp_timer_get_time();
    ack_progress_t progress = { .acked = sent_upto, .since_us = last_tx_us };

    int64_t next_renewal_poll = 0, next_delivery = 0;
    for (;;) {
        int64_t now = esp_timer_get_time();
        if (s_delivery && now >= next_delivery) {
            if (send_delivery(tls) != 0) break;
            next_delivery = now + 30000000;
        }
        if (s_renewal && now >= next_renewal_poll) {
            next_renewal_poll = now + RENEW_POLL_US;
            // A poll over a newly authenticated leaf is the installation receipt.
            if (s_cfg.renewal_confirm() && !send_renewal(tls, (const uint8_t *)"P", 1)) break;
        }
        if (!drain_acks(tls, fd, sent_upto)) break;
        if(spool_acked()>=sent_upto)s_outstanding=false;
        // healthy writes/PONGs are not historian progress. The C6's
        // default RAM ring holds about 100 s of traffic, so recover stalled
        // durability after 30 s rather than the larger C feeder's ten minutes.
        // Reconnect preserves s_cfg.session and replays from spool_acked().
        if (ack_progress_stalled(&progress, spool_acked(), sent_upto, esp_timer_get_time())) {
            diagnostic(NH_ACK_STALLED,(int32_t)diag_duration(s_outstanding_ms,diag_now()),0);
            ESP_LOGW(TAG, "durable ACK stalled with records outstanding; reconnecting for replay");
            break;
        }

        size_t n = spool_collect(sent_upto, batch, DRAIN_BATCH);
        if (n == 0) {
            // Prefer the tunnel: a direct session that began while the peer was down moves
            // over once the tunnel is up and nothing sent still awaits its ACK. The
            // reconnect replays from spool_acked() as always, so nothing is lost, and the
            // session counts as useful only if it ran long enough (return contract above).
            if (!via_tunnel && tunnel_preferred() && sent_upto == spool_acked() &&
                esp_timer_get_time() - session_start_us >= (int64_t)USEFUL_CONN_S * 1000000) {
                ESP_LOGI(TAG, "tunnel is up; moving the session onto it");
                diagnostic(NH_PATH_SWITCH,0,NH_VPN);
                break;
            }
            if (esp_timer_get_time() - last_tx_us >= (int64_t)KEEPALIVE_S * 1000000) {
                if (send_ping(tls) != 0) break;
                last_tx_us = esp_timer_get_time();
            }
            readable(tls, fd, 100); // wait briefly for ACKs / new work
            continue;
        }
        bool ok = true;
        for (size_t i = 0; i < n; i++) {
            if (ok) {
                if (send_record(tls, frame, &batch[i]) == 0) {
                    sent_upto = batch[i].seq;network_health_io(0,0,1);
                    if(!s_outstanding){s_outstanding=true;s_outstanding_ms=diag_now();}
                }
                else ok = false;
            }
            free(batch[i].data);
        }
        last_tx_us = esp_timer_get_time();
        if (!ok) break;
    }

    atomic_store_explicit(&s_connected, false, memory_order_relaxed);
    diagnostic(NH_COLLECTOR_CLOSED,0,0);
    atomic_store_explicit(&s_via_tunnel, false, memory_order_relaxed);
    atomic_store(&s_durable,false);
    esp_tls_conn_destroy(tls);
    uint64_t dropped = 0;
    size_t count = 0;
    spool_stats(NULL, &dropped, &count);
    ESP_LOGI(TAG, "disconnected (spooled=%u dropped=%llu)", (unsigned)count,
             (unsigned long long)dropped);
    return (esp_timer_get_time() - session_start_us >= (int64_t)USEFUL_CONN_S * 1000000) ? 0 : -1;
}

static void pusher_task(void *arg)
{
    (void)arg;
    int backoff = 1;
    char secondary[64];
    nav_endpoint_secondary(s_cfg.host, secondary, sizeof secondary);
    const char *host = s_cfg.host;
    unsigned waiting_for_time=0;
    for (;;) {
        // Certificate dates use the system clock. Capture/spooling continues
        // while the board time service or SNTP obtains a usable calendar.
        time_t utc=time(NULL);
        if(utc<1704067200 || utc>=4102444800LL) {
            if(waiting_for_time++%60==0)ESP_LOGI(TAG,"waiting for a usable system clock before collector TLS");
            vTaskDelay(pdMS_TO_TICKS(1000));continue;
        }
        waiting_for_time=0;
        // The WireGuard path is taken whenever its peer session is valid; TLS then verifies
        // the configured collector name against the certificate exactly as it does
        // directly. A down tunnel costs nothing: the public endpoint carries on.
        bool via_tunnel = tunnel_preferred();
        int rc = via_tunnel ? serve(s_cfg.tunnel_host, s_cfg.host, true)
                            : serve(host, NULL, false);
        if (via_tunnel && rc == -1)
            s_tunnel_retry_us = esp_timer_get_time() + TUNNEL_RETRY_US;
        // A new TLS connection verifies the selected hostname. Keep the same
        // session, credentials and durable ACK watermark when changing aliases.
        // Explicit authorization rejection retains the normal hard backoff. A tunnel
        // outcome says nothing about the public aliases, so it leaves that choice alone.
        if (rc != -2 && !via_tunnel)
            host = rc != 0 && host == s_cfg.host && secondary[0] ? secondary : s_cfg.host;
        // a useful session (authenticated + streamed >= USEFUL_CONN_S, see
        // serve()'s return contract) resets the ladder so a routine collector redeploy
        // weeks into uptime reconnects in ~1 s instead of the 30 s cap. Mirrors
        // navfeeder.c main's regression fix reset; failed/slow connects never reset (rc == -1).
        if (rc == 0) backoff = 1;
        int wait = (rc == -2) ? BACKOFF_MAX_S : backoff; // hard back-off on auth rejection
        // 0..25% jitter — a collector redeploy fails the whole fleet at the
        // same instant, and identical deterministic ladders would then re-attempt TLS
        // handshakes (the most expensive per-connection event on both ends) in
        // synchronized bursts. Mirrors navfeeder.c's sleep_with_jitter.
        int wait_ms = wait * 1000;
        wait_ms += (int)(esp_random() % ((unsigned)wait_ms / 4u + 1u));
        ESP_LOGI(TAG, "reconnecting in %d ms", wait_ms);
        vTaskDelay(pdMS_TO_TICKS(wait_ms));
        if (rc == -2) backoff = 1;
        else if ((backoff *= 2) > BACKOFF_MAX_S) backoff = BACKOFF_MAX_S;
    }
}

static char *dup_or_null(const char *s) { return s ? strdup(s) : NULL; }

// pusher_str_ok reports whether duplicating one config string succeeded :
// dup_or_null legitimately returns NULL for a NULL input (no value configured at all), but
// a non-NULL input turning into a NULL output means strdup failed under memory pressure --
// that must not be silently treated the same as "no value configured," which previously let
// connect_collector() go on to do strlen(s_cfg.host) on a NULL pointer.
static bool pusher_str_ok(const char *in, const char *out) { return !in || out; }

bool pusher_start(const pusher_cfg_t *cfg)
{
    // refuse to start without a usable session identity. Unreachable by
    // construction (app_main mints one before it builds this config), but the failure it
    // guards is deliberately loud rather than silent: an absent or malformed session makes
    // every single HELLO unbuildable/rejected, which would otherwise present as an endless
    // "reconnecting in N ms" loop with no stated cause.
    if (!gnf1_session_valid(cfg->session)) {
        ESP_LOGE(TAG, "pusher_start: missing or invalid GNF1 session identity; pusher not started");
        return false;
    }
    s_cfg = *cfg;
    // Duplicate the strings so the caller's buffers need not outlive us.
    s_cfg.host = dup_or_null(cfg->host);
    s_cfg.token = dup_or_null(cfg->token);
    s_cfg.station = dup_or_null(cfg->station);
    s_cfg.feed = dup_or_null(cfg->feed ? cfg->feed : "ubx");
    s_cfg.session = dup_or_null(cfg->session);
    s_cfg.ca_pem = dup_or_null(cfg->ca_pem);
    s_cfg.tunnel_host = dup_or_null(cfg->tunnel_host);
    if (!pusher_str_ok(cfg->host, s_cfg.host) ||
        !pusher_str_ok(cfg->tunnel_host, s_cfg.tunnel_host) ||
        !pusher_str_ok(cfg->token, s_cfg.token) ||
        !pusher_str_ok(cfg->station, s_cfg.station) ||
        !s_cfg.feed || // feed's input is never NULL (falls back to "ubx"), so its dup must succeed
        !s_cfg.session || // validated non-NULL above, so its dup must succeed too
        !pusher_str_ok(cfg->ca_pem, s_cfg.ca_pem)) {
        ESP_LOGE(TAG, "pusher_start: out of memory duplicating config strings; pusher not started");
        pusher_cfg_free();
        return false;
    }
    if (xTaskCreate(pusher_task, "pusher", PUSHER_STACK_BYTES, NULL, 6, NULL) != pdPASS) {
        // regression fix follow-up: a failed task create must not leak the owned copies or
        // leave s_cfg half-populated for a later retry to double-free.
        ESP_LOGE(TAG, "pusher_start: task create failed; pusher not started");
        pusher_cfg_free();
        return false;
    }
    return true;
}
