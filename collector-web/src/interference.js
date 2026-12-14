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
  return response.json()
}

export function unpack(rows) {
  const stations = new Map()
  for (const { metric, value } of rows) {
    const { station, field, slot } = metric
    if (!station || !field || !Number.isFinite(Number(value[1]))) continue
    if (!stations.has(station)) stations.set(station, Object.create(null))
    stations.get(station)[field + (slot === '0' ? '' : '.' + slot)] = Number(value[1])
  }
  return stations
}

export async function current(signal) {
  const { data } = await read(proxy + 'query?query=navlistener_receiver_reading', signal)
  return unpack(data.result)
}

export async function userID(signal) {
  const user = await read('/g/grafana/api/user', signal)
  return user.uid || user.id
}

// Keep a short authenticity incident discoverable after it clears, even while
// inspecting a much shorter chart. No user identity or token goes into PromQL.
export async function dailyFlags(signal) {
  const end = Math.floor(Date.now() / 60000) * 60
  const query =
    'sum by (station) (increase(navlistener_receiver_indications_total{measurement=~"authenticity|cause",state=~"signal_suspect|message_failed|signal_and_message|authenticity"}[90s])) > 0'
  const args = new URLSearchParams({ query, start: end - 86400, end, step: 60 })
  const { data } = await read(proxy + 'query_range?' + args, signal)
  return new Map(data.result.map(({ metric, values }) => [metric.station, values.at(-1)?.[0]]))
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

export async function history(station, minutes, signal) {
  const step = minutes > 120 ? 60 : 15
  const end = Math.floor(Date.now() / 1000 / step) * step
  const start = end - minutes * 60
  const filter = stationSelector(station)
  const query =
    'navlistener_receiver_indications_total{' +
    filter +
    '} or navlistener_receiver_reading{' +
    filter +
    ',field=~"fix|pps|satellites|accuracy_m|fix_time|lamp_time|lamp|active|displayed|rf_time|center_hz|mode|security_time|flagged_hz|auth_flags"}'
  const args = new URLSearchParams({ query, start: start - step, end, step })
  const { data } = await read(proxy + 'query_range?' + args, signal)
  return intervals(data.result, start, end, step)
}

// Counter differences preserve brief reports between scrapes. A gap or reset
// has no comparable baseline and must never be drawn as a quiet interval.
export function intervals(series, start, end, step) {
  const bins = Array.from({ length: Math.round((end - start) / step) + 1 }, (_, i) => ({
    at: start + i * step,
    readings: Object.create(null),
    counts: Object.create(null),
  }))
  for (const { metric, values } of series) {
    let previous, lastTime
    for (const [at, raw] of values) {
      const value = Number(raw),
        bin = bins[(at - start) / step]
      if (!Number.isFinite(value)) continue
      if (metric.field) {
        if (bin) bin.readings[metric.field + (metric.slot === '0' ? '' : '.' + metric.slot)] = value
        continue
      }
      if (bin && at - lastTime === step && value >= previous) {
        const key = metric.measurement + '.' + metric.state
        bin.counts[key] = value - previous
      }
      previous = value
      lastTime = at
    }
  }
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
export function classify(bin) {
  const lamp = sum(bin, 'lamp'),
    rf = sum(bin, 'interference'),
    auth = sum(bin, 'authenticity')
  const c = bin.counts,
    r = bin.readings
  const signal = sum(bin, 'authenticity', ['signal_suspect', 'message_failed', 'signal_and_message'])
  const warnings = sum(bin, 'interference', ['warning', 'critical', 'canceled', 'unmitigated'])
  const fresh = r.fix_time && bin.at - r.fix_time >= -2 && bin.at - r.fix_time < 40
  return {
    lamp: !lamp ? null : c['lamp.flashing'] ? 3 : c['lamp.steady'] ? 2 : 0,
    rf:
      c['cause.critical'] || c['interference.critical']
        ? 3
        : c['interference.unmitigated'] || c['interference.warning']
          ? 2
          : c['interference.canceled']
            ? 1
            : c['cause.warning']
              ? 2
              : rf
                ? 0
                : null,
    auth: signal || c['cause.authenticity'] ? 3 : auth ? 0 : null,
    fix: fresh && r.fix != null ? (r.fix ? 0 : 2) : null,
    pps:
      r.lamp_time && bin.at - r.lamp_time >= -2 && bin.at - r.lamp_time < 40 && r.pps != null
        ? r.pps
          ? 0
          : 2
        : null,
    warnings,
    signal,
    reports: rf,
    matches: sum(bin, 'matched'),
  }
}

export function incidents(bins) {
  const events = []
  for (const [index, bin] of bins.entries()) {
    const { rf, auth, lamp } = classify(bin)
    const type = auth
      ? 'Authenticity'
      : rf === 3
        ? 'Critical interference'
        : bin.counts['interference.unmitigated']
          ? 'Unmitigated'
          : bin.counts['interference.canceled']
            ? 'Canceled'
            : rf
              ? 'Interference warning'
              : lamp
                ? 'Lamp indication'
                : ''
    if (!type) continue
    const prev = events.at(-1)
    if (prev?.type === type && prev.index + 1 === index) {
      prev.end = bin.at
      prev.index = index
    } else events.push({ start: bin.at, end: bin.at, type, index })
  }
  return events.reverse()
}
