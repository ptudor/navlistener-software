#pragma once
// Included by update_runtime.c under the existing exclusive update claim.
// The field-signed observer pins exactly one ordinary P3 SUF. The artifact
// origin can withhold the image but cannot select another model or version.

enum { P3_LENGTH = 2951209, P3_PAGE = 4096 };
static const char p3_digest[] = "73a944dc1c543af4756ce85b22d1f3976902a887d29e35533776d1e8191799e0";
static const char p3_owner[] = "NavListen-P3-SUF-v1";

static const esp_partition_t *p3_slot(void) {
    const esp_partition_t *p = esp_partition_find_first(ESP_PARTITION_TYPE_DATA,
        ESP_PARTITION_SUBTYPE_DATA_LITTLEFS, "spool");
    if (!p || p->address != 0xc40000 || p->size != 0x340000 || p->encrypted ||
        P3_PAGE + P3_LENGTH > p->size) return NULL;
    return p;
}

// Leave any other use of the reserved partition untouched. The first sector
// identifies its owner even after a failed transfer. The digest is the commit
// condition, so a power loss cannot turn a partial download into a valid SUF.
static bool p3_reserve(const esp_partition_t *p, uint8_t *buf) {
    for (size_t i = 0; i < p->size; i += P3_PAGE) {
        if (esp_partition_read(p, i, buf, P3_PAGE) != ESP_OK) return false;
        if (!i && !memcmp(buf, p3_owner, sizeof p3_owner)) return true;
        for (size_t j = 0; j < P3_PAGE; ++j) if (buf[j] != 0xff) return false;
    }
    return esp_partition_write(p, 0, p3_owner, sizeof p3_owner) == ESP_OK;
}

static unsigned p3_fetch(const esp_partition_t *p) {
    char url[384];
    int n = snprintf(url, sizeof url, REPO_URL "targets/receivers/%s.bin",
                     checked_host, nvf_update_catalog_path(hooks.device.profile), p3_digest);
    if (n <= 0 || (size_t)n >= sizeof url) return UP_META_INVALID;
    nvf_ota_https_t conn = {0};
    if (nvf_ota_https_open(&conn, url, P3_PAGE) != ESP_OK) return UP_NETWORK;
    unsigned result = UP_ARTIFACT;
    uint8_t *buf = NULL;
    const int status = esp_http_client_get_status_code(conn.client);
    if (status == 404) result = UP_NOT_FOUND;
    if (status != 200 || conn.encoded || conn.length != P3_LENGTH ||
        esp_http_client_is_chunked_response(conn.client)) goto done;
    buf = nvf_update_alloc(P3_PAGE);
    result = UP_STORAGE;
    if (!buf || !p3_reserve(p, buf)) goto done;
    const int64_t until = esp_timer_get_time() + 300000000;
    size_t off = 0;
    while (off < P3_LENGTH) {
        if (is_cancelled()) { result = UP_SUPERSEDED; goto done; }
        size_t want = P3_LENGTH - off < P3_PAGE ? P3_LENGTH - off : P3_PAGE;
        for (size_t have = 0; have < want;) {
            if (esp_timer_get_time() >= until) { result = UP_NETWORK; goto done; }
            int got = esp_http_client_read(conn.client, (char *)buf + have, (int)(want - have));
            if (got <= 0 || (size_t)got > want - have) { result = UP_NETWORK; goto done; }
            have += got;
        }
        size_t dst = P3_PAGE + off;
        if (esp_partition_erase_range(p, dst, P3_PAGE) != ESP_OK ||
            esp_partition_write(p, dst, buf, want) != ESP_OK) goto done;
        off += want;
    }
    result = esp_http_client_is_complete_data_received(conn.client) ? UP_OK : UP_NETWORK;
done:
    free(buf);
    nvf_ota_https_close(&conn);
    return result;
}

static bool p3_valid(const uint8_t *image) {
    static const char digits[] = "0123456789abcdef";
    uint8_t sum[32];
    if (!sha256(image, P3_LENGTH, sum)) return false;
    for (unsigned i = 0; i < sizeof sum; ++i)
        if (p3_digest[2*i] != digits[sum[i] >> 4] ||
            p3_digest[2*i+1] != digits[sum[i] & 15]) return false;
    return true;
}

static unsigned p3_maintain(const nvf_update_command_t *cmd) {
    const esp_partition_t *p = p3_slot();
    if (!p || !hooks.mosaic || !hooks.mosaic(NULL, 0)) return UP_HARDWARE;
    if (cmd->action == UP_P3_STAGE_110) {
        unsigned err = p3_fetch(p);
        if (err) return err;
    }
    const void *mapped;
    esp_partition_mmap_handle_t handle;
    if (esp_partition_mmap(p, 0, P3_PAGE + P3_LENGTH, ESP_PARTITION_MMAP_DATA, &mapped, &handle)
        != ESP_OK) return UP_STORAGE;
    const uint8_t *image = (const uint8_t *)mapped + P3_PAGE;
    unsigned err = UP_OK;
    if (memcmp(mapped, p3_owner, sizeof p3_owner) || !p3_valid(image)) err = UP_ARTIFACT;
    else if (is_cancelled()) err = UP_SUPERSEDED;
    else if (!command_time() || command_time() >= cmd->expires || clock_now() >= verified_until)
        err = UP_COMMAND_EXPIRED;
    else if (cmd->action == UP_P3_INSTALL_110) {
        // Consume durable intent before the first UART side effect. Do not
        // accept a late cancel once the firmware transfer has been authorized.
        if (!hooks.durable_link || !hooks.durable_link()) err = UP_DURABILITY;
        else if (!bind_release(cmd->release, true)) err = UP_SUPERSEDED;
        else {
            record.command_pending = false;
            if (!persist()) err = UP_STORAGE;
            else if (!hooks.mosaic(image, P3_LENGTH)) err = UP_RECEIVER_UNVERIFIED;
        }
    }
    esp_partition_munmap(handle);
    return err;
}

static bool mosaic_job(const nvf_update_command_t *cmd) {
    if ((cmd->action != UP_P3_STAGE_110 && cmd->action != UP_P3_INSTALL_110) ||
        record.status.layout != 3 || record.status.staged.sequence ||
        hooks.device.profile != UP_CATALOG_FIELD || cmd->release != record.status.running ||
        !hooks.device.hardware_known || !hooks.mosaic) {
        failure(UP_INELIGIBLE, false);
        return false;
    }
    if (!check()) return false;
    if (record.status.available.sequence != cmd->release ||
        record.status.available.generation != cmd->generation) {
        failure(UP_SUPERSEDED, false);
        return false;
    }
    record.status.state = UP_CHECKING;
    publish();
    unsigned err = p3_maintain(cmd);
    if (err) { failure(err, false); return false; }
    record.status.error = UP_OK;
    record.status.state = UP_IDLE;
    ESP_LOGI(TAG, "mosaic-G5 P3 1.1.0 %s verified", cmd->action == UP_P3_STAGE_110 ? "flash copy" : "receiver version");
    return true;
}
