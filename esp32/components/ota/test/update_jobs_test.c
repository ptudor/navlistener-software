#include "../src/update_command.h"
#include <assert.h>
#include <stdatomic.h>
#include <stdio.h>

static update_record record, flash, buffer;
static nvf_update_status_t view;
static unsigned applications, queue_depth;
static bool storage_ready, busy, buffered,storage_fault_published;
static atomic_bool confirmed;

static uint64_t now, reserved_command;
static enum { NORMAL, SET_FAILED, COMMIT_FAILED, COMMITTED_WITH_ERROR, UNKNOWN } fault;
static bool set_record(update_record *r) {
    if(fault==SET_FAILED)return false;
    r->crc=1234;buffer=*r;buffered=true;return true;
}
static bool commit_record(void) {
    if(fault==UNKNOWN)return false;
    if(buffered && fault!=COMMIT_FAILED)flash=buffer;
    buffered=false;
    bool ok=fault==NORMAL || fault==SET_FAILED;
    fault=NORMAL;
    return ok;
}
static bool read_record(update_record *r){*r=flash;return true;}
static const command_store command_storage={set_record,commit_record,read_record};
static uint64_t clock_now(void){return now;}
static uint64_t command_time(void){return now;}
static void publish(void){view=record.status;storage_fault_published|=view.error==UP_STORAGE;assert(view.last_command<=flash.status.last_command);}
static bool persist(void){flash=record;publish();return true;}
static bool nvf_update_claim(void){return !busy;}
static void nvf_update_release(void){}
static void nvf_update_discard_response(uint64_t id,bool sent){(void)id;(void)sent;}
static unsigned esp_random(void){return 1;}
static uint64_t verified_until,safety_retry_until;
static unsigned refresh_error,refreshes,downloads,selections;
static uint64_t refreshed_generation,refreshed_release;
static bool durable=true;
static bool check(void) {
    applications++;refreshes++;safety_retry_until=0;verified_until=now+120;
    if(refresh_error){record.status.error=refresh_error;return false;}
    nvf_update_release_t *r=&record.status.available;
    if(refreshed_generation)r->generation=refreshed_generation;
    if(refreshed_release)r->sequence=refreshed_release;
    if(r->sequence==record.status.staged.sequence)record.status.staged=*r;
    record.status.last_check=now;record.status.next_check=now+604800;
    record.status.error=UP_OK;
    return true;
}
static bool transfer(nvf_update_release_t *release,unsigned attempt) {
    (void)attempt;downloads++;record.status.staged=*release;return persist();
}
static bool connected(void){return durable;}
static void resume(void){}
static struct {bool (*durable_link)(void);void (*resume)(void);} hooks={connected,resume};
static nvf_update_notice_t notice;
static bool save_notice(nvf_update_notice_t n){notice=n;return true;}
static bool discard_live(uint64_t id){return id!=0;}
static void forget_staged(void){record.status.staged.sequence=0;}
typedef struct {uint32_t address;} esp_partition_t;
static esp_partition_t test_slot;
#define esp_ota_get_next_update_partition(x) (&test_slot)
#define verify_stored_release(slot,image) UP_OK
#define nvf_update_pause_for_reboot(h,d,c,q) (!is_cancelled())
#define nvf_update_confirm_discard(h,id,depth,f,c) true
#define spool_stats(a,b,c) ((void)0)
#define ESP_OK 0
#define ESP_ERR_OTA_VALIDATE_FAILED 1
#define ESP_LOGW(...) ((void)0)
typedef int esp_err_t;
static int esp_ota_set_boot_partition(const esp_partition_t *p){assert(p==&test_slot);selections++;return 0;}
static void esp_restart(void){}
static void failure(unsigned error,bool retry){(void)retry;record.status.error=error;persist();}
#define xSemaphoreTake(a,b) ((void)0)
#define xSemaphoreGive(a) ((void)0)
#define pdMS_TO_TICKS(x) (x)
static unsigned delay_seconds;
static void vTaskDelay(unsigned ticks){(void)ticks;now+=delay_seconds;queue_depth=4;busy=false;confirmed=true;}
#define pdTRUE 1
static job queue[4];
static bool send_job(job *j){
    if(queue_depth>=4)return false;
    queue[queue_depth++]=*j;return true;
}
#define xQueueSend(q,j,t) send_job(j)
#include "../src/update_transactions.h"
#include "../src/update_install.h"
static unsigned mosaic_calls;
static bool mosaic_job(const nvf_update_command_t *c) {
    assert(c->action==UP_P3_STAGE_110 || c->action==UP_P3_INSTALL_110);
    mosaic_calls++;
    return true;
}
#include "../src/update_jobs.h"

