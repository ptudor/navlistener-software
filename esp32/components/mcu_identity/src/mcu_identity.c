// mcu_identity — see include/mcu_identity.h and esp32/docs/COMMISSIONING.md.
//
// Order of operations when a key is made, and why:
//   1. generate the RSA key and the HMAC key in internal RAM, from a seeded DRBG;
//   2. encrypt the private parameters for the Digital Signature peripheral;
//   3. STORE the ciphertext and the public key, marked staged;
//   4. burn the HMAC key into a free eFuse block (read- and write-protected);
//   5. sign through the peripheral, verify under the public key, mark ready;
//   6. only then seal the eFuse read-protection field, so no later block can be protected.
// A reset before 4 leaves ciphertext nobody can use and no eFuse changed: start() discards it
// and the bench retries. A reset after 4 leaves a burned key whose ciphertext is already
// stored: start() runs step 5, and `commission seal` finishes step 6. A burned key never
// exists without its ciphertext. A block that fails 4's protection check or 5 is recorded as
// a fault and the field stays unsealed, so another free block can still be tried. The §4
// security bit for the key is reported only once all of 4, 5 and 6 hold.

#include "mbedtls/bignum.h" // DS needs R-squared modulo N in its native limb format.
#include "mcu_identity.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "sdkconfig.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "bootloader_random.h"
#include "esp_ds.h"
#include "esp_efuse.h"
#include "esp_efuse_table.h"
#include "esp_flash_encrypt.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_random.h"
#include "esp_secure_boot.h"
#include "esp_wifi.h"
#include "psa/crypto.h"
#include "mbedtls/asn1.h"
#include "mbedtls/pk.h"
#include "mbedtls/platform_util.h"
#include "nvs.h"
#include "nvs_flash.h"
#include "journal.h"

#ifndef CONFIG_NVF_UPDATE_TEST_KEYS
#define CONFIG_NVF_UPDATE_TEST_KEYS 0
#endif
#ifndef CONFIG_NVF_UPDATE_PROFILE_OPEN
#define CONFIG_NVF_UPDATE_PROFILE_OPEN 0
#endif
#ifndef CONFIG_NVF_MCU_KEY_UNLOCKED_TEST
#define CONFIG_NVF_MCU_KEY_UNLOCKED_TEST 0
#endif
#ifndef CONFIG_NVS_ENCRYPTION
#define CONFIG_NVS_ENCRYPTION 0
#endif

static const char *TAG = "mcu_identity";
static const char PARTITION[] = "update_meta", NAMESPACE[] = "hwtrust";
static const uint8_t CONTEXT_MAGIC[4] = { 'N', 'D', 'S', 1 };
#define CONTEXT_SIZE (sizeof CONTEXT_MAGIC + sizeof(esp_ds_data_t))
_Static_assert(CONTEXT_SIZE <= NVF_MCU_DS_CONTEXT_MAX, "exported Digital Signature context exceeds its bound");
#define DS_PURPOSE ESP_EFUSE_KEY_PURPOSE_HMAC_DOWN_DIGITAL_SIGNATURE

static SemaphoreHandle_t lock;
static nvs_handle_t storage;
static bool storage_ready;
static nvf_mcu_key_state_t key_state = NVF_MCU_KEY_ABSENT;
static int key_block = -1;
static esp_ds_data_t *ds_data;              // internal RAM; NULL without a usable context
static uint8_t spki[NVF_MCU_KEY_DER_MAX];
static size_t spki_len;
static uint8_t record[NVF_COMMISSION_RECORD_SIZE];
static bool record_present;
static uint8_t faulted;                     // key blocks recorded as burned and unusable
static char verdict_trust[16], verdict_error[24];
static uint32_t journaled_verdict = UINT32_MAX;
static _Thread_local bool generating_private_key;

bool nvf_mcu_identity_needs_internal_ram(void) { return generating_private_key; }

static bool sha256(const void *data, size_t size, uint8_t out[32])
{
    size_t written;
    return psa_hash_compute(PSA_ALG_SHA_256, data, size, out, 32, &written) == PSA_SUCCESS;
}

// --- eFuse state -------------------------------------------------------------------------

static bool block_protected(esp_efuse_block_t block)
{
    return esp_efuse_get_key_purpose(block) == DS_PURPOSE && esp_efuse_get_key_dis_read(block) &&
           esp_efuse_get_key_dis_write(block) && esp_efuse_get_keypurpose_dis_write(block);
}
// What eFuse key block i holds, for the portable key-state decisions.
static nvf_mcu_block_use_t block_use(int i)
{
    esp_efuse_block_t block = EFUSE_BLK_KEY0 + i;
    if (esp_efuse_key_block_unused(block)) return NVF_MCU_BLOCK_UNUSED;
    if (esp_efuse_get_key_purpose(block) != DS_PURPOSE) return NVF_MCU_BLOCK_OTHER;
    return block_protected(block) ? NVF_MCU_BLOCK_DS_PROTECTED : NVF_MCU_BLOCK_DS_UNPROTECTED;
}

static bool sealed(void) { return esp_efuse_read_field_bit(ESP_EFUSE_WR_DIS_RD_DIS); }

uint16_t nvf_mcu_identity_security(void)
{
    nvf_chip_security_t chip = {
        .secure_boot = esp_secure_boot_enabled(),
        .flash_enc_release = esp_get_flash_encryption_mode() == ESP_FLASH_ENC_MODE_RELEASE,
        .jtag_disabled = esp_efuse_read_field_bit(ESP_EFUSE_DIS_PAD_JTAG) && esp_efuse_read_field_bit(ESP_EFUSE_DIS_USB_JTAG),
        .secure_download = esp_efuse_read_field_bit(ESP_EFUSE_ENABLE_SECURITY_DOWNLOAD) || esp_efuse_read_field_bit(ESP_EFUSE_DIS_DOWNLOAD_MODE),
        .rd_dis_sealed = sealed(),
    };
    if (lock) {
        xSemaphoreTake(lock, portMAX_DELAY);
        chip.key_ready = key_state == NVF_MCU_KEY_READY;
        chip.key_block_protected = key_block >= 0 && block_protected(EFUSE_BLK_KEY0 + key_block);
        xSemaphoreGive(lock);
    }
    return nvf_commission_security_bits(&chip);
}

