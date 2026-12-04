#include "hardware_manifest.h"

#include <stdio.h>
#include <string.h>

#include "esp_check.h"
#include "esp_log.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"
#include "nvs.h"
#include "sdkconfig.h"

#define OBSERVER_I2C_SDA_GPIO 6
#define OBSERVER_I2C_SCL_GPIO 7

#define MANIFEST_NVS_NAMESPACE "hwmanifest"
#define MANIFEST_NVS_UID_KEY "eeprom_uid"
#define MANIFEST_NVS_BOARD_KEY "board_uid"

static const char *TAG = "hw_manifest";
static i2c_master_bus_handle_t s_i2c_bus;
// hardware_manifest_i2c_device's handles by address, and the lock that guards adding one.
static i2c_master_dev_handle_t s_devices[128];
static SemaphoreHandle_t s_devices_lock;
static bool s_uid_known;
static uint8_t s_uid[NVF_BOARD_UID_SIZE];

static hardware_manifest_i2c_t probe_result(esp_err_t err)
{
    return err == ESP_OK ? HARDWARE_MANIFEST_I2C_OK :
           err == ESP_ERR_NOT_FOUND ? HARDWARE_MANIFEST_I2C_NOT_FOUND : HARDWARE_MANIFEST_I2C_FAULT;
}

typedef struct {
    uint8_t address;
    uint16_t reg;
    const char *operation;
    esp_err_t status;
} identity_transfer_t;

static int identity_read(void *ctx, uint8_t address, uint16_t reg, uint8_t address_bytes, uint8_t *out, size_t n)
{
    identity_transfer_t *last = ctx;
    *last = (identity_transfer_t){.address = address, .reg = reg, .operation = "probe",
                                  .status = i2c_master_probe(s_i2c_bus, address, 100)};
    hardware_manifest_i2c_t probe = probe_result(last->status);
    hardware_manifest_i2c_t transfer = HARDWARE_MANIFEST_I2C_FAULT, reprobe = HARDWARE_MANIFEST_I2C_FAULT;
    if (probe == HARDWARE_MANIFEST_I2C_OK) {
        const i2c_master_dev_handle_t dev = hardware_manifest_i2c_device(address);
        if (!dev) {
            last->operation = "get device";
            last->status = ESP_FAIL;
            return NVF_ID_IO_ERROR;
        }
        uint8_t pointer[2] = {(uint8_t)(reg >> 8), (uint8_t)reg};
        esp_err_t err = i2c_master_transmit_receive(dev, pointer + (address_bytes == 1), address_bytes, out, n, 100);
        last->operation = "read";
        last->status = err;
        // The IDF 6 master reports a refused data byte as INVALID_RESPONSE.
        // Reprobe the shared ID address before accepting a missing strap.
        transfer = err == ESP_OK ? HARDWARE_MANIFEST_I2C_OK :
                   err == ESP_ERR_INVALID_RESPONSE ? HARDWARE_MANIFEST_I2C_TRANSFER_FAILED : HARDWARE_MANIFEST_I2C_FAULT;
        if (transfer == HARDWARE_MANIFEST_I2C_TRANSFER_FAILED) {
            esp_err_t retry = i2c_master_probe(s_i2c_bus, address, 100);
            reprobe = probe_result(retry);
            if (retry != ESP_OK) {
                last->operation = "reprobe";
                last->status = retry;
            }
        }
    }
    switch (hardware_manifest_classify_read(probe, transfer, reprobe)) {
    case HARDWARE_MANIFEST_READ_OK: return NVF_ID_READ_OK;
    case HARDWARE_MANIFEST_READ_ABSENT: return NVF_ID_ABSENT;
    case HARDWARE_MANIFEST_READ_REFUSED: return NVF_ID_NACK;
    case HARDWARE_MANIFEST_READ_IO_ERROR: break;
    }
    return NVF_ID_IO_ERROR;
}

static void identity_retry(void *ctx)
{
    const identity_transfer_t *last = ctx;
    ESP_LOGW(TAG, "retrying EEPROM identity %s addr=0x%02x reg=0x%04x after %s",
             last->operation, last->address, last->reg, esp_err_to_name(last->status));
    vTaskDelay(pdMS_TO_TICKS(20));
}

