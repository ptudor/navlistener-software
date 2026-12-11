<script setup>
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'

const props = defineProps({ body: { type: Object, required: true }, headline: String })
const { t } = useI18n()
const named = (item) => item?.name || (Number.isSafeInteger(item?.code) ? t('l1s.code', { code: item.code }) : '')
const pad = (n) => String(n).padStart(2, '0')
function quantity(item) {
  if (!item) return ''
  if (typeof item.qualifier === 'string' && item.qualifier.startsWith('greater_than') && Number.isFinite(item.value)) return `> ${item.value}`
  if (Number.isFinite(item.value)) return String(item.value)
  if (item.qualifier === 'assumed' || item.qualifier === 'unknown') return t(`l1s.${item.qualifier}`)
  return named(item)
}

const fields = computed(() => {
  const b = props.body
  const rows = []
  function add(label, value) {
    if (value !== '' && value != null) rows.push({ label: t(`l1s.${label}`), value })
  }
  if (Array.isArray(b.notices)) add('notice', b.notices.map(named).filter(Boolean).join(' '))
  const time = b.event_time_utc
  if (Number.isInteger(time?.day)) {
    const clock = Number.isInteger(time.hour) ? ` ${pad(time.hour)}:${Number.isInteger(time.minute) ? pad(time.minute) : '––'}` : ''
    add('event_time', t('l1s.day_utc', { day: time.day, clock }))
  }
  add('time_precision', named(b.time_precision))
  for (const key of ['warning', 'epicenter', 'volcano', 'intensity_lower', 'intensity_upper', 'long_period_lower', 'long_period_upper', 'information_serial']) {
    add(key, named(b[key]))
  }
  add('depth_km', quantity(b.depth_km))
  add('magnitude', quantity(b.magnitude))
  if (Number.isFinite(b.position?.latitude_deg) && Number.isFinite(b.position.longitude_deg)) {
    add('position', `${b.position.latitude_deg.toFixed(4)}°, ${b.position.longitude_deg.toFixed(4)}°`)
  }
  if (b.page) {
    add('headline_page', t('l1s.page_of', { page: b.page.number, total: b.page.total }))
    if (props.headline) add('headline', props.headline)
    else if (b.page.text) add('headline_fragment', b.page.text)
    else add('fragment_bytes', b.page.bytes_hex)
  }
  if (b.typhoon) {
    for (const key of ['number', 'elapsed_hours', 'pressure_hpa', 'max_wind_m_s', 'max_gust_m_s']) add(key, b.typhoon[key])
    for (const key of ['reference_type', 'scale', 'intensity']) add(key, named(b.typhoon[key]))
  }
  return rows
})

function arrivalText(arrival) {
  if (!arrival) return ''
  if (['no_data', 'arrived', 'arrived_or_unknown', 'reserved'].includes(arrival.status)) return t(`l1s.arrival_${arrival.status}`)
  if (!Number.isInteger(arrival.hour) || !Number.isInteger(arrival.minute)) return ''
  return t(arrival.next_day ? 'l1s.arrival_next' : 'l1s.arrival_same', { time: `${pad(arrival.hour)}:${pad(arrival.minute)}` })
}

const areas = computed(() => (Array.isArray(props.body.areas) ? props.body.areas : []).filter((area) => area?.region).map((area) => ({
  region: named(area.region),
  details: [named(area.warning), named(area.intensity), named(area.height), arrivalText(area.arrival),
    Number.isInteger(area.hours_after_activity) ? t('l1s.hours_after', { hours: area.hours_after_activity }) : ''].filter(Boolean).join(' · '),
})))
</script>

<template>
  <details class="l1s-content">
    <summary>{{ t('l1s.report_details') }}</summary>
    <dl v-if="fields.length">
      <template v-for="row in fields" :key="row.label"><dt>{{ row.label }}</dt><dd>{{ row.value }}</dd></template>
    </dl>
    <ul v-if="areas.length">
      <li v-for="(area, index) in areas" :key="index"><strong>{{ area.region }}</strong><span v-if="area.details"> · {{ area.details }}</span></li>
    </ul>
  </details>
</template>
