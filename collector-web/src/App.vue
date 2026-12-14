<script setup>
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import ReceiverInterference from './components/ReceiverInterference.vue'
import CoverageMap from './components/CoverageMap.vue'
import HighAccuracyService from './components/HighAccuracyService.vue'
import QzssL1s from './components/QzssL1s.vue'
import StationSensors from './components/StationSensors.vue'
import { LOCALE_LABELS, SUPPORTED_LOCALES } from './i18n/localeLabels.js'
import {
  SYSTEMS,
  GPS_L5_SERVICE_STATUS,
  capabilityName,
  count,
  duration,
  framesPerMinute,
  groupSatellites,
  hasService,
  health,
  isNumber,
  l1sService,
  signalHealth,
  signalName,
  skyView,
  stamp,
  systemFor,
  utc,
  validateEnvelope,
} from './model.js'
import { pagePath } from './siteRoutes.js'

const props = defineProps({
  locale: { type: String, default: 'en' },
  page: { type: String, default: 'overview' },
})

const { t } = useI18n()
const FEED_KEYS = ['global', 'svs', 'observers']
// The High Accuracy Service and QZSS L1S each have their own section and their
// own absence: no service received is not a failed update, so they stay out of
// the page's status line.
const SECTION_FEED_KEYS = [...FEED_KEYS, 'has', 'l1s']
const FEED_LABEL_KEYS = { global: 'status.overview', svs: 'status.satellites', observers: 'status.receivers' }
const FEED_NOTE_KEYS = { svs: 'satellite.feed_note', observers: 'receiver.feed_note', has: 'has.feed_note', l1s: 'l1s.feed_note' }
const PAGE_SIZE = 12
const TRUST_LABEL_KEYS = new Map([['trusted', 'receiver.trust_locked'], ['open', 'receiver.trust_unlocked'], ['test', 'receiver.trust_test']])

const feeds = reactive(Object.fromEntries(
  SECTION_FEED_KEYS.map((key) => [key, { data: null, error: false, time: 0, age: 0, received: 0 }]),
))
const opened = reactive(new Set())
const receiverOpened = reactive(new Set())
const receiverNumbers = new Map()
const constellation = ref('all')
const healthFilter = ref('all')
const query = ref('')
const page = ref(0)
const busy = ref(false)
const paused = ref(false)
const theme = ref('dark')
const tick = ref(0)
const coverageActivity = ref([])
let refreshTimer
let ageTimer

const localeLinks = SUPPORTED_LOCALES.map((locale) => ({
  code: locale,
  label: LOCALE_LABELS[locale],
  href: pagePath(locale, props.page),
}))
const homeHref = computed(() => pagePath(props.locale))
const sectionHref = (section) => props.page === 'map' ? `${pagePath(props.locale)}#${section}` : `#${section}`
const currentLocaleLabel = computed(() => LOCALE_LABELS[props.locale] || LOCALE_LABELS.en)
const regionNames = computed(() => new Intl.DisplayNames([props.locale], { type: 'region', fallback: 'none' }))
// An E6 row is named for what its satellite is sending, which the has feed
// knows for the satellites heard in the last five minutes.
const hasRelays = computed(() => hasService(feeds.has.data, elapsed(feeds.has))?.relays || [])
// An L1S row is named the same way, from the l1s feed.
const l1sRelays = computed(() => l1sService(feeds.l1s.data, elapsed(feeds.l1s))?.relays || [])
const satellites = computed(() => groupSatellites(feeds.svs.data, hasRelays.value, l1sRelays.value))
const presentSystems = computed(() => {
  const ids = new Set(satellites.value.map((satellite) => satellite.id))
  return SYSTEMS.filter((system) => ids.has(system.id))
})
const flaggedCount = computed(() => satellites.value.filter((satellite) => satellite.healthKinds.includes('flagged')).length)
const preoperationalCount = computed(() => satellites.value.filter((satellite) => satellite.healthKinds.includes('preoperational')).length)
const galileoEOMCount = computed(() => satellites.value.filter((satellite) => satellite.healthKinds.includes('galileoeom')).length)
const hasGPSL5Context = computed(() => satellites.value.some((satellite) => satellite.signals.some((signal) => signalHealth(signal).preOperational)))
const hasReceptionOnlyContext = computed(() => satellites.value.some((satellite) => satellite.healthKinds.includes('receptiononly')))
const serviceSignalContext = (service) => satellites.value.some((satellite) => satellite.signals.some((signal) => signalHealth(signal).service === service))
const hasServiceSignalContext = computed(() => serviceSignalContext('has'))
const hasL1SSignalContext = computed(() => serviceSignalContext('l1s'))
const hasGalileoEOMContext = computed(() => satellites.value.some((satellite) => satellite.signals.some((signal) => signalHealth(signal).galileoEOM)))
const hasOSNMAContext = computed(() => satellites.value.some((satellite) => satellite.signals.some((signal) => typeof signal.osnma_data_status === 'string' && signal.osnma_data_status)))
const activeSystems = computed(() => {
  return coverageActivity.value.map((activity) => ({
    ...SYSTEMS.find((system) => system.id === activity.id),
    ...activity,
  }))
})
const mixNote = computed(() => t(activeSystems.value.length ? 'hero.coverage_note' : 'hero.coverage_waiting'))
const filteredSatellites = computed(() => {
  const search = query.value.trim().toLowerCase()
  return satellites.value.filter((satellite) => (
    (constellation.value === 'all' || satellite.id === Number(constellation.value))
    && (healthFilter.value === 'all' || satellite.healthKinds.includes(healthFilter.value))
    && `${satellite.name} ${systemFor(satellite.id).name}`.toLowerCase().includes(search)
  ))
})
const pageCount = computed(() => Math.max(1, Math.ceil(filteredSatellites.value.length / PAGE_SIZE)))
const pageStart = computed(() => page.value * PAGE_SIZE)
const visibleSatellites = computed(() => filteredSatellites.value.slice(pageStart.value, pageStart.value + PAGE_SIZE))
const resultCount = computed(() => {
  if (!filteredSatellites.value.length) return t('satellite.none_shown')
  if (filteredSatellites.value.length === 1) return t('satellite.shown_one')
  return t('satellite.shown', {
    start: pageStart.value + 1,
    end: Math.min(pageStart.value + PAGE_SIZE, filteredSatellites.value.length),
    count: filteredSatellites.value.length,
  })
})
const satelliteEmpty = computed(() => {
  if (!feeds.svs.data) return feeds.svs.error ? t('satellite.unavailable') : t('satellite.loading')
  return satellites.value.length ? t('satellite.no_match') : t('satellite.no_observations')
})

