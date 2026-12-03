#include "w5500_spi.h"

#include <stdlib.h>
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "soc/soc_caps.h"

typedef struct {
    spi_device_handle_t device;
    SemaphoreHandle_t lock;
} w5500_spi_t;

static void *open_spi(const void *arg)
{
    const eth_w5500_config_t *config = arg;
    w5500_spi_t *spi = calloc(1, sizeof(*spi));
    if (!spi) return NULL;

    spi->lock = xSemaphoreCreateMutex();
    if (!spi->lock) {
        free(spi);
        return NULL;
    }
    spi_device_interface_config_t device = *config->spi_devcfg;
    device.command_bits = 16; // W5500 address
    device.address_bits = 8;  // W5500 block, direction and access mode
    if (spi_bus_add_device(config->spi_host_id, &device, &spi->device) != ESP_OK) {
        vSemaphoreDelete(spi->lock);
        free(spi);
        return NULL;
    }
    return spi;
}

static esp_err_t close_spi(void *context)
{
    w5500_spi_t *spi = context;
    esp_err_t result = spi_bus_remove_device(spi->device);
    vSemaphoreDelete(spi->lock);
    free(spi);
    return result;
}

// The MAC uses variable-length mode. Each FIFO transfer starts at the next
// 16-bit address in the same W5500 block. Hold the lock across the whole request.
static esp_err_t transfer(w5500_spi_t *spi, uint32_t address, uint32_t control,
                          const uint8_t *tx, uint8_t *rx, uint32_t length)
{
    if (xSemaphoreTake(spi->lock, pdMS_TO_TICKS(50)) != pdTRUE) return ESP_ERR_TIMEOUT;
    esp_err_t result = ESP_OK;
    for (uint32_t pos = 0; pos < length;) {
        uint32_t count = length - pos;
        if (count > SOC_SPI_MAXIMUM_BUFFER_SIZE) count = SOC_SPI_MAXIMUM_BUFFER_SIZE;
        spi_transaction_t transaction = {
            .cmd = (uint16_t)(address + pos),
            .addr = control,
            .length = count * 8,
            .tx_buffer = tx ? tx + pos : NULL,
            .rx_buffer = rx ? rx + pos : NULL,
        };
        result = spi_device_polling_transmit(spi->device, &transaction);
        if (result != ESP_OK) break;
        pos += count;
    }
    xSemaphoreGive(spi->lock);
    return result;
}

static esp_err_t read_spi(void *context, uint32_t address, uint32_t control, void *data, uint32_t length)
{
    return transfer(context, address, control, NULL, data, length);
}

static esp_err_t write_spi(void *context, uint32_t address, uint32_t control, const void *data, uint32_t length)
{
    return transfer(context, address, control, data, NULL, length);
}

void w5500_use_spi_fifo(eth_w5500_config_t *config)
{
    config->custom_spi_driver = (eth_spi_custom_driver_config_t){
        .config = config,
        .init = open_spi,
        .deinit = close_spi,
        .read = read_spi,
        .write = write_spi,
    };
}
