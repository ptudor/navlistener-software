// GPS operational mTLS. NVS holds public leaves. Every private-key operation
// goes to the already-generated observer slot 0 on the board's shared I2C bus.
#include "observer_tls.h"
#include "ota_https.h"
#include "mcu_identity_core.h"
#include "board.h"
#include "esp_crt_bundle.h"
#include "esp_partition.h"
#include "esp_random.h"
#include "mbedtls/asn1write.h"
#include "mbedtls/base64.h"
#include "mbedtls/oid.h"
#include "mbedtls/ssl.h"
#include "mbedtls/x509_crt.h"
#include "mbedtls/x509_csr.h"
#include "nvs.h"
#include "pk_wrap.h"
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CERT_CAP 1400
// One atomic NVS blob: version, two big-endian DER lengths, then both DERs.
#define HEADER 5
#define RECORD_CAP (HEADER + 2 * CERT_CAP)

typedef struct {
    mbedtls_pk_info_t methods; // first member: recovered from pk_info by the sign callback
    mbedtls_pk_context key;
    bool signed_digest;
} slot_key_t;

static int slot_sign(mbedtls_pk_context *pk, mbedtls_md_type_t md, const unsigned char *hash,
                     size_t length, unsigned char *sig, size_t cap, size_t *written,
                     int (*rng)(void *, unsigned char *, size_t), void *rng_ctx)
{
    (void)rng; (void)rng_ctx;
    uint8_t raw[64];
    // P-256 ECDSA uses the leftmost 256 bits of wider SHA-2 digests.
    if (!((md == MBEDTLS_MD_SHA256 && length == 32) || (md == MBEDTLS_MD_SHA384 && length == 48) ||
          (md == MBEDTLS_MD_SHA512 && length == 64)) || !observer_tls_sign_digest(hash, raw))
        return MBEDTLS_ERR_PK_BAD_INPUT_DATA;
    unsigned char *end = sig + cap, *p = end;
    mbedtls_mpi integer;
    mbedtls_mpi_init(&integer);
    int rc = 0;
    for (int offset = 32; offset >= 0 && rc >= 0; offset -= 32) {
        rc = mbedtls_mpi_read_binary(&integer, raw + offset, 32);
        if (!rc) rc = mbedtls_asn1_write_mpi(&p, sig, &integer);
    }
    mbedtls_mpi_free(&integer);
    if (rc >= 0) rc = mbedtls_asn1_write_len(&p, sig, (size_t)(end - p));
    if (rc >= 0) rc = mbedtls_asn1_write_tag(&p, sig, MBEDTLS_ASN1_CONSTRUCTED | MBEDTLS_ASN1_SEQUENCE);
    if (rc < 0) return rc;
    *written = (size_t)(end - p);
    memmove(sig, p, *written);
    ((slot_key_t *)pk->MBEDTLS_PRIVATE(pk_info))->signed_digest = true;
    return 0;
}

static bool slot_key(slot_key_t *s)
{
    uint8_t point[65] = {4};
    if (!observer_tls_public_key(point + 1)) return false;
    int rc = mbedtls_pk_setup(&s->key, mbedtls_pk_info_from_type(MBEDTLS_PK_ECKEY));
    if (rc) return false;
    mbedtls_ecp_keypair *ec = mbedtls_pk_ec(s->key);
    rc = mbedtls_ecp_group_load(&ec->MBEDTLS_PRIVATE(grp), MBEDTLS_ECP_DP_SECP256R1);
    if (!rc) rc = mbedtls_ecp_point_read_binary(&ec->MBEDTLS_PRIVATE(grp), &ec->MBEDTLS_PRIVATE(Q), point, sizeof point);
    if (!rc) rc = mbedtls_ecp_check_pubkey(&ec->MBEDTLS_PRIVATE(grp), &ec->MBEDTLS_PRIVATE(Q));
    if (rc) return false;
    // ESP-IDF 5.5 / Mbed TLS 3.6 PK dispatch. Keep the standard public-point
    // methods, including cleanup, and supply only the hardware signature.
    s->methods = *s->key.MBEDTLS_PRIVATE(pk_info);
    s->methods.sign_func = slot_sign;
#if defined(MBEDTLS_ECP_RESTARTABLE)
    s->methods.sign_rs_func = NULL;
#endif
    s->key.MBEDTLS_PRIVATE(pk_info) = &s->methods;
    return true;
}

