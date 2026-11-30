#pragma once
#include <arpa/inet.h>
#include <stdbool.h>
#include <stdint.h>
#include <string.h>
#include <sys/socket.h>

// ESP-IDF's dual-stack HTTP listener reports IPv4 clients' local addresses as
// IPv4-mapped IPv6. Both representations must identify the exact setup address.
static inline bool nvf_is_setup_address(const struct sockaddr_storage *local, socklen_t length)
{
    const uint32_t expected = inet_addr("192.168.4.1");
    if (local->ss_family == AF_INET && length >= sizeof(struct sockaddr_in)) {
        const struct sockaddr_in *v4 = (const struct sockaddr_in *)local;
        return v4->sin_addr.s_addr == expected;
    }
#ifdef IN6_IS_ADDR_V4MAPPED
    if (local->ss_family == AF_INET6 && length >= sizeof(struct sockaddr_in6)) {
        const struct sockaddr_in6 *v6 = (const struct sockaddr_in6 *)local;
        return IN6_IS_ADDR_V4MAPPED(&v6->sin6_addr) &&
               memcmp(v6->sin6_addr.s6_addr + 12, &expected, sizeof expected) == 0;
    }
#endif
    return false;
}

static inline bool nvf_socket_on_setup_ap(int fd)
{
    struct sockaddr_storage local = {0};
    socklen_t length = sizeof local;
    return fd >= 0 && getsockname(fd, (struct sockaddr *)&local, &length) == 0 &&
           nvf_is_setup_address(&local, length);
}
