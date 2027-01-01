// Only the signed-in Grafana session can read this data. Never pass the
// station identifier as a regular expression or place it in a metric name.
const proxy = '/g/grafana/api/datasources/proxy/uid/prometheus/api/v1/'
export const dashboard = '/g/grafana/d/navlisten-interference/receiver-interference'
export const causes = [
  [1, 'Receiver silent'],
  [2, 'Antenna short'],
  [4, 'Antenna open'],
  [8, 'Interference warning'],
  [16, 'Critical interference'],
  [32, 'Authenticity warning'],
  [256, 'Reception alarm'],
  [512, 'Power rail alert'],
]
export const maskNames = (mask) => causes.filter(([bit]) => mask & bit).map(([, title]) => title)
export const stationSelector = (station) => 'station=' + JSON.stringify(station)
export const lampNames = ['Off', 'Steady', 'Flashing']
export const policyNames = ['Normal · 10 s hold', '3 s from onset', '1 s from onset', 'Record only']
export const utcTime = (epoch) => new Date(epoch * 1000).toISOString().slice(11, 19)
export const isRecent = (at, now) => Number.isFinite(at) && now - at >= -2 && now - at < 45

// ESP-IDF reset codes. A power-on indication cannot time a power outage.
const resetReasons = [
  'Unknown', 'Power-on', 'External reset', 'Software reset', 'Panic',
  'Interrupt watchdog', 'Task watchdog', 'Watchdog', 'Deep sleep wake',
  'Brownout', 'SDIO', 'USB', 'JTAG', 'eFuse error', 'Power glitch', 'CPU lockup',
]
export const resetReason = (code) => resetReasons[code] ?? 'Unknown'

// A more frequent clear status must never cancel a different detector's flag.
// State zero in either u-blox report means the assessment is unavailable.
export function authenticity(r, now) {
  const tests = []
  if (isRecent(r.rf_time, now) && r.auth_flags != null) {
    const text = ['Clear', 'Signal suspect', 'Message failed', 'Both tests flagged'][r.auth_flags]
    if (text) tests.push(['RFStatus', text])
  }
  if (isRecent(r.security_time, now) && r.security_spoof > 0)
    tests.push(['SEC-SIG', r.security_spoof >= 2 ? 'Signal suspect' : 'Clear'])
  if (isRecent(r.nav_status_time, now) && r.nav_spoof > 0)
    tests.push(['NAV-STATUS', r.nav_spoof >= 2 ? 'Signal suspect' : 'Clear'])
  if (isRecent(r.lamp_time, now) && r.active & 32) tests.push(['ATTENTION', 'Warning'])
  const flagged = tests.filter(([, text]) => text !== 'Clear')
  return {
    text: flagged[0]?.[1] || (tests.length ? 'Clear' : 'No recent test'),
    flagged: Boolean(flagged.length),
    sources: (flagged.length ? flagged : tests).map(([name]) => name).join(' · '),
  }
}

export function interference(r, now) {
  if (isRecent(r.rf_time, now)) {
    const modes = Array.from(
      { length: Math.min(r.band_count || 0, 16) },
      (_, i) => r[i ? 'mode.' + i : 'mode'],
    )
    if (modes.includes(8)) return { text: 'Unmitigated', tone: 'warn', source: 'RFStatus' }
    if (r.band_count <= 16 && modes.every((mode) => [1, 2].includes(mode))) {
      if (modes.includes(2))
        return { text: 'Canceled', tone: 'blue', source: 'RFStatus · mitigation applied' }
      return { text: 'Clear', tone: 'ok', source: 'RFStatus' }
    }
    return { text: 'Unknown', tone: 'muted', source: 'Incomplete RFStatus data' }
  }
  const monitor = isRecent(r.monitor_time, now)
    ? Math.max(
        0,
        ...Object.entries(r)
          .filter(([k]) => /^jam(\.\d+)?$/.test(k))
          .map(([, value]) => value),
      )
    : 0
  const security = isRecent(r.security_time, now) ? r.security_jam || 0 : 0
  const level = Math.max(monitor, security)
  if (!level) return { text: 'Unknown', tone: 'muted', source: 'No recent assessment' }
  return {
    text: ['', 'Clear', 'Warning', 'Critical'][level],
    tone: ['', 'ok', 'warn', 'danger'][level],
    source: security === level ? 'SEC-SIG' : 'Receiver RF monitor',
  }
}

