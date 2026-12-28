#pragma once

// Layout 3 has two software-encrypted NVS partitions sharing one hardware-
// encrypted key sector. Their page headers are not flash-encrypted.
static const esp_partition_t *store_partition(const char *name, unsigned subtype,
                                               size_t address, size_t size)
{
    const esp_partition_t *p = esp_partition_find_first(ESP_PARTITION_TYPE_DATA, subtype, name);
    return p && p->address == address && p->size == size ? p : NULL;
}

#if CONFIG_NVS_ENCRYPTION && CONFIG_SECURE_BOOT && CONFIG_NVF_UPDATE_PROFILE_TRUSTED
static esp_err_t erased_store(const esp_partition_t *p, bool raw, bool *blank)
{
    uint8_t data[256];
    *blank = false;
    for (size_t off = 0; off < p->size; off += sizeof data) {
        esp_err_t err = raw ? esp_partition_read_raw(p, off, data, sizeof data)
                            : esp_partition_read(p, off, data, sizeof data);
        if (err != ESP_OK) return err;
        for (size_t i = 0; i < sizeof data; ++i)
            if (data[i] != 0xff) return ESP_OK;
    }
    *blank = true;
    return ESP_OK;
}

static esp_err_t first_factory_keys(const esp_partition_t *keys, const esp_partition_t *nvs,
                                    const esp_partition_t *meta, nvs_sec_cfg_t *cfg)
{
    const esp_partition_t *running = esp_ota_get_running_partition();
    if (!running || running->subtype != ESP_PARTITION_SUBTYPE_APP_FACTORY ||
        running->address != 0x20000 || !running->encrypted ||
        esp_efuse_read_field_bit(ESP_EFUSE_WR_DIS_RD_DIS) ||
        esp_efuse_count_unused_key_blocks() != 2 ||
        esp_efuse_find_purpose(ESP_EFUSE_KEY_PURPOSE_HMAC_DOWN_DIGITAL_SIGNATURE, NULL) ||
        nvf_mcu_identity_security() != 15)
        return ESP_ERR_INVALID_STATE;
    for (unsigned slot = 0; slot < 3; ++slot) {
        if (esp_efuse_get_digest_revoke(slot) ||
            !esp_efuse_find_purpose(ESP_EFUSE_KEY_PURPOSE_SECURE_BOOT_DIGEST0 + slot, NULL))
            return ESP_ERR_INVALID_STATE;
    }

    bool blank;
    esp_err_t err = erased_store(nvs, true, &blank);
    if (err == ESP_OK && blank) err = erased_store(meta, true, &blank);
    if (err != ESP_OK) return err;
    if (!blank) return ESP_ERR_INVALID_STATE;

    // The first bootloader encrypts the entire nvs_keys sector, even when
    // erased. IDF recognizes both erased ciphertext and erased plaintext.
    err = erased_store(keys, true, &blank);
    if (err == ESP_OK && !blank) err = erased_store(keys, false, &blank);
    if (err != ESP_OK) return err;
    if (!blank) return ESP_ERR_INVALID_STATE;
    nvs_sec_cfg_t generated = {0};
    err = nvs_flash_generate_keys(keys, &generated);
    if (err == ESP_OK) err = nvs_flash_read_security_cfg(keys, cfg);
    if (err == ESP_OK && memcmp(cfg, &generated, sizeof generated)) err = ESP_ERR_INVALID_STATE;
    mbedtls_platform_zeroize(&generated, sizeof generated);
    if (err == ESP_OK) ESP_LOGI(TAG, "factory NVS keys generated and verified");
    return err;
}
#endif

static esp_err_t init_encrypted_store(const char *label)
{
    const esp_partition_t *keys = store_partition("nvs_keys", ESP_PARTITION_SUBTYPE_DATA_NVS_KEYS,
                                                   0x1a000, 0x1000);
    const esp_partition_t *nvs = store_partition("nvs", ESP_PARTITION_SUBTYPE_DATA_NVS,
                                                  0x11000, 0x6000);
    const esp_partition_t *meta = store_partition("update_meta", ESP_PARTITION_SUBTYPE_DATA_NVS,
                                                   0xc20000, 0x20000);
    if (CONFIG_PARTITION_TABLE_OFFSET != 0x10000 || !keys || !keys->encrypted ||
        !nvs || nvs->encrypted || !meta || meta->encrypted || !esp_secure_boot_enabled() ||
        esp_get_flash_encryption_mode() != ESP_FLASH_ENC_MODE_RELEASE)
        return ESP_ERR_INVALID_STATE;

    nvs_sec_cfg_t cfg = {0};
    esp_err_t err = nvs_flash_read_security_cfg(keys, &cfg);
#if CONFIG_NVS_ENCRYPTION && CONFIG_SECURE_BOOT && CONFIG_NVF_UPDATE_PROFILE_TRUSTED
    if (err == ESP_ERR_NVS_KEYS_NOT_INITIALIZED && !strcmp(label, "nvs"))
        err = first_factory_keys(keys, nvs, meta, &cfg);
#endif
    if (err == ESP_OK) err = nvs_flash_secure_init_partition(label, &cfg);
    mbedtls_platform_zeroize(&cfg, sizeof cfg);
    if (err == ESP_OK) ESP_LOGI(TAG, "encrypted NVS initialized: %s", label);
    return err;
}
