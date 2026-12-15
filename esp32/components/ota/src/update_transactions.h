#pragma once
// One slot per queued job plus one for the worker. Admission, cancellation
// and the final handoff to the boot loader all serialize on view_lock.
enum { JOB_DEPTH=4 };
struct transaction {
    bool used,cancelled,selecting;
    uint64_t release;
};
static struct transaction transactions[JOB_DEPTH+1], *active;

static struct transaction *allocate_transaction(uint64_t release) {
    for(unsigned i=0;i<=JOB_DEPTH;i++)if(!transactions[i].used) {
        transactions[i]=(struct transaction){.used=true,.release=release};
        return &transactions[i];
    }
    return NULL;
}
static bool enqueue_locked(job *j) {
    unsigned action=j->collector?j->command.action:j->action;
    uint64_t target=j->collector?j->command.release:j->release;
    if(action==UP_CANCEL) {
        bool current=target==0;
        if(current)target=active?active->release:view.staged.sequence?view.staged.sequence:view.available.sequence;
        bool match=current || target==view.staged.sequence || target==view.available.sequence;
        for(unsigned i=0;i<=JOB_DEPTH;i++) {
            struct transaction *tx=&transactions[i];
            if(tx->used && (current?tx==active:tx->release==target)) {
                if(tx->selecting)return false;
                match=true;
            }
        }
        j->release=target;
        if(!match || view.state==UP_REBOOT_PENDING || xQueueSend(jobs,j,0)!=pdTRUE)return false;
        for(unsigned i=0;i<=JOB_DEPTH;i++) {
            struct transaction *tx=&transactions[i];
            if(tx->used && (current?tx==active:tx->release==target))tx->cancelled=true;
        }
        return true;
    }
    if(!j->mode) {
        if(action==UP_APPLY && !target)target=view.staged.sequence;
        j->tx=allocate_transaction(target);
        if(!j->tx)return false;
    }
    if(xQueueSend(jobs,j,0)==pdTRUE)return true;
    if(j->tx)j->tx->used=false;
    return false;
}
static bool enqueue(job *j) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    bool ok=enqueue_locked(j);
    xSemaphoreGive(view_lock);
    return ok;
}
static void begin_transaction(job *j) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    active=j->tx;
    if(!active && !j->mode && (j->collector?j->command.action:j->action)!=UP_CANCEL)
        active=allocate_transaction(j->collector?j->command.release:j->release);
    xSemaphoreGive(view_lock);
}
static void end_transaction(void) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    if(active)active->used=false;
    active=NULL;
    xSemaphoreGive(view_lock);
}
static bool is_cancelled(void) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    bool stopped=active && active->cancelled;
    xSemaphoreGive(view_lock);
    return stopped;
}
static bool bind_release(uint64_t release,bool selecting) {
    xSemaphoreTake(view_lock,portMAX_DELAY);
    bool ok=active && !active->cancelled;
    if(ok){active->release=release;active->selecting=selecting;}
    xSemaphoreGive(view_lock);
    return ok;
}
