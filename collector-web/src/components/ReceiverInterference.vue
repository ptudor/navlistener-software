<script setup>
import DeliveryPanel from './DeliveryPanel.vue'
import { point as deliveryPoint } from '../delivery.js'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import {
  authenticity,
  centerRows,
  bufferLoad,
  fieldSummary,
  stationPath,
  classify,
  current,
  dailyFlags,
  delivery,
  dashboard,
  history,
  incidents,
  interference,
  isRecent,
  lampNames,
  maskNames,
  policyNames,
  resetReason,
  securityLogs,
  session,
  utcTime,
} from '../interference.js'

const props = defineProps({ requested: String, observers: Array })
const minutes = ref(30),
  stations = ref(new Map()),
  selected = ref(''),
  bins = ref([]),
  cursor = ref(null)
const state = ref('loading'),
  updated = ref(0),
  reviewed = ref(0),
  account = ref(null)
const active = computed(() => stations.value.get(selected.value) || {})
const title = (id) => props.observers.find((o) => o.id === id)?.receiver_model || id
const clock = ref(0)
const fresh = (at) => isRecent(at, clock.value)
const hasLamp = computed(() => fresh(active.value.lamp_time))
const format = (v, unit = '', places = 0) => (Number.isFinite(v) ? v.toFixed(places) + unit : '—')
const causes = (bits) => maskNames(bits).join(' · ') || 'None'
const bands = computed(() => {
  const r = active.value,
    rows = []
  for (let i = 0; i < 16; i++) {
    const field = (name) => r[name + (i ? '.' + i : '')]
    if (fresh(r.rf_time) && field('center_hz') != null)
      rows.push({
        hz: field('center_hz'),
        mode: { 1: 'Manual notch', 2: 'Canceled', 8: 'Unmitigated' }[field('mode')] || 'Unknown mode',
        width: field('width_khz'),
        power: field('power_dbm'),
        path: 'Antenna ' + field('antenna'),
      })
    if (fresh(r.security_time) && field('flagged_hz') != null)
      rows.push({ hz: field('flagged_hz'), mode: 'Flagged', path: 'SEC-SIG' })
  }
  return rows
})
const paths = computed(() => {
  const r = active.value,
    rows = []
  for (let i = 0; i < 16; i++) {
    const get = (k) => r[k + (i ? '.' + i : '')]
    if (get('front_end') != null)
      rows.push('Front end ' + get('front_end') + ' · ' + format(get('gain_db'), ' dB'))
    if (get('block') != null)
      rows.push(
        'Block ' + get('block') + ' · AGC ' + get('agc') + ' · noise ' + get('noise') + ' · CW ' + get('cw'),
      )
  }
  return rows
})
const counters = [
  ['connect_attempts', 'Attempts'],
  ['collector_connections', 'Connections'],
  ['wifi_disconnects', 'Wi-Fi disconnects'],
  ['ethernet_link_downs', 'Ethernet link losses'],
  ['ip_losses', 'IP losses'],
  ['dns_failures', 'DNS'],
  ['tcp_failures', 'TCP'],
  ['tls_failures', 'TLS'],
  ['handshake_failures', 'Handshake'],
  ['read_failures', 'Read'],
  ['write_failures', 'Write'],
  ['ack_stalls', 'ACK stalls'],
  ['drops', 'Dropped records'],
]
const field = computed(() => fieldSummary(bins.value))
const coverage = computed(() => field.value.seconds > 0)
const seconds = (n) => {
  if (!Number.isFinite(n)) return '—'
  if (n >= 86400) return Math.floor(n / 86400) + 'd ' + Math.floor((n / 3600) % 24) + 'h'
  if (n >= 3600) return Math.floor(n / 3600) + 'h ' + Math.floor((n / 60) % 60) + 'm'
  if (n >= 60) return Math.floor(n / 60) + 'm ' + Math.floor(n % 60) + 's'
  return Math.floor(n) + 's'
}
const sessionText = (r) =>
  r.connected == null ? 'Session unknown' : r.connected > 0 ? 'Connected' : 'Disconnected'
