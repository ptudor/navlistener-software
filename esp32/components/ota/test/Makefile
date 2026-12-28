CC ?= cc
CFLAGS ?= -O1 -g -Wall -Wextra -Werror -std=c11
.PHONY: all clean tuf-client
all: build/mosaic_test build/update_jobs_test build/policy_test build/download_test build/update_state_test build/update_drain_test build/factory_storage_test build/field_storage_test
	./build/factory_storage_test
	./build/field_storage_test
	./build/mosaic_test
	./build/update_jobs_test
	./build/policy_test
	./build/download_test
	./build/update_state_test
	./build/update_drain_test
	python3 ../../../tools/test_ota.py
	python3 ../../../tools/test_usb_update.py
	python3 ../../../tools/test_production_profile.py
build/factory_storage_test: storage_test.c ../src/update_storage.h
	@mkdir -p build
	$(CC) $(CFLAGS) -DCONFIG_NVS_ENCRYPTION=1 -DCONFIG_SECURE_BOOT=1 -DCONFIG_NVF_UPDATE_PROFILE_TRUSTED=1 $< -o $@
build/field_storage_test: storage_test.c ../src/update_storage.h
	@mkdir -p build
	$(CC) $(CFLAGS) $< -o $@
build/mosaic_test: mosaic_test.c ../src/update_mosaic.h $(wildcard ../include/*.h)
	@mkdir -p build
	$(CC) $(CFLAGS) -Istubs -I../include mosaic_test.c -o $@
build/policy_test: policy_test.c ../src/ota_policy.c ../include/ota_policy.h ../include/nvf_board.h
	@mkdir -p build
	$(CC) $(CFLAGS) -I../include policy_test.c ../src/ota_policy.c -o $@
build/download_test: download_test.c ../src/ota_https.c ../src/ota_download.c ../src/ota_policy.c ../src/nvf_board.c ../include/nvf_board.h ../include/ota_https.h ../../../../common/endpoint_fallback.h $(wildcard stubs/*.h stubs/*/*.h)
	@mkdir -p build
	$(CC) $(CFLAGS) -Istubs -I../include download_test.c ../src/ota_https.c ../src/ota_download.c ../src/ota_policy.c ../src/nvf_board.c -o $@
tuf-client: build/update_tuf_test
build/update_drain_test: update_drain_test.c ../src/update_drain.c ../src/update_discard.h ../include/update_runtime.h $(wildcard stubs/*.h)
	@mkdir -p build
	$(CC) $(CFLAGS) -Istubs -I../include update_drain_test.c ../src/update_drain.c -o $@
build/update_jobs_test: update_jobs_test.c ../src/update_jobs.h ../src/update_install.h ../src/update_transactions.h ../src/update_command.h ../src/update_state.c $(wildcard ../include/update_*.h)
	@mkdir -p build
	$(CC) $(CFLAGS) -I../include update_jobs_test.c ../src/update_state.c -o $@
build/update_state_test: update_state_test.c ../src/update_state.c ../src/update_api.c ../src/update_json.c ../src/ota_policy.c $(wildcard ../include/update_*.h)
	@mkdir -p build
	$(CC) $(CFLAGS) -I../include update_state_test.c ../src/update_state.c ../src/update_api.c ../src/update_json.c ../src/ota_policy.c -o $@
build/update_tuf_test: update_tuf_test.c ../src/update_tuf.c ../src/update_json.c ../src/ota_policy.c $(wildcard ../include/update_*.h)
	@mkdir -p build
	$(CC) $(CFLAGS) $$(pkg-config --cflags openssl) -I../include update_tuf_test.c ../src/update_tuf.c ../src/update_json.c ../src/ota_policy.c $$(pkg-config --libs openssl) -o $@
clean:
	rm -rf build
