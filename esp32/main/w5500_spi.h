#pragma once

#include "esp_eth_mac_w5500.h"

// Configure the W5500 to transfer through the SPI FIFO on a bus opened with SPI_DMA_DISABLED.
void w5500_use_spi_fifo(eth_w5500_config_t *config);