static int fill_random(void *ignored, unsigned char *out, size_t length)
{
    (void)ignored;
    esp_fill_random(out, length);
    return 0;
}

bool observer_tls_csr(const char *station, char *pem, size_t capacity)
{
    char subject[96];
    int n = snprintf(subject, sizeof subject, "CN=%s", station);
    if (n < 0 || (size_t)n >= sizeof subject) return false;
    slot_key_t s = {0};
    mbedtls_x509write_csr csr;
    mbedtls_x509write_csr_init(&csr);
    mbedtls_x509_san_list san = {0};
    san.node.type = MBEDTLS_X509_SAN_DNS_NAME;
    san.node.san.unstructured_name.p = (unsigned char *)station;
    san.node.san.unstructured_name.len = strlen(station);
    bool ok = slot_key(&s);
    if (ok) {
        mbedtls_x509write_csr_set_key(&csr, &s.key);
        mbedtls_x509write_csr_set_md_alg(&csr, MBEDTLS_MD_SHA256);
        ok = !mbedtls_x509write_csr_set_subject_name(&csr, subject) &&
             !mbedtls_x509write_csr_set_subject_alternative_name(&csr, &san) &&
             !mbedtls_x509write_csr_pem(&csr, (unsigned char *)pem, capacity, fill_random, NULL) && s.signed_digest;
    }
    mbedtls_x509write_csr_free(&csr);
    mbedtls_pk_free(&s.key);
    return ok;
}

static bool checked_leaf(mbedtls_x509_crt *crt, const unsigned char *der, size_t length,
                         const char *station, const slot_key_t *s)
{
    if (mbedtls_x509_crt_parse_der(crt, der, length) || crt->raw.len != length ||
        crt->MBEDTLS_PRIVATE(ca_istrue) || !mbedtls_pk_can_do(&crt->pk, MBEDTLS_PK_ECDSA)) return false;
    const mbedtls_x509_sequence *san = &crt->subject_alt_names, *eku = &crt->ext_key_usage;
    mbedtls_ecp_keypair *ec = mbedtls_pk_ec(crt->pk);
    return crt->MBEDTLS_PRIVATE(key_usage) == MBEDTLS_X509_KU_DIGITAL_SIGNATURE &&
           !eku->next && eku->buf.len == MBEDTLS_OID_SIZE(MBEDTLS_OID_CLIENT_AUTH) &&
           !memcmp(eku->buf.p, MBEDTLS_OID_CLIENT_AUTH, eku->buf.len) &&
           !san->next && san->buf.tag == (MBEDTLS_ASN1_CONTEXT_SPECIFIC | MBEDTLS_X509_SAN_DNS_NAME) &&
           san->buf.len == strlen(station) && !memcmp(san->buf.p, station, san->buf.len) &&
           ec->MBEDTLS_PRIVATE(grp).id == MBEDTLS_ECP_DP_SECP256R1 &&
           !mbedtls_ecp_point_cmp(&ec->MBEDTLS_PRIVATE(Q), &mbedtls_pk_ec(s->key)->MBEDTLS_PRIVATE(Q));
}

static size_t cert_length(const unsigned char *record, unsigned i)
{
    return ((size_t)record[1 + 2*i] << 8) | record[2 + 2*i];
}

