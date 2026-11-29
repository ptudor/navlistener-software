// GPS operational mTLS. NVS holds public leaves. Every private-key operation
// goes to the already-generated observer slot 0 on the board's shared I2C bus.
#include "observer_tls.h"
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

bool observer_tls_install(const char *station, char *certificates)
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
        nvs_handle_t h;
        ok = nvs_open_from_partition("update_meta", "gps_mtls", NVS_READWRITE, &h) == ESP_OK;
        if (ok) {
            ok = nvs_set_blob(h, "leaves", record, used) == ESP_OK && nvs_commit(h) == ESP_OK;
            nvs_close(h);
        }
    }
    mbedtls_x509_crt_free(&certs[0]);
    mbedtls_x509_crt_free(&certs[1]);
    mbedtls_pk_free(&key.key);
    free(record);
    return ok;
}

// Owned exclusively by the pusher task. Console installs replace the NVS blob
// atomically; an established TLS connection keeps its own parsed certificate.
static slot_key_t client_key;
static mbedtls_x509_crt client_cert, server_ca;
static bool attached;

// ESP-TLS passes the live mbedTLS configuration to its trust-bundle hook before
// ssl_setup. Install the same server trust as the bearer client and the slot-0
// client identity together. IDF 5.5 does not propagate the hook's return code,
// so the pusher also requires a successful CertificateVerify before sending HELLO.
static esp_err_t attach_credentials(void *config)
{
    mbedtls_ssl_config *conf = config;
    mbedtls_ssl_conf_authmode(conf, MBEDTLS_SSL_VERIFY_REQUIRED);
    if (server_ca.raw.p) mbedtls_ssl_conf_ca_chain(conf, &server_ca, NULL);
    else if (esp_crt_bundle_attach(conf) != ESP_OK) return ESP_FAIL;
    attached = !mbedtls_ssl_conf_own_cert(conf, &client_cert, &client_key.key);
    return attached ? ESP_OK : ESP_FAIL;
}

int observer_tls_prepare(const char *station, const char *ca, unsigned preferred, esp_tls_cfg_t *cfg)
{
    mbedtls_x509_crt_free(&client_cert);
    mbedtls_x509_crt_free(&server_ca);
    mbedtls_pk_free(&client_key.key);
    client_key.signed_digest = attached = false;
    nvs_handle_t h;
    esp_err_t err = nvs_open_from_partition("update_meta", "gps_mtls", NVS_READONLY, &h);
    if (err == ESP_ERR_NVS_NOT_FOUND) return 0;
    // Earlier flash layouts have no place to install a client credential.
    // An existing partition that cannot be opened must fail closed.
    if (err == ESP_ERR_NVS_PART_NOT_FOUND &&
        !esp_partition_find_first(ESP_PARTITION_TYPE_DATA, ESP_PARTITION_SUBTYPE_DATA_NVS, "update_meta")) return 0;
    if (err != ESP_OK) return -1;
    size_t size = 0;
    err = nvs_get_blob(h, "leaves", NULL, &size);
    uint8_t *record = NULL;
    if (err == ESP_OK && size > HEADER && size <= RECORD_CAP && (record = malloc(size)) != NULL)
        err = nvs_get_blob(h, "leaves", record, &size);
    nvs_close(h);
    int count = -1;
    if (record && err == ESP_OK && size >= HEADER && record[0] == 1) {
        size_t first = cert_length(record, 0), second = cert_length(record, 1);
        if (first > 0 && first <= CERT_CAP && second <= CERT_CAP && HEADER + first + second == size) {
            bool alt = second && (preferred & 1);
            if (second) count = -2;
            if (slot_key(&client_key) &&
                checked_leaf(&client_cert, record + HEADER + (alt ? first : 0), alt ? second : first, station, &client_key) &&
                (!ca || !mbedtls_x509_crt_parse(&server_ca, (const unsigned char *)ca, strlen(ca) + 1))) {
                cfg->cacert_buf = NULL;
                cfg->cacert_bytes = 0;
                cfg->crt_bundle_attach = attach_credentials;
                count = second ? 2 : 1;
            }
        }
    }
    free(record);
    return count;
}

bool observer_tls_proved(void) { return attached && client_key.signed_digest; }
