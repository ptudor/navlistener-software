#pragma once
// The SBF task is the only UART writer. The update worker owns the flash
// mapping and the update lock until this task acknowledges completion.
enum mosaic_request { MOS_IDLE, MOS_PROBE, MOS_INSTALL, MOS_BUSY, MOS_OK, MOS_FAILED };
static atomic_int mosaic_request;
static const uint8_t *mosaic_image;
static size_t mosaic_size;
static int64_t verify_until_ms;
static sbf_setup_t before_upgrade;

bool receiver_mosaic_upgrade(const uint8_t *image, size_t length)
{
    if (!sbf_mode || !sbf_reader || ((image == NULL) != (length == 0)) ||
        atomic_load(&mosaic_request) != MOS_IDLE) return false;
    mosaic_image = image;
    mosaic_size = length;
    const int request = image ? MOS_INSTALL : MOS_PROBE;
    const int64_t deadline = esp_timer_get_time() + 5000000;
    atomic_store(&mosaic_request, request);
    for (;;) {
        vTaskDelay(pdMS_TO_TICKS(100));
        int state = atomic_load(&mosaic_request);
        if (state == MOS_FAILED || state == MOS_OK) {
            atomic_store(&mosaic_request, MOS_IDLE);
            return state == MOS_OK;
        }
        if (state == request && esp_timer_get_time() >= deadline &&
            atomic_compare_exchange_strong(&mosaic_request, &state, MOS_IDLE)) return false;
    }
}

static int64_t mosaic_ms(void) { return esp_timer_get_time() / 1000; }

static void service_tick(void)
{
    esp_task_wdt_reset();
    atomic_fetch_add_explicit(&s_ticks, 1, memory_order_relaxed);
}

static int service_read(uint8_t *dst, size_t size)
{
    service_tick();
    return uart_read_bytes(RX_UART, dst, size, pdMS_TO_TICKS(20));
}

static bool service_write(const uint8_t *src, size_t size)
{
    service_tick();
    // At most 512 bytes into an empty 1024-byte ring. A stuck CTS can
    // time out the drain, never block the next enqueue indefinitely.
    return uart_write_bytes(RX_UART, src, size) == (int)size &&
           uart_wait_tx_done(RX_UART, pdMS_TO_TICKS(1500)) == ESP_OK;
}

static bool service_binary(void)
{
    // After a receiver reset only the default COM settings are guaranteed.
    // Retain automatic RTS for the progress messages and pace each write.
    return uart_set_hw_flow_ctrl(RX_UART, UART_HW_FLOWCTRL_RTS, sbf_rts_threshold()) == ESP_OK;
}

static void service_quiet(int64_t duration)
{
    uint8_t discard[128];
    const int64_t until = mosaic_ms() + duration;
    while (mosaic_ms() < until) {
        service_tick();
        uart_read_bytes(RX_UART, discard, sizeof discard, pdMS_TO_TICKS(100));
    }
}

static bool service_mosaic(int64_t now)
{
    if (verify_until_ms) {
        bool fresh = sbf_setup_ms && now - sbf_setup_ms < 150000 &&
                     sbf_status_known && now - sbf_status_ms < 5000 &&
                     sbf_ctl.state == SBF_CONTROL_RUNNING;
        if (!fresh && now < verify_until_ms) return false;
        bool ok = fresh && sbf_upgrade_verified(&before_upgrade, &sbf_identity);
        ESP_LOGI(TAG, "P3 upgrade %s -> %s, verified=%d", before_upgrade.version,
                 fresh ? sbf_identity.version : "no fresh ReceiverSetup", ok);
        verify_until_ms = 0;
        // No forced reset while the receiver could still be writing flash.
        if (fresh) sbf_ctl.reset_available = sbf_pins.reset >= 0;
        atomic_store(&mosaic_request, ok ? MOS_OK : MOS_FAILED);
        return false;
    }
    int req = atomic_load(&mosaic_request);
    if ((req != MOS_PROBE && req != MOS_INSTALL) ||
        !atomic_compare_exchange_strong(&mosaic_request, &req, MOS_BUSY)) return false;
    bool ready = sbf_ctl.state == SBF_CONTROL_RUNNING && sbf_ctl.cts &&
                 sbf_status_known && now - sbf_status_ms < 5000 &&
                 !(sbf_last_status.rx_error & SBF_RXERROR_CONGESTION) &&
                 sbf_setup_ms && now - sbf_setup_ms < 150000 &&
                 sbf_upgrade_source(&sbf_identity);
    if (req == MOS_PROBE || !ready) {
        atomic_store(&mosaic_request, ready ? MOS_OK : MOS_FAILED);
        return false;
    }
    before_upgrade = sbf_identity;
    ESP_LOGI(TAG, "P3 upgrade from %s, %u bytes", before_upgrade.version, (unsigned)mosaic_size);
    static const sbf_upgrade_io_t io = {mosaic_ms, service_read, service_write, service_binary};
    bool sent = uart_wait_tx_done(RX_UART, pdMS_TO_TICKS(1000)) == ESP_OK &&
                uart_flush_input(RX_UART) == ESP_OK &&
                sbf_upgrade_transfer(&io, mosaic_image, mosaic_size);
    // The receiver applies a valid image and restarts automatically. An
    // interrupted transfer returns to normal mode after a 200-second timeout.
    // Withhold all ordinary COM2 commands and all hardware resets meanwhile.
    ESP_LOGI(TAG, "P3 transfer %s, waiting for autonomous restart", sent ? "sent" : "interrupted");
    service_quiet(sent ? 90000 : 215000);
    (void)service_binary();
    sbf_reader_init(sbf_reader, sbf_on_block, sbf_on_line, sbf_on_prompt, NULL);
    sbf_status_init(&sbf_adapter);
    sbf_status_known = false;
    sbf_identity = (sbf_setup_t){0};
    sbf_setup_ms = 0;
    sbf_control_init(&sbf_ctl, false, mosaic_ms());
    verify_until_ms = mosaic_ms() + 180000;
    return true;
}
