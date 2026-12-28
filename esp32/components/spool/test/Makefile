CC ?= cc
CFLAGS ?= -O1 -g -Wall -Wextra -Werror -std=c11
.PHONY: all clean
all: build/ring_test build/sharing_test
	./build/ring_test
	./build/sharing_test
SHARING := sharing_test.c ../src/upload_filter.c ../src/spool.c ../src/spool_ring.c ../../sbf/src/sbf.c ../../gnf1/src/gnf1.c
build/sharing_test: $(SHARING) ../include/upload_filter.h ../../../../common/sharing.h
	@mkdir -p build
	$(CC) $(CFLAGS) -I../include -I../../gnf1/include -I../../sbf/include -I../../pusher/test/stubs $(SHARING) -o $@
build/ring_test: ring_test.c ../src/spool_ring.c ../include/spool_ring.h
	@mkdir -p build
	$(CC) $(CFLAGS) -I../include ring_test.c ../src/spool_ring.c -o $@
clean:
	rm -rf build
