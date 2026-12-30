#include "update_state.h"
#include <string.h>

bool nvf_update_restart_allowed(const nvf_update_status_t *s) {
    if (s->staged.sequence || s->error == UP_STORAGE) return false;
    return s->state == UP_IDLE || s->state == UP_AVAILABLE || s->state == UP_CONFIRMED ||
           s->state == UP_ROLLED_BACK || s->state == UP_FAILED;
}

static uint64_t be64(const uint8_t *p){uint64_t n=0;for(unsigned i=0;i<8;i++)n=(n<<8)|p[i];return n;}
static void put(uint8_t *p,uint64_t n,unsigned size){for(unsigned i=0;i<size;i++)p[i]=(uint8_t)(n>>(8*(size-1-i)));}
bool nvf_update_decode_command(const uint8_t *p,size_t length,nvf_update_command_t *out) {
    if(!p || length!=36 || p[0]!=1 || p[1]<UP_CHECK || p[1]>UP_P3_INSTALL_110 || p[2] || p[3]>1 || (p[3] && p[1]!=UP_CHECK))return false;
    *out=(nvf_update_command_t){.action=p[1],.hint=p[3]!=0,.id=be64(p+4),.generation=be64(p+12),.release=be64(p+20),.expires=be64(p+28)};
    return out->id && out->expires && ((out->action==UP_CHECK || out->action==UP_CANCEL) || (out->generation && out->release));
}
int nvf_update_accept_command(nvf_update_status_t *s,const nvf_update_command_t *c,uint64_t now) {
    if(now<1704067200 || !c->id || c->id<s->last_command || c->expires<=now ||
       c->action<UP_CHECK || c->action>UP_P3_INSTALL_110 || (c->hint && (c->action!=UP_CHECK || s->mode==UP_MANUAL)) ||
       ((c->action!=UP_CHECK && c->action!=UP_CANCEL) && (!c->generation || !c->release)))return -1;
    if(c->id==s->last_command) {
        const nvf_update_command_t *old=&s->command;
        return old->action==c->action && old->hint==c->hint && old->generation==c->generation && old->release==c->release && old->expires==c->expires?0:-1;
    }
    s->command=*c;s->last_command=c->id;return 1;
}
bool nvf_update_offline_install_allowed(const nvf_update_status_t *s,const nvf_tuf_trust_t *trust) {
    return s->error/1000==1 && s->channel<3 && s->staged.sequence &&
        s->staged.generation && s->staged.generation==trust->generations[s->channel];
}
uint64_t nvf_update_weekly(uint64_t now,const uint8_t board_uid[NVF_BOARD_UID_SIZE],unsigned channel,uint32_t jitter,const nvf_tuf_io_t *io) {
    if(now<345600 || channel>2)return 0;
    uint8_t seed[NVF_BOARD_UID_SIZE+2],hash[32];memcpy(seed,board_uid,NVF_BOARD_UID_SIZE);seed[NVF_BOARD_UID_SIZE]=channel;seed[NVF_BOARD_UID_SIZE+1]=1;
    if(!io->sha256(seed,sizeof seed,hash))return 0;
    uint64_t slot=be64(hash)%604800;
    uint64_t start=(now-345600)/604800*604800+345600;
    uint64_t next=start+slot;if(next<=now)next+=604800;
    return next+jitter%301;
}
uint64_t nvf_update_retry(uint64_t now,unsigned attempt,uint32_t random) {
    uint64_t delay=attempt==0?3600:attempt==1?21600:86400;
    return now+delay+random%(delay/4+1);
}
uint64_t nvf_update_retry_after_error(uint64_t now,unsigned attempt,uint32_t random,unsigned error) {
    if(error==UP_NETWORK || error==UP_NOT_FOUND) {
        // Both hostnames can be on the same restarting server. Allow it to come
        // back before the usual hour-long backoff, including on a local mirror.
        if(attempt==0)return now+60+random%61;
        attempt--;
    }
    return nvf_update_retry(now,attempt,random);
}
uint64_t nvf_update_settle(uint64_t next_check,uint64_t now,const uint8_t board_uid[NVF_BOARD_UID_SIZE],unsigned channel,uint32_t jitter,const nvf_tuf_io_t *io) {
    if(next_check>now)return next_check;
    uint64_t weekly=nvf_update_weekly(now,board_uid,channel,jitter,io);
    return weekly>now?weekly:nvf_update_retry(now,0,jitter);
}
bool nvf_update_schedule_plausible(uint64_t next_check,uint64_t now) {
    return next_check<=now || next_check-now<=NVF_UPDATE_SCHEDULE_HORIZON_S;
}
uint64_t nvf_update_install_retry(uint64_t now,unsigned attempts,uint32_t random) {
    return attempts==0?now+300:nvf_update_retry(now,attempts-1,random);
}
bool nvf_update_staged_current(const nvf_update_status_t *s,uint64_t now) {
    return s->staged.sequence && s->last_check && !s->retry && s->next_check>now &&
        s->available.sequence==s->staged.sequence && s->available.generation==s->staged.generation &&
        !memcmp(s->available.hash,s->staged.hash,32);
}
void nvf_update_encode_status(const nvf_update_status_t *s,unsigned profile,uint8_t p[140]) {
    memset(p,0,140);p[0]=1;p[1]=s->mode;p[2]=s->channel+1;p[3]=s->state;p[4]=s->security;p[5]=(uint8_t)profile;
    put(p+6,s->layout,2);put(p+8,s->running,8);put(p+16,s->available.sequence,8);put(p+24,s->staged.sequence,8);put(p+32,s->failed,8);
    put(p+40,s->received,4);put(p+44,s->staged.sequence?s->staged.length:s->available.length,4);
    put(p+48,s->last_check,8);put(p+56,s->next_check,8);put(p+64,s->last_command,8);
    put(p+72,s->error/1000,2);put(p+74,s->error%1000,2);
    const nvf_update_release_t *r=s->staged.sequence?&s->staged:&s->available;
    memcpy(p+76,r->boot_key,32);memcpy(p+108,r->release_key,32);
}
const char *nvf_update_error_name(unsigned error) {
    switch(error) {
#define NVF_UPDATE_ERROR(symbol,domain,reason,name) case symbol:return name;
#include "update_errors.inc"
#undef NVF_UPDATE_ERROR
    default:return "UPDATE_UNKNOWN_ERROR";
    }
}
unsigned nvf_update_initial_mode(unsigned profile,bool hardware_known) {
    return hardware_known && (profile==UP_PROFILE_OPEN || profile==UP_PROFILE_TRUSTED) ? UP_INSTALL : UP_MANUAL;
}
unsigned nvf_update_chip_profile(bool secure_boot,bool flash_encrypted,bool release_encryption) {
    if(secure_boot && flash_encrypted && release_encryption)return UP_PROFILE_TRUSTED;
    if(!secure_boot && !flash_encrypted && !release_encryption)return UP_PROFILE_OPEN;
    return 0;
}
nvf_update_notice_t nvf_update_notice_for(nvf_update_notice_t old,uint64_t release,unsigned channel,uint64_t now) {
    if(release && old.release!=release) {
        uint64_t due=now+(channel==2?300:3600);
        old.release=release;
        if(due>old.install_after)old.install_after=due;
    }
    return old;
}
