// Compile the actual initializer with both profiles. No plaintext NVS API
// exists here, and the common application has no key generation stub.
#include <assert.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>

#define CONFIG_PARTITION_TABLE_OFFSET 0x10000
#define ESP_LOGI(...) ((void)0)
enum { ESP_OK, ESP_ERR_INVALID_STATE, ESP_ERR_NVS_KEYS_NOT_INITIALIZED, IO_ERROR, BAD_CRC };
enum { ESP_PARTITION_TYPE_DATA, ESP_PARTITION_SUBTYPE_DATA_NVS_KEYS,
       ESP_PARTITION_SUBTYPE_DATA_NVS, ESP_PARTITION_SUBTYPE_APP_FACTORY, ESP_FLASH_ENC_MODE_RELEASE };
typedef int esp_err_t;
typedef struct { unsigned subtype, address, size; bool encrypted; } esp_partition_t;
typedef struct { uint8_t bytes[64]; } nvs_sec_cfg_t;
static esp_partition_t keys = {ESP_PARTITION_SUBTYPE_DATA_NVS_KEYS, 0x1a000, 4096, true};
static esp_partition_t config = {ESP_PARTITION_SUBTYPE_DATA_NVS, 0x11000, 0x6000, false};
static esp_partition_t meta = {ESP_PARTITION_SUBTYPE_DATA_NVS, 0xc20000, 0x20000, false};
static bool secure = true, release = true;
static unsigned generated, opened;
static int key_result;
static bool esp_secure_boot_enabled(void) { return secure; }
static int esp_get_flash_encryption_mode(void) { return release ? ESP_FLASH_ENC_MODE_RELEASE : 0; }
static const esp_partition_t *esp_partition_find_first(int type, unsigned subtype, const char *name)
{
    assert(type == ESP_PARTITION_TYPE_DATA);
    esp_partition_t *p = !strcmp(name,"nvs_keys") ? &keys : !strcmp(name,"nvs") ? &config : &meta;
    assert(subtype == p->subtype);
    return p;
}
static int nvs_flash_read_security_cfg(const esp_partition_t *p, nvs_sec_cfg_t *cfg)
{
    assert(p == &keys);
    memset(cfg, 42, sizeof *cfg);
    return key_result;
}
static int nvs_flash_secure_init_partition(const char *name, const nvs_sec_cfg_t *cfg)
{
    assert(!strcmp(name, "nvs") || !strcmp(name, "update_meta"));
    assert(cfg->bytes[0] == 42);
    opened++;
    return ESP_OK;
}
static void mbedtls_platform_zeroize(void *data, size_t n) { memset(data, 0, n); }

#if CONFIG_NVS_ENCRYPTION
static esp_partition_t app = {ESP_PARTITION_SUBTYPE_APP_FACTORY, 0x20000, 0x400000, true};
static const esp_partition_t *dirty, *unreadable;
static bool sealed, mismatched, raw_error, raw_erased;
static unsigned security = 15;
static unsigned unused = 2;
static bool has_ds, revoked, missing_digest;
#define ESP_EFUSE_WR_DIS_RD_DIS 1
#define ESP_EFUSE_KEY_PURPOSE_HMAC_DOWN_DIGITAL_SIGNATURE 7
#define ESP_EFUSE_KEY_PURPOSE_SECURE_BOOT_DIGEST0 9
static unsigned esp_efuse_count_unused_key_blocks(void) { return unused; }
static bool esp_efuse_find_purpose(unsigned purpose, void *block)
{
    assert(!block);
    return purpose == 7 ? has_ds : !(purpose == 11 && missing_digest);
}
static bool esp_efuse_get_digest_revoke(unsigned slot) { return revoked && slot == 1; }
static const esp_partition_t *esp_ota_get_running_partition(void) { return &app; }
static bool esp_efuse_read_field_bit(int bit) { assert(bit == 1); return sealed; }
static unsigned nvf_mcu_identity_security(void) { return security; }
static int esp_partition_read(const esp_partition_t *p, size_t off, void *buf, size_t n)
{
    if (unreadable == p) return IO_ERROR;
    memset(buf, 0xff, n);
    if (p == dirty && off + n == p->size) ((uint8_t *)buf)[n-1] = 0;
    return ESP_OK;
}
static int esp_partition_read_raw(const esp_partition_t *p, size_t off, void *buf, size_t n)
{
    if (p != &keys) return esp_partition_read(p, off, buf, n);
    if (raw_error) return IO_ERROR;
    memset(buf, raw_erased ? 0xff : 7, n); // Ciphertext after first boot, or erased flash.
    return ESP_OK;
}
static int nvs_flash_generate_keys(const esp_partition_t *p, nvs_sec_cfg_t *cfg)
{
    assert(p == &keys);
    generated++;
    key_result = ESP_OK;
    memset(cfg, mismatched ? 0 : 42, sizeof *cfg);
    return ESP_OK;
}
#endif

