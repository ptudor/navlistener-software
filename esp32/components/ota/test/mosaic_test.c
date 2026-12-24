// Exercise the actual partition, transfer and decision logic. The fake
// transport fragments reads and the digest stub recognizes one test input.
#include "update_runtime.h"
#include "update_memory.h"
#include "ota_https.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>

#define REPO_URL "https://%s%s"
#define ESP_LOGI(...) ((void)0)
#define esp_partition_t test_partition
typedef struct { size_t size, address; bool encrypted; } test_partition;
typedef int esp_partition_mmap_handle_t;
enum { ESP_PARTITION_TYPE_DATA=1, ESP_PARTITION_SUBTYPE_DATA_LITTLEFS=0x83, ESP_PARTITION_MMAP_DATA=0 };
static test_partition slot = {.size=0x340000, .address=0xc40000};
static uint8_t flash[0x340000];
static size_t consumed, cutoff;
static int status = 200;
static bool cancelled, persisted, device_ok, fail_save;
static unsigned installs;
static bool unverified;
static nvf_update_hooks_t hooks;
static struct { nvf_update_status_t status; bool command_pending; } record;
static const char checked_host[] = "updates.example.invalid";
static uint64_t verified_until = 200;
static bool is_cancelled(void) { return cancelled; }
static bool persist(void) { persisted = !record.command_pending; return !fail_save; }
static bool bind_release(uint64_t n, bool selecting) { return n==32 && selecting; }
static bool check(void) { return true; }
static void publish(void) {}
static void failure(unsigned err,bool retry) { assert(!retry); record.status.error=err; }
static bool connected(void) { return true; }
static uint64_t command_time(void) { return 100; }
static uint64_t clock_now(void) { return 100; }
int64_t esp_timer_get_time(void) { return 100; }
const char *nvf_update_catalog_path(unsigned n) { assert(n==UP_CATALOG_FIELD); return "/firmware/v1/"; }

static const test_partition *esp_partition_find_first(int type,int sub,const char *label) {
    assert(type==1 && sub==0x83 && !strcmp(label,"spool"));
    return &slot;
}
static int esp_partition_read(const test_partition *p,size_t off,void *b,size_t n) {
    assert(p==&slot && off+n<=p->size); memcpy(b,flash+off,n); return 0;
}
static int esp_partition_write(const test_partition *p,size_t off,const void *b,size_t n) {
    assert(p==&slot && off+n<=p->size);
    for(size_t i=0;i<n;i++)assert(flash[off+i]==255);
    memcpy(flash+off,b,n);return 0;
}
static int esp_partition_erase_range(const test_partition *p,size_t off,size_t n) {
    assert(p==&slot && off+n<=p->size && off>=4096 && off%4096==0 && n==4096);
    memset(flash+off,255,n);return 0;
}
static int esp_partition_mmap(const test_partition *p,size_t o,size_t n,int m,const void **b,int *h) {
    assert(p==&slot && !o && n<=p->size && !m);*h=1;*b=flash;return 0;
}
static void esp_partition_munmap(int h) {assert(h==1);}
static bool sha256(const void *,size_t,uint8_t *);
#include "../src/update_mosaic.h"

static bool sha256(const void *b,size_t n,uint8_t *digest) {
    assert(n==P3_LENGTH);
    for(size_t i=0;i<n;i++) if(((const uint8_t*)b)[i]!=(uint8_t)(i*11))return false;
    for(size_t i=0;i<32;i++) {
        unsigned v;
        assert(sscanf(p3_digest+i*2,"%02x",&v)==1);
        digest[i]=(uint8_t)v;
    }
    return true;
}
esp_err_t nvf_ota_https_open(nvf_ota_https_t *c,const char *url,int size) {
    assert(strstr(url,"/targets/receivers/") && strstr(url,p3_digest) && size==4096);
    consumed=0;c->client=c;c->length=P3_LENGTH;return 0;
}
void nvf_ota_https_close(nvf_ota_https_t *c) {c->client=NULL;}
int esp_http_client_get_status_code(void *c) {assert(c);return status;}
bool esp_http_client_is_chunked_response(void *c) {assert(c);return false;}
bool esp_http_client_is_complete_data_received(void *c) {assert(c);return consumed==P3_LENGTH;}
int esp_http_client_read(void *c,char *data,int n) {
    assert(c && n>0);
    if(consumed>=cutoff)return -1;
    if(n>409)n=409;
    for(int i=0;i<n;i++)data[i]=(char)(consumed++*11);
    return n;
}
static bool receiver(const uint8_t *b,size_t n) {
    if(!b)return device_ok;
    assert(b==flash+4096 && n==P3_LENGTH && persisted && !record.command_pending);
    installs++;return !unverified;
}
int main(void) {
    hooks.device.profile=UP_CATALOG_FIELD;hooks.device.hardware_known=true;
    hooks.mosaic=receiver;hooks.durable_link=connected;
    record.status.running=record.status.available.sequence=32;
    record.status.available.generation=13;record.status.layout=3;
    nvf_update_command_t a={.action=UP_P3_STAGE_110,.release=32,.generation=13,.expires=125};
    nvf_update_command_t b=a;b.action=UP_P3_INSTALL_110;
    memset(flash,255,sizeof flash);cutoff=P3_LENGTH;
    assert(!mosaic_job(&a) && flash[0]==255);
    device_ok=true;slot.address++;
    assert(!mosaic_job(&a) && flash[0]==255);
    slot.address--;status=302;assert(!mosaic_job(&a));
    status=200;flash[16384]=0;assert(!mosaic_job(&a) && flash[0]==255);
    flash[16384]=255;cutoff=15000;
    assert(!mosaic_job(&a) && !mosaic_job(&b));
    cutoff=P3_LENGTH;assert(mosaic_job(&a) && consumed==P3_LENGTH && !installs);
    flash[4096+P3_LENGTH-1]^=1;
    assert(!mosaic_job(&b) && record.status.error==UP_ARTIFACT && !installs);
    assert(mosaic_job(&a));
    b.generation--;assert(!mosaic_job(&b));b.generation++;
    b.expires=99;assert(!mosaic_job(&b));b.expires=125;
    cancelled=true;assert(!mosaic_job(&b));cancelled=false;
    fail_save=true;assert(!mosaic_job(&b) && !installs);fail_save=false;
    record.command_pending=true;persisted=false;
    unverified=true;
    assert(!mosaic_job(&b) && record.status.error==UP_RECEIVER_UNVERIFIED && installs==1);
    assert(!record.command_pending);
    unverified=false;record.command_pending=true;persisted=false;
    assert(mosaic_job(&b) && installs==2);
    puts("P3 flash staging, scope, truncation, corruption, expiry and durable handoff passed");
}
