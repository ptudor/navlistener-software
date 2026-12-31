#pragma once
#include "journal_store.h"
#include "gnss_status.h"
#include "observer_report.h"
// Call first in app_main, before default NVS and peripheral initialization.
void journal_start(const uint8_t boot_id[16]);
// Immutable after startup. The reset reason survives a failed journal open.
report_boot_t journal_boot_report(void);
// Single board-task caller; UTC is GNSS-qualified or a labeled running RTC.
void journal_poll(const gnss_status_t *gnss, const observer_report_t *report, uint64_t now_ms);
// Thread-safe best-effort lifecycle write. Never aborts normal firmware work.
void journal_event(uint8_t event, int32_t error);
void journal_clock_change(uint8_t source, int64_t old_ns, int64_t new_ns,
                          int64_t sampled_ms, bool uncertainty_known, uint64_t uncertainty_ns);
bool journal_reception_save(nr_sample_t *sample);
bool journal_reception_latest(nr_sample_t *sample);
bool journal_reception_next(uint64_t after, nr_sample_t *sample);
bool journal_power_save(nrp_event_t *sample);
bool journal_power_latest(nrp_event_t *sample);
bool journal_power_next(uint64_t after, nrp_event_t *sample);
// Paged diagnostic read; lane 0 lifecycle, 1 checkpoints, 2 reception. before=0 starts newest.
// Returns <=8 records newest-first and a next cursor (0 at end).
esp_err_t journal_page(unsigned lane, uint64_t before, journal_record_t out[8],
                        unsigned *count, uint64_t *next);