#include "../src/update_storage.h"

int main(void)
{
    secure = false;
    assert(init_encrypted_store("nvs") != ESP_OK);
    secure = true; release = false;
    assert(init_encrypted_store("nvs") != ESP_OK);
    release = true; keys.encrypted = false;
    assert(init_encrypted_store("nvs") != ESP_OK);
    keys.encrypted = true; meta.size--;
    assert(init_encrypted_store("nvs") != ESP_OK);
    meta.size++;
    key_result = BAD_CRC;
    assert(init_encrypted_store("nvs") == BAD_CRC);
    key_result = IO_ERROR;
    assert(init_encrypted_store("nvs") == IO_ERROR);
    key_result = ESP_ERR_NVS_KEYS_NOT_INITIALIZED;
    assert(init_encrypted_store("update_meta") != ESP_OK);
#if CONFIG_NVS_ENCRYPTION
    app.address = 0x420000;
    assert(init_encrypted_store("nvs") != ESP_OK);
    app.address = 0x20000; sealed = true;
    assert(init_encrypted_store("nvs") != ESP_OK);
    sealed = false; security = 3;
    assert(init_encrypted_store("nvs") != ESP_OK);
    security = 15;
    unused = 1;
    assert(init_encrypted_store("nvs") != ESP_OK);
    unused = 2; has_ds = true;
    assert(init_encrypted_store("nvs") != ESP_OK);
    has_ds = false; revoked = true;
    assert(init_encrypted_store("nvs") != ESP_OK);
    revoked = false; missing_digest = true;
    assert(init_encrypted_store("nvs") != ESP_OK);
    missing_digest = false;
    const esp_partition_t *parts[] = {&config, &meta, &keys};
    for (unsigned i = 0; i < 3; i++) {
        dirty = parts[i];
        assert(init_encrypted_store("nvs") != ESP_OK);
        dirty = NULL; unreadable = parts[i];
        assert(init_encrypted_store("nvs") != ESP_OK);
        unreadable = NULL;
    }
    raw_error = true;
    assert(init_encrypted_store("nvs") == IO_ERROR);
    raw_error = false;
    assert(generated == 0 && opened == 0);
    raw_erased = true;
    mismatched = true;
    assert(init_encrypted_store("nvs") != ESP_OK && generated == 1 && opened == 0);
    raw_erased = false;
    mismatched = false; key_result = ESP_ERR_NVS_KEYS_NOT_INITIALIZED;
    assert(init_encrypted_store("nvs") == ESP_OK && generated == 2 && opened == 1);
    sealed = true;
#else
    assert(init_encrypted_store("nvs") != ESP_OK && generated == 0 && opened == 0);
    key_result = ESP_OK;
#endif
    unsigned before = generated;
    assert(init_encrypted_store("nvs") == ESP_OK && init_encrypted_store("update_meta") == ESP_OK);
    assert(generated == before);
    puts("encrypted NVS startup and refusal paths PASS");
}
