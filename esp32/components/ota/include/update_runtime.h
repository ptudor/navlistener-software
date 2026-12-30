#pragma once
#include "update_state.h"
#include "esp_err.h"
typedef struct {
    nvf_update_device_t device;
    uint64_t (*synced_time)(void); // UTC seconds, zero until synchronized.
    bool (*online)(void);
    bool (*durable_link)(void);
    // NULL probes the live receiver without interrupting tracking. Only the
    // signed observer's pinned, reverified P3 image may reach the second call.
    bool (*mosaic)(const uint8_t *image, size_t length);
    // Pause all producers at a complete record boundary and return the final
    // spool watermark. Resume must work after every timeout/error.
    bool (*pause)(uint64_t *watermark);
    void (*resume)(void);
} nvf_update_hooks_t;
// On success producers remain paused. A failed drain resumes them before returning.
bool nvf_update_pause_for_reboot(const nvf_update_hooks_t *hooks, bool discard,
                                 bool (*cancelled)(void), void (*quiescing)(void));
bool nvf_update_confirm_discard(const nvf_update_hooks_t *hooks,uint64_t id,uint32_t depth,
                                bool (*confirm)(uint64_t,uint32_t),bool (*cancelled)(void));
esp_err_t nvf_update_start(const nvf_update_hooks_t *);
esp_err_t nvf_update_init_default_nvs(void);
// Name from the manifest verified at boot, for selecting the OTA client leaf.
bool nvf_update_station_id(char station[NVF_BOARD_OBSERVER_SIZE]);
// The wall-clock UTC the board trusts (rtc_policy.h: GNSS, else a validated RTC calendar),
// stamped with the uptime it was read at. Fed on every board pass; the updater prefers it
// over SNTP for metadata time and scheduling while it is less than a day old.
void nvf_update_time_reference(uint64_t utc,int64_t uptime_ms);
bool nvf_update_boot_ready(void);
void nvf_update_confirmed(void);
void nvf_update_status(nvf_update_status_t *);
uint64_t nvf_update_operation(unsigned action,uint64_t release);
uint64_t nvf_update_operation_status(nvf_update_status_t *status,const char **result);
bool nvf_update_request(unsigned action,uint64_t release,bool discard);
bool nvf_update_policy(unsigned mode,unsigned channel);
esp_err_t nvf_update_get_mirror(char *host,size_t capacity);
bool nvf_update_set_mirror(const char *host);
uint64_t nvf_update_install_after(void);
bool nvf_update_postpone(void);
void nvf_update_control(const uint8_t *bytes,size_t length);
bool nvf_update_wire(uint8_t out[140]);
// The device's local hardware profile (UP_PROFILE_*). It is a claim in telemetry,
// never evidence: only locked hardware can prove which firmware is running.
unsigned nvf_update_profile(void);
bool nvf_update_busy(void);
// One exclusion gate for the repository worker and attended service recovery.
bool nvf_update_claim(void);
// A restart for local service must not interrupt a trial or staged update.
bool nvf_update_claim_restart(void);
void nvf_update_release(void);
uint64_t nvf_update_discard_request(uint64_t release);
bool nvf_update_discard_result(uint64_t id,uint32_t *records);
void nvf_update_discard_response(uint64_t id,bool sent);