bool nvf_mcu_identity_secure_boot_keys(uint8_t out[32])
{
    memset(out, 0, 32);
    if (!esp_secure_boot_enabled()) return false;
    uint8_t digests[3][32] = {{0}};
    for (unsigned i = 0; i < 3; i++) {
        esp_efuse_block_t block;
        if (esp_efuse_get_digest_revoke(i) ||
            !esp_efuse_find_purpose(ESP_EFUSE_KEY_PURPOSE_SECURE_BOOT_DIGEST0 + i, &block)) continue;
        if (esp_efuse_read_block(block, digests[i], 0, 256) != ESP_OK) return false;
    }
    return sha256(digests, sizeof digests, out);
}

// --- signing through the peripheral ------------------------------------------------------

// The peripheral takes and returns the operand as little-endian words; PKCS#1 encodings are
// big-endian byte strings. Reversing the bytes converts one to the other on this CPU.
static void reverse(const uint8_t *in, uint8_t *out, size_t n) { for (size_t i = 0; i < n; i++) out[i] = in[n - 1 - i]; }

static esp_err_t ds_sign(const esp_ds_data_t *data, int block, const uint8_t digest[32], uint8_t signature[NVF_MCU_KEY_BYTES])
{
    // IDF sizes both transfers from this plaintext field of the stored context.
    if (data->rsa_length != ESP_DS_RSA_3072) return ESP_ERR_INVALID_SIZE;
    uint8_t salt[NVF_MCU_PSS_SALT], em[NVF_MCU_KEY_BYTES];
    esp_fill_random(salt, sizeof salt);
    if (!nvf_pss_encode(digest, salt, sha256, em, sizeof em)) return ESP_FAIL;
    uint8_t *message = heap_caps_malloc(2 * NVF_MCU_KEY_BYTES, MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT);
    if (!message) return ESP_ERR_NO_MEM;
    uint8_t *result = message + NVF_MCU_KEY_BYTES;
    reverse(em, message, NVF_MCU_KEY_BYTES);
    esp_err_t err = esp_ds_sign(message, data, (hmac_key_id_t)block, result);
    if (err == ESP_OK) reverse(result, signature, NVF_MCU_KEY_BYTES);
    heap_caps_free(message);
    return err;
}

static bool sequence(uint8_t **p, const uint8_t *end)
{
    size_t length;
    return mbedtls_asn1_get_tag(p, end, &length, MBEDTLS_ASN1_CONSTRUCTED | MBEDTLS_ASN1_SEQUENCE) == 0 &&
           length == (size_t)(end - *p);
}

static bool import_verifier(const uint8_t *der, size_t len, psa_key_id_t *id)
{
    mbedtls_pk_context pk;
    mbedtls_pk_init(&pk);
    uint8_t raw[NVF_MCU_KEY_BYTES + 16];
    size_t size, modulus_len;
    bool ok = mbedtls_pk_parse_public_key(&pk, der, len) == 0 &&
              mbedtls_pk_get_key_type(&pk) == PSA_KEY_TYPE_RSA_PUBLIC_KEY &&
              mbedtls_pk_get_bitlen(&pk) == NVF_MCU_KEY_BITS &&
              mbedtls_pk_write_pubkey_psa(&pk, raw, sizeof raw, &size) == 0;
    mbedtls_pk_free(&pk);
    if (!ok) return false;
    uint8_t *p = raw, *end = raw + size;
    if (!sequence(&p, end) || mbedtls_asn1_get_tag(&p, end, &modulus_len, MBEDTLS_ASN1_INTEGER)) return false;
    p += modulus_len;
    int exponent;
    if (mbedtls_asn1_get_int(&p, end, &exponent) || exponent != 65537 || p != end) return false;
    psa_key_attributes_t attr = PSA_KEY_ATTRIBUTES_INIT;
    psa_set_key_type(&attr, PSA_KEY_TYPE_RSA_PUBLIC_KEY);
    psa_set_key_algorithm(&attr, PSA_ALG_RSA_PSS(PSA_ALG_SHA_256));
    psa_set_key_usage_flags(&attr, PSA_KEY_USAGE_VERIFY_HASH);
    return psa_import_key(&attr, raw, size, id) == PSA_SUCCESS;
}

// self_test proves the stored ciphertext, the burned eFuse key and the public key belong
// together: a signature made by the peripheral must verify under the public key, with an
// independent verifier (mbedTLS) and the exact parameters the collector uses.
static esp_err_t self_test(const esp_ds_data_t *data, int block, const uint8_t *der, size_t der_len)
{
    static const char message[] = "navlistener microcontroller key self-test";
    uint8_t digest[32], *signature = malloc(NVF_MCU_KEY_BYTES);
    if (!signature) return ESP_ERR_NO_MEM;
    psa_key_id_t verifier = 0;
    esp_err_t err = ESP_FAIL;
    if (sha256(message, sizeof message - 1, digest) && import_verifier(der, der_len, &verifier) &&
        (err = ds_sign(data, block, digest, signature)) == ESP_OK) {
        // PSA_ALG_RSA_PSS requires a hash-length salt (32 bytes for SHA-256).
        psa_status_t status = psa_verify_hash(verifier, PSA_ALG_RSA_PSS(PSA_ALG_SHA_256), digest,
                                              sizeof digest, signature, NVF_MCU_KEY_BYTES);
        if (status == PSA_ERROR_INVALID_SIGNATURE) err = ESP_ERR_INVALID_CRC;
        else if (status != PSA_SUCCESS) err = ESP_FAIL;
    }
    if (verifier) psa_destroy_key(verifier);
    free(signature);
    return err;
}

