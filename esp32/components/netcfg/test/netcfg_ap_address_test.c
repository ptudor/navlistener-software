#include <assert.h>
#include <stdint.h>
#include "setup_ap.h"

int main(void)
{
    struct sockaddr_storage local = {0};
    struct sockaddr_in *v4 = (struct sockaddr_in *)&local;
    v4->sin_family = AF_INET;
    assert(inet_pton(AF_INET, "192.168.4.1", &v4->sin_addr) == 1);
    assert(nvf_is_setup_address(&local, sizeof *v4));
    assert(!nvf_is_setup_address(&local, 0));
    assert(inet_pton(AF_INET, "192.168.4.2", &v4->sin_addr) == 1);
    assert(!nvf_is_setup_address(&local, sizeof *v4));
    struct sockaddr_in6 *v6 = (struct sockaddr_in6 *)&local;
    v6->sin6_family = AF_INET6;
    assert(inet_pton(AF_INET6, "::ffff:192.168.4.1", &v6->sin6_addr) == 1);
    assert(nvf_is_setup_address(&local, sizeof *v6));
    assert(!nvf_is_setup_address(&local, sizeof *v6 - 1));
    const char *others[] = {"::ffff:192.168.4.2", "::192.168.4.1", "2001:db8::c0a8:401", "::1", "::"};
    for (size_t i = 0; i < sizeof others / sizeof *others; ++i) {
        assert(inet_pton(AF_INET6, others[i], &v6->sin6_addr) == 1);
        assert(!nvf_is_setup_address(&local, sizeof *v6));
    }
    assert(!nvf_socket_on_setup_ap(-1));
    return 0;
}