const deliveryText = (r) => {
  const { age, status } = deliveryPoint(r, clock.value)
  if (age == null) return 'Observation age unknown'
  return status + ' · ' + seconds(age) + ' ago'
}
const uplinkAlarms = computed(() =>
  [...stations.value].filter(([, r]) => delivery(r, clock.value).alarm),
)
const loadText = (r) => format(bufferLoad(r) * 100, '%', 1)
const rows = [
  ['rf', 'Interference'],
  ['auth', 'Authenticity'],
  ['lamp', 'ATTENTION'],
  ['fix', 'GNSS fix'],
  ['pps', 'PPS'],
  ['connection', 'Session'],
  ['buffer', 'Buffer'],
]
const steps = computed(() => bins.value.map(classify))
const focus = computed(() => bins.value[cursor.value ?? bins.value.length - 1])
const recent = computed(() => incidents(bins.value))
const logTime = ref(0)
const logs = computed(() => securityLogs(active.value, bins.value))
const log = computed(() => logs.value.find((item) => item.at === logTime.value) || logs.value[0])
const logStatus = computed(() => {
  if (!log.value) return 'No log received in this window'
  if (log.value !== logs.value[0]) return 'Earlier snapshot'
  const age = clock.value - log.value.at
  return age >= -2 && age <= 90 && active.value.siglog_time === log.value.at
    ? 'Latest snapshot'
    : 'Last known log · no recent report'
})
const logDate = (seconds) => new Date(seconds * 1000).toISOString().slice(0, 19).replace('T', ' ')
const logTone = (transition) => ({ Started: 'warn', Triggered: 'warn', Stopped: 'ok' })[transition] || 'muted'
const day = ref(new Map())
const lastAuth = computed(() => {
  const latest = recent.value.find((e) => e.type === 'Authenticity')
  const at = latest && bins.value[latest.index].readings.last_auth_flag
  return Math.max(day.value.get(selected.value) || 0, at || latest?.end || 0)
})
function flags(bin) {
  const c = bin.counts
  const labels = []
  if (c['authenticity.signal_and_message']) labels.push('Signal and message flagged')
  if (c['authenticity.message_failed']) labels.push('Message authentication failed')
  if (c['authenticity.signal_suspect']) labels.push('Signal suspect')
  if (c['nav_status.signal_suspect']) labels.push('NAV-STATUS signal suspect')
  if (c['cause.authenticity']) labels.push('ATTENTION authenticity warning')
  return labels.join(' · ')
}
const reviewKey = () => 'navlisten.review.' + JSON.stringify([account.value, selected.value])
function markReviewed() {
  if (!lastAuth.value || !account.value) return
  try {
    localStorage.setItem(reviewKey(), String(lastAuth.value))
    reviewed.value = lastAuth.value
  } catch {
    reviewed.value = lastAuth.value
  }
}
const summary = computed(() => {
  const total = (key) => steps.value.reduce((n, b) => n + (b[key] || 0), 0)
  return { warnings: total('warnings'), reports: total('reports'), matches: total('matches') }
})
const auth = computed(() => authenticity(active.value, clock.value))
const rf = computed(() => interference(active.value, clock.value))
const binSeconds = computed(() => (minutes.value === 1440 ? 60 : 15))
const axisTime = (seconds) =>
  minutes.value === 1440
    ? new Date(seconds * 1000).toISOString().slice(5, 16).replace('T', ' ')
    : utcTime(seconds)
const hasPPS = computed(
  () => fresh(active.value.pps_time ?? active.value.lamp_time) && active.value.pps != null,
)
const lampText = (r) => (fresh(r.lamp_time) ? lampNames[r.lamp] || 'Unknown' : 'No lamp report')
const mode = (r) =>
  fresh(r.lamp_time) ? (r.displayed & 48 ? 'danger' : r.displayed ? 'warn' : 'ok') : 'muted'