async function read(path, signal) {
  const response = await fetch(path, {
    signal,
    credentials: 'same-origin',
    cache: 'no-store',
    redirect: 'error',
  })
  if (!response.ok || !response.headers.get('content-type')?.includes('application/json')) {
    throw new Error([401, 403].includes(response.status) ? 'access' : 'unavailable')
  }
  return response
}

const sessions = 'navlistener_push_observers_up'
const networkMetric = 'navlistener_station_network_events_total'
const eventMetric = 'navlistener_receiver_security_event_timestamp_seconds'

// The receiver supplies a snapshot of up to 16 events on each poll. Keep
// same-second transitions in separate slots and never count them as alerts.
function reading(target, metric, value) {
  const { field, slot, detection, transition } = metric
  if (metric.__name__ === sessions) {
    target.connected = value
  } else if (metric.__name__ === eventMetric) {
    if (!/^(?:[0-9]|1[0-5])$/.test(slot) || !detection || !transition) return
    const events = (target.events ??= [])
    events[Number(slot)] = { slot, detection, transition, time: value }
  } else if (field) {
    target[field + (slot === '0' ? '' : '.' + slot)] = value
  }
}

export function unpack(rows) {
  const stations = new Map()
  for (const { metric, value } of rows) {
    const station = metric.__name__ === sessions ? metric.observer : metric.station
    const { field } = metric
    if (
      !station ||
      (!field && ![sessions, eventMetric].includes(metric.__name__)) ||
      !Number.isFinite(Number(value[1]))
    )
      continue
    if (!stations.has(station)) stations.set(station, Object.create(null))
    reading(stations.get(station), metric, Number(value[1]))
  }
  return stations
}

// Show the latest native log in full. Earlier versions in the chart window
// remain inspectable after a receiver clears or rolls over its log. Event
// ages have one-second resolution, so an estimate can shift by a second.
export function securityLogs(current, bins) {
  const logs = []
  function add({ siglog_time: at, siglog_count: count, events = [] }) {
    const last = logs.at(-1)
    if (!Number.isFinite(at) || at <= 0 || at <= last?.at) return
    if (!Number.isInteger(count) || count < 0 || count > 16) return
    const rows = events.filter(Boolean)
    const complete = rows.length === count && events.length === count
    if (
      complete &&
      last?.complete &&
      count === last.count &&
      rows.every((e, i) => {
        const old = last.rows[i]
        return (
          e.detection === old.detection && e.transition === old.transition && Math.abs(e.time - old.time) <= 1
        )
      })
    ) {
      last.at = at
      return
    }
    logs.push({ at, count, rows, complete })
  }
  for (const bin of bins) add(bin.readings)
  add(current)
  for (const log of logs) log.rows.sort((a, b) => b.time - a.time)
  return logs.reverse()
}

export async function current(signal) {
  const args = new URLSearchParams({
    query: 'navlistener_receiver_reading or ' + eventMetric + ' or ' + sessions,
  })
  const response = await read(proxy + 'query?' + args, signal)
  const { data } = await response.json()
  return unpack(data.result)
}

export async function session(signal) {
  const response = await read('/g/grafana/api/user', signal)
  const user = await response.json()
  const id = user.uid || user.id
  if (!id) throw new Error('access')
  const date = Date.parse(response.headers.get('date'))
  return { id, now: (Number.isFinite(date) ? date : Date.now()) / 1000 }
}

// Keep a short authenticity incident discoverable after it clears, even while
// inspecting a much shorter chart. No user identity or token goes into PromQL.
export async function dailyFlags(signal, now) {
  const end = Math.floor(now / 60) * 60
  // Prefer the observation time, which remains stable through later scrapes.
  // A zero marks an interval from a collector with only the original counters.
  const query =
    'max by (station) (navlistener_receiver_reading{field="last_auth_flag"}) or ' +
    '0 * (sum by (station) (increase(navlistener_receiver_indications_total{measurement=~"authenticity|nav_status|cause",state=~"signal_suspect|message_failed|signal_and_message|authenticity"}[90s])) > 0)'
  const args = new URLSearchParams({ query, start: end - 86400 + 60, end, step: 60 })
  const response = await read(proxy + 'query_range?' + args, signal)
  const { data } = await response.json()
  const alerts = new Map()
  for (const { metric, values } of data.result) {
    const [at, raw] = values.at(-1)
    const flag = Number(raw) || at
    if (flag > now - 86400 && flag <= now + 2) alerts.set(metric.station, flag)
  }
  return alerts
}

