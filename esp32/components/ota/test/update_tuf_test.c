#include "update_tuf.h"
#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <openssl/evp.h>
#include <openssl/pem.h>
#include <openssl/core_names.h>

static const char *directory;
static unsigned saves;
static nvf_tuf_trust_t persisted;
static int fetch(void *ctx,const char *path,size_t cap,char **data,size_t *length) {
    (void)ctx;char full[1024];snprintf(full,sizeof full,"%s/%s",directory,path);
    FILE *f=fopen(full,"rb");if(!f)return UP_NOT_FOUND;
    *data=malloc(cap+1);assert(*data);*length=fread(*data,1,cap+1,f);fclose(f);
    if(*length>cap){free(*data);*data=NULL;return UP_META_INVALID;}return UP_OK;
}
static bool sha(const void *data,size_t n,uint8_t hash[32]) {return EVP_Digest(data,n,hash,NULL,EVP_sha256(),NULL)==1;}
static bool public_key(const char *pem) {
    BIO *bio=BIO_new_mem_buf(pem,-1);EVP_PKEY *key=PEM_read_bio_PUBKEY(bio,NULL,NULL,NULL);BIO_free(bio);
    char group[80];size_t length=0;
    bool ok=key && EVP_PKEY_is_a(key,"EC") && EVP_PKEY_get_utf8_string_param(key,OSSL_PKEY_PARAM_GROUP_NAME,group,sizeof group,&length)==1 &&
        (!strcmp(group,"prime256v1") || !strcmp(group,"P-256"));
    EVP_PKEY_free(key);return ok;
}
static bool verify(const char *pem,const uint8_t *sig,size_t size,const void *bytes,size_t length) {
    BIO *bio=BIO_new_mem_buf(pem,-1);EVP_PKEY *key=PEM_read_bio_PUBKEY(bio,NULL,NULL,NULL);BIO_free(bio);
    EVP_MD_CTX *ctx=EVP_MD_CTX_new();bool ok=public_key(pem) && key && ctx && EVP_DigestVerifyInit(ctx,NULL,EVP_sha256(),NULL,key)==1 && EVP_DigestVerify(ctx,sig,size,bytes,length)==1;
    EVP_MD_CTX_free(ctx);EVP_PKEY_free(key);return ok;
}
static bool save(void *ctx,const nvf_tuf_trust_t *trust){(void)ctx;assert(trust->root_length>0 && trust->root_length<=8192);persisted=*trust;saves++;return true;}
int main(int argc,char **argv) {
    if(argc==4 && !strcmp(argv[1],"--json")) {
        uj_doc doc;bool valid=uj_parse(&doc,argv[2],strlen(argv[2]));
        if(valid){size_t length;char *canonical=uj_canonical(&doc,uj_root(&doc),&length);assert(canonical);fwrite(canonical,1,length,stdout);free(canonical);uj_free(&doc);}
        return valid==(atoi(argv[3])!=0)?0:1;
    }
    assert(argc>=3);directory=argv[1];char *bytes=NULL;size_t length=0;
    assert(fetch(NULL,"metadata/1.root.json",8192,&bytes,&length)==UP_OK);
    uint64_t expires=0;nvf_tuf_trust_t trust;nvf_tuf_io_t io={.valid_until=&expires,.fetch=fetch,.sha256=sha,.public_key=public_key,.verify=verify,.save=save};
    unsigned profile=UP_PROFILE_TEST;
    uint16_t hardware_revision = 1;
    // --family= sets the device's board family; empty is a device whose manifest names none.
    // --now= sets the device clock in Unix seconds, so a repository can be checked past an expiry.
    const char *family="gnss-color-neo";bool family_given=false;uint64_t now=1800000000;
    // --second-now= sets the device clock for the second refresh, --second-trusted marks it as
    // the board's GNSS/RTC time rather than SNTP, and --third=<expected> runs a third refresh
    // at the harness's correct time against the second directory.
    uint64_t second_now=0;bool second_trusted=false,third_given=false;int third=0;
    while(argc>3 && !strncmp(argv[argc-1],"--",2)) {
        const char *option=argv[--argc];
        if(!strncmp(option,"--profile=",10)) {
            for(profile=UP_PROFILE_TRUSTED;profile<=UP_CATALOG_FIELD && strcmp(option+10,nvf_update_profile_name(profile));profile++);
            assert(profile<=UP_CATALOG_FIELD);
        } else if(!strncmp(option,"--hardware=",11)) {
            unsigned hw;
            for(hw=UP_PROFILE_TRUSTED;hw<=UP_PROFILE_TEST && strcmp(option+11,nvf_update_profile_name(hw));hw++);
            profile=nvf_update_catalog(hw);
            assert(profile && nvf_update_catalog_path(profile));
            assert(!strcmp(nvf_update_catalog_path(profile), hw==UP_PROFILE_TEST ? "/firmware/test/v1/" : "/firmware/v1/"));
        } else if(!strncmp(option,"--family=",9)) {
            family=option[9]?option+9:NULL;family_given=true;
        } else if (!strncmp(option, "--revision=", 11)) {
            const char *value = option + 11;
            char *end;
            unsigned long revision = strtoul(value, &end, 10);
            if (*value < '0' || *value > '9' || *end || revision > UINT16_MAX) return 2;
            hardware_revision = (uint16_t)revision;
        } else if(!strncmp(option,"--now=",6)) {
            now=strtoull(option+6,NULL,10);assert(now);
        } else if(!strncmp(option,"--second-now=",13)) {
            second_now=strtoull(option+13,NULL,10);assert(second_now);
        } else if(!strcmp(option,"--second-trusted")) {
            second_trusted=true;
        } else if(!strncmp(option,"--third=",8)) {
            third=atoi(option+8);third_given=true;
        } else return 2;
    }
    int err=nvf_tuf_initialize(&trust,bytes,length,profile,&io);free(bytes);
    if(err){printf("initialize=%d\n",err);return err==atoi(argv[2])?0:1;}
    persisted=trust;
    nvf_update_device_t device={.now=now,.hardware_known=true,.hardware_revision=hardware_revision,.layout=3,.profile=profile,
        .board_family=family,.board_uid={0,3,16,0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15}};
    nvf_update_release_t result;
    nvf_tuf_trust_t initial=trust;
    err=nvf_tuf_refresh(&trust,2,&device,&result,&io);
    assert(err ? expires==0 : expires>now && expires<UINT64_MAX);
    printf("refresh=%d sequence=%llu saves=%u\n",err,(unsigned long long)result.sequence,saves);
    if(err==UP_OK)printf("generation=%llu\n",(unsigned long long)result.generation);
    if(err==UP_OK && !family_given){
        // A release for one board is never eligible on another. These extra refreshes
        // must not disturb the persisted state the second-refresh case reads.
        nvf_tuf_trust_t kept=persisted,other=initial;unsigned kept_saves=saves;
        nvf_update_device_t zed=device;nvf_update_release_t ignored;
        zed.board_family="gnss-color-zed-x20";assert(nvf_tuf_refresh(&other,2,&zed,&ignored,&io)==UP_INELIGIBLE);
        other=initial;zed.board_family=NULL;assert(nvf_tuf_refresh(&other,2,&zed,&ignored,&io)==UP_INELIGIBLE);
        persisted=kept;saves=kept_saves;
    }
    if(err!=atoi(argv[2]))return 1;
    if(argc>3) {
        trust=persisted;directory=argv[3];
        if(second_now)device.now=second_now;
        device.now_trusted=second_trusted;
        err=nvf_tuf_refresh(&trust,2,&device,&result,&io);
        printf("second=%d trusted_time=%llu\n",err,(unsigned long long)persisted.trusted_time);
        if(err==UP_OK)printf("generation=%llu\n",(unsigned long long)result.generation);
        if(err!=atoi(argv[4]))return 1;
        if(!third_given)return 0;
        trust=persisted;device.now=1800000000;device.now_trusted=false;
        err=nvf_tuf_refresh(&trust,2,&device,&result,&io);
        printf("third=%d trusted_time=%llu\n",err,(unsigned long long)persisted.trusted_time);
        return err==third?0:1;
    }
    return 0;
}
