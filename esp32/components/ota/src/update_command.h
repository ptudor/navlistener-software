#pragma once
#include "update_state.h"
#include "update_memory.h"
#include <string.h>

typedef struct {
    uint32_t magic,version;
    nvf_update_status_t status;
    nvf_tuf_trust_t trust;
    uint32_t staged_address;
    bool command_pending;
    uint32_t crc;
} update_record;

// The worker owns the live record. Only a confirmed write or readback can
// advance the command ID that the collector uses to stop delivery.
typedef enum { COMMAND_INVALID, COMMAND_WRITTEN, COMMAND_RECOVERED, COMMAND_UNCHANGED, COMMAND_UNCERTAIN } command_write;
typedef struct {
    bool (*set)(update_record *);
    bool (*commit)(void);
    bool (*read)(update_record *);
} command_store;

static inline command_write command_save(update_record *live, const nvf_update_command_t *command,
                                         uint64_t now, const command_store *store)
{
    update_record *candidate = nvf_update_alloc(sizeof *candidate);
    if (!candidate) return COMMAND_UNCHANGED;
    *candidate = *live;
    if (nvf_update_accept_command(&candidate->status, command, now) != 1) {
        free(candidate);
        return COMMAND_INVALID;
    }
    candidate->command_pending = true;
    // Acknowledging intent must not republish a previous terminal verdict
    // as though the freshly accepted command had already completed.
    if (!command->hint && command->action != UP_CANCEL) {
        candidate->status.state = command->action == UP_APPLY ? UP_WAITING_SAFE : UP_CHECKING;
        candidate->status.error = UP_OK;
    }
    command_write result = COMMAND_WRITTEN;
    if (!store->set(candidate) || !store->commit()) {
        // A reported failure can occur after the write. Require a successful
        // commit barrier and a valid readback before allowing any more writes.
        uint32_t crc = candidate->crc;
        if (!store->commit() || !store->read(candidate)) result = COMMAND_UNCERTAIN;
        else if (candidate->status.last_command == live->status.last_command) result = COMMAND_UNCHANGED;
        else if (candidate->crc != crc || candidate->status.last_command != command->id ||
                 !candidate->command_pending ||
                 nvf_update_accept_command(&candidate->status, command, now) != 0) result = COMMAND_UNCERTAIN;
        else result = COMMAND_RECOVERED;
    }
    if (result == COMMAND_WRITTEN || result == COMMAND_RECOVERED) *live = *candidate;
    free(candidate);
    return result;
}

// Called under the admission mutex. Never release a later queued ID.
static inline void command_release(uint64_t *reservation, uint64_t id)
{
    if (*reservation == id) *reservation = 0;
}

typedef struct {unsigned action,mode,channel;struct transaction *tx;uint64_t release,discard_id,operation;bool collector,recovered;nvf_update_command_t command;} job;
