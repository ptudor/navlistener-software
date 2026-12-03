#pragma once
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"

#define ESP_ERR_TIMEOUT 4
typedef void *spi_device_handle_t;
typedef struct {
    uint8_t command_bits, address_bits;
} spi_device_interface_config_t;
typedef struct {
    uint16_t cmd;
    uint64_t addr;
    size_t length;
    const void *tx_buffer;
    void *rx_buffer;
} spi_transaction_t;
typedef struct {
    void *config;
    void *(*init)(const void *);
    esp_err_t (*deinit)(void *);
    esp_err_t (*read)(void *, uint32_t, uint32_t, void *, uint32_t);
    esp_err_t (*write)(void *, uint32_t, uint32_t, const void *, uint32_t);
} eth_spi_custom_driver_config_t;
typedef struct {
    int spi_host_id;
    spi_device_interface_config_t *spi_devcfg;
    eth_spi_custom_driver_config_t custom_spi_driver;
} eth_w5500_config_t;

esp_err_t spi_bus_add_device(int host, const spi_device_interface_config_t *config, spi_device_handle_t *handle);
esp_err_t spi_bus_remove_device(spi_device_handle_t handle);
esp_err_t spi_device_polling_transmit(spi_device_handle_t handle, spi_transaction_t *transaction);
