#pragma once
// Collector selections bind a signed channel generation to a release. Local
// requests have no generation pin and follow the current verified channel.
static bool selection_matches(const nvf_update_command_t *pin,const nvf_update_release_t *release) {
    if(!pin || (release->sequence==pin->release && release->generation==pin->generation))return true;
    failure(UP_SUPERSEDED,false);
    return false;
}
static bool stage(uint64_t sequence,const nvf_update_command_t *pin) {
    unsigned attempt=record.status.retry;
    if(!check())return false;
    if(!selection_matches(pin,&record.status.available))return false;
    if(record.status.staged.sequence && (!sequence || record.status.staged.sequence==sequence))return true;
    nvf_update_release_t *release=&record.status.available;
    if(!sequence && (!release->sequence || release->sequence<=record.status.running))return true;
    if(!release->sequence || release->sequence<=record.status.running || (sequence && sequence!=release->sequence)){failure(UP_INELIGIBLE,false);return false;}
    return transfer(release,attempt);
}
// A retry verdict lives in RAM only and is armed exclusively by a safety
// refusal, never by a download, a routine check or a previous boot.
static unsigned retry_channel;
static nvf_update_release_t retry_image;
static void remember_safety_retry(bool unattended) {
    if(!unattended)return;
    retry_image=record.status.staged;
    retry_channel=record.status.channel;
    safety_retry_until=verified_until;
}
static uint64_t retry_command,retry_after;
static bool install(uint64_t sequence,uint64_t discard_id,bool unattended,const nvf_update_command_t *pin) {
    bool remote=pin!=NULL;
    bool attended=!remote && !unattended;
    bool discard=discard_id!=0;
    if(discard && (!attended || !discard_live(discard_id)))return false;
    if(!record.status.staged.sequence || (sequence && sequence!=record.status.staged.sequence)){failure(UP_INELIGIBLE,false);return false;}
    // A staged release the running application has since caught up with (a newer build
    // flashed over USB, say) is never installed: that would be a downgrade.
    if(record.status.staged.sequence<=record.status.running){forget_staged();failure(UP_INELIGIBLE,false);return false;}
    nvf_update_release_t saved=record.status.staged;
    if(unattended && notice.release!=saved.sequence &&
       !save_notice(nvf_update_notice_for(notice,saved.sequence,record.status.channel,clock_now()))){
        failure(UP_STORAGE,true);return false;
    }
    if(unattended && clock_now()<notice.install_after)return false;
    // An automatic retry held by a safety gate re-uses the persisted verdict while no check is
    // due and the staged release is still the channel's verified choice; the partition
    // signature is re-verified locally below either way. Operator installs always refresh.
    uint64_t now=clock_now();
    bool reuse=unattended && now>=record.status.last_check && now<safety_retry_until &&
               retry_channel==record.status.channel && nvf_update_staged_current(&record.status,now) &&
               retry_image.sequence==saved.sequence && retry_image.generation==saved.generation &&
               retry_image.length==saved.length && !memcmp(retry_image.hash,saved.hash,32);
    safety_retry_until=0;
    bool fresh=reuse || check();
    if(!fresh && (!attended || !nvf_update_offline_install_allowed(&record.status,&record.trust)))return false;
    if(fresh && (!selection_matches(pin,&record.status.available) ||
                 !selection_matches(pin,&record.status.staged)))return false;
    if(fresh && (!record.status.staged.sequence || record.status.available.sequence!=saved.sequence)){failure(UP_INELIGIBLE,false);return false;}
    if(is_cancelled())return false;
    const esp_partition_t *slot=esp_ota_get_next_update_partition(NULL);
    // The slot no longer holds the verified image (a direct service image was written over
    // it, or the flash changed): forget the record, so the retry downloads the release again
    // and does not find it staged and fail here for good.
    unsigned verify_error=slot && slot->address==record.staged_address ? verify_stored_release(slot,&saved) : UP_STORAGE;
    if(is_cancelled())return false;
    if(verify_error!=UP_OK){forget_staged();failure(verify_error,true);return false;}
    record.status.state=UP_WAITING_SAFE;publish();
    if(!discard && (!hooks.durable_link || !hooks.durable_link())){remember_safety_retry(unattended);failure(UP_DURABILITY,false);record.status.state=UP_WAITING_SAFE;persist();return false;}
    if(discard && (!attended || !discard_live(discard_id)))return false;
    if(!nvf_update_pause_for_reboot(&hooks,discard,is_cancelled,report_quiescing)){
        if(!is_cancelled())remember_safety_retry(unattended);
        failure(UP_ACK_TIMEOUT,false);record.status.state=UP_WAITING_SAFE;persist();return false;
    }
    if(discard) {
        size_t depth=0;
        spool_stats(NULL,NULL,&depth);
        if(!nvf_update_confirm_discard(&hooks,discard_id,depth,confirm_depth,is_cancelled)){
            failure(UP_ACK_TIMEOUT,false);
            return false;
        }
        record.status.discarded=depth;
    }
    if(fresh && (clock_now()<record.status.last_check || clock_now()>=verified_until)){
        hooks.resume();failure(UP_META_EXPIRED,false);return false;
    }
    if(remote && !command_time()){hooks.resume();failure(UP_TIME,false);return false;}
    if(remote && command_time()>=pin->expires) {
        hooks.resume();failure(UP_COMMAND_EXPIRED,false);return false;
    }
    if(!selection_matches(pin,&record.status.staged)){hooks.resume();return false;}
    if(!bind_release(saved.sequence,true)){hooks.resume();return false;}
    record.status.state=UP_REBOOT_PENDING;record.command_pending=false;
    if(!persist()){hooks.resume();return false;}
    esp_err_t selected=esp_ota_set_boot_partition(slot);
    if(selected!=ESP_OK) {
        hooks.resume();
        // The image verified a moment ago, so any other refusal is the boot data itself.
        if(selected!=ESP_ERR_OTA_VALIDATE_FAILED)record.status.mode=UP_MANUAL;
        failure(selected==ESP_ERR_OTA_VALIDATE_FAILED?UP_ARTIFACT:UP_STORAGE,false);return false;
    }
    ESP_LOGW(TAG,"installing release %llu; explicitly discarded records=%lu",(unsigned long long)saved.sequence,(unsigned long)record.status.discarded);
    vTaskDelay(pdMS_TO_TICKS(250));esp_restart();return true;
}

// A remote operation is independent of scheduled installation. The existing
// notice record persists the due time, including any owner postponement.
// Only a completed install or an explicit terminal refusal releases the job.
static bool remote_install(const nvf_update_command_t *command) {
    uint64_t now=command_time();
    if(!now)return false;
    if(record.status.staged.sequence!=command->release){failure(UP_INELIGIBLE,false);return true;}
    if(notice.release!=command->release &&
       !save_notice(nvf_update_notice_for(notice,command->release,record.status.channel,now))) {
        failure(UP_STORAGE,false);return true;
    }
    if(notice.install_after>=command->expires){failure(UP_COMMAND_DEADLINE,false);return true;}
    if(now<notice.install_after) {
        if(record.status.state!=UP_WAITING_SAFE){
            record.status.state=UP_WAITING_SAFE;record.status.error=UP_OK;persist();
        }
        return false;
    }
    if(retry_command==command->id && now<retry_after)return false;
    if(install(command->release,0,false,command))return true;
    if(record.status.state!=UP_WAITING_SAFE ||
       (record.status.error!=UP_DURABILITY && record.status.error!=UP_ACK_TIMEOUT))return true;
    retry_command=command->id;retry_after=now+300;
    return false;
}
