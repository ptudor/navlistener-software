// commission — bench commissioning commands on the USB console (esp32/docs/COMMISSIONING.md).
//
// The commands are read from the USB Serial/JTAG console and nowhere else: no HTTP, BLE or
// GNF1 path reaches them. A locked unit cannot be reflashed over USB, so the release firmware
// carries them itself; what each one can do to a unit in the field is bounded in the doc.
//
//   commission report                       print NVF-COMMISSION-REPORT {json}
//   commission security                     read protection flags and public digest slots
//   commission label                        query the attended setup operation
//   commission enroll <observer-id> <token> stage Intsat enrollment before Wi-Fi setup
//   commission reset-wifi <mac> WIFI-ONLY   keep enrollment and restart setup
//   commission erase-enrollment <mac> CONFIRM   retire network credentials and restart
//   commission serial [FACTORY-SERIAL]      read or store the printed unit label
//   commission csr                          print the slot-0 CSR in PEM
//   commission credentials <leaf> [<alternate>]   store base64 DER client certificates
//   commission keygen                       IRREVERSIBLE: make the microcontroller key, then seal
//   commission install <base64 record>      store the manufacturer-signed record
//   commission restore <base64 ds context> <base64 public key>
//   commission seal                         IRREVERSIBLE: the seal alone, if keygen could not finish it
//   oled status | rotate <0|180> | off | on | dump [page]   the status display (observer_oled.h)
//
// The reply marker is independent of the log level. The CSR follows its marker as PEM.

#include "commission.h"
#include "observer_tls.h"
#include "sdkconfig.h"

#ifndef CONFIG_NVF_COMMISSION_CONSOLE
#define CONFIG_NVF_COMMISSION_CONSOLE 0
#endif

#if CONFIG_NVF_COMMISSION_CONSOLE
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <errno.h>
#include <inttypes.h>

#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "cJSON.h"
#include "driver/usb_serial_jtag.h"
#include "driver/usb_serial_jtag_vfs.h"
#include "esp_app_desc.h"
#include "esp_efuse.h"
#include "esp_efuse_table.h"
#include "esp_log.h"
#include "esp_mac.h"
#include "esp_ota_ops.h"
#include "esp_system.h"
#include "mbedtls/base64.h"
#include "mbedtls/platform_util.h"
#include "psa/crypto.h"

#include "board.h"
#include "gnf1.h"
#include "mcu_identity.h"
#include "netcfg.h"
#include "netcfg_serial.h"
#include "update_runtime.h"
#include "update_tuf.h"
#include "observer_oled.h"
#include "receiver.h"
#include "receiver_mirror.h"
#include "observer_rtc.h"
#include "observer_time.h"
#include "esp_timer.h"
#include "journal.h"

static const char *console_boot_id;

_Static_assert(GNF1_EVIDENCE_EXPORTED_SIZE == NVF_MCU_EXPORTED_SIZE && GNF1_EVIDENCE_MAX == NVF_EVIDENCE_MAX,
               "gnf1 and mcu_identity disagree about the evidence exchange");

static const char *TAG = "commission";
static commission_label_mode_t label_mode;
// The longest line is `restore`: a 1608-byte context and a 422-byte key in base64.
#define COMMISSION_LINE_MAX 4096

static void hex(const uint8_t *in, size_t n, char *out)
{
    for (size_t i = 0; i < n; i++) snprintf(out + 2 * i, 3, "%02x", in[i]);
    out[2 * n] = 0;
}
static bool add_hex(cJSON *json, const char *name, const uint8_t *in, size_t n, bool valid)
{
    char text[2 * 72 + 1] = "";
    if (valid && n <= 72) { hex(in, n, text); return cJSON_AddStringToObject(json, name, text) != NULL; }
    return cJSON_AddNullToObject(json, name) != NULL;
}
static bool add_base64(cJSON *json, const char *name, const uint8_t *in, size_t n)
{
    size_t need = 0;
    char *text = NULL;
    if (!n) return cJSON_AddStringToObject(json, name, "") != NULL;
    if (mbedtls_base64_encode(NULL, 0, &need, in, n) != PSA_ERROR_BUFFER_TOO_SMALL || !need)
        return false;
    if (!(text = malloc(need)) || mbedtls_base64_encode((unsigned char *)text, need, &need, in, n) != 0) {
        free(text);
        return false;
    }
    bool ok = cJSON_AddStringToObject(json, name, text) != NULL;
    free(text);
    return ok;
}
static void added(bool *complete, cJSON *item)
{
    if (!item) *complete = false;
}
// decode returns a heap buffer holding the base64 text's bytes, or NULL.
static uint8_t *decode(const char *text, size_t *len)
{
    size_t n = strlen(text), need = 0;
    if (mbedtls_base64_decode(NULL, 0, &need, (const unsigned char *)text, n) != PSA_ERROR_BUFFER_TOO_SMALL || !need) return NULL;
    uint8_t *out = malloc(need);
    if (out && mbedtls_base64_decode(out, need, len, (const unsigned char *)text, n) != 0) { free(out); out = NULL; }
    return out;
}

