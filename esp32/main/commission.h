#ifndef NVF_COMMISSION_H
#define NVF_COMMISSION_H
// Bench commissioning commands on the USB Serial/JTAG console; see commission.c and
// esp32/docs/COMMISSIONING.md. A no-op without CONFIG_NVF_COMMISSION_CONSOLE. Call after
// nvf_mcu_identity_start() and observer_board_start().
typedef enum { LABEL_DISABLED, LABEL_INITIAL, LABEL_REPLACE } commission_label_mode_t;
// boot_id is the immutable GNF1 session, valid for the life of the task.
void commission_console_start(commission_label_mode_t mode, const char *boot_id);
#endif