// "leaves" always holds a v1 generation, including during an app rollback.
// The separate trial blob is [2][v1 candidate][v1 predecessor]. Its exact
// predecessor binds it to the currently installed generation.
#define TRIAL_CAP (1 + 2 * RECORD_CAP)
static pthread_mutex_t records_mutex = PTHREAD_MUTEX_INITIALIZER;


static size_t generation_size(const uint8_t *p, size_t n)
{
    if (n < HEADER || p[0] != 1) return 0;
    size_t a = cert_length(p, 0), b = cert_length(p, 1);
    if (!a || a > CERT_CAP || b > CERT_CAP || HEADER + a + b > n) return 0;
    return HEADER + a + b;
}

static uint8_t *load_blob(nvs_handle_t h, const char *name, size_t maximum, size_t *size)
{
    if (nvs_get_blob(h, name, NULL, size) != ESP_OK || *size < HEADER || *size > maximum) return NULL;
    uint8_t *record = malloc(*size);
    if (record && nvs_get_blob(h, name, record, size) == ESP_OK) return record;
    free(record);
    return NULL;
}

static bool generations(const uint8_t *record, size_t size, const uint8_t **first,
                        size_t *first_size, const uint8_t **previous)
{
    if (!record || !size) return false;
    size_t offset = record[0] == 2 ? 1 : 0;
    *first = record + offset;
    *first_size = generation_size(*first, size - offset);
    if (!*first_size) return false;
    size_t used = offset + *first_size;
    *previous = NULL;
    if (!offset) return used == size;
    size_t tail = generation_size(record + used, size - used);
    if (!tail || tail != size - used) return false;
    *previous = record + used;
    return true;
}

static uint8_t *load_record(nvs_handle_t h, size_t *size)
{
    uint8_t *active = load_blob(h, "leaves", RECORD_CAP, size);
    if (!active || generation_size(active, *size) != *size) return active;
    size_t n = 0, first_size;
    uint8_t *trial = load_blob(h, "trial", TRIAL_CAP, &n);
    const uint8_t *first, *previous;
    if (generations(trial, n, &first, &first_size, &previous) && previous &&
        n - 1 - first_size == *size && !memcmp(previous, active, *size)) {
        free(active);
        *size = n;
        return trial;
    }
    free(trial);
    return active;
}

static bool save_generation(nvs_handle_t h, const char *name, const uint8_t *buf, size_t len)
{
    if (nvs_set_blob(h, name, buf, len) != ESP_OK || nvs_commit(h) != ESP_OK) return false;
    // A reset after the active write is safe. A stale trial has the wrong
    // predecessor and will be ignored even if cleanup never ran.
    if (!strcmp(name, "leaves") && nvs_erase_key(h, "trial") == ESP_OK) (void)nvs_commit(h);
    return true;
}

static bool stage_generation(nvs_handle_t h, const uint8_t *new_generation, size_t length)
{
    size_t n = 0, active_size;
    uint8_t *original = load_record(h, &n);
    const uint8_t *active, *previous;
    bool ok = generations(original, n, &active, &active_size, &previous);
    if (ok && previous) {
        // Keep the proven fallback if an offer is replayed.
        ok = active_size == length && !memcmp(active, new_generation, length);
    } else if (ok) {
        uint8_t *both = malloc(1 + length + active_size);
        ok = both != NULL;
        if (both) {
            both[0] = 2;
            memcpy(both + 1, new_generation, length);
            memcpy(both + 1 + length, active, active_size);
            ok = save_generation(h, "trial", both, 1 + length + active_size);
            free(both);
        }
    }
    free(original);
    return ok;
}