static void live_identity(const observer_board_identity_t *board, nvf_live_identity_t *live)
{
    *live = (nvf_live_identity_t){
        .atecc_valid = board->atecc_valid, .board_valid = board->board_valid,
        .revision_valid = board->revision_valid, .board_rev = board->revision,
        .attestation_valid = board->attestation_valid,
    };
    memcpy(live->atecc_serial, board->atecc_serial, 9);
    memcpy(live->board_uid, board->board_uid, NVF_BOARD_UID_SIZE);
    memcpy(live->attestation_record, board->attestation, sizeof live->attestation_record);
    live->mac_valid = esp_efuse_mac_get_default(live->mcu_mac) == ESP_OK;
}

static void report(void)
{
    observer_board_identity_t board;
    nvf_live_identity_t live;
    nvf_mcu_identity_status_t status;
    observer_board_identity(&board);
    live_identity(&board, &live);
    nvf_mcu_identity_status(&status);
    uint8_t *scratch = malloc(NVF_MCU_DS_CONTEXT_MAX), digest[32], record[NVF_COMMISSION_RECORD_SIZE];
    cJSON *json = cJSON_CreateObject();
    if (!scratch || !json) { free(scratch); cJSON_Delete(json); puts("NVF-COMMISSION-ERROR report: out of memory"); return; }
    bool complete = true;
    added(&complete, cJSON_AddNumberToObject(json, "v", 1));
    added(&complete, cJSON_AddNumberToObject(json, "product", NVF_COMMISSION_PRODUCT_OBSERVER));
    // The RTC is recorded as found: its model once it answers, and its factory EUI-64 only
    // when the part has one and it was read. Neither is part of the board's identity.
    added(&complete, cJSON_AddNumberToObject(json, "identity_flags",
        (board.rtc_present ? NVF_IDENTITY_RTC_PRESENT : 0) | (board.rtc_valid ? NVF_IDENTITY_RTC_EUI_RECORDED : 0)));
    added(&complete, cJSON_AddNumberToObject(json, "rtc_model_id", board.rtc_present ? board.rtc_model_id : NVF_RTC_NONE));
    added(&complete, cJSON_AddBoolToObject(json, "rtc_present", board.rtc_present));
    complete &= add_hex(json, "atecc_serial", board.atecc_serial, 9, board.atecc_valid);
    complete &= add_hex(json, "rtc_eui64", board.rtc_eui64, 8, board.rtc_valid);
    added(&complete, board.board_valid ? cJSON_AddStringToObject(json, "board_uid_kind", nvf_uid_kind_name(nvf_uid_kind(board.board_uid))) : cJSON_AddNullToObject(json, "board_uid_kind"));
    complete &= add_hex(json, "board_uid", board.board_uid + 3, board.board_valid ? board.board_uid[2] : 0, board.board_valid);
    added(&complete, board.board_valid ? cJSON_AddNumberToObject(json, "board_uid_address", board.board_uid_address) : cJSON_AddNullToObject(json, "board_uid_address"));
    added(&complete, board.eeprom_valid ? cJSON_AddStringToObject(json, "eeprom_uid_kind", nvf_uid_kind_name(nvf_uid_kind(board.eeprom_uid))) : cJSON_AddNullToObject(json, "eeprom_uid_kind"));
    complete &= add_hex(json, "eeprom_uid", board.eeprom_uid + 3, board.eeprom_valid ? board.eeprom_uid[2] : 0, board.eeprom_valid);
    added(&complete, board.eeprom_valid ? cJSON_AddNumberToObject(json, "eeprom_address", board.eeprom_address) : cJSON_AddNullToObject(json, "eeprom_address"));
    if (board.revision_valid) added(&complete, cJSON_AddNumberToObject(json, "board_rev", board.revision));
    else added(&complete, cJSON_AddNullToObject(json, "board_rev"));
    added(&complete, cJSON_AddNumberToObject(json, "mcu_family", NVF_MCU_ESP32S3));
    complete &= add_hex(json, "mcu_mac", live.mcu_mac, 6, live.mac_valid);
    added(&complete, cJSON_AddBoolToObject(json, "identity_complete", board.atecc_valid && board.board_valid &&
                                           board.revision_valid && board.attestation_valid && live.mac_valid));
    added(&complete, cJSON_AddNumberToObject(json, "security", status.security));
    complete &= add_hex(json, "secure_boot_keys_sha256", digest, 32, nvf_mcu_identity_secure_boot_keys(digest));
    complete &= add_hex(json, "attestation_record", board.attestation, sizeof board.attestation, board.attestation_valid);
    size_t n = nvf_mcu_identity_public_key(scratch, NVF_MCU_DS_CONTEXT_MAX);
    bool ready = status.key == NVF_MCU_KEY_READY && n;
    added(&complete, cJSON_AddNumberToObject(json, "mcu_key_alg", ready ? NVF_MCU_KEY_RSA3072_PSS : NVF_MCU_KEY_NONE));
    complete &= add_base64(json, "mcu_public_key_der", scratch, ready ? n : 0);
    complete &= add_hex(json, "mcu_key_sha256", digest, 32, ready && nvf_mcu_identity_key_sha256(digest));
    n = nvf_mcu_identity_ds_context(scratch, NVF_MCU_DS_CONTEXT_MAX);
    complete &= add_base64(json, "ds_context", scratch, ready ? n : 0);
    static const char *const key_states[] = { "absent", "orphaned", "ready", "fault" };
    const char *key_state = status.key < sizeof key_states / sizeof key_states[0] ? key_states[status.key] : "fault";
    added(&complete, cJSON_AddStringToObject(json, "key_state", key_state));
    added(&complete, cJSON_AddNumberToObject(json, "key_block", status.key_block));
    added(&complete, cJSON_AddBoolToObject(json, "rd_dis_sealed", status.rd_dis_sealed));
    n = nvf_mcu_identity_record(record);
    char *record_hex = calloc(1, 2 * sizeof record + 1);
    if (record_hex && n) hex(record, n, record_hex);
    if (record_hex) added(&complete, cJSON_AddStringToObject(json, "record", record_hex));
    else complete = false;
    free(record_hex);
    added(&complete, cJSON_AddStringToObject(json, "firmware", esp_app_get_description()->version));
    added(&complete, cJSON_AddStringToObject(json, "trust_profile", nvf_update_profile_name(nvf_update_profile())));
    char *body = complete ? cJSON_PrintUnformatted(json) : NULL;
    if (body) printf("NVF-COMMISSION-REPORT %s\n", body);
    else puts("NVF-COMMISSION-ERROR report: out of memory");
    cJSON_free(body); cJSON_Delete(json); free(scratch);
}

