CC ?= cc
CFLAGS ?= -O1 -g -Wall -Wextra -Werror -std=c11
INCLUDES := -I../include -I../../ubx/include -I../../gnf1/include -I../../sbf/include
SOURCES := mirror_test.c ../src/mirror.c ../src/mirror_tcp.c ../../ubx/src/ubx.c ../../gnf1/src/gnf1.c ../../sbf/src/sbf.c ../../sbf/src/sbf_control.c
.PHONY: all clean
all: build/mirror_test
	./build/mirror_test
build/mirror_test: $(SOURCES) ../include/mirror.h ../../ubx/include/ubx.h ../../sbf/include/sbf.h ../../sbf/include/sbf_control.h
	@mkdir -p build
	$(CC) $(CFLAGS) $(INCLUDES) $(SOURCES) -o $@
clean:
	rm -rf build