esp_err_t hardware_manifest_read_identity(nvf_board_identity_t *out)
{
    if (!out || !s_i2c_bus) return ESP_ERR_INVALID_STATE;
    identity_transfer_t last = {0};
    nvf_identity_reader_t reader = {.read = identity_read, .ctx = &last, .before_retry = identity_retry};
    const char *error = nvf_board_discover(nvf_identity_read_with_retry, &reader, s_uid_known ? s_uid : NULL, 0, out);
    if (error) {
        ESP_LOGE(TAG, "%s (last I2C %s addr=0x%02x reg=0x%04x: %s)", error,
                 last.operation, last.address, last.reg, esp_err_to_name(last.status));
        memset(out, 0, sizeof(*out));
        return ESP_ERR_INVALID_RESPONSE;
    }
    return ESP_OK;
}

// The adopted identity is one 35-byte typed UID kept under two keys: the
// manifest layer's "eeprom_uid" (is this the EEPROM we know?) and discovery's
// "board_uid" (refuse a changed board). They are the same value and are read,
// reconciled and written together, so a boot never sees one without the other.

// adopted_uid_read reads one key; absent is not an error.
static esp_err_t adopted_uid_read(nvs_handle_t nvs, const char *key, bool *present,
                                  uint8_t uid[NVF_BOARD_UID_SIZE])
{
    size_t len = NVF_BOARD_UID_SIZE;
    esp_err_t err = nvs_get_blob(nvs, key, uid, &len);
    *present = false;
    if (err == ESP_ERR_NVS_NOT_FOUND) return ESP_OK;
    ESP_RETURN_ON_ERROR(err, TAG, "read adopted UID %s", key);
    if (len != NVF_BOARD_UID_SIZE || !nvf_uid_valid(uid)) {
        ESP_LOGE(TAG, "adopted UID %s is invalid (%u bytes)", key, (unsigned)len);
        return ESP_ERR_INVALID_RESPONSE;
    }
    *present = true;
    return ESP_OK;
}

// adopted_uid_load loads the identity this board adopted. Both keys present and
// equal is the normal state. One key alone is a write that was interrupted
// after the other had committed: the value is adopted and *complete is false
// so the boot rewrites both. Two different values is a state no sequence of
// this firmware's writes produces, so it is refused rather than guessed at.
static esp_err_t adopted_uid_load(bool *present, uint8_t uid[NVF_BOARD_UID_SIZE], bool *complete)
{
    nvs_handle_t nvs;
    *present = false;
    *complete = true;
    s_uid_known = false;
    esp_err_t err = nvs_open(MANIFEST_NVS_NAMESPACE, NVS_READONLY, &nvs);
    if (err == ESP_ERR_NVS_NOT_FOUND) return ESP_OK;
    ESP_RETURN_ON_ERROR(err, TAG, "open identity NVS");
    bool have_eeprom = false, have_board = false;
    uint8_t eeprom[NVF_BOARD_UID_SIZE], board[NVF_BOARD_UID_SIZE];
    err = adopted_uid_read(nvs, MANIFEST_NVS_UID_KEY, &have_eeprom, eeprom);
    if (err == ESP_OK) err = adopted_uid_read(nvs, MANIFEST_NVS_BOARD_KEY, &have_board, board);
    nvs_close(nvs);
    if (err != ESP_OK) return err;
    if (!have_eeprom && !have_board) return ESP_OK;
    if (have_eeprom && have_board && memcmp(eeprom, board, NVF_BOARD_UID_SIZE)) {
        ESP_LOGE(TAG, "adopted board UID and remembered manifest UID disagree; refusing to adopt either");
        return ESP_ERR_INVALID_STATE;
    }
    memcpy(uid, have_board ? board : eeprom, NVF_BOARD_UID_SIZE);
    if (!(have_eeprom && have_board)) {
        *complete = false;
        ESP_LOGW(TAG, "adopted UID held under %s only; the other key will be rewritten",
                 have_board ? MANIFEST_NVS_BOARD_KEY : MANIFEST_NVS_UID_KEY);
    }
    memcpy(s_uid, uid, sizeof s_uid);
    s_uid_known = true;
    *present = true;
    return ESP_OK;
}

