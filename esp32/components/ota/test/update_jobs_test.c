#include "../src/update_command.h"
#include <assert.h>
#include <stdatomic.h>
#include <stdio.h>

static update_record record, flash, buffer;
static nvf_update_status_t view;
static unsigned applications, queue_depth;
static bool storage_ready, busy, buffered;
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
static void publish(void){view=record.status;assert(view.last_command<=flash.status.last_command);}
static bool persist(void){flash=record;publish();return true;}
static bool nvf_update_claim(void){return !busy;}
static void nvf_update_release(void){}
static void nvf_update_discard_response(uint64_t id,bool sent){(void)id;(void)sent;}
static unsigned esp_random(void){return 1;}
static bool check(void){applications++;return true;}
static bool stage(uint64_t release){(void)release;return check();}
static bool install(uint64_t release,uint64_t discard,bool automatic){
    (void)release;(void)discard;(void)automatic;return check();
}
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
#include "../src/update_jobs.h"

static void restart(void) {
    record=flash;storage_ready=true;confirmed=true;busy=buffered=false;
    reserved_command=0;fault=NORMAL;publish();
}
static void reset(void) {
    flash=(update_record){.status.mode=UP_INSTALL};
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
        assert(view.mode==UP_MANUAL && view.error==UP_STORAGE && !reserved_command);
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
int main(void) {
    cancellation();
    pending_cancel();
    storage_faults();
    puts("update job tests passed");
}