// Only a completed mismatch justifies permanently recording a spent block.
static bool invalid_context(esp_err_t err)
{
    return err == ESP_ERR_INVALID_CRC || err == ESP_ERR_INVALID_SIZE ||
           err == ESP_ERR_HW_CRYPTO_DS_INVALID_DIGEST || err == ESP_ERR_HW_CRYPTO_DS_INVALID_PADDING;
}

// --- storage -----------------------------------------------------------------------------

static esp_err_t store_key(const esp_ds_data_t *data, const uint8_t *der, size_t der_len, int block, uint8_t state)
{
    uint8_t *context = malloc(CONTEXT_SIZE);
    if (!context) return ESP_ERR_NO_MEM;
    memcpy(context, CONTEXT_MAGIC, sizeof CONTEXT_MAGIC);
    memcpy(context + sizeof CONTEXT_MAGIC, data, sizeof *data);
    esp_err_t err = nvs_set_blob(storage, "ds_ctx", context, CONTEXT_SIZE);
    free(context);
    if (err == ESP_OK) err = nvs_set_blob(storage, "spki", der, der_len);
    if (err == ESP_OK) err = nvs_set_u8(storage, "block", (uint8_t)block);
    if (err == ESP_OK) err = nvs_set_u8(storage, "state", state);
    return err == ESP_OK ? nvs_commit(storage) : err;
}
static esp_err_t store_state(uint8_t state)
{
    esp_err_t err = nvs_set_u8(storage, "state", state);
    return err == ESP_OK ? nvs_commit(storage) : err;
}
static void discard_key(void)
{
    (void)nvs_erase_key(storage, "ds_ctx"); (void)nvs_erase_key(storage, "spki");
    (void)nvs_erase_key(storage, "block"); (void)nvs_erase_key(storage, "state");
    (void)nvs_commit(storage);
}
static void adopt(esp_ds_data_t *data, const uint8_t *der, size_t der_len, int block, nvf_mcu_key_state_t state)
{
    if (ds_data && ds_data != data) heap_caps_free(ds_data);
    ds_data = data; key_block = block; key_state = state;
    if (der != spki) memcpy(spki, der, der_len);
    spki_len = der_len;
}
static esp_ds_data_t *context_alloc(void) { return heap_caps_calloc(1, sizeof(esp_ds_data_t), MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT); }

// A recorded fault outlives discard_key(): it is what tells a later boot that a burned
// Digital Signature block is a known reject and not a key waiting for its ciphertext.
static void record_fault(int block)
{
    faulted |= (uint8_t)(1u << block);
    (void)nvs_set_u8(storage, "faulted", faulted);
    (void)store_state(NVF_MCU_STORED_FAULT);
}
static bool fault_confirmed(void) { return key_state == NVF_MCU_KEY_FAULT && key_block >= 0 && (faulted >> key_block & 1); }
// With nothing usable stored, the eFuses and the recorded faults decide (nvf_mcu_key_unstored).
static void resolve_unstored(void)
{
    nvf_mcu_block_use_t use[6];
    for (int i = 0; i < 6; i++) use[i] = block_use(i);
    key_state = nvf_mcu_key_unstored(faulted, use, &key_block);
    if (key_state == NVF_MCU_KEY_ORPHANED)
        ESP_LOGW(TAG, "eFuse key block %d holds a Digital Signature key but its ciphertext is not stored; restore it from the factory record", key_block);
}

// load_key resolves the stored state against the eFuses. Caller holds the lock.
static void load_key(void)
{
    uint8_t state = NVF_MCU_STORED_NONE, block = 0;
    if (nvs_get_u8(storage, "faulted", &faulted) != ESP_OK) faulted = 0;
    faulted &= 0x3f;
    size_t context_len = CONTEXT_SIZE, der_len = sizeof spki;
    uint8_t *context = malloc(CONTEXT_SIZE);
    esp_ds_data_t *data = context_alloc();
    bool stored = context && data && nvs_get_u8(storage, "state", &state) == ESP_OK && state != NVF_MCU_STORED_NONE &&
        nvs_get_u8(storage, "block", &block) == ESP_OK && block < 6 &&
        nvs_get_blob(storage, "ds_ctx", context, &context_len) == ESP_OK && context_len == CONTEXT_SIZE &&
        !memcmp(context, CONTEXT_MAGIC, sizeof CONTEXT_MAGIC) &&
        nvs_get_blob(storage, "spki", spki, &der_len) == ESP_OK;
    if (stored) memcpy(data, context + sizeof CONTEXT_MAGIC, sizeof *data);
    if (!context || !data) ESP_LOGE(TAG, "out of memory while loading the microcontroller key; it is unavailable until the next boot");
    free(context);
    if (!stored) {
        heap_caps_free(data);
        resolve_unstored();
        return;
    }
    nvf_mcu_key_action_t action = nvf_mcu_key_action(state, block_use(block));
    if (action == NVF_MCU_KEY_DISCARD) {
        // Staged: a reset before the burn, so the HMAC key died with RAM and the ciphertext
        // is unusable. Ready or faulted: this chip's block is free, or serves another purpose,
        // so the ciphertext was stored for another chip (NVS restored from another unit, or the
        // update_meta image copied). Nothing was burned here, so nothing is recorded as a
        // fault: the eFuses alone say what this chip has.
        if (state == NVF_MCU_STORED_STAGED)
            ESP_LOGW(TAG, "discarding a key generation interrupted before its eFuse burn; nothing was burned");
        else
            ESP_LOGW(TAG, "discarding a stored microcontroller key that is not this chip's: eFuse key block %u holds no Digital Signature key", block);
        discard_key();
        heap_caps_free(data);
        resolve_unstored();
        return;
    }
    nvf_mcu_key_state_t resolved = NVF_MCU_KEY_FAULT;
    if (action == NVF_MCU_KEY_RECORD_FAULT) {
        if (state != NVF_MCU_STORED_FAULT)
            ESP_LOGE(TAG, "eFuse key block %u is not a fully protected Digital Signature key", block);
        if (state != NVF_MCU_STORED_FAULT || !(faulted >> block & 1)) record_fault(block);
    } else {
        esp_err_t err = self_test(data, block, spki, der_len);
        if (err == ESP_OK) resolved = NVF_MCU_KEY_READY;
        else ESP_LOGE(TAG, "microcontroller key self-test failed on eFuse key block %u: %s", block, esp_err_to_name(err));
        // Only a completed test changes what is stored. A test that could not finish (no
        // memory, a verifier or peripheral error) leaves the state as it was: unresolved for
        // this boot, and tested again at the next.
        if (err == ESP_OK && state == NVF_MCU_STORED_STAGED) (void)store_state(NVF_MCU_STORED_READY);
        else if (invalid_context(err)) record_fault(block);
    }
    adopt(data, spki, der_len, block, resolved);
    if (resolved == NVF_MCU_KEY_READY && !sealed())
        ESP_LOGW(TAG, "the microcontroller key is ready but eFuse read protection is not sealed; run `commission seal`");
}

