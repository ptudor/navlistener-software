idf_component_register(
    SRCS "src/display_st7789.c"
    INCLUDE_DIRS "include"
    PRIV_REQUIRES esp_driver_spi esp_driver_ledc esp_lcd esp_app_format
)
