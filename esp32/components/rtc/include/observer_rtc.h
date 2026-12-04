#ifndef OBSERVER_RTC_H
#define OBSERVER_RTC_H
#include "driver/i2c_master.h"
#include "gnss_status.h"
#include "observer_report.h"
#include "rtc_service.h"
// The RTC the manifest lists; nothing else is probed. Call from the board task before
// the first poll: OBSERVER_RTC_NONE (the default) leaves the RTC unread and unreported.
// The DS3231M shares the MAX31328's register map and driver.
typedef enum { OBSERVER_RTC_NONE, OBSERVER_RTC_MCP79412, OBSERVER_RTC_MAX31328, OBSERVER_RTC_DS3231M } observer_rtc_part_t;
void observer_rtc_select(observer_rtc_part_t part);
// Call only from the board task. Preserves a running clock; initializes only
// from qualified receiver UTC. No system-clock or observation-timestamp changes.
void observer_rtc_poll(i2c_master_bus_handle_t bus, const gnss_status_t *gnss, int64_t now_ms);
// Snapshot only; call from the same board task. Flags describe the last read.
report_rtc_t observer_rtc_status(void);
// Reads the DS3231M's or MAX31328's temperature now, for tag 26, and logs it; call only from
// the board task, with the environmental sample. Not present for any other part, and not
// answering until the first poll has attached the RTC.
report_rtc_temperature_t observer_rtc_temperature(void);
void observer_rtc_square_wave_status(uint8_t *state, uint8_t *control, uint8_t *trim);
// The backup supply as the RTC has shown it (rtc_policy.h): unproven, proven by a loss of main
// power that the clock counted through, or lost, when the clock came back from one without
// its time. `loss` is the loss that proved it, which only an MCP79412 records. `tracked` is
// false until the selected RTC has answered. A copy, from any task.
typedef struct { bool tracked, proven; rtc_backup_state_t state; rtc_power_loss_t loss; } observer_rtc_backup_t;
observer_rtc_backup_t observer_rtc_backup(void);
// Rate discipline (rtc_discipline.h): call once a second from the board task with the pulse
// timing just read and whether the receiver holds a position. On an MCP79412 it measures the
// crystal against the GNSS pulse and keeps OSCTRIM at the step that cancels it; other parts
// are left alone. It never touches the calendar.
void observer_rtc_discipline(const report_timing_t *timing, bool position_valid);
// USB requests are copied and executed by the board task, the sole RTC I/O owner.
// A request never implicitly re-enrolls the board or changes credentials.
bool observer_rtc_service_request(const rtc_service_request_t *request);
bool observer_rtc_service_result(rtc_service_record_t *record);
bool observer_rtc_service_read(uint32_t sequence, rtc_service_record_t *record);
#endif
