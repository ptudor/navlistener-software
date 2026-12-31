#include "journal_store.h"
#include "journal_policy.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>

static struct { bool present; uint8_t bytes[JOURNAL_RECORD_SIZE]; } slots[4][JOURNAL_HEALTH_CAP];
static unsigned sets, commits;
// NVS provides atomic blobs. Model an error either before or after the blob
// becomes durable, including commit failure after a successful set.
static enum { GOOD, FAIL_BEFORE_SET, FAIL_AFTER_SET, FAIL_COMMIT } fault;
static void key_parts(const char *key, unsigned *lane, unsigned *slot)
{ *lane=key[0]=='n' ? 3 : key[0]=='r' ? 2 : key[0]=='h'; assert(sscanf(key+1,"%u",slot)==1); assert(*slot<(*lane==3 ? JOURNAL_NETWORK_CAP : *lane==2 ? JOURNAL_RECEPTION_CAP : *lane ? JOURNAL_HEALTH_CAP : JOURNAL_LIFE_CAP)); }
esp_err_t nvs_open_from_partition(const char *part,const char *ns,int mode,nvs_handle_t *h)
{ assert(!strcmp(part,"journal") && !strcmp(ns,"nvf_journal") && mode==NVS_READWRITE); *h=1; return ESP_OK; }
void nvs_close(nvs_handle_t h) { assert(h==1); }
esp_err_t nvs_get_blob(nvs_handle_t h,const char *key,void *out,size_t *size)
{
    assert(h==1); unsigned lane,slot; key_parts(key,&lane,&slot);
    if (!slots[lane][slot].present) return ESP_ERR_NVS_NOT_FOUND;
    assert(*size==JOURNAL_RECORD_SIZE); memcpy(out,slots[lane][slot].bytes,*size); return ESP_OK;
}
esp_err_t nvs_set_blob(nvs_handle_t h,const char *key,const void *data,size_t size)
{
    assert(h==1 && size==JOURNAL_RECORD_SIZE); sets++;
    if (fault==FAIL_BEFORE_SET) return ESP_ERR_NVS_NOT_ENOUGH_SPACE;
    unsigned lane,slot; key_parts(key,&lane,&slot);
    memcpy(slots[lane][slot].bytes,data,size); slots[lane][slot].present=true;
    return fault==FAIL_AFTER_SET ? ESP_FAIL : ESP_OK;
}
esp_err_t nvs_commit(nvs_handle_t h) { assert(h==1); commits++; return fault==FAIL_COMMIT ? ESP_FAIL : ESP_OK; }
static journal_record_t record(uint8_t event)
{
    journal_record_t r={.event=event,.boot=1,.utc=1800000000,.time_source=JOURNAL_TIME_GNSS,
        .uptime_ms=UINT64_C(100000000000),.dropped=UINT64_C(9007199254740993),
        .flags=JOURNAL_SAMPLED|JOURNAL_RECEIVER,.reset_reason=7,.queued=123,.internal_free=456,
        .environment=7,.rng=2,.manifest=6,
        .timing_flags=15,.timing_elapsed_s=86400,.gnss_pulses=86400,.rtc_pulses=86401,
        .timing_dropped=3,.timing_phase_ticks=-80,.timing_hz=80000000};
    strcpy(r.firmware,"revision-one"); strcpy(r.partition,"ota_0"); memset(r.elf_sha256,0xa5,32);
    return r;
}
static void reset(void) { memset(slots,0,sizeof slots); sets=commits=0; fault=GOOD; }
static void boot_identity(void)
{
    reset();
    journal_store_t s;
    assert(journal_store_open(&s)==ESP_OK);
    journal_record_t r=record(JOURNAL_BOOT), got;
    r.uptime_ms=15;
    assert(journal_store_append(&s,&r)==ESP_OK);
    assert(journal_store_read(&s,0,1,&got)==ESP_OK && !got.has_boot_id);
    // Repeated offline resets with a lifecycle event in between. One NVS
    // write per event, no extra sequence slots for the ID or streak.
    for (unsigned i=1;i<=256;i++) {
        journal_store_close(&s);
        assert(journal_store_open(&s)==ESP_OK);
        r.event=JOURNAL_BOOT;
        r.boot=s.latest[0]+1;
        r.has_boot_id=true;
        for (unsigned j=0;j<16;j++) r.boot_id[j]=(uint8_t)(i+j);
        r.fault_streak=journal_store_next_fault_streak(&s);
        assert(r.fault_streak==(i<255?i:255));
        assert(journal_store_append(&s,&r)==ESP_OK);
        assert(journal_store_read(&s,0,r.boot,&got)==ESP_OK && got.has_boot_id);
        assert(!memcmp(got.boot_id,r.boot_id,16) && got.fault_streak==r.fault_streak);
        assert(!got.timing_flags && !got.gnss_pulses && !got.timing_hz);
        assert(!strcmp(got.firmware,r.firmware) && !memcmp(got.elf_sha256,r.elf_sha256,32));
        r.event=JOURNAL_CONFIRMED;
        assert(journal_store_append(&s,&r)==ESP_OK);
        assert(journal_store_read(&s,0,r.sequence,&got)==ESP_OK && !got.has_boot_id && got.timing_flags==15);
    }
    assert(sets==513 && sets==commits);
    r.event=JOURNAL_CHECKPOINT; r.uptime_ms=60000;
    assert(journal_store_append(&s,&r)==ESP_OK && journal_store_next_fault_streak(&s)==1);
    r.event=JOURNAL_BOOT; r.boot=s.latest[0]+1; r.uptime_ms=10; r.fault_streak=1;
    assert(journal_store_append(&s,&r)==ESP_OK && journal_store_next_fault_streak(&s)==2);
    r.event=JOURNAL_TIME; r.uptime_ms=60001;
    assert(journal_store_append(&s,&r)==ESP_OK && journal_store_next_fault_streak(&s)==1);
    r.event=JOURNAL_BOOT; r.boot=s.latest[0]+1; r.uptime_ms=10; r.fault_streak=0;
    assert(journal_store_append(&s,&r)==ESP_OK && journal_store_next_fault_streak(&s)==1);
    journal_store_close(&s);
    slots[0][(r.boot-1)%JOURNAL_LIFE_CAP].bytes[155]^=1;
    assert(journal_store_open(&s)!=ESP_OK);
}
static void fifo(void)
{
    reset(); journal_store_t s; assert(journal_store_open(&s)==ESP_OK);
    journal_record_t r=record(JOURNAL_BOOT), got;
    assert(journal_store_append(&s,&r)==ESP_OK);
    // Network summaries wrap independently and remain readable after reboot.
    for(unsigned i=0;i<JOURNAL_NETWORK_CAP+3;i++){
        journal_record_t n=record(JOURNAL_NETWORK);n.network[0]=1;
        for(unsigned j=1;j<sizeof n.network;j++)n.network[j]=(uint8_t)(i+j);
        assert(journal_store_append(&s,&n)==ESP_OK);
    }
    journal_store_close(&s);assert(journal_store_open(&s)==ESP_OK);
    assert(s.latest[3]==JOURNAL_NETWORK_CAP+3);
    assert(journal_store_read(&s,3,s.latest[3],&got)==ESP_OK);
    assert(got.network[0]==1 && got.network[111]==(uint8_t)(JOURNAL_NETWORK_CAP+2+111));
    assert(got.firmware[0]==0 && got.timing_flags==0);
    assert(journal_store_read(&s,3,1,&got)==ESP_ERR_NVS_NOT_FOUND);
    // Many complete wraps never increase the live key count or fail when full.
    for (unsigned i=0;i<JOURNAL_HEALTH_CAP*4+17;i++) {
        r=record(JOURNAL_CHECKPOINT); r.uptime_ms=i*JOURNAL_CHECKPOINT_MS;
        assert(journal_store_append(&s,&r)==ESP_OK);
    }
    assert(journal_store_read(&s,0,1,&got)==ESP_OK && got.event==JOURNAL_BOOT);
    assert(got.dropped==UINT64_C(9007199254740993) && got.elf_sha256[31]==0xa5);
    assert(got.timing_flags==15 && got.timing_elapsed_s==86400 && got.gnss_pulses==86400 && got.rtc_pulses==86401);
    assert(got.timing_dropped==3 && got.timing_phase_ticks==-80 && got.timing_hz==80000000);
    uint64_t last=s.latest[1];
    assert(journal_store_read(&s,1,last-JOURNAL_HEALTH_CAP,&got)==ESP_ERR_NVS_NOT_FOUND);
    for (uint64_t seq=last-JOURNAL_HEALTH_CAP+1;seq<=last;seq++)
        assert(journal_store_read(&s,1,seq,&got)==ESP_OK && got.sequence==seq);
    for (unsigned i=0;i<JOURNAL_LIFE_CAP*3;i++) {
        r=record(JOURNAL_BOOT); r.boot=s.latest[0]+1;
        assert(journal_store_append(&s,&r)==ESP_OK);
    }
    assert(journal_store_read(&s,0,1,&got)==ESP_ERR_NVS_NOT_FOUND);
    journal_store_close(&s); assert(journal_store_open(&s)==ESP_OK);
    assert(s.latest[1]==last && s.latest[0]==JOURNAL_LIFE_CAP*3+1);
    assert(journal_store_read(&s,0,s.latest[0],&got)==ESP_OK && got.boot==s.latest[0]);
    // Export the whole wrapped ring exactly once, newest-first.
    journal_record_t page[8]; uint64_t cursor=0, expected=last; unsigned count,total=0;
    do {
        assert(journal_store_page(&s,1,cursor,page,&count,&cursor)==ESP_OK);
        for (unsigned i=0;i<count;i++) { assert(page[i].sequence==expected--); total++; }
    } while (cursor);
    assert(total==JOURNAL_HEALTH_CAP);
    assert(journal_store_page(&s,1,2,page,&count,&cursor)==ESP_OK && !count && !cursor);
    assert(journal_store_page(&s,4,0,page,&count,&cursor)!=ESP_OK);
    assert(sets==commits); journal_store_close(&s);
}
static void faults(void)
{
    for (int f=FAIL_BEFORE_SET;f<=FAIL_COMMIT;f++) {
        reset(); journal_store_t s; assert(journal_store_open(&s)==ESP_OK);
        journal_record_t r=record(JOURNAL_BOOT), got;
        assert(journal_store_append(&s,&r)==ESP_OK);
        fault=f; r=record(JOURNAL_CONFIRMED);
        assert(journal_store_append(&s,&r)!=ESP_OK && !s.ready);
        unsigned attempts=sets;
        // A full/broken log gets no unbounded retries and cannot block callers.
        assert(journal_store_append(&s,&r)!=ESP_OK && sets==attempts);
        fault=GOOD; assert(journal_store_open(&s)==ESP_OK);
        assert(s.latest[0]==(f==FAIL_BEFORE_SET ? 1u : 2u));
        assert(journal_store_read(&s,0,1,&got)==ESP_OK && got.event==JOURNAL_BOOT);
        r=record(JOURNAL_BOOT); r.boot=s.latest[0]+1;
        assert(journal_store_append(&s,&r)==ESP_OK && r.sequence==r.boot);
        journal_store_close(&s);
    }
    // Corrupt/unknown-format evidence is not silently erased or reused.
    slots[0][0].bytes[68]^=1;
    journal_store_t s; unsigned attempts=sets;
    assert(journal_store_open(&s)!=ESP_OK && !s.ready && sets==attempts);
}
static void cadence(void)
{
    journal_policy_t p={0};
    assert(!journal_checkpoint_due(&p,59999)); assert(journal_checkpoint_due(&p,60000));
    journal_checkpoint_saved(&p,60000);
    assert(!journal_checkpoint_due(&p,3659999)); assert(journal_checkpoint_due(&p,3660000));
    // A long gap creates one current checkpoint, no flood of fabricated ones.
    uint64_t years=UINT64_C(10)*365*24*3600000;
    assert(journal_checkpoint_due(&p,years)); journal_checkpoint_saved(&p,years);
    assert(!journal_checkpoint_due(&p,years+1));
}
static void previous_format(void)
{
    reset(); journal_store_t s; assert(journal_store_open(&s)==ESP_OK);
    journal_record_t r=record(JOURNAL_BOOT), got;
    assert(journal_store_append(&s,&r)==ESP_OK);
    // Original NVJ1 rows had zero reserved bytes here. Recreate a valid old
    // record and reopen it; absent timing must not mean zero clock error.
    uint8_t *b=slots[0][0].bytes;
    memset(b+154,0,34); uint32_t crc=UINT32_MAX;
    for (unsigned i=0;i<188;i++) {
        crc^=b[i];
        for (unsigned bit=0;bit<8;bit++) crc=(crc>>1)^(0xedb88320u & (0u-(crc&1)));
    }
    crc=~crc; for (unsigned i=0;i<4;i++) b[188+i]=crc>>(8*i);
    journal_store_close(&s); assert(journal_store_open(&s)==ESP_OK);
    assert(journal_store_read(&s,0,1,&got)==ESP_OK && got.boot==1 && got.timing_flags==0 && got.timing_hz==0);
    journal_store_close(&s);
}
static void reception(void)
{
    reset();journal_store_t s;assert(journal_store_open(&s)==ESP_OK);
    journal_record_t r=record(JOURNAL_HW_TRUST);assert(journal_store_append(&s,&r)==ESP_OK);
    r=record(JOURNAL_COMMISSION);assert(journal_store_append(&s,&r)==ESP_OK);
    for(unsigned i=0;i<JOURNAL_RECEPTION_CAP+10;i++) {
        r=record(JOURNAL_RECEPTION);r.reception=(nr_sample_t){.expectation_id=12,.boot=1,.event=i+1,.valid=1,.alarm=1};
        r.reception.expected[0]=12;r.reception.observed[0]=2;r.reception.matched[0]=3;
        assert(journal_store_append(&s,&r)==ESP_OK);
    }
    r=record(JOURNAL_RECEPTION_POWER);r.reception_power=(nrp_event_t){.flags=3,.local_valid=1,.local_alarm=1,
        .remote_valid=1,.remote_alarm=1,.joint_valid=1,.joint_alarm=1,.expectation_id=12,
        .remote_model_id=22,.local_model_id=33,.utc=1800000000,.uptime_ms=99,.boot=1,.event=JOURNAL_RECEPTION_CAP+11,
        .local_abnormal=1,.remote_abnormal=1,.joint_abnormal=1};
    assert(journal_store_append(&s,&r)==ESP_OK);
    journal_store_close(&s);assert(journal_store_open(&s)==ESP_OK);
    assert(s.latest[0]==2 && s.latest[2]==JOURNAL_RECEPTION_CAP+11);
    assert(journal_store_read(&s,2,s.latest[2],&r)==ESP_OK);
    assert(r.event==JOURNAL_RECEPTION_POWER&&r.reception_power.joint_alarm==1&&r.reception_power.local_model_id==33);
    assert(journal_store_read(&s,2,s.latest[2]-1,&r)==ESP_OK);
    assert(r.reception.alarm==1 && r.reception.expected[0]==12 && r.reception.observed[0]==2 && r.reception.matched[0]==3);
    assert(journal_store_read(&s,2,1,&r)==ESP_ERR_NVS_NOT_FOUND);
    journal_store_close(&s);
}
static void time_events(void)
{
    reset();journal_store_t s;assert(journal_store_open(&s)==ESP_OK);
    journal_record_t r=record(JOURNAL_BOOT);r.utc=0;assert(journal_store_append(&s,&r)==ESP_OK);
    r=record(JOURNAL_CLOCK_CHANGE);r.clock_source=2;r.clock_old_ns=1000000000LL;
    r.clock_new_ns=1760000000000000000LL;r.clock_sampled_ms=1234;r.clock_uncertainty_known=true;r.clock_uncertainty_ns=1000000;
    assert(journal_store_append(&s,&r)==ESP_OK);
    r=record(JOURNAL_RTC_SERVICE);r.error=5;assert(journal_store_append(&s,&r)==ESP_OK);
    journal_store_close(&s);assert(journal_store_open(&s)==ESP_OK);
    assert(journal_store_read(&s,0,1,&r)==ESP_OK && r.utc==0); // later anchors never rewrite earlier captures
    assert(journal_store_read(&s,0,2,&r)==ESP_OK && r.event==JOURNAL_CLOCK_CHANGE && r.clock_source==2 && r.clock_old_ns==1000000000LL && r.clock_new_ns==1760000000000000000LL && r.clock_sampled_ms==1234 && r.clock_uncertainty_known && r.clock_uncertainty_ns==1000000);
    assert(journal_store_read(&s,0,3,&r)==ESP_OK && r.event==JOURNAL_RTC_SERVICE && r.error==5);
    journal_store_close(&s);
}
int main(void) { boot_identity(); fifo(); faults(); cadence(); previous_format(); reception();time_events(); puts("journal boot identity, FIFO, recovery, full-store, compatibility, time-change and cadence tests passed"); }
