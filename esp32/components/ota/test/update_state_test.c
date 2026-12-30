#include "update_state.h"
#include "update_api.h"
#include "ota_policy.h"
#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static void fixture(const char *name,uint8_t *out,size_t size) {
    char path[200],hex[281];snprintf(path,sizeof path,"../../../../common/fixtures/%s.hex",name);
    FILE *f=fopen(path,"r");assert(f && fread(hex,1,size*2,f)==size*2);fclose(f);
    assert(nvf_ota_unhex(hex,size*2,out));
}
static bool hash(const void *data,size_t size,uint8_t out[32]) {
    assert(size==NVF_BOARD_UID_SIZE+2);memset(out,0,32);for(size_t i=0;i<size;i++)out[i%8]^=((const uint8_t*)data)[i];return true;
}
static bool parse(const char *method,const char *path,const char *body) {
    nvf_update_api_request_t request;return nvf_update_api_parse(method,path,body,strlen(body),&request);
}
// {"k0":0,...}: whether an object of this many members parses and can be written canonically.
static bool object_of(unsigned members) {
    char text[4096];size_t used=0;text[used++]='{';
    for(unsigned i=0;i<members;i++)used+=(size_t)snprintf(text+used,sizeof text-used,"%s\"k%u\":%u",i?",":"",i,i);
    text[used++]='}';
    uj_doc doc;if(!uj_parse(&doc,text,used))return false;
    size_t length=0;char *canonical=uj_canonical(&doc,uj_root(&doc),&length);
    assert(canonical && length==used); // every document the parser accepts has a canonical form
    free(canonical);uj_free(&doc);return true;
}
int main(void) {
    for (unsigned state = 0; state <= UP_FAILED + 1; state++) {
        nvf_update_status_t reset = {.state = state};
        bool safe = state == UP_IDLE || state == UP_AVAILABLE || state == UP_CONFIRMED ||
                    state == UP_ROLLED_BACK || state == UP_FAILED;
        assert(nvf_update_restart_allowed(&reset) == safe);
        reset.error = UP_STORAGE;
        assert(!nvf_update_restart_allowed(&reset));
        reset.error = UP_OK;
        reset.staged.sequence = 42;
        assert(!nvf_update_restart_allowed(&reset));
    }
    uint8_t control[36],expected[140],actual[140];fixture("update-control-v1",control,36);fixture("update-status-v1",expected,140);
    nvf_update_command_t command;assert(nvf_update_decode_command(control,36,&command));
    assert(command.id==UINT64_C(9007199254740993) && command.release==UINT64_MAX-1 && command.generation==UINT64_C(0x102030405060708));
    nvf_update_status_t s={.mode=UP_INSTALL,.channel=1,.state=UP_WAITING_SAFE,.security=31,.layout=2,
        .running=UINT64_C(9007199254740993),.failed=31,.received=8192,.last_check=1800000000,.next_check=1800003600,.error=UP_ACK_TIMEOUT};
    assert(nvf_update_accept_command(&s,&command,1800000000)==1);
    assert(nvf_update_accept_command(&s,&command,1800000000)==0);
    command.release--;assert(nvf_update_accept_command(&s,&command,1800000000)==-1);command.release++;
    assert(nvf_update_accept_command(&s,&command,command.expires)==-1);
    command.id--;assert(nvf_update_accept_command(&s,&command,1800000000)==-1);command.id+=2;
    command.hint=true;command.action=UP_CHECK;s.mode=UP_MANUAL;
    assert(nvf_update_accept_command(&s,&command,1800000000)==-1);
    s.mode=UP_INSTALL;s.available.sequence=s.staged.sequence=UINT64_MAX-1;s.staged.length=12288;
    memset(s.staged.boot_key,0xab,32);memset(s.staged.release_key,0xcd,32);
    nvf_update_encode_status(&s,UP_PROFILE_TRUSTED,actual);assert(!memcmp(expected,actual,140));
    for(size_t n=0;n<36;n++)assert(!nvf_update_decode_command(control,n,&command));
    control[2]=1;assert(!nvf_update_decode_command(control,36,&command));control[2]=0;
    control[3]=1;assert(!nvf_update_decode_command(control,36,&command));
    assert(parse("POST","/ota/v1/check","{}"));
    assert(parse("POST","/ota/v1/install","{\"release_sequence\":\"18446744073709551615\",\"discard_backlog\":false}"));
    assert(parse("PUT","/ota/v1/policy","{\"mode\":\"download\",\"channel\":\"lab\"}"));
    assert(parse("PUT","/ota/v1/mirror","{\"host\":\"updates.example.com\"}"));
    assert(parse("PUT","/ota/v1/mirror","{\"host\":\"\"}"));
    assert(parse("POST","/ota/v1/postpone","{}"));
    assert(!parse("POST","/ota/v1/postpone","{\"hours\":0}"));
    assert(nvf_update_initial_mode(UP_PROFILE_OPEN,true)==UP_INSTALL);
    assert(nvf_update_initial_mode(UP_PROFILE_TRUSTED,true)==UP_INSTALL);
    assert(nvf_update_initial_mode(UP_PROFILE_TEST,true)==UP_MANUAL);
    assert(nvf_update_initial_mode(UP_PROFILE_OPEN,false)==UP_MANUAL);
    for(unsigned flags=0;flags<8;flags++) {
        unsigned wanted=flags==7?UP_PROFILE_TRUSTED:flags==0?UP_PROFILE_OPEN:0;
        assert(nvf_update_chip_profile(flags&1,flags&2,flags&4)==wanted);
    }
    nvf_update_notice_t notice=nvf_update_notice_for((nvf_update_notice_t){0},7,0,1000);
    assert(notice.release==7 && notice.install_after==4600);
    assert(nvf_update_notice_for(notice,7,0,4100).install_after==4600);
    notice.install_after=90000;
    assert(nvf_update_notice_for(notice,8,2,2000).install_after==90000);
    assert(!parse("POST","/ota/v1/mirror","{\"host\":\"updates.example.com\"}"));
    assert(!parse("PUT","/ota/v1/mirror","{\"host\":\"https://example.com/path\"}"));
    const char *bad_hosts[]={"-host","host-","a..b",".lab","lab.","ok@evil","local:443","host?x","host/name","host\n"};
    for(size_t i=0;i<sizeof bad_hosts/sizeof bad_hosts[0];i++)assert(!nvf_update_valid_mirror(bad_hosts[i]));
    const char *bad[]={"{\"release_sequence\":9007199254740993}","{\"release_sequence\":\"01\"}","{\"release_sequence\":\"18446744073709551616\"}",
        "{\"release_sequence\":\"1\",\"release_sequence\":\"2\"}","{\"release_sequence\":\"0\"}","{\"release_sequence\":\"1\",\"url\":\"https://example.invalid\"}"};
    for(unsigned i=0;i<sizeof bad/sizeof bad[0];i++)assert(!parse("POST","/ota/v1/download",bad[i]));
    assert(!parse("GET","/ota/v1/check","{}"));assert(!parse("POST","/ota/v1/check?x=1","{}"));
    assert(!parse("POST","/ota/v1/install","{\"release_sequence\":\"1\"}"));
    assert(!parse("POST","/ota/v1/check","{\"discard_backlog\":true}"));
    uint64_t now=1800000000;uint8_t eui[NVF_BOARD_UID_SIZE]={0,3,16,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16};nvf_tuf_io_t io={.sha256=hash};
    uint64_t weekly=nvf_update_weekly(now,eui,1,0,&io);assert(weekly>now && weekly<=now+604800);
    eui[18]^=1;assert(nvf_update_weekly(now,eui,1,0,&io)!=weekly);eui[18]^=1;
    assert(nvf_update_weekly(now,eui,1,300,&io)==weekly+300);
    assert(nvf_update_weekly(weekly,eui,1,0,&io)==weekly+604800);
    assert(nvf_update_retry(now,0,0)==now+3600 && nvf_update_retry(now,1,0)==now+21600 && nvf_update_retry(now,20,0)==now+86400);
    assert(nvf_update_retry_after_error(now,0,0,UP_NETWORK)==now+60);
    assert(nvf_update_retry_after_error(now,0,60,UP_NOT_FOUND)==now+120);
    assert(nvf_update_retry_after_error(now,1,0,UP_NETWORK)==now+3600);
    assert(nvf_update_retry_after_error(now,2,0,UP_NETWORK)==now+21600);
    assert(nvf_update_retry_after_error(now,3,0,UP_NETWORK)==now+86400);
    assert(nvf_update_retry_after_error(now,0,0,UP_ARTIFACT)==now+3600);
    // A verdict that is not retried (rolled-back release still selected, cohort exclusion)
    // keeps a future slot and moves an overdue one past now, onto the weekly slot.
    assert(nvf_update_settle(now+5,now,eui,1,0,&io)==now+5);
    assert(nvf_update_settle(now,now,eui,1,0,&io)==weekly && nvf_update_settle(0,now,eui,1,0,&io)==weekly);
    assert(nvf_update_settle(now-86400,now,eui,1,0,&io)>now);
    assert(nvf_update_settle(0,now,eui,3,0,&io)==now+3600); // no weekly slot for an unusable channel
    // Safety-gate retries: 5 minutes once, then the retry ladder, never under an hour.
    assert(nvf_update_install_retry(now,0,0)==now+300 && nvf_update_install_retry(now,1,0)==now+3600);
    assert(nvf_update_install_retry(now,2,0)==now+21600 && nvf_update_install_retry(now,9,0)==now+86400);
    for(unsigned attempts=1;attempts<12;attempts++)assert(nvf_update_install_retry(now,attempts,0xffffffff)>=now+3600 && nvf_update_install_retry(now,attempts,0xffffffff)<=now+604800);
    // Every schedule this component computes lies inside the horizon, with the largest jitter;
    // one written under a clock ten years ahead does not, and would otherwise hold all checks.
    assert(nvf_update_schedule_plausible(nvf_update_weekly(now,eui,1,0xffffffff,&io),now));
    for(unsigned attempt=0;attempt<4;attempt++)assert(nvf_update_schedule_plausible(nvf_update_retry(now,attempt,0xffffffff),now));
    assert(nvf_update_schedule_plausible(0,now) && nvf_update_schedule_plausible(now-86400,now));
    assert(nvf_update_schedule_plausible(now+NVF_UPDATE_SCHEDULE_HORIZON_S,now));
    assert(!nvf_update_schedule_plausible(now+NVF_UPDATE_SCHEDULE_HORIZON_S+1,now));
    assert(!nvf_update_schedule_plausible(nvf_update_retry(now+315360000,0,0),now));
    // The parser, not the canonical writer, bounds an object's members: metadata nobody
    // signed must read as malformed, never as a resource fault.
    assert(object_of(1) && object_of(128) && !object_of(129) && !object_of(300));
    // An automatic install trusts the persisted check only while it is current.
    nvf_update_status_t current={.last_check=now,.next_check=now+1000,.staged={.sequence=31,.generation=7},.available={.sequence=31,.generation=7}};
    memset(current.staged.hash,0x5a,32);memset(current.available.hash,0x5a,32);
    assert(nvf_update_staged_current(&current,now));
    assert(!nvf_update_staged_current(&current,now+1000));
    current.retry=1;assert(!nvf_update_staged_current(&current,now));current.retry=0;
    current.available.generation=8;assert(!nvf_update_staged_current(&current,now));current.available.generation=7;
    current.available.hash[0]^=1;assert(!nvf_update_staged_current(&current,now));current.available.hash[0]^=1;
    current.last_check=0;assert(!nvf_update_staged_current(&current,now));current.last_check=now;
    current.staged.sequence=0;assert(!nvf_update_staged_current(&current,now));
    nvf_tuf_trust_t trust={0};s.error=UP_NETWORK;s.staged.generation=7;trust.generations[s.channel]=7;
    assert(nvf_update_offline_install_allowed(&s,&trust));
    // A newer channel may withdraw the staged release and choose a different
    // release whose manifest cannot be downloaded. Restoring these persisted
    // records after a power cut must still prohibit the old offline install.
    trust.generations[s.channel]=8;assert(!nvf_update_offline_install_allowed(&s,&trust));
    trust.generations[s.channel]=7;s.error=UP_META_SIGNATURE;assert(!nvf_update_offline_install_allowed(&s,&trust));
    s.error=UP_NETWORK;s.staged.generation=0;assert(!nvf_update_offline_install_allowed(&s,&trust));
    puts("Update protocol golden bytes, replay protection, scheduling and strict API parsing passed");
}
