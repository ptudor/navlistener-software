#pragma once
#include "sbf.h"

// All callbacks run on the sole COM2 owner. read waits at most 100 ms,
// write waits for the last stop bit, and neither silently drops data.
typedef struct {
    int64_t (*now_ms)(void);
    int (*read)(uint8_t *dst, size_t capacity);
    bool (*write)(const uint8_t *src, size_t size);
    bool (*binary_mode)(void);
} sbf_upgrade_io_t;

bool sbf_upgrade_source(const sbf_setup_t *identity);
bool sbf_upgrade_verified(const sbf_setup_t *before, const sbf_setup_t *after);
bool sbf_upgrade_transfer(const sbf_upgrade_io_t *io, const uint8_t *image, size_t length);
