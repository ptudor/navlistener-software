idf_component_register(
    SRCS "src/ota.c" "src/ota_https.c" "src/ota_download.c" "src/ota_policy.c" "src/ota_image.c" "src/nvf_board.c"
         "src/update_json.c" "src/update_tuf.c" "src/update_state.c" "src/update_api.c" "src/update_drain.c" "src/update_runtime.c"
    INCLUDE_DIRS "include"
    REQUIRES esp_http_server esp_http_client
    PRIV_REQUIRES app_update mbedtls nvs_flash esp_wifi
                  esp_timer esp_netif lwip esp_app_format bootloader_support json spool journal mcu_identity
)
set(NVF_TUF_ROOT_FILE "" CACHE FILEPATH "External public TUF trust root")
set(root_source "${CMAKE_CURRENT_BINARY_DIR}/update_root.c")
if(CONFIG_NVF_UPDATE_PROFILE_COMMON)
    if(NVF_TUF_ROOT_FILE)
        message(FATAL_ERROR "Common applications require both profile-specific roots")
    endif()
    foreach(profile IN ITEMS open trusted)
        string(TOUPPER "${profile}" upper)
        set(var "NVF_TUF_${upper}_ROOT_FILE")
        set(${var} "" CACHE FILEPATH "Public ${profile} bootstrap root")
        set(output "${CMAKE_CURRENT_BINARY_DIR}/update_root_${profile}.c")
        execute_process(COMMAND "${PYTHON}" "${CMAKE_CURRENT_SOURCE_DIR}/../../tools/embed_update_root.py"
            "${${var}}" "${output}" --profile "${profile}" --named COMMAND_ERROR_IS_FATAL ANY)
        set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${${var}}")
        target_sources(${COMPONENT_LIB} PRIVATE "${output}")
    endforeach()
elseif(NVF_TUF_ROOT_FILE)
    if(CONFIG_NVF_UPDATE_TEST_KEYS)
        set(root_profile test)
    elseif(CONFIG_NVF_UPDATE_PROFILE_OPEN)
        set(root_profile open)
    else()
        set(root_profile trusted)
    endif()
    execute_process(COMMAND "${PYTHON}" "${CMAKE_CURRENT_SOURCE_DIR}/../../tools/embed_update_root.py"
        "${NVF_TUF_ROOT_FILE}" "${root_source}" --profile "${root_profile}" COMMAND_ERROR_IS_FATAL ANY)
    set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${NVF_TUF_ROOT_FILE}")
else()
    file(WRITE "${root_source}" "#include <stddef.h>\nconst char nvf_update_root[] = \"\";\nconst size_t nvf_update_root_length = 0;\n")
endif()
if(NOT CONFIG_NVF_UPDATE_PROFILE_COMMON)
    target_sources(${COMPONENT_LIB} PRIVATE "${root_source}")
endif()
file(STRINGS "${CMAKE_CURRENT_SOURCE_DIR}/../../../BUILD_NUMBER" update_build LIMIT_COUNT 1)
target_compile_definitions(${COMPONENT_LIB} PRIVATE "NVF_BUILD_NUMBER=${update_build}ULL")
target_link_libraries(${COMPONENT_LIB} INTERFACE "-u nvf_ota_metadata")