const switchStation = (id) => {
  window.location.hash = 'interference/' + encodeURIComponent(id)
}
function clear() {
  bins.value = []
  logTime.value = 0
  stations.value = new Map()
  cursor.value = null
  updated.value = 0
  selected.value = ''
  day.value = new Map()
}
let timer, controller, clockTimer, refreshedAt
async function refresh(reset = false) {
  clearTimeout(timer)
  controller?.abort()
  if (reset) {
    clear()
    state.value = 'loading'
  }
  if (document.hidden) return
  controller = new AbortController()
  const signal = controller.signal
  const timeout = setTimeout(() => {
    if (controller?.signal === signal) controller.abort()
  }, 12000)
  try {
    const { id: user, now } = await session(signal)
    const started = performance.now()
    const [live, alerts] = await Promise.all([current(signal), dailyFlags(signal, now)])
    for (const [id, r] of live) {
      if (r.last_auth_flag > (alerts.get(id) || 0)) alerts.set(id, r.last_auth_flag)
    }
    const ids = [...new Set([...live.keys(), ...alerts.keys()])].sort((a, b) => a.localeCompare(b))
    const id =
      props.requested ||
      selected.value ||
      ids.find((x) => authenticity(live.get(x) || {}, now).flagged) ||
      ids.find((x) => alerts.has(x)) ||
      ids.find((x) => live.get(x)?.displayed) ||
      ids[0]
    const samples = id ? await history(id, minutes.value, signal, now) : []
    if (signal.aborted) return
    account.value = user
    stations.value = new Map(ids.map((x) => [x, live.get(x) || {}]))
    selected.value = id
    bins.value = samples
    if (logTime.value && !logs.value.some((item) => item.at === logTime.value)) logTime.value = 0
    day.value = alerts
    refreshedAt = started
    updated.value = now
    updateClock()
    try {
      reviewed.value = Number(localStorage.getItem(reviewKey())) || 0
    } catch {
      reviewed.value = 0
    }
    state.value = id ? 'ready' : 'empty'
  } catch (error) {
    if (controller?.signal !== signal) return
    clear()
    state.value = error.message === 'access' ? 'access' : 'error'
  } finally {
    clearTimeout(timeout)
    if (controller?.signal === signal && !document.hidden) timer = setTimeout(() => refresh(), 15000)
  }
}
function updateClock() {
  if (updated.value) clock.value = updated.value + (performance.now() - refreshedAt) / 1000
}
function visibility() {
  if (document.hidden) {
    clearTimeout(timer)
    controller?.abort()
    controller = null
    clear()
    state.value = 'loading'
  } else refresh(true)
}
watch([() => props.requested, minutes], () => refresh(true))
onMounted(() => {
  refresh(true)
  clockTimer = setInterval(updateClock, 1000)
  document.addEventListener('visibilitychange', visibility)
})
onBeforeUnmount(() => {
  clearTimeout(timer)
  clearInterval(clockTimer)
  controller?.abort()
  controller = null
  document.removeEventListener('visibilitychange', visibility)
})
function point(e) {
  const rect = e.currentTarget.getBoundingClientRect()
  cursor.value = Math.min(
    bins.value.length - 1,
    Math.max(0, Math.floor(((e.clientX - rect.left) * bins.value.length) / rect.width)),
  )
}
const traces = computed(() => {
  const base = rows.map(([key, label]) => {
    const colors = ['var(--gps)', 'var(--galileo)', 'var(--glonass)', 'var(--error)']
    const n = steps.value.length
    const lines = colors.map(() => [])
    steps.value.forEach((b, i) => {
      if (b[key] != null) lines[b[key]].push('M' + i + ' 0h1v1h-1Z')
    })
    return { label, lines: lines.map((v, i) => ({ d: v.join(''), color: colors[i] })), n }
  })
  for (const [hz, points] of centerRows(bins.value)) {
    const colors = ['var(--muted)', 'var(--galileo)', 'var(--glonass)']
    const lines = colors.map(() => [])
    for (const [i, m] of points) lines[m === 2 ? 1 : m === 8 ? 2 : 0].push('M' + i + ' 0h1v1h-1Z')
    base.push({
      label: (hz / 1e6).toFixed(3) + ' MHz',
      n: bins.value.length,
      lines: lines.map((v, i) => ({ d: v.join(''), color: colors[i] })),
    })
  }
  return base
})
</script>
<template>
  <section class="rf">
    <div class="rf-top"><a href="#observers">← Receivers</a><span>PRIVATE · OPERATOR VIEW</span></div>
    <div class="rf-head">
      <h1>Receiver diagnostics</h1>
      <div class="rf-links">
        <a
          :href="dashboard + (selected ? '?var-station=' + encodeURIComponent(selected) : '')"
          target="_blank"
          rel="noopener noreferrer"
          >Grafana ↗</a
        ><button type="button" class="button" @click="refresh()">Refresh</button>
      </div>
    </div>
    <div v-if="state !== 'ready'" class="rf-box" role="status">
      <h2>
        {{
          state === 'loading'
            ? 'Reading station reports…'
            : state === 'empty'
              ? 'No current station reports'
              : state === 'access'
                ? 'Operator access required'
                : 'Receiver history unavailable'
        }}
      </h2>
      <p v-if="state !== 'loading'">
        Use the operator network and
        <a href="/g/grafana/login" target="_blank" rel="noopener noreferrer">sign in to Grafana ↗</a>. Return
        here and refresh to read private measurements.
      </p>
    </div>
    <template v-else>
      <div v-if="uplinkAlarms.length" class="rf-alert" role="alert">
        <strong>Live observations delayed or interrupted</strong>
        <div v-for="[id, r] in uplinkAlarms" :key="id">
          {{ title(id) }} · {{ sessionText(r) }} · {{ deliveryText(r) }}
        </div>
      </div>
      <div class="rf-switch" aria-label="Choose receiver">
        <button
          v-for="[id, r] in stations"
          :key="id"
          type="button"
          :aria-pressed="selected === id"
          @click="switchStation(id)"
        >
          <span>{{ title(id) }}</span>
          <small :class="{ danger: r.connected === 0 }">{{ sessionText(r) }}</small>
          <small :class="{ danger: delivery(r, clock).stale }">{{ deliveryText(r) }}</small>
          <small v-if="r.network_time">{{ stationPath(r) }}</small
          ><small :class="mode(r)">● {{ lampText(r) }}{{ r.panel === 0 ? ' · virtual' : '' }}</small
          ><small v-if="authenticity(r, clock).flagged" class="danger">Authenticity warning now</small>
          <small v-else-if="day.has(id)" class="warn">Authenticity · last 24 h</small>
        </button>
      </div>
      <div class="rf-sub">
        <strong>{{ selected }}</strong
        ><span>Updated {{ utcTime(updated) }} UTC · 15 s refresh</span>
      </div>
      <div v-if="auth.flagged || lastAuth > reviewed" class="rf-alert" role="alert">
        <b v-if="auth.flagged">Current authenticity warning · {{ auth.sources }}</b>
        <template v-else>
          <b
            >Authenticity warning in the last 24 h ·
            {{ new Date(lastAuth * 1000).toISOString().slice(0, 19).replace('T', ' ') }} UTC</b
          ><button class="button" @click="markReviewed">Mark reviewed on this browser</button>
        </template>
        <span>A receiver indication alone does not establish spoofing.</span>
      </div>
      <div class="rf-cards">
        <article>
          <small>Interference</small>
          <strong :class="rf.tone">{{ rf.text }}</strong>
          <p>{{ rf.source }}</p>
        </article>
        <article>
          <small>ATTENTION {{ active.panel === 0 ? '· virtual' : '' }}</small
          ><strong :class="mode(active)">{{ lampText(active) }}</strong>
          <p>{{ hasLamp ? policyNames[active.policy] : 'Awaiting lamp telemetry' }}</p>
        </article>
        <article>
          <small>Authenticity</small><strong :class="{ danger: auth.flagged }">{{ auth.text }}</strong>
          <p v-if="auth.sources">{{ auth.sources }}</p>
          <p>
            {{
              lastAuth
                ? 'Last flag · ' + utcTime(lastAuth) + ' UTC'
                : auth.flagged || !auth.sources
                  ? 'Detector coverage unknown'
                  : 'No flags observed in 24 h'
            }}
          </p>
        </article>
        <article>
          <small>Navigation</small
          ><strong
            >{{
              fresh(active.fix_time) && active.fix != null ? (active.fix ? 'Fix' : 'No fix') : 'Unknown'
            }}
            · {{ hasPPS ? (active.pps ? 'PPS' : 'No PPS') : 'PPS unknown' }}</strong
          >
          <p v-if="fresh(active.fix_time)">
            {{ active.satellites }} satellites · {{ format(active.accuracy_m, ' m', 2) }} horizontal accuracy
          </p>
        </article>
      </div>
      <div v-if="hasLamp" class="rf-causes">
        <span
          >Active <b>{{ causes(active.active) }}</b></span
        ><span
          >Held <b>{{ causes(active.displayed & ~active.active) }}</b></span
        >
        <span v-if="active.period_ms"
          >Learned period <b>{{ format(active.period_ms / 1000, ' s', 2) }}</b> ·
          {{ active.crossings }} crossings · signature {{ active.signature }}</span
        >
      </div>
      <DeliveryPanel :active="active" :bins="bins" :now="clock">
          <div class="rf-window">
            <button
              v-for="[n, t] in [
                [5, '5m'],
                [30, '30m'],
                [120, '2h'],
                [1440, '24h'],
              ]"
              :key="n"
              :aria-pressed="n === minutes"
              @click="minutes = n"
            >
              {{ t }}
            </button>
          </div>
      </DeliveryPanel>
      <div class="rf-box">
        <div class="rf-head">
          <h2>Signal and connection history</h2>
        </div>
        <div class="rf-observed" v-if="coverage">
          <div>
            <small>Warning or worse</small><strong>{{ seconds(field.affected) }}</strong>
            <span
              >{{ format((100 * field.affected) / field.seconds, '%', 1) }} of
              {{ seconds(field.seconds) }} sampled</span
            >
          </div>
          <div
            v-for="[key, label] in [
              ['canceled', 'Canceled only'],
              ['warning', 'Warning'],
              ['unmitigated', 'Unmitigated'],
              ['critical', 'Critical'],
            ]"
            :key="key"
          >
            <small>{{ label }}</small
            ><strong>{{ seconds(field.totals['observed_second.' + key]) }}</strong>
          </div>
          <div>
            <small>State changes</small><strong>{{ field.changes ?? '—' }}</strong
            ><span>Includes recovery</span>
          </div>
        </div>
        <p v-if="coverage">
          One highest indication per sampled UTC second. Gaps and unsampled seconds are excluded.
        </p>
        <p>
          {{
            summary.reports
              ? summary.warnings +
                ' of ' +
                summary.reports +
                ' RF reports with an indication, including cancellation'
              : 'No comparable RF reports'
          }}
          · {{ summary.matches }} matched lamp samples · {{ binSeconds }} s intervals
        </p>
        <div class="rf-chart">
          <div class="rf-labels">
            <span v-for="row in traces" :key="row.label">{{ row.label }}</span>
          </div>
          <div class="rf-track" @pointermove="point" @pointerdown="point" @pointerleave="cursor = null">
            <svg
              v-for="row in traces"
              :key="row.label"
              :viewBox="'0 0 ' + row.n + ' 1'"
              preserveAspectRatio="none"
              :aria-label="row.label"
              role="img"
            >
              <path v-for="line in row.lines" :key="line.color" :d="line.d" :fill="line.color" />
              <rect v-if="cursor != null" :x="cursor" width="1" height="1" fill="var(--text)" />
            </svg>
          </div>
        </div>
        <div v-if="focus" class="rf-sub">
          <span>{{ axisTime(bins[0].at - binSeconds) }}</span
          ><span>UTC</span><span>{{ axisTime(bins.at(-1).at) }}</span>
        </div>
        <input
          v-if="bins.length"
          type="range"
          aria-label="Inspect history interval"
          :value="cursor ?? bins.length - 1"
          min="0"
          :max="bins.length - 1"
          @input="cursor = Number($event.target.value)"
        />
        <div class="rf-key">
          <span class="ok">● No indication / present</span><span class="blue">● Canceled</span
          ><span class="warn">● Warning / missing pulse or fix / buffer ≥75%</span
          ><span class="danger">● Critical / authenticity / flashing / disconnected / buffer ≥95%</span
          ><span>Gray · no data or absent band</span>
        </div>
        <p v-if="focus" class="rf-detail">
          {{ utcTime(focus.at) }} UTC · {{ classify(focus).warnings ?? '—' }} flagged RF reports ·
          {{ flags(focus) || (classify(focus).signal ?? '—') + ' authenticity flags' }} ·
          {{ focus.readings.satellites ?? '—' }} satellites ·
          {{ format(focus.readings.accuracy_m, ' m', 2) }} <br />{{ sessionText(focus.readings) }} ·
          {{ stationPath(focus.readings) }} · Buffer {{ loadText(focus.readings) }}
        </p>
      </div>
      <section class="rf-box" aria-labelledby="field-title">
        <div class="rf-head">
          <h2 id="field-title">Network and outage buffer</h2>
          <b :class="active.connected == null ? 'muted' : active.connected ? 'ok' : 'danger'">{{
            sessionText(active)
          }}</b>
        </div>
        <p v-if="!active.network_time && !active.buffer_time">
          No recent board diagnostics. Inspect earlier reports on the timeline.
        </p>
        <template v-else>
          <div class="rf-observed">
            <div v-if="active.reset_code != null">
              <small>ESP32 reset reason</small>
              <strong>{{ resetReason(active.reset_code) }} ({{ active.reset_code }})</strong>
              <span>Uptime at last board report {{ seconds(active.boot_uptime_s) }}</span>
              <span v-if="active.fault_streak != null">Consecutive fault resets {{ active.fault_streak }}</span>
              <span v-else>Boot journal unavailable</span>
            </div>
            <div v-if="active.network_time">
              <small>Last reported path</small><strong>{{ stationPath(active) }}</strong>
              <span
                >{{ utcTime(active.network_time) }} UTC · uptime {{ seconds(active.network_uptime_s) }}</span
              >
              <span v-if="active.wifi_associated != null"
                >Wi-Fi {{ active.wifi_associated ? 'associated' : 'disconnected' }} ·
                {{ active.wifi_ip ? 'IP assigned' : 'no IP' }}</span
              >
              <span v-if="active.wifi_reason != null">Last disconnect code {{ active.wifi_reason }}</span>
              <span v-if="active.via_tunnel">Collector reached via tunnel</span>
            </div>
            <div v-if="active.network_time">
              <small>Last connection duration</small><strong>{{ format(active.connect_ms, ' ms') }}</strong>
              <span>Longest ACK gap {{ format(active.max_ack_gap_ms / 1000, ' s', 1) }}</span>
              <span>Queue peak {{ active.queue_peak }} records</span>
              <span v-if="active.peak_fraction != null"
                >Peak load {{ format(active.peak_fraction * 100, '%', 1) }}</span
              >
            </div>
            <div v-if="active.buffer_time">
              <small>Last buffer sample · {{ utcTime(active.buffer_time) }} UTC</small>
              <strong
                >{{ format(active.buffer_fraction * 100, '%', 1) }} of
                {{ format(active.buffer_capacity / 1048576, ' MiB', 2) }}</strong
              >
              <meter
                min="0"
                max="1"
                low=".75"
                high=".95"
                optimum="0"
                :value="active.buffer_fraction"
                aria-label="Buffer bytes used"
              ></meter>
              <span
                >{{ active.buffer_records }} queued ·
                {{ active.buffer_psram ? 'PSRAM' : 'internal RAM' }}</span
              >
              <span :class="{ danger: active.buffer_drops }"
                >{{ active.buffer_drops }} records dropped since boot</span
              >
            </div>
            <div v-if="active.reserve_s != null">
              <small>Estimated outage reserve</small><strong>{{ seconds(active.reserve_s) }}</strong>
              <span>{{ format(active.ingress_bps, ' B/s') }} at last check-in</span>
              <span>Limited by bytes or record slots</span>
            </div>
          </div>
          <div v-if="active.network_time" class="rf-counters">
            <div v-for="[key, label] in counters" :key="key">
              <span>{{ label }}</span>
              <b
                :class="{
                  warn:
                    field.totals['network.' + key] &&
                    !['collector_connections', 'connect_attempts'].includes(key),
                }"
              >
                {{ field.totals['network.' + key] ?? '—' }} <small>/ {{ active['net_' + key] ?? '—' }}</small>
              </b>
            </div>
          </div>
          <p>
            Counts show changes received in this window / total since board boot. During outages the board
            keeps counting. Changes appear after it reconnects. The session row comes directly from the
            collector.
          </p>
          <p>
            AP codes identify a shared Wi-Fi radio. Network and buffer samples normally arrive at least every
            five minutes. A dash means no comparable data.
          </p>
        </template>
      </section>
      <section class="rf-box rf-log" aria-labelledby="rf-log-title">
        <div class="rf-head">
          <h2 id="rf-log-title">Receiver security history</h2>
          <select v-if="logs.length > 1" v-model="logTime" aria-label="Security log snapshot">
            <option :value="0">Latest log</option>
            <option v-for="item in logs.slice(1)" :key="item.at" :value="item.at">
              {{ logDate(item.at) }} UTC · {{ item.count }} {{ item.count === 1 ? 'event' : 'events' }}
            </option>
          </select>
          <small v-else>UBX-SEC-SIGLOG</small>
        </div>
        <p v-if="!log">No SEC-SIGLOG report in this window. This receiver or feeder may not supply one.</p>
        <template v-else>
          <div class="rf-sub">
            <span>{{ logStatus }} · {{ logDate(log.at) }} UTC</span>
            <span>{{ log.count }} of 16 entries</span>
          </div>
          <p v-if="!log.complete" class="warn">Incomplete snapshot. Some entries are unavailable.</p>
          <p v-else-if="!log.count" class="rf-detail">No events in this log.</p>
          <table v-if="log.rows.length" aria-label="Receiver security events">
            <thead>
              <tr>
                <th>Estimated UTC</th>
                <th>Detection</th>
                <th>Transition</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="event in log.rows" :key="event.slot">
                <td>{{ event.time === -1 ? 'Over 45 days old' : logDate(event.time) }}</td>
                <td>{{ event.detection }}</td>
                <td :class="logTone(event.transition)">{{ event.transition }}</td>
              </tr>
            </tbody>
          </table>
          <p>
            The receiver keeps its last 16 events until restart. Event times are estimated from the reported
            ages. Earlier versions follow the signal history window.
          </p>
        </template>
      </section>
      <div class="rf-bottom">
        <div class="rf-box">
          <h2>Reported bands</h2>
          <p v-if="!bands.length">
            {{
              fresh(active.rf_time) || fresh(active.security_time)
                ? 'No current band flags.'
                : 'No recent frequency report.'
            }}
          </p>
          <div v-for="(b, i) in bands" :key="i" class="rf-band">
            <div>
              <b>{{ format(b.hz / 1e6, ' MHz', 3) }}</b
              ><small>{{ b.path }} · {{ format(b.width, ' kHz') }} · {{ format(b.power, ' dBm') }}</small>
            </div>
            <span :class="b.mode === 'Canceled' ? 'blue' : 'warn'">{{ b.mode }}</span>
          </div>
          <p v-if="active.band_count > 16">Showing the first 16 of {{ active.band_count }} bands.</p>
          <p>
            Centers come from the receiver. A dash means unavailable. Canceled means the receiver applied
            mitigation.
          </p>
          <details v-if="paths.length">
            <summary>Front ends &amp; gain</summary>
            <p v-for="path in paths" :key="path">{{ path }}</p>
          </details>
        </div>
        <div class="rf-box">
          <h2>Recent indications</h2>
          <p v-if="!recent.length">No indications in comparable samples.</p>
          <div v-for="e in recent.slice(0, 8)" :key="e.type + e.start" class="rf-band">
            <span>{{ e.type }}</span
            ><small>{{ utcTime(e.start) }}{{ e.start === e.end ? '' : ' – ' + utcTime(e.end) }} UTC</small>
          </div>
          <p>
            Times mark interval ends. The timeline shows reported centers, up to eight by frequency of
            observation. A receiver flag alone cannot identify a transmitter.
          </p>
        </div>
      </div>
    </template>
  </section>
