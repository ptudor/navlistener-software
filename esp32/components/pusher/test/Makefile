CC ?= cc
CFLAGS ?= -O1 -g -Wall -Wextra -std=c11
BUILD := build
COMMON := ../../spool/src/upload_filter.c ../../sbf/src/sbf.c ../src/ack_progress.c ../../spool/src/spool.c ../../spool/src/spool_ring.c ../../gnf1/src/gnf1.c ../../ota/src/update_json.c ../../network_health/src/network_health.c
INCLUDES := -I../../sbf/include -Istubs -I../include -I../../spool/include -I../../gnf1/include -I../../ota/include -I../../network_health/include
TESTS := ack_stall_test tls_want_yield_test endpoint_fallback_test tunnel_path_test evidence_handshake_test sbf_session_test credential_failover_test
.PHONY: all clean
all: $(addprefix $(BUILD)/,$(TESTS))
	@set -e; for t in $(addprefix $(BUILD)/,$(TESTS)); do ./$$t; done
	./$(BUILD)/sbf_session_test no-psram
	./$(BUILD)/sbf_session_test constrained
$(BUILD)/ack_stall_test: ../../ota/src/update_drain.c
$(BUILD)/ack_stall_test: LDLIBS += ../../ota/src/update_drain.c
$(BUILD)/sbf_session_test: CPPFLAGS += -DCONFIG_NVF_SPOOL_PSRAM=1 -DCONFIG_NVF_SPOOL_PSRAM_FRAMES=1024 -DCONFIG_NVF_SPOOL_PSRAM_BYTES=6291456
$(BUILD)/%: %.c $(COMMON) ../src/pusher.c ../include/ack_progress.h ../../../../common/endpoint_fallback.h $(wildcard stubs/*.h stubs/freertos/*.h stubs/mbedtls/*.h)
	@mkdir -p $(BUILD)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(INCLUDES) -o $@ $< $(COMMON) $(LDLIBS)
clean:
	rm -rf $(BUILD)
