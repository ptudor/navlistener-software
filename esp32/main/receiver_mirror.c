#include "receiver_mirror.h"
#include "receiver.h"
#include "netcfg.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_netif.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "lwip/sockets.h"
#include <stdio.h>
#include <string.h>
#include <sys/lock.h>

static const char *TAG = "mirror";
static _lock_t lock;
static uint64_t generation;
static mirror_config_t desired;
static mirror_t *storage;
static _Atomic(mirror_t *) active;
static atomic_uint revision, clients, overruns;
static atomic_bool listening;

mirror_t *receiver_mirror_bus(void) { return atomic_load(&active); }

static uint32_t local_address(uint32_t peer, struct ifreq *device)
{
    static const char *const keys[] = {"ETH_DEF", "WIFI_STA_DEF"};
    for (size_t i = 0; i < sizeof keys / sizeof keys[0]; i++) {
        esp_netif_t *netif = esp_netif_get_handle_from_ifkey(keys[i]);
        esp_netif_ip_info_t info;
        if (netif && esp_netif_is_netif_up(netif) && esp_netif_get_ip_info(netif, &info) == ESP_OK &&
            mirror_on_link(peer, info.ip.addr, info.netmask.addr) &&
            esp_netif_get_netif_impl_name(netif, device->ifr_name) == ESP_OK)
            return info.ip.addr;
    }
    return 0;
}

static void serve(void *arg)
{
    mirror_t *bus = arg;
    mirror_server_t server = {.listener = -1};
    unsigned seen = 0, count = 0;
    uint32_t bound = 0;
    struct ifreq device = {0};
    TickType_t checked = 0;
    for (;;) {
        TickType_t now = xTaskGetTickCount();
        if (seen != atomic_load(&revision) || now - checked >= pdMS_TO_TICKS(500)) {
            checked = now;
            _lock_acquire(&lock);
            mirror_config_t config = desired;
            unsigned current = atomic_load(&revision);
            _lock_release(&lock);
            struct ifreq next = {0};
            if (config.peer && generation != netcfg_loaded_generation()) {
                config.peer = 0;
                receiver_set_rawx(false);
            }
            uint32_t addr = config.peer ? local_address(config.peer, &next) : 0;
            if (server.listener >= 0 && (current != seen || bound != addr ||
                                         strcmp(device.ifr_name, next.ifr_name))) {
                atomic_store(&active, NULL);
                atomic_store(&listening, false);
                atomic_store(&clients, 0);
                count = 0;
                mirror_stop(&server, bus);
            }
            seen = current;
            if (addr && server.listener < 0 && mirror_listen(&server, addr, next.ifr_name, config)) {
                bound = addr;
                device = next;
                atomic_store(&listening, true);
            }
        }
        if (server.listener >= 0 && seen == atomic_load(&revision)) {
            count = mirror_poll(&server, bus);
            atomic_store(&clients, count);
            atomic_store(&overruns, server.overruns);
            atomic_store(&active, count ? bus : NULL);
        }
        vTaskDelay(pdMS_TO_TICKS(count ? 10 : 100));
    }
}

// The buffer lives for the rest of the boot, even if the setting changes
// during a frame. Only the network task resets a connection.
static bool prepare(void)
{
    if (storage) return true;
    mirror_t *bus = heap_caps_malloc(sizeof *bus, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT);
    if (!bus) return false;
    mirror_init(bus);
    if (xTaskCreate(serve, "mirror", 4096, bus, 2, NULL) != pdPASS) {
        heap_caps_free(bus);
        return false;
    }
    storage = bus;
    return true;
}

static void apply(mirror_config_t config)
{
    desired = config;
    atomic_fetch_add(&revision, 1);
    receiver_set_rawx(config.peer != 0);
}

void receiver_mirror_start(void)
{
    _lock_acquire(&lock);
    if (receiver_sbf() || receiver_x20()) {
        generation = netcfg_loaded_generation();
        char setting[NETCFG_MIRROR_CAP];
        mirror_config_t config;
        if (netcfg_mirror_load(generation, setting) && mirror_parse(setting, &config)) {
            if (prepare()) apply(config);
            else ESP_LOGW(TAG, "recording disabled: insufficient memory");
        }
    }
    _lock_release(&lock);
}

void receiver_mirror_console(const char *argument)
{
    if (*argument == ' ') argument++;
    _lock_acquire(&lock);
    mirror_config_t config;
    char setting[NETCFG_MIRROR_CAP];
    if (!*argument) {
        bool saved = netcfg_mirror_load(generation, setting) && mirror_parse(setting, &config);
        printf("NVF-RF-MIRROR {\"saved\":\"%s\",\"listening\":%s,\"clients\":%u,\"overruns\":%u}\n",
               saved ? setting : "off", atomic_load(&listening) ? "true" : "false",
               atomic_load(&clients), atomic_load(&overruns));
    } else if (!strcmp(argument, "off")) {
        apply((mirror_config_t){0});
        puts(netcfg_mirror_save(generation, NULL) == ESP_OK ? "NVF-RF-MIRROR-OK off" :
             "NVF-RF-MIRROR-ERROR off for this boot only, could not clear permission");
    } else if (!mirror_parse(argument, &config)) {
        puts("NVF-RF-MIRROR-ERROR usage: rf mirror [off|<recorder-ipv4> [port]]");
    } else if (!generation || generation != netcfg_loaded_generation()) {
        puts("NVF-RF-MIRROR-ERROR requires a provisioned X20 or P3 in station mode");
    } else if (!prepare()) {
        puts("NVF-RF-MIRROR-ERROR insufficient memory");
    } else {
        if (netcfg_mirror_save(generation, argument) == ESP_OK) {
            apply(config);
            printf("NVF-RF-MIRROR-OK %s\n", argument);
        } else {
            apply((mirror_config_t){0});
            puts("NVF-RF-MIRROR-ERROR save failed, disabled for this boot");
        }
    }
    _lock_release(&lock);
}
