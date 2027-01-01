idf_component_register(
    SRCS "src/spool.c" "src/spool_ring.c" "src/upload_filter.c"
    INCLUDE_DIRS "include"
    PRIV_REQUIRES esp_timer freertos heap esp_psram gnf1 sbf
)
