#include <assert.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include "w5500_spi.h"
#include "freertos/semphr.h"
#include "soc/soc_caps.h"

static uint8_t memory[65536];
static bool locked, allow_lock = true;
static unsigned calls, fail_at;
static unsigned expected_control;
static uint16_t expected_address;
static int device_id, mutex_id;

SemaphoreHandle_t xSemaphoreCreateMutex(void) { return &mutex_id; }
BaseType_t xSemaphoreTake(SemaphoreHandle_t handle, TickType_t wait)
{
    assert(handle == &mutex_id && wait > 0 && !locked);
    locked = allow_lock;
    return locked;
}
BaseType_t xSemaphoreGive(SemaphoreHandle_t handle)
{
    assert(handle == &mutex_id && locked);
    locked = false;
    return pdTRUE;
}
void vSemaphoreDelete(SemaphoreHandle_t handle) { assert(handle == &mutex_id && !locked); }
esp_err_t spi_bus_add_device(int host, const spi_device_interface_config_t *shape, spi_device_handle_t *out)
{
    assert(host == 2 && shape->command_bits == 16 && shape->address_bits == 8);
    *out = &device_id;
    return ESP_OK;
}
esp_err_t spi_bus_remove_device(spi_device_handle_t device)
{
    assert(device == &device_id && !locked);
    return ESP_OK;
}
esp_err_t spi_device_polling_transmit(spi_device_handle_t device, spi_transaction_t *t)
{
    assert(device == &device_id && locked && t->addr == expected_control && t->cmd == expected_address);
    assert(t->length > 0 && t->length <= SOC_SPI_MAXIMUM_BUFFER_SIZE * 8 && t->length % 8 == 0);
    assert((t->tx_buffer == NULL) != (t->rx_buffer == NULL));
    if (++calls == fail_at) return ESP_FAIL;
    const uint8_t *tx = t->tx_buffer;
    uint8_t *rx = t->rx_buffer;
    for (size_t i = 0; i < t->length / 8; ++i, ++expected_address) {
        if (tx) memory[expected_address] = tx[i];
        else rx[i] = memory[expected_address];
    }
    return ESP_OK;
}

int main(void)
{
    spi_device_interface_config_t device = {0};
    eth_w5500_config_t config = {.spi_host_id = 2, .spi_devcfg = &device};
    w5500_use_spi_fifo(&config);
    eth_spi_custom_driver_config_t *spi = &config.custom_spi_driver;
    void *context = spi->init(spi->config);
    assert(context);
    uint8_t packet[1518], received[sizeof(packet) + 2];
    for (size_t i = 0; i < sizeof(packet); i++) packet[i] = (uint8_t)(i * 23);
    const size_t sizes[] = {1, 4, 63, 64, 65, sizeof(packet)};
    for (size_t i = 0; i < sizeof(sizes) / sizeof(sizes[0]); i++) {
        size_t len = sizes[i];
        expected_address = 65503;
        expected_control = 0x14;
        assert(spi->write(context, expected_address, expected_control, packet, len) == ESP_OK && !locked);
        expected_address = 65503;
        expected_control = 0x18;
        memset(received, 0x91, sizeof(received));
        assert(spi->read(context, expected_address, expected_control, received + 1, len) == ESP_OK && !locked);
        assert(!memcmp(received + 1, packet, len) && received[0] == 0x91 && received[len + 1] == 0x91);
    }
    expected_address = 88;
    fail_at = calls + 2;
    assert(spi->read(context, expected_address, expected_control, received, sizeof(packet)) == ESP_FAIL);
    assert(calls == fail_at && !locked);
    allow_lock = false;
    assert(spi->read(context, expected_address, expected_control, received, 1) == ESP_ERR_TIMEOUT);
    assert(calls == fail_at && !locked && spi->deinit(context) == ESP_OK);
    puts("W5500 FIFO reads, writes, address wrap and transaction failures passed");
    return 0;
}