export function centerRows(bins) {
  // These are reported filters and flagged centers, never invented spectrum bins.
  const lanes = new Map()
  for (const [i, bin] of bins.entries()) {
    for (const [key, hz] of Object.entries(bin.readings)) {
      const [field, slot] = key.split('.')
      if (!['center_hz', 'flagged_hz'].includes(field) || !hz) continue
      if (!lanes.has(hz)) lanes.set(hz, [])
      const mode = field === 'flagged_hz' ? 8 : bin.readings['mode' + (slot ? '.' + slot : '')]
      lanes.get(hz).push([i, mode])
    }
  }
  return [...lanes.entries()].sort((a, b) => b[1].length - a[1].length).slice(0, 8)
}

export async function history(station, minutes, signal, now) {
  const step = minutes > 120 ? 60 : 15
  const end = Math.floor(now / step) * step
  const start = end - minutes * 60
  const filter = stationSelector(station)
  const query =
    'navlistener_receiver_indications_total{' +
    filter +
    '} or navlistener_receiver_reading{' +
    filter +
    ',field=~"delivery_.*|net_drops|fix|pps|satellites|accuracy_m|fix_time|pps_time|lamp_time|center_hz|mode|flagged_hz|last_auth_flag|siglog_time|siglog_count|network_time|network_uptime_s|route|socket|wifi_ap|wifi_channel|wifi_rssi|wifi_associated|ethernet_mbps|queue_peak|queue_records|buffer_time|buffer_records|buffer_drops|buffer_fraction|queue_fraction|peak_fraction|reserve_s"} or ' +
    eventMetric +
    '{' +
    filter +
    '} or ' +
    networkMetric +
    '{' +
    filter +
    '} or ' +
    sessions +
    '{observer=' +
    JSON.stringify(station) +
    '}'
  const args = new URLSearchParams({ query, start, end, step })
  const response = await read(proxy + 'query_range?' + args, signal)
  const { data } = await response.json()
  // The first point is the baseline. Each subsequent point ends one interval.
  return intervals(data.result, start + step, end, step)
}

// Counter differences preserve brief reports between scrapes. A gap or reset
// has no comparable baseline and must never be drawn as a quiet interval.
export function intervals(series, start, end, step) {
  const bins = Array.from({ length: Math.round((end - start) / step) + 1 }, (_, i) => ({
    at: start + i * step,
    readings: Object.create(null),
    counts: Object.create(null),
  }))
  const resets = new Set()
  for (const { metric, values } of series) {
    let previous, lastTime
    for (const [at, raw] of values) {
      const value = Number(raw),
        bin = bins[(at - start) / step]
      if (!Number.isFinite(value)) continue
      if (metric.field || [sessions, eventMetric].includes(metric.__name__)) {
        if (bin) reading(bin.readings, metric, value)
        continue
      }
      if (bin && at - lastTime === step) {
        if (value < previous) resets.add(bin)
        else {
          const key =
            metric.__name__ === networkMetric
              ? 'network.' + metric.kind
              : metric.measurement + '.' + metric.state
          bin.counts[key] = value - previous
        }
      }
      previous = value
      lastTime = at
    }
  }
  // All counters come from one collector. On restart some may have already
  // passed their old values while others reveal the reset.
  for (const bin of resets) bin.counts = Object.create(null)
  return bins
}

function sum(bin, group, states) {
  const entries = Object.entries(bin.counts).filter(([name]) => name.startsWith(group + '.'))
  if (!entries.length) return null
  return entries.reduce(
    (total, [name, n]) => total + (!states || states.includes(name.split('.')[1]) ? n : 0),
    0,
  )
}
// The first observation present determines both the chart and incident label.
const rfPrecedence = [
  { keys: ['cause.critical', 'interference.critical'], level: 3, text: 'Critical interference' },
  { keys: ['interference.unmitigated'], level: 2, text: 'Unmitigated' },
  { keys: ['interference.warning', 'cause.warning'], level: 2, text: 'Interference warning' },
  { keys: ['interference.canceled'], level: 1, text: 'Canceled' },
]