watch([filteredSatellites, pageCount], () => {
  page.value = Math.max(0, Math.min(page.value, pageCount.value - 1))
})
watch([constellation, healthFilter, query], () => { page.value = 0 })
watch(presentSystems, (systems) => {
  if (constellation.value !== 'all' && !systems.some((system) => system.id === Number(constellation.value))) {
    constellation.value = 'all'
  }
})

function elapsed(feed) {
  void tick.value
  return feed.data ? feed.age + (Date.now() - feed.received) / 1000 : 0
}

function ageValue(seconds, feedName) {
  return isNumber(seconds) && seconds >= 0 ? seconds + elapsed(feeds[feedName]) : null
}

function ageText(seconds, feedName) {
  const value = ageValue(seconds, feedName)
  return value === null ? t('satellite.unknown') : duration(value)
}

function ageClass(seconds, feedName) {
  const value = ageValue(seconds, feedName)
  return { 'is-old': value !== null && value > 300 }
}

function ageTitle(seconds, feedName) {
  const value = ageValue(seconds, feedName)
  return value !== null && value > 300 ? t('satellite.old_title') : t('satellite.age_title')
}

function toneClass(system) {
  return `tone-${system.key}`
}

function signalAccuracy(signal) {
  if (signal.gnssid === 2 && signal.galileo_sis_status === 'extended_operations' && signal.acc_index === 125) {
    return t('satellite.eom_accuracy')
  }
  if (signal.gnssid === 2 && signal.acc_index === 255) return t('satellite.no_accuracy_prediction')
  if (signal.gnssid === 2 && isNumber(signal.acc_index) && signal.acc_index >= 126 && signal.acc_index <= 254) {
    return t('satellite.reserved_sisa', { index: signal.acc_index })
  }
  return signal.sisa_valid === true && isNumber(signal.sisa_m)
    ? `${signal.sisa_m.toFixed(2)} m`
    : t('satellite.not_reported')
}

function galileoSHSText(value) {
  return t({ 0: 'satellite.shs_ok', 1: 'satellite.shs_out_of_service', 2: 'satellite.shs_eom', 3: 'satellite.shs_test' }[value] || 'satellite.unknown')
}

function galileoDVSText(value) {
  return t(value === 0 ? 'satellite.dvs_valid' : value === 1 ? 'satellite.dvs_wwg' : 'satellite.unknown')
}

function galileoSISStatusText(status) {
  return t({
    healthy: 'health.ok',
    marginal: 'health.marginal',
    unhealthy: 'health.unhealthy',
    extended_operations: 'health.extended_operations',
    inconsistent: 'health.inconsistent_status',
  }[status] || 'satellite.unknown')
}

function osnmaText(status) {
  return t({
    distributing: 'satellite.osnma_distributing',
    not_distributing: 'satellite.osnma_not_distributing',
    stale: 'satellite.osnma_stale',
  }[status] || 'satellite.unknown')
}

function displaySignalName(signal) {
  const name = signalName(signal)
  return name === `Signal ${signal.sigid}` ? t('satellite.signal_name', { id: signal.sigid }) : name
}

function healthText(info) {
  const keys = {
    'Do not use': 'health.do_not_use',
    'Not OK': 'health.not_ok',
    Warning: 'health.warning',
    OK: 'health.ok',
    'Partly known': 'health.partly_known',
    'Pre-operational': 'health.preoperational',
    'Reception only': 'health.reception_only',
    'Extended operations': 'health.extended_operations',
    Marginal: 'health.marginal',
    'Working without guarantee': 'health.working_without_guarantee',
    'No accuracy prediction': 'health.no_accuracy_prediction',
    Unhealthy: 'health.unhealthy',
    'Dummy navigation': 'health.dummy_navigation',
    'Out of service': 'health.out_of_service',
    'In test': 'health.in_test',
    'Inconsistent status': 'health.inconsistent_status',
    'Alert page observed': 'health.alert_page_observed',
    'Not decoded': 'health.not_decoded',
    'Relaying HAS': 'health.has_relaying',
    'HAS in test': 'health.has_test',
    'HAS do not use': 'health.has_do_not_use',
    'Dummy pages': 'health.has_dummy',
    'HAS signal': 'health.has_signal',
    'Relaying L1S': 'health.l1s_relaying',
    'L1S in test': 'health.l1s_test',
    'L1S signal': 'health.l1s_signal',
  }
  return t(keys[info.name] || 'satellite.unknown')
}

// The detail card's raw value. E6 has none: no Galileo message carries its
// health. Nor has L1S: none of its messages is a health of the signal itself.
function rawHealthText(signal) {
  const service = signalHealth(signal).service
  if (service === 'has') return t('satellite.no_health_on_e6')
  if (service === 'l1s') return t('satellite.no_health_on_l1s')
  return healthText(health([signal]))
}

function hasStatusText(status) {
  return t({ operational: 'has.status_operational', test: 'has.status_test', do_not_use: 'has.status_do_not_use' }[status] || 'has.status_reserved')
}

