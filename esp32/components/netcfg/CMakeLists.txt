set(netcfg_sources
    "src/netcfg.c"
    "src/netcfg_storage.c"
    "src/netcfg_serial.c"
    "src/netcfg_setup.c"
    "src/netcfg_check.c"
    "src/netcfg_form.c"
    "src/netcfg_portal.c"
    "src/netcfg_page.c"
    "src/netcfg_tunnel.c"
)
set(netcfg_private_requires
    nvs_flash esp_wifi esp_event esp_http_server
    bootloader_support esp_hw_support ota espressif__network_provisioning protocomm sensor_settings
)

if(CONFIG_NVF_BOARD_GNSS_COLOR)
    list(APPEND netcfg_sources "src/netcfg_prov.c" "src/netcfg_prov_payload.c")
endif()

idf_component_register(
    SRCS ${netcfg_sources}
    INCLUDE_DIRS "include"
    EMBED_TXTFILES "portal.html" "setup.css" "setup.js"
    REQUIRES esp_netif
    PRIV_REQUIRES ${netcfg_private_requires}
)