static bool store_certificates(const char *station, char *certificates, bool trial)
{
    if (!certificates || !*certificates) return false;
    char *second = strchr(certificates, ' ');
    if (second) {
        *second++ = 0;
        if (!*second || strchr(second, ' ')) return false;
    }
    const char *tokens[] = {certificates, second};
    uint8_t *record = calloc(1, RECORD_CAP);
    if (!record) return false;
    record[0] = 1;
    size_t used = HEADER;
    slot_key_t key = {0};
    mbedtls_x509_crt certs[2] = {0};
    bool ok = slot_key(&key);
    for (unsigned i = 0; ok && i < 2 && tokens[i]; i++) {
        size_t size = 0;
        ok = !mbedtls_base64_decode(record + used, CERT_CAP, &size, (const unsigned char *)tokens[i], strlen(tokens[i])) &&
             size && checked_leaf(&certs[i], record + used, size, station, &key);
        if (ok) {
            record[1 + 2*i] = (uint8_t)(size >> 8);
            record[2 + 2*i] = (uint8_t)size;
            used += size;
        }
    }
    if (ok && second) {
        const mbedtls_x509_buf *a = &certs[0].authority_key_id.keyIdentifier, *b = &certs[1].authority_key_id.keyIdentifier;
        ok = !(certs[0].raw.len == certs[1].raw.len && !memcmp(certs[0].raw.p, certs[1].raw.p, certs[0].raw.len)) &&
             !(a->len && a->len == b->len && !memcmp(a->p, b->p, a->len));
    }
    if (ok) {
        pthread_mutex_lock(&records_mutex);
        nvs_handle_t h;
        ok = nvs_open_from_partition("update_meta", "gps_mtls", NVS_READWRITE, &h) == ESP_OK;
        if (ok) {
            ok = trial ? stage_generation(h, record, used) : save_generation(h, "leaves", record, used);
            nvs_close(h);
        }
        pthread_mutex_unlock(&records_mutex);
    }
    mbedtls_x509_crt_free(&certs[0]);
    mbedtls_x509_crt_free(&certs[1]);
    mbedtls_pk_free(&key.key);
    free(record);
    return ok;
}

// Owned exclusively by the pusher task. Console installs replace the NVS blob
// atomically; an established TLS connection keeps its own parsed certificate.
bool observer_tls_install(const char *station, char *certificates)
{
    return store_certificates(station, certificates, false);
}

bool observer_tls_stage(const char *station, char *certificates)
{
    return store_certificates(station, certificates, true);
}

typedef struct {
    slot_key_t key;
    mbedtls_x509_crt cert, server_ca;
    bool attached, trial;
} tls_identity_t;

// The collector and OTA worker can handshake concurrently. Each owns its parsed
// leaf and proof flag. The board driver serializes slot-0 operations on I2C.
static tls_identity_t collector_identity, firmware_identity;

static void release_identity(tls_identity_t *identity)
{
    mbedtls_x509_crt_free(&identity->cert);
    mbedtls_x509_crt_free(&identity->server_ca);
    mbedtls_pk_free(&identity->key.key);
    identity->key.signed_digest = identity->attached = identity->trial = false;
}

static esp_err_t attach_identity(mbedtls_ssl_config *conf, tls_identity_t *identity)
{
    mbedtls_ssl_conf_authmode(conf, MBEDTLS_SSL_VERIFY_REQUIRED);
    if (identity->server_ca.raw.p) mbedtls_ssl_conf_ca_chain(conf, &identity->server_ca, NULL);
    else if (esp_crt_bundle_attach(conf) != ESP_OK) return ESP_FAIL;
    identity->attached = !mbedtls_ssl_conf_own_cert(conf, &identity->cert, &identity->key.key);
    return identity->attached ? ESP_OK : ESP_FAIL;
}

static esp_err_t attach_collector(void *conf) { return attach_identity(conf, &collector_identity); }
static esp_err_t attach_firmware(void *conf) { return attach_identity(conf, &firmware_identity); }

