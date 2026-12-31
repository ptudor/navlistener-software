#include "update_runtime.h"
#include "board.h"
#include "attention.h"
#include "reception_runtime.h"
#include "sdkconfig.h"
#include "board_reservations.h"
#if CONFIG_NVF_BOARD_GNSS_COLOR
#include <string.h>
#include <stdio.h>
#include <stdatomic.h>
#include <math.h>
#include "esp_app_desc.h"
#include "esp_heap_caps.h"
#include "observer_report.h"
#include "gnf1.h"
#include "spool.h"
#include "driver/gpio.h"
#include "driver/ledc.h"
#include "panel_boot.h"
#include "panel_control.h"
#include "panel_settings.h"
#include "driver/i2c_master.h"
#include "esp_log.h"
#include "esp_rom_sys.h"
#include "esp_timer.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"
#include "hardware_manifest.h"
#include "hardware_checks.h"
#include "mcu_identity_core.h"
#include "receiver.h"
#include "rtk_stat.h"
#include "observer_rtc.h"
#include "rtc_policy.h"
#include "observer_time.h"
#include "environment.h"
#include "io_expander_service.h"
#include "oled_service.h"
#include "pusher.h"
#include "nvs.h"
#include "journal.h"
#include "pulse_timing.h"
#include "motion.h"
#include "sensor_settings.h"
#include "thermocouple.h"
#include "nvf_board.h"
#ifndef CONFIG_NVF_BOARD_SUPPORT_NEO
#define CONFIG_NVF_BOARD_SUPPORT_NEO 0
#endif
#ifndef CONFIG_NVF_BOARD_SUPPORT_X20
#define CONFIG_NVF_BOARD_SUPPORT_X20 0
#endif
#ifndef CONFIG_NVF_BOARD_SUPPORT_MAX
#define CONFIG_NVF_BOARD_SUPPORT_MAX 0
#endif
#ifndef CONFIG_NVF_BOARD_SUPPORT_MOSAIC_P3
#define CONFIG_NVF_BOARD_SUPPORT_MOSAIC_P3 0
#endif
// The brightness preset button and trimmer (X20, MAX and P3); a NEO-only test build omits them.
#define PANEL_INPUTS (CONFIG_NVF_BOARD_SUPPORT_X20 || CONFIG_NVF_BOARD_SUPPORT_MAX || CONFIG_NVF_BOARD_SUPPORT_MOSAIC_P3)
#if PANEL_INPUTS
#include "esp_adc/adc_cali.h"
#include "esp_adc/adc_cali_scheme.h"
#include "esp_adc/adc_oneshot.h"
#endif

static const char *TAG = "observer_board";
static observer_report_t report;
static report_policy_t report_policy;
static bool stamped_report_queued;
static uint64_t (*report_now_ns)(void);
static int64_t next_environment, last_environment = -5000;
static rtc_candidate_t utc_candidate; // trusted UTC for the humidity heater's run interval
static atomic_uint brightness = PANEL_DEFAULT_BRIGHTNESS;
// The brightness trimmer's position when the level was last chosen, saved with it; 0 on
// boards without a trimmer and whenever the position is unknown (panel_brightness_t).
static atomic_uint trimmer_reference;
static uint64_t next_timing;
static unsigned reports_queued; // ObserverDetails records spooled so far (stack evidence timing)
static unsigned applied_brightness = PANEL_DEFAULT_BRIGHTNESS, saved_reference;
static atomic_uint panel_frame;
static bool pwm_ready;
// The panel's boot sequence (panel_boot.h): the identity from observer_board_manifest, the
// rest from observer_board_start, before the refresh task that shows it starts.
static panel_boot_t boot_sequence;
// What needs an operator's attention besides a reception alarm, from the board task alone
// (attention_poll): the receiver's own reports (gnss_status_attention) and a rail alert. The
// panel refresh task lights the ATTENTION lamp from panel_attention, steadily or flashing, and
// observer_board_view carries the causes to a status display.
enum { PANEL_ATTENTION_OFF, PANEL_ATTENTION_ON, PANEL_ATTENTION_FLASHING };
static atomic_uint panel_attention;
static uint8_t receiver_attention;
// Set from a usable manifest before the tasks start. NULL for unsupported boards.
static const observer_board_t *board;
static bool rail_attention;
static portMUX_TYPE policy_lock = portMUX_INITIALIZER_UNLOCKED;
static attention_policy_t lamp_policy;
static attention_state_t lamp_state;
static uint16_t active_causes, displayed_causes;

void observer_attention_control(const uint8_t *body, size_t size)
{
    attention_policy_t policy = attention_decode(body, size, esp_timer_get_time()/1000);
    taskENTER_CRITICAL(&policy_lock);
    lamp_policy = policy;
    taskEXIT_CRITICAL(&policy_lock);
}

// Observer tag 28 v1. Report the commanded lamp mode even between flash edges.
static size_t append_attention(uint8_t *b, size_t n, size_t cap, const gnss_status_t *s)
{
    if (n + 23 > cap) return n;
    uint8_t *v = b+n;
    v[0]=28; v[1]=0; v[2]=20; v+=3;
    v[0]=1;
    v[1]=(board && board->panel_status_byte ? 1 : 0) | (lamp_state.matched ? 2 : 0);
    v[2]=(displayed_causes & GNSS_ATTENTION_FLASHING) ? 2 : displayed_causes ? 1 : 0;
    v[3]=lamp_state.mode;
    v[4]=active_causes>>8; v[5]=(uint8_t)active_causes;
    v[6]=displayed_causes>>8; v[7]=(uint8_t)displayed_causes;
    uint32_t sig=s->pulse.known ? s->pulse.source : 0;
    unsigned period=s->pulse.known ? s->pulse.period_ms : 0;
    unsigned count=s->pulse.known ? s->pulse.crossings : 0;
    v[8]=period>>8; v[9]=(uint8_t)period;
    v[10]=count>>8; v[11]=(uint8_t)count;
    for (int i=0;i<4;i++) {
        v[12+i]=(uint8_t)(sig>>(24-8*i));
        v[16+i]=(uint8_t)(lamp_state.matches>>(24-8*i));
    }
    return n+23;
}
// The RTK_STAT pin's latest change of state (rtk_stat.h), from the panel refresh task, which
// samples it for the RTK lamp: RTK_STAT_REPORT | changes << 8 | state, taken by the board
// task to log; 0 when none waits.
#define RTK_STAT_REPORT 0x80000000u
static atomic_uint rtk_stat_report;
// One wake/command/sleep session with the ATECC at a time: the boot diagnostic and the
// bench identity read must not interleave their commands.
static SemaphoreHandle_t crypto_lock;
void observer_board_set_brightness(unsigned percent)
{ atomic_store(&brightness, percent > 100 ? 100 : percent); }
void observer_board_cycle_brightness(void)
{ observer_board_set_brightness(panel_next_brightness(atomic_load(&brightness))); }
// Every board the firmware knows, and whether this image drives it (NVF_BOARD_SUPPORT_*).
// A test build still names the others, so the update service knows the device's board.
static const struct { observer_board_t board; bool driven; } known[] = {
    {NVF_BOARD_NEO_ROW, CONFIG_NVF_BOARD_SUPPORT_NEO},
    {NVF_BOARD_X20_A_ROW, CONFIG_NVF_BOARD_SUPPORT_X20},
    {NVF_BOARD_X20_B_ROW, CONFIG_NVF_BOARD_SUPPORT_X20},
    {NVF_BOARD_MAX_ROW, CONFIG_NVF_BOARD_SUPPORT_MAX},
    {NVF_BOARD_P3_ROW, CONFIG_NVF_BOARD_SUPPORT_MOSAIC_P3},
};
static eeprom_capabilities_t listed;
static observer_rtc_part_t rtc_part;
static bool thermocouple_listed, imu_listed, barometer_listed, magnetometer_listed, rails_listed;
// The MCP23008 is listed and the board row has its interrupt pin; cleared if it cannot start.
static bool expander_listed, receiver_expander_listed;
// The INA3221's alert line reaches its own pin (the P3's PWR_ALERT_N on GPIO41) rather than the
// expander: its falling edge wakes the board task, which reads and releases the latched flags.
static bool rail_alert_direct;
static TaskHandle_t board_task_handle;
// The board task's wait between passes, which a PWR_ALERT_N edge cuts short.
#define BOARD_PASS_MS 500
// The row's regulator-spreader MCP9808 is listed at its address: the Wi-Fi throttle runs, from
// the board task alone (regulator_poll).
static bool regulator_listed;
static regulator_thermal_t regulator;
// The humidity sensors beside the HDC (the P3's SHT35 and HIH8121), each listed at its
// allocated address; tags 24 and 25.
static bool sht3x_listed, hih8121_listed;
// The board task's latest state for a status display (observer_board_view), and the receiver
// the manifest lists by name.
static observer_board_view_t view;
static portMUX_TYPE view_lock = portMUX_INITIALIZER_UNLOCKED;
static const char *receiver_name;
static uint32_t boot_number;
_Static_assert(NVF_I2C_IO_EXPANDER == MCP23008_ADDRESS, "the expander's address differs from the allocation record");
_Static_assert(NVF_I2C_RECEIVER_EXPANDER >= 0x20 && NVF_I2C_RECEIVER_EXPANDER <= 0x27 &&
               NVF_I2C_RECEIVER_EXPANDER != NVF_I2C_IO_EXPANDER,
               "the receiver expander must have its own MCP23008 address");
