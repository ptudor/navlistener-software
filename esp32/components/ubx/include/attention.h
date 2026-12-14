#ifndef NAVLISTEN_ATTENTION_H
#define NAVLISTEN_ATTENTION_H
#include "gnss_status.h"

// Leased over the authenticated push session. No configuration survives a reboot.
// Each rule names one learned signature, its period in ms and its display mode.
enum { ATT_NORMAL, ATT_THREE, ATT_ONE, ATT_RECORD, ATT_MAX_RULES = 8 };
typedef struct {
    uint32_t signature;
    uint16_t period;
    uint8_t mode;
} attention_rule_t;
typedef struct {
    int64_t until_ms;
    uint8_t count;
    attention_rule_t rules[ATT_MAX_RULES];
} attention_policy_t;
typedef struct {
    int64_t until[8], short_until, last_start;
    uint32_t matches;
    uint8_t mode;
    bool matched;
} attention_state_t;

static inline attention_policy_t attention_decode(const uint8_t *b, size_t n, int64_t now)
{
    attention_policy_t p = {0};
    if (!b || n < 3 || b[0] != 1 || b[1] > 60 || b[2] > ATT_MAX_RULES || n != 3u + 7u*b[2]) return p;
    for (unsigned i = 0; i < b[2]; i++) {
        const uint8_t *r = b + 3 + 7*i;
        uint32_t sig = (uint32_t)r[0]<<24 | (uint32_t)r[1]<<16 | (uint32_t)r[2]<<8 | r[3];
        uint16_t period = (uint16_t)(r[4]<<8 | r[5]);
        if (!sig || period < JAM_PULSE_PERIOD_MIN_MS || period > JAM_PULSE_PERIOD_MAX_MS ||
            r[6] < ATT_THREE || r[6] > ATT_RECORD) return (attention_policy_t){0};
        p.rules[i] = (attention_rule_t){sig, period, r[6]};
    }
    p.until_ms = now + 1000*b[1];
    p.count = b[2];
    return p;
}

static inline uint8_t attention_display(attention_state_t *a, const attention_policy_t *policy,
                                        const gnss_status_t *s, uint8_t raw, int64_t now)
{
    const jam_pulse_t *p = &s->pulse;
    a->mode = ATT_NORMAL;
    if (now < policy->until_ms && p->known) {
        for (unsigned i = 0; i < policy->count; i++) {
            const attention_rule_t *r = &policy->rules[i];
            int32_t delta = p->period_ms - r->period;
            if (p->source == r->signature && delta >= -500 && delta <= 500) {
                a->mode = r->mode;
                break;
            }
        }
    }
    // Only a lone warning with a fresh fix qualifies. Keep all prior independent holds.
    a->matched = a->mode && raw == GNSS_ATTENTION_JAMMING && gnss_status_position_fresh(s, now) &&
                 jam_pulse_explains(p, now);
    if (a->matched) {
        if (a->last_start != p->began_ms) { a->last_start = p->began_ms; a->matches++; }
        raw = 0;
        if (a->mode != ATT_RECORD)
            a->short_until = p->began_ms + (a->mode == ATT_THREE ? 3000 : 1000);
    }
    uint8_t display = 0;
    for (unsigned b = 0; b < 8; b++) {
        uint8_t bit = (uint8_t)(1u << b);
        if (raw & bit) a->until[b] = now + 10000;
        if (now < a->until[b]) display |= bit;
    }
    if (now < a->short_until || (a->matched && a->mode != ATT_RECORD)) display |= GNSS_ATTENTION_JAMMING;
    return display;
}
#endif