// adopted_uid_store writes both keys under one commit, so a power loss leaves
// either the previous state or both new values, never one of them.
static esp_err_t adopted_uid_store(const uint8_t uid[NVF_BOARD_UID_SIZE])
{
    nvs_handle_t nvs;
    ESP_RETURN_ON_ERROR(nvs_open(MANIFEST_NVS_NAMESPACE, NVS_READWRITE, &nvs),
                        TAG, "open identity NVS for write");
    esp_err_t err = nvs_set_blob(nvs, MANIFEST_NVS_UID_KEY, uid, NVF_BOARD_UID_SIZE);
    if (err == ESP_OK) err = nvs_set_blob(nvs, MANIFEST_NVS_BOARD_KEY, uid, NVF_BOARD_UID_SIZE);
    if (err == ESP_OK) err = nvs_commit(nvs);
    nvs_close(nvs);
    if (err == ESP_OK) { memcpy(s_uid, uid, sizeof s_uid); s_uid_known = true; }
    return err;
}

// The board and batch that the hacker-friendly factory-init build writes onto a blank,
// never-seen EEPROM. The list itself is the library's Intsat template, the same one the
// factory CA writes, so both produce identical bytes.
#if CONFIG_NVF_MANIFEST_BOARD_ZED_X20_B
#define MANIFEST_BOARD_ID INTSAT_X20
#define MANIFEST_BOARD_REVISION 2
#define MANIFEST_BOARD_NAME "ZED-X20P revision B"
#elif CONFIG_NVF_MANIFEST_BOARD_ZED_X20_A
#define MANIFEST_BOARD_ID INTSAT_X20
#define MANIFEST_BOARD_REVISION 1
#define MANIFEST_BOARD_NAME "ZED-X20P revision A"
#elif CONFIG_NVF_MANIFEST_BOARD_MAX_A
#define MANIFEST_BOARD_ID INTSAT_MAX
#define MANIFEST_BOARD_REVISION 1
#define MANIFEST_BOARD_NAME "MAX-M10S mobile revision A"
#elif CONFIG_NVF_MANIFEST_BOARD_MOSAIC_P3_A
#define MANIFEST_BOARD_ID INTSAT_MOSAIC_P3
#define MANIFEST_BOARD_REVISION 1
#define MANIFEST_BOARD_NAME "mosaic-G5 P3 revision A"
#else
#define MANIFEST_BOARD_ID INTSAT_NEO
#define MANIFEST_BOARD_REVISION 1
#define MANIFEST_BOARD_NAME "NEO first-spin revision A"
#endif
// The part at 0x40 on the batch being initialized. Field firmware reads it back from the
// manifest to choose the temperature formula; the two parts' ID registers are identical.
#if CONFIG_NVF_MANIFEST_HDC2022
#define MANIFEST_HDC SENSOR_HDC2022
#else
#define MANIFEST_HDC SENSOR_HDC2080
#endif
// The barometer at 0x76 on a NEO batch. A BMP388 and a BMP384 answer alike, so the manifest
// is the only record of which is fitted. Every other board's list names its own barometer
// and takes none from the batch.
#if CONFIG_NVF_MANIFEST_BARO_BMP384
#define MANIFEST_BARO PRESSURE_BMP384
#elif CONFIG_NVF_MANIFEST_BARO_BMP388
#define MANIFEST_BARO PRESSURE_BMP388
#else
#define MANIFEST_BARO 0
#endif

// "HDC2080", or "HDC2080 and BMP384" for a batch that names a barometer.
static const char *batch_name(const eeprom_intsat_options_t *batch, char *out, size_t size)
{
    const eeprom_ic_descriptor_t humidity = IC_I2C(CAT_SENSOR, batch->humidity_id, 0x40);
    const eeprom_ic_descriptor_t pressure = IC_I2C(CAT_PRESSURE, batch->pressure_id, 0x76);
    if (batch->pressure_id) snprintf(out, size, "%s and %s", eeprom_ic_name(&humidity), eeprom_ic_name(&pressure));
    else snprintf(out, size, "%s", eeprom_ic_name(&humidity));
    return out;
}

static bool capabilities_match_board(const eeprom_capabilities_t *caps)
{
    return caps->is_valid &&
           caps->project_id == PROJECT_GNSS &&
           caps->pcb_id == GNSS_PCB_MAIN &&
           eeprom_validate_self_reference(caps);
}

