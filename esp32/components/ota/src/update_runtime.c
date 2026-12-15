#include "update_memory.h"
#include "sdkconfig.h"
#include "nvf_board.h"
#include "update_runtime.h"
#include "update_api.h"
#if CONFIG_NVF_OTA
#include "ota_download.h"
#include <stdatomic.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <stdio.h>
#include <time.h>
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "freertos/queue.h"
#include "update_discard.h"
#include "freertos/semphr.h"
#include "ota_https.h"
#include "esp_efuse.h"
#include "esp_flash_encrypt.h"
#include "esp_http_client.h"
#include "esp_log.h"
#include "esp_ota_ops.h"
#include "esp_random.h"
#include "esp_rom_crc.h"
#include "esp_secure_boot.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "esp32s3/rom/secure_boot.h"
#include "esp32s3/rom/rsa_pss.h"
#include "mbedtls/pk.h"
#include "psa/crypto.h"
#include "nvs_flash.h"
#include "nvs.h"
#include "spool.h"
#include "journal.h"

#ifndef CONFIG_NVF_UPDATE_TEST_KEYS
#define CONFIG_NVF_UPDATE_TEST_KEYS 0
#endif
#ifndef CONFIG_NVF_UPDATE_PROFILE_OPEN
#define CONFIG_NVF_UPDATE_PROFILE_OPEN 0
#endif
#ifndef NVF_BUILD_NUMBER
#define NVF_BUILD_NUMBER 1
#endif
static const char *TAG="update";
extern const char nvf_update_root[];
extern const size_t nvf_update_root_length;
#if CONFIG_NVF_UPDATE_PROFILE_COMMON
static unsigned chip_profile(void) {
    return nvf_update_chip_profile(esp_secure_boot_enabled(),esp_efuse_is_flash_encryption_enabled(),
                                   esp_get_flash_encryption_mode()==ESP_FLASH_ENC_MODE_RELEASE);
}
#endif
unsigned nvf_update_profile(void) {
#if CONFIG_NVF_UPDATE_PROFILE_COMMON
    return chip_profile();
#elif CONFIG_NVF_UPDATE_TEST_KEYS
    return UP_PROFILE_TEST;
#elif CONFIG_NVF_UPDATE_PROFILE_OPEN
    return UP_PROFILE_OPEN;
#else
    return UP_PROFILE_TRUSTED;
#endif
}

#if CONFIG_NVF_UPDATE_PROFILE_COMMON || CONFIG_NVS_ENCRYPTION
static esp_err_t init_encrypted_store(const char *label) {
    const esp_partition_t *keys=esp_partition_find_first(ESP_PARTITION_TYPE_DATA,ESP_PARTITION_SUBTYPE_DATA_NVS_KEYS,NULL);
    if(!keys || !keys->encrypted)return ESP_ERR_INVALID_STATE;
    nvs_sec_cfg_t cfg;
    esp_err_t err=nvs_flash_read_security_cfg(keys,&cfg);
    if(err==ESP_OK)err=nvs_flash_secure_init_partition(label,&cfg);
    memset(&cfg,0,sizeof cfg);
    return err;
}
#endif

#define REPO_URL "https://%s%s"
#if CONFIG_NVF_UPDATE_TEST_KEYS
#define UPDATE_STATE_KEY "state_v1"
#else
#define UPDATE_STATE_KEY "state_field_v1"
#endif
typedef struct {
    uint32_t magic,version;
    nvf_update_status_t status;
    nvf_tuf_trust_t trust;
    uint32_t staged_address;
    bool command_pending;
    uint32_t crc;
} update_record;
_Static_assert(sizeof(update_record)*4<128*1024,"NVS transaction and metadata exceed update partition budget");
typedef struct {unsigned action,mode,channel,epoch;uint64_t release,discard_id;bool collector,strict_install;nvf_update_command_t command;} job;
static update_record record;
static nvf_update_status_t view;
static nvf_update_hooks_t hooks;
static unsigned hardware_profile;
static SemaphoreHandle_t view_lock;
static QueueHandle_t jobs;
static atomic_bool confirmed,busy;
static atomic_uint cancel_epoch;
static uint64_t admitted_command; // Protected by view_lock, including queued IDs.
static unsigned operation_epoch;
static discard_transaction attended;
static bool is_cancelled(void){return atomic_load(&cancel_epoch)!=operation_epoch;}
static nvs_handle_t storage;
static bool storage_ready;
// Only the update worker selects a host or verifies metadata and artifacts.
static char checked_host[NVF_UPDATE_HOST_CAP];
static bool public_repository;
static nvf_update_notice_t notice;
// The board's trusted UTC (nvf_update_time_reference), under its own spinlock because the
// board task feeds it before this component starts and clock_now runs under view_lock.
static portMUX_TYPE reference_lock=portMUX_INITIALIZER_UNLOCKED;
static uint64_t reference_utc;
static int64_t reference_uptime_ms;
#define REFERENCE_MAX_AGE_MS (24*60*60*1000)
void nvf_update_time_reference(uint64_t utc,int64_t uptime_ms) {
    if(!utc)return;
    taskENTER_CRITICAL(&reference_lock);reference_utc=utc;reference_uptime_ms=uptime_ms;taskEXIT_CRITICAL(&reference_lock);
}
// Metadata time and scheduling share one clock: the board's GNSS/RTC reference projected by
// uptime while it is fresh, otherwise the system clock that SNTP sets. *trusted says which.
static uint64_t clock_source(bool *trusted) {
    taskENTER_CRITICAL(&reference_lock);uint64_t utc=reference_utc;int64_t sampled=reference_uptime_ms;taskEXIT_CRITICAL(&reference_lock);
    int64_t uptime=esp_timer_get_time()/1000;
    if(utc && uptime>=sampled && uptime-sampled<=REFERENCE_MAX_AGE_MS){if(trusted)*trusted=true;return utc+(uint64_t)(uptime-sampled)/1000;}
    if(trusted)*trusted=false;
    time_t t=time(NULL);return t>0?(uint64_t)t:0;
}
static uint64_t clock_now(void){return clock_source(NULL);}
static void publish(void) {
    xSemaphoreTake(view_lock,portMAX_DELAY);view=record.status;xSemaphoreGive(view_lock);
}
static bool persist(void) {
    record.crc=esp_rom_crc32_le(0,(const uint8_t*)&record,offsetof(update_record,crc));
    bool ok=storage_ready && nvs_set_blob(storage,UPDATE_STATE_KEY,&record,sizeof record)==ESP_OK && nvs_commit(storage)==ESP_OK;
    if(!ok){record.status.error=UP_STORAGE;record.status.state=UP_FAILED;record.status.mode=UP_MANUAL;}
    publish();return ok;
}
static bool save_trust(void *context,const nvf_tuf_trust_t *trust){(void)context;record.trust=*trust;return persist();}
// Writers hold the update claim. The local status endpoint may read concurrently.
static bool save_notice(nvf_update_notice_t next) {
    if(nvs_set_blob(storage,"notice_v1",&next,sizeof next)!=ESP_OK || nvs_commit(storage)!=ESP_OK)return false;
    xSemaphoreTake(view_lock,portMAX_DELAY);notice=next;xSemaphoreGive(view_lock);
    return true;
}
uint64_t nvf_update_install_after(void) {
    if(!view_lock)return 0;
    xSemaphoreTake(view_lock,portMAX_DELAY);uint64_t due=notice.install_after;xSemaphoreGive(view_lock);
    return due;
}
bool nvf_update_postpone(void) {
    if(!jobs || !nvf_update_claim())return false;
    uint64_t now=clock_now();
    nvf_update_notice_t next=notice;
    if(next.install_after<now+86400)next.install_after=now+86400;
    bool ok=now>=1704067200 && save_notice(next);
    nvf_update_release();return ok;
}
static bool sha256(const void *data, size_t size, uint8_t out[32])
{
    size_t written;
    return psa_hash_compute(PSA_ALG_SHA_256, data, size, out, 32, &written) == PSA_SUCCESS;
}

