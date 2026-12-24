idf_component_register(
    SRCS "src/sbf.c" "src/sbf_status.c" "src/sbf_control.c" "src/sbf_upgrade.c"
    INCLUDE_DIRS "include"
    REQUIRES ubx
)