#if CONFIG_IDF_TARGET_ESP32S3
// Secure ROM download restricts eFuse inspection after first boot. Expose
// protection metadata, never a generic block reader or a secret key.
static void security_report(void)
{
    uint8_t mac[6], crypt = 0, jtag = 0;
    char id[13];
    if (esp_efuse_mac_get_default(mac) != ESP_OK ||
        esp_efuse_read_field_blob(ESP_EFUSE_SPI_BOOT_CRYPT_CNT, &crypt, 3) != ESP_OK ||
        esp_efuse_read_field_blob(ESP_EFUSE_SOFT_DIS_JTAG, &jtag, 3) != ESP_OK) {
        puts("NVF-COMMISSION-ERROR security read");
        return;
    }
    hex(mac, sizeof mac, id);
    cJSON *json = cJSON_CreateObject();
    cJSON *blocks = json ? cJSON_AddArrayToObject(json, "blocks") : NULL;
    bool ok = blocks != NULL;
    if (ok) {
        added(&ok, cJSON_AddStringToObject(json, "mac", id));
        added(&ok, cJSON_AddNumberToObject(json, "SPI_BOOT_CRYPT_CNT", crypt));
        added(&ok, cJSON_AddNumberToObject(json, "SOFT_DIS_JTAG", jtag));
#define FLAG(name) added(&ok, cJSON_AddBoolToObject(json, #name, esp_efuse_read_field_bit(ESP_EFUSE_##name)))
        FLAG(SECURE_BOOT_EN);
        FLAG(SECURE_BOOT_AGGRESSIVE_REVOKE);
        FLAG(DIS_PAD_JTAG);
        FLAG(DIS_USB_JTAG);
        FLAG(DIS_USB_SERIAL_JTAG);
        FLAG(DIS_DOWNLOAD_MANUAL_ENCRYPT);
        FLAG(DIS_DOWNLOAD_ICACHE);
        FLAG(DIS_DOWNLOAD_DCACHE);
        FLAG(DIS_DIRECT_BOOT);
        FLAG(DIS_DOWNLOAD_MODE);
        FLAG(ENABLE_SECURITY_DOWNLOAD);
        FLAG(WR_DIS_DIS_ICACHE);
        FLAG(WR_DIS_RD_DIS);
#undef FLAG
    }
    for (int i = 0; ok && i < 6; i++) {
        esp_efuse_block_t block = EFUSE_BLK_KEY0 + i;
        cJSON *item = cJSON_CreateObject();
        if (!item || !cJSON_AddItemToArray(blocks, item)) {
            cJSON_Delete(item);
            ok = false;
            break;
        }
        int purpose = esp_efuse_get_key_purpose(block);
        added(&ok, cJSON_AddNumberToObject(item, "purpose", purpose));
        added(&ok, cJSON_AddBoolToObject(item, "unused", esp_efuse_key_block_unused(block)));
        added(&ok, cJSON_AddBoolToObject(item, "read_disabled", esp_efuse_get_key_dis_read(block)));
        added(&ok, cJSON_AddBoolToObject(item, "write_disabled", esp_efuse_get_key_dis_write(block)));
        added(&ok, cJSON_AddBoolToObject(item, "purpose_locked", esp_efuse_get_keypurpose_dis_write(block)));
        int slot = purpose - ESP_EFUSE_KEY_PURPOSE_SECURE_BOOT_DIGEST0;
        if (slot >= 0 && slot < 3) {
            uint8_t digest[32];
            added(&ok, cJSON_AddBoolToObject(item, "revoked", esp_efuse_get_digest_revoke(slot)));
            ok &= add_hex(item, "digest", digest, sizeof digest,
                          esp_efuse_read_block(block, digest, 0, 256) == ESP_OK);
        }
    }
    char *body = ok ? cJSON_PrintUnformatted(json) : NULL;
    if (body) printf("NVF-COMMISSION-SECURITY %s\n", body);
    else puts("NVF-COMMISSION-ERROR security report");
    cJSON_free(body);
    cJSON_Delete(json);
}
#endif

