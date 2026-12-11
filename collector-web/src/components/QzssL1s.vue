<script setup>
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { count, duration, l1sService, stamp, systemFor } from '../model.js'

// data is the `l1s` feed and elapsed the age of that snapshot in seconds.
const props = defineProps({ data: Object, elapsed: { type: Number, default: 0 }, note: String, noteTone: String })
const { t } = useI18n()
const view = computed(() => l1sService(props.data, props.elapsed))

const statusText = computed(() => view.value.status === 'silent'
  ? t('l1s.status_silent', { duration: duration(view.value.messageAge) })
  : t(`l1s.status_${view.value.status}`))
const relayNames = (testMode) => view.value.relays.filter((relay) => relay.testMode === testMode).map((relay) => relay.name).join(', ')
const augmentedNote = computed(() => view.value.slas
  ? view.value.slas.systems.map((system) => t('l1s.augmented_system', { system: systemFor(system.id).name, count: system.count })).join(' · ')
  : t('l1s.augmented_none'))
const stationNote = computed(() => {
  const slas = view.value.slas
  if (!slas) return t('l1s.stations_none')
  return slas.unhealthyStations.length
    ? t('l1s.stations_unhealthy', { stations: slas.unhealthyStations.join(', ') })
    : t('l1s.stations_note', { count: slas.stations.length })
})
const stationName = (station) => station.name || t('l1s.station_code', { code: station.code })

// A correction always shows its sign; a true minus keeps the columns aligned.
function metres(value) {
  const sign = value > 0 ? '+' : value < 0 ? '−' : ''
  return `${sign}${Math.abs(value).toFixed(2)}`
}

function degrees(value, positive, negative) {
  return `${Math.abs(value).toFixed(2)}° ${value < 0 ? negative : positive}`
}
</script>