function orbitReference(signal) {
  if (!isNumber(signal.eph_age_m)) return t('satellite.not_reported')
  const key = signal.eph_age_m < 0 ? 'satellite.minutes_ahead' : 'satellite.minutes_ago'
  return t(key, { minutes: Math.abs(signal.eph_age_m).toFixed(1) })
}

const observers = computed(() => (feeds.observers.data?.observers || [])
  .filter((observer) => observer && typeof observer.id === 'string')
  .map((observer) => {
    if (!receiverNumbers.has(observer.id)) receiverNumbers.set(observer.id, receiverNumbers.size + 1)
    const number = String(receiverNumbers.get(observer.id)).padStart(2, '0')
    const capabilities = Array.isArray(observer.capabilities)
      ? observer.capabilities.filter((capability) => capability && isNumber(capability.gnss) && isNumber(capability.sig))
      : []
    const times = [observer.last_seen, ...capabilities.map((capability) => capability.last_seen)]
      .filter((time) => isNumber(time) && time > 0)
    const firstSeen = capabilities.map((capability) => capability.first_seen)
      .filter((time) => isNumber(time) && time > 0)
    return {
      ...observer,
      number,
      publicLabel: [observer.receiver_model, /^[A-Z]{2}$/.test(observer.country_code || '') && regionNames.value.of(observer.country_code)].filter(Boolean).join(' · '),
      locationLabel: ['surveyed', 'derived'].includes(observer.position_source) && isNumber(observer.lat_deg) && isNumber(observer.lon_deg)
        ? t('receiver.location_' + observer.position_source, {
          latitude: observer.position_precision_deg === 0.1 ? observer.lat_deg.toFixed(1) : String(observer.lat_deg),
          longitude: observer.position_precision_deg === 0.1 ? observer.lon_deg.toFixed(1) : String(observer.lon_deg),
        }) : '',
      // Firmware, lock state and uptime share one line; each appears only when the feed carries it.
      clientStatus: [
        observer.firmware_version && t('receiver.firmware', { version: observer.firmware_version }),
        observer.hardware_trust && t(TRUST_LABEL_KEYS.get(observer.hardware_trust) || 'receiver.trust_unverified'),
        isNumber(observer.uptime_s) && t('receiver.uptime', { duration: duration(observer.uptime_s) }),
      ].filter(Boolean),
      capabilities,
      lastSeen: times.length ? Math.max(...times) : null,
      firstSeen: firstSeen.length ? Math.min(...firstSeen) : null,
      sky: skyView(observer),
      systems: [...new Set(capabilities.map((capability) => capability.gnss))].map(systemFor),
    }
  }))

const observerTotal = computed(() => (
  feeds.observers.data ? t('receiver.listed', { count: observers.value.length }) : t('receiver.unavailable')
))

function observerStatus(observer) {
  const age = observer.lastSeen && feeds.observers.data
    ? Math.max(0, feeds.observers.time / 1000 - observer.lastSeen) + elapsed(feeds.observers)
    : null
  if (observer.disabled === true) return { tone: '', text: t('receiver.disabled') }
  if (age === null) return { tone: '', text: t('receiver.time_unavailable') }
  return age <= 300
    ? { tone: 'ok', text: t('receiver.receiving', { duration: duration(age) }) }
    : { tone: 'warning', text: t('receiver.last_heard', { duration: duration(age) }) }
}

// The peak covers a day once the collector has watched the receiver that long, and
// says how long it has watched until then. Nothing is claimed for the first minute.
function peakText(sky) {
  if (sky.window < 60) return ''
  return sky.day
    ? t('receiver.peak_day', { count: sky.peak })
    : t('receiver.peak_since', { count: sky.peak, duration: duration(sky.window) })
}

function capabilityRate(capability) {
  const rate = framesPerMinute(capability, feeds.observers.time / 1000)
  return rate === null ? '—' : rate.toFixed(rate < 10 ? 1 : 0)
}

function displayCapabilityName(capability) {
  const name = capabilityName(capability)
  return name === `Signal ${capability.sig}` ? t('satellite.signal_name', { id: capability.sig }) : name
}

function capabilityAge(capability) {
  if (!isNumber(capability.last_seen) || capability.last_seen <= 0) return null
  return Math.max(0, feeds.observers.time / 1000 - capability.last_seen)
}

function feedNote(key) {
  const feed = feeds[key]
  const parts = []
  if (feed.error) parts.push(t('satellite.update_unavailable'))
  if (feed.data) parts.push(t('satellite.snapshot', { time: stamp(feed.time) }))
  parts.push(t(FEED_NOTE_KEYS[key]))
  return parts.join(' ')
}

function feedNoteTone(key) {
  const feed = feeds[key]
  return feed.error || (feed.data && elapsed(feed) > 120) ? 'warning' : ''
}

const statusView = computed(() => {
  void tick.value
  const failed = FEED_KEYS.filter((key) => feeds[key].error)
  const stale = FEED_KEYS.filter((key) => feeds[key].data && elapsed(feeds[key]) > 120)
  const seen = feeds.global.data?.last_seen
  const age = isNumber(seen) && seen > 0
    ? Math.max(0, feeds.global.time / 1000 - seen) + elapsed(feeds.global)
    : null
  let text = t('status.waiting')
  let tone = ''
  if (feeds.global.data && age !== null) {
    text = age <= 300 ? t('status.receiving') : t('status.no_recent')
    tone = age <= 300 ? 'ok' : 'warning'
  }
  if (paused.value) {
    text = t('status.paused')
    tone = ''
  } else if (failed.length) {
    text = failed.length === FEED_KEYS.length ? t('status.unavailable') : t('status.partial')
    tone = 'warning'
  } else if (stale.length) {
    text = t('status.stale')
    tone = 'warning'
  }
  const messages = []
  if (failed.length) messages.push(t('status.failed', { feeds: failed.map((key) => t(FEED_LABEL_KEYS[key])).join(', ') }))
  if (stale.length) messages.push(t('status.stale_feeds', { feeds: stale.map((key) => t(FEED_LABEL_KEYS[key])).join(', ') }))
  if (messages.length) messages.push(paused.value ? t('status.resume_retry') : t('status.automatic_retry'))
  return { text, tone, age, seen, notice: messages.join(' ') }
})

