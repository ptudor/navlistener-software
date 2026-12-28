// Collector boundary only. The receiver, local display and LAN recorder use
// their original data. The spool serializes all access to this workspace.
#ifndef NVF_UPLOAD_FILTER_H
#define NVF_UPLOAD_FILTER_H

#include "gnf1.h"
#include "../../../../common/sharing.h"

typedef struct {
    uint8_t record[GNF1_RECORD_MAX];
    uint8_t strength[256];
    int8_t elevation[256];
    uint16_t azimuth[256];
    uint64_t visibility_ms;
    bool have_visibility;
} upload_filter_t;

// Return the length to enqueue, or zero to skip without taking a sequence.
// A projected record borrows filter->record until the next call.
size_t upload_filter(upload_filter_t *filter, uint8_t mask, const uint8_t **record, size_t length);

#endif