const observer_board_t *observer_board_current(void) { return board; }
bool observer_board_lists(uint8_t category, uint8_t id)
{
    return board && eeprom_has_ic(&listed, category, id);
}
bool observer_board_lists_at(uint8_t category, uint8_t id, uint8_t address)
{
    return board && eeprom_has_ic_at(&listed, category, id, address);
}
bool observer_board_wired_uplink(void)
{
#if CONFIG_NVF_ETHERNET_W5500
    return board && board->eth_sclk >= 0 && observer_board_lists(CAT_COMM, COMM_W5500);
#else
    return false;
#endif
}
bool observer_board_sensor_settings(void) { return thermocouple_listed || imu_listed; }
static observer_rtc_part_t listed_rtc(void)
{
    bool mcp = observer_board_lists(CAT_RTC, RTC_MCP79412), max = observer_board_lists(CAT_RTC, RTC_MAX31328),
         ds = observer_board_lists(CAT_RTC, RTC_DS3231M);
    if ((int)mcp + (int)max + (int)ds > 1) {
        ESP_LOGE(TAG, "the manifest lists more than one RTC; no RTC is used until it is corrected");
        return OBSERVER_RTC_NONE;
    }
    if (board && !mcp && !max && !ds) ESP_LOGW(TAG, "the manifest lists no RTC; none is used");
    return mcp ? OBSERVER_RTC_MCP79412 : max ? OBSERVER_RTC_MAX31328 : ds ? OBSERVER_RTC_DS3231M : OBSERVER_RTC_NONE;
}
// The receiver the manifest lists, as MON-VER names it; NULL configures no u-blox receiver. The
// P3's mosaic-G5 is spoken to in SBF instead (receiver_set_sbf), with the row's COM2 flow
// control and reset pins; without them it is left alone.
static const char *listed_receiver(void)
{
    if (observer_board_lists(CAT_GPS, GPS_MOSAIC_G5_P3)) {
        if (observer_board_lists(CAT_GPS, GPS_NEO_M9N) || observer_board_lists(CAT_GPS, GPS_ZED_X20P) ||
            observer_board_lists(CAT_GPS, GPS_MAX_M10S)) {
            ESP_LOGE(TAG, "the manifest lists more than one receiver; none is configured until it is corrected");
            return NULL;
        }
        if (board->rx_rts < 0 || board->rx_cts < 0) {
            ESP_LOGE(TAG, "the manifest lists a mosaic-G5 P3, but the %s has no COM2 flow control for it; no receiver is used",
                     board->name);
            return NULL;
        }
        const receiver_sbf_pins_t pins = {.rts = board->rx_rts, .cts = board->rx_cts, .reset = board->rx_reset};
        receiver_set_sbf(&pins);
        ESP_LOGI(TAG, "receiver from the manifest: mosaic-G5 P3, SBF on COM2 (RTS GPIO%d, CTS GPIO%d, reset GPIO%d)",
                 pins.rts, pins.cts, pins.reset);
        receiver_name = "mosaic-G5 P3";
        return NULL;
    }
    static const struct { uint8_t id; const char *module; } receivers[] = {
        {GPS_NEO_M9N, "NEO-M9N"}, {GPS_ZED_X20P, "ZED-X20P"}, {GPS_MAX_M10S, "MAX-M10S"},
    };
    const char *module = NULL;
    for (size_t i = 0; i < sizeof receivers / sizeof receivers[0]; i++) {
        if (!observer_board_lists(CAT_GPS, receivers[i].id)) continue;
        if (module) {
            ESP_LOGE(TAG, "the manifest lists more than one receiver; none is configured until it is corrected");
            return NULL;
        }
        module = receivers[i].module;
    }
    if (board && !module) ESP_LOGW(TAG, "the manifest lists no receiver this firmware configures; it keeps its own settings");
    receiver_name = module;
    return module;
}
// A listed part on a board without the pins it needs is not used.
static bool listed_with_pins(uint8_t category, uint8_t id, bool pins, const char *name)
{
    if (!observer_board_lists(category, id)) return false;
    if (!pins) ESP_LOGE(TAG, "the manifest lists a %s, but the %s has no pins for it; it is not used", name, board->name);
    return pins;
}
static bool listed_at_with_pins(uint8_t category, uint8_t id, uint8_t address,
                                bool pins, const char *name)
{
    if (!observer_board_lists_at(category, id, address)) return false;
    if (!pins)
        ESP_LOGE(TAG, "the manifest lists a %s at 0x%02x, but the %s has no pins for it; it is not used",
                 name, address, board->name);
    return pins;
}
void observer_board_manifest(const hardware_manifest_result_t *manifest, uint64_t (*now_ns)(void))
{
    report_now_ns = now_ns;
    report.manifest.action = manifest->action;
    boot_sequence.identity_valid = manifest->identity.board_valid;
    if (manifest->identity.board_valid)
        boot_sequence.identity = panel_boot_identity(manifest->identity.board_uid + 3, manifest->identity.board_uid[2]);
    report.manifest.uid_valid = manifest->identity.eeprom_valid;
    if (manifest->identity.eeprom_valid)
        memcpy(report.manifest.board_uid, manifest->identity.eeprom_uid, NVF_BOARD_UID_SIZE);
    report.manifest.capabilities_valid = manifest->capabilities_valid;
    if (manifest->capabilities_valid) {
        report.manifest.revision = manifest->capabilities.revision;
        report.manifest.component_count = manifest->capabilities.component_count;
    }
    snprintf(report.firmware, sizeof report.firmware, "%s", esp_app_get_description()->version);
    // The manifest is the only authority for the board and its parts: its CAT_INTSAT entry
    // names the board and revision, which fix the pins, and a driver runs only for a part
    // it lists installed. Without a usable manifest naming a board this image drives,
    // nothing board-specific runs.
    const observer_board_t *named = NULL;
    bool driven = false;
    for (size_t i = 0; i < sizeof known / sizeof known[0]; i++)
        if (manifest->board == known[i].board.model) { named = &known[i].board; driven = known[i].driven; }
    if (named) nvf_board_set_device(named->intsat_id, named->family);
    if (named && driven) { board = named; listed = manifest->capabilities; }
    if (board)
        ESP_LOGI(TAG, "board: %s; its pins and its %u listed components are used", board->name,
                 manifest->capabilities.component_count);
    else if (named)
        ESP_LOGE(TAG, "the manifest names the %s, which this test image does not drive; nothing board-specific runs",
                 named->name);
    else if (manifest->board == BOARD_MODEL_UNSUPPORTED)
        ESP_LOGE(TAG, "the manifest names a board or revision this firmware does not know; nothing board-specific runs");
    else if (manifest->board == BOARD_MODEL_CONFLICT)
        ESP_LOGE(TAG, "the manifest names more than one board; nothing board-specific runs until it is corrected");
    else
        ESP_LOGW(TAG, "manifest %s, no board named: nothing board-specific runs; has this board been configured?",
                 hardware_manifest_action_name(manifest->action));
    // Both HDC parts return the same ID registers, so only the manifest names the variant.
    bool hdc2080 = observer_board_lists(CAT_SENSOR, SENSOR_HDC2080);
    bool hdc2022 = observer_board_lists(CAT_SENSOR, SENSOR_HDC2022);
    report.humidity = (report_humidity_t){.present = true,
        .part = hdc2080 && hdc2022 ? HUMIDITY_CONFLICT : hdc2080 ? HUMIDITY_HDC2080 :
                hdc2022 ? HUMIDITY_HDC2022 : HUMIDITY_NOT_LISTED};
    if (board && report.humidity.part == HUMIDITY_NOT_LISTED)
        ESP_LOGW(TAG, "the manifest lists no HDC2080 or HDC2022; humidity is not measured");
    else if (report.humidity.part == HUMIDITY_CONFLICT)
        ESP_LOGE(TAG, "the manifest lists both HDC2080 and HDC2022; humidity is not measured until it is corrected");
    // The environment component has one barometer slot: a BMP388 or BMP384, or a BMP580 or
    // BMP581. Each pair shares a chip ID, so only the manifest names the part.
    bool bmp388 = observer_board_lists(CAT_PRESSURE, PRESSURE_BMP388);
    bool bmp384 = observer_board_lists(CAT_PRESSURE, PRESSURE_BMP384);
    bool bmp580 = observer_board_lists(CAT_PRESSURE, PRESSURE_BMP580);
    bool bmp581 = observer_board_lists(CAT_PRESSURE, PRESSURE_BMP581);
    report.pressure = (report_pressure_t){.present = true,
        .part = bmp388 + bmp384 + bmp580 + bmp581 > 1 ? PRESSURE_PART_CONFLICT : bmp388 ? PRESSURE_PART_BMP388 :
                bmp384 ? PRESSURE_PART_BMP384 : bmp580 ? PRESSURE_PART_BMP580 :
                bmp581 ? PRESSURE_PART_BMP581 : PRESSURE_PART_NOT_LISTED};
    if (report.pressure.part == PRESSURE_PART_CONFLICT)
        ESP_LOGE(TAG, "the manifest lists more than one BMP barometer; none is measured until it is corrected");
    barometer_listed = observer_board_lists(CAT_PRESSURE, PRESSURE_MS5607);
    magnetometer_listed = observer_board_lists(CAT_SENSOR, SENSOR_MAG_MMC34160PJ);
    // The INA3221's channels mean something only with the board's rails and shunts.
    rails_listed = observer_board_lists(CAT_POWER, POWER_INA3221);
    if (rails_listed && !(board->rails[0].shunt_mohm || board->rails[1].shunt_mohm || board->rails[2].shunt_mohm)) {
        ESP_LOGE(TAG, "the manifest lists an INA3221, but the %s has no rail shunts for it; it is not used", board->name);
        rails_listed = false;
    }
    env_parts_t parts = {
        .mcp9808 = observer_board_lists_at(CAT_TEMP, TEMP_MCP9808, NVF_I2C_TEMPERATURE),
        .bmp3 = report.pressure.part == PRESSURE_PART_BMP388 ? ENV_BMP388 :
                report.pressure.part == PRESSURE_PART_BMP384 ? ENV_BMP384 : ENV_BMP3_NONE,
        .bmp5 = report.pressure.part == PRESSURE_PART_BMP580 ? ENV_BMP580 :
                report.pressure.part == PRESSURE_PART_BMP581 ? ENV_BMP581 : ENV_BMP5_NONE,
        .ms5607 = barometer_listed, .mmc34160 = magnetometer_listed, .ina3221 = rails_listed,
        .hdc = report.humidity.part == HUMIDITY_HDC2080 ? ENV_HDC2080 :
               report.humidity.part == HUMIDITY_HDC2022 ? ENV_HDC2022 : ENV_HDC_NONE,
    };
    // The rails' alert limits as shunt voltages: mA x mOhm = uV.
    for (unsigned c = 0; rails_listed && c < INA3221_CHANNELS; c++) {
        const observer_rail_t *rail = &board->rails[c];
        parts.rail_warn_uv[c] = (int32_t)rail->warn_ma * rail->shunt_mohm;
        parts.rail_crit_uv[c] = (int32_t)rail->crit_ma * rail->shunt_mohm;
    }
    // The regulator's sensor is the row's, at the row's address; the board's own MCP9808 is the
    // one at 0x18, and neither stands in for the other.
    regulator_listed = board && board->regulator.address &&
                       observer_board_lists_at(CAT_TEMP, TEMP_MCP9808, board->regulator.address);
    if (board && board->regulator.address && !regulator_listed)
        ESP_LOGW(TAG, "the manifest does not list the %s's %s spreader MCP9808 at 0x%02x; Wi-Fi is not throttled",
                 board->name, board->regulator.part, board->regulator.address);
    if (regulator_listed && !regulator_thermal_init(&regulator, &board->regulator.limits, esp_timer_get_time() / 1000)) {
        ESP_LOGE(TAG, "the %s's regulator limits are out of order; Wi-Fi is not throttled", board->name);
        regulator_listed = false;
    }
    parts.regulator_mcp9808 = regulator_listed ? board->regulator.address : 0;
    sht3x_listed = observer_board_lists_at(CAT_TEMP, TEMP_SHT35, NVF_I2C_HUMIDITY_SHT3X);
    hih8121_listed = observer_board_lists_at(CAT_SENSOR, SENSOR_HIH8121, NVF_I2C_HUMIDITY_HIH);
    parts.sht3x = sht3x_listed ? NVF_I2C_HUMIDITY_SHT3X : 0;
    parts.hih8121 = hih8121_listed ? NVF_I2C_HUMIDITY_HIH : 0;
    environment_configure(&parts);
    expander_listed = listed_at_with_pins(CAT_IO_EXPANDER, IO_MCP23008, NVF_I2C_IO_EXPANDER,
                                          board && board->exp_int_n >= 0,
                                          "MCP23008 interrupt collector");
    receiver_expander_listed = observer_board_lists_at(CAT_IO_EXPANDER, IO_MCP23008,
                                                        NVF_I2C_RECEIVER_EXPANDER);
    rail_alert_direct = rails_listed && board->pwr_alert_n >= 0;
    thermocouple_listed = listed_with_pins(CAT_SENSOR, SENSOR_THERMOCOUPLE_MAX31856,
                                           board && board->tc_sck >= 0, "MAX31856 thermocouple converter");
    imu_listed = listed_with_pins(CAT_IMU, IMU_ICM45686, board && board->imu_int1 >= 0 && board->imu_int2 >= 0,
                                  "ICM-45686 IMU");
    rtc_part = listed_rtc();
    observer_rtc_select(rtc_part);
    receiver_set_module(listed_receiver());
    if (board && observer_board_lists(CAT_COMM, COMM_W5500) && !observer_board_wired_uplink())
        ESP_LOGE(TAG, "the manifest lists a W5500, but this image or the %s cannot drive it; Ethernet is not used",
                 board->name);
}
// The chain's clock, latch and output enables are common to every board; its data pins
// are the board row's led_sdi (on-board chain) and led_panel_sdi (front panel).
enum { LED_CLOCK = 11, LED_LATCH = 12, LED_GREEN_OE = 47, LED_YELLOW_OE = 48 };
// The status byte of a 24-bit panel chain (the 162mm panel's U14) is PANEL_STATUS_RTK on OUT0
// and PANEL_STATUS_ATTENTION on OUT1 (panel_boot.h).
// The panel pins are part of the allocation record, not a private choice here.
_Static_assert((NVF_PIN(LED_CLOCK) | NVF_PIN(LED_LATCH) | NVF_PIN(LED_GREEN_OE) | NVF_PIN(LED_YELLOW_OE)) ==
               ((NVF_PIN(LED_CLOCK) | NVF_PIN(LED_LATCH) | NVF_PIN(LED_GREEN_OE) | NVF_PIN(LED_YELLOW_OE)) & NVF_PINS_COMMON),
    "a panel pin is missing from the board_reservations.h allocation record");
typedef struct {
    uint32_t magic;
    int32_t latitude, longitude;
    uint8_t seen, reserved[3];
} reception_history_t;
static reception_history_t history;
static bool history_dirty;
static int64_t next_history_write;
static void history_load(void)
{
    nvs_handle_t nvs;
    if (nvs_open("nvf_panel", NVS_READONLY, &nvs) != ESP_OK) return;
    size_t length = sizeof history;
    esp_err_t err = nvs_get_blob(nvs, "reception", &history, &length);
    nvs_close(nvs);
    if (err != ESP_OK || length != sizeof history || history.magic != 0x4e565001 ||
        history.latitude < -900000000 || history.latitude > 900000000 ||
        history.longitude < -1800000000 || history.longitude > 1800000000 ||
        history.seen & ~GNSS_REGIONAL_MASK || history.reserved[0] || history.reserved[1] || history.reserved[2])
        memset(&history, 0, sizeof history);
}
static uint8_t reception_history(const gnss_status_t *status, int64_t now)
{
    if (!gnss_status_position_fresh(status, now)) return 0;
    bool same = history.magic && gnss_status_same_place(history.latitude, history.longitude,
                                                       status->latitude, status->longitude);
    uint8_t previous = same ? history.seen : 0, seen = previous;
    if (status->satellites_valid && now >= status->satellites_ms && now - status->satellites_ms <= 15000)
        for (unsigned g = 0; g < 8; g++)
            if ((GNSS_REGIONAL_MASK & status->supported & (1u << g)) && status->tracked[g]) seen |= 1u << g;
    if (seen != previous) {
        history = (reception_history_t){.magic = 0x4e565001,
            .latitude = same ? history.latitude : status->latitude,
            .longitude = same ? history.longitude : status->longitude, .seen = seen};
        history_dirty = true;
    }
    if (history_dirty && now >= next_history_write) {
        nvs_handle_t nvs;
        esp_err_t err = nvs_open("nvf_panel", NVS_READWRITE, &nvs);
        if (err == ESP_OK) {
            err = nvs_set_blob(nvs, "reception", &history, sizeof history);
            if (err == ESP_OK) err = nvs_commit(nvs);
            nvs_close(nvs);
        }
        if (err == ESP_OK) { history_dirty = false; ESP_LOGI(TAG, "regional reception history saved, mask=0x%02x", history.seen); }
        else ESP_LOGW(TAG, "could not save reception history: %s", esp_err_to_name(err));
        next_history_write = now + 60000;
    }
    return seen;
}

