#include "mirror.h"
#include "sbf.h"
#include "sbf_control.h"
#include "ubx.h"
#include <arpa/inet.h>
#include <assert.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <unistd.h>

static mirror_t bus;
static unsigned emitted;
static void emit(const uint8_t *bytes, size_t n, void *ctx)
{
    (void)ctx;
    assert(bytes && n > 0);
    emitted++;
}

static uint64_t now(void) { return 1; }
static void observe(uint8_t cls, uint8_t id, const uint8_t *body, size_t n, void *ctx)
{
    mirror_ubx(ctx, cls, id, body, n);
}
static void block(const uint8_t *b, size_t n, void *ctx)
{
    mirror_sbf(ctx, b, n);
}

static void policy(void)
{
    mirror_config_t c;
    const char *bad[] = {"", "0.0.0.0", "127.0.0.1", "224.0.0.1", "255.255.255.255", "256.0.0.1",
        "192.0.2", "192.0.2.1:8080", "192.0.2.01", "192.0.2.1 80", "192.0.2.1 65536", "192.0.2.1 10000 extra"};
    for (unsigned i = 0; i < sizeof bad / sizeof *bad; i++) assert(!mirror_parse(bad[i], &c));
    assert(mirror_parse("192.0.2.2", &c) && c.port == MIRROR_PORT);
    assert(mirror_parse("192.0.2.2 12345", &c) && c.port == 12345);
    uint32_t local = inet_addr("192.0.2.1"), mask = inet_addr("255.255.255.0");
    assert(mirror_on_link(c.peer, local, mask));
    assert(!mirror_on_link(local, local, mask) && !mirror_on_link(c.peer, local, 0));
    assert(!mirror_on_link(c.peer, local, inet_addr("255.0.255.0")));
    assert(!mirror_on_link(inet_addr("192.0.2.0"), local, mask));
    assert(!mirror_on_link(inet_addr("192.0.2.255"), local, mask));
    assert(!mirror_on_link(inet_addr("192.0.3.2"), local, mask));
}

static void drain(mirror_reader_t *r, const uint8_t *want, size_t n)
{
    const uint8_t *p;
    while (n) {
        int ready = mirror_peek(r, &p);
        assert(ready > 0);
        size_t take = ready > 509 ? 509 : (size_t)ready;
        assert(take <= n && !memcmp(want, p, take));
        mirror_consume(r, take);
        want += take;
        n -= take;
    }
    assert(mirror_peek(r, &p) == 0);
}

static void ubx_check(uint8_t *f, size_t n)
{
    f[n - 2] = f[n - 1] = 0;
    for (size_t i = 2; i < n - 2; i++) { f[n - 2] += f[i]; f[n - 1] += f[n - 2]; }
}

static void streams(void)
{
    mirror_reader_t *a = &bus.readers[0], *b = &bus.readers[1];
    const uint8_t *p;
    ubx_parser_t parser;
    ubx_parser_init(&parser, emit, now, NULL);
    parser.observe = observe;
    parser.observe_ctx = &bus;
    mirror_open(a);
    mirror_open(b);
    uint8_t f[8 + 16 + 32 * 255] = {0xb5, 0x62, 2, 0x15, 0xf0, 0x1f};
    f[6 + 11] = 255;
    f[6 + 13] = 1;
    for (size_t i = 22; i < sizeof f - 2; i++) f[i] = (uint8_t)i;
    ubx_check(f, sizeof f);
    f[7] ^= 1;
    ubx_parser_feed(&parser, f, sizeof f);
    f[7] ^= 1;
    mirror_ubx(&bus, 6, 0x8b, f, 12);
    mirror_ubx(&bus, 5, 1, f, 2);
    mirror_ubx(&bus, 10, 4, f, 40);
    assert(!mirror_peek(a, &p));
    for (int i = 0; i < 12; i++) {
        ubx_parser_feed(&parser, f, 151);
        assert(!mirror_peek(a, &p));
        ubx_parser_feed(&parser, f + 151, sizeof f - 151);
        drain(a, f, sizeof f);
    }
    assert(!emitted && !parser.oversize && parser.frames_valid == 12);
    assert(mirror_peek(b, &p) < 0);
    mirror_close(b);
    mirror_open(b);
    assert(!mirror_peek(b, &p));
    uint8_t nav[56] = {0xb5, 0x62, 2, 0x13, 48, 0, 7, 2, 0, 0, 10, 0, 2};
    ubx_check(nav, sizeof nav);
    ubx_parser_feed(&parser, nav, sizeof nav);
    assert(emitted == 1);
    drain(a, nav, sizeof nav);
    drain(b, nav, sizeof nav);
    mirror_close(b);

    sbf_reader_t reader;
    sbf_reader_init(&reader, block, NULL, NULL, &bus);
    uint8_t sbf[64] = {'$', '@', 0, 0, 0, 0, 64, 0};
    uint16_t ids[] = {SBF_RECEIVER_SETUP, SBF_MEAS_EPOCH, SBF_MEAS_EXTRA, SBF_NAVIC_RAW, SBF_QZS_RAW_L6E};
    for (unsigned i = 0; i < sizeof ids / sizeof *ids; i++) {
        sbf[4] = (uint8_t)ids[i];
        sbf[5] = (ids[i] >> 8) | 0x20;
        uint16_t crc = sbf_crc16(sbf + 4, sizeof sbf - 4, 0);
        sbf[2] = (uint8_t)crc;
        sbf[3] = crc >> 8;
        sbf[2] ^= 1;
        sbf_reader_feed(&reader, sbf, sizeof sbf);
        sbf[2] ^= 1;
        assert(!mirror_peek(a, &p));
        sbf_reader_feed(&reader, sbf, 7);
        sbf_reader_feed(&reader, sbf + 7, sizeof sbf - 7);
        if (i) drain(a, sbf, sizeof sbf);
        else assert(!mirror_peek(a, &p));
    }
    assert(reader.crc_errors == 5 && reader.blocks == 5);
    mirror_close(a);
}

