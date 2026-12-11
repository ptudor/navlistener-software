<script setup>
import L1sReportBody from './L1sReportBody.vue'
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { count, duration, l1sService, stamp, systemFor } from '../model.js'

// data is the `l1s` feed and elapsed the age of that snapshot in seconds.
const props = defineProps({ data: Object, elapsed: { type: Number, default: 0 }, note: String, noteTone: String })
const { t, locale } = useI18n()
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
const named = (item) => item?.name || (Number.isSafeInteger(item?.code) ? t('l1s.code', { code: item.code }) : '')
const areaNames = (areas) => Array.isArray(areas) ? areas.map(named).filter(Boolean).join(', ') : ''
function instructions(report) {
  const i = report.instruction
  const text = [i?.text, i?.general?.name, i?.monitoring?.name].filter(Boolean).join(' ')
  if (text || !Number.isSafeInteger(i?.code) || i.code === 0) return text
  return t('l1s.instruction_code', { code: i.code, version: i.version })
}
function onsetText(report) {
  const minute = report.onset_minute
  if (!Number.isInteger(minute) || minute < 0 || minute >= 10080) return ''
  // A known Monday anchors this week-relative field without inventing an event date.
  const weekday = new Intl.DateTimeFormat(locale.value, { weekday: 'long', timeZone: 'UTC' })
    .format(Date.UTC(2024, 0, 1 + Math.floor(minute / 1440)))
  const clock = [Math.floor(minute / 60) % 24, minute % 60].map((n) => String(n).padStart(2, '0')).join(':')
  return t(report.onset_week === 'next' ? 'l1s.next_week_onset' : 'l1s.current_week_onset', { weekday, clock })
}
function ellipseText(ellipse) {
  if (!ellipse || ![ellipse.latitude_deg, ellipse.longitude_deg, ellipse.semi_major_km, ellipse.semi_minor_km, ellipse.azimuth_deg].every(Number.isFinite)) return ''
  return t('l1s.ellipse', { lat: ellipse.latitude_deg.toFixed(3), lon: ellipse.longitude_deg.toFixed(3),
    major: ellipse.semi_major_km.toFixed(3), minor: ellipse.semi_minor_km.toFixed(3), azimuth: ellipse.azimuth_deg.toFixed(2) })
}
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
              <th scope="col">{{ t('l1s.content') }}</th>
            </tr></thead>
            <tbody>
              <tr v-for="report in view.reports" :key="report.key">
                <th scope="row">{{ report.category === 'unused' ? t('l1s.category_unused', { code: report.categoryCode ?? '—' }) : t(`l1s.category_${report.category}`) }}</th>
                <td><span class="badge" :data-tone="report.tone"><span class="dot" aria-hidden="true"></span><span>{{ t(`l1s.classification_${report.classification}`) }}</span></span></td>
                <td>{{ t(`l1s.type_${report.type}`) }}</td>
                <td class="mono">{{ report.issued === null ? '—' : stamp(report.issued) }}</td>
                <td class="mono">{{ t('l1s.ago', { duration: duration(report.age) }) }}</td>
                <td class="mono">{{ report.relays.join(', ') || '—' }}</td>
                <td><L1sReportBody v-if="report.body" :body="report.body" :headline="report.headline" /><span v-else>—</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </details>
      <p v-else-if="!view.dcx.length" class="empty">{{ t('l1s.reports_empty') }}</p>
      <details v-if="view.dcx.length" class="has-details" open>
        <summary>{{ t('l1s.view_dcx', { count: view.dcx.length }) }}</summary>
        <div class="table-wrap">
          <table class="capabilities has-table l1s-reports">
            <caption class="sr-only">{{ t('l1s.dcx_caption') }}</caption>
            <thead><tr>
              <th scope="col">{{ t('l1s.hazard') }}</th><th scope="col">{{ t('l1s.report_type') }}</th>
              <th scope="col">{{ t('l1s.severity') }}</th><th scope="col">{{ t('l1s.issuer') }}</th>
              <th scope="col">{{ t('l1s.target_area') }}</th><th scope="col">{{ t('l1s.hazard_onset') }}</th>
              <th scope="col">{{ t('l1s.instructions') }}</th><th scope="col">{{ t('l1s.report_relayed') }}</th>
            </tr></thead>
            <tbody><tr v-for="report in view.dcx" :key="report.key">
              <th scope="row">{{ named(report.hazard) }}</th>
              <td>{{ t(`l1s.dcx_${report.type}`) }}</td>
              <td>{{ t(`l1s.dcx_${report.severity}`) }}</td>
              <td>{{ [named(report.country), named(report.provider)].filter(Boolean).join(' · ') }}</td>
              <td>
                <span>{{ ellipseText(report.ellipse) || areaNames(report.extension?.areas) || '—' }}</span>
                <p v-if="report.extension?.additional_ellipse" class="receiver-note">
                  {{ t(report.extension.direction === 'head_to' ? 'l1s.head_to' : 'l1s.leave_area', { area: ellipseText(report.extension.additional_ellipse) }) }}
                </p>
              </td>
              <td>{{ onsetText(report) || '—' }}</td>
              <td class="l1s-instruction">{{ instructions(report) || '—' }}</td>
              <td>{{ t('l1s.ago', { duration: duration(report.age) }) }}<span class="receiver-note">{{ report.relays.join(', ') }}</span></td>
            </tr></tbody>
          </table>
        </div>
        <p v-if="view.dcxSource" class="feed-note">{{ view.dcxSource }}</p>
      </details>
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