// One register read through the bus's kept handle for that address (hardware_manifest.h).
static esp_err_t read_reg(uint8_t address, uint8_t reg, uint8_t *out, size_t length)
{
    const i2c_master_dev_handle_t dev = hardware_manifest_i2c_device(address);
    if (!dev) return ESP_ERR_INVALID_STATE;
    return i2c_master_transmit_receive(dev, &reg, 1, out, length, 100);
}
static bool crypto_command(i2c_master_dev_handle_t dev, uint8_t opcode, uint8_t mode,
                           uint16_t address, uint8_t *response, size_t length)
{
    uint8_t command[] = {3, 7, opcode, mode, address, address >> 8, 0, 0};
    uint16_t crc = hardware_crypto_crc(command + 1, 5);
    command[6] = crc; command[7] = crc >> 8;
    esp_err_t err = i2c_master_transmit(dev, command, sizeof command, 100);
    // Allow the slow clock-divider setting as well as the normal Info/Read path.
    vTaskDelay(pdMS_TO_TICKS(opcode == 0x1b ? 150 : 30));
    if (err == ESP_OK) err = i2c_master_receive(dev, response, length, 100);
    if (err != ESP_OK) { ESP_LOGW(TAG, "ATECC opcode 0x%02x transport: %s", opcode, esp_err_to_name(err)); return false; }
    if (response[0] == 4 && hardware_crypto_response(response, 4)) {
        ESP_LOGW(TAG, "ATECC opcode 0x%02x status=0x%02x", opcode, response[1]); return false;
    }
    return hardware_crypto_response(response, length);
}
static void crypto_rng_check(i2c_master_dev_handle_t dev)
{
    uint8_t response[35], previous[32];
    for (int i = 0; i < 3; i++) {
        // Random mode 1 requests no seed update. Discard all diagnostic samples.
        if (!crypto_command(dev, 0x1b, 1, 0, response, sizeof response)) {
            report.crypto.rng = 3;
            ESP_LOGW(TAG, "ATECC RNG unavailable; output is not trusted"); return;
        }
        if (!hardware_rng_sample_ok(response + 1, i ? previous : NULL)) {
            report.crypto.rng = 2;
            ESP_LOGE(TAG, "ATECC RNG FAIL: fixed/repeating output; output is not trusted"); return;
        }
        memcpy(previous, response + 1, sizeof previous);
    }
    memset(response, 0, sizeof response); memset(previous, 0, sizeof previous);
    report.crypto.rng = 1;
    ESP_LOGI(TAG, "ATECC RNG: 3 samples passed repetition screening; diagnostic only, not an entropy certification");
}
// crypto_open puts the ATECC to sleep, wakes it and opens a session with it. A sleeping ATECC
// does not ACK an ordinary scan. A 100 kHz zero-address wake token holds SDA low long enough;
// NACK on this token is expected.
//
// The sleep comes first because the part wakes on any 60 us of SDA held low, which another
// part's transfer on the shared bus does (a zero byte at 100 kHz is 80 us), and then sleeps of
// its own accord when its watchdog ends, 0.7 to 1.7 s after that wake. A session opened on a
// part already awake has only what is left of that time and fails at whichever command it
// runs out. Asleep first, the wake is this session's own and the whole time is its. The sleep
// flag goes unanswered by a part already asleep, which is expected too.
//
// The status display stays off the bus from here to crypto_close: its transfers are mostly
// zero bytes, and would otherwise fall in the quiet the part asks for after its wake and
// between the session's commands.
//
// False means the bus has no handle for the part; otherwise *dev is that handle, *woke says
// whether the wake response was confirmed, *err is that read's result, and the caller ends the
// session with crypto_close().
static bool crypto_display_held; // with the session, under crypto_lock
static bool crypto_open(i2c_master_dev_handle_t *dev, bool *woke, esp_err_t *err)
{
    const i2c_master_dev_handle_t wake = hardware_manifest_i2c_device(0);
    uint8_t zero = 0, sleep = 1, response[4] = {0};
    *dev = hardware_manifest_i2c_device(NVF_I2C_CRYPTO);
    if (!wake || !*dev) return false;
    crypto_display_held = oled_service_hold();
    (void)i2c_master_transmit(*dev, &sleep, 1, 100);
    vTaskDelay(pdMS_TO_TICKS(2));
    (void)i2c_master_transmit(wake, &zero, 1, 100);
    vTaskDelay(pdMS_TO_TICKS(10));
    *err = i2c_master_receive(*dev, response, 4, 100);
    *woke = *err == ESP_OK && hardware_crypto_response(response, 4) && response[1] == 0x11;
    return true;
}
static void crypto_close(i2c_master_dev_handle_t dev)
{
    uint8_t sleep = 1;
    (void)i2c_master_transmit(dev, &sleep, 1, 100);
    if (crypto_display_held) oled_service_release();
}
// One transmit per command. Only poll the response while the chip is busy.
static bool crypto_slot_command(i2c_master_dev_handle_t dev, uint8_t opcode, uint8_t mode,
                                uint16_t address, const uint8_t *input, size_t n,
                                uint8_t *output, size_t expected)
{
    uint8_t packet[40] = {3, (uint8_t)(n + 7), opcode, mode, (uint8_t)address, (uint8_t)(address >> 8)};
    uint8_t response[67];
    if (n > 32 || expected > 64) return false;
    if (n) memcpy(packet + 6, input, n);
    uint16_t crc = hardware_crypto_crc(packet + 1, n + 5);
    packet[n + 6] = (uint8_t)crc;
    packet[n + 7] = (uint8_t)(crc >> 8);
    if (i2c_master_transmit(dev, packet, n + 8, 100) != ESP_OK) return false;
    size_t size = expected ? expected + 3 : 4;
    int64_t end = esp_timer_get_time() + 1100000;
    do {
        vTaskDelay(pdMS_TO_TICKS(10) + 1);
        if (i2c_master_receive(dev, response, size, 30) != ESP_OK) continue;
        if (!hardware_crypto_response(response, size)) return false;
        if (!expected) return response[1] == 0;
        memcpy(output, response + 1, expected);
        return true;
    } while (esp_timer_get_time() < end);
    return false;
}

static bool observer_slot_zero(const uint8_t *digest, uint8_t out[64])
{
    if (!crypto_lock || !observer_board_lists(CAT_CRYPTO, CRYPTO_ATECC608C) ||
        xSemaphoreTake(crypto_lock, pdMS_TO_TICKS(2500)) != pdTRUE) return false;
    i2c_master_dev_handle_t dev;
    bool woke = false, ok = false;
    esp_err_t err;
    if (crypto_open(&dev, &woke, &err)) {
        uint8_t locks[4], slot[4], key[4];
        // The observer profile permits external signatures without a pairing secret.
        // Check both lock zones and the actual slot-0 words before using that key.
        ok = woke && crypto_slot_command(dev, 2, 0, 21, NULL, 0, locks, 4) &&
             locks[2] == 0 && locks[3] == 0 &&
             crypto_slot_command(dev, 2, 0, 5, NULL, 0, slot, 4) && slot[0] == 0x87 && slot[1] == 0x20 &&
             crypto_slot_command(dev, 2, 0, 24, NULL, 0, key, 4) && key[0] == 0x13 && key[1] == 0;
        if (ok && digest) {
            ok = crypto_slot_command(dev, 0x16, 3, 0, digest, 32, NULL, 0) &&
                 crypto_slot_command(dev, 0x41, 0x80, 0, NULL, 0, out, 64);
        } else if (ok) {
            ok = crypto_slot_command(dev, 0x40, 0, 0, NULL, 0, out, 64);
        }
        crypto_close(dev);
    }
    xSemaphoreGive(crypto_lock);
    return ok;
}

bool observer_tls_public_key(uint8_t point[64]) { return observer_slot_zero(NULL, point); }
bool observer_tls_sign_digest(const uint8_t digest[32], uint8_t sig[64]) { return observer_slot_zero(digest, sig); }