esp_err_t nvf_mcu_identity_start(void)
{
    if (!lock && !(lock = xSemaphoreCreateMutex())) return ESP_ERR_NO_MEM;
    esp_err_t err = nvs_open_from_partition(PARTITION, NAMESPACE, NVS_READWRITE, &storage);
#if !CONFIG_NVS_ENCRYPTION && !CONFIG_NVF_UPDATE_PROFILE_COMMON
    // Without the updater nothing else initialises this partition. An encrypted partition
    // is only ever opened by the updater's secure initialisation, never as plaintext here.
    if (err == ESP_ERR_NVS_PART_NOT_FOUND && nvs_flash_init_partition(PARTITION) == ESP_OK)
        err = nvs_open_from_partition(PARTITION, NAMESPACE, NVS_READWRITE, &storage);
#endif
    if (err != ESP_OK) {
        ESP_LOGW(TAG, "hardware trust storage unavailable: %s; no evidence will be presented", esp_err_to_name(err));
        return err;
    }
    xSemaphoreTake(lock, portMAX_DELAY);
    storage_ready = true;
    load_key();
    size_t len = sizeof record;
    nvf_commission_statement_t s;
    record_present = nvs_get_blob(storage, "record", record, &len) == ESP_OK && nvf_commission_record_parse(record, len, &s);
    if (record_present)
        ESP_LOGI(TAG, "commissioning record installed: profile=%u generation=%u key=%s",
                 s.profile, (unsigned)s.generation, key_state == NVF_MCU_KEY_READY ? "ready" : "unavailable");
    xSemaphoreGive(lock);
    return ESP_OK;
}

void nvf_mcu_identity_status(nvf_mcu_identity_status_t *out)
{
    *out = (nvf_mcu_identity_status_t){ .key_block = -1 };
    if (!lock) return;
    out->security = nvf_mcu_identity_security();
    out->rd_dis_sealed = sealed();
    xSemaphoreTake(lock, portMAX_DELAY);
    out->key = key_state; out->key_block = key_block; out->record = record_present;
    nvf_commission_statement_t s;
    if (record_present && nvf_commission_record_parse(record, sizeof record, &s)) {
        out->record_profile = s.profile; out->record_generation = s.generation;
    }
    memcpy(out->hardware_trust, verdict_trust, sizeof verdict_trust);
    memcpy(out->evidence_error, verdict_error, sizeof verdict_error);
    xSemaphoreGive(lock);
}

size_t nvf_mcu_identity_public_key(uint8_t *out, size_t cap)
{
    if (!lock) return 0;
    xSemaphoreTake(lock, portMAX_DELAY);
    size_t n = ds_data && spki_len <= cap ? spki_len : 0;
    if (n) memcpy(out, spki, n);
    xSemaphoreGive(lock);
    return n;
}
size_t nvf_mcu_identity_ds_context(uint8_t *out, size_t cap)
{
    if (!lock) return 0;
    xSemaphoreTake(lock, portMAX_DELAY);
    size_t n = ds_data && cap >= CONTEXT_SIZE ? CONTEXT_SIZE : 0;
    if (n) { memcpy(out, CONTEXT_MAGIC, sizeof CONTEXT_MAGIC); memcpy(out + sizeof CONTEXT_MAGIC, ds_data, sizeof *ds_data); }
    xSemaphoreGive(lock);
    return n;
}
size_t nvf_mcu_identity_record(uint8_t out[NVF_COMMISSION_RECORD_SIZE])
{
    if (!lock) return 0;
    xSemaphoreTake(lock, portMAX_DELAY);
    size_t n = record_present ? sizeof record : 0;
    if (n) memcpy(out, record, n);
    xSemaphoreGive(lock);
    return n;
}
bool nvf_mcu_identity_key_sha256(uint8_t out[32])
{
    if (!lock) return false;
    xSemaphoreTake(lock, portMAX_DELAY);
    bool ok = key_state == NVF_MCU_KEY_READY && sha256(spki, spki_len, out);
    xSemaphoreGive(lock);
    return ok;
}

// --- bench operations --------------------------------------------------------------------

#if !CONFIG_NVF_UPDATE_PROFILE_OPEN
// True random numbers need an entropy source. The radio provides one whenever Wi-Fi is up,
// which is the normal state at the bench (station mode or the setup access point). Without
// it the SAR ADC source is enabled for the duration; nothing in this firmware uses the ADC.
static bool entropy_begin(void)
{
    wifi_mode_t mode;
    if (esp_wifi_get_mode(&mode) == ESP_OK && mode != WIFI_MODE_NULL) return false;
    bootloader_random_enable();
    return true;
}
static void entropy_end(bool enabled) { if (enabled) bootloader_random_disable(); }

