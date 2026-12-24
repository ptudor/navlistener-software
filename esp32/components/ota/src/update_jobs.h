#pragma once
// Worker dispatch is shared with the host fixture, which supplies the queue,
// clock, storage and operation callbacks in place of the board services.
static void do_job(job *j) {
    // Keep the dequeued slot locally while busy. Producers may fill all
    // four queue slots without losing this reservation or changing FIFO order.
    while(!atomic_load(&confirmed) || !nvf_update_claim())vTaskDelay(pdMS_TO_TICKS(250));
    bool success=false;
    begin_transaction(j);
    if(!storage_ready || is_cancelled())goto finished;
    if(j->collector && !j->recovered) {
        uint64_t now=command_time();
        command_write saved=command_save(&record,&j->command,now,&command_storage);
        if(saved==COMMAND_INVALID){publish();goto finished;}
        if(saved!=COMMAND_WRITTEN) {
            if(saved==COMMAND_UNCERTAIN)storage_ready=false;
            record.status.error=UP_STORAGE;record.status.state=UP_FAILED;record.status.mode=UP_MANUAL;
            publish();
            if(saved!=COMMAND_RECOVERED || !persist())goto finished;
        } else publish();
    }
    if(j->collector) {
        // A recovered job still owns exactly the original accepted arguments.
        uint64_t now=command_time();
        if(!record.command_pending || record.status.last_command!=j->command.id ||
           now<1704067200)goto finished;
        if(now>=j->command.expires) {
            record.command_pending=false;
            failure(UP_COMMAND_EXPIRED,false);
            goto finished;
        }
        if(nvf_update_accept_command(&record.status,&j->command,now)!=0)goto finished;
        j->action=j->command.action;
        if(j->action!=UP_CANCEL || j->recovered)j->release=j->command.release;
        if(j->command.hint){record.status.next_check=clock_now()+esp_random()%1801;record.command_pending=false;persist();goto finished;}
    }
    if(j->mode) {
        record.status.mode=j->mode;record.status.channel=j->channel;record.status.next_check=clock_now()+300+esp_random()%1501;
        memset(&record.status.staged,0,sizeof record.status.staged);record.staged_address=0;record.status.received=0;record.status.state=UP_IDLE;success=persist();
    } else switch(j->action) {
    case UP_CHECK:success=check();break;
    case UP_P3_STAGE_110:
    case UP_P3_INSTALL_110:
        // Maintenance is one-shot. A reset while a command is pending must
        // never put a second SUF into the receiver without a new request.
        if(!j->collector || j->recovered) {
            record.command_pending=false;
            failure(UP_SUPERSEDED,false);
        } else success=mosaic_job(&j->command);
        break;
    case UP_STAGE:success=stage(j->release,j->collector?&j->command:NULL);break;
    case UP_APPLY:
        if(j->collector) {
            if(!remote_install(&j->command))goto finished;
        } else success=install(j->release,j->discard_id,false,NULL);
        break;
    case UP_CANCEL:
        success=true;
        if((j->recovered && !j->release) || j->release==record.status.staged.sequence) {
            memset(&record.status.staged,0,sizeof record.status.staged);record.staged_address=0;record.status.received=0;record.status.state=UP_IDLE;persist();
        }
        break;
    default:break;
    }
    if(j->collector || (j->action==UP_CANCEL && record.command_pending &&
        (!j->release || j->release==record.status.command.release)))record.command_pending=false;
    if(!persist())success=false;
finished:
    complete_operation(j,success && !is_cancelled());
    end_transaction();
    if(j->collector) {
        xSemaphoreTake(view_lock,portMAX_DELAY);
        command_release(&reserved_command,j->command.id);
        xSemaphoreGive(view_lock);
    }
    if(j->discard_id)nvf_update_discard_response(j->discard_id,false);
    nvf_update_release();
}

// Revisit the durable job between queue bursts. Local work never waits for UTC.
static void resume_pending(void) {
    if(!record.command_pending || !atomic_load(&confirmed) || command_time()<1704067200)return;
    xSemaphoreTake(view_lock,portMAX_DELAY);
    bool newer=reserved_command>record.status.last_command;
    xSemaphoreGive(view_lock);
    if(newer)return;
    job j={.collector=true,.recovered=true,.command=record.status.command};
    do_job(&j);
}