<template>
  <section v-if="view" id="l1s" class="content-section" aria-labelledby="l1s-heading">
    <div class="section-heading">
      <div><h2 id="l1s-heading"><span class="section-index" aria-hidden="true">04</span>{{ t('l1s.heading') }}</h2><p>{{ t('l1s.description') }}</p></div>
      <span class="status" :data-tone="view.tone" role="status"><span class="dot" aria-hidden="true"></span><span>{{ statusText }}</span></span>
    </div>
    <div class="panel">
      <div class="has-summary">
        <div>
          <span class="receiver-stat">{{ t('l1s.relays') }}</span><strong class="receiver-value">{{ count(view.relays.length) }}</strong>
          <span v-if="relayNames(false)" class="receiver-note">{{ t('l1s.relaying_list', { satellites: relayNames(false) }) }}</span>
          <span v-if="relayNames(true)" class="receiver-note">{{ t('l1s.test_list', { satellites: relayNames(true) }) }}</span>
          <span v-if="!view.relays.length" class="receiver-note">{{ t('l1s.relays_none') }}</span>
        </div>
        <div><span class="receiver-stat">{{ t('l1s.augmented') }}</span><strong class="receiver-value">{{ view.slas ? count(view.slas.satellites.length) : '—' }}</strong><span class="receiver-note">{{ augmentedNote }}</span></div>
        <div><span class="receiver-stat">{{ t('l1s.stations') }}</span><strong class="receiver-value">{{ view.slas ? count(view.slas.correcting) : '—' }}</strong><span class="receiver-note">{{ stationNote }}</span></div>
        <div><span class="receiver-stat">{{ t('l1s.reports') }}</span><strong class="receiver-value">{{ count(view.relayed) }}</strong><span class="receiver-note">{{ t('l1s.reports_note') }}</span></div>
      </div>
      <p v-if="view.slas && view.slas.unhealthySatellites.length" class="notice has-notice" role="status">{{ t('l1s.unhealthy_satellites', { satellites: view.slas.unhealthySatellites.join(', ') }) }}</p>

      <details v-if="view.reports.length" class="has-details" open>
        <summary>{{ t('l1s.view_reports', { count: view.reports.length }) }}</summary>
        <div class="table-wrap">
          <table class="capabilities has-table l1s-reports">
            <caption class="sr-only">{{ t('l1s.reports_caption') }}</caption>
            <thead><tr>
              <th scope="col">{{ t('l1s.report_category') }}</th>
              <th scope="col">{{ t('l1s.report_priority') }}</th>
              <th scope="col">{{ t('l1s.report_type') }}</th>
              <th scope="col">{{ t('l1s.report_issued') }}</th>
              <th scope="col">{{ t('l1s.report_relayed') }}</th>
              <th scope="col">{{ t('l1s.report_relays') }}</th>
            </tr></thead>
            <tbody>
              <tr v-for="report in view.reports" :key="report.key">
                <th scope="row">{{ report.category === 'unused' ? t('l1s.category_unused', { code: report.categoryCode ?? '—' }) : t(`l1s.category_${report.category}`) }}</th>
                <td><span class="badge" :data-tone="report.tone"><span class="dot" aria-hidden="true"></span><span>{{ t(`l1s.classification_${report.classification}`) }}</span></span></td>
                <td>{{ t(`l1s.type_${report.type}`) }}</td>
                <td class="mono">{{ report.issued === null ? '—' : stamp(report.issued) }}</td>
                <td class="mono">{{ t('l1s.ago', { duration: duration(report.age) }) }}</td>
                <td class="mono">{{ report.relays.join(', ') || '—' }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </details>
      <p v-else class="empty">{{ t('l1s.reports_empty') }}</p>
      <details v-if="view.terms" class="has-details l1s-terms">
        <summary>{{ t('l1s.terms_summary') }}</summary>
        <p class="feed-note">{{ t('l1s.terms_note') }}</p>
        <h3>{{ t('l1s.terms_disclaimer') }}</h3>
        <p v-for="(paragraph, index) in view.terms.disclaimer" :key="`d${index}`">{{ paragraph }}</p>
        <h3>{{ t('l1s.terms_additional') }}</h3>
        <p v-for="(paragraph, index) in view.terms.additional" :key="`a${index}`">{{ paragraph }}</p>
        <p v-if="view.terms.source" class="feed-note">{{ view.terms.source }}</p>
      </details>

      <details v-if="view.slas" class="has-details">
        <summary>{{ t('l1s.view_corrections', { count: view.slas.stations.length, satellite: view.slas.satellite }) }}</summary>
        <p class="feed-note">{{ t('l1s.satellites_list') }} <span class="mono"><template v-for="(satellite, index) in view.slas.satellites" :key="satellite.name"><span v-if="index"> · </span><span class="has-bias">{{ satellite.name }}<span v-if="satellite.issue !== null" class="muted"> {{ satellite.issue }}</span><span v-else-if="satellite.augmented === false" class="muted"> {{ t('l1s.not_augmented') }}</span></span></template></span></p>
        <div class="table-wrap">
          <table class="capabilities has-table">
            <caption class="sr-only">{{ t('l1s.corrections_caption') }}</caption>
            <thead><tr>
              <th scope="col">{{ t('l1s.station') }}</th>
              <th scope="col">{{ t('l1s.station_position') }}</th>
              <th scope="col">{{ t('l1s.station_state') }}</th>
              <th scope="col">{{ t('l1s.corrections') }}</th>
            </tr></thead>
            <tbody>
              <tr v-for="station in view.slas.stations" :key="station.code">
                <th scope="row">{{ stationName(station) }}</th>
                <td class="mono">{{ station.position ? `${degrees(station.position.lat, 'N', 'S')}, ${degrees(station.position.lon, 'E', 'W')}` : '—' }}</td>
                <td v-if="station.healthy === false"><span class="badge" data-tone="error"><span class="dot" aria-hidden="true"></span><span>{{ t('l1s.station_unhealthy') }}</span></span></td>
                <td v-else class="muted">{{ station.healthy === true ? t('l1s.station_healthy') : t('l1s.station_waiting') }}</td>
                <td class="mono l1s-corrections"><template v-for="(correction, index) in station.corrections" :key="correction.name"><span v-if="index"> · </span><span class="has-bias"><span class="muted">{{ correction.name }}</span> {{ metres(correction.value) }}</span></template><template v-if="station.excluded.length"><span v-if="station.corrections.length"> · </span><span class="has-bias">{{ t('l1s.excluded', { satellites: station.excluded.join(', ') }) }}</span></template><template v-if="!station.corrections.length && !station.excluded.length">—</template></td>
              </tr>
            </tbody>
          </table>
        </div>
      </details>
    </div>
    <p class="feed-note" :data-tone="noteTone">{{ note }}</p>
  </section>
</template>