static bool parse_p256(mbedtls_pk_context *key, const char *pem)
{
    return mbedtls_pk_parse_public_key(key, (const uint8_t *)pem, strlen(pem) + 1) == 0 &&
           mbedtls_pk_get_key_type(key) == PSA_KEY_TYPE_ECC_PUBLIC_KEY(PSA_ECC_FAMILY_SECP_R1) &&
           mbedtls_pk_get_bitlen(key) == 256;
}

static bool public_key(const char *pem)
{
    mbedtls_pk_context key;
    mbedtls_pk_init(&key);
    bool ok = parse_p256(&key, pem);
    mbedtls_pk_free(&key);
    return ok;
}

static bool verify(const char *pem, const uint8_t *sig, size_t n, const void *data, size_t length)
{
    uint8_t hash[32];
    mbedtls_pk_context key;
    mbedtls_pk_init(&key);
    bool ok = parse_p256(&key, pem) &&
              sha256(data, length, hash) &&
              mbedtls_pk_verify(&key, MBEDTLS_MD_SHA256, hash, sizeof hash, sig, n) == 0;
    mbedtls_pk_free(&key);
    return ok;
}

static int fetch(void *context,const char *path,size_t limit,char **bytes,size_t *length) {
    (void)context;
    char url[384];if(snprintf(url,sizeof url,REPO_URL "%s",checked_host,nvf_update_catalog_path(hooks.device.profile),path)>=(int)sizeof url)return UP_META_INVALID;
    nvf_ota_https_t connection={0};
    esp_err_t opened=nvf_ota_https_open(&connection,url,2048);
    if(opened!=ESP_OK)return opened==ESP_ERR_NO_MEM ? UP_STORAGE : UP_NETWORK;
    esp_http_client_handle_t client=connection.client;
    int err=UP_NETWORK;char *data=NULL;size_t received=0;int64_t deadline=esp_timer_get_time()+30000000;
    int64_t size=connection.length;int status=esp_http_client_get_status_code(client);
    if(status==404){err=UP_NOT_FOUND;goto done;}
    if(status!=200 || size<=0 || size>(int64_t)limit || esp_http_client_is_chunked_response(client))goto done;
    if(connection.encoded)goto done;
    data=nvf_update_alloc((size_t)size+1);if(!data){err=UP_STORAGE;goto done;}
    while(received<(size_t)size) {
        if(is_cancelled()||esp_timer_get_time()>deadline)goto done;
        int got=esp_http_client_read(client,data+received,(size_t)size-received);if(got<=0)goto done;received+=got;
        vTaskDelay(1);
    }
    if(!esp_http_client_is_complete_data_received(client))goto done;
    data[received]=0;*bytes=data;*length=received;data=NULL;err=UP_OK;
done:
    free(data);nvf_ota_https_close(&connection);return err;
}
static const nvf_tuf_io_t io={.fetch=fetch,.sha256=sha256,.public_key=public_key,.verify=verify,.save=save_trust};
static void forget_staged(void) {
    memset(&record.status.staged,0,sizeof record.status.staged);record.staged_address=0;record.status.received=0;
}
// Recording a failure never changes the update mode. A storage error raised during a check or
// a download is an allocation that failed under memory pressure and is retried like any other;
// only an update record that cannot be written (persist) and boot data that cannot be written
// (install) leave automatic attempts off, because those need the flash looked at.
static void failure(unsigned error,bool retry) {
    record.status.error=error;record.status.error_time=clock_now();
    if(record.status.staged.sequence)record.status.state=UP_STAGED;
    else record.status.state=UP_FAILED;
    if(retry)record.status.next_check=nvf_update_retry_after_error(record.status.error_time,record.status.retry++,esp_random(),error);
    journal_event(JOURNAL_OTA_FAILED,error);persist();
    ESP_LOGW(TAG,"%s",nvf_update_error_name(error));
}
// What a failed download says about its cause. Only bytes that arrived and were wrong are an
// artifact fault. A flash or boot-data error is storage, and a refused, slow, interrupted or
// abandoned transfer is the network.
static unsigned stage_error(esp_err_t err) {
    if(err==ESP_ERR_INVALID_CRC || err==ESP_ERR_INVALID_VERSION || err==ESP_ERR_OTA_VALIDATE_FAILED)return UP_ARTIFACT;
    if(err==ESP_ERR_NO_MEM || (err>=ESP_ERR_FLASH_BASE && err<ESP_ERR_FLASH_BASE+0x100) ||
       (err>ESP_ERR_OTA_BASE && err<ESP_ERR_OTA_BASE+0x100))return UP_STORAGE;
    return UP_NETWORK;
}
static bool check(void) {
    if(!hooks.online || !hooks.online()){failure(UP_NETWORK,true);return false;}
    record.status.state=UP_CHECKING;record.status.error=UP_OK;publish();
    nvf_update_device_t device=hooks.device;device.now=clock_source(&device.now_trusted);device.running_sequence=record.status.running;
    nvf_update_release_t release;
    if(nvf_update_get_mirror(checked_host,sizeof checked_host)!=ESP_OK){failure(UP_STORAGE,true);return false;}
    public_repository=!checked_host[0];
    unsigned first=esp_random() & 1u;
    if(public_repository)strcpy(checked_host,nvf_ota_public_hosts[first]);
    int err=nvf_tuf_refresh(&record.trust,record.status.channel,&device,&release,&io);
    // A transport success with stale/corrupt content also gets a second origin.
    // Its metadata must independently pass the complete trust chain.
    if(public_repository && err && err/1000!=3 && err!=UP_STORAGE && !is_cancelled()) {
        strcpy(checked_host,nvf_ota_public_hosts[1u-first]);
        err=nvf_tuf_refresh(&record.trust,record.status.channel,&device,&release,&io);
    }
    // Each metadata fetch runs the authenticated TLS handshake on this task.
    static bool stack_logged;
    if(!stack_logged){stack_logged=true;ESP_LOGI(TAG,"update stack minimum free=%u bytes after the first catalog check",(unsigned)uxTaskGetStackHighWaterMark(NULL));}
    if(err){
        if(err/1000==3){
            // A stable eligibility verdict (cohort, hardware, compatibility) is an answer from a
            // completed check, not a failure to retry: record it and keep the weekly slot.
            record.status.available=release;memset(&record.status.staged,0,sizeof record.status.staged);
            record.staged_address=0;record.status.received=0;record.status.last_check=device.now;record.status.retry=0;
            record.status.next_check=nvf_update_settle(record.status.next_check,device.now,device.board_uid,record.status.channel,esp_random(),&io);
            failure(err,false);return false;
        }
        failure(err,true);return false;
    }
    if(record.status.available.sequence!=release.sequence)record.status.received=0;
    record.status.available=release;record.status.last_check=device.now;record.status.retry=0;
    if(release.sequence && release.sequence==record.status.failed){
        // The rolled-back release is still the channel's choice: nothing to do until the
        // channel changes, so wait for the weekly slot rather than re-checking every pass.
        record.status.next_check=nvf_update_settle(record.status.next_check,device.now,device.board_uid,record.status.channel,esp_random(),&io);
        failure(UP_TRIAL_FAILED,false);return false;
    }
    record.status.error=UP_OK;record.status.next_check=nvf_update_weekly(device.now,device.board_uid,record.status.channel,esp_random(),&io);
    if(release.sequence>record.status.running && release.sequence!=notice.release &&
       !save_notice(nvf_update_notice_for(notice,release.sequence,record.status.channel,device.now))){
        failure(UP_STORAGE,true);return false;
    }
    if(record.status.staged.sequence && (record.status.staged.sequence!=release.sequence ||
       memcmp(record.status.staged.hash,release.hash,32))) {
        memset(&record.status.staged,0,sizeof record.status.staged);record.staged_address=0;record.status.received=0;
    }
    if(record.status.staged.sequence)record.status.staged=release;
    record.status.state=record.status.staged.sequence?UP_STAGED:release.sequence>record.status.running?UP_AVAILABLE:UP_IDLE;
    return persist();
}
static bool progress(size_t received,size_t total,void *context) {
    (void)context;(void)total;record.status.received=received;publish();
    if(is_cancelled())return false;
    size_t used,capacity;bool psram;
    spool_memory_stats(&used,&capacity,&psram);
    int64_t deadline=esp_timer_get_time()+30000000;
    // Waiting lets a collector session drain the spool. Without one the spool stays full
    // however long the transfer waits, and a release that lost its collector session is
    // replaced by exactly this download, so the transfer goes on.
    while(capacity && used>capacity*3/4 && hooks.durable_link && hooks.durable_link()) {
        if(is_cancelled() || esp_timer_get_time()>=deadline)return false;
        vTaskDelay(pdMS_TO_TICKS(100));spool_memory_stats(&used,&capacity,&psram);
    }
    vTaskDelay(1);return !is_cancelled();
}
static bool partition_hash(const esp_partition_t *slot,size_t length,uint8_t out[32]) {
    uint8_t buffer[1024];psa_hash_operation_t hash = PSA_HASH_OPERATION_INIT;
    size_t written;
    bool ok=psa_hash_setup(&hash, PSA_ALG_SHA_256)==0;
    for(size_t offset=0;ok && offset<length;offset+=sizeof buffer) {
        size_t n=length-offset<sizeof buffer?length-offset:sizeof buffer;
        ok=esp_partition_read(slot,offset,buffer,n)==ESP_OK && psa_hash_update(&hash,buffer,n)==0;
        if(is_cancelled())ok=false;
        vTaskDelay(1);
    }
    if(ok)ok=psa_hash_finish(&hash, out, 32, &written)==0;
    psa_hash_abort(&hash);return ok;
}
static unsigned stored_artifact_error(const esp_partition_t *slot,const nvf_update_release_t *release) {
    if(!slot)return UP_STORAGE;
    if(release->length<8192 || release->length%4096 || release->length>slot->size)return UP_ARTIFACT;
    uint8_t actual[32];
    if(!partition_hash(slot,release->length,actual) || memcmp(actual,release->hash,sizeof actual))
        return UP_STORAGE;
    return UP_OK;
}
static unsigned verify_stored_release(const esp_partition_t *slot,const nvf_update_release_t *release) {
    unsigned error=stored_artifact_error(slot,release);
    if(error!=UP_OK)return error;
    uint32_t padded=(uint32_t)release->length-4096;uint8_t image_hash[32];
    if(!partition_hash(slot,padded,image_hash))return UP_STORAGE;
    ets_secure_boot_sig_block_t *block=nvf_update_alloc(sizeof *block);if(!block)return UP_STORAGE;
    error=UP_ARTIFACT;
    for(unsigned i=0;i<3;i++) {
        if(esp_partition_read(slot,padded+i*sizeof *block,block,sizeof *block)!=ESP_OK){error=UP_STORAGE;break;}
        uint8_t key_hash[32],verified[32];
        if(block->magic_byte!=0xe7 || block->version!=2 ||
           esp_rom_crc32_le(0,(uint8_t*)block,offsetof(ets_secure_boot_sig_block_t,block_crc))!=block->block_crc ||
           memcmp(block->image_digest,image_hash,32)||!sha256(&block->key,sizeof block->key,key_hash)||memcmp(key_hash,release->boot_key,32))continue;
        if(ets_rsa_pss_verify(&block->key,block->signature,image_hash,verified)){error=UP_OK;break;}
    }
    free(block);return error;
}
static bool stage(uint64_t sequence) {
    unsigned attempt=record.status.retry;
    if(!check())return false;
    if(record.status.staged.sequence && (!sequence || record.status.staged.sequence==sequence))return true;
    nvf_update_release_t *release=&record.status.available;
    if(!sequence && (!release->sequence || release->sequence<=record.status.running))return true;
    if(!release->sequence || release->sequence<=record.status.running || (sequence && sequence!=release->sequence)){failure(UP_INELIGIBLE,false);return false;}
    nvf_ota_request_t request = {.expected_length = release->length};
    char hex[65];nvf_ota_hex(release->hash,32,hex);
    const char *name=strrchr(release->artifact,'/');if(!name){failure(UP_META_INVALID,false);return false;}
    int n=snprintf(request.url,sizeof request.url,REPO_URL "targets/%.*s/%s.%s",checked_host,nvf_update_catalog_path(hooks.device.profile),(int)(name-release->artifact),release->artifact,hex,name+1);
    if(n<0 || n>=(int)sizeof request.url){failure(UP_META_INVALID,false);return false;}
    memcpy(request.hash,release->hash,32);record.status.state=UP_DOWNLOADING;record.status.received=0;
    if(!persist())return false;
    esp_err_t err=nvf_ota_stage(&request,public_repository,progress,NULL);
    if(is_cancelled()){record.status.state=UP_IDLE;record.status.received=0;persist();return false;}
    const esp_partition_t *slot=esp_ota_get_next_update_partition(NULL);
    if(err!=ESP_OK){
        unsigned reason=stage_error(err);
        // ESP-IDF validates flash after the received stream has passed SHA-256.
        if(err==ESP_ERR_OTA_VALIDATE_FAILED && stored_artifact_error(slot,release)==UP_STORAGE)reason=UP_STORAGE;
        record.status.retry=attempt;failure(reason,true);return false;
    }
    unsigned verify_error=verify_stored_release(slot,release);
    if(is_cancelled()){record.status.state=UP_IDLE;record.status.received=0;persist();return false;}
    if(verify_error!=UP_OK){record.status.retry=attempt;failure(verify_error,verify_error==UP_STORAGE);return false;}
    record.status.staged=*release;record.staged_address=slot->address;record.status.state=UP_STAGED;
    journal_event(JOURNAL_OTA_READY,0);return persist();
}
static void report_quiescing(void) {
    record.status.state=UP_QUIESCING;publish();
}
static bool discard_live(uint64_t id) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    bool active=discard_active(&attended,id,esp_timer_get_time());
    xSemaphoreGive(view_lock);
    return active;
}
static bool confirm_depth(uint64_t id,uint32_t count) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    bool offered=discard_offer(&attended,id,esp_timer_get_time(),count);
    xSemaphoreGive(view_lock);
    while(offered && !is_cancelled() && discard_live(id)) {
        xSemaphoreTake(view_lock,portMAX_DELAY);
        bool delivered=discard_consume(&attended,id,esp_timer_get_time());
        xSemaphoreGive(view_lock);
        if(delivered)return true;
        vTaskDelay(1);
    }
    return false;
}
static bool install(uint64_t sequence,uint64_t discard_id,bool automatic) {
    bool discard=discard_id!=0;
    if(discard && !discard_live(discard_id))return false;
    if(!record.status.staged.sequence || (sequence && sequence!=record.status.staged.sequence)){failure(UP_INELIGIBLE,false);return false;}
    // A staged release the running application has since caught up with (a newer build
    // flashed over USB, say) is never installed: that would be a downgrade.
    if(record.status.staged.sequence<=record.status.running){forget_staged();failure(UP_INELIGIBLE,false);return false;}
    nvf_update_release_t saved=record.status.staged;
    if(automatic && notice.release!=saved.sequence &&
       !save_notice(nvf_update_notice_for(notice,saved.sequence,record.status.channel,clock_now()))){
        failure(UP_STORAGE,true);return false;
    }
    if(automatic && clock_now()<notice.install_after)return false;
    // An automatic retry held by a safety gate re-uses the persisted verdict while no check is
    // due and the staged release is still the channel's verified choice; the partition
    // signature is re-verified locally below either way. Operator installs always refresh.
    bool fresh=(automatic && nvf_update_staged_current(&record.status,clock_now())) || check();
    if(!fresh && (automatic || !nvf_update_offline_install_allowed(&record.status,&record.trust)))return false;
    if(fresh && (!record.status.staged.sequence || record.status.available.sequence!=saved.sequence)){failure(UP_INELIGIBLE,false);return false;}
    if(is_cancelled())return false;
    const esp_partition_t *slot=esp_ota_get_next_update_partition(NULL);
    // The slot no longer holds the verified image (a direct service image was written over
    // it, or the flash changed): forget the record, so the retry downloads the release again
    // and does not find it staged and fail here for good.
    unsigned verify_error=slot && slot->address==record.staged_address ? verify_stored_release(slot,&saved) : UP_STORAGE;
    if(is_cancelled())return false;
    if(verify_error!=UP_OK){forget_staged();failure(verify_error,true);return false;}
    record.status.state=UP_WAITING_SAFE;publish();
    if(!discard && (!hooks.durable_link || !hooks.durable_link())){failure(UP_DURABILITY,false);record.status.state=UP_WAITING_SAFE;persist();return false;}
    if(discard && !discard_live(discard_id))return false;
    if(!nvf_update_pause_for_reboot(&hooks,discard,is_cancelled,report_quiescing)){
        failure(UP_ACK_TIMEOUT,false);record.status.state=UP_WAITING_SAFE;persist();return false;
    }
    if(discard) {
        size_t depth=0;
        spool_stats(NULL,NULL,&depth);
        if(!nvf_update_confirm_discard(&hooks,discard_id,depth,confirm_depth,is_cancelled)){
            failure(UP_ACK_TIMEOUT,false);
            return false;
        }
        record.status.discarded=depth;
    }
    if(is_cancelled()){hooks.resume();return false;}
    record.status.state=UP_REBOOT_PENDING;record.command_pending=false;
    if(!persist()){hooks.resume();return false;}
    esp_err_t selected=esp_ota_set_boot_partition(slot);
    if(selected!=ESP_OK) {
        hooks.resume();
        // The image verified a moment ago, so any other refusal is the boot data itself.
        if(selected!=ESP_ERR_OTA_VALIDATE_FAILED)record.status.mode=UP_MANUAL;
        failure(selected==ESP_ERR_OTA_VALIDATE_FAILED?UP_ARTIFACT:UP_STORAGE,false);return false;
    }
    ESP_LOGW(TAG,"installing release %llu; explicitly discarded records=%lu",(unsigned long long)saved.sequence,(unsigned long)record.status.discarded);
    vTaskDelay(pdMS_TO_TICKS(250));esp_restart();return true;
}
static void do_job(job *j) {
    if(!atomic_load(&confirmed) || !nvf_update_claim()){
        // Not ready: the job goes back for a later pass. The queue holds four, so a push-back
        // can fail and lose an accepted request; that must be visible, not silent.
        if(xQueueSend(jobs,j,0)!=pdTRUE) {
            if(j->discard_id)nvf_update_discard_response(j->discard_id,false);
            ESP_LOGE(TAG,"update job dropped: queue full while %s (action=%u mode=%u collector=%d command=%llu release=%llu)",
                     atomic_load(&confirmed)?"busy":"unconfirmed",j->action,j->mode,(int)j->collector,
                     (unsigned long long)j->command.id,(unsigned long long)j->release);
        }
        vTaskDelay(pdMS_TO_TICKS(250));return;
    }
    operation_epoch=j->epoch;
    if(is_cancelled() && j->action!=UP_CANCEL && (!j->collector || j->command.action!=UP_CANCEL))goto finished;
    if(j->collector) {
        int accepted=nvf_update_accept_command(&record.status,&j->command,clock_now());
        if(accepted<=0){publish();goto finished;}
        record.command_pending=true;if(!persist())goto finished;
        j->action=j->command.action;j->release=j->command.release;
        if(j->command.hint){record.status.next_check=clock_now()+esp_random()%1801;record.command_pending=false;persist();goto finished;}
        if((j->action==UP_STAGE || j->action==UP_APPLY) && j->command.generation!=record.status.available.generation) {
            if(!check() || j->command.generation!=record.status.available.generation){record.command_pending=false;failure(UP_INELIGIBLE,false);goto finished;}
        }
    }
    if(j->mode) {
        record.status.mode=j->mode;record.status.channel=j->channel;record.status.next_check=clock_now()+300+esp_random()%1501;
        memset(&record.status.staged,0,sizeof record.status.staged);record.staged_address=0;record.status.received=0;record.status.state=UP_IDLE;persist();
    } else switch(j->action) {
    case UP_CHECK:check();break;
    case UP_STAGE:stage(j->release);break;
    case UP_APPLY:install(j->release,j->discard_id,j->collector||j->strict_install);break;
    case UP_CANCEL:
        if(!j->release || j->release==record.status.staged.sequence || j->release==record.status.available.sequence) {
            memset(&record.status.staged,0,sizeof record.status.staged);record.staged_address=0;record.status.received=0;record.status.state=UP_IDLE;persist();
        }
        break;
    default:break;
    }
    record.command_pending=false;persist();
finished:
    if(j->discard_id)nvf_update_discard_response(j->discard_id,false);
    nvf_update_release();
}
static void worker(void *unused) {
    (void)unused;
    if(record.command_pending) {
        job j={.strict_install=true,.action=record.status.command.action,.release=record.status.command.release,.epoch=atomic_load(&cancel_epoch)};
        // Revalidate the accepted generation after reboot, without accepting its
        // ID a second time. Expired requests have no delayed side effects.
        if(record.status.command.expires>clock_now() && !record.status.command.hint &&
           (j.action==UP_CHECK || j.action==UP_CANCEL || record.status.command.generation==record.status.available.generation))do_job(&j);
        else {record.command_pending=false;persist();}
    }
    // Safety-gate retries back off per staged release: 5 minutes, then the retry ladder.
    uint64_t next_install=0,attempted_release=0;unsigned install_attempts=0;
    for(;;) {
        job j;
        if(xQueueReceive(jobs,&j,pdMS_TO_TICKS(1000))==pdTRUE){do_job(&j);continue;}
        if(atomic_load(&confirmed) && record.status.state==UP_TRIAL_BOOT) {
            record.status.state=UP_CONFIRMED;record.status.running=NVF_BUILD_NUMBER;record.status.staged.sequence=0;record.staged_address=0;persist();
        }
        if(!atomic_load(&confirmed) || !hooks.online || !hooks.online() || record.status.mode==UP_MANUAL || clock_now()<1704067200)continue;
        // A slot beyond the schedule's horizon was written under a different clock; left alone
        // it would hold every automatic check until that date.
        if(!record.status.next_check || !nvf_update_schedule_plausible(record.status.next_check,clock_now())){record.status.next_check=clock_now()+300+esp_random()%1501;persist();}
        if(clock_now()>=record.status.next_check && nvf_update_claim()) {
            operation_epoch=atomic_load(&cancel_epoch);
            stage(0);
            nvf_update_release();
        }
        if(record.status.mode==UP_INSTALL && record.status.staged.sequence && clock_now()>=next_install &&
           clock_now()>=nvf_update_install_after() && nvf_update_claim()) {
            operation_epoch=atomic_load(&cancel_epoch);
            if(record.status.staged.sequence!=attempted_release){attempted_release=record.status.staged.sequence;install_attempts=0;}
            install(record.status.staged.sequence,false,true);
            next_install=nvf_update_install_retry(clock_now(),install_attempts,esp_random());
            if(install_attempts<8)install_attempts++; // the ladder is flat past the third attempt
            if(record.status.retry && record.status.next_check>next_install)next_install=record.status.next_check;
            nvf_update_release();
        }
    }
}
bool nvf_update_station_id(char station[NVF_BOARD_OBSERVER_SIZE])
{
    return hooks.device.hardware_known && nvf_uid_observer(hooks.device.board_uid, station);
}