static void identify_crypto(void)
{
    report.crypto.checked_ms = esp_timer_get_time() / 1000;
    // Info, lock-byte Read, Random(no seed update), Sleep; no key/config writes or locks.
    i2c_master_dev_handle_t dev;
    bool woke;
    esp_err_t err;
    xSemaphoreTake(crypto_lock, portMAX_DELAY);
    if (!crypto_open(&dev, &woke, &err)) { xSemaphoreGive(crypto_lock); return; }
    uint8_t response[7] = {0};
    if (woke) {
        if (crypto_command(dev, 0x30, 0, 0, response, sizeof response)) {
            report.crypto.revision_valid = 1;
            memcpy(report.crypto.revision, response+1, 4);
            ESP_LOGI(TAG, "ATECC Info revision=%02x%02x%02x%02x%s (CRC verified)",
                response[1], response[2], response[3], response[4],
                !memcmp(response + 1, "\x00\x00\x60\x05", 4) ? "; ATECC608C" : "");
            if (response[1] == 0 && response[2] == 0 && response[3] == 0x60) {
                if (crypto_command(dev, 2, 0, 21, response, sizeof response)) {
                    report.crypto.config_lock = response[4] == 0x55 ? 1 : response[4] == 0 ? 2 : 3;
                    report.crypto.data_lock = response[3] == 0x55 ? 1 : response[3] == 0 ? 2 : 3;
                    ESP_LOGI(TAG, "ATECC config=%s data=%s (lock bytes %02x/%02x); provisioning not certified",
                        hardware_crypto_lock_state(response[4]), hardware_crypto_lock_state(response[3]), response[4], response[3]);
                } else ESP_LOGW(TAG, "ATECC lock state unknown");
                crypto_rng_check(dev);
            }
        } else ESP_LOGW(TAG, "ATECC woke, but Info revision was not verified (%s)", esp_err_to_name(err));
    } else ESP_LOGW(TAG, "ATECC at 0x60: wake response unconfirmed (%s)", esp_err_to_name(err));
    crypto_close(dev);
    xSemaphoreGive(crypto_lock);
}
static bool identifier_blank(const uint8_t *b, size_t n)
{
    bool zero = true, ones = true;
    for (size_t i = 0; i < n; i++) { zero = zero && b[i] == 0; ones = ones && b[i] == 0xff; }
    return zero || ones;
}
void observer_board_identity(observer_board_identity_t *out)
{
    *out = (observer_board_identity_t){0};
    nvf_board_identity_t identity;
    if (hardware_manifest_read_identity(&identity) == ESP_OK) {
        out->board_valid = identity.board_valid;
        memcpy(out->board_uid, identity.board_uid, sizeof out->board_uid);
        out->board_uid_address = identity.board_address;
        out->eeprom_valid = identity.eeprom_valid;
        memcpy(out->eeprom_uid, identity.eeprom_uid, sizeof out->eeprom_uid);
        out->eeprom_address = identity.eeprom_address;
    }
    out->revision_valid = report.manifest.capabilities_valid;
    out->revision = report.manifest.revision;
    if (!hardware_manifest_i2c_bus() || !crypto_lock) return;
    // Only the parts the manifest lists are read.
    uint8_t rtc_registers[7];
    if (rtc_part == OBSERVER_RTC_MAX31328 || rtc_part == OBSERVER_RTC_DS3231M) {
        // MAX31328 and DS3231M: their timekeeping registers answering is their presence; neither has a serial.
        out->rtc_model_id = rtc_part == OBSERVER_RTC_DS3231M ? NVF_RTC_DS3231 : NVF_RTC_MAX31328;
        out->rtc_present = read_reg(NVF_I2C_RTC_TCXO, 0, rtc_registers, sizeof rtc_registers) == ESP_OK;
    } else if (rtc_part == OBSERVER_RTC_MCP79412) {
        // MCP79412: verify the clock function at 0x6f as well as the factory EUI-64 in the
        // protected EEPROM block at 0x57. The EEPROM alone is not proof the expected RTC is fitted.
        out->rtc_model_id = NVF_RTC_MCP79412;
        out->rtc_present = read_reg(NVF_I2C_RTC, 0, rtc_registers, sizeof rtc_registers) == ESP_OK;
        out->rtc_valid = out->rtc_present && read_reg(NVF_I2C_RTC_EUI, 0xf0, out->rtc_eui64, 8) == ESP_OK &&
                         !identifier_blank(out->rtc_eui64, 8);
    }
    if (!observer_board_lists(CAT_CRYPTO, CRYPTO_ATECC608C)) return;
    i2c_master_dev_handle_t dev;
    bool woke;
    esp_err_t err;
    xSemaphoreTake(crypto_lock, portMAX_DELAY);
    if (crypto_open(&dev, &woke, &err)) {
        uint8_t block[35], word[7];
        // Read is opcode 2; mode bit 7 selects a 32-byte block and bits 0-1 the zone.
        // Configuration block 0 is readable in every lock state: SN[0:3] is bytes 0-3 and
        // SN[4:8] is bytes 8-12.
        if (woke && crypto_command(dev, 2, 0x80, 0, block, sizeof block)) {
            memcpy(out->atecc_serial, block + 1, 4); memcpy(out->atecc_serial + 4, block + 1 + 8, 5);
            out->atecc_valid = !identifier_blank(out->atecc_serial, 9);
        }
        // Slot 14 (72 bytes) is two 32-byte blocks and two 4-byte words of the data zone:
        // address = slot << 3 | word offset, block in bits 8-11. The part refuses this read
        // until its data zone is locked, which leaves the record reported as unreadable.
        bool ok = woke && out->atecc_valid;
        for (unsigned b = 0; ok && b < 2; b++) {
            ok = crypto_command(dev, 2, 0x82, 14 << 3 | b << 8, block, sizeof block);
            if (ok) memcpy(out->attestation + 32 * b, block + 1, 32);
        }
        for (unsigned w = 0; ok && w < 2; w++) {
            ok = crypto_command(dev, 2, 0x02, 14 << 3 | 2 << 8 | w, word, sizeof word);
            if (ok) memcpy(out->attestation + 64 + 4 * w, word + 1, 4);
        }
        out->attestation_valid = ok && !identifier_blank(out->attestation, sizeof out->attestation);
        if (!out->attestation_valid) memset(out->attestation, 0, sizeof out->attestation);
        crypto_close(dev);
    }
    xSemaphoreGive(crypto_lock);
}
static void identify_peripherals(void)
{
    i2c_master_bus_handle_t bus = hardware_manifest_i2c_bus();
    if (!bus) { ESP_LOGW(TAG, "shared I2C bus unavailable"); return; }
    // The parts the manifest lists, at the addresses the board's design gives them
    // (board_reservations.h); nothing else is probed.
    static const struct { uint8_t category, id, address; const char *name; } parts[] = {
        {CAT_TEMP, TEMP_MCP9808, NVF_I2C_TEMPERATURE, "temperature"},
        {CAT_SENSOR, SENSOR_HDC2080, NVF_I2C_HUMIDITY, "humidity"},
        {CAT_SENSOR, SENSOR_HDC2022, NVF_I2C_HUMIDITY, "humidity"},
        {CAT_TEMP, TEMP_SHT35, NVF_I2C_HUMIDITY_SHT3X, "SHT35 humidity"},
        {CAT_SENSOR, SENSOR_HIH8121, NVF_I2C_HUMIDITY_HIH, "HIH8121 humidity"},
        {CAT_PRESSURE, PRESSURE_BMP388, NVF_I2C_PRESSURE, "pressure"},
        {CAT_PRESSURE, PRESSURE_BMP384, NVF_I2C_PRESSURE, "pressure"},
        {CAT_PRESSURE, PRESSURE_BMP580, NVF_I2C_PRESSURE_BMP5, "pressure"},
        {CAT_PRESSURE, PRESSURE_BMP581, NVF_I2C_PRESSURE_BMP5, "pressure"},
        {CAT_PRESSURE, PRESSURE_MS5607, NVF_I2C_PRESSURE_ALT, "pressure"},
        {CAT_POWER, POWER_INA3221, NVF_I2C_RAIL_MONITOR, "rail monitor"},
        {CAT_RTC, RTC_MCP79412, NVF_I2C_RTC, "RTC"},
        {CAT_RTC, RTC_MAX31328, NVF_I2C_RTC_TCXO, "RTC"},
        {CAT_RTC, RTC_DS3231M, NVF_I2C_RTC_TCXO, "RTC"},
        {CAT_IMU, IMU_ICM45686, NVF_I2C_IMU, "IMU"},
        {CAT_SENSOR, SENSOR_MAG_MMC34160PJ, NVF_I2C_MAGNETOMETER, "magnetometer"},
        {CAT_IO_EXPANDER, IO_MCP23008, NVF_I2C_IO_EXPANDER, "I/O expander"},
        {CAT_IO_EXPANDER, IO_MCP23008, NVF_I2C_RECEIVER_EXPANDER, "receiver I/O expander"},
    };
    for (size_t i = 0; i < sizeof parts / sizeof parts[0]; i++) {
        if (!observer_board_lists_at(parts[i].category, parts[i].id, parts[i].address)) continue;
        const uint8_t address = parts[i].address;
        esp_err_t err = i2c_master_probe(bus, address, 100);
        ESP_LOGI(TAG, "%s at 0x%02x: %s", parts[i].name, address, esp_err_to_name(err));
        if (err != ESP_OK) continue;
        uint8_t data[7] = {0};
        if (address == 0x18 && read_reg(0x18, 6, data, 2) == ESP_OK &&
            read_reg(0x18, 7, data + 2, 2) == ESP_OK) {
            ESP_LOGI(TAG, "temperature IDs=%02x%02x/%02x%02x%s", data[0], data[1], data[2], data[3],
                data[0] == 0 && data[1] == 0x54 && data[2] == 4 ? "; MCP9808 verified" : "; unexpected identity");
        } else if (address == 0x40 && read_reg(0x40, 0xfc, data, 4) == ESP_OK) {
            ESP_LOGI(TAG, "humidity IDs=%02x%02x/%02x%02x%s", data[1], data[0], data[3], data[2],
                !memcmp(data, "\x49\x54\xd0\x07", 4) ? "; HDC2080/HDC2022 family verified (the manifest names the variant)" : "; unexpected identity");
        } else if (address == 0x76 && read_reg(0x76, 0, data, 1) == ESP_OK) {
            // The two parts answer alike, so the ID confirms the family and the manifest names the part.
            if (data[0] == 0x50)
                ESP_LOGI(TAG, "pressure chip ID=0x50; BMP388/BMP384 family verified (the manifest names the %s)",
                         parts[i].id == PRESSURE_BMP384 ? "BMP384" : "BMP388");
            else ESP_LOGI(TAG, "pressure chip ID=0x%02x; unexpected identity", data[0]);
        } else if (address == NVF_I2C_PRESSURE_BMP5 && read_reg(NVF_I2C_PRESSURE_BMP5, 0x01, data, 2) == ESP_OK) {
            ESP_LOGI(TAG, "pressure chip ID=0x%02x revision=0x%02x%s", data[0], data[1], data[0] == 0x50 ?
                "; BMP580/BMP581 family (ID cannot distinguish them)" : "; unexpected identity");
        } else if (address == NVF_I2C_RAIL_MONITOR && read_reg(NVF_I2C_RAIL_MONITOR, 0xfe, data, 2) == ESP_OK &&
                   read_reg(NVF_I2C_RAIL_MONITOR, 0xff, data + 2, 2) == ESP_OK) {
            ESP_LOGI(TAG, "rail monitor IDs=%02x%02x/%02x%02x%s", data[0], data[1], data[2], data[3],
                !memcmp(data, "\x54\x49\x32\x20", 4) ? "; INA3221 verified" : "; unexpected identity");
        } else if (address == 0x6f && read_reg(0x6f, 0, data, 7) == ESP_OK) {
            ESP_LOGI(TAG, "RTC registers readable: oscillator=%s battery-enable=%s power-fail=%s; clock not adopted",
                data[3] & 0x20 ? "running" : "stopped", data[3] & 8 ? "yes" : "no", data[3] & 0x10 ? "yes" : "no");
        } else if (address == NVF_I2C_RTC_TCXO && read_reg(NVF_I2C_RTC_TCXO, 0x0e, data, 2) == ESP_OK) {
            ESP_LOGI(TAG, "DS3231-family RTC control=0x%02x status=0x%02x: oscillator-stop flag %s; clock not adopted",
                data[0], data[1], data[1] & 0x80 ? "set" : "clear");
        }
    }
    if (observer_board_lists(CAT_CRYPTO, CRYPTO_ATECC608C)) identify_crypto();
    if (expander_listed) io_expander_log_status("at boot");
}
static void clock_bit(int bit)
{
    gpio_set_level(LED_CLOCK, 0);
    // The on-board chain and the front panel's chain show the same frame and share clock,
    // latch and output enables, so every fitted SDI line carries each bit.
    if (board && board->led_sdi >= 0) gpio_set_level(board->led_sdi, bit);
    if (board && board->led_panel_sdi >= 0) gpio_set_level(board->led_panel_sdi, bit);
    esp_rom_delay_us(2);
    gpio_set_level(LED_CLOCK, 1);
    esp_rom_delay_us(2);
    gpio_set_level(LED_CLOCK, 0);
}
static void panel_shift(int bit, void *ctx) { (void)ctx; clock_bit(bit); }
// verify: the expander samples the chain's SDO on GP0 before each clock of a 24-bit frame and
// checks it against the chain (io_expander_readback). At about 0.5 ms per I2C read it holds the
// LEDs dark for some 12 ms; the bus is not sped up for it.
static void panel_write(uint8_t status, uint8_t green, uint8_t yellow, unsigned percent, bool verify)
{
    // The readback's I2C reads set how long the lamps are dark, so the status display gives
    // up its turn on the bus first, before they go out.
    const bool display_held = verify && oled_service_hold();
    // OE also participates in TLC5916 mode switching. Hold both OE pins high
    // for the entire serial/latch transaction; PWM runs only while CLK is idle.
    if (pwm_ready) for (unsigned c = 0; c < 2; c++)
        ledc_stop(LEDC_LOW_SPEED_MODE, c, 1);
    // U12 (green) is nearest SDI and U13 (amber) receives the byte before it. A panel with
    // a status driver (U14, after U13) takes 24 bits, status first; a 16-bit chain fed the
    // same frame keeps the last two bytes, so both show the same colours.
    uint32_t bits = ((uint32_t)yellow << 8) | green;
    int first = 15;
    if (board && board->panel_status_byte) { bits |= (uint32_t)status << 16; first = 23; }
    if (verify && first == IO_EXPANDER_FRAME_BITS - 1) (void)io_expander_readback(bits, panel_shift, NULL);
    else for (int i = first; i >= 0; i--) clock_bit((bits >> i) & 1);
    gpio_set_level(LED_LATCH, 1); esp_rom_delay_us(2); gpio_set_level(LED_LATCH, 0);
    if (pwm_ready && percent) for (unsigned c = 0; c < 2; c++) {
        ledc_set_duty(LEDC_LOW_SPEED_MODE, c, panel_pwm_off_ticks(percent));
        ledc_update_duty(LEDC_LOW_SPEED_MODE, c);
    }
    if (display_held) oled_service_release();
}
#define PANEL_READBACK_MS 60000
static TaskHandle_t panel_task;
static void panel_refresh_task(void *arg)
{
    (void)arg;unsigned previous=UINT32_MAX,tick=0;bool rtk=false;rtk_stat_t rtk_pin={0};
    // The chain readback where the expander is listed: a verification write of the frame the
    // chain already holds, once the first frame is in and every 60 s after.
    const bool readback=expander_listed&&board->panel_status_byte;
    int64_t next_readback=0;
    // The boot sequence holds the panel until it ends; reception follows.
    const int64_t boot_ms=esp_timer_get_time()/1000;bool booting=true;
    TickType_t wake=xTaskGetTickCount();
    for(;;) {
        unsigned value=atomic_load(&panel_frame);uint8_t green=value,yellow=value>>8,alarm=value>>16;
        nr_alarm_leds(alarm,(uint64_t)esp_timer_get_time()/1000,&green,&yellow);
        // The panel's status driver, where fitted: RTK follows the receiver's RTK_STAT pin (low
        // while RTK is fixed, toggling while corrections are in use), sampled every 250 ms so a
        // toggling pin blinks the lamp rather than rewriting the chain at every pass, and the
        // same samples are the console's RTK_STAT report (rtk_stat.h); ATTENTION is lit while
        // an alarm pattern is active or the board task has a cause for an operator, and flashes
        // at the alarm pattern's pace for critical jamming and for spoofing.
        if(board&&board->rtk_stat>=0&&tick++%10==0){
            const bool high=gpio_get_level(board->rtk_stat)!=0;rtk=!high;
            if(rtk_stat_sample(&rtk_pin,high,esp_timer_get_time()/1000))
                atomic_store(&rtk_stat_report,RTK_STAT_REPORT|(rtk_pin.window_changes>0xffff?0xffffu:rtk_pin.window_changes)<<8|rtk_pin.state);
        }
        const unsigned attention=atomic_load(&panel_attention);
        const bool attention_lit=attention==PANEL_ATTENTION_FLASHING?((uint64_t)esp_timer_get_time()/1000/250)%2!=0:
                                 alarm||attention==PANEL_ATTENTION_ON;
        uint8_t status=board&&board->panel_status_byte?(rtk?PANEL_STATUS_RTK:0)|(attention_lit?PANEL_STATUS_ATTENTION:0):0;
        panel_lamps_t lamps;
        if(booting&&(booting=panel_boot_lamps(&boot_sequence,(uint32_t)(esp_timer_get_time()/1000-boot_ms),&lamps))){
            status=lamps.status;green=lamps.green;yellow=lamps.yellow;}
        // Blink the green row even on a dimmed panel. Leave the saved level alone.
        if (observer_wifi_reset_armed()) {
            green = (esp_timer_get_time()/500000) % 2 ? 0xff : 0;
            yellow = 0;
            if ((value >> 24) < 20) value = 20u << 24;
        }
        unsigned frame=(value&0xff000000u)|((unsigned)status<<16)|((unsigned)yellow<<8)|green;
        if(frame!=previous){panel_write(status,green,yellow,value>>24,false);previous=frame;}
        else if(readback&&esp_timer_get_time()/1000>=next_readback&&io_expander_ready()){
            panel_write(status,green,yellow,value>>24,true);
            next_readback=esp_timer_get_time()/1000+PANEL_READBACK_MS;
        }
        vTaskDelayUntil(&wake,pdMS_TO_TICKS(25));
    }
}
static void heater_report(const env_heater_status_t *s, report_heater_t *h)
{
    const env_heater_run_t *r = &s->run;
    *h = (report_heater_t){.present = s->active};
    if (!s->active) return;
    h->state = s->state; h->flags = (s->utc_valid ? 1 : 0) | (s->last_known ? 2 : 0);
    h->runs = s->runs > 255 ? 255 : s->runs; h->last_utc = s->last_utc;
    h->rh95_s = s->rh95_ms / 1000; h->rh98_s = s->rh98_ms / 1000; h->streak_s = s->streak_ms / 1000;
    if (!s->runs) return;
    h->start_ms = r->start_ms; h->stop = r->stop; h->valid = r->valid;
    h->on_ms = r->on_ms > UINT32_MAX ? UINT32_MAX : r->on_ms;
    h->recovery_ms = r->recovery_ms > UINT32_MAX ? UINT32_MAX : r->recovery_ms;
    // Invalid measurements stay zero on the wire.
    if (r->valid & ENV_RUN_RH_BEFORE) h->rh_before = lround(r->rh_before * 100);
    if (r->valid & ENV_RUN_RH_STOP) h->rh_stop = lround(r->rh_stop * 100);
    if (r->valid & ENV_RUN_HDC_BEFORE) h->hdc_before = lround(r->hdc_before * 100);
    if (r->valid & ENV_RUN_HDC_PEAK) h->hdc_peak = lround(r->hdc_peak * 100);
    if (r->valid & ENV_RUN_HDC_END) h->hdc_end = lround(r->hdc_end * 100);
    if (r->valid & ENV_RUN_MCP_BEFORE) h->mcp_before = lround(r->mcp_before * 100);
    if (r->valid & ENV_RUN_MCP_PEAK) h->mcp_peak = lround(r->mcp_peak * 100);
    if (r->valid & ENV_RUN_MCP_END) h->mcp_end = lround(r->mcp_end * 100);
}
// The latest IMU sample is reported only while it is this recent: still, the FIFO is
// drained every 1.28 s on INT1, or every 2.56 s without it.
#define MOTION_FRESH_MS 5000
static sensor_settings_t sensor_settings;
static const icm45686_profile_t *motion_profile;
// The MAX's sensors, each started and reported only when the manifest lists it.
static bool max_sensors_listed(void)
{
    return thermocouple_listed || imu_listed || barometer_listed || magnetometer_listed;
}
static void max_sensors_start(void)
{
    if (!max_sensors_listed()) return;
    esp_err_t err = sensor_settings_load(&sensor_settings);
    if (err != ESP_OK)
        ESP_LOGW(TAG, "sensor settings unreadable (%s); using the defaults", esp_err_to_name(err));
    motion_profile = sensor_settings.motion == SENSOR_MOTION_AERIAL ? &ICM45686_AERIAL : &ICM45686_SURFACE;
    ESP_LOGI(TAG, "sensor settings: %u Hz mains notch, %s motion profile", sensor_settings.mains_hz,
             sensor_motion_name(sensor_settings.motion));
    if (thermocouple_listed) {
        err = thermocouple_start(board->tc_sck, board->tc_mosi, board->tc_miso, board->tc_cs_n,
                                 board->tc_drdy_n, sensor_settings.mains_hz == 50);
        if (err != ESP_OK) ESP_LOGE(TAG, "thermocouple interface unavailable: %s", esp_err_to_name(err));
    }
    if (imu_listed) {
        err = motion_start(hardware_manifest_i2c_bus(), board->imu_int1, board->imu_int2, motion_profile);
        if (err != ESP_OK) ESP_LOGE(TAG, "IMU service unavailable: %s", esp_err_to_name(err));
    }
}
// A window sum over its time, rounded half away from zero.
static int16_t window_mean(int64_t sum, uint32_t span_ms)
{
    return (int16_t)(sum >= 0 ? (sum + span_ms / 2) / span_ms : -((-sum + span_ms / 2) / span_ms));
}
// Tag 11: the MS5607 barometer.
static void barometer_report(const env_barometer_t *barometer)
{
    report_barometer_t *b = &report.barometer;
    *b = (report_barometer_t){.present = true, .state = barometer->state};
    if (barometer->valid) {
        b->valid = 1; b->centi_c = barometer->centi_c; b->pressure_pa = barometer->pressure_pa;
        b->flags = barometer->pressure_pa < MS5607_FULL_MIN_PA || barometer->pressure_pa > MS5607_FULL_MAX_PA;
    }
}
// Tag 12: the MAX31856 thermocouple converter.
static void thermocouple_report(void)
{
    env_thermocouple_t thermocouple;
    thermocouple_sample(&thermocouple);
    report_thermocouple_t *t = &report.thermocouple;
    *t = (report_thermocouple_t){.present = true, .state = thermocouple.configured,
        .config = MAX31856_TYPE_K | (thermocouple.filter_50hz ? 0x10 : 0)};
    if (thermocouple.configured) {
        const max31856_sample_t *s = &thermocouple.sample;
        t->valid = s->valid; t->flags = s->fresh; t->fault = s->fault;
        t->tc_centi_c = s->tc_centi_c; t->cj_centi_c = s->cj_centi_c;
    }
}
// Tag 13: the ICM-45686 IMU and MMC34160PJ magnetometer summary. A part the manifest does
// not list reads as not responding and contributes no values.
static void motion_report(const env_magnetometer_t *magnetometer, int64_t magnetometer_ms)
{
    motion_status_t motion = {0};
    if (imu_listed) motion_snapshot(&motion);
    int64_t now = esp_timer_get_time() / 1000;
    report_motion_t *m = &report.motion;
    const icm45686_profile_t *p = motion_profile;
    *m = (report_motion_t){.present = true, .imu_state = motion.ready, .mag_state = magnetometer->ready,
        .profile = sensor_settings.motion, .moving = motion.stats.moving,
        .rate_decihz = motion.stats.moving ? p->moving_decihz : ICM45686_STILL_DECIHZ,
        .accel_fs_g = p->accel_fs_g, .gyro_fs_dps = p->gyro_fs_dps, .packets = motion.stats.packets,
        .overflows = motion.stats.overflows, .resyncs = motion.stats.resyncs,
        .rate_changes = motion.stats.rate_changes};
    if (motion.ready && motion.stats.latest_valid && (int64_t)motion.latest_ms + MOTION_FRESH_MS >= now) {
        m->valid |= 1;
        memcpy(m->accel, motion.stats.accel, sizeof m->accel);
        memcpy(m->gyro, motion.stats.gyro, sizeof m->gyro);
        m->imu_centi_c = (int16_t)(motion.stats.temp * 50 + 2500); // FIFO temperature: C = raw / 2 + 25
        m->imu_ms = motion.latest_ms;
    }
    const icm45686_window_t *w = &motion.stats.window[ICM45686_WINDOW_REPORT];
    if (w->valid && w->span_ms) {
        // One count is range/32768 of a g or of a degree per second.
        double g = p->accel_fs_g / 32768.0, dps = p->gyro_fs_dps / 32768.0;
        m->valid |= 2;
        m->window_samples = w->samples; m->window_ms = w->span_ms;
        for (unsigned axis = 0; axis < 3; axis++) {
            m->accel_mean[axis] = window_mean(w->accel_sum[axis], w->span_ms);
            m->gyro_mean[axis] = window_mean(w->gyro_sum[axis], w->span_ms);
        }
        m->accel_min_mg = (uint16_t)lround(sqrt((double)w->accel_min_sq) * g * 1000.0);
        m->accel_max_mg = (uint16_t)lround(sqrt((double)w->accel_max_sq) * g * 1000.0);
        m->gyro_max_decidps = (uint16_t)lround(sqrt((double)w->gyro_max_sq) * dps * 10.0);
    }
    if (magnetometer->valid) {
        m->valid |= 4;
        memcpy(m->mag, magnetometer->sample.field, sizeof m->mag);
        memcpy(m->mag_offset, magnetometer->sample.offset, sizeof m->mag_offset);
        m->mag_ms = (uint64_t)magnetometer_ms;
    }
}
// The rails named in a channel mask (bit 0 is channel 1), or "none".
static const char *rail_names(uint8_t channels, char *out, size_t size)
{
    size_t used = 0;
    out[0] = 0;
    for (unsigned c = 0; c < INA3221_CHANNELS && used < size; c++) {
        if (!(channels & (1u << c))) continue;
        int n = snprintf(out + used, size - used, "%s%s", used ? " " : "", board->rails[c].name);
        if (n < 0) break;
        used += (size_t)n;
    }
    return used ? out : "none";
}
// The INA3221's latched alerts, from the read on PWR_ALERT_N or from a rail sample whose reads
// cleared the flags first: which rail tripped which limit. A set of flags already logged is
// repeated at most every 10 s, as the expander's lines are.
static uint16_t rail_alert_logged;
static int64_t rail_alert_logged_ms;
static void rail_alerts_log(uint16_t mask_enable, int64_t now)
{
    ina3221_alerts_t a;
    ina3221_decode_alerts(mask_enable, &a);
    const uint16_t flags = mask_enable & INA3221_MASK_ALERTS;
    if (!flags) return;
    io_expander_rail_alert(flags, now);
    if (flags == rail_alert_logged && now - rail_alert_logged_ms < 10000) return;
    rail_alert_logged = flags;
    rail_alert_logged_ms = now;
    char critical[48], warning[48];
    ESP_LOGW(TAG, "INA3221 alert: critical %s, warning %s%s (Mask/Enable flags 0x%04x)",
             rail_names(a.critical, critical, sizeof critical), rail_names(a.warning, warning, sizeof warning),
             a.summation ? ", shunt-voltage sum" : "", flags);
}
// The direct alert line's falling edge: the board task reads the flags on its next pass, now.
static void IRAM_ATTR rail_alert_isr(void *arg)
{
    (void)arg;
    BaseType_t woken = pdFALSE;
    if (board_task_handle) vTaskNotifyGiveFromISR(board_task_handle, &woken);
    portYIELD_FROM_ISR(woken);
}
// The handler goes on once the board task exists. Without it the line is still read at every
// pass, the alert latched until then, so only the wake is lost.
static void rail_alert_start(void)
{
    if (!rail_alert_direct) return;
    const int pin = board->pwr_alert_n;
    esp_err_t err = gpio_install_isr_service(0);
    if (err == ESP_ERR_INVALID_STATE) err = ESP_OK; // another driver installed it
    if (err == ESP_OK) err = gpio_set_intr_type(pin, GPIO_INTR_NEGEDGE);
    if (err == ESP_OK) err = gpio_isr_handler_add(pin, rail_alert_isr, NULL);
    if (err != ESP_OK)
        ESP_LOGW(TAG, "PWR_ALERT_N interrupt on GPIO%d unavailable (%s); the line is read every %d ms instead",
                 pin, esp_err_to_name(err), BOARD_PASS_MS);
    else
        ESP_LOGI(TAG, "PWR_ALERT_N on GPIO%d: falling-edge interrupt reads the INA3221's latched alerts", pin);
}
// PWR_ALERT_N went low: reading Mask/Enable decodes the alert and releases the latched line.
static int64_t rail_alert_failed_ms = INT64_MIN / 2; // never
static void rail_alert_read(int64_t now)
{
    ina3221_alerts_t alerts;
    if (environment_rail_alerts(&alerts)) {
        rail_alerts_log(alerts.mask_enable, now);
    } else if (now - rail_alert_failed_ms >= 10000) {
        rail_alert_failed_ms = now;
        ESP_LOGW(TAG, "PWR_ALERT_N asserted, but the INA3221's alert flags could not be read");
    }
}
// Tag 16: the INA3221's three rails, with the board's shunts; current = shunt uV / mOhm.
static void rails_report(void)
{
    env_rails_t rails;
    environment_sample_rails(&rails);
    rail_alerts_log(rails.alert_flags, esp_timer_get_time() / 1000);
    report_rails_t *r = &report.rails;
    *r = (report_rails_t){.present = true, .state = rails.ready};
    for (unsigned c = 0; c < 3; c++) {
        const observer_rail_t *rail = &board->rails[c];
        r->shunt_mohm[c] = rail->shunt_mohm;
        if (!rails.valid || !rail->shunt_mohm) continue;
        r->valid |= 1u << c;
        r->bus_mv[c] = (int16_t)rails.sample.bus_mv[c];
        r->shunt_uv[c] = rails.sample.shunt_uv[c];
        ESP_LOGI(TAG, "rail %s: %.3f V, %ld mA (%.2f mV across %u mOhm)", rail->name, rails.sample.bus_mv[c] / 1000.0,
                 (long)(rails.sample.shunt_uv[c] / rail->shunt_mohm), rails.sample.shunt_uv[c] / 1000.0,
                 (unsigned)rail->shunt_mohm);
    }
}
// The Wi-Fi throttle's actuator, from the board task alone. The radio's own maximum is read at
// the first chance, before any cap, and stands at level 0. A Wi-Fi restart can reset the
// driver's limit, so each sample compares the limit with what the last setting left and sets
// it again when they differ; before Wi-Fi starts there is nothing to set, and the cap applies
// once it does. The driver rounds a setting to its table, so the read-back is what is compared.
static int8_t wifi_tx_baseline, wifi_tx_target, wifi_tx_expected;
static int64_t wifi_tx_failed_ms = INT64_MIN / 2; // never
static void wifi_throttle_apply(uint8_t level, int64_t now)
{
    int8_t current;
    if (esp_wifi_get_max_tx_power(&current) != ESP_OK) return;
    if (!wifi_tx_baseline) {
        wifi_tx_baseline = wifi_tx_target = wifi_tx_expected = current;
        ESP_LOGI(TAG, "Wi-Fi maximum transmit power %.2f dBm before any throttle", current / 4.0);
    }
    const int8_t cap = regulator_thermal_tx_cap(level);
    const int8_t want = cap && cap < wifi_tx_baseline ? cap : wifi_tx_baseline;
    if (want == wifi_tx_target && current == wifi_tx_expected) return;
    const bool restored = want == wifi_tx_target;
    esp_err_t err = esp_wifi_set_max_tx_power(want);
    if (err == ESP_OK) err = esp_wifi_get_max_tx_power(&current);
    if (err != ESP_OK) {
        if (now - wifi_tx_failed_ms >= 60000) {
            wifi_tx_failed_ms = now;
            ESP_LOGW(TAG, "Wi-Fi transmit power not set to %.2f dBm: %s; retrying at each sample", want / 4.0,
                     esp_err_to_name(err));
        }
        return;
    }
    wifi_tx_target = want;
    wifi_tx_expected = current;
    if (restored) ESP_LOGI(TAG, "Wi-Fi transmit limit %.2f dBm set again after the radio reset it", current / 4.0);
}
// Every five seconds: a regulator-spreader reading into the throttle, and the radio's limit
// checked. The reading is the regulator's, not the air's: it moves the throttle and its own
// telemetry tag, never the environmental readings or an alarm.
#define REGULATOR_SAMPLE_MS 5000
static int64_t next_regulator;
static bool regulator_responding;
static void regulator_poll(int64_t now)
{
    if (!regulator_listed || now < next_regulator) return;
    next_regulator = now + REGULATOR_SAMPLE_MS;
    env_regulator_t r;
    environment_sample_regulator(&r);
    const uint8_t before = regulator.level;
    if (regulator_thermal_sample(&regulator, now, r.valid, r.centi_c)) {
        const int8_t cap = regulator_thermal_tx_cap(regulator.level);
        if (cap) ESP_LOGI(TAG, "%s spreader %.2f C: Wi-Fi throttle level %u of %u, transmit power capped at %.2f dBm",
                          board->regulator.part, regulator.centi_c / 100.0, regulator.level,
                          (unsigned)(REGULATOR_THERMAL_LEVELS - 1), cap / 4.0);
        else ESP_LOGI(TAG, "%s spreader %.2f C: Wi-Fi throttle released from level %u", board->regulator.part,
                      regulator.centi_c / 100.0, before);
    }
    const bool responding = regulator_thermal_responding(&regulator, now);
    if (regulator_responding && !responding)
        ESP_LOGW(TAG, "%s spreader temperature unavailable for %d s; the Wi-Fi throttle holds at level %u until it reads again",
                 board->regulator.part, REGULATOR_THERMAL_LOST_MS / 1000, regulator.level);
    regulator_responding = responding;
    wifi_throttle_apply(regulator.level, now);
}
// Tag 23: the regulator sensor and the throttle, at the report's cadence.
static void regulator_report(int64_t now)
{
    const regulator_thermal_t *t = &regulator;
    const bool responding = regulator_thermal_responding(t, now);
    const uint64_t throttled_s = t->throttled_ms / 1000;
    report_regulator_t *g = &report.regulator;
    *g = (report_regulator_t){.present = true, .state = responding, .level = t->level,
        .tx_cap = (uint8_t)regulator_thermal_tx_cap(t->level), .changes = t->changes,
        .throttled_s = throttled_s > UINT32_MAX ? UINT32_MAX : (uint32_t)throttled_s,
        .throttle_centi_c = t->limits.throttle_centi_c, .full_centi_c = t->limits.full_centi_c,
        .release_centi_c = t->limits.release_centi_c};
    if (responding) { g->valid |= 1; g->centi_c = t->centi_c; }
    if (t->peak_valid) { g->valid |= 2; g->peak_centi_c = t->peak_centi_c; }
    if (responding)
        ESP_LOGI(TAG, "%s spreader %.2f C (peak %.2f C since the last report), Wi-Fi throttle level %u",
                 board->regulator.part, t->centi_c / 100.0, t->peak_centi_c / 100.0, t->level);
}
// Tags 24 and 25: the humidity sensors beside the HDC, each when listed.
static void humidity_extra_report(void)
{
    env_humidity_t h;
    if (sht3x_listed) {
        environment_sample_sht3x(&h);
        report.sht3x = (report_humidity_extra_t){.present = true, .state = h.ready, .valid = h.valid,
            .centi_c = h.centi_c, .centi_rh = h.centi_rh};
    }
    if (hih8121_listed) {
        environment_sample_hih8121(&h);
        report.hih8121 = (report_humidity_extra_t){.present = true, .state = h.ready, .valid = h.valid,
            .status = h.status, .centi_c = h.centi_c, .centi_rh = h.centi_rh};
    }
}
// Tags 11-13, each present only when its parts are listed.
static void max_sensors_report(void)
{
    if (!max_sensors_listed()) return;
    env_barometer_t barometer;
    env_magnetometer_t magnetometer;
    environment_sample_max(&barometer, &magnetometer);
    int64_t magnetometer_ms = esp_timer_get_time() / 1000;
    if (barometer_listed) barometer_report(&barometer);
    if (thermocouple_listed) thermocouple_report();
    if (imu_listed || magnetometer_listed) motion_report(&magnetometer, magnetometer_ms);
}
static void report_poll(const gnss_status_t *status, int64_t now, uint8_t expected, bool utc_valid, int64_t utc)
{
    bool event_pending = status->event_count != report_policy.last.event_count;
    bool requested=reception_snapshot_due((uint64_t)now);
    bool force = (event_pending || requested) && now - last_environment >= 5000;
    if (now < next_environment && !force) return;
    env_sample_t sample;
    env_heater_status_t heater;
    report_environment_t *e = &report.environment;
    *e = (report_environment_t){0};
    environment_sample(hardware_manifest_i2c_bus(), now, utc_valid, utc, &sample, &e->ready, &heater);
    max_sensors_report();
    if (rails_listed) rails_report();
    if (regulator_listed) regulator_report(now);
    humidity_extra_report();
    report.rtc_temperature = observer_rtc_temperature(); // tag 26, on boards whose RTC measures it
    // After every sample, so no component's time is later than the report's.
    last_environment = esp_timer_get_time() / 1000;
    next_environment = last_environment + 30000;
    if (sample.mcp_valid) { e->valid |= 1; e->mcp_centi_c = lround(sample.mcp_c * 100); }
    if (sample.hdc_valid) { e->valid |= 2; e->hdc_centi_c = lround(sample.hdc_c * 100); e->rh_centi_percent = lround(sample.rh_percent * 100); }
    if (sample.bmp_valid) { e->valid |= 4; e->bmp_centi_c = lround(sample.bmp_c * 100); e->pressure_pa = lround(sample.pressure_pa); }
    heater_report(&heater, &report.heater);
    report.uptime_ms = last_environment;
    report.event_count = status->event_count; report.event_ms = status->event_ms;
    report.event_flags = status->event_flags; report.event_states = status->event_states;
    report.rtc = observer_rtc_status();
    report.boot = journal_boot_report();
    // Tag 27: what the RTC has shown of its backup. A board without an RTC sends none.
    const observer_rtc_backup_t backup = observer_rtc_backup();
    report.rtc_backup = (report_rtc_backup_t){.present = backup.tracked, .state = (uint8_t)backup.state};
    if (backup.tracked && backup.proven) {
        report.rtc_backup.down_utc = (uint64_t)backup.loss.down; report.rtc_backup.up_utc = (uint64_t)backup.loss.up;
    }
    report.reason = observer_report_due(&report_policy, &report);
    // An unstamped boot report only reaches history. Send the first timed
    // sample at the normal sensor poll instead of waiting five minutes.
    uint64_t stamp = report_now_ns ? report_now_ns() : 0;
    if (stamp && report_policy.sent && !stamped_report_queued) report.reason |= REPORT_CHECKIN;
    if(requested)report.reason|=REPORT_CHANGE;
    if (!report.reason) return;
    report_receiver_t *r = &report.receiver;
    *r = (report_receiver_t){.supported=status->supported, .expected=expected,
        .jam=status->jam, .spoof=status->spoof, .rf_ms=status->rf_ms, .status_ms=status->status_ms};
    bool sats_fresh = status->satellites_valid && now >= status->satellites_ms && now - status->satellites_ms <= 15000;
    if (sats_fresh) { r->valid |= 1; memcpy(r->tracked, status->tracked, 8); }
    if (gnss_status_position_fresh(status, now)) r->valid |= 2;
    if (status->rf_valid && now >= status->rf_ms && now - status->rf_ms <= 15000) r->valid |= 4;
    if (status->status_valid && now >= status->status_ms && now - status->status_ms <= 15000) r->valid |= 8;
    size_t used, capacity, count; bool psram;
    spool_memory_stats(&used, &capacity, &psram);
    spool_stats(NULL, &report.resources.dropped, &count);
    report.resources.psram=psram; report.resources.used=used;
    report.resources.capacity=capacity; report.resources.queued=count;
    report.resources.internal_free=heap_caps_get_free_size(MALLOC_CAP_INTERNAL | MALLOC_CAP_8BIT);
    report.resources.psram_free=heap_caps_get_free_size(MALLOC_CAP_SPIRAM);
    // Static: the board task is the only caller, and its stack is sized for its work, not these.
    static uint8_t body[OBSERVER_REPORT_MAX], record[OBSERVER_REPORT_MAX + GNF1_RECORD_HDR];
    size_t length = observer_report_encode(body, sizeof body, &report);
    if(requested)length=reception_snapshot_append(body,length,sizeof body,status,(uint64_t)last_environment);
    if (!length) return;
    size_t n = gnf1_encode_telem(record, stamp, GNF1_T_OBSERVER, body, length);
    if (n && spool_append(record, n)) {
        if (stamp) stamped_report_queued = true;
        observer_report_sent(&report_policy, &report);
        reports_queued++;
        if(requested)reception_snapshot_queued();
        if (imu_listed) motion_report_sent();
        if (regulator_listed) regulator_thermal_report_sent(&regulator);
        ESP_LOGI(TAG, "ObserverDetails queued: reason=0x%02x environment=0x%02x RTC=0x%02x EEPROM=%u RNG=%u events=%lu bytes=%u",
            report.reason, e->valid, report.rtc.flags, report.manifest.action, report.crypto.rng,
            (unsigned long)report.event_count, (unsigned)n);
    }
}
static size_t append_update(uint8_t *body,size_t length,size_t capacity) {
    if(!length || length+143>capacity)return length;
    if(!nvf_update_wire(body+length+3))return length;
    body[length]=9;body[length+1]=0;body[length+2]=140;return length+143;
}
static void timing_poll(const gnss_status_t *status)
{
    uint64_t now=esp_timer_get_time()/1000;
    pulse_timing_poll(now*1000,&report.timing);
    observer_rtc_square_wave_status(&report.timing.rtc_state,&report.timing.rtc_control,&report.timing.rtc_trim);
    if (status->tp_valid && now >= (uint64_t)status->tp_ms && now-status->tp_ms <= 3000) {
        report.timing.flags |= 2; report.timing.tp_flags=status->tp_flags;
        report.timing.tp_ref=status->tp_ref; report.timing.tp_ms=status->tp_ms;
    }
    if (now < next_timing) return;
    next_timing=now+1000;
    observer_rtc_discipline(&report.timing,gnss_status_position_fresh(status,(int64_t)now));
    static uint8_t body[OBSERVER_REPORT_MAX], record[OBSERVER_REPORT_MAX+GNF1_RECORD_HDR];
    size_t length=observer_timing_encode(body,sizeof body,&report.timing,esp_timer_get_time()/1000);
    if (!length) return;
    length=append_update(body,length,sizeof body);
    length=append_attention(body,length,sizeof body,status);
    size_t n=gnf1_encode_telem(record,report_now_ns ? report_now_ns() : 0,GNF1_T_OBSERVER,body,length);
    if (n) (void)spool_append(record,n);
    // Same versioned bytes as collector telemetry. A serial capture can produce
    // plots and count audits before networking/enrollment is commissioned.
    static const char digits[]="0123456789abcdef";
    static char hex[2*OBSERVER_REPORT_MAX+1];
    for (size_t i=0;i<length;i++) { hex[2*i]=digits[body[i]>>4]; hex[2*i+1]=digits[body[i]&15]; }
    hex[2*length]=0;
    ESP_LOGI("pulse_timing","sample=%s",hex);
}
// Each pass: what needs attention now, for the lamp and the display, and one log line when
// that changes. A rail alert that persists is logged again at every rail sample, 30 s apart
// at most, so it counts for a minute from its last line.
static void attention_poll(const gnss_status_t *status, uint8_t alarm, int64_t now)
{
    taskENTER_CRITICAL(&policy_lock);
    const attention_policy_t policy = lamp_policy;
    taskEXIT_CRITICAL(&policy_lock);
    const uint8_t raw = gnss_status_attention(status, now);
    receiver_attention = attention_display(&lamp_state, &policy, status, raw, now);
    rail_attention = rail_alert_logged && now - rail_alert_logged_ms < 60000;
    const bool flashing = (receiver_attention & GNSS_ATTENTION_FLASHING) != 0;
    atomic_store(&panel_attention, flashing ? PANEL_ATTENTION_FLASHING :
                 receiver_attention || rail_attention ? PANEL_ATTENTION_ON : PANEL_ATTENTION_OFF);
    static unsigned logged; // the receiver's flags; bit 8 the reception alarm, bit 9 a rail alert
    const unsigned causes = receiver_attention | (alarm ? 0x100u : 0) | (rail_attention ? 0x200u : 0);
    active_causes = raw | (causes & 0x300);
    displayed_causes = causes;
    if (causes == logged) return;
    logged = causes;
    const bool lamp = board && board->panel_status_byte;
    if (!causes) {
        ESP_LOGI(TAG, "attention: nothing now%s", lamp ? "; the panel's ATTENTION lamp is off" : "");
        return;
    }
    char text[160] = "";
    size_t used = receiver_attention ? gnss_status_attention_text(receiver_attention, text, sizeof text) : 0;
    if (alarm) used += (size_t)snprintf(text + used, sizeof text - used, "%sreception alarm", used ? ", " : "");
    if (rail_attention) (void)snprintf(text + used, sizeof text - used, "%spower rail alert", used ? ", " : "");
    ESP_LOGW(TAG, "attention: %s%s", text, !lamp ? "" : flashing ? "; the panel's ATTENTION lamp flashes" :
             "; the panel's ATTENTION lamp is lit");
}
// What a status display shows of this pass (observer_board_view): the latest environmental
// sample's readings, the pulse, what needs attention and the brightness.
static void view_publish(uint8_t alarm)
{
    const report_environment_t *e = &report.environment;
    observer_board_view_t v = {.temperature_valid = (e->valid & 3) != 0, .humidity_valid = (e->valid & 2) != 0,
        .pressure_valid = (e->valid & 4) != 0, .centi_c = e->valid & 1 ? e->mcp_centi_c : e->hdc_centi_c,
        .centi_rh = e->rh_centi_percent, .pressure_pa = e->pressure_pa,
        .rtc_temperature_valid = report.rtc_temperature.present && report.rtc_temperature.valid,
        .rtc_centi_c = report.rtc_temperature.centi_c,
        .pulse_known = report.timing.present && (report.timing.channel[0].flags & TIMING_ENABLED),
        .pulse = (report.timing.channel[0].flags & TIMING_FRESH) != 0,
        .receiver_attention = receiver_attention, .rail_alert = rail_attention, .reception_alarm = alarm != 0,
        .brightness = applied_brightness, .boot = boot_number, .receiver = receiver_name};
    for (unsigned c = 0; rails_listed && c < 3; c++) {
        const observer_rail_t *rail = &board->rails[c];
        if (!rail->shunt_mohm) continue;
        v.rail[c].name = rail->name;
        v.rail[c].valid = (report.rails.valid >> c & 1) != 0;
        v.rail[c].bus_mv = report.rails.bus_mv[c];
        v.rail[c].ma = report.rails.shunt_uv[c] / rail->shunt_mohm;
    }
    taskENTER_CRITICAL(&view_lock);
    view = v;
    taskEXIT_CRITICAL(&view_lock);
}
void observer_board_view(observer_board_view_t *out)
{
    taskENTER_CRITICAL(&view_lock);
    *out = view;
    taskEXIT_CRITICAL(&view_lock);
}
bool observer_board_serial(uint32_t *last)
{
    // Written once by observer_board_manifest, before any task that asks.
    *last = boot_sequence.identity;
    return boot_sequence.identity_valid;
}
// Measured on xtensa with -fstack-usage: with the receiver status, the journal copy and
// reception's wire scratch in static storage, the deepest measured path (board_task 192 B,
// reception_poll 1168 B and the non-inlined nrp_decode temporary 2128 B) is about 3.4 KiB.
// NVS commits, I2C transfers and float formatting underneath add frames the compiler
// cannot see, so the budget is several times that; the task logs its minimum free stack
// to confirm it.
#define BOARD_TASK_STACK 12288
#define BOARD_STACK_MARGIN 1024
#define BOARD_STACK_REPORT_MS (60 * 60 * 1000)
static void board_stack_report(const char *when)
{
    unsigned free_bytes = (unsigned)uxTaskGetStackHighWaterMark(NULL);
    if (free_bytes < BOARD_STACK_MARGIN)
        ESP_LOGW(TAG, "board stack minimum free=%u bytes %s: under the %u-byte margin",
                 free_bytes, when, (unsigned)BOARD_STACK_MARGIN);
    else ESP_LOGI(TAG, "board stack minimum free=%u bytes %s", free_bytes, when);
    // The panel refresh task's deepest path is the chain readback's I2C reads, where it runs.
    if (panel_task && expander_listed)
        ESP_LOGI(TAG, "panel refresh stack minimum free=%u bytes %s",
                 (unsigned)uxTaskGetStackHighWaterMark(panel_task), when);
}
// The RTK_STAT pin's state, once per change, from the panel task's report.
static void rtk_stat_log(void)
{
    const unsigned report = atomic_exchange(&rtk_stat_report, 0);
    if (!report) return;
    const rtk_stat_state_t state = (rtk_stat_state_t)(report & 0xff);
    if (state == RTK_STAT_TOGGLING)
        ESP_LOGI(TAG, "RTK_STAT toggling, %u changes in %u s: %s", (report >> 8) & 0xffffu,
                 (unsigned)(RTK_STAT_WINDOW_MS / 1000), rtk_stat_meaning(state));
    else
        ESP_LOGI(TAG, "RTK_STAT %s: %s", rtk_stat_name(state), rtk_stat_meaning(state));
}
static void board_task(void *arg)
{
    (void)arg;
    esp_err_t timing_error=pulse_timing_start();
    if (timing_error != ESP_OK) ESP_LOGW(TAG,"pulse capture unavailable: %s; GNSS continues",esp_err_to_name(timing_error));
    identify_peripherals();
    max_sensors_start();
    history_load();
    uint8_t previous_green = 255, previous_yellow = 255;
    bool brightness_dirty = false, report_stack_logged = false;
    int64_t next_brightness_write = 0, next_stack_report = 0;
    int64_t next_expander_report = esp_timer_get_time() / 1000 + BOARD_STACK_REPORT_MS;
    // Static: this task is the only user, and together they are 2.8 KB.
    static gnss_status_t status;
    static observer_report_t journal_report;
    for (;;) {
        receiver_status(&status);
        uint8_t green, yellow;
        int64_t now = esp_timer_get_time() / 1000;
        uint8_t learned = reception_history(&status, now);
        gnss_status_leds(&status, now, learned, pusher_connected(), &green, &yellow);
        uint8_t alarm=reception_poll(&status,(uint64_t)now,report_now_ns);
        // The expander: configured again while it is not, and the INA3221's alert read (which
        // releases its latched line) when PWR_ALERT_N has gone low.
        if (expander_listed && io_expander_poll() && rails_listed) rail_alert_read(now);
        // The direct line stays low while an alert is latched, whether or not its edge woke us.
        if (rail_alert_direct && gpio_get_level(board->pwr_alert_n) == 0) rail_alert_read(now);
        attention_poll(&status, alarm, now);
        rtk_stat_log();
        unsigned requested = atomic_load(&brightness);
        bool brightness_changed = requested != applied_brightness;
        applied_brightness = requested;
        atomic_store(&panel_frame,(applied_brightness<<24)|((unsigned)alarm<<16)|((unsigned)yellow<<8)|green);
        if (green != previous_green || yellow != previous_yellow || brightness_changed) {
            if (brightness_changed) ESP_LOGI(TAG, "panel brightness=%u%%", applied_brightness);
            ESP_LOGI(TAG, "panel green=0x%02x yellow=0x%02x (SBAS GPS GAL BDS GLO QZSS NavIC uplink)", green, yellow);
            previous_green = green; previous_yellow = yellow;
        }
        unsigned reference = atomic_load(&trimmer_reference);
        if (brightness_changed || reference != saved_reference) brightness_dirty = true;
        if (brightness_dirty && now >= next_brightness_write) {
            esp_err_t err = panel_brightness_save(applied_brightness, reference);
            if (err == ESP_OK) {
                brightness_dirty = false;
                saved_reference = reference;
                ESP_LOGI(TAG, "panel brightness saved=%u%%", applied_brightness);
            } else {
                ESP_LOGW(TAG, "could not save panel brightness: %s; retrying in 60 seconds",
                         esp_err_to_name(err));
            }
            next_brightness_write = err == ESP_OK ? 0 : now + 60000;
        }
        observer_rtc_poll(hardware_manifest_i2c_bus(), &status, now);
        static uint32_t serviced_sequence;
        static int64_t serviced_started=-1;
        rtc_service_record_t service_result;
        if(observer_rtc_service_result(&service_result) && (service_result.sequence!=serviced_sequence || service_result.started_ms!=serviced_started)) {
            serviced_sequence=service_result.sequence;serviced_started=service_result.started_ms;
            journal_event(JOURNAL_RTC_SERVICE,(int32_t)service_result.result);
            observer_time_service_applied(&service_result);
        }
        report_rtc_t rtc = observer_rtc_status();
        now=esp_timer_get_time()/1000; // verified RTC writes can cross a second boundary
        observer_time_poll(&status,rtc,now);
        int64_t utc;
        bool utc_valid = rtc_trusted_utc(&utc_candidate, &status, rtc.flags, (int64_t)rtc.epoch,
                                         (int64_t)rtc.sampled_ms, now, &utc) != RTC_UTC_UNKNOWN;
        // The updater prefers this GNSS/RTC time over SNTP for metadata expiry decisions.
        if (utc_valid) nvf_update_time_reference((uint64_t)utc, now);
        report_poll(&status, now, gnss_status_expected(&status, now, learned), utc_valid, utc);
        // Every pass: while the humidity heater is on it converts at its own step interval.
        environment_poll(esp_timer_get_time() / 1000);
        regulator_poll(esp_timer_get_time() / 1000);
        timing_poll(&status);
        view_publish(alarm);
        journal_report=report;
        journal_report.rtc=observer_rtc_status();
        journal_poll(&status,&journal_report,esp_timer_get_time()/1000);
        // Stack evidence: after the first pass, after the first report (sensors, encoder and
        // journal have all run by then), and hourly so a forecast and power assessment that
        // arrive later are covered too.
        if (now >= next_stack_report) {
            board_stack_report(next_stack_report ? "(hourly)" : "after the first pass");
            next_stack_report = now + BOARD_STACK_REPORT_MS;
        } else if (!report_stack_logged && reports_queued) {
            board_stack_report("after the first report");
        }
        report_stack_logged |= reports_queued != 0;
        if (expander_listed && now >= next_expander_report) {
            io_expander_log_status("(hourly)");
            next_expander_report = now + BOARD_STACK_REPORT_MS;
        }
        // A falling PWR_ALERT_N ends the wait early.
        (void)ulTaskNotifyTake(pdTRUE, pdMS_TO_TICKS(BOARD_PASS_MS));
    }
}
#if PANEL_INPUTS
#define PANEL_INPUT_POLL_MS 20u
#define PANEL_TRIMMER_SAMPLE_MS 200u
static adc_oneshot_unit_handle_t trimmer_unit;
static adc_cali_handle_t trimmer_cali;
static adc_channel_t trimmer_channel;
static bool trimmer_init(void)
{
    adc_unit_t unit;
    if (board->bright_adc < 0 ||
        adc_oneshot_io_to_channel(board->bright_adc, &unit, &trimmer_channel) != ESP_OK) return false;
    adc_oneshot_unit_init_cfg_t unit_config = {.unit_id = unit};
    adc_oneshot_chan_cfg_t channel = {.atten = ADC_ATTEN_DB_12, .bitwidth = ADC_BITWIDTH_DEFAULT};
    adc_cali_curve_fitting_config_t cali = {.unit_id = unit, .chan = trimmer_channel,
        .atten = ADC_ATTEN_DB_12, .bitwidth = ADC_BITWIDTH_DEFAULT};
    if (adc_oneshot_new_unit(&unit_config, &trimmer_unit) != ESP_OK) return false;
    if (adc_oneshot_config_channel(trimmer_unit, trimmer_channel, &channel) != ESP_OK ||
        adc_cali_create_scheme_curve_fitting(&cali, &trimmer_cali) != ESP_OK) {
        adc_oneshot_del_unit(trimmer_unit); trimmer_unit = NULL; return false;
    }
    return true;
}
// The average of eight calibrated conversions as a brightness percent; 0 when the wiper
// is open or a conversion fails.
static unsigned trimmer_read(void)
{
    if (!trimmer_unit) return 0;
    int sum = 0;
    for (unsigned i = 0; i < 8; i++) {
        int mv;
        if (adc_oneshot_get_calibrated_result(trimmer_unit, trimmer_cali, trimmer_channel, &mv) != ESP_OK) return 0;
        sum += mv;
    }
    return panel_trimmer_percent(sum / 8, CONFIG_NVF_PANEL_TRIMMER_OPEN_MV);
}
// Owns the brightness choice on boards with preset buttons and a trimmer: the control
// that changed last wins (panel_brightness_t), and the board task applies and saves it.
static void panel_input_task(void *arg)
{
    (void)arg;
    const int pin = board->bright_button;
    const gpio_config_t button = {.pin_bit_mask = NVF_PIN(pin), .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_DISABLE, .pull_down_en = GPIO_PULLDOWN_DISABLE}; // R47 pulls up
    if (gpio_config(&button) != ESP_OK) { ESP_LOGE(TAG, "brightness button GPIO%d unavailable", pin); vTaskDelete(NULL); }
    bool trimmer = trimmer_init();
    if (!trimmer) ESP_LOGW(TAG, "brightness trimmer unavailable; presets only");
    panel_brightness_t lamp = {.percent = atomic_load(&brightness), .reference = atomic_load(&trimmer_reference)};
    panel_button_t press = {0};
    bool settled = false;
    unsigned position = 0, elapsed = 0;
    for (;;) {
        vTaskDelay(pdMS_TO_TICKS(PANEL_INPUT_POLL_MS));
        elapsed += PANEL_INPUT_POLL_MS;
        bool sampled = trimmer && elapsed % PANEL_TRIMMER_SAMPLE_MS == 0;
        if (sampled) position = trimmer_read();
        bool changed = false;
        if (!settled) {
            // Ignore both controls until the wiper filter settles.
            if (elapsed < PANEL_TRIMMER_SETTLE_MS) continue;
            settled = true;
            unsigned saved = lamp.percent;
            if (trimmer) position = trimmer_read();
            panel_brightness_boot(&lamp, lamp.percent, lamp.reference, position);
            if (lamp.percent != saved) ESP_LOGI(TAG, "brightness trimmer moved while off: %u%%", lamp.percent);
            changed = true;
        } else if (sampled) {
            changed = panel_brightness_trimmer(&lamp, position);
        }
        if (panel_button_short_press(&press, gpio_get_level(pin) == 0, PANEL_INPUT_POLL_MS)) {
            panel_brightness_preset(&lamp, position);
            changed = true;
        }
        if (changed) {
            atomic_store(&trimmer_reference, lamp.reference);
            observer_board_set_brightness(lamp.percent);
        }
    }
}
#endif
// The board's read-only pins, so none is ever left floating or driven: the console port's
// VBUS sense (a pull-down reads low on a board that leaves the pin unwired), the expander's
// interrupt (R94 pulls it up), the INA3221's own alert line (the P3's R107 pulls it up to
// 3V3_SENS) and the receiver's RTK_STAT (pulled up so the lamp stays off while the receiver is
// in reset or backup; a board that switches 3V3_GNSS off must release this pull first, as the
// hardware contract requires of every receiver PIO).
static esp_err_t board_inputs(void)
{
    if (!board) return ESP_OK;
    const struct { int pin; gpio_pull_mode_t pull; } inputs[] = {
        {board->console_vbus, GPIO_PULLDOWN_ONLY}, {board->exp_int_n, GPIO_FLOATING}, {board->pwr_alert_n, GPIO_FLOATING},
        {board->rtk_stat, GPIO_PULLUP_ONLY},
    };
    for (size_t i = 0; i < sizeof inputs / sizeof inputs[0]; i++) {
        if (inputs[i].pin < 0) continue;
        gpio_config_t config = {.pin_bit_mask = NVF_PIN(inputs[i].pin), .mode = GPIO_MODE_INPUT,
            .pull_up_en = inputs[i].pull == GPIO_PULLUP_ONLY, .pull_down_en = inputs[i].pull == GPIO_PULLDOWN_ONLY};
        esp_err_t err = gpio_config(&config);
        if (err != ESP_OK) return err;
    }
    return ESP_OK;
}
// Counts the boot and starts the boot sequence of a board that drives a panel: the lamp chase
// at every boot, then the identity sweep where the identity was read. The count is for whoever
// reads the log: a board that keeps restarting shows it as a number that keeps climbing.
static void panel_boot_start(void)
{
    uint32_t boot = 0;
    esp_err_t err = panel_boot_count(&boot);
    if (err != ESP_OK) ESP_LOGW(TAG, "could not count panel boots: %s", esp_err_to_name(err));
    boot_number = boot;
    boot_sequence.chase = true;
    boot_sequence.status_byte = board->panel_status_byte;
    char count[12] = "unknown", sweep[48] = "no identity sweep (board identity not read)";
    if (boot) snprintf(count, sizeof count, "%lu", (unsigned long)boot);
    if (boot_sequence.identity_valid)
        snprintf(sweep, sizeof sweep, "identity sweep of serial ...%08lx", (unsigned long)boot_sequence.identity);
    ESP_LOGI(TAG, "panel boot %s: lamp chase, %s; %lu ms", count, sweep, (unsigned long)panel_boot_ms(&boot_sequence));
}
esp_err_t observer_board_start(void)
{
    // Restore before PWM starts, including in provisioning mode.
    esp_err_t load_err = panel_brightness_load(&applied_brightness, &saved_reference);
    if (load_err != ESP_OK)
        ESP_LOGW(TAG, "could not load panel brightness: %s; using %u%%",
                 esp_err_to_name(load_err), applied_brightness);
    atomic_store(&brightness, applied_brightness);
    atomic_store(&trimmer_reference, saved_reference);
    view.brightness = applied_brightness; // before the board task's first pass publishes the rest
    if (!crypto_lock && !(crypto_lock = xSemaphoreCreateMutex())) return ESP_ERR_NO_MEM;
    uint64_t outputs = (1ULL << LED_CLOCK) | (1ULL << LED_LATCH) | (1ULL << LED_GREEN_OE) | (1ULL << LED_YELLOW_OE);
    if (board && board->led_sdi >= 0) outputs |= NVF_PIN(board->led_sdi);
    if (board && board->led_panel_sdi >= 0) outputs |= NVF_PIN(board->led_panel_sdi);
    gpio_set_level(LED_GREEN_OE, 1); gpio_set_level(LED_YELLOW_OE, 1);
    gpio_config_t config = {.pin_bit_mask = outputs, .mode = GPIO_MODE_OUTPUT};
    esp_err_t err = gpio_config(&config);
    if (err != ESP_OK) return err;
    if ((err = board_inputs()) != ESP_OK) return err;
    // On revision B, put U41's shared INT output in open-drain mode before U39 can
    // enable any source. U41 otherwise remains at its safe reset state: every pin an
    // input and every interrupt disabled until the receiver-service driver owns it.
    if (expander_listed && receiver_expander_listed &&
        (err = io_expander_prepare_shared_peer(hardware_manifest_i2c_bus(),
                                                NVF_I2C_RECEIVER_EXPANDER)) != ESP_OK) {
        ESP_LOGE(TAG, "receiver-service MCP23008 safe-state unavailable: %s; the shared interrupt is not used",
                 esp_err_to_name(err));
        expander_listed = false;
    }
    // U39's interrupt handler goes on GPIO3 once its register programme reads back.
    if (expander_listed && (err = io_expander_start(hardware_manifest_i2c_bus(), board->exp_int_n)) != ESP_OK) {
        ESP_LOGE(TAG, "MCP23008 I/O expander service unavailable: %s; its lines and the panel readback are not used",
                 esp_err_to_name(err));
        expander_listed = false;
    }
    gpio_set_level(LED_LATCH, 0);
    // Explicit normal-mode sequence, including after an MCU-only reset.
    const int oe[] = {1, 0, 1, 1, 1};
    for (size_t i = 0; i < sizeof oe / sizeof oe[0]; i++) {
        gpio_set_level(LED_GREEN_OE, oe[i]); gpio_set_level(LED_YELLOW_OE, oe[i]); clock_bit(0);
    }
    panel_write(0, 0, 0xbf, applied_brightness, false); // six constellations and a disconnected uplink until the receiver reports
    ledc_timer_config_t timer = {.speed_mode=LEDC_LOW_SPEED_MODE, .duty_resolution=LEDC_TIMER_10_BIT,
        .timer_num=LEDC_TIMER_0, .freq_hz=4000, .clk_cfg=LEDC_AUTO_CLK};
    err = ledc_timer_config(&timer);
    if (err != ESP_OK) return err;
    const int pins[] = {LED_GREEN_OE, LED_YELLOW_OE};
    for (unsigned c=0; c<2; c++) {
        ledc_channel_config_t channel = {.gpio_num=pins[c], .speed_mode=LEDC_LOW_SPEED_MODE,
            .channel=c, .timer_sel=LEDC_TIMER_0, .duty=panel_pwm_off_ticks(applied_brightness)};
        err = ledc_channel_config(&channel);
        if (err != ESP_OK) return err;
    }
    pwm_ready = true;
    atomic_store(&panel_frame,(applied_brightness<<24)|0xbf00u);
    // Without a board there are no panel pins to show it on.
    if (board) panel_boot_start(); else boot_sequence = (panel_boot_t){0};
    // 3 KiB: the chain readback adds the I2C driver's frames to the 2 KiB the writes needed;
    // board_stack_report logs its minimum free stack where the readback runs.
    if(xTaskCreate(panel_refresh_task,"panel_refresh",3072,NULL,4,&panel_task)!=pdPASS)return ESP_ERR_NO_MEM;
    ESP_LOGI(TAG, "panel brightness=%u%% (4 kHz PWM)", applied_brightness);
#if PANEL_INPUTS
    // The preset button (and the trimmer beside it) only where the manifest lists it.
    if (board && board->bright_button >= 0 && observer_board_lists(CAT_BUTTON, BUTTON_USER_2) &&
        xTaskCreate(panel_input_task, "panel_input", 3072, NULL, 4, NULL) != pdPASS) return ESP_ERR_NO_MEM;
#endif
    if (xTaskCreate(board_task, "board", BOARD_TASK_STACK, NULL, 3, &board_task_handle) != pdPASS) return ESP_ERR_NO_MEM;
    rail_alert_start();
    return ESP_OK;
}
#else
void observer_board_set_brightness(unsigned percent) { (void)percent; }
void observer_board_cycle_brightness(void) {}
void observer_board_manifest(const hardware_manifest_result_t *manifest, uint64_t (*now_ns)(void))
{ (void)manifest; (void)now_ns; }
const observer_board_t *observer_board_current(void) { return NULL; }
bool observer_board_lists(uint8_t category, uint8_t id) { (void)category; (void)id; return false; }
bool observer_board_lists_at(uint8_t category, uint8_t id, uint8_t address)
{ (void)category; (void)id; (void)address; return false; }
bool observer_board_wired_uplink(void) { return false; }
bool observer_board_sensor_settings(void) { return false; }
esp_err_t observer_board_start(void) { return ESP_OK; }
void observer_board_identity(observer_board_identity_t *out) { *out = (observer_board_identity_t){0}; }
void observer_board_view(observer_board_view_t *out) { *out = (observer_board_view_t){0}; }
bool observer_board_serial(uint32_t *last) { *last = 0; return false; }
#endif