// generate_key fills the peripheral parameters, the ciphertext and the public key, and leaves
// the HMAC key for commit_key to burn. It touches no shared state, so the identity lock is
// not held while it runs. Every other intermediate that depends on the private key is erased
// before it returns, and on a fault the HMAC key is too.
static const char *generate_key(esp_ds_data_t *data, uint8_t *der, size_t *der_len, uint8_t hmac_key[32])
{
    const char *fault = NULL;
    uint8_t iv[ESP_DS_IV_LEN];
    esp_ds_p_data_t *params = heap_caps_calloc(1, sizeof *params, MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT);
    const size_t capacity = PSA_KEY_EXPORT_RSA_KEY_PAIR_MAX_SIZE(NVF_MCU_KEY_BITS);
    uint8_t *private_der = heap_caps_malloc(capacity, MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT);
    psa_key_attributes_t attr = PSA_KEY_ATTRIBUTES_INIT;
    psa_set_key_type(&attr, PSA_KEY_TYPE_RSA_KEY_PAIR);
    psa_set_key_bits(&attr, NVF_MCU_KEY_BITS);
    psa_set_key_usage_flags(&attr, PSA_KEY_USAGE_EXPORT | PSA_KEY_USAGE_SIGN_HASH);
    psa_set_key_algorithm(&attr, PSA_ALG_RSA_PSS(PSA_ALG_SHA_256));
    psa_key_id_t id = 0;
    mbedtls_pk_context pk;
    mbedtls_pk_init(&pk);
    mbedtls_mpi n, d, r;
    mbedtls_mpi_init(&n); mbedtls_mpi_init(&d); mbedtls_mpi_init(&r);
    if (!params || !private_der) { fault = "out of internal memory"; goto done; }
    ESP_LOGI(TAG, "generating a %d-bit RSA key", NVF_MCU_KEY_BITS);
    size_t length;
    if (psa_generate_key(&attr, &id) != PSA_SUCCESS ||
        psa_export_key(id, private_der, capacity, &length) != PSA_SUCCESS ||
        mbedtls_pk_copy_public_from_psa(id, &pk) != 0) { fault = "RSA key generation failed"; goto done; }
    int written = mbedtls_pk_write_pubkey_der(&pk, der, NVF_MCU_KEY_DER_MAX);
    if (written <= 0) { fault = "public key encoding failed"; goto done; }
    *der_len = (size_t)written;
    memmove(der, der + NVF_MCU_KEY_DER_MAX - written, *der_len);
    // PSA exports a PKCS#1 RSAPrivateKey. The chip consumes d, n and R^2 mod n
    // in little-endian words. Its unused high words stay zero.
    uint8_t *p = private_der, *end = private_der + length;
    int version, exponent;
    if (!sequence(&p, end) || mbedtls_asn1_get_int(&p, end, &version) || version != 0 ||
        mbedtls_asn1_get_mpi(&p, end, &n) || mbedtls_mpi_bitlen(&n) != NVF_MCU_KEY_BITS ||
        mbedtls_asn1_get_int(&p, end, &exponent) || exponent != 65537 ||
        mbedtls_asn1_get_mpi(&p, end, &d) || mbedtls_mpi_lset(&r, 1) ||
        mbedtls_mpi_shift_l(&r, 2 * NVF_MCU_KEY_BITS) || mbedtls_mpi_mod_mpi(&r, &r, &n) ||
        mbedtls_mpi_write_binary_le(&d, (uint8_t *)params->Y, NVF_MCU_KEY_BYTES) ||
        mbedtls_mpi_write_binary_le(&n, (uint8_t *)params->M, NVF_MCU_KEY_BYTES) ||
        mbedtls_mpi_write_binary_le(&r, (uint8_t *)params->Rb, NVF_MCU_KEY_BYTES)) {
        fault = "peripheral operand derivation failed"; goto done;
    }
    uint32_t inverse = params->M[0]; // Newton's iteration doubles the correct low bits: 3, 6, 12, 24, 48
    for (int i = 0; i < 5; i++) inverse *= 2 - params->M[0] * inverse;
    params->M_prime = 0u - inverse;
    params->length = ESP_DS_RSA_3072;
    if (psa_generate_random(hmac_key, 32) != PSA_SUCCESS || psa_generate_random(iv, sizeof iv) != PSA_SUCCESS) { fault = "random generator failed"; goto done; }
    if (esp_ds_encrypt_params(data, iv, params, hmac_key) != ESP_OK || data->rsa_length != ESP_DS_RSA_3072) { fault = "parameter encryption failed"; goto done; }
done:
    if (fault) mbedtls_platform_zeroize(hmac_key, 32);
    mbedtls_platform_zeroize(iv, sizeof iv);
    if (private_der) { mbedtls_platform_zeroize(private_der, capacity); heap_caps_free(private_der); }
    if (id) psa_destroy_key(id);
    if (params) { mbedtls_platform_zeroize(params, sizeof *params); heap_caps_free(params); }
    mbedtls_mpi_free(&n); mbedtls_mpi_free(&d); mbedtls_mpi_free(&r);
    mbedtls_pk_free(&pk);
    return fault;
}

// commit_key stores the ciphertext as staged and burns the HMAC key into a free key block.
// Caller holds the lock. *burned is the spent block, or -1 when nothing was burned.
static const char *commit_key(const esp_ds_data_t *data, const uint8_t *der, size_t der_len, const uint8_t hmac_key[32], int *burned)
{
    *burned = -1;
    esp_efuse_block_t block = esp_efuse_find_unused_key_block();
    if (block == EFUSE_BLK_KEY_MAX) return "no free eFuse key block";
    int index = (int)(block - EFUSE_BLK_KEY0);
    if (store_key(data, der, der_len, index, NVF_MCU_STORED_STAGED) != ESP_OK) { discard_key(); return "could not store the ciphertext; nothing was burned"; }
    esp_err_t err = esp_efuse_write_key(block, DS_PURPOSE, hmac_key, 32);
    if (err != ESP_OK && esp_efuse_key_block_unused(block)) {
        // Refused while the batch was being prepared: it was cancelled and the block is free.
        ESP_LOGE(TAG, "eFuse key block %d was not burned: %s", index, esp_err_to_name(err));
        discard_key();
        return "the eFuse burn was refused; nothing was burned";
    }
    // A failure while the batch was being committed can leave the block partly burned. It
    // is spent either way; the caller's protection check and self-test decide what it is.
    if (err != ESP_OK) ESP_LOGE(TAG, "eFuse key block %d burn reported %s after it began", index, esp_err_to_name(err));
    *burned = index;
    return NULL;
}