static void answer(const char *operation, esp_err_t err, const char *reason)
{
    if (err == ESP_OK) printf("NVF-COMMISSION-OK %s\n", operation);
    else printf("NVF-COMMISSION-ERROR %s: %s (%s)\n", operation, reason ? reason : "failed", esp_err_to_name(err));
}

static void unit_serial(const char *argument)
{
    if (argument) {
        esp_err_t err = netcfg_save_serial(argument);
        answer("serial", err, err == ESP_ERR_INVALID_ARG
               ? "expected 1-8 uppercase letters, a hyphen and at least 6 digits (32 characters total maximum)"
               : "could not save factory serial");
        return;
    }
    char serial[NETCFG_SERIAL_CAP];
    esp_err_t err = netcfg_load_serial(serial);
    if (err == ESP_OK) printf("NVF-COMMISSION-SERIAL %s\n", serial[0] ? serial : "unset");
    else answer("serial", err, "could not read factory serial");
}

static void keygen(void)
{
    const char *reason = NULL;
    // Prime generation keeps a core busy for minutes. At the idle priority it shares time
    // slices with the idle task, which keeps the task watchdog fed. That only holds because
    // the identity lock is not held while the key is generated: a mutex held that long
    // would lend this task the pusher's priority the moment it asked for evidence.
    UBaseType_t priority = uxTaskPriorityGet(NULL);
    vTaskPrioritySet(NULL, tskIDLE_PRIORITY);
    esp_err_t err = nvf_mcu_identity_provision(&reason);
    vTaskPrioritySet(NULL, priority);
    answer("keygen", err, reason);
    report(); // what the chip holds now, whichever way it went
}

static void install(char *argument)
{
    const char *reason = "the record is not valid base64";
    size_t len = 0;
    uint8_t *record = decode(argument, &len);
    esp_err_t err = ESP_ERR_INVALID_ARG;
    if (record) {
        observer_board_identity_t board;
        nvf_live_identity_t live;
        observer_board_identity(&board);
        live_identity(&board, &live);
        err = nvf_mcu_identity_install(record, len, &live, &reason);
    }
    free(record);
    answer("install", err, reason);
}

static void restore(char *arguments)
{
    const char *reason = "expected <base64 ds context> <base64 public key>";
    esp_err_t err = ESP_ERR_INVALID_ARG;
    char *key_text = strchr(arguments, ' ');
    if (key_text) {
        *key_text++ = 0;
        size_t context_len = 0, key_len = 0;
        uint8_t *context = decode(arguments, &context_len), *key = decode(key_text, &key_len);
        if (context && key) err = nvf_mcu_identity_restore(context, context_len, key, key_len, &reason);
        else reason = "an argument is not valid base64";
        free(context); free(key);
    }
    answer("restore", err, reason);
}