const updatedText = computed(() => {
  if (!feeds.global.data) return t('status.automatic_updates')
  return t(paused.value ? 'status.snapshot_paused' : 'status.snapshot_refresh', { time: utc(feeds.global.time) })
})
const lastObservation = computed(() => statusView.value.age === null ? '—' : duration(statusView.value.age))
const lastObservationNote = computed(() => statusView.value.age === null
  ? t('metrics.none_reported')
  : t('metrics.receipt_time', { time: utc(statusView.value.seen * 1000) }))

function toggleSatellite(key) {
  opened.has(key) ? opened.delete(key) : opened.add(key)
}

function updateCoverageActivity(activity) {
  coverageActivity.value = Array.isArray(activity) ? activity : []
}

function setReceiverOpen(number, event) {
  event.target.open ? receiverOpened.add(number) : receiverOpened.delete(number)
}

async function selectHealth(kind) {
  constellation.value = 'all'
  query.value = ''
  healthFilter.value = kind
  await nextTick()
  document.getElementById('health-filter')?.focus({ preventScroll: true })
  document.getElementById('satellites')?.scrollIntoView({ block: 'start' })
}

function applyTheme(nextTheme) {
  theme.value = nextTheme === 'light' ? 'light' : 'dark'
  document.documentElement.dataset.theme = theme.value
  document.querySelector('meta[name="theme-color"]').content = theme.value === 'light' ? '#e8eaed' : '#0a0a1a'
}

function toggleTheme() {
  applyTheme(theme.value === 'light' ? 'dark' : 'light')
  try { localStorage.setItem('navlistener-theme', theme.value) } catch {}
}

const themeAction = computed(() => t(theme.value === 'light' ? 'theme.dark' : 'theme.light'))

async function fetchFeed(key) {
  const controller = new AbortController()
  const timeout = setTimeout(() => controller.abort(), 10000)
  try {
    const response = await fetch(`/gnss/api/v2/${key}`, {
      signal: controller.signal,
      cache: 'no-cache',
      // Same as the map: behind an authenticating same-origin proxy every feed
      // shares one browser login. validateEnvelope still admits only 'public'.
      credentials: 'same-origin',
      headers: { Accept: 'application/json' },
    })
    if (!response.ok) throw new Error('Feed unavailable')
    const validated = validateEnvelope(key, await response.json())
    if (!validated) throw new Error('Invalid feed')
    const serverTime = Date.parse(response.headers.get('Date'))
    const now = Number.isFinite(serverTime) ? serverTime : Date.now()
    Object.assign(feeds[key], {
      ...validated,
      age: Math.max(0, (now - validated.time) / 1000),
      received: Date.now(),
      error: false,
    })
  } catch {
    feeds[key].error = true
  } finally {
    clearTimeout(timeout)
  }
}

function schedule() {
  clearTimeout(refreshTimer)
  if (!paused.value && !document.hidden) refreshTimer = setTimeout(refresh, 30000)
}

async function refresh() {
  if (busy.value) return
  busy.value = true
  clearTimeout(refreshTimer)
  try {
    await Promise.allSettled(SECTION_FEED_KEYS.map(fetchFeed))
  } finally {
    busy.value = false
    schedule()
  }
}

function togglePause() {
  paused.value = !paused.value
  if (paused.value) clearTimeout(refreshTimer)
  else refresh()
}

function handleVisibility() {
  if (document.hidden) clearTimeout(refreshTimer)
  else if (!paused.value) refresh()
}

const operatorStation = ref(null)
function operatorRoute() {
  const hash = window.location.hash
  operatorStation.value = null
  if (props.page !== 'overview') return
  if (hash === '#interference') operatorStation.value = ''
  if (hash.startsWith('#interference/')) {
    try { operatorStation.value = decodeURIComponent(hash.slice('#interference/'.length)).slice(0, 256) } catch { return }
  }
  if (operatorStation.value !== null) window.scrollTo(0, 0)
  else if (hash) nextTick(() => document.getElementById(hash.slice(1))?.scrollIntoView())
}

onMounted(() => {
  window.addEventListener('hashchange', operatorRoute)
  operatorRoute()
  theme.value = document.documentElement.dataset.theme === 'light' ? 'light' : 'dark'
  document.addEventListener('visibilitychange', handleVisibility)
  if (props.page === 'overview') {
    ageTimer = setInterval(() => { tick.value += 1 }, 5000)
    refresh()
  }
})

onBeforeUnmount(() => {
  window.removeEventListener('hashchange', operatorRoute)
  document.removeEventListener('visibilitychange', handleVisibility)
  clearTimeout(refreshTimer)
  clearInterval(ageTimer)
})
</script>

