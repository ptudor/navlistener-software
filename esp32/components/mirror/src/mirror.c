#include "mirror.h"
#include "sbf.h"
#include "sbf_control.h"
#include <string.h>
#include <arpa/inet.h>

static bool decimal(const char **p, unsigned max, unsigned *value)
{
    const char *s = *p;
    unsigned v = 0;
    if (*s < '0' || *s > '9') return false;
    if (*s == '0' && s[1] >= '0' && s[1] <= '9') return false;
    do {
        v = v * 10 + (*s++ - '0');
        if (v > max) return false;
    } while (*s >= '0' && *s <= '9');
    *p = s;
    *value = v;
    return true;
}

static bool unicast(uint32_t host)
{
    unsigned first = host >> 24;
    return first && first < 224 && first != 127;
}

bool mirror_parse(const char *s, mirror_config_t *out)
{
    if (!s || !out) return false;
    uint32_t addr = 0;
    unsigned port = MIRROR_PORT;
    for (unsigned i = 0; i < 4; i++) {
        unsigned octet;
        if ((i && *s++ != '.') || !decimal(&s, 255, &octet)) return false;
        addr = (addr << 8) | octet;
    }
    if (*s && (*s++ != ' ' || !decimal(&s, 65535, &port))) return false;
    if (*s || !unicast(addr) || port < 1024) return false;
    *out = (mirror_config_t){.peer = htonl(addr), .port = (uint16_t)port};
    return true;
}

bool mirror_on_link(uint32_t peer, uint32_t local, uint32_t mask)
{
    uint32_t hosts = ~ntohl(mask);
    return mask && !(hosts & (hosts + 1)) && unicast(ntohl(local)) && unicast(ntohl(peer)) &&
           peer != local && !((peer ^ local) & mask) && (peer & ~mask) && (peer | mask) != UINT32_MAX;
}

void mirror_init(mirror_t *bus)
{
    for (unsigned i = 0; i < MIRROR_CLIENTS; i++) {
        mirror_reader_t *r = &bus->readers[i];
        atomic_init(&r->requested, 0);
        atomic_init(&r->ready, 0);
        atomic_init(&r->head, 0);
        atomic_init(&r->tail, 0);
        atomic_init(&r->overrun, false);
        r->generation = 0;
    }
}

void mirror_open(mirror_reader_t *r)
{
    // A reconnect can race the last write. Wait for the producer to reset
    // both cursors at a frame boundary before letting this client read.
    do { r->generation++; } while (!r->generation || r->generation == atomic_load(&r->ready));
    atomic_store(&r->requested, r->generation);
}

void mirror_close(mirror_reader_t *r) { atomic_store(&r->requested, 0); }

int mirror_peek(mirror_reader_t *r, const uint8_t **data)
{
    if (!atomic_load(&r->requested) || atomic_load(&r->ready) != r->generation) return 0;
    if (atomic_load(&r->overrun)) return -1;
    unsigned tail = atomic_load(&r->tail);
    unsigned n = atomic_load(&r->head) - tail;
    unsigned at = tail % MIRROR_CAPACITY;
    *data = r->bytes + at;
    return (int)(n < MIRROR_CAPACITY - at ? n : MIRROR_CAPACITY - at);
}

void mirror_consume(mirror_reader_t *r, size_t n)
{
    atomic_store(&r->tail, atomic_load(&r->tail) + (unsigned)n);
}

static unsigned append(mirror_reader_t *r, unsigned head, const uint8_t *buf, size_t len)
{
    size_t off = head % MIRROR_CAPACITY, avail = MIRROR_CAPACITY - off;
    memcpy(r->bytes + off, buf, len < avail ? len : avail);
    if (len > avail) memcpy(r->bytes, buf + avail, len - avail);
    return head + (unsigned)len;
}

static void publish(mirror_t *bus, const uint8_t *header, const uint8_t *body, size_t n, const uint8_t *check)
{
    for (unsigned i = 0; i < MIRROR_CLIENTS; i++) {
        mirror_reader_t *r = &bus->readers[i];
        unsigned id = atomic_load(&r->requested);
        if (!id) continue;
        if (id != atomic_load(&r->ready)) {
            atomic_store(&r->head, 0);
            atomic_store(&r->tail, 0);
            atomic_store(&r->overrun, false);
            atomic_store(&r->ready, id);
        }
        if (atomic_load(&r->overrun)) continue;
        unsigned head = atomic_load(&r->head);
        if (n + (header ? 8 : 0) > MIRROR_CAPACITY - (head - atomic_load(&r->tail))) {
            atomic_store(&r->overrun, true);
            continue;
        }
        if (header) head = append(r, head, header, 6);
        head = append(r, head, body, n);
        if (check) head = append(r, head, check, 2);
        atomic_store(&r->head, head);
    }
}

void mirror_ubx(mirror_t *bus, uint8_t cls, uint8_t id, const uint8_t *body, size_t n)
{
    // Only navigation, observation, timing, and RF measurements. Exclude
    // commands, acknowledgments, device identities, and configuration.
    if (!bus || n > 8192 || !body ||
        !(cls == 1 || (cls == 2 && (id == 0x13 || id == 0x15)) ||
          (cls == 0x0d && id == 1) || (cls == 0x0a && (id == 0x38 || id == 0x31)) ||
          (cls == 0x27 && id == 9))) return;
    uint8_t header[] = {0xb5, 0x62, cls, id, (uint8_t)n, (uint8_t)(n >> 8)};
    uint8_t check[2] = {0};
    for (unsigned i = 2; i < 6; i++) { check[0] += header[i]; check[1] += check[0]; }
    for (size_t i = 0; i < n; i++) { check[0] += body[i]; check[1] += check[0]; }
    publish(bus, header, body, n, check);
}

void mirror_sbf(mirror_t *bus, const uint8_t *block, size_t n)
{
    if (!bus || !block || n < SBF_HEADER || n > SBF_MAX_BLOCK) return;
    uint16_t number = sbf_number(block);
    // ReceiverSetup includes the device serial number.
    if (number != SBF_RECEIVER_SETUP && sbf_control_forwarded(number))
        publish(bus, NULL, block, n, NULL);
}