function rfIncident(counts) {
  return rfPrecedence.find(({ keys }) => keys.some((key) => counts[key] > 0))
}

export function classify(bin) {
  const lamp = sum(bin, 'lamp'),
    rf = sum(bin, 'interference'),
    auth = sum(bin, 'authenticity') || sum(bin, 'nav_status')
  const c = bin.counts,
    r = bin.readings
  const signal = auth
    ? (sum(bin, 'authenticity', ['signal_suspect', 'message_failed', 'signal_and_message']) || 0) +
      (c['nav_status.signal_suspect'] || 0)
    : null
  const warnings = sum(bin, 'interference', ['warning', 'critical', 'canceled', 'unmitigated'])
  return {
    connection: r.connected == null ? null : r.connected > 0 ? 0 : 3,
    buffer: bufferTone(r),
    lamp: !lamp ? null : c['lamp.flashing'] ? 3 : c['lamp.steady'] ? 2 : 0,
    rf: rfIncident(c)?.level ?? (rf ? 0 : null),
    auth: signal || c['cause.authenticity'] ? 3 : auth ? 0 : null,
    fix: isRecent(r.fix_time, bin.at) && r.fix != null ? (r.fix ? 0 : 2) : null,
    pps: isRecent(r.pps_time ?? r.lamp_time, bin.at) && r.pps != null ? (r.pps ? 0 : 2) : null,
    warnings: rf ? warnings : null,
    signal,
    reports: rf,
    matches: sum(bin, 'matched'),
  }
}

export function incidents(bins) {
  const events = []
  const latest = new Map()
  for (const [index, bin] of bins.entries()) {
    const { auth, lamp } = classify(bin)
    const interference = rfIncident(bin.counts)?.text
    const types = []
    if (auth) types.push('Authenticity')
    if (interference) types.push(interference)
    if (!types.length && lamp) types.push('Lamp indication')
    for (const type of types) {
      const prev = latest.get(type)
      if (prev && prev.index + 1 === index) {
        prev.end = bin.at
        prev.index = index
      } else {
        const event = { start: bin.at, end: bin.at, type, index }
        events.push(event)
        latest.set(type, event)
      }
    }
  }
  return events.sort((a, b) => b.end - a.end || b.start - a.start)
}

export function delivery(r, now) {
  const at = r.delivery_time
  const known = Number.isFinite(at) && at > 0 && at <= now + 2
  const age = known ? Math.max(0, Math.floor(now - at)) : null
  return { age, stale: known && age >= 120, alarm: r.connected === 0 || (known && age >= 120) }
}

export function bufferLoad(r) {
  return r.queue_fraction != null && (r.buffer_time == null || r.network_time >= r.buffer_time)
    ? r.queue_fraction
    : (r.buffer_fraction ?? r.queue_fraction)
}

function bufferTone(r) {
  const load = bufferLoad(r)
  return load == null ? null : load >= 0.95 ? 3 : load >= 0.75 ? 2 : 0
}

export function fieldSummary(bins) {
  const totals = Object.create(null)
  for (const { counts } of bins) {
    for (const [key, n] of Object.entries(counts)) totals[key] = (totals[key] || 0) + n
  }
  const seconds = sum({ counts: totals }, 'observed_second')
  return {
    totals,
    seconds,
    changes: sum({ counts: totals }, 'transition'),
    affected: sum({ counts: totals }, 'observed_second', ['warning', 'unmitigated', 'critical']),
  }
}

export function stationPath(r) {
  const path = r.socket || r.route
  const ap = r.wifi_ap == null ? '' : 'AP ' + r.wifi_ap
  if (path === 1)
    return [
      'Wi-Fi',
      ap,
      r.wifi_channel == null ? '' : 'Ch ' + r.wifi_channel,
      r.wifi_rssi == null ? '' : r.wifi_rssi + ' dBm',
    ]
      .filter(Boolean)
      .join(' · ')
  if (path === 2)
    return [
      'Ethernet',
      r.ethernet_mbps && r.ethernet_mbps + ' Mb/s',
      r.ethernet_full == null ? '' : r.ethernet_full ? 'full duplex' : 'half duplex',
    ]
      .filter(Boolean)
      .join(' · ')
  return { 3: 'Tunnel', 4: 'Other interface' }[path] || 'No path report'
}
