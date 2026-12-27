#ifndef NVF_MIRROR_H
#define NVF_MIRROR_H
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdatomic.h>

#define MIRROR_CLIENTS 2
#define MIRROR_CAPACITY 32768u
#define MIRROR_PORT 10110

// All address fields are IPv4 in network byte order. Port is in host order.
typedef struct {
    uint32_t peer;
    uint16_t port;
} mirror_config_t;
bool mirror_parse(const char *text, mirror_config_t *out);
bool mirror_on_link(uint32_t peer, uint32_t local, uint32_t mask);

// One receiver task publishes complete frames. Only the TCP task opens,
// drains, and closes readers. Each connection gets a fresh generation.
// A slow reader cannot delay the producer or discard another reader's data.
typedef struct {
    atomic_uint requested, ready, head, tail;
    atomic_bool overrun;
    unsigned generation;
    uint8_t bytes[MIRROR_CAPACITY];
} mirror_reader_t;
typedef struct { mirror_reader_t readers[MIRROR_CLIENTS]; } mirror_t;

void mirror_init(mirror_t *bus);
void mirror_open(mirror_reader_t *r);
void mirror_close(mirror_reader_t *r);
// -1 requires disconnect. Only consume bytes the socket actually accepted.
int mirror_peek(mirror_reader_t *r, const uint8_t **data);
void mirror_consume(mirror_reader_t *r, size_t n);
// Both entry points take frames already checked by the receiver parser.
// UBX framing is restored around its original payload.
void mirror_ubx(mirror_t *bus, uint8_t cls, uint8_t id, const uint8_t *payload, size_t len);
void mirror_sbf(mirror_t *bus, const uint8_t *block, size_t len);

typedef struct {
    int listener, clients[MIRROR_CLIENTS];
    uint32_t peer;
    unsigned overruns;
} mirror_server_t;
bool mirror_listen(mirror_server_t *server, uint32_t local, const char *device, mirror_config_t config);
unsigned mirror_poll(mirror_server_t *server, mirror_t *bus);
void mirror_stop(mirror_server_t *server, mirror_t *bus);
#endif