</template>
<style scoped>
.rf {
  padding: 28px 0 48px;
  font-size: 14px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.rf-top,
.rf-head,
.rf-sub,
.rf-band,
.rf-alert,
.rf-links,
.rf-key,
.rf-causes,
.rf-window {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}
.rf-top,
.rf-sub,
.rf-key,
.rf p,
.rf small,
.rf details {
  font-size: 12px;
  color: var(--muted);
}
.rf-top,
.rf-head,
.rf-sub,
.rf-band,
.rf-alert {
  justify-content: space-between;
}
.rf-top {
  font: 11px var(--mono);
  letter-spacing: 0.06em;
}
.rf h1 {
  letter-spacing: -0.04em;
  font-size: clamp(30px, 4vw, 44px);
  line-height: 1.25;
  margin: 12px 0;
}
.rf h2 {
  font-size: 17px;
  letter-spacing: -0.02em;
  font-weight: 600;
  margin: 0;
}
.rf a,
.rf summary {
  color: var(--accent-hover);
  cursor: pointer;
}
.rf-switch,
.rf-cards,
.rf-bottom {
  display: grid;
  gap: 12px;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 215px), 1fr));
}
.rf button {
  cursor: pointer;
  color: var(--text);
  font: inherit;
}
.rf-switch button,
.rf-window button,
.rf-box,
.rf-cards article,
.rf-alert {
  border: 1px solid var(--line);
  background: var(--surface);
  border-radius: 10px;
  padding: 16px;
}
.rf-switch button {
  display: flex;
  text-align: left;
  flex-direction: column;
  gap: 5px;
  padding: 12px 16px;
}
.rf-window {
  gap: 4px;
}
.rf-window button {
  border-radius: 6px;
  padding: 5px 12px;
  font: 12px var(--mono);
}
.rf button[aria-pressed='true'] {
  border-color: var(--accent);
  background: var(--accent-wash);
}
.rf button:hover {
  border-color: var(--accent-hover);
}
.rf-sub {
  margin: 14px 0;
  font: 12px var(--mono);
}
.rf-cards strong {
  display: block;
  font-size: 21px;
  font-weight: 600;
  margin: 5px 0;
  letter-spacing: -0.025em;
}
.rf-cards small {
  letter-spacing: 0.05em;
  text-transform: uppercase;
  font-size: 11px;
}
.rf-causes {
  padding: 14px 2px 0;
  gap: 8px 22px;
  color: var(--muted);
  font-size: 13px;
}
.rf-causes b {
  margin-left: 8px;
  color: var(--text);
  font-weight: 500;
}
.rf-box {
  padding: 20px;
  margin-top: 16px;
}
.rf-box p,
.rf-box details {
  margin: 10px 0 0;
}
.rf-log select {
  max-width: 100%;
  padding: 6px 10px;
  border: 1px solid var(--line);
  border-radius: 6px;
  color: var(--text);
  background: var(--surface);
  font: 12px var(--mono);
}
.rf-log table {
  table-layout: fixed;
  width: 100%;
  border-collapse: collapse;
}
.rf-log th,
.rf-log td {
  padding: 9px 6px 9px 0;
  text-align: left;
  border-bottom: 1px solid var(--soft-line);
  white-space: normal;
  font-size: 13px;
}
.rf-log th {
  font-weight: 500;
  color: var(--muted);
}
.rf-log td:first-child {
  font: 12px/1.6 var(--mono);
}
.rf-band {
  padding: 12px 0;
  border-bottom: 1px solid var(--soft-line);
  font: 13px var(--mono);
}
.rf-band small {
  display: block;
  margin-top: 4px;
}
.rf-alert {
  border-color: var(--error);
  margin: 12px 0;
}
.rf-observed,
.rf-counters {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 155px), 1fr));
  gap: 12px;
  margin-top: 16px;
}
.rf-observed > div,
.rf-counters > div {
  display: flex;
  flex-direction: column;
  gap: 5px;
  color: var(--muted);
  font-size: 12px;
  padding: 12px;
  border: 1px solid var(--line);
  border-radius: 8px;
  overflow-wrap: anywhere;
}
.rf-observed strong,
.rf-counters b {
  font-size: 16px;
  color: var(--text);
  font-variant-numeric: tabular-nums;
}
.rf-counters > div {
  border: none;
  border-top: 1px solid var(--line);
  border-radius: 0;
  padding: 8px 0;
}
.rf-observed meter {
  width: 100%;
}
.rf-chart {
  display: grid;
  grid-template-columns: auto 1fr;
  gap: 16px;
  margin-top: 18px;
}
.rf-track,
.rf-labels {
  display: grid;
  gap: 5px;
  font: 12px/20px var(--mono);
}
.rf-track {
  cursor: crosshair;
  touch-action: pan-y;
}
.rf-track svg {
  width: 100%;
  height: 20px;
  background: var(--line);
  border-radius: 3px;
  shape-rendering: crispEdges;
}
.rf input {
  display: block;
  width: 100%;
  margin: 12px 0;
  accent-color: var(--accent);
}
.rf .ok {
  color: var(--gps);
}
.rf .warn {
  color: var(--glonass);
}
.rf .danger,
.rf-alert b {
  color: var(--error);
}
.rf .blue {
  color: var(--galileo);
}
.rf .rf-detail {
  color: var(--text);
  font-family: var(--mono);
}
@media (max-width: 620px) {
  .rf-box {
    padding: 12px;
  }
  .rf-switch {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 7px;
  }
  .rf-switch button {
    padding: 8px;
  }
  .rf-cards {
    grid-template-columns: 1fr 1fr;
    gap: 7px;
  }
  .rf-cards article {
    padding: 10px;
  }
  .rf-cards strong {
    font-size: 16px;
  }
  .rf-chart {
    gap: 8px;
  }
  .rf-labels {
    font-size: 10px;
  }
}
</style>
