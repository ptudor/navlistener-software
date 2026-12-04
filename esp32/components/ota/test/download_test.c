// Fault injection through the real download/verification/selection code.
// The transport, digest primitive and flash are deterministic facades; this
// tests state transitions, not physical flash electronics or TLS cryptography.
#include "ota_download.h"
#include "ota_https.h"
#include "nvf_board.h"
#include "idf.h"
#include <assert.h>
#include <setjmp.h>
#include <stdio.h>
#include <string.h>
static uint8_t image[700], flash[700];
static esp_partition_t running = {0, 0, 0x400000}, slot = {0, 16, 0x400000};
static const esp_app_desc_t app = {.project_name = "navfeeder-esp"};
static size_t offset, written;
static int selected, begun, ended, aborted, complete, chunked, http_status;
static int short_read, fail_write, fail_end, steps, cut_at;
static int64_t reported_length, fake_time;
static int64_t erase_cost;
static bool slow;
static int64_t read_cost;      // extra clock per data read: a slower link than `slow`
static int stall_reads;        // socket timeouts (10 s, no data) delivered once the body is under way
static int64_t pressure_cost;  // clock the progress callback spends paused for spool pressure
static int progress_calls;
static int attempts, primary_failure;
static const char *expected_urls[2];
static bool encoded_response;
static jmp_buf reboot;
static void boundary(void) { if (++steps == cut_at) longjmp(reboot, 1); }
const esp_partition_t *esp_ota_get_running_partition(void) { return &running; }
const esp_partition_t *esp_ota_get_next_update_partition(const esp_partition_t *p) { (void)p; return &slot; }
const esp_partition_t *esp_ota_get_boot_partition(void) { return &running; }
const esp_app_desc_t *esp_app_get_description(void) { return &app; }
esp_err_t esp_ota_begin(const esp_partition_t *p,size_t n,esp_ota_handle_t *h)
{ assert(p == &slot && n == sizeof image); boundary(); fake_time+=erase_cost; written=0; begun++; *h = 1; return ESP_OK; }
esp_err_t esp_ota_write(esp_ota_handle_t h,const void *data,size_t n)
{
    assert(h == 1 && begun && written+n <= sizeof flash); boundary();
    if (fail_write) return ESP_FAIL;
    memcpy(flash+written,data,n); written += n; boundary(); return ESP_OK;
}
esp_err_t esp_ota_end(esp_ota_handle_t h)
{ assert(h == 1 && written == sizeof image); boundary(); ended++; return fail_end ? ESP_FAIL : ESP_OK; }
esp_err_t esp_ota_abort(esp_ota_handle_t h) { assert(h == 1); aborted++; return ESP_OK; }
esp_err_t esp_ota_set_boot_partition(const esp_partition_t *p)
{ assert(p == &slot && ended && complete && !memcmp(flash,image,sizeof image)); boundary(); selected=1; boundary(); return ESP_OK; }
static const char *configured_mirror="example.invalid";
static int credential_choices=1, missing_proof, closed, requests, rejected_choice=-1;
// A TLS 1.3 server closes this credential's connection after the handshake, without a response.
static int refused_choice=-1;
static bool refuse_all, header_timeout;
static unsigned prepared_choice;
static esp_http_client_config_t current_config;
static int mock_attach(void *p) { (void)p; return ESP_OK; }
static const unsigned mock_key = 1;
static const char mock_cert[] = "bench DER";
static bool omit_key;
int nvf_ota_tls_prepare(unsigned choice, esp_http_client_config_t *cfg)
{
    prepared_choice = choice;
    cfg->crt_bundle_attach = mock_attach;
    cfg->client_key = omit_key ? NULL : &mock_key;
    cfg->client_cert_der = mock_cert;
    cfg->client_cert_len = sizeof mock_cert;
    return credential_choices;
}
bool nvf_ota_tls_proved(void) { return !missing_proof; }
void nvf_ota_tls_release(void) {}
esp_err_t nvf_update_get_mirror(char *host,size_t cap)
{ assert(strlen(configured_mirror)<cap);strcpy(host,configured_mirror);return ESP_OK; }
esp_err_t esp_http_client_close(esp_http_client_handle_t h) { (void)h;closed=1;return ESP_OK; }
esp_http_client_handle_t esp_http_client_init(const esp_http_client_config_t *c)
{
    assert(c->disable_auto_redirect && c->transport_type == HTTP_TRANSPORT_OVER_SSL && c->crt_bundle_attach);
    assert(c->crt_bundle_attach==mock_attach && c->tls_version==ESP_HTTP_CLIENT_TLS_VER_TLS_1_2);
    assert(c->client_key == &mock_key && c->client_cert_der == mock_cert && c->client_cert_len == sizeof mock_cert);
    current_config=*c;closed=0;attempts++; offset=0;
    if(encoded_response){esp_http_client_event_t e={HTTP_EVENT_ON_HEADER,"Content-Encoding","gzip",c->user_data,(void*)1};c->event_handler(&e);}
    if (primary_failure) assert(attempts<=2 && !strcmp(c->url,expected_urls[attempts-1]));
    return (void*)1;
}
esp_err_t esp_http_client_set_header(esp_http_client_handle_t h,const char *name,const char *value)
{ (void)h;assert(!strcmp(name,"Accept-Encoding") && !strcmp(value,"identity"));return ESP_OK; }
esp_err_t esp_http_client_open(esp_http_client_handle_t h,int n)
{
    (void)n; boundary();
    if ((primary_failure == 1 && attempts == 1) || (int)prepared_choice==rejected_choice) return ESP_FAIL;
    esp_http_client_event_t event={.event_id=HTTP_EVENT_ON_CONNECTED,.user_data=current_config.user_data,.client=h};
    current_config.event_handler(&event);
    if (closed) return ESP_FAIL;
    ++requests;return ESP_OK;
}
int64_t esp_http_client_fetch_headers(esp_http_client_handle_t h)
{
    (void)h;
    if (refuse_all || (int)prepared_choice==refused_choice) return ESP_FAIL;
    return header_timeout ? -ESP_ERR_HTTP_EAGAIN : reported_length;
}
int esp_http_client_get_status_code(esp_http_client_handle_t h)
{ (void)h; return primary_failure == 2 && attempts == 1 ? 503 : http_status; }
bool esp_http_client_is_chunked_response(esp_http_client_handle_t h) { (void)h; return chunked; }
int esp_http_client_read(esp_http_client_handle_t h,char *out,int n)
{
    (void)h; boundary();
    if (stall_reads > 0 && offset >= 350) { stall_reads--; fake_time += 10000000; return -ESP_ERR_HTTP_EAGAIN; }
    if (slow) fake_time += 11000000;
    fake_time += read_cost;
    if (short_read && offset >= 350) return 0;
    if (primary_failure == 3 && attempts == 1 && offset >= 350) return 0;
    if (primary_failure == 4 && attempts == 1 && offset >= 350) return -1;
    if (n > 37) n = 37; // exercise fragmented headers and final short chunks
    if ((size_t)n > sizeof image-offset) n = sizeof image-offset;
    memcpy(out,image+offset,n); offset += n; return n;
}
bool esp_http_client_is_complete_data_received(esp_http_client_handle_t h) { (void)h; return complete && offset == sizeof image; }
void esp_http_client_cleanup(esp_http_client_handle_t h) { (void)h; }
int64_t esp_timer_get_time(void) { return fake_time; }
void vTaskDelay(int n) { (void)n; }
int psa_hash_setup(psa_hash_operation_t *c,int n) { (void)n; c->value = 0; return 0; }
int psa_hash_update(psa_hash_operation_t *c,const uint8_t *p,size_t n)
{ for (size_t i=0;i<n;i++) c->value = c->value * 33 + p[i]; return 0; }
int psa_hash_finish(psa_hash_operation_t *c,uint8_t *out,size_t capacity,size_t *length)
{ assert(capacity >= 32); *length = 32; for (unsigned i=0;i<32;i++) out[i] = c->value >> ((i%4)*8); return 0; }
int psa_hash_abort(psa_hash_operation_t *c) { (void)c; return 0; }
void spool_stats(uint64_t *n,uint64_t *d,size_t *c) { (void)d;(void)c; *n = 42; }
uint64_t spool_acked(void) { return 42; }
static nvf_ota_request_t request;
static void rehash(void);
// A progress callback that pauses for spool pressure, as update_runtime's does.
static bool paused_for_pressure(size_t received, size_t total, void *context)
{ (void)received; (void)total; (void)context; progress_calls++; fake_time += pressure_cost; return true; }
static void reset(void)
{
    offset=written=0; fake_time=1000; slow=false; read_cost=0; stall_reads=0; pressure_cost=0; progress_calls=0;
    encoded_response=false; selected=begun=ended=aborted=0; complete=1; chunked=0; http_status=200;
    short_read=fail_write=fail_end=steps=cut_at=attempts=primary_failure=0; reported_length=sizeof image; slot.subtype=16;
    request.expected_length=sizeof image; erase_cost=0;
    memset(image,0,sizeof image); memset(flash,0xee,sizeof flash);
    image[0]=0xe9; image[1]=1; image[12]=9;
    memcpy(image+32,"\x32\x54\xcd\xab",4); strcpy((char*)image+80,"navfeeder-esp");
    memcpy(image+288,"NVFOTA1",8); image[296]=2;image[297]=image[298]=1;image[300]=3;
    strcpy(request.url,*configured_mirror ? "https://example.invalid/app.bin" : "https://firmware.intsat.net/app.bin");
    rehash();
}
static void rehash(void)
{
    psa_hash_operation_t sha = PSA_HASH_OPERATION_INIT;
    size_t length;
    psa_hash_update(&sha,image,sizeof image); psa_hash_finish(&sha,request.hash,sizeof request.hash,&length);
}
int main(void)
{
    nvf_board_set_device(NVF_BOARD_ID_NEO, "gnss-color-neo");
    reset(); assert(nvf_ota_download(&request) == ESP_OK && selected && ended && !aborted);
    int boundaries = steps;
    reset(); request.hash[0]^=1; assert(nvf_ota_download(&request) != ESP_OK && !selected && aborted && !ended);
    reset(); image[12]=13; assert(nvf_ota_download(&request) != ESP_OK && !begun && !selected);
    reset(); image[299]=1; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    // A NEO device never installs another board's image (byte 297 is the board ID), and
    // installs the universal image (board 0).
    for (uint8_t board = 0; board < 6; board++) {
        reset(); image[297]=board; rehash();
        if (board == NVF_BOARD_ID_NEO || board == NVF_BOARD_ID_UNIVERSAL)
            assert(nvf_ota_download(&request) == ESP_OK && selected);
        else assert(nvf_ota_download(&request) != ESP_OK && !begun);
    }
    // A device whose manifest names no board installs only the universal image.
    nvf_board_set_device(0, NULL);
    reset(); assert(nvf_ota_download(&request) != ESP_OK && !begun);
    reset(); image[297]=NVF_BOARD_ID_UNIVERSAL; rehash(); assert(nvf_ota_download(&request) == ESP_OK && selected);
    nvf_board_set_device(NVF_BOARD_ID_NEO, "gnss-color-neo");
    reset(); reported_length=0x400001; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    reset(); reported_length=200; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    reset(); reported_length--; assert(nvf_ota_stage(&request,true,NULL,NULL) == ESP_ERR_INVALID_SIZE && !begun);
    reset(); request.expected_length=0; assert(nvf_ota_download(&request) == ESP_OK && selected);
    reset(); erase_cost=35000000; assert(nvf_ota_stage(&request,true,NULL,NULL) == ESP_OK && ended && !selected);
    reset(); http_status=302; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    reset(); chunked=1; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    reset(); encoded_response=true; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    reset(); assert(nvf_ota_stage(&request,true,NULL,NULL)==ESP_OK && ended && !selected);
    // Deadlines. A link that keeps delivering completes however slowly, within the 30-minute
    // cap on one attempt: 19 reads of 37 bytes at 11 s each is 209 s, past the old 180 s.
    reset(); slow=true; assert(nvf_ota_download(&request) == ESP_OK && selected && attempts == 1);
    // Slower still, 131 s per read, runs past the cap: the attempt times out (this URL has
    // no secondary origin, so that is the whole download).
    reset(); slow=true; read_cost=120000000; assert(nvf_ota_download(&request) == ESP_ERR_TIMEOUT && aborted == 1 && !selected && attempts == 1);
    // Socket timeouts that deliver nothing are waited out: two (20 s) are a hiccup and the
    // transfer completes; four (40 s) exceed the 30 s stall deadline.
    reset(); stall_reads=2; assert(nvf_ota_download(&request) == ESP_OK && selected && attempts == 1 && !aborted);
    reset(); stall_reads=4; assert(nvf_ota_download(&request) == ESP_ERR_TIMEOUT && aborted == 1 && !selected && attempts == 1);
    // A timed-out attempt on a published origin is repeated once, from byte zero, on the
    // secondary origin, which here stalls the same way.
    configured_mirror="";
    reset(); stall_reads=8; strcpy(request.url,"https://firmware.intsat.net/firmware/v1/app.bin");
    assert(nvf_ota_download(&request) == ESP_ERR_TIMEOUT && aborted == 2 && !selected && attempts == 2);
    // A pause for spool pressure longer than the stall deadline, on every read of a slow
    // link, is not transfer time: the staging completes.
    reset(); slow=true; pressure_cost=35000000;
    assert(nvf_ota_stage(&request,true,paused_for_pressure,NULL) == ESP_OK && ended && !selected && progress_calls > 10);
    reset(); short_read=1; assert(nvf_ota_download(&request) != ESP_OK && aborted && !selected);
    reset(); fail_write=1; assert(nvf_ota_download(&request) != ESP_OK && aborted && !selected);
    reset(); fail_end=1; assert(nvf_ota_download(&request) != ESP_OK && ended && !aborted && !selected);
    reset(); complete=0; assert(nvf_ota_download(&request) == ESP_ERR_INVALID_RESPONSE && aborted && !selected);
    reset(); slot.subtype=0; assert(nvf_ota_download(&request) != ESP_OK && !begun);
    const char *origins[]={"https://firmware.intsat.net:443/firmware/v1/app.bin?build=1",
                          "https://firmware.intsat.space:443/firmware/v1/app.bin?build=1"};
    for (unsigned first=0; first<2; first++) {
        expected_urls[0]=origins[first];expected_urls[1]=origins[1-first];
        for (int failure=1; failure<=4; failure++) {
            reset();primary_failure=failure;strcpy(request.url,expected_urls[0]);
            assert(nvf_ota_stage(&request,true,NULL,NULL)==ESP_OK && ended && !selected && attempts==2);
            assert(aborted==(failure>=3));
            reset();primary_failure=failure;strcpy(request.url,expected_urls[0]);
            assert(nvf_ota_download(&request)==ESP_OK && selected && attempts==2);
        }
        reset();primary_failure=1;strcpy(request.url,expected_urls[0]);
        assert(nvf_ota_stage(&request,false,NULL,NULL)!=ESP_OK && attempts==1 && !selected);
    }
    // Both hostnames close halfway through the response. On the scheduled retry
    // the server is back and the first write replaces the partial inactive slot.
    reset(); strcpy(request.url,origins[0]); short_read=1;
    assert(nvf_ota_download(&request)==ESP_ERR_INVALID_RESPONSE && attempts==2 && aborted==2);
    assert(written>0 && written<sizeof image && !ended && !selected);
    short_read=0;
    assert(nvf_ota_download(&request)==ESP_OK && attempts==3 && ended==1 && selected==1);
    assert(!memcmp(flash,image,sizeof image));
    reset(); strcpy(request.url,"https://firmware.intsat.net/app.bin"); fail_write=1;
    assert(nvf_ota_download(&request) != ESP_OK && attempts == 1 && !selected);
    reset(); strcpy(request.url,"https://firmware.intsat.net/app.bin"); request.hash[0]^=1;
    assert(nvf_ota_download(&request) != ESP_OK && attempts == 2 && !selected && aborted == 2);
    configured_mirror="example.invalid";
    reset(); requests=0;credential_choices=0;
    assert(nvf_ota_download(&request)!=ESP_OK && !attempts && !requests && !begun);
    reset(); credential_choices=1;omit_key=true;
    assert(nvf_ota_download(&request)!=ESP_OK && !attempts && !requests && !begun);
    reset(); omit_key=false;missing_proof=1;
    assert(nvf_ota_download(&request)!=ESP_OK && !requests && !begun && !selected);
    reset(); missing_proof=0;strcpy(request.url,"https://example.invalid.attacker.invalid/image.bin");
    assert(nvf_ota_download(&request)!=ESP_OK && !attempts && !requests);
    reset(); strcpy(request.url,"https://example.invalid@third.invalid/image.bin");
    assert(nvf_ota_download(&request)!=ESP_OK && !attempts && !requests);
    reset(); credential_choices=2;rejected_choice=0;
    assert(nvf_ota_download(&request)==ESP_OK && attempts==2 && requests==1 && selected);
    // A credential refused only after the handshake gives way to the other one, which is
    // then preferred. The refused one opened a connection too, so two requests were sent.
    reset(); requests=0;rejected_choice=-1;
    int refused=refused_choice=(int)prepared_choice;
    assert(nvf_ota_download(&request)==ESP_OK && attempts==2 && requests==2 && selected && (int)prepared_choice!=refused);
    reset(); requests=0;
    assert(nvf_ota_download(&request)==ESP_OK && attempts==1 && requests==1 && (int)prepared_choice!=refused);
    refused_choice=-1;
    // Refused whichever credential is presented: each is tried once and nothing is written.
    reset(); refuse_all=true;
    assert(nvf_ota_download(&request)!=ESP_OK && attempts==2 && !begun && !selected);
    refuse_all=false;
    // A response that is only slow is no verdict on the credential: no other one is tried.
    reset();
    assert(nvf_ota_download(&request)==ESP_OK && attempts==1);
    unsigned preferred=prepared_choice;
    reset(); header_timeout=true;
    assert(nvf_ota_download(&request)!=ESP_OK && attempts==1 && prepared_choice==preferred && !begun && !selected);
    header_timeout=false;
    reset();
    assert(nvf_ota_download(&request)==ESP_OK && attempts==1 && prepared_choice==preferred && selected);
    credential_choices=1;
    for (int i=1;i<=boundaries;i++) {
        reset(); cut_at=i;
        if (setjmp(reboot) == 0) (void)nvf_ota_download(&request);
        // Either old boot selection, or the fully verified new image. Never
        // select incomplete data, and never write the running/factory slot.
        if (selected) assert(ended && written == sizeof image && !memcmp(flash,image,sizeof image));
    }
    printf("OTA download: errors and %d interrupted boundaries preserve boot selection\n", boundaries);
}
