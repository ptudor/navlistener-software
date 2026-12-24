#include "sbf_upgrade.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>

static int64_t clock_ms;
static const char *reply;
static size_t offset, fail_at;
static uint8_t payload[2951209];
static bool entered, binary;
static int64_t now(void) { return clock_ms; }
static int read_bytes(uint8_t *dst, size_t size)
{
    assert(size && entered);
    clock_ms += 20;
    if (!*reply) return 0;
    *dst = (uint8_t)*reply++;
    return 1;
}
static bool write_bytes(const uint8_t *data, size_t n)
{
    if (!entered) {
        assert(n == strlen("exeResetReceiver, Upgrade, none\r"));
        assert(!memcmp(data, "exeResetReceiver, Upgrade, none\r", n));
        entered = true;
        return true;
    }
    assert(binary && n > 0 && n <= 512 && offset + n <= sizeof payload);
    if (offset == fail_at) return false;
    assert(!memcmp(data, payload + offset, n));
    offset += n;
    clock_ms += 46;
    return true;
}
static bool enable(void) { return binary = true; }
static bool run(const char *response, size_t fail)
{
    const sbf_upgrade_io_t io = {now, read_bytes, write_bytes, enable};
    clock_ms = offset = 0;
    entered = binary = false;
    reply = response;
    fail_at = fail;
    return sbf_upgrade_transfer(&io, payload, sizeof payload);
}
int main(void)
{
    sbf_setup_t from = {.product="mosaic-G5 P3", .serial="test", .version="1.0.0"};
    sbf_setup_t to = from;
    assert(sbf_upgrade_source(&from) && !sbf_upgrade_verified(&from, &to));
    strcpy(to.version, "1.1.0");
    assert(sbf_upgrade_verified(&from, &to) && !sbf_upgrade_source(&to));
    to.serial[0] = 'x';
    assert(!sbf_upgrade_verified(&from, &to));
    strcpy(from.product, "mosaic-G5");
    assert(!sbf_upgrade_source(&from));
    for (size_t i = 0; i < sizeof payload; ++i) payload[i] = (uint8_t)(i * 7);
    assert(!run("$R? refused\r\nCOM2>", SIZE_MAX) && !offset && !binary);
    assert(!run("Ready for SUF down", SIZE_MAX) && !offset);
    assert(!run("Ready for SUF download ...", 1024) && offset == 1024);
    assert(!run("Ready for SUF download ...COM2>", SIZE_MAX) && offset < sizeof payload);
    assert(run("echo\r\nReady for SUF download ...\r\n10% 20% 30%", SIZE_MAX));
    assert(offset == sizeof payload && clock_ms > 200000);
    puts("P3 version, loader response, timeout, interruption and full binary transfer passed");
}