static esp_err_t inspect(hardware_manifest_result_t *result,
                         bool known_present,
                         const uint8_t known_eui[NVF_BOARD_UID_SIZE])
{
    uint8_t address = result->identity.eeprom_address;
    eeprom_factory_id_t factory_id;
    uint8_t uid[NVF_BOARD_UID_SIZE];
    // The library's own read of the factory serial must agree with discovery's.
    if (!eeprom_read_factory_id(address, &factory_id)) return ESP_ERR_INVALID_RESPONSE;
    uint16_t kind = factory_id.kind == EEPROM_FACTORY_ID_SERIAL128 ? NVF_UID_SERIAL128 :
                    factory_id.kind == EEPROM_FACTORY_ID_ST_UID128 ? NVF_UID_ST_UID128 : 0;
    if (!nvf_uid_pack(kind, factory_id.bytes, factory_id.length, uid) ||
        memcmp(uid, result->identity.eeprom_uid, sizeof uid)) return ESP_ERR_INVALID_RESPONSE;

    hardware_manifest_known_eui_t known = HARDWARE_MANIFEST_KNOWN_NONE;
    if (known_present) {
        known = memcmp(known_eui, result->identity.eeprom_uid, NVF_BOARD_UID_SIZE) == 0
                    ? HARDWARE_MANIFEST_KNOWN_SAME
                    : HARDWARE_MANIFEST_KNOWN_DIFFERENT;
    }

    hardware_manifest_observation_t observation;
    eeprom_program_state_t state =
        eeprom_get_program_state(address);
    if (state == EEPROM_PROGRAM_STATE_BUS_ERROR) {
        observation = HARDWARE_MANIFEST_OBS_IO_ERROR;
    } else if (state == EEPROM_PROGRAM_STATE_BLANK) {
        observation = HARDWARE_MANIFEST_OBS_BLANK;
    } else if (state == EEPROM_PROGRAM_STATE_INVALID) {
        observation = HARDWARE_MANIFEST_OBS_PROGRAMMED_INVALID;
    } else if (eeprom_read_capabilities(address, &result->capabilities) &&
               capabilities_match_board(&result->capabilities)) {
        result->capabilities_valid = true;
        observation = HARDWARE_MANIFEST_OBS_PROGRAMMED_VALID;
    } else {
        observation = HARDWARE_MANIFEST_OBS_PROGRAMMED_INVALID;
    }

    result->action = hardware_manifest_decide(observation, known);
    return ESP_OK;
}