static cJSON *time_sample(const observer_time_sample_t *s,int64_t now)
{
    cJSON *j=cJSON_CreateObject();if(!j)return NULL;
    cJSON_AddStringToObject(j,"source",observer_time_source_name(s->source));
    cJSON_AddBoolToObject(j,"fresh",observer_time_fresh(s,now));
    cJSON_AddNumberToObject(j,"age_ms",s->source && now>=s->sampled_ms?now-s->sampled_ms:0);
    if(s->uncertainty_known)cJSON_AddNumberToObject(j,"reported_uncertainty_ns",s->uncertainty_ns);else cJSON_AddNullToObject(j,"reported_uncertainty_ns");
    return j;
}
static void rtc_print(const rtc_service_record_t *r)
{
    cJSON *j=cJSON_CreateObject();if(!j){puts("NVF-RTC-ERROR out of memory");return;}
    cJSON_AddNumberToObject(j,"sequence",r->sequence);cJSON_AddNumberToObject(j,"result",r->result);
    cJSON_AddNumberToObject(j,"rtc_part",r->rtc_part);
    cJSON_AddStringToObject(j,"source",observer_time_source_name(r->request.source));
    cJSON_AddStringToObject(j,"reference_id",r->request.reference_id);cJSON_AddStringToObject(j,"reason",r->request.reason);
    cJSON_AddBoolToObject(j,"battery_service",r->request.battery_service);cJSON_AddBoolToObject(j,"audit_complete",r->audit_complete);
    cJSON_AddBoolToObject(j,"verify_only",r->request.verify_only);
    cJSON_AddBoolToObject(j,"old_read",r->old_read);cJSON_AddBoolToObject(j,"old_valid",r->old_valid);cJSON_AddNumberToObject(j,"old_epoch",r->old_epoch);
    char raw[15];hex(r->old_calendar,7,raw);cJSON_AddStringToObject(j,"old_calendar",raw);
    cJSON_AddNumberToObject(j,"old_control",r->old_control);cJSON_AddNumberToObject(j,"old_status",r->old_status);
    cJSON_AddBoolToObject(j,"readback_read",r->readback_read);cJSON_AddBoolToObject(j,"readback_valid",r->readback_valid);cJSON_AddNumberToObject(j,"readback_epoch",r->readback_epoch);
    hex(r->readback_calendar,7,raw);cJSON_AddStringToObject(j,"readback_calendar",raw);
    cJSON_AddNumberToObject(j,"readback_control",r->readback_control);cJSON_AddNumberToObject(j,"readback_status",r->readback_status);
    cJSON_AddNumberToObject(j,"started_ms",r->started_ms);cJSON_AddNumberToObject(j,"completed_ms",r->completed_ms);
    if(r->request.verify_only)cJSON_AddNullToObject(j,"uncertainty_ns");else cJSON_AddNumberToObject(j,"uncertainty_ns",r->request.uncertainty_ns);
    char *body=cJSON_PrintUnformatted(j);if(body)printf("NVF-RTC-SERVICE %s\n",body);else puts("NVF-RTC-ERROR out of memory");cJSON_free(body);cJSON_Delete(j);
}
static void rtc_command(char *command)
{
    if(!strcmp(command,"status")) {
        observer_time_state_t s=observer_time_status();int64_t now=esp_timer_get_time()/1000;
        cJSON *j=cJSON_CreateObject();if(!j){puts("NVF-RTC-ERROR out of memory");return;}
        cJSON_AddItemToObject(j,"system",time_sample(&s.system,now));cJSON_AddItemToObject(j,"independent",time_sample(&s.independent,now));
        cJSON_AddNumberToObject(j,"changes",s.changes);cJSON_AddNumberToObject(j,"last_change_ms",s.changed_ms);
        cJSON_AddNumberToObject(j,"old_epoch",s.old_utc_ns/1000000000LL);cJSON_AddNumberToObject(j,"new_epoch",s.new_utc_ns/1000000000LL);
        // The backup as the RTC has shown it: unproven, proven or lost; null without an RTC or before its first read.
        const observer_rtc_backup_t b=observer_rtc_backup();
        if(!b.tracked)cJSON_AddNullToObject(j,"backup");
        else {
            cJSON *backup=cJSON_AddObjectToObject(j,"backup");
            cJSON_AddStringToObject(backup,"state",rtc_backup_state_name(b.state));
            cJSON_AddBoolToObject(backup,"proven",b.proven);
            if(b.proven){cJSON_AddNumberToObject(backup,"power_down_epoch",b.loss.down);cJSON_AddNumberToObject(backup,"power_up_epoch",b.loss.up);}
            else {cJSON_AddNullToObject(backup,"power_down_epoch");cJSON_AddNullToObject(backup,"power_up_epoch");}
        }
        char *body=cJSON_PrintUnformatted(j);if(body)printf("NVF-RTC-STATUS %s\n",body);else puts("NVF-RTC-ERROR out of memory");cJSON_free(body);cJSON_Delete(j);return;
    }
    if(!strcmp(command,"last") || !strncmp(command,"record ",7)) {
        rtc_service_record_t r;uint32_t seq=0;
        if(!strncmp(command,"record ",7)){char *end;errno=0;unsigned long n=strtoul(command+7,&end,10);if(errno || *end || n>UINT32_MAX || !n){puts("NVF-RTC-ERROR invalid sequence");return;}seq=(uint32_t)n;}
        if(observer_rtc_service_read(seq,&r))rtc_print(&r);else puts("NVF-RTC-ERROR record unavailable");return;
    }
    rtc_service_request_t r={0};char *reason=NULL;
    int64_t received=esp_timer_get_time()/1000;
    if(!strncmp(command,"verify ",7) || !strncmp(command,"battery ",8)) {
        r.verify_only=true;r.battery_service=command[0]=='b';r.source=OBS_TIME_RTC;strcpy(r.reference_id,"retained_calendar");reason=command+(r.battery_service?8:7);
    }
    else if(!strncmp(command,"gnss ",5)) {r.source=OBS_TIME_GNSS;strcpy(r.reference_id,"receiver_utc");reason=command+5;}
    else if(!strncmp(command,"factory ",8)) {
        char *end;errno=0;int64_t ms=strtoll(command+8,&end,10);
        if(errno || *end!=' ' || ms<946684800000LL || ms>=4102444800000LL)goto usage;
        char *start=end+1;errno=0;unsigned long uncertainty=strtoul(start,&end,10);
        if(errno || end==start || *end!=' ' || uncertainty>100)goto usage;
        start=end+1;end=strchr(start,' ');if(!end || end==start || (size_t)(end-start)>=sizeof r.reference_id)goto usage;
        memcpy(r.reference_id,start,(size_t)(end-start));reason=end+1;
        r.source=OBS_TIME_FACTORY;r.reference=(rtc_time_ref_t){.utc_ns=ms*1000000LL,.sampled_ms=received};r.uncertainty_ns=uncertainty*1000000ULL;
    } else goto usage;
    // Prefix the maintenance reason with battery: for an operator-declared
    // battery service; the oscillator does not detect a replacement cell.
    if(!strncmp(reason,"battery:",8))r.battery_service=true;
    if(!*reason || strlen(reason)>=sizeof r.reason)goto usage;
    strcpy(r.reason,reason);
    if(!observer_rtc_service_request(&r)){puts("NVF-RTC-ERROR service busy");return;}
    for(unsigned i=0;i<200;i++) {
        rtc_service_record_t result;
        if(observer_rtc_service_result(&result)){rtc_print(&result);return;}
        vTaskDelay(pdMS_TO_TICKS(50));
    }
    puts("NVF-RTC-ERROR service pending; use rtc last to inspect its durable result");return;
usage:
    puts("NVF-RTC-ERROR usage: rtc status | last | record <sequence> | verify <reason> | battery <reason> | gnss <reason> | factory <unix_ms> <uncertainty_ms> <reference_id> <reason>");
}
// No label readback. Both directions bind the transaction to the full
// factory MAC, the live AP name, and the operator's selected operation.
static void setup_label(char *argument)
{
    uint8_t mac[6];
    char id[13], name[NETCFG_PROVISIONING_NAME_CAP], prefix[64];
    bool replace = label_mode == LABEL_REPLACE;
    const char *operation = replace ? "replace" : "initial";
    nvf_update_status_t update;
    nvf_update_status(&update);
    if (label_mode == LABEL_DISABLED || nvf_update_profile() != UP_PROFILE_TRUSTED ||
        update.security != 31 || !nvf_update_boot_ready() ||
        (nvf_mcu_identity_security() & 15) != 15 || esp_efuse_mac_get_default(mac) != ESP_OK ||
        netcfg_label_status(name) != (replace ? ESP_OK : ESP_ERR_NVS_NOT_FOUND)) {
        puts("NVF-COMMISSION-ERROR label service unavailable");
        return;
    }
    hex(mac, sizeof mac, id);
    snprintf(prefix, sizeof prefix, "%s %s %s", operation, id, name);
    if (!argument) {
        printf("NVF-COMMISSION-LABEL %s\n", prefix);
        return;
    }
    size_t n = strlen(prefix);
    if (strncmp(argument, prefix, n) || argument[n] != ' ') {
        puts("NVF-COMMISSION-ERROR label target mismatch");
        return;
    }
    esp_err_t err = netcfg_label_install(name, argument + n + 1, replace);
    label_mode = LABEL_DISABLED; // Even an uncertain commit requires a fresh boot.
    answer("label", err, "label not confirmed, check the saved label after restart");
}

