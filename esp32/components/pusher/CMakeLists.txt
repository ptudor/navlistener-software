idf_component_register(
    SRCS "src/pusher.c" "src/ack_progress.c"
    INCLUDE_DIRS "include"
    REQUIRES gnf1 spool network_health esp-tls
    PRIV_REQUIRES mbedtls esp_timer freertos lwip ota
)