esp_err_t hardware_manifest_boot(bool allow_factory_init, bool allow_batch_correction,
                                 hardware_manifest_result_t *result)
{
    ESP_RETURN_ON_FALSE(result != NULL, ESP_ERR_INVALID_ARG, TAG, "NULL result");
    memset(result, 0, sizeof(*result));
    result->action = HARDWARE_MANIFEST_ACTION_IO_ERROR;

    if (s_i2c_bus == NULL) {
        i2c_master_bus_config_t cfg = {
            .i2c_port = -1,
            .sda_io_num = OBSERVER_I2C_SDA_GPIO,
            .scl_io_num = OBSERVER_I2C_SCL_GPIO,
            .clk_source = I2C_CLK_SRC_DEFAULT,
            .glitch_ignore_cnt = 7,
            .flags.enable_internal_pullup = false,
        };
        if (!s_devices_lock) s_devices_lock = xSemaphoreCreateMutex();
        ESP_RETURN_ON_FALSE(s_devices_lock, ESP_ERR_NO_MEM, TAG, "create the device-handle lock");
        ESP_RETURN_ON_ERROR(i2c_new_master_bus(&cfg, &s_i2c_bus), TAG,
                            "create observer I2C bus");
        ESP_RETURN_ON_ERROR(eeprom_discovery_init(s_i2c_bus), TAG,
                            "initialize EEPROM discovery");
    }

    bool known_present = false, known_complete = true;
    uint8_t known_eui[NVF_BOARD_UID_SIZE] = {0};
    ESP_RETURN_ON_ERROR(adopted_uid_load(&known_present, known_eui, &known_complete), TAG,
                        "load adopted identity");
    ESP_RETURN_ON_ERROR(hardware_manifest_read_identity(&result->identity), TAG, "discover board identity");
    uint8_t address = result->identity.eeprom_address;
    if (!result->identity.eeprom_valid) {
        result->action = hardware_manifest_decide(HARDWARE_MANIFEST_OBS_ABSENT,
            known_present ? HARDWARE_MANIFEST_KNOWN_SAME : HARDWARE_MANIFEST_KNOWN_NONE);
        return known_present ? ESP_ERR_NOT_FOUND : ESP_OK;
    }
    // The library identifies the part from its Manufacturer ID or identification page; the
    // factory-serial comparison in inspect() confirms it is the part discovery found.
    eeprom_profile_t profile;
    ESP_RETURN_ON_ERROR(eeprom_identify(address, &profile), TAG, "identify manifest EEPROM");
    ESP_RETURN_ON_ERROR(eeprom_set_profile(address, profile), TAG, "select verified EEPROM profile");
    ESP_RETURN_ON_ERROR(inspect(result, known_present, known_eui), TAG,
                        "inspect manifest EEPROM");
    char observer[NVF_BOARD_OBSERVER_SIZE];
    if (nvf_uid_observer(result->identity.eeprom_uid, observer))
        ESP_LOGI(TAG, "manifest EEPROM factory serial: %s", observer);

    const eeprom_intsat_options_t batch = {.humidity_id = MANIFEST_HDC, .pressure_id = MANIFEST_BARO};
    char batch_parts[32], stored_parts[32];
    if (result->action == HARDWARE_MANIFEST_ACTION_INITIALIZE &&
        allow_factory_init) {
        eeprom_capabilities_t defaults;
        ESP_RETURN_ON_FALSE(eeprom_intsat_template(MANIFEST_BOARD_ID, MANIFEST_BOARD_REVISION,
                                                   &batch, profile, &defaults) &&
                            defaults.i2c_address == address, ESP_ERR_NOT_SUPPORTED, TAG,
                            "no " MANIFEST_BOARD_NAME " manifest for this EEPROM and batch");
        ESP_LOGW(TAG, "factory-init enabled: programming blank " MANIFEST_BOARD_NAME " manifest with %s",
                 batch_name(&batch, batch_parts, sizeof batch_parts));
        if (!eeprom_write_capabilities(address, &defaults, false)) {
            result->action = HARDWARE_MANIFEST_ACTION_IO_ERROR;
            return ESP_FAIL;
        }

        memset(&result->capabilities, 0, sizeof(result->capabilities));
        result->capabilities_valid = false;
        ESP_RETURN_ON_ERROR(inspect(result, false, known_eui), TAG,
                            "verify programmed manifest");
        if (result->action != HARDWARE_MANIFEST_ACTION_USE) {
            ESP_LOGE(TAG, "programmed manifest did not validate");
            return ESP_ERR_INVALID_RESPONSE;
        }
    } else if (result->action == HARDWARE_MANIFEST_ACTION_USE && result->capabilities_valid &&
               allow_factory_init && allow_batch_correction) {
        // A board initialized with the wrong batch setting. Only a manifest that is, byte for
        // byte, this board revision's list for other batch parts is rewritten; one that carries
        // anything else (another board, a field status, a hand edit) is left as it is.
        eeprom_intsat_options_t stored_batch = {0};
        eeprom_capabilities_t corrected;
        switch (manifest_batch_classify(&result->capabilities, MANIFEST_BOARD_ID, MANIFEST_BOARD_REVISION,
                                        &batch, profile, &stored_batch)) {
        case MANIFEST_BATCH_SELECTED:
            ESP_LOGI(TAG, "batch correction enabled: the manifest already lists %s; nothing written",
                     batch_name(&batch, batch_parts, sizeof batch_parts));
            break;
        case MANIFEST_BATCH_OTHER:
            ESP_RETURN_ON_FALSE(eeprom_intsat_template(MANIFEST_BOARD_ID, MANIFEST_BOARD_REVISION,
                                                       &batch, profile, &corrected) &&
                                corrected.i2c_address == address, ESP_ERR_NOT_SUPPORTED, TAG,
                                "no " MANIFEST_BOARD_NAME " manifest for this EEPROM and batch");
            corrected.timestamp = result->capabilities.timestamp;
            ESP_LOGW(TAG, "batch correction enabled: rewriting the " MANIFEST_BOARD_NAME " manifest, which lists %s, with %s",
                     batch_name(&stored_batch, stored_parts, sizeof stored_parts),
                     batch_name(&batch, batch_parts, sizeof batch_parts));
            if (!eeprom_write_capabilities(address, &corrected, true)) {
                result->action = HARDWARE_MANIFEST_ACTION_IO_ERROR;
                return ESP_FAIL;
            }
            memset(&result->capabilities, 0, sizeof(result->capabilities));
            result->capabilities_valid = false;
            ESP_RETURN_ON_ERROR(inspect(result, known_present, known_eui), TAG, "verify corrected manifest");
            if (result->action != HARDWARE_MANIFEST_ACTION_USE || !result->capabilities_valid ||
                manifest_batch_classify(&result->capabilities, MANIFEST_BOARD_ID, MANIFEST_BOARD_REVISION,
                                        &batch, profile, &stored_batch) != MANIFEST_BATCH_SELECTED) {
                ESP_LOGE(TAG, "corrected manifest did not read back as written");
                return ESP_ERR_INVALID_RESPONSE;
            }
            ESP_LOGW(TAG, "manifest batch parts corrected this boot: %s became %s", stored_parts, batch_parts);
            break;
        default:
            ESP_LOGE(TAG, "batch correction enabled, but the stored manifest is not a " MANIFEST_BOARD_NAME
                          " list this firmware builds; it is left as it is");
            break;
        }
    }

    // Adopt the identity once, under both keys in one commit: on first use, or
    // to complete an adoption an earlier boot left under one key. Discovery
    // has already checked a known identity against the live board, so the
    // value rewritten here is the one it confirmed.
    if (result->action == HARDWARE_MANIFEST_ACTION_USE && (!known_present || !known_complete)) {
        if (!result->identity.board_valid) {
            ESP_LOGW(TAG, "manifest UID not remembered: no board identity was adopted");
        } else {
            ESP_RETURN_ON_ERROR(adopted_uid_store(result->identity.board_uid), TAG, "remember adopted identity");
            ESP_LOGI(TAG, "remembered adopted identity under both identity NVS keys");
        }
    }

    if (result->action == HARDWARE_MANIFEST_ACTION_USE && result->capabilities_valid) {
        uint8_t id, revision;
        eeprom_board_result_t found = eeprom_find_board(&result->capabilities, CAT_INTSAT, &id, &revision);
        result->board = manifest_board_decide(found, id, revision);
    }
    ESP_LOGI(TAG, "manifest boot action: %s; board: %s",
             hardware_manifest_action_name(result->action), manifest_board_name(result->board));
    return ESP_OK;
}

