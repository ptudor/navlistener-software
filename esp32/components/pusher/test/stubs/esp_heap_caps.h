#pragma once
#include <stdlib.h>
#include <stdint.h>
#define MALLOC_CAP_INTERNAL 1
#define MALLOC_CAP_8BIT 2
#define MALLOC_CAP_SPIRAM 4
#if CONFIG_NVF_SPOOL_PSRAM
void *heap_caps_malloc(size_t n, uint32_t caps);
size_t heap_caps_get_free_size(uint32_t caps);
#else
static inline void *heap_caps_malloc(size_t n, uint32_t caps) { (void)caps; return malloc(n); }
#endif