static void restart(void) {
    retry_command=retry_after=0;
    verified_until=safety_retry_until=0;
    record=flash;storage_ready=true;confirmed=true;busy=buffered=false;
    reserved_command=0;fault=NORMAL;publish();
}
static void reset(void) {
    flash=(update_record){.status.mode=UP_INSTALL};
    refreshed_generation=refreshed_release=0;refresh_error=refreshes=downloads=selections=0;
    storage_fault_published=false;durable=true;notice=(nvf_update_notice_t){0};
    applications=queue_depth=0;now=1800000000;restart();
}
static job request(void) {
    reserved_command=11;
    return (job){.collector=true,.command={.id=11,.action=UP_CHECK,.expires=now+3600}};
}
static void assert_floor(unsigned expected) {
    uint8_t bytes[140];nvf_update_encode_status(&view,UP_PROFILE_OPEN,bytes);
    for(unsigned i=64;i<71;i++)assert(!bytes[i]);
    assert(bytes[71]==expected);
}
static void storage_faults(void) {
    for(int failure_case=SET_FAILED;failure_case<=UNKNOWN;failure_case++) {
        reset();
        job j=request();
        fault=failure_case;do_job(&j);
        assert(view.mode==UP_MANUAL && storage_fault_published && !reserved_command);
        if(failure_case==COMMITTED_WITH_ERROR) {
            assert_floor(11);assert(applications==1);
        } else {
            assert_floor(0);assert(!applications);
            if(failure_case==UNKNOWN) {assert(!storage_ready);restart();}
            fault=NORMAL;do_job(&j);
        }
        assert_floor(11);assert(applications==1);
        restart();do_job(&j);assert_floor(11);assert(applications==1);
    }
    reset();
    job j=request();
    reserved_command=12;fault=SET_FAILED;do_job(&j);
    assert(reserved_command==12 && !applications);
    reset();j=request();busy=true;do_job(&j);
    assert(queue_depth==4 && applications==1 && !reserved_command);
    assert_floor(11);
}
static void pending_cancel(void) {
    for(int scenario=0;scenario<5;scenario++) {
        reset();
        flash.status.staged.sequence=42;
        flash.command_pending=true;
        flash.status.last_command=10;
        flash.status.command=(nvf_update_command_t){.id=10,.action=UP_CANCEL,.release=42,.expires=now+60};
        restart();
        now=0;resume_pending();
        job local={.action=UP_CHECK};do_job(&local);
        assert(applications==1 && flash.command_pending && flash.status.staged.sequence==42);
        now=1800000000;
        if(scenario==0)now+=60;
        if(scenario==1)now+=61;
        if(scenario==2){busy=true;delay_seconds=60;}
        if(scenario==3){
            job newer=request();resume_pending();assert(flash.command_pending);
            do_job(&newer);
        }
        resume_pending();delay_seconds=0;
        assert(!flash.command_pending && flash.status.last_command==(scenario==3?11:10));
        if(scenario<3)assert(flash.status.error==UP_COMMAND_EXPIRED);
        assert(flash.status.staged.sequence==(scenario==4?0:42));
        flash.status.staged.sequence=43;restart();resume_pending();
        assert(flash.status.staged.sequence==43);
    }
}
static void cancellation(void) {
    for(int remote=0;remote<=1;remote++) {
        reset();
        record.status.available.generation=7;
        record.status.available.sequence=record.status.staged.sequence=42;persist();
        refreshed_release=43;
        job policy={.mode=UP_MANUAL},other={.action=UP_STAGE,.release=43,.collector=remote,
            .command={.action=UP_STAGE,.release=43,.generation=7,.id=11,.expires=now+60}};
        job matching={.action=UP_STAGE,.release=42};
        job cancel={.action=UP_CANCEL,.release=42,.collector=remote,
            .command={.action=UP_CANCEL,.release=42,.id=12,.expires=now+60}};
        assert(enqueue(&policy) && enqueue(&other) && enqueue(&matching));
        job wrong={.action=UP_CANCEL,.release=41};
        assert(!enqueue(&wrong));
        assert(enqueue(&cancel));
        for(unsigned i=0;i<4;i++)do_job(&queue[i]);
        restart();
        assert(record.status.mode==UP_MANUAL && applications==1);
        if(remote)assert(record.status.last_command==12);
    }
    reset();
    job running={.action=UP_APPLY,.release=42},cancel={.action=UP_CANCEL};
    begin_transaction(&running);
    assert(bind_release(42,false) && enqueue(&cancel) && is_cancelled());
    assert(!bind_release(42,true));end_transaction();
    begin_transaction(&running);
    assert(bind_release(42,true) && !enqueue(&cancel) && !is_cancelled());
    end_transaction();
}
static void generation_pins(void) {
    for(unsigned action=UP_STAGE;action<=UP_APPLY;action++)for(int reboot=0;reboot<=1;reboot++) {
        reset();
        record.status.available=(nvf_update_release_t){.sequence=31,.generation=7,.hash={42}};
        if(action==UP_APPLY)record.status.staged=record.status.available;
        notice.release=31;persist();
        job j=request();j.command.action=action;j.command.release=31;j.command.generation=7;
        refreshed_generation=8;
        if(reboot){
            assert(command_save(&record,&j.command,now,&command_storage)==COMMAND_WRITTEN);
            restart();resume_pending();
        } else do_job(&j);
        assert(!downloads && !selections && flash.status.error==UP_SUPERSEDED && flash.status.last_command==11);
        j.command.id++;j.command.generation=8;
        do_job(&j);
        assert(downloads==(action==UP_STAGE) && selections==(action==UP_APPLY));
    }
}
static void staged(void) {
    reset();
    record.status.staged=record.status.available=(nvf_update_release_t){.sequence=31,.generation=7,.hash={42}};
    record.status.last_check=now-3601;record.status.next_check=now+604800;
    notice=(nvf_update_notice_t){31,now-1};persist();
}
static bool unattended(void) {
    job j={.action=UP_APPLY,.release=31};begin_transaction(&j);
    bool ok=install(31,0,true,NULL);end_transaction();return ok;
}
static void freshness(void) {
    unsigned errors[]={UP_INELIGIBLE,UP_META_EXPIRED,UP_ROLLOUT,UP_NETWORK};
    for(unsigned i=0;i<4;i++) {
        staged();refresh_error=errors[i];
        assert(!unattended() && refreshes==1 && !selections);
        job j=request();j.command.action=UP_APPLY;j.command.release=31;j.command.generation=7;
        do_job(&j);assert(refreshes==2 && !selections);
    }
    for(int change=0;change<6;change++) {
        staged();durable=false;assert(!unattended() && !selections);durable=true;
        now++;
        if(change==1)now+=120;
        if(change==2)restart();
        if(change==3)record.status.channel++;
        if(change==4)record.status.staged.hash[0]++;
        if(change==5)record.status.staged.generation++;
        assert(unattended() && selections==1 && refreshes==(change?2:1));
    }
    staged();assert(unattended() && refreshes==1 && selections==1);
}
static void remote_wait(void) {
    for(unsigned mode=UP_MANUAL;mode<=UP_INSTALL;mode++)for(int scenario=0;scenario<4;scenario++) {
        reset();
        record.status.mode=mode;record.status.channel=2;
        refreshed_release=31;refreshed_generation=7;
        job j=request();do_job(&j);
        j.command.id++;j.command.action=UP_STAGE;j.command.generation=7;j.command.release=31;
        do_job(&j);assert(downloads==1);
        notice=(nvf_update_notice_t){31,now+(scenario==1?86400:300)};
        j.command.id++;j.command.action=UP_APPLY;
        do_job(&j);assert(!selections && flash.status.last_command==13);
        if(scenario==1) {
            assert(!flash.command_pending && flash.status.error==UP_COMMAND_DEADLINE);
            continue;
        }
        assert(flash.command_pending && view.state==UP_WAITING_SAFE);
        restart();now+=299;resume_pending();assert(!selections && flash.command_pending);
        if(scenario==2)durable=false;
        now+=scenario==3?3600:1;resume_pending();
        if(scenario==2) {
            assert(!selections && flash.status.error==UP_DURABILITY && flash.command_pending);
            durable=true;now+=300;resume_pending();
        }
        assert(!flash.command_pending && selections==(scenario==3?0:1));
        if(scenario==3)assert(flash.status.error==UP_COMMAND_EXPIRED);
        restart();resume_pending();assert(selections<=1);
    }
}
static void operation_ids(void) {
    reset();
    job first={.action=UP_CHECK},second={.action=UP_CHECK};
    assert(enqueue(&first) && enqueue(&second) && first.operation!=second.operation);
    do_job(&queue[0]);
    assert(latest_operation==second.operation && !strcmp(operation_result,"pending"));
    do_job(&queue[1]);
    assert(!strcmp(operation_result,"success"));
    job stage_job={.action=UP_STAGE,.release=42};
    record.status.staged.sequence=42;refresh_error=UP_NETWORK;
    assert(enqueue(&stage_job));do_job(&queue[2]);
    assert(latest_operation==stage_job.operation && !strcmp(operation_result,"failed"));
}
static void mosaic_commands(void) {
    for (unsigned a=UP_P3_STAGE_110; a<=UP_P3_INSTALL_110; ++a) {
        reset();
        mosaic_calls=0;
        uint8_t raw[36]={1,(uint8_t)a};
        raw[11]=11;raw[19]=13;raw[27]=32;raw[35]=1;
        nvf_update_command_t decoded;
        assert(nvf_update_decode_command(raw,sizeof raw,&decoded));
        raw[19]=0;assert(!nvf_update_decode_command(raw,sizeof raw,&decoded));
        raw[19]=13;raw[3]=1;assert(!nvf_update_decode_command(raw,sizeof raw,&decoded));
        job j=request();
        j.command.action=a;
        assert(nvf_update_accept_command(&record.status,&j.command,now)<0);
        j.command.release=32;
        j.command.generation=13;
        do_job(&j);
        assert(mosaic_calls==1 && !flash.command_pending);
        reset();
        assert(command_save(&record,&j.command,now,&command_storage)==COMMAND_WRITTEN);
        restart();
        resume_pending();
        assert(mosaic_calls==1 && !flash.command_pending);
    }
}
int main(void) {
    mosaic_commands();
    operation_ids();
    remote_wait();
    freshness();
    generation_pins();
    cancellation();
    pending_cancel();
    storage_faults();
    puts("update job tests passed");
}
