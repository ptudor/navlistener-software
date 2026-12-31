#include "journal.h"
#include "journal_policy.h"
#include "sdkconfig.h"
#if CONFIG_NVF_BOARD_GNSS_COLOR
#include <stdio.h>
#include <string.h>
#include "esp_app_desc.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_ota_ops.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "nvs_flash.h"
#include "rtc_policy.h"
#include "spool.h"
#include "pusher.h"
#include "network_health.h"

static const char *TAG="journal";
static journal_store_t store;
static SemaphoreHandle_t mutex;
static journal_record_t current;
static report_boot_t boot_report;
static journal_policy_t policy;
static rtc_candidate_t candidate;
static uint8_t best_time;
_Static_assert((int)RTC_UTC_UNKNOWN == (int)JOURNAL_TIME_UNKNOWN && (int)RTC_UTC_RTC == (int)JOURNAL_TIME_RTC &&
               (int)RTC_UTC_GNSS == (int)JOURNAL_TIME_GNSS, "journal time sources follow rtc_trusted_utc");

static void log_record(const char *label, const journal_record_t *r)
{
    ESP_LOGI(TAG, "%s event=%u seq=%llu boot=%llu uptime=%llus UTC=%llu source=%u version=%s reset=%lu flags=0x%02lx drop=%llu",
        label,r->event,(unsigned long long)r->sequence,(unsigned long long)r->boot,
        (unsigned long long)(r->uptime_ms/1000),(unsigned long long)r->utc,r->time_source,
        r->firmware,(unsigned long)r->reset_reason,(unsigned long)r->flags,(unsigned long long)r->dropped);
    if (r->timing_flags & 1)
        ESP_LOGI(TAG,"%s timing: elapsed=%lus GNSS=%llu RTC=%llu queue-drop=%lu phase=%ld ticks Hz=%lu flags=0x%02x",
            label,(unsigned long)r->timing_elapsed_s,(unsigned long long)r->gnss_pulses,
            (unsigned long long)r->rtc_pulses,(unsigned long)r->timing_dropped,
            (long)r->timing_phase_ticks,(unsigned long)r->timing_hz,r->timing_flags);
}
static bool append(journal_record_t *r)
{
    if (!store.ready) return false;
    esp_err_t err=journal_store_append(&store,r);
    if (err != ESP_OK) ESP_LOGE(TAG,"storage disabled for this boot: %s; GNSS continues",esp_err_to_name(err));
    else log_record("saved",r);
    return err == ESP_OK;
}
report_boot_t journal_boot_report(void) { return boot_report; }
void journal_start(const uint8_t boot_id[16])
{
    const esp_reset_reason_t reason=esp_reset_reason();
    boot_report=(report_boot_t){.present=true,.reset_reason=reason};
    mutex=xSemaphoreCreateMutex();
    if (!mutex) { ESP_LOGE(TAG,"mutex unavailable; GNSS continues without journal"); return; }
    // This is a dedicated partition. Never erase configuration or historical
    // evidence automatically if NVS cannot recover a damaged/full partition.
    esp_err_t err=nvs_flash_init_partition("journal");
    if (err == ESP_OK) err=journal_store_open(&store);
    if (err != ESP_OK) {
        ESP_LOGW(TAG,"unavailable: %s; GNSS continues (older layouts need USB partition-table update)",esp_err_to_name(err));
        return;
    }
    for (unsigned lane=0; lane<2; lane++) if (store.latest[lane]) {
        journal_record_t previous;
        if (journal_store_read(&store,lane,store.latest[lane],&previous) == ESP_OK)
            log_record(lane ? "previous checkpoint" : "previous lifecycle",&previous);
    }
    const esp_app_desc_t *app=esp_app_get_description();
    const esp_partition_t *part=esp_ota_get_running_partition();
    current=(journal_record_t){.boot=store.latest[0]+1,.event=JOURNAL_BOOT,
        .uptime_ms=esp_timer_get_time()/1000,.reset_reason=reason,.has_boot_id=true};
    memcpy(current.boot_id,boot_id,sizeof current.boot_id);
    if (reason==ESP_RST_PANIC || reason==ESP_RST_INT_WDT || reason==ESP_RST_TASK_WDT ||
        reason==ESP_RST_WDT || reason==ESP_RST_CPU_LOCKUP)
        current.fault_streak=journal_store_next_fault_streak(&store);
    snprintf(current.firmware,sizeof current.firmware,"%.*s",31,app->version);
    snprintf(current.partition,sizeof current.partition,"%.15s",part ? part->label : "unknown");
    memcpy(current.elf_sha256,app->app_elf_sha256,32);
    if (append(&current)) {
        boot_report.journal_boot=current.boot;
        boot_report.fault_streak=current.fault_streak;
    }
}
void journal_event(uint8_t event, int32_t error)
{
    if (!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100)) != pdTRUE) return;
    journal_record_t r=current;
    r.event=event; r.error=(uint32_t)error;
    uint64_t now=esp_timer_get_time()/1000;
    // Lifecycle calls can occur before the first board sample or after a task
    // fault. Do not attach stale health or extrapolate an old wall clock.
    uint64_t age=now >= r.uptime_ms ? now-r.uptime_ms : UINT64_MAX;
    if (age > 30000) { r.flags=0; r.environment=0; r.rtc=0; r.timing_flags=0; }
    if (age > (r.time_source == JOURNAL_TIME_GNSS ? 2000u : 30000u)) {
        r.time_source=JOURNAL_TIME_UNKNOWN; r.utc=0;
    } else if (r.time_source) r.utc+=age/1000;
    r.uptime_ms=now;
    append(&r);
    xSemaphoreGive(mutex);
}
void journal_clock_change(uint8_t source,int64_t old,int64_t new,int64_t sampled,bool known,uint64_t uncertainty)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE)return;
    journal_record_t r=current;r.event=JOURNAL_CLOCK_CHANGE;r.uptime_ms=esp_timer_get_time()/1000;
    r.utc=0;r.time_source=JOURNAL_TIME_UNKNOWN;
    r.clock_source=source;r.clock_old_ns=old;r.clock_new_ns=new;r.clock_sampled_ms=sampled;
    r.clock_uncertainty_known=known;r.clock_uncertainty_ns=uncertainty;
    append(&r);xSemaphoreGive(mutex);
}
void journal_poll(const gnss_status_t *g, const observer_report_t *report, uint64_t now)
{
    if (!mutex || xSemaphoreTake(mutex,0) != pdTRUE) return;
    if (!store.ready) { xSemaphoreGive(mutex); return; }
    int64_t utc;
    current.uptime_ms=now;
    current.time_source=rtc_trusted_utc(&candidate,g,report->rtc.flags,(int64_t)report->rtc.epoch,
                                        (int64_t)report->rtc.sampled_ms,(int64_t)now,&utc);
    current.utc=(uint64_t)utc;
    current.flags=JOURNAL_SAMPLED;
    if (g->satellites_valid && now >= (uint64_t)g->satellites_ms && now-g->satellites_ms <= 15000)
        current.flags |= JOURNAL_RECEIVER;
    if (gnss_status_position_fresh(g,(int64_t)now)) current.flags |= JOURNAL_FIX;
    if (pusher_connected()) current.flags |= JOURNAL_LINK;
    wifi_ap_record_t ap;
    if (esp_wifi_sta_get_ap_info(&ap) == ESP_OK) current.flags |= JOURNAL_WIFI;
    size_t queued; bool psram;
    spool_stats(NULL,&current.dropped,&queued); current.queued=queued;
    spool_memory_stats(NULL,NULL,&psram);
    if (psram) current.flags |= JOURNAL_PSRAM;
    current.internal_free=heap_caps_get_free_size(MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT);
    current.environment=now >= report->uptime_ms && now-report->uptime_ms <= 60000 ? report->environment.valid : 0;
    current.rtc=report->rtc.flags; current.rng=report->crypto.rng; current.manifest=report->manifest.action;
    current.error=0;
    const report_timing_t *t=&report->timing;
    current.timing_flags=t->present ? 1 : 0;
    if (t->channel[0].flags & TIMING_COUNT_VALID) current.timing_flags |= 2;
    if (t->channel[1].flags & TIMING_COUNT_VALID) current.timing_flags |= 4;
    if (t->flags & 1) current.timing_flags |= 8;
    if (t->channel[0].flags & TIMING_FRESH) current.timing_flags |= 16;
    if (t->channel[1].flags & TIMING_FRESH) current.timing_flags |= 32;
    current.timing_elapsed_s=now >= t->started_ms ? (now-t->started_ms)/1000 : 0;
    current.gnss_pulses=t->channel[0].physical; current.rtc_pulses=t->channel[1].physical;
    current.timing_dropped=t->queue_dropped; current.timing_phase_ticks=t->rtc_minus_gnss_ticks;
    current.timing_hz=t->resolution_hz;
    if (current.time_source > best_time) {
        current.event=JOURNAL_TIME;
        if (append(&current)) best_time=current.time_source;
    }
    if (journal_checkpoint_due(&policy,now)) {
        current.event=JOURNAL_CHECKPOINT;
        if (append(&current)) journal_checkpoint_saved(&policy,now);
    }
    // A separate bounded lane protects boot history from a flapping network.
    // Summarize changes at most once a minute; stable state needs only an hourly
    // checkpoint. Flash I/O runs on the board task, never in a link callback.
    static uint64_t network_saved_ms;
    static uint32_t network_saved_events;
    static bool network_saved;
    static nh_report_t network;
    static uint8_t wire[NH_WIRE_SIZE];
    if(now>=15000 && (!network_saved || now-network_saved_ms>=60000)) {
        network_health_read(&network);
        if(network.event_total && (!network_saved || network.event_total!=network_saved_events || now-network_saved_ms>=3600000)) {
            nh_encode(wire,sizeof wire,&network);
            journal_record_t r=current;r.event=JOURNAL_NETWORK;r.uptime_ms=esp_timer_get_time()/1000;
            memcpy(r.network,wire,12);memcpy(r.network+12,wire+36,68);
            memcpy(r.network+80,wire+104,4);memcpy(r.network+84,wire+28,4);
            memcpy(r.network+88,wire+116,20);memcpy(r.network+108,wire+18,2);
            r.network[110]=r.network[111]=0;
            if(append(&r)){network_saved=true;network_saved_ms=now;network_saved_events=network.event_total;}
        }
    }
    xSemaphoreGive(mutex);
}
esp_err_t journal_page(unsigned lane, uint64_t before, journal_record_t out[8],
                        unsigned *count, uint64_t *next)
{
    *count=0; *next=0;
    if (lane > 3 || !mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100)) != pdTRUE)
        return ESP_ERR_INVALID_STATE;
    esp_err_t err=journal_store_page(&store,lane,before,out,count,next);
    xSemaphoreGive(mutex); return err;
}
bool journal_reception_save(nr_sample_t *sample)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE) return false;
    journal_record_t r=current;r.event=JOURNAL_RECEPTION;r.uptime_ms=esp_timer_get_time()/1000;
    sample->boot=current.boot;sample->event=store.latest[2]+1;r.reception=*sample;
    bool ok=append(&r);
    if(!ok)sample->event=0;
    xSemaphoreGive(mutex);return ok;
}
bool journal_reception_latest(nr_sample_t *sample)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE) return false;
    uint64_t first=store.latest[2]>=JOURNAL_RECEPTION_CAP?store.latest[2]-JOURNAL_RECEPTION_CAP+1:1;bool ok=false;
    for(uint64_t seq=store.latest[2];seq>=first&&seq;seq--){journal_record_t r;
        if(journal_store_read(&store,2,seq,&r)==ESP_OK&&r.event==JOURNAL_RECEPTION){*sample=r.reception;ok=true;break;}}
    xSemaphoreGive(mutex);return ok;
}
bool journal_reception_next(uint64_t after,nr_sample_t *sample)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE) return false;
    uint64_t first=store.latest[2]>=JOURNAL_RECEPTION_CAP ? store.latest[2]-JOURNAL_RECEPTION_CAP+1 : 1;
    uint64_t next=after>=first ? after+1 : first;journal_record_t r;bool ok=false;
    while(after!=UINT64_MAX&&next<=store.latest[2]&&journal_store_read(&store,2,next,&r)==ESP_OK) {
        if(r.event==JOURNAL_RECEPTION){*sample=r.reception;ok=true;break;}next++;
    }
    xSemaphoreGive(mutex);return ok;
}
bool journal_power_save(nrp_event_t *sample)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE)return false;
    journal_record_t r=current;r.event=JOURNAL_RECEPTION_POWER;r.uptime_ms=esp_timer_get_time()/1000;
    sample->boot=current.boot;sample->event=store.latest[2]+1;r.reception_power=*sample;
    bool ok=nrp_event_valid(sample)&&append(&r);if(!ok)sample->event=0;xSemaphoreGive(mutex);return ok;
}
bool journal_power_latest(nrp_event_t *sample)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE)return false;
    uint64_t first=store.latest[2]>=JOURNAL_RECEPTION_CAP?store.latest[2]-JOURNAL_RECEPTION_CAP+1:1;bool ok=false;
    for(uint64_t seq=store.latest[2];seq>=first&&seq;seq--){journal_record_t r;
        if(journal_store_read(&store,2,seq,&r)==ESP_OK&&r.event==JOURNAL_RECEPTION_POWER){*sample=r.reception_power;ok=true;break;}}
    xSemaphoreGive(mutex);return ok;
}
bool journal_power_next(uint64_t after,nrp_event_t *sample)
{
    if(!mutex || xSemaphoreTake(mutex,pdMS_TO_TICKS(100))!=pdTRUE)return false;
    uint64_t first=store.latest[2]>=JOURNAL_RECEPTION_CAP?store.latest[2]-JOURNAL_RECEPTION_CAP+1:1;
    uint64_t next=after>=first?after+1:first;journal_record_t r;bool ok=false;
    while(after!=UINT64_MAX&&next<=store.latest[2]&&journal_store_read(&store,2,next,&r)==ESP_OK){
        if(r.event==JOURNAL_RECEPTION_POWER){*sample=r.reception_power;ok=true;break;}next++;}
    xSemaphoreGive(mutex);return ok;
}
#else
void journal_start(const uint8_t boot_id[16]) { (void)boot_id; }
report_boot_t journal_boot_report(void) { return (report_boot_t){0}; }
void journal_poll(const gnss_status_t *g, const observer_report_t *r, uint64_t now)
{ (void)g; (void)r; (void)now; }
void journal_event(uint8_t event, int32_t error) { (void)event; (void)error; }
void journal_clock_change(uint8_t source,int64_t old,int64_t new,int64_t sampled,bool known,uint64_t uncertainty)
{(void)source;(void)old;(void)new;(void)sampled;(void)known;(void)uncertainty;}
bool journal_reception_save(nr_sample_t *s) { (void)s;return false; }
bool journal_reception_latest(nr_sample_t *s) { (void)s;return false; }
bool journal_reception_next(uint64_t a,nr_sample_t *s) { (void)a;(void)s;return false; }
bool journal_power_save(nrp_event_t *s) { (void)s;return false; }
bool journal_power_latest(nrp_event_t *s) { (void)s;return false; }
bool journal_power_next(uint64_t a,nrp_event_t *s) { (void)a;(void)s;return false; }
esp_err_t journal_page(unsigned lane, uint64_t before, journal_record_t out[8], unsigned *count, uint64_t *next)
{ (void)lane; (void)before; (void)out; *count=0; *next=0; return ESP_ERR_NOT_SUPPORTED; }
#endif
