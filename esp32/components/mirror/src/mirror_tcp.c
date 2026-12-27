#include "mirror.h"
#include <errno.h>
#include <fcntl.h>
#include <string.h>
#include <unistd.h>
#include <sys/socket.h>
#include <netinet/in.h>
#ifdef ESP_PLATFORM
#include "lwip/sockets.h"
#endif

static bool nonblocking(int fd)
{
    int flags = fcntl(fd, F_GETFL, 0);
    return flags >= 0 && fcntl(fd, F_SETFL, flags | O_NONBLOCK) == 0;
}

static bool retry(void)
{
    return errno == EWOULDBLOCK || errno == EAGAIN || errno == EINTR;
}

bool mirror_listen(mirror_server_t *s, uint32_t local, const char *device, mirror_config_t config)
{
    if (!local || !config.peer || !config.port) return false;
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    if (fd < 0) return false;
    int yes = 1;
    (void)setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &yes, sizeof yes);
    struct sockaddr_in addr = {.sin_family = AF_INET, .sin_addr.s_addr = local, .sin_port = htons(config.port)};
#ifdef ESP_PLATFORM
    struct ifreq iface = {0};
    if (!device || !*device || strlen(device) >= sizeof iface.ifr_name) goto fail;
    strcpy(iface.ifr_name, device);
    if (setsockopt(fd, SOL_SOCKET, SO_BINDTODEVICE, &iface, sizeof iface)) goto fail;
#else
    (void)device;
#endif
    if (!nonblocking(fd) || bind(fd, (struct sockaddr *)&addr, sizeof addr) || listen(fd, MIRROR_CLIENTS)) goto fail;
    s->listener = fd;
    s->peer = config.peer;
    for (unsigned i = 0; i < MIRROR_CLIENTS; i++) s->clients[i] = -1;
    return true;
fail:
    close(fd);
    return false;
}

static void accept_one(mirror_server_t *s, mirror_t *bus)
{
    struct sockaddr_in addr = {0};
    socklen_t size = sizeof addr;
    int fd = accept(s->listener, (struct sockaddr *)&addr, &size);
    if (fd < 0) return;
    if (addr.sin_family == AF_INET && addr.sin_addr.s_addr == s->peer && nonblocking(fd)) {
        for (unsigned i = 0; i < MIRROR_CLIENTS; i++) {
            if (s->clients[i] >= 0) continue;
            s->clients[i] = fd;
            mirror_open(&bus->readers[i]);
            return;
        }
    }
    close(fd);
}

static bool pump(mirror_server_t *s, unsigned slot, mirror_reader_t *reader)
{
    int fd = s->clients[slot];
    // No input protocol. Even one byte closes this connection.
    uint8_t b;
    if (recv(fd, &b, 1, 0) >= 0 || !retry()) return false;
    const uint8_t *bytes;
    int n = mirror_peek(reader, &bytes);
    if (n < 0) { s->overruns++; return false; }
    if (n == 0) return true;
    // lwIP can enqueue a prefix only. Advance this client's cursor by that
    // prefix and retry the suffix on the next pass, including at ring wrap.
    ssize_t sent = send(fd, bytes, (size_t)n, 0);
    if (sent < 0) return retry();
    if (sent == 0) return false;
    mirror_consume(reader, (size_t)sent);
    return true;
}

static void disconnect_reader(mirror_server_t *s, mirror_t *bus, unsigned i)
{
    mirror_close(&bus->readers[i]);
    close(s->clients[i]);
    s->clients[i] = -1;
}

unsigned mirror_poll(mirror_server_t *s, mirror_t *bus)
{
    accept_one(s, bus);
    unsigned clients = 0;
    for (unsigned i = 0; i < MIRROR_CLIENTS; i++) {
        if (s->clients[i] < 0) continue;
        if (pump(s, i, &bus->readers[i])) clients++;
        else disconnect_reader(s, bus, i);
    }
    return clients;
}

void mirror_stop(mirror_server_t *s, mirror_t *bus)
{
    close(s->listener);
    s->listener = -1;
    for (unsigned i = 0; i < MIRROR_CLIENTS; i++)
        if (s->clients[i] >= 0) disconnect_reader(s, bus, i);
}
