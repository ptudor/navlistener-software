#include "spool_ring.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>
#include <stdlib.h>
typedef struct { uint64_t seq; unsigned len; uint8_t data[300]; } record;
int main(void)
{
    { // Diagnostic reports preserve a quarter of both budgets for navigation.
        spool_slot_t slots[4];uint8_t bytes[100],data[30]={0};spool_ring_t r;
        spool_ring_init(&r,slots,4,bytes,sizeof bytes);
        assert(spool_ring_try_append(&r,data,30)==1);
        assert(spool_ring_try_append(&r,data,30)==2);
        assert(!spool_ring_try_append(&r,data,30));
        assert(r.seq==2 && r.dropped==0 && r.count==2);
        assert(spool_ring_append(&r,data,30)==3);
        assert(!spool_ring_try_append(&r,data,1));
        assert(r.seq==3 && r.dropped==0 && r.count==3);
        spool_ring_ack(&r,3);assert(spool_ring_try_append(&r,data,30)==4);
    }
    _Static_assert(sizeof(spool_slot_t) == 8, "PSRAM metadata budget");
    { // An outage at 21 records/s with 140-byte payloads.
        const size_t frames=65536, capacity=6*1024*1024;
        spool_slot_t *slots=calloc(frames,sizeof(*slots));
        uint8_t *bytes=malloc(capacity), data[140]={0};
        spool_ring_t ring;
        assert(bytes && slots);
        spool_ring_init(&ring,slots,frames,bytes,capacity);
        for (unsigned i=0; i<21*60*32; i++) assert(spool_ring_append(&ring,data,140)==i+1);
        assert(!ring.dropped && ring.peak_bytes==21*60*32*140);
        assert(ring.appended_bytes==ring.peak_bytes && ring.peak_frames==ring.count);
        spool_ring_ack(&ring,ring.seq);
        assert(!ring.used && ring.peak_bytes && !ring.count);
        ring.seq=UINT64_MAX-2;
        assert(spool_ring_append(&ring,data,140)==UINT64_MAX-1);
        assert(spool_ring_append(&ring,data,140)==UINT64_MAX);
        uint64_t seq;
        assert(spool_ring_after(&ring,UINT64_MAX-2,1,&seq) && seq==UINT64_MAX);
        spool_ring_ack(&ring,UINT64_MAX);assert(!ring.count);
        free(bytes);free(slots);
    }
    for (unsigned frames = 1; frames < 20; frames += 3) {
        spool_slot_t slots[20]; uint8_t bytes[97]; spool_ring_t ring;
        record model[20]; size_t count = 0, used = 0; uint64_t seq = 0, dropped = 0, ack = 0;
        spool_ring_init(&ring, slots, frames, bytes, sizeof bytes);
        srand(451 + frames);
        for (unsigned step = 0; step < 10000; step++) {
            if (rand() % 4) {
                record next = {.seq = seq + 1, .len = rand() % 120};
                for (unsigned i = 0; i < next.len; i++) next.data[i] = (uint8_t)(step + i);
                uint64_t got = spool_ring_append(&ring, next.data, next.len);
                if (!next.len || next.len > sizeof bytes) { dropped++; assert(got == 0); }
                else {
                    while (count == frames || used + next.len > sizeof bytes) {
                        used -= model[0].len; memmove(model, model+1, (--count) * sizeof *model); dropped++;
                    }
                    model[count++] = next; used += next.len; assert(got == ++seq);
                }
            } else {
                uint64_t n = seq > 5 ? seq - 5 + (unsigned)rand() % 10 : seq + 4;
                spool_ring_ack(&ring, n); if (n > seq) n = seq;
                while (count && model[0].seq <= n) { used -= model[0].len; memmove(model, model+1, (--count) * sizeof *model); }
                if (n > ack) ack = n;
            }
            assert(ring.seq == seq && ring.dropped == dropped && ring.acked == ack);
            assert(ring.count == count && ring.used == used);
            for (size_t i = 0; i < count; i++) {
                uint64_t actual;
                const spool_slot_t *s = spool_ring_after(&ring, 0, i, &actual); uint8_t out[300];
                assert(s && actual == model[i].seq && spool_ring_length(&ring, s) == model[i].len);
                spool_ring_copy(&ring, s, out); assert(!memcmp(out, model[i].data, spool_ring_length(&ring, s)));
                assert(spool_ring_after(&ring, actual - 1, 0, NULL) == s);
            }
            assert(!spool_ring_after(&ring, seq, 0, NULL));
            assert(!spool_ring_after(&ring, 0, count, NULL));
        }
    }
    puts("spool ring: randomized byte/frame eviction, wrap, ACK and replay passed");
}