// seal_field write-protects the eFuse read-protection field. Callers have just seen the
// key pass its self-test and its state stored.
static esp_err_t seal_field(void)
{
    if (sealed()) return ESP_OK;
    esp_err_t err = esp_efuse_write_field_bit(ESP_EFUSE_WR_DIS_RD_DIS);
    return err == ESP_OK && !sealed() ? ESP_FAIL : err;
}

// One key generation in flight (nvf_mcu_keygen_run drives the steps below). The context
// belongs to the job until adopt() takes it; the HMAC key lives here only between
// generation and the burn, and is erased either way.
typedef struct {
    esp_ds_data_t *data;
    uint8_t *der;
    size_t der_len;
    uint8_t hmac_key[32];
    int burned;
    bool refused, ready;
    esp_err_t result;
} keygen_job_t;
static void keygen_lock(void *context) { (void)context; xSemaphoreTake(lock, portMAX_DELAY); }
static void keygen_unlock(void *context) { (void)context; xSemaphoreGive(lock); }
// Caller holds the lock. Every refusal comes before anything is burned. In particular a key
// block that could not be read-protected would leave the HMAC key readable by software: the
// bootloader write-protects the read-protection field when it enables Secure Boot unless it
// was built with SECURE_BOOT_V2_ALLOW_EFUSE_RD_DIS.
static const char *keygen_refusal(void *context)
{
    keygen_job_t *job = context;
    nvf_mcu_keygen_state_t state = {
        .locked = esp_secure_boot_enabled() && esp_get_flash_encryption_mode() == ESP_FLASH_ENC_MODE_RELEASE,
        .unlocked_allowed = CONFIG_NVF_UPDATE_TEST_KEYS && CONFIG_NVF_MCU_KEY_UNLOCKED_TEST,
        .key_ready = key_state == NVF_MCU_KEY_READY,
        .key_orphaned = key_state == NVF_MCU_KEY_ORPHANED,
        .fault_unresolved = key_state == NVF_MCU_KEY_FAULT && !fault_confirmed(),
        .rd_dis_sealed = sealed(),
        .free_block = esp_efuse_find_unused_key_block() != EFUSE_BLK_KEY_MAX,
    };
    const char *why = nvf_mcu_keygen_refusal(&state);
    if (why) { job->refused = true; job->result = ESP_ERR_NOT_ALLOWED; }
    return why;
}
// Runs without the lock: minutes of prime search that touch nothing shared.
static const char *keygen_generate(void *context)
{
    keygen_job_t *job = context;
    bool entropy = entropy_begin();
    generating_private_key = true;
    const char *why = generate_key(job->data, job->der, &job->der_len, job->hmac_key);
    generating_private_key = false;
    entropy_end(entropy);
    return why;
}
// Caller holds the lock. Once the block is burned it is spent either way and the context
// belongs to the identity whatever the verdict; before that a fault leaves the earlier
// state standing.
static const char *keygen_commit(void *context)
{
    keygen_job_t *job = context;
    const char *why = commit_key(job->data, job->der, job->der_len, job->hmac_key, &job->burned);
    mbedtls_platform_zeroize(job->hmac_key, sizeof job->hmac_key);
    if (why) return why;
    esp_ds_data_t *data = job->data;
    int burned = job->burned;
    job->data = NULL;
    if (!block_protected(EFUSE_BLK_KEY0 + burned)) why = "the key block was burned without full read and write protection";
    else if ((job->result = self_test(data, burned, job->der, job->der_len)) != ESP_OK) {
        if (!invalid_context(job->result)) {
            adopt(data, job->der, job->der_len, burned, NVF_MCU_KEY_FAULT);
            return "the protected key is staged. Restart to retry its self-test";
        }
        why = "the key block was burned but a signature through the peripheral did not verify";
    }
    if (why) {
        adopt(data, job->der, job->der_len, burned, NVF_MCU_KEY_FAULT); record_fault(burned);
        ESP_LOGE(TAG, "eFuse key block %d is spent and unusable: %s. Read protection stays unsealed, so another free block can be tried once the cause is understood", burned, why);
        return why;
    }
    adopt(data, job->der, job->der_len, burned, NVF_MCU_KEY_READY);
    job->ready = true;
    if ((job->result = store_state(NVF_MCU_STORED_READY)) != ESP_OK) return "the key is ready but its state could not be stored; restart, then run `commission seal`";
    return NULL;
}

esp_err_t nvf_mcu_identity_provision(const char **reason)
{
    *reason = NULL;
#if CONFIG_NVF_UPDATE_PROFILE_COMMON
    if(!esp_secure_boot_enabled() || esp_get_flash_encryption_mode()!=ESP_FLASH_ENC_MODE_RELEASE) {
        *reason="commission the locked bootloader before generating a hardware key"; return ESP_ERR_NOT_SUPPORTED;
    }
#endif
    if (!lock || !storage_ready) { *reason = "hardware trust storage is unavailable"; return ESP_ERR_INVALID_STATE; }
    keygen_job_t job = { .data = context_alloc(), .der = malloc(NVF_MCU_KEY_DER_MAX), .burned = -1, .result = ESP_FAIL };
    const char *why;
    if (!job.data || !job.der) { why = "out of internal memory"; job.result = ESP_ERR_NO_MEM; }
    else {
        const nvf_mcu_keygen_steps_t steps = { .context = &job, .lock = keygen_lock, .unlock = keygen_unlock,
            .refusal = keygen_refusal, .generate = keygen_generate, .commit = keygen_commit };
        why = nvf_mcu_keygen_run(&steps);
    }
    heap_caps_free(job.data); // NULL once the identity adopted it
    mbedtls_platform_zeroize(job.hmac_key, sizeof job.hmac_key);
    free(job.der);
    // A refusal, before or after generation, changed nothing on the chip and is not journaled.
    if (job.refused) { *reason = why; return ESP_ERR_NOT_ALLOWED; }
    esp_err_t result = job.result;
    journal_event(JOURNAL_COMMISSION, (int32_t)(1 | (job.ready ? 0 : 1) << 8 | (job.burned + 1) << 16));
    // Sealing is the last step and only follows a key that is burned, protected, tested and
    // stored. Until it succeeds the chip does not report the key's security bit.
    if (job.ready && !why) {
        result = seal_field();
        journal_event(JOURNAL_COMMISSION, (int32_t)(4 | (result != ESP_OK) << 8));
        if (result != ESP_OK) why = "the key is ready but eFuse read protection could not be sealed; run `commission seal`";
    }
    *reason = why;
    return why ? (result == ESP_OK ? ESP_FAIL : result) : ESP_OK;
}

