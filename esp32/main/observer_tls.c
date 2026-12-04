// GPS operational mTLS. NVS holds public leaves. Every private-key operation
// goes to the already-generated observer slot 0 on the board's shared I2C bus.
#include "observer_tls.h"
#include "ota_https.h"
#include "mcu_identity_core.h"
#include "board.h"
#include "esp_crt_bundle.h"
#include "esp_partition.h"
#include "esp_log.h"
#include "mbedtls/base64.h"
#include "mbedtls/oid.h"
#include "mbedtls/ssl.h"
#include "mbedtls/x509_crt.h"
#include "mbedtls/x509_csr.h"
#include "nvs.h"
#include "psa_crypto_driver_secure_element.h"
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CERT_CAP 1400
// One atomic NVS blob: version, two big-endian DER lengths, then both DERs.
#define HEADER 5
#define RECORD_CAP (HEADER + 2 * CERT_CAP)

typedef struct {
    psa_key_id_t id;
    mbedtls_pk_context key;
    bool signed_digest;
} slot_key_t;

// PSA calls the registered driver synchronously on the task performing the
// handshake or CSR. A concurrent OTA signature cannot prove a collector session.
static _Thread_local slot_key_t *signing_key;
static pthread_once_t register_once = PTHREAD_ONCE_INIT;
static psa_status_t registration_status = PSA_ERROR_BAD_STATE;

static psa_status_t slot_sign(uint8_t slot, const uint8_t *hash, size_t length,
                              uint8_t *sig, size_t capacity, size_t *written)
{
    if (slot != 0 || !signing_key || length != 32) return PSA_ERROR_INVALID_ARGUMENT;
    if (capacity < 64) return PSA_ERROR_BUFFER_TOO_SMALL;
    if (!observer_tls_sign_digest(hash, sig)) return PSA_ERROR_HARDWARE_FAILURE;
    *written = 64;
    signing_key->signed_digest = true;
    ESP_LOGD("observer_tls", "ATECC slot 0 signed SHA-256");
    return PSA_SUCCESS;
}

static psa_status_t slot_public(uint8_t slot, uint8_t *point, size_t capacity, size_t *written)
{
    if (slot != 0) return PSA_ERROR_INVALID_ARGUMENT;
    if (capacity < 64) return PSA_ERROR_BUFFER_TOO_SMALL;
    if (!observer_tls_public_key(point)) return PSA_ERROR_HARDWARE_FAILURE;
    *written = 64;
    return PSA_SUCCESS;
}

static void register_slot_driver(void)
{
    const secure_element_callbacks_t callbacks = {
        .sign = slot_sign,
        .export_pubkey = slot_public,
        .algorithm = PSA_ALG_ECDSA(PSA_ALG_SHA_256),
        .key_type = PSA_KEY_TYPE_ECC_KEY_PAIR(PSA_ECC_FAMILY_SECP_R1),
        .key_bits = 256,
    };
    registration_status = secure_element_register_callbacks(&callbacks);
}

static bool slot_key(slot_key_t *s)
{
    pthread_once(&register_once, register_slot_driver);
    if (registration_status != PSA_SUCCESS) return false;
    psa_key_attributes_t attr = PSA_KEY_ATTRIBUTES_INIT;
    psa_set_key_lifetime(&attr, PSA_KEY_LIFETIME_SECURE_ELEMENT_VOLATILE);
    psa_set_key_type(&attr, PSA_KEY_TYPE_ECC_KEY_PAIR(PSA_ECC_FAMILY_SECP_R1));
    psa_set_key_bits(&attr, 256);
    psa_set_key_usage_flags(&attr, PSA_KEY_USAGE_SIGN_HASH);
    psa_set_key_algorithm(&attr, PSA_ALG_ECDSA(PSA_ALG_SHA_256));
    const secure_element_opaque_key_t ref = {.slot_id = 0};
    return psa_import_key(&attr, (const uint8_t *)&ref, sizeof ref, &s->id) == PSA_SUCCESS &&
           mbedtls_pk_wrap_psa(&s->key, s->id) == 0;
}

static void release_slot(slot_key_t *s)
{
    if (signing_key == s) signing_key = NULL;
    mbedtls_pk_free(&s->key);
    if (s->id) psa_destroy_key(s->id);
    s->id = 0;
    s->signed_digest = false;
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
        slot_key_t *previous = signing_key;
        signing_key = &s;
        ok = !mbedtls_x509write_csr_set_subject_name(&csr, subject) &&
             !mbedtls_x509write_csr_set_subject_alternative_name(&csr, &san) &&
             !mbedtls_x509write_csr_pem(&csr, (unsigned char *)pem, capacity) && s.signed_digest;
        signing_key = previous;
    }
    mbedtls_x509write_csr_free(&csr);
    release_slot(&s);
    return ok;
}

static bool checked_leaf(mbedtls_x509_crt *crt, const unsigned char *der, size_t length,
                         const char *station, const slot_key_t *s)
{
    if (mbedtls_x509_crt_parse_der(crt, der, length) || crt->raw.len != length ||
        mbedtls_x509_crt_get_ca_istrue(crt)) return false;
    const mbedtls_x509_sequence *san = &crt->subject_alt_names, *eku = &crt->ext_key_usage;
    return crt->MBEDTLS_PRIVATE(key_usage) == MBEDTLS_X509_KU_DIGITAL_SIGNATURE &&
           !eku->next && eku->buf.len == MBEDTLS_OID_SIZE(MBEDTLS_OID_CLIENT_AUTH) &&
           !memcmp(eku->buf.p, MBEDTLS_OID_CLIENT_AUTH, eku->buf.len) &&
           !san->next && san->buf.tag == (MBEDTLS_ASN1_CONTEXT_SPECIFIC | MBEDTLS_X509_SAN_DNS_NAME) &&
           san->buf.len == strlen(station) && !memcmp(san->buf.p, station, san->buf.len) &&
           mbedtls_pk_check_pair(&crt->pk, &s->key) == 0;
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
    release_slot(&key);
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
    release_slot(&identity->key);
    identity->attached = identity->trial = false;
}

static esp_err_t attach_identity(mbedtls_ssl_config *conf, tls_identity_t *identity)
{
    mbedtls_ssl_conf_authmode(conf, MBEDTLS_SSL_VERIFY_REQUIRED);
    // Mbed TLS 1.2 signs CertificateVerify with the negotiated suite's PRF hash.
    // The IDF P-256 secure-element driver accepts a 32-byte digest. Advertise
    // SHA-256 suites for either server certificate type when attaching slot 0.
    static const int suites[] = {
#if CONFIG_MBEDTLS_SSL_PROTO_TLS1_3
        MBEDTLS_TLS1_3_AES_128_GCM_SHA256,
        MBEDTLS_TLS1_3_AES_256_GCM_SHA384,
        MBEDTLS_TLS1_3_CHACHA20_POLY1305_SHA256,
#endif
        MBEDTLS_TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
        MBEDTLS_TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
        MBEDTLS_TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
        MBEDTLS_TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
        0,
    };
    mbedtls_ssl_conf_ciphersuites(conf, suites);
    if (identity->server_ca.raw.p) mbedtls_ssl_conf_ca_chain(conf, &identity->server_ca, NULL);
    else if (esp_crt_bundle_attach(conf) != ESP_OK) return ESP_FAIL;
    identity->attached = !mbedtls_ssl_conf_own_cert(conf, &identity->cert, &identity->key.key);
    identity->key.signed_digest = false;
    signing_key = identity->attached ? &identity->key : NULL;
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
