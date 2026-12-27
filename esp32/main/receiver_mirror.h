#ifndef NVF_RECEIVER_MIRROR_H
#define NVF_RECEIVER_MIRROR_H
#include "mirror.h"

// Start only in station mode, after provisioning and identity checks.
void receiver_mirror_start(void);
void receiver_mirror_console(const char *argument);
// Receiver task hot path. No sockets, locks or allocations.
mirror_t *receiver_mirror_bus(void);
#endif