static int dial(uint16_t port)
{
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in addr = {.sin_family = AF_INET, .sin_port = htons(port), .sin_addr.s_addr = htonl(INADDR_LOOPBACK)};
    struct timeval timeout = {.tv_sec = 2};
    assert(fd >= 0 && !setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof timeout));
    assert(!connect(fd, (struct sockaddr *)&addr, sizeof addr));
    return fd;
}

static void wait_readable(int fd)
{
    struct pollfd p = {.fd = fd, .events = POLLIN};
    assert(poll(&p, 1, 2000) == 1 && (p.revents & POLLIN));
}

static unsigned accept_pending(mirror_server_t *s)
{
    // A local connect can return before the nonblocking listener sees the peer.
    wait_readable(s->listener);
    return mirror_poll(s, &bus);
}

static void sockets(void)
{
    mirror_server_t s = {.listener = -1};
    mirror_config_t c = {.peer = htonl(INADDR_LOOPBACK), .port = 35100};
    while (c.port < 35200 && !mirror_listen(&s, c.peer, NULL, c)) c.port++;
    assert(s.listener >= 0);
    uint8_t b[64], raw[12] = {'$', '@', 0, 0, 0xbb, 0x0f, 12};
    int first = dial(c.port), second = dial(c.port);
    assert(accept_pending(&s) == 1 && accept_pending(&s) == 2);
    int third = dial(c.port);
    assert(accept_pending(&s) == 2 && recv(third, b, 1, 0) == 0);
    close(third);
    mirror_sbf(&bus, raw, sizeof raw);
    assert(mirror_poll(&s, &bus) == 2);
    assert(recv(first, b, sizeof raw, MSG_WAITALL) == sizeof raw && !memcmp(b, raw, sizeof raw));
    assert(recv(second, b, sizeof raw, MSG_WAITALL) == sizeof raw && !memcmp(b, raw, sizeof raw));
    assert(send(first, "!", 1, 0) == 1);
    wait_readable(s.clients[0]);
    assert(mirror_poll(&s, &bus) == 1 && recv(first, b, 1, 0) == 0);
    close(first);
    uint8_t huge[8192] = {'$', '@', 0, 0, 0xbb, 0x0f, 0, 32};
    for (int i = 0; i < 5; i++) mirror_sbf(&bus, huge, sizeof huge);
    assert(!mirror_poll(&s, &bus) && s.overruns == 1);
    close(second);
    s.peer = inet_addr("192.0.2.101");
    int wrong = dial(c.port);
    assert(!accept_pending(&s) && recv(wrong, b, 1, 0) == 0);
    close(wrong);
    mirror_stop(&s, &bus);
}

int main(void)
{
    signal(SIGPIPE, SIG_IGN);
    mirror_init(&bus);
    policy();
    streams();
    sockets();
    puts("Receiver mirror: UBX, SBF, allowlist, partial reads, overrun, reconnect and read-only TCP passed");
    return 0;
}