#if CONFIG_NVF_OTA
static void update_console(char *command)
{
    static const char *const modes[] = {"invalid", "manual", "download", "install"};
    static const char *const channels[] = {"stable", "canary", "lab"};
    if (!strcmp(command, "status")) {
        nvf_update_status_t s;
        nvf_update_status(&s);
        const esp_partition_t *slot = esp_ota_get_running_partition();
        const report_boot_t boot = journal_boot_report();
        printf("NVF-UPDATE-STATUS mode=%s channel=%s running=%" PRIu64 " staged=%" PRIu64
               " error=%s slot=%s storage_security=%u layout=%u state=%u failed=%" PRIu64
               " boot_id=%s journal_boot=%" PRIu64 " reset_reason=%u fault_streak=%u uptime_ms=%" PRIi64 "\n",
               s.mode <= UP_INSTALL ? modes[s.mode] : "invalid", s.channel < 3 ? channels[s.channel] : "invalid",
               s.running, s.staged.sequence, nvf_update_error_name(s.error), slot ? slot->label : "unknown",
               s.security, s.layout, s.state, s.failed, console_boot_id, boot.journal_boot,
               boot.reset_reason, boot.fault_streak, esp_timer_get_time()/1000);
        return;
    }
    if (nvf_update_profile() != UP_PROFILE_OPEN) {
        puts("NVF-UPDATE-ERROR read-only, use paired update control");
        return;
    }
    if (!strcmp(command, "check")) {
        puts(nvf_update_request(UP_CHECK, 0, false) ? "NVF-UPDATE-OK check queued" : "NVF-UPDATE-ERROR check unavailable");
        return;
    }
    if (!strcmp(command, "postpone")) {
        puts(nvf_update_postpone() ? "NVF-UPDATE-OK postponed 24 hours" : "NVF-UPDATE-ERROR postpone unavailable");
        return;
    }
    if (!strncmp(command, "policy ", 7)) {
        char *mode = command + 7, *channel = strchr(mode, ' ');
        if (channel) {
            *channel++ = 0;
            for (unsigned m = UP_MANUAL; m <= UP_INSTALL; m++)
                for (unsigned c = 0; c < 3; c++)
                    if (!strcmp(mode, modes[m]) && !strcmp(channel, channels[c])) {
                        puts(nvf_update_policy(m, c) ? "NVF-UPDATE-OK policy queued" : "NVF-UPDATE-ERROR policy unavailable");
                        return;
                    }
        }
    }
    puts("NVF-UPDATE-ERROR use update status | check | postpone | policy manual|download|install stable|canary|lab");
}
#endif