static int prepare_identity(tls_identity_t *identity, const char *station, const char *ca, unsigned preferred)
{
    release_identity(identity);
    nvs_handle_t h;
    esp_err_t err = nvs_open_from_partition("update_meta", "gps_mtls", NVS_READONLY, &h);
    if (err == ESP_ERR_NVS_NOT_FOUND) return 0;
    // Earlier flash layouts have no place to install a client credential.
    // An existing partition that cannot be opened must fail closed.
    if (err == ESP_ERR_NVS_PART_NOT_FOUND &&
        !esp_partition_find_first(ESP_PARTITION_TYPE_DATA, ESP_PARTITION_SUBTYPE_DATA_NVS, "update_meta")) return 0;
    if (err != ESP_OK) return -1;
    size_t size = 0, first_size;
    uint8_t *record = load_record(h, &size);
    nvs_close(h);
    int count = -1;
    const uint8_t *first, *previous;
    if (generations(record, size, &first, &first_size, &previous)) {
        identity->trial = previous && !(preferred & 2);
        const uint8_t *generation = previous && !identity->trial ? previous : first;
        size_t a = cert_length(generation, 0), b = cert_length(generation, 1);
        bool alt = b && (preferred & 1);
        int choices = previous ? 4 : (b ? 2 : 1);
        count = -choices;
        if (slot_key(&identity->key) &&
            checked_leaf(&identity->cert, generation + HEADER + (alt ? a : 0), alt ? b : a, station, &identity->key) &&
            (!ca || !mbedtls_x509_crt_parse(&identity->server_ca, (const unsigned char *)ca, strlen(ca) + 1))) {
            count = choices;
        }
    }
    free(record);
    return count;
}

int observer_tls_prepare(const char *station, const char *ca, unsigned preferred, esp_tls_cfg_t *cfg)
{
    int count = prepare_identity(&collector_identity, station, ca, preferred);
    if (count > 0) {
        cfg->cacert_buf = NULL;
        cfg->cacert_bytes = 0;
        cfg->crt_bundle_attach = attach_collector;
    }
    return count;
}

bool observer_tls_proved(void) { return collector_identity.attached && collector_identity.key.signed_digest; }

int nvf_ota_tls_prepare(unsigned choice, esp_err_t (**attach)(void *))
{
    observer_board_identity_t board = {0};
    observer_board_identity(&board);
    if (!board.board_valid || !board.atecc_valid) return 0;
    char station[NVF_BOARD_OBSERVER_SIZE];
    nvf_commission_observer_id(board.board_uid, station);
    int count = prepare_identity(&firmware_identity, station, NULL, choice);
    if (count > 0) *attach = attach_firmware;
    return count;
}

bool nvf_ota_tls_proved(void) { return firmware_identity.attached && firmware_identity.key.signed_digest; }
void nvf_ota_tls_release(void) { release_identity(&firmware_identity); }

// Called only after this exact leaf has authenticated and the collector accepted
// HELLO. Permit the retirement poll only after durable local promotion.
bool observer_tls_confirm(void)
{
    if (!collector_identity.trial) return true;
    bool ok = false;
    pthread_mutex_lock(&records_mutex);
    nvs_handle_t h;
    if (nvs_open_from_partition("update_meta", "gps_mtls", NVS_READWRITE, &h) == ESP_OK) {
        size_t size = 0, first_size;
        uint8_t *record = load_record(h, &size);
        const uint8_t *first, *previous;
        if (generations(record, size, &first, &first_size, &previous) && previous) {
            const size_t a = cert_length(first, 0), b = cert_length(first, 1);
            const unsigned char *leaf = collector_identity.cert.raw.p;
            size_t n = collector_identity.cert.raw.len;
            if (n && ((a == n && !memcmp(first + HEADER, leaf, n)) ||
                      (b == n && !memcmp(first + HEADER + a, leaf, n)))) {
                ok = save_generation(h, "leaves", first, first_size);
            }
        }
        free(record);
        nvs_close(h);
    }
    pthread_mutex_unlock(&records_mutex);
    if (ok) collector_identity.trial = false;
    return ok;
}