// The explicit seal exists for a board that lost power between the self-test and the seal,
// or whose ready state could not be stored. It re-proves the key first: a committed key whose
// signature verifies now, or nothing is sealed.
esp_err_t nvf_mcu_identity_seal(const char **reason)
{
#if CONFIG_NVF_UPDATE_PROFILE_COMMON
    if(!esp_secure_boot_enabled() || esp_get_flash_encryption_mode()!=ESP_FLASH_ENC_MODE_RELEASE) {
        *reason="commission the locked bootloader before sealing a hardware key"; return ESP_ERR_NOT_SUPPORTED;
    }
#endif
    *reason = NULL;
    if (!lock || !storage_ready) { *reason = "hardware trust storage is unavailable"; return ESP_ERR_INVALID_STATE; }
    xSemaphoreTake(lock, portMAX_DELAY);
    esp_err_t err = ESP_ERR_INVALID_STATE;
    if (key_state != NVF_MCU_KEY_READY || !ds_data || key_block < 0 || !block_protected(EFUSE_BLK_KEY0 + key_block))
        *reason = "seal only after the microcontroller key is ready and its block protected";
    else if ((err = self_test(ds_data, key_block, spki, spki_len)) != ESP_OK)
        *reason = "the microcontroller key did not pass its self-test; nothing was sealed";
    else if ((err = store_state(NVF_MCU_STORED_READY)) != ESP_OK)
        *reason = "the key's ready state could not be stored; nothing was sealed";
    else if ((err = seal_field()) != ESP_OK)
        *reason = "the eFuse write was refused";
    xSemaphoreGive(lock);
    journal_event(JOURNAL_COMMISSION, (int32_t)(4 | (err != ESP_OK) << 8));
    return err;
}
#else
esp_err_t nvf_mcu_identity_provision(const char **reason) { *reason = "an open build changes no eFuse and makes no key"; return ESP_ERR_NOT_SUPPORTED; }
esp_err_t nvf_mcu_identity_seal(const char **reason) { *reason = "an open build changes no eFuse"; return ESP_ERR_NOT_SUPPORTED; }
#endif

esp_err_t nvf_mcu_identity_restore(const uint8_t *context, size_t context_len, const uint8_t *der, size_t der_len, const char **reason)
{
    *reason = NULL;
    if (!lock || !storage_ready) { *reason = "hardware trust storage is unavailable"; return ESP_ERR_INVALID_STATE; }
    if (!context || context_len != CONTEXT_SIZE || memcmp(context, CONTEXT_MAGIC, sizeof CONTEXT_MAGIC) ||
        !der || !der_len || der_len > NVF_MCU_KEY_DER_MAX) { *reason = "the context or the public key is malformed"; return ESP_ERR_INVALID_ARG; }
    xSemaphoreTake(lock, portMAX_DELAY);
    esp_err_t err = ESP_ERR_INVALID_STATE;
    esp_ds_data_t *data = NULL;
    if (key_state == NVF_MCU_KEY_READY) *reason = "the microcontroller key is already ready; nothing to restore";
    else if (!(data = context_alloc())) { *reason = "out of internal memory"; err = ESP_ERR_NO_MEM; }
    else {
        memcpy(data, context + sizeof CONTEXT_MAGIC, sizeof *data);
        int block = -1;
        *reason = "this chip has no protected Digital Signature key block to restore for";
        if (data->rsa_length != ESP_DS_RSA_3072) { *reason = "the context is not for a 3072-bit key"; err = ESP_ERR_INVALID_ARG; }
        // A chip may hold a recorded fault below its good key: try each protected block.
        else for (int i = 0; i < 6 && block < 0; i++) {
            if (!block_protected(EFUSE_BLK_KEY0 + i)) continue;
            err = self_test(data, i, der, der_len);
            if (err == ESP_OK) block = i;
            else *reason = "a signature made with this context does not verify under this public key on this chip";
        }
        if (block >= 0 && (err = store_key(data, der, der_len, block, NVF_MCU_STORED_READY)) != ESP_OK) *reason = "could not store the restored key";
        else if (block >= 0) {
            if (faulted >> block & 1) { faulted &= (uint8_t)~(1u << block); (void)nvs_set_u8(storage, "faulted", faulted); (void)nvs_commit(storage); }
            adopt(data, der, der_len, block, NVF_MCU_KEY_READY); data = NULL; *reason = NULL;
        }
        heap_caps_free(data);
    }
    xSemaphoreGive(lock);
    journal_event(JOURNAL_COMMISSION, (int32_t)(3 | (err != ESP_OK) << 8));
    return err;
}