static void run(char *line)
{
#if CONFIG_NVF_OTA
    if (!strncmp(line, "update ", 7)) { update_console(line + 7); return; }
#endif
    if(!strncmp(line,"rtc ",4)){rtc_command(line+4);return;}
    if(!strncmp(line,"oled ",5)){observer_oled_console(line+5);return;}
    if (!strcmp(line, "rf survey")) {
        puts(receiver_request_rf_survey() ? "NVF-RF-SURVEY queued" : "NVF-RF-SURVEY requires a ZED-X20P or a NEO-M9N");
        return;
    }
    if (!strncmp(line, "rf lna", 6) && (!line[6] || line[6] == ' ')) { receiver_lna_console(line + 6); return; }
    if (!strncmp(line, "rf mirror", 9) && (!line[9] || line[9] == ' ')) { receiver_mirror_console(line + 9); return; }
    if (!strncmp(line, "rf nmea", 7) && (!line[7] || line[7] == ' ')) { receiver_nmea_console(line + 7); return; }
    if (!strcmp(line, "rf signals")) { receiver_signals_console(); return; }
    static const char prefix[] = "commission ";
    if (strncmp(line, prefix, sizeof prefix - 1)) return; // not ours: the console sees stray keys
    char *command = line + sizeof prefix - 1, *argument = strchr(command, ' ');
    if (argument) *argument++ = 0;
    const char *reason = NULL;
    if (!strcmp(command, "report") && !argument) report();
#if CONFIG_IDF_TARGET_ESP32S3
    else if (!strcmp(command, "security") && !argument) security_report();
#endif
    else if (!strcmp(command, "label")) setup_label(argument);
    else if (!strcmp(command, "enroll") && argument && label_mode == LABEL_DISABLED) {
        char *token = strchr(argument, ' ');
        if (token) *token++ = 0;
        answer("enroll", netcfg_enroll(argument, token),
               "check the commissioned ID, token and enrollment state");
    }
    else if (!strcmp(command, "reset-wifi") && label_mode == LABEL_DISABLED) {
        uint8_t mac[6];
        if (!argument || esp_efuse_mac_get_default(mac) != ESP_OK) {
            puts("NVF-COMMISSION-ERROR reset-wifi requires the MCU MAC and WIFI-ONLY");
            return;
        }
        if (!nvf_update_claim_restart()) {
            puts("NVF-COMMISSION-ERROR reset-wifi requires confirmed firmware and no pending update");
            return;
        }
        esp_err_t err = netcfg_usb_reset_wifi(mac, argument);
        answer("reset-wifi", err, err == ESP_ERR_INVALID_ARG ? "target or confirmation mismatch" :
               "Wi-Fi reset not confirmed, check the active settings before retrying");
        if (err == ESP_OK) {
            vTaskDelay(pdMS_TO_TICKS(250));
            esp_restart();
        }
        nvf_update_release();
    }
    else if (!strcmp(command, "erase-enrollment") && label_mode == LABEL_DISABLED) {
        uint8_t mac[6];
        if (!argument || esp_efuse_mac_get_default(mac) != ESP_OK) {
            puts("NVF-COMMISSION-ERROR erase-enrollment requires the MCU MAC and CONFIRM");
            return;
        }
        esp_err_t err = netcfg_erase_enrollment(mac, argument);
        if (err == ESP_ERR_INVALID_ARG) {
            puts("NVF-COMMISSION-ERROR erase-enrollment target or confirmation mismatch");
            return;
        }
        answer("erase-enrollment", err, "erasure not confirmed, check after restart");
        if (err == ESP_OK) {
            vTaskDelay(pdMS_TO_TICKS(250));
            esp_restart();
        }
    }
    else if (!strcmp(command, "serial")) unit_serial(argument);
    else if ((!strcmp(command, "csr") && !argument) || (!strcmp(command, "credentials") && argument)) {
        observer_board_identity_t board = {0};
        observer_board_identity(&board);
        if (!board.board_valid || !board.atecc_valid) {
            puts("NVF-COMMISSION-ERROR live board ID or ATECC unavailable");
            return;
        }
        char station[NVF_BOARD_OBSERVER_SIZE];
        nvf_commission_observer_id(board.board_uid, station);
        if (argument) {
            puts(observer_tls_install(station, argument) ? "NVF-COMMISSION-OK credentials" :
                "NVF-COMMISSION-ERROR invalid client credentials or storage unavailable");
        } else {
            char *pem = malloc(1024);
            if (pem && observer_tls_csr(station, pem, 1024)) printf("NVF-COMMISSION-CSR\n%s", pem);
            else puts("NVF-COMMISSION-ERROR slot-0 CSR unavailable");
            free(pem);
        }
    }
    else if (!strcmp(command, "keygen") && !argument) keygen();
    else if (!strcmp(command, "seal") && !argument) { esp_err_t err = nvf_mcu_identity_seal(&reason); answer("seal", err, reason); }
    else if (!strcmp(command, "install") && argument) install(argument);
    else if (!strcmp(command, "restore") && argument) restore(argument);
    else puts("NVF-COMMISSION-ERROR usage: commission report | serial [FACTORY-SERIAL] | csr | credentials <DER-base64> [<DER-base64>] | keygen | install <record> | restore <context> <key> | seal");
}