i2c_master_bus_handle_t hardware_manifest_i2c_bus(void)
{
    return s_i2c_bus;
}

i2c_master_dev_handle_t hardware_manifest_i2c_device(uint8_t address)
{
    if (!s_i2c_bus || !s_devices_lock || address > 0x7f) return NULL;
    xSemaphoreTake(s_devices_lock, portMAX_DELAY);
    if (!s_devices[address]) {
        const i2c_device_config_t cfg = {.dev_addr_length = I2C_ADDR_BIT_LEN_7,
            .device_address = address, .scl_speed_hz = 100000};
        if (i2c_master_bus_add_device(s_i2c_bus, &cfg, &s_devices[address]) != ESP_OK) s_devices[address] = NULL;
    }
    const i2c_master_dev_handle_t device = s_devices[address];
    xSemaphoreGive(s_devices_lock);
    return device;
}

const char *hardware_manifest_action_name(hardware_manifest_action_t action)
{
    switch (action) {
    case HARDWARE_MANIFEST_ACTION_ABSENT: return "EEPROM absent; compiled wiring only";
    case HARDWARE_MANIFEST_ACTION_IO_ERROR: return "I/O error";
    case HARDWARE_MANIFEST_ACTION_INITIALIZE: return "first-boot initialization required";
    case HARDWARE_MANIFEST_ACTION_RECOVER: return "known EEPROM is blank; recovery required";
    case HARDWARE_MANIFEST_ACTION_CONFIRM_REPLACEMENT: return "EEPROM replacement requires confirmation";
    case HARDWARE_MANIFEST_ACTION_REJECT_INVALID: return "programmed manifest is invalid";
    case HARDWARE_MANIFEST_ACTION_USE: return "use manifest";
    }
    return "unknown";
}