esp_err_t nvf_update_start(const nvf_update_hooks_t *config) {
    hardware_profile=nvf_update_profile();
    hooks=*config;hooks.device.profile=nvf_update_catalog(hardware_profile);hooks.device.board_family=nvf_board_device_family();
    view_lock=xSemaphoreCreateMutex();if(!view_lock)return ESP_ERR_NO_MEM;
    record.magic=0x3150554e;record.version=1;record.status.mode=UP_MANUAL;record.status.running=NVF_BUILD_NUMBER;
    const esp_partition_t *partition=esp_partition_find_first(ESP_PARTITION_TYPE_DATA,ESP_PARTITION_SUBTYPE_DATA_NVS,"update_meta");
    bool layout=CONFIG_PARTITION_TABLE_OFFSET==0x10000 && partition && partition->address==0xc20000 && partition->size==0x20000;
    hooks.device.layout=layout?3:1;record.status.layout=hooks.device.layout;
    uint8_t security=layout?16:0;
    if(esp_secure_boot_enabled())security|=1;
    if(esp_get_flash_encryption_mode()==ESP_FLASH_ENC_MODE_RELEASE)security|=2;
    esp_err_t err=ESP_ERR_NOT_FOUND;
    if(layout) {
#if CONFIG_NVF_UPDATE_PROFILE_COMMON
        if(hardware_profile==UP_PROFILE_TRUSTED) {
            err=init_encrypted_store("update_meta");if(err==ESP_OK)security|=12;
        } else if(hardware_profile==UP_PROFILE_OPEN)err=nvs_flash_init_partition("update_meta");
#elif CONFIG_NVS_ENCRYPTION
        err=init_encrypted_store("update_meta");if(err==ESP_OK)security|=12;
#else
        err=nvs_flash_init_partition("update_meta");
#endif
        if(err==ESP_OK)err=nvs_open_from_partition("update_meta","updater",NVS_READWRITE,&storage);
    }
    if(err!=ESP_OK){record.status.error=UP_STORAGE;publish();return err;}
    storage_ready=true;size_t size=sizeof record;update_record *saved=nvf_update_alloc(sizeof record);
    if(!saved)return ESP_ERR_NO_MEM;
    err=nvs_get_blob(storage,UPDATE_STATE_KEY,saved,&size);
    if(err==ESP_OK && size==sizeof record && saved->magic==record.magic && saved->version==1 &&
       saved->crc==esp_rom_crc32_le(0,(uint8_t*)saved,offsetof(update_record,crc)) && saved->status.mode>=UP_MANUAL && saved->status.mode<=UP_INSTALL && saved->status.channel<3 && saved->status.state<=UP_FAILED && saved->trust.root_length<=NVF_TUF_ROOT_CAP &&
       saved->status.available.length<=0x400000 && saved->status.staged.length<=0x400000)record=*saved;
    else if(err==ESP_ERR_NVS_NOT_FOUND)record.status.mode=nvf_update_initial_mode(hardware_profile,hooks.device.hardware_known);
    else {free(saved);storage_ready=false;record.status.error=UP_STORAGE;publish();return ESP_ERR_INVALID_STATE;}
    free(saved);record.status.security=security;record.status.layout=hooks.device.layout;record.status.running=NVF_BUILD_NUMBER;
    size=sizeof notice;
    err=nvs_get_blob(storage,"notice_v1",&notice,&size);
    if(err!=ESP_ERR_NVS_NOT_FOUND && (err!=ESP_OK || size!=sizeof notice)){
        storage_ready=false;record.status.mode=UP_MANUAL;record.status.error=UP_STORAGE;publish();return ESP_ERR_INVALID_STATE;
    }
    // Enforce the commissioned hardware state before reading the shared catalog.
    bool unlocked_profile=hardware_profile!=UP_PROFILE_TRUSTED;
    if((!unlocked_profile && security!=31) || (unlocked_profile && (security&3))){record.status.error=UP_TRUST_UNCONFIGURED;record.status.mode=UP_MANUAL;publish();return ESP_ERR_NOT_SUPPORTED;}
    if(!record.trust.root_length) {
        int result=nvf_tuf_initialize(&record.trust,nvf_update_root,nvf_update_root_length,hooks.device.profile,&io);
        if(result){record.status.error=result;publish();return ESP_ERR_INVALID_STATE;}
    }
    const esp_partition_t *running=esp_ota_get_running_partition();
    if(record.status.state==UP_REBOOT_PENDING || record.status.state==UP_TRIAL_BOOT) {
        record.command_pending=false;
        if(running && running->address==record.staged_address && record.status.staged.sequence==NVF_BUILD_NUMBER)record.status.state=UP_TRIAL_BOOT;
        else {
            const esp_partition_t *staged=esp_ota_get_next_update_partition(NULL);esp_ota_img_states_t state;
            bool rejected=staged && esp_ota_get_state_partition(staged,&state)==ESP_OK &&
                (state==ESP_OTA_IMG_INVALID || state==ESP_OTA_IMG_ABORTED);
            if(rejected){record.status.failed=record.status.staged.sequence;record.status.staged.sequence=0;record.staged_address=0;record.status.state=UP_ROLLED_BACK;record.status.error=UP_TRIAL_FAILED;}
            else record.status.state=UP_STAGED; // power stopped before boot selection
        }
    } else if(record.status.state==UP_DOWNLOADING) {
        // Metadata already set the next weekly check. A reboot during the image
        // transfer leaves a partial slot, so schedule a fresh check on reconnect.
        record.status.received=0;record.status.next_check=0;record.status.state=UP_IDLE;
    } else if(record.status.state==UP_CHECKING || record.status.state==UP_QUIESCING)record.status.state=UP_IDLE;
    if(!persist())return ESP_FAIL;
    admitted_command=record.status.last_command;
    jobs=xQueueCreate(4,sizeof(job));if(!jobs)return ESP_ERR_NO_MEM;
    if(xTaskCreate(worker,"update",16384,NULL,2,NULL)!=pdPASS){vQueueDelete(jobs);jobs=NULL;return ESP_ERR_NO_MEM;}
    return ESP_OK;
}
bool nvf_update_boot_ready(void) {
    // A trusted update must not confirm when its transactional state is unreadable.
    if(hardware_profile!=UP_PROFILE_TRUSTED || esp_secure_boot_enabled())return storage_ready && jobs && record.status.error!=UP_STORAGE;
    return true;
}
void nvf_update_confirmed(void){atomic_store(&confirmed,true);}
void nvf_update_status(nvf_update_status_t *out) {
    if(!view_lock){memset(out,0,sizeof *out);out->mode=UP_MANUAL;return;}
    xSemaphoreTake(view_lock,portMAX_DELAY);*out=view;xSemaphoreGive(view_lock);
}
bool nvf_update_request(unsigned action,uint64_t release,bool discard) {
    if(!jobs || action<UP_CHECK || action>UP_CANCEL || discard)return false;
    nvf_update_status_t current;nvf_update_status(&current);
    bool matching=!release || release==current.staged.sequence || release==current.available.sequence;
    if(action==UP_CANCEL && !matching)return false;
    job j={.action=action,.release=release,.epoch=atomic_load(&cancel_epoch)};
    if(xQueueSend(jobs,&j,0)!=pdTRUE)return false;
    if(action==UP_CANCEL)atomic_fetch_add(&cancel_epoch,1);
    return true;
}
bool nvf_update_policy(unsigned mode,unsigned channel) {
    if(!jobs || mode<UP_MANUAL || mode>UP_INSTALL || channel>2 || (mode!=UP_MANUAL && !hooks.device.hardware_known))return false;
    job j={.mode=mode,.channel=channel,.epoch=atomic_load(&cancel_epoch)};return xQueueSend(jobs,&j,0)==pdTRUE;
}
esp_err_t nvf_update_get_mirror(char *host,size_t capacity) {
    if(!storage_ready || !host || !capacity)return ESP_ERR_INVALID_STATE;
    esp_err_t err=nvs_get_str(storage,"mirror_host",host,&capacity);
    if(err==ESP_ERR_NVS_NOT_FOUND){host[0]=0;return ESP_OK;}
    if(err==ESP_OK && !nvf_update_valid_mirror(host))return ESP_ERR_INVALID_STATE;
    return err;
}
bool nvf_update_set_mirror(const char *host) {
    if(!jobs || !nvf_update_valid_mirror(host) || !nvf_update_claim())return false;
    bool ok=nvs_set_str(storage,"mirror_host",host)==ESP_OK && nvs_commit(storage)==ESP_OK;
    nvf_update_release();
    return ok;
}
void nvf_update_control(const uint8_t *bytes,size_t length) {
    if(!jobs)return;
    job j={.collector=true,.epoch=atomic_load(&cancel_epoch)};
    if(!nvf_update_decode_command(bytes,length,&j.command))return;
    xSemaphoreTake(view_lock,portMAX_DELAY);
    nvf_update_status_t current=view;
    bool matching=!j.command.release || j.command.release==current.staged.sequence || j.command.release==current.available.sequence;
    if(j.command.id>admitted_command && nvf_update_accept_command(&current,&j.command,clock_now())>0 && xQueueSend(jobs,&j,0)==pdTRUE) {
        admitted_command=j.command.id;
        if(j.command.action==UP_CANCEL && matching)atomic_fetch_add(&cancel_epoch,1);
    }
    xSemaphoreGive(view_lock);
}
bool nvf_update_wire(uint8_t out[140]){if(!view_lock)return false;nvf_update_status_t s;nvf_update_status(&s);nvf_update_encode_status(&s,hardware_profile,out);return true;}
bool nvf_update_busy(void){return atomic_load(&busy) || (jobs && uxQueueMessagesWaiting(jobs)>0);}
bool nvf_update_claim(void){bool expected=false;return atomic_compare_exchange_strong(&busy,&expected,true);}
void nvf_update_release(void){atomic_store(&busy,false);}
uint64_t nvf_update_discard_request(uint64_t release) {
    if(!jobs)return 0;
    xSemaphoreTake(view_lock,portMAX_DELAY);
    uint64_t id=discard_begin(&attended,esp_timer_get_time());
    xSemaphoreGive(view_lock);
    if(!id)return 0;
    job j={.action=UP_APPLY,.release=release,.discard_id=id,.epoch=atomic_load(&cancel_epoch)};
    if(xQueueSend(jobs,&j,0)==pdTRUE)return id;
    nvf_update_discard_response(id,false);
    return 0;
}
bool nvf_update_discard_result(uint64_t id,uint32_t *count) {
    while(discard_live(id)) {
        xSemaphoreTake(view_lock,portMAX_DELAY);
        bool ready=discard_take(&attended,id,esp_timer_get_time(),count);
        xSemaphoreGive(view_lock);
        if(ready)return true;
        vTaskDelay(1);
    }
    return false;
}
void nvf_update_discard_response(uint64_t id,bool sent) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    discard_reply(&attended,id,esp_timer_get_time(),sent);
    xSemaphoreGive(view_lock);
}
#else
bool nvf_update_station_id(char station[NVF_BOARD_OBSERVER_SIZE]){(void)station;return false;}
esp_err_t nvf_update_start(const nvf_update_hooks_t *h){(void)h;return ESP_ERR_NOT_SUPPORTED;}
void nvf_update_time_reference(uint64_t utc,int64_t uptime_ms){(void)utc;(void)uptime_ms;}
bool nvf_update_boot_ready(void){return true;}
void nvf_update_confirmed(void){}
void nvf_update_status(nvf_update_status_t *s){*s=(nvf_update_status_t){.mode=UP_MANUAL};}
bool nvf_update_request(unsigned a,uint64_t r,bool d){(void)a;(void)r;(void)d;return false;}
bool nvf_update_policy(unsigned m,unsigned c){(void)m;(void)c;return false;}
esp_err_t nvf_update_get_mirror(char *h,size_t n){(void)h;(void)n;return ESP_ERR_NOT_SUPPORTED;}
bool nvf_update_set_mirror(const char *h){(void)h;return false;}
uint64_t nvf_update_install_after(void){return 0;}
bool nvf_update_postpone(void){return false;}
void nvf_update_control(const uint8_t *b,size_t n){(void)b;(void)n;}
bool nvf_update_wire(uint8_t out[140]){(void)out;return false;}
unsigned nvf_update_profile(void){return UP_PROFILE_TRUSTED;}
bool nvf_update_busy(void){return false;}
bool nvf_update_claim(void){return false;}
void nvf_update_release(void){}
uint64_t nvf_update_discard_request(uint64_t r){(void)r;return 0;}
bool nvf_update_discard_result(uint64_t i,uint32_t *c){(void)i;(void)c;return false;}
void nvf_update_discard_response(uint64_t i,bool s){(void)i;(void)s;}
#endif

// Field applications use the NVS keys created by attended Trusted commissioning.
// An incomplete lock or unreadable key partition must never open plaintext NVS.
#include "nvs_flash.h"
esp_err_t nvf_update_init_default_nvs(void) {
#if CONFIG_NVF_UPDATE_PROFILE_COMMON && CONFIG_NVF_OTA
    switch(chip_profile()) {
    case UP_PROFILE_OPEN:return nvs_flash_init_partition("nvs");
    case UP_PROFILE_TRUSTED:return init_encrypted_store("nvs");
    default:return ESP_ERR_INVALID_STATE;
    }
#else
    return nvs_flash_init();
#endif
}