<template>
  <a class="skip" :href="props.page === 'map' ? '#monitoring-map' : '#overview'">{{ t(props.page === 'map' ? 'accessibility.skip_map' : 'accessibility.skip') }}</a>
  <header class="masthead">
    <div class="wrap">
      <a class="brand" :href="homeHref" :aria-label="t('nav.home')">
        <img src="/logo.svg?v=f190b788f8e9" width="43" height="43" alt="">
        <span><strong>NavListen</strong><small>{{ t('brand.station_network') }}</small></span>
      </a>
      <nav :aria-label="t('nav.menu')">
        <a href="#monitoring-map">{{ t('nav.coverage_map') }}</a>
        <a :href="sectionHref('satellites')">{{ t('nav.satellites') }}</a>
        <a :href="sectionHref('observers')">{{ t('nav.receivers') }}</a>
        <details class="locale-menu">
          <summary>{{ t('locale.label') }}: <span :lang="props.locale">{{ currentLocaleLabel }}</span></summary>
          <div class="locale-list">
            <a v-for="item in localeLinks" :key="item.code" :href="item.href" :lang="item.code" :hreflang="item.code" :aria-current="item.code === props.locale ? 'page' : undefined">{{ item.label }}</a>
          </div>
        </details>
        <button class="theme-toggle" type="button" :aria-label="themeAction" :title="themeAction" @click="toggleTheme">
          <svg class="icon-sun" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" aria-hidden="true"><circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M2 12h2m16 0h2M4.93 4.93l1.42 1.42m11.3 11.3 1.42 1.42M4.93 19.07l1.42-1.42m11.3-11.3 1.42-1.42"/></svg>
          <svg class="icon-moon" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M20.9 13.1A9 9 0 0 1 10.9 3.1a9 9 0 1 0 10 10Z"/></svg>
        </button>
      </nav>
    </div>
  </header>

  <main v-if="props.page === 'map'" id="monitoring-map-page" class="wrap" tabindex="-1">
    <CoverageMap :locale="props.locale" full />
  </main>

  <main v-else-if="operatorStation !== null" id="overview" class="wrap" tabindex="-1">
    <ReceiverInterference :requested="operatorStation" :observers="observers" />
  </main>
  <main v-else id="overview" class="wrap" tabindex="-1">
    <CoverageMap :locale="props.locale" @activity="updateCoverageActivity" />

    <section class="hero" aria-labelledby="page-title">
      <div>
        <p class="eyebrow">{{ t('hero.eyebrow') }}</p>
        <h2 id="page-title" class="hero-title">{{ t('hero.title') }}</h2>
        <p class="intro">{{ t('hero.intro') }}</p>
        <div class="hero-links"><a href="#satellites">{{ t('hero.explore') }} <span aria-hidden="true">↓</span></a><a href="#about">{{ t('hero.about') }}</a></div>
      </div>
      <div class="mix" aria-labelledby="mix-heading">
        <h2 id="mix-heading" class="section-label">{{ t('hero.constellation_activity') }}</h2>
        <div class="mix-body">
          <div class="mix-list">
            <div v-if="activeSystems.length" class="mix-row mix-key"><span>{{ t('hero.system') }}</span><span>{{ t('hero.monitoring') }}</span><span>{{ t('hero.heard') }}</span><span>{{ t('hero.expected') }}</span></div>
            <div v-for="system in activeSystems" :key="system.id" class="mix-row">
              <span class="mix-name"><span class="dot" :class="toneClass(system)" aria-hidden="true"></span>{{ system.name }}</span>
              <progress class="bar-track" :class="toneClass(system)" :max="Math.max(1, system.expected)" :value="system.heard" :aria-label="t('hero.coverage_aria', { system: system.name, heard: system.heard, expected: system.expected })"></progress>
              <span class="mono">{{ count(system.heard) }}</span><span class="mono muted">{{ count(system.expected) }}</span>
            </div>
            <p v-if="!activeSystems.length" class="muted">{{ t('hero.coverage_waiting') }}</p>
          </div>
        </div>
        <p class="mix-note">{{ mixNote }}</p>
      </div>
    </section>

    <div class="status-bar">
      <div class="status-left">
        <span class="status" :data-tone="statusView.tone" role="status"><span class="dot" aria-hidden="true"></span><span>{{ statusView.text }}</span></span>
        <span class="update-time">{{ updatedText }}</span>
      </div>
      <div class="controls">
        <button class="button" type="button" :aria-pressed="paused" @click="togglePause">{{ paused ? t('status.resume') : t('status.pause') }}</button>
        <button class="button button-primary" type="button" :disabled="busy" @click="refresh">{{ t('status.refresh') }} <span aria-hidden="true">↻</span></button>
      </div>
    </div>
    <p v-if="statusView.notice" class="notice" role="status">{{ statusView.notice }}</p>
    <noscript>{{ t('status.javascript') }}</noscript>

    <dl class="metrics" :aria-label="t('metrics.label')">
      <div class="metric"><dt>{{ t('metrics.navigation_satellites') }}</dt><dd><strong>{{ count(feeds.global.data?.total_live_svs) }}</strong><small>{{ t('metrics.current_feed') }}</small></dd></div>
      <div class="metric"><dt>{{ t('metrics.satellite_signals') }}</dt><dd><strong>{{ count(feeds.global.data?.total_live_signals) }}</strong><small>{{ t('metrics.several_signals') }}</small></dd></div>
      <div class="metric"><dt>{{ t('metrics.reporting_receivers') }}</dt><dd><strong>{{ count(feeds.global.data?.total_live_receivers) }}</strong><small>{{ t('metrics.five_minutes') }}</small></dd></div>
      <div class="metric"><dt>{{ t('metrics.last_observation') }}</dt><dd><strong>{{ lastObservation }}</strong><small>{{ lastObservationNote }}</small></dd></div>
    </dl>

    <section id="satellites" class="content-section" aria-labelledby="satellite-heading">
      <div class="section-heading">
        <div><h2 id="satellite-heading"><span class="section-index" aria-hidden="true">01</span>{{ t('satellite.heading') }}</h2><p>{{ t('satellite.description') }}</p></div>
        <div v-if="flaggedCount || preoperationalCount || galileoEOMCount" class="health-summary">
          <button v-if="flaggedCount" class="flag-link" type="button" @click="selectHealth('flagged')">{{ t(flaggedCount === 1 ? 'satellite.flagged_count' : 'satellite.flagged_count_plural', { count: flaggedCount }) }}</button>
          <button v-if="preoperationalCount" class="flag-link" type="button" @click="selectHealth('preoperational')">{{ t(preoperationalCount === 1 ? 'satellite.preoperational_count' : 'satellite.preoperational_count_plural', { count: preoperationalCount }) }}</button>
          <button v-if="galileoEOMCount" class="flag-link" type="button" @click="selectHealth('galileoeom')">{{ t(galileoEOMCount === 1 ? 'satellite.eom_count' : 'satellite.eom_count_plural', { count: galileoEOMCount }) }}</button>
        </div>
      </div>
      <div class="panel">
        <div class="toolbar">
          <div class="filters" role="group" :aria-label="t('satellite.filter_label')">
            <button class="filter" type="button" :aria-pressed="constellation === 'all'" @click="constellation = 'all'">{{ t('satellite.all') }}</button>
            <button v-for="system in presentSystems" :key="system.id" class="filter" type="button" :aria-pressed="constellation === String(system.id)" @click="constellation = String(system.id)"><span class="dot" :class="toneClass(system)" aria-hidden="true"></span>{{ system.name }}</button>
          </div>
          <div class="search">
            <label for="search" class="sr-only">{{ t('satellite.search') }}</label>
            <input id="search" v-model="query" type="search" :placeholder="t('satellite.search_placeholder')" autocomplete="off" maxlength="100">
            <label for="health-filter" class="sr-only">{{ t('satellite.health_filter') }}</label>
            <select id="health-filter" v-model="healthFilter"><option value="all">{{ t('satellite.all_health') }}</option><option value="flagged">{{ t('satellite.broadcast_flags') }}</option><option value="preoperational">{{ t('satellite.preoperational_flags') }}</option><option value="galileoeom">{{ t('satellite.eom_flags') }}</option><option value="ok">{{ t('satellite.reported_ok') }}</option><option value="receptiononly">{{ t('satellite.reception_only_signals') }}</option></select>
          </div>
        </div>
        <div class="table-wrap">
          <table>
            <caption class="sr-only">{{ t('satellite.caption') }}</caption>
            <thead><tr><th scope="col">{{ t('satellite.satellite') }}</th><th scope="col" class="col-signals">{{ t('satellite.signals') }}</th><th scope="col">{{ t('satellite.broadcast_health') }}</th><th scope="col">{{ t('satellite.last_received') }}</th><th scope="col"><span class="sr-only">{{ t('satellite.details') }}</span></th></tr></thead>
            <tbody>
              <template v-for="satellite in visibleSatellites" :key="satellite.key">
                <tr class="sat-row">
                  <td><span class="sat-name"><span class="sat-symbol" :class="toneClass(systemFor(satellite.id))" aria-hidden="true">✦</span><span><span class="sat-id">{{ satellite.name }}</span><span class="sat-system">{{ systemFor(satellite.id).name }}</span></span></span></td>
                  <td class="col-signals mono muted">{{ satellite.signals.length }}</td>
                  <td><ul class="signal-summary"><li v-for="signal in satellite.signals" :key="signal.sigid">
                    <span class="signal-label">{{ displaySignalName(signal) }}</span>
                    <span class="badge" :data-tone="signalHealth(signal).tone"><span class="dot" aria-hidden="true"></span><span>{{ healthText(signalHealth(signal)) }}</span></span>
                    <a v-if="signalHealth(signal).preOperational" class="signal-context" href="#gps-l5-note" :aria-label="t('satellite.l5_context')" :title="t('satellite.l5_note')">ⓘ</a>
                    <a v-if="signalHealth(signal).receptionOnly" class="signal-context" href="#reception-only-note" :aria-label="t('satellite.reception_only_context')" :title="t('satellite.reception_only_note')">ⓘ</a>
                    <a v-if="signalHealth(signal).service === 'has'" class="signal-context" href="#has-signal-note" :aria-label="t('satellite.has_signal_context')" :title="t('satellite.has_signal_note')">ⓘ</a>
                    <a v-if="signalHealth(signal).service === 'l1s'" class="signal-context" href="#l1s-signal-note" :aria-label="t('satellite.l1s_signal_context')" :title="t('satellite.l1s_signal_note')">ⓘ</a>
                    <a v-if="signalHealth(signal).galileoEOM" class="signal-context" href="#galileo-eom-note" :aria-label="t('satellite.eom_context')" :title="t('satellite.eom_note')">ⓘ</a>
                    <a v-if="signal.osnma_data_status === 'distributing'" class="signal-context" href="#osnma-note" :aria-label="t('satellite.osnma_context')" :title="t('satellite.osnma_note')">ⓘ</a>
                  </li></ul></td>
                  <td><ul class="signal-summary signal-reception"><li v-for="signal in satellite.signals" :key="signal.sigid"><span class="sr-only">{{ displaySignalName(signal) }}: </span><span class="age" :class="ageClass(signal.last_seen_s, 'svs')" :title="ageTitle(signal.last_seen_s, 'svs')">{{ ageText(signal.last_seen_s, 'svs') }}</span></li></ul></td>
                  <td class="expand-cell"><button class="expand" type="button" :aria-label="t('satellite.detail_label', { name: satellite.name })" :aria-expanded="opened.has(satellite.key)" :aria-controls="`detail-${satellite.key}`" @click="toggleSatellite(satellite.key)">{{ opened.has(satellite.key) ? '−' : '+' }}</button></td>
                </tr>
                <tr :id="`detail-${satellite.key}`" :hidden="!opened.has(satellite.key)">
                  <td class="detail-cell" colspan="5">
                    <p class="detail-intro">{{ t('satellite.detail_intro') }}</p>
                    <div class="signal-list">
                      <article v-for="signal in satellite.signals" :key="signal.sigid" class="signal-card">
                        <h3><span>{{ displaySignalName(signal) }}</span><span class="badge" :data-tone="signalHealth(signal).tone"><span class="dot" aria-hidden="true"></span><span>{{ healthText(signalHealth(signal)) }}</span></span></h3>
                        <p v-if="signalHealth(signal).preOperational" class="signal-note">{{ t('satellite.l5_note') }} <a :href="GPS_L5_SERVICE_STATUS.source">{{ t('satellite.l5_source') }}</a></p>
                        <p v-if="signalHealth(signal).receptionOnly" class="signal-note">{{ t('satellite.reception_only_note') }}</p>
                        <p v-if="signalHealth(signal).service" class="signal-note">{{ t(signalHealth(signal).service === 'l1s' ? 'satellite.l1s_signal_note' : 'satellite.has_signal_note') }}</p>
                        <p v-if="signalHealth(signal).galileoEOM" class="signal-note">{{ t('satellite.eom_note') }}</p>
                        <p v-if="signal.galileo_alert_page === true" class="signal-note">{{ t('satellite.alert_page_note') }}</p>
                        <dl class="facts">
                          <dt>{{ t('satellite.signal_id') }}</dt><dd>{{ count(signal.sigid) }}</dd>
                          <dt>{{ t('satellite.raw_broadcast_health') }}</dt><dd>{{ rawHealthText(signal) }}</dd>
                          <template v-if="signalHealth(signal).hasStatus"><dt>{{ t('satellite.has_status') }}</dt><dd>{{ hasStatusText(signalHealth(signal).hasStatus) }}</dd></template>
                          <template v-if="signal.galileo_sis_status"><dt>{{ t('satellite.sis_status') }}</dt><dd>{{ galileoSISStatusText(signal.galileo_sis_status) }}</dd></template>
                          <template v-if="isNumber(signal.galileo_shs)"><dt>{{ t('satellite.shs') }}</dt><dd>{{ galileoSHSText(signal.galileo_shs) }}</dd></template>
                          <template v-if="isNumber(signal.galileo_dvs)"><dt>{{ t('satellite.dvs') }}</dt><dd>{{ galileoDVSText(signal.galileo_dvs) }}</dd></template>
                          <template v-if="signal.galileo_dummy === true"><dt>{{ t('satellite.dummy_message') }}</dt><dd>{{ t('satellite.observed') }}</dd></template>
                          <template v-if="signal.galileo_alert_page === true"><dt>{{ t('satellite.alert_page') }}</dt><dd>{{ t('satellite.observed') }}</dd></template>
                          <template v-if="signal.osnma_data_status"><dt>{{ t('satellite.osnma') }}</dt><dd>{{ osnmaText(signal.osnma_data_status) }}</dd></template>
                          <template v-if="signal.alert === true"><dt>{{ t('satellite.accuracy_alert') }}</dt><dd>{{ t('satellite.raised') }}</dd></template>
                          <template v-if="signal.wn_mismatch === true"><dt>{{ t('satellite.broadcast_week') }}</dt><dd>{{ t('satellite.mismatch') }}</dd></template>
                          <dt>{{ t('satellite.last_received') }}</dt><dd><span class="age" :class="ageClass(signal.last_seen_s, 'svs')" :title="ageTitle(signal.last_seen_s, 'svs')">{{ ageText(signal.last_seen_s, 'svs') }}</span></dd>
                          <dt>{{ t('satellite.broadcast_accuracy') }}</dt><dd>{{ signalAccuracy(signal) }}</dd>
                          <dt>{{ t('satellite.orbit_reference') }}</dt><dd>{{ orbitReference(signal) }}</dd>
                          <template v-if="isNumber(signal.iod)"><dt>{{ t('satellite.issue_of_data') }}</dt><dd>{{ count(signal.iod) }}</dd></template>
                          <template v-if="isNumber(signal.freq_ch)"><dt>{{ t('satellite.frequency_channel') }}</dt><dd>{{ signal.freq_ch }}</dd></template>
                          <template v-if="signal.gnssid !== 2 && isNumber(signal.health_subcode) && signal.health_subcode !== 0"><dt>{{ t('satellite.health_bits') }}</dt><dd>0x{{ signal.health_subcode.toString(16).toUpperCase() }}</dd></template>
                        </dl>
                      </article>
                    </div>
                  </td>
                </tr>
              </template>
              <tr v-if="!visibleSatellites.length"><td class="empty" colspan="5">{{ satelliteEmpty }}</td></tr>
            </tbody>
          </table>
        </div>
        <div class="pagination"><p role="status">{{ resultCount }}</p><div class="controls"><button class="button" type="button" :disabled="page === 0" @click="page--">{{ t('satellite.previous') }}</button><button class="button" type="button" :disabled="pageStart + PAGE_SIZE >= filteredSatellites.length" @click="page++">{{ t('satellite.next') }}</button></div></div>
      </div>
      <p class="feed-note" :data-tone="feedNoteTone('svs')">{{ feedNote('svs') }}</p>
      <p v-if="hasGPSL5Context" id="gps-l5-note" class="feed-note" tabindex="-1">{{ t('satellite.l5_note') }} <a :href="GPS_L5_SERVICE_STATUS.source">{{ t('satellite.l5_source') }}</a></p>
      <p v-if="hasReceptionOnlyContext" id="reception-only-note" class="feed-note" tabindex="-1">{{ t('satellite.reception_only_note') }}</p>
      <p v-if="hasServiceSignalContext" id="has-signal-note" class="feed-note" tabindex="-1">{{ t('satellite.has_signal_note') }}</p>
      <p v-if="hasL1SSignalContext" id="l1s-signal-note" class="feed-note" tabindex="-1">{{ t('satellite.l1s_signal_note') }}</p>
      <p v-if="hasGalileoEOMContext" id="galileo-eom-note" class="feed-note" tabindex="-1">{{ t('satellite.eom_note') }}</p>
      <p v-if="hasOSNMAContext" id="osnma-note" class="feed-note" tabindex="-1">{{ t('satellite.osnma_note') }}</p>
    </section>

    <section id="observers" class="content-section" aria-labelledby="receiver-heading">
      <div class="section-heading"><div><h2 id="receiver-heading"><span class="section-index" aria-hidden="true">02</span>{{ t('receiver.heading') }}</h2><p>{{ t('receiver.description') }} <a href="https://stations.intsat.net/stations/">{{ t('receiver.my_stations') }} ↗</a></p></div><span class="section-label">{{ observerTotal }}</span></div>
      <div class="panel">
        <article v-for="observer in observers" :key="observer.id" class="receiver">
          <div class="receiver-identity">
            <h3>{{ t('receiver.name', { number: observer.number }) }}</h3>
            <a class="receiver-rf" :href="'#interference/' + encodeURIComponent(observer.id)">{{ t('receiver.interference') }} ↗</a>
            <p v-if="observer.publicLabel" class="receiver-model">{{ observer.publicLabel }}</p>
            <p v-if="observer.locationLabel" class="receiver-note">{{ observer.locationLabel }}</p>
            <p v-if="observer.clientStatus.length" class="receiver-note">
              <template v-for="(part, index) in observer.clientStatus" :key="part"><span v-if="index"> · </span><span class="receiver-fact">{{ part }}</span></template>
            </p>
            <span class="status" :data-tone="observerStatus(observer).tone"><span class="dot" aria-hidden="true"></span><span>{{ observerStatus(observer).text }}</span></span>
          </div>
          <div :title="t('receiver.satellites_title')"><span class="receiver-stat">{{ t('receiver.satellites') }}</span><strong class="receiver-value">{{ observer.sky ? count(observer.sky.heard) : '—' }}</strong><span v-if="observer.sky && peakText(observer.sky)" class="receiver-note">{{ peakText(observer.sky) }}</span></div>
          <div><span class="receiver-stat">{{ t('receiver.signals') }}</span><strong class="receiver-value">{{ observer.capabilities.length ? count(observer.capabilities.length) : '—' }}</strong></div>
          <div class="receiver-systems"><span class="receiver-stat">{{ t('receiver.constellations') }}</span><br><span v-for="system in observer.systems" :key="system.id" class="receiver-system" :class="toneClass(system)">{{ system.name }}</span><p v-if="!observer.systems.length">{{ t('satellite.not_reported') }}</p></div>
          <details v-if="observer.capabilities.length" :open="receiverOpened.has(observer.number)" @toggle="setReceiverOpen(observer.number, $event)">
            <summary>{{ t('receiver.view_details') }}</summary>
            <p v-if="observer.firstSeen" class="feed-note">{{ t('receiver.first_observed', { time: stamp(observer.firstSeen * 1000) }) }}</p>
            <div class="table-wrap"><table class="capabilities"><caption class="sr-only">{{ t('receiver.details_caption', { number: observer.number }) }}</caption><thead><tr><th scope="col">{{ t('receiver.constellation') }}</th><th scope="col">{{ t('receiver.signal') }}</th><th scope="col" :title="t('receiver.frame_rate_title')">{{ t('receiver.frame_rate') }}</th><th scope="col">{{ t('receiver.last_received') }}</th></tr></thead><tbody><tr v-for="capability in observer.capabilities" :key="`${capability.gnss}-${capability.sig}`"><td>{{ systemFor(capability.gnss).name }}</td><td>{{ displayCapabilityName(capability) }}</td><td class="mono">{{ capabilityRate(capability) }}</td><td><span class="age" :class="ageClass(capabilityAge(capability), 'observers')" :title="ageTitle(capabilityAge(capability), 'observers')">{{ ageText(capabilityAge(capability), 'observers') }}</span></td></tr></tbody></table></div>
          </details>
          <StationSensors v-if="observer.sensor_reporting" :sample="observer.sensors" :now="feeds.observers.time + elapsed(feeds.observers) * 1000" :locale="props.locale" />
        </article>
        <p v-if="!observers.length" class="empty">{{ feeds.observers.data ? t('receiver.none') : feeds.observers.error ? t('receiver.temporarily_unavailable') : t('receiver.loading') }}</p>
      </div>
      <p class="feed-note" :data-tone="feedNoteTone('observers')">{{ feedNote('observers') }}</p>
    </section>

    <HighAccuracyService :data="feeds.has.data" :elapsed="elapsed(feeds.has)" :note="feedNote('has')" :note-tone="feedNoteTone('has')" />

    <QzssL1s :data="feeds.l1s.data" :elapsed="elapsed(feeds.l1s)" :note="feedNote('l1s')" :note-tone="feedNoteTone('l1s')" />

    <section id="about" class="explainer" :aria-label="t('about.label')">
      <div><h3>{{ t('about.context_heading') }}</h3><p>{{ t('about.context_copy') }}</p></div>
      <div><h3>{{ t('about.health_heading') }}</h3><p>{{ t('about.health_copy') }} <a href="https://intsat.space/">{{ t('about.explore') }} <span aria-hidden="true">↗</span></a></p></div>
    </section>
  </main>

  <footer>
    <div class="wrap footer-grid">
      <div class="footer-intro"><a class="brand footer-brand" :href="homeHref"><img src="/logo.svg?v=f190b788f8e9" width="43" height="43" alt=""><span><strong>NavListen</strong><small>{{ t('brand.station_network') }}</small></span></a><p>{{ t('footer.tagline') }}</p></div>
      <div class="footer-meta"><nav aria-label="Legal"><a href="https://intsat.space/intsat/terms/">{{ t('footer.terms') }}</a><a href="https://intsat.space/intsat/privacy/">{{ t('footer.privacy') }}</a></nav><span>{{ t('footer.copyright') }}</span></div>
    </div>
  </footer>
</template>