esp_err_t nvf_mcu_identity_install(const uint8_t *candidate, size_t len, nvf_live_identity_t *live, const char **reason)
{
    *reason = NULL;
    nvf_commission_statement_t s;
    if (!lock || !storage_ready) { *reason = "hardware trust storage is unavailable"; return ESP_ERR_INVALID_STATE; }
    if (!nvf_commission_record_parse(candidate, len, &s)) { *reason = "not a valid commissioning record"; return ESP_ERR_INVALID_ARG; }
    if (!live) { *reason = "live hardware identity is unavailable"; return ESP_ERR_INVALID_ARG; }
    live->key_valid = nvf_mcu_identity_key_sha256(live->mcu_key_sha256);
    live->security = nvf_mcu_identity_security(); live->security_valid = true;
    live->secure_boot_keys_valid = nvf_mcu_identity_secure_boot_keys(live->secure_boot_keys);
    if ((*reason = nvf_commission_match(&s, live, sha256))) return ESP_ERR_INVALID_ARG;
    xSemaphoreTake(lock, portMAX_DELAY);
    esp_err_t err = nvs_set_blob(storage, "record", candidate, len);
    if (err == ESP_OK) err = nvs_commit(storage);
    if (err == ESP_OK) { memcpy(record, candidate, sizeof record); record_present = true; journaled_verdict = UINT32_MAX; }
    else *reason = "could not store the record";
    xSemaphoreGive(lock);
    journal_event(JOURNAL_COMMISSION, (int32_t)(2 | (err != ESP_OK) << 8 | (uint32_t)s.profile << 16));
    return err;
}

// --- evidence ----------------------------------------------------------------------------

// Journal codes: low byte the verdict, next byte the reason. The lifecycle lane is a small
// FIFO shared with boot history, so only a change of verdict is written.
static const char *const trusts[] = { "none", "open", "test", "trusted" };
static const char *const reasons[] = { "", "unconfigured", "malformed", "signature", "identity", "unlisted",
                                       "revoked", "superseded", "proof_missing", "proof", "product" };
enum { VERDICT_UNREPORTED = 0x10, VERDICT_WITHHELD = 0x20, REASON_OTHER = 0x0f,
       REASON_NO_EXPORT = 0x20, REASON_NO_KEY = 0x21, REASON_SIGN = 0x22, REASON_LIVE_IDENTITY = 0x23 };

static void note(uint32_t code)
{
    if (code == journaled_verdict) return;
    journaled_verdict = code;
    journal_event(JOURNAL_HW_TRUST, (int32_t)code);
}

size_t nvf_mcu_identity_evidence(const uint8_t *exported, uint8_t *out, size_t cap,
                                 nvf_live_identity_t *live)
{
    if (!lock || !live) return 0;
    live->key_valid = nvf_mcu_identity_key_sha256(live->mcu_key_sha256);
    live->security = nvf_mcu_identity_security(); live->security_valid = true;
    live->secure_boot_keys_valid = nvf_mcu_identity_secure_boot_keys(live->secure_boot_keys);
    size_t n = 0;
    uint32_t withheld = 0;
    const char *mismatch = NULL;
    nvf_commission_statement_t s;
    xSemaphoreTake(lock, portMAX_DELAY);
    if (record_present && nvf_commission_record_parse(record, sizeof record, &s)) {
        uint8_t digest[32], key_digest[32], *signature = NULL;
        if ((mismatch = nvf_commission_match(&s, live, sha256))) withheld = REASON_LIVE_IDENTITY;
        else if (s.mcu_key_alg == NVF_MCU_KEY_NONE) n = nvf_evidence_encode(out, cap, record, NULL, 0, NULL, 0);
        else if (key_state != NVF_MCU_KEY_READY || !sha256(spki, spki_len, key_digest) || memcmp(key_digest, s.mcu_key_sha256, 32)) withheld = REASON_NO_KEY;
        else if (!exported) withheld = REASON_NO_EXPORT;
        else if (!(signature = malloc(NVF_MCU_KEY_BYTES)) || !nvf_mcu_proof_digest(exported, record, sha256, digest) ||
                 ds_sign(ds_data, key_block, digest, signature) != ESP_OK) withheld = REASON_SIGN;
        else n = nvf_evidence_encode(out, cap, record, spki, spki_len, signature, NVF_MCU_KEY_BYTES);
        free(signature);
        // A record that cannot be proved still says what it says for an open or test board.
        // A trusted record without its proof would only be rejected: present nothing instead.
        if (withheld && !mismatch && s.profile != NVF_PROFILE_TRUSTED) n = nvf_evidence_encode(out, cap, record, NULL, 0, NULL, 0);
        if (mismatch) {
            ESP_LOGE(TAG, "commissioning record does not match live hardware: %s; presenting no evidence", mismatch);
            note(VERDICT_WITHHELD | withheld << 8);
        } else if (withheld) {
            ESP_LOGW(TAG, "session proof unavailable (%s); %s", withheld == REASON_NO_EXPORT ? "TLS keying material was not exported" :
                     withheld == REASON_NO_KEY ? "the commissioned key is not ready on this chip" : "the peripheral did not sign",
                     n ? "presenting the record alone" : "presenting no evidence");
            if (!n) note(VERDICT_WITHHELD | withheld << 8);
        }
    }
    xSemaphoreGive(lock);
    return n;
}

void nvf_mcu_identity_verdict(const char *trust, const char *error)
{
    if (!lock) return;
    uint32_t verdict = VERDICT_UNREPORTED, reason = 0;
    for (unsigned i = 0; trust && i < sizeof trusts / sizeof trusts[0]; i++) if (!strcmp(trust, trusts[i])) verdict = i;
    if (error && error[0]) {
        reason = REASON_OTHER;
        for (unsigned i = 1; i < sizeof reasons / sizeof reasons[0]; i++) if (!strcmp(error, reasons[i])) reason = i;
    }
    xSemaphoreTake(lock, portMAX_DELAY);
    bool changed = strncmp(verdict_trust, trust ? trust : "", sizeof verdict_trust - 1) || strncmp(verdict_error, error ? error : "", sizeof verdict_error - 1);
    snprintf(verdict_trust, sizeof verdict_trust, "%s", trust ? trust : "");
    snprintf(verdict_error, sizeof verdict_error, "%s", error ? error : "");
    if (changed) {
        if (!trust) ESP_LOGW(TAG, "collector did not report a hardware trust verdict; it may predate the evidence exchange");
        else if (reason) ESP_LOGW(TAG, "collector hardware trust: %s (evidence rejected: %s)", verdict_trust, verdict_error);
        else ESP_LOGI(TAG, "collector hardware trust: %s", verdict_trust);
    }
    note(verdict | reason << 8);
    xSemaphoreGive(lock);
}