static void console_task(void *arg)
{
    (void)arg;
    char *line = malloc(COMMISSION_LINE_MAX);
    if (!line) { ESP_LOGE(TAG, "no memory for the commissioning console"); vTaskDelete(NULL); return; }
    size_t used = 0;
    bool overflow = false;
    for (;;) {
        char c;
        if (usb_serial_jtag_read_bytes(&c, 1, portMAX_DELAY) != 1) continue;
        if (c != '\n' && c != '\r') {
            if (used + 1 < COMMISSION_LINE_MAX) line[used++] = c;
            else overflow = true;
            continue;
        }
        line[used] = 0;
        if (overflow || memchr(line, 0, used)) puts("NVF-COMMISSION-ERROR invalid line");
        else if (used) run(line);
        mbedtls_platform_zeroize(line, used);
        used = 0; overflow = false;
    }
}

void commission_console_start(commission_label_mode_t mode, const char *boot_id)
{
    console_boot_id = boot_id;
    label_mode = mode;
    if (!usb_serial_jtag_is_driver_installed()) {
        // The driver gives blocking reads. Console output moves onto it as well, which keeps
        // logging non-blocking when no USB host is attached (it drops instead of waiting).
        usb_serial_jtag_driver_config_t config = USB_SERIAL_JTAG_DRIVER_CONFIG_DEFAULT();
        config.rx_buffer_size = COMMISSION_LINE_MAX;
        esp_err_t err = usb_serial_jtag_driver_install(&config);
        if (err != ESP_OK) { ESP_LOGW(TAG, "USB console driver unavailable (%s); no commissioning commands", esp_err_to_name(err)); return; }
        usb_serial_jtag_vfs_use_driver();
    }
    if (xTaskCreate(console_task, "commission", 8192, NULL, 1, NULL) != pdPASS)
        ESP_LOGW(TAG, "could not start the commissioning console");
}
#else
void commission_console_start(commission_label_mode_t mode, const char *boot_id) { (void)mode; (void)boot_id; }
#endif
