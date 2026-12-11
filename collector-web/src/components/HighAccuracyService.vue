<script setup>
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { count, duration, hasService, systemFor, utc } from '../model.js'

// data is the `has` feed and elapsed the age of that snapshot in seconds.
const props = defineProps({ data: Object, elapsed: { type: Number, default: 0 }, note: String, noteTone: String })
const { t } = useI18n()
const view = computed(() => hasService(props.data, props.elapsed))

const statusText = computed(() => view.value.status === 'silent'
  ? t('has.status_silent', { duration: duration(view.value.pageAge) })
  : t(`has.status_${view.value.status}`))
const correctedNote = computed(() => view.value.corrected.length
  ? view.value.corrected.map((system) => t('has.corrected_system', { system: systemFor(system.id).name, count: system.count })).join(' · ')
  : t('has.corrected_none'))
const relayNames = (data) => view.value.relays.filter((relay) => relay.data === data).map((relay) => relay.name).join(', ')

function validity(seconds) {
  if (seconds % 3600 === 0) return t('has.validity_hours', { count: seconds / 3600 })
  if (seconds % 60 === 0) return t('has.validity_minutes', { count: seconds / 60 })
  return t('has.validity_seconds', { count: seconds })
}

const blockNotes = computed(() => [['orbit', 'block_orbit'], ['clock', 'block_clock'], ['codeBias', 'block_code_bias']]
  .filter(([name]) => view.value.blocks[name])
  .map(([name, key]) => t(`has.${key}`, { time: utc(view.value.blocks[name].time), validity: validity(view.value.blocks[name].validity) }))
  .join(' '))

// A correction always shows its sign; a true minus keeps the columns aligned.
function metres(value, digits) {
  const sign = value > 0 ? '+' : value < 0 ? '−' : ''
  return `${sign}${Math.abs(value).toFixed(digits)}`
}
</script>

<template>
  <section v-if="view" id="has" class="content-section" aria-labelledby="has-heading">
    <div class="section-heading">
      <div><h2 id="has-heading"><span class="section-index" aria-hidden="true">03</span>{{ t('has.heading') }}</h2><p>{{ t('has.description') }}</p></div>
      <span class="status" :data-tone="view.tone" role="status"><span class="dot" aria-hidden="true"></span><span>{{ statusText }}</span></span>
    </div>
    <div class="panel">
      <div class="has-summary">
        <div><span class="receiver-stat">{{ t('has.last_message') }}</span><strong class="receiver-value">{{ view.messageAge === null ? '—' : t('has.ago', { duration: duration(view.messageAge) }) }}</strong><span class="receiver-note">{{ t('has.last_message_note') }}</span></div>
        <div><span class="receiver-stat">{{ t('has.corrected') }}</span><strong class="receiver-value">{{ count(view.satellites.length) }}</strong><span class="receiver-note">{{ correctedNote }}</span></div>
        <div><span class="receiver-stat">{{ t('has.relaying') }}</span><strong class="receiver-value">{{ count(view.relaying) }}</strong><span class="receiver-note">{{ t('has.relaying_note', { heard: view.relays.length }) }}</span></div>
        <div>
          <span class="receiver-stat">{{ t('has.relays') }}</span>
          <span v-if="relayNames(true)" class="receiver-note has-relays">{{ t('has.relaying_list', { satellites: relayNames(true) }) }}</span>
          <span v-if="relayNames(false)" class="receiver-note has-relays">{{ t('has.dummy_list', { satellites: relayNames(false) }) }}</span>
          <span v-if="!view.relays.length" class="receiver-note has-relays">{{ t('has.relays_none') }}</span>
        </div>
      </div>
      <p v-if="view.excluded.length" class="notice has-notice" role="status">{{ t('has.excluded', { satellites: view.excluded.join(', ') }) }}</p>
      <details v-if="view.satellites.length" class="has-details">
        <summary>{{ t('has.view_corrections', { count: view.satellites.length }) }}</summary>
        <p class="feed-note">{{ blockNotes }}</p>
        <div class="table-wrap">
          <table class="capabilities has-table">
            <caption class="sr-only">{{ t('has.caption') }}</caption>
            <thead><tr>
              <th scope="col">{{ t('has.satellite') }}</th>
              <th scope="col" :title="t('has.issue_of_data_title')">{{ t('has.issue_of_data') }}</th>
              <th scope="col">{{ t('has.radial') }}</th><th scope="col">{{ t('has.in_track') }}</th><th scope="col">{{ t('has.cross_track') }}</th>
              <th scope="col">{{ t('has.clock') }}</th>
              <th scope="col">{{ t('has.code_biases') }}</th>
            </tr></thead>
            <tbody>
              <tr v-for="satellite in view.satellites" :key="satellite.name">
                <th scope="row"><span class="dot" :class="`tone-${systemFor(satellite.id).key}`" aria-hidden="true"></span> {{ satellite.name }}</th>
                <td class="mono">{{ satellite.issue === null ? '—' : satellite.issue }}</td>
                <template v-if="satellite.orbit">
                  <td class="mono">{{ metres(satellite.orbit.radial, 4) }}</td>
                  <td class="mono">{{ metres(satellite.orbit.inTrack, 3) }}</td>
                  <td class="mono">{{ metres(satellite.orbit.crossTrack, 3) }}</td>
                </template>
                <td v-else colspan="3" class="muted">{{ satellite.orbitState === 'not_available' ? t('has.not_available') : '—' }}</td>
                <td v-if="satellite.clock !== null" class="mono">{{ metres(satellite.clock, 4) }}</td>
                <td v-else-if="satellite.clockState === 'do_not_use'"><span class="badge" data-tone="error"><span class="dot" aria-hidden="true"></span><span>{{ t('has.do_not_use') }}</span></span></td>
                <td v-else class="muted">{{ satellite.clockState === 'not_available' ? t('has.not_available') : '—' }}</td>
                <td class="mono"><template v-for="(bias, index) in satellite.codeBiases" :key="bias.signal"><span v-if="index"> · </span><span class="has-bias"><span class="muted">{{ bias.signal }}</span> {{ metres(bias.bias, 2) }}</span></template><template v-if="!satellite.codeBiases.length">—</template></td>
              </tr>
            </tbody>
          </table>
        </div>
      </details>
      <p v-else class="empty">{{ t('has.none_current') }}</p>
    </div>
    <p class="feed-note" :data-tone="noteTone">{{ note }}</p>
  </section>
</template>
