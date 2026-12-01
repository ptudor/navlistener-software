export const SYSTEMS = [
  { id: 0, key: 'gps', name: 'GPS', primary: 'L1 C/A' },
  { id: 2, key: 'galileo', name: 'Galileo', primary: 'E1' },
  { id: 3, key: 'beidou', name: 'BeiDou', primary: 'B1I' },
  { id: 6, key: 'glonass', name: 'GLONASS', primary: 'L1OF' },
  { id: 5, key: 'qzss', name: 'QZSS', primary: 'L1 C/A' },
  { id: 7, key: 'navic', name: 'NavIC', primary: 'L5' },
  { id: 1, key: 'sbas', name: 'SBAS', primary: 'L1' },
]

const byID = new Map(SYSTEMS.map((system) => [system.id, system]))

export const isNumber = (value) => typeof value === 'number' && Number.isFinite(value)
export const count = (value) => (isNumber(value) && value >= 0 ? value.toLocaleString('en-US') : '—')
export const systemFor = (id) => byID.get(id) || { id, key: 'sbas', name: 'Other', primary: 'Primary signal' }
export const systemColor = (system) => `var(--${system.key})`

export function duration(seconds) {
  if (!isNumber(seconds) || seconds < 0) return 'Unknown'
  if (seconds < 60) return `${Math.floor(seconds)}s`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${Math.floor(seconds % 60)}s`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`
  return `${Math.floor(seconds / 86400)}d ${Math.floor((seconds % 86400) / 3600)}h`
}

export function utc(time) {
  return `${new Date(time).toLocaleTimeString('en-GB', { timeZone: 'UTC', hour12: false })} UTC`
}

export function stamp(time) {
  return new Date(time).toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC')
}

export function health(signals) {
  if (signals.some((signal) => signal.health_code === 3)) return { name: 'Do not use', tone: 'error', kind: 'flagged' }
  if (signals.some((signal) => signal.health_code === 2 || signal.health_issue_level === 2)) return { name: 'Not OK', tone: 'error', kind: 'flagged' }
  if (signals.some((signal) => signal.health_issue_level === 1 || signal.alert === true)) return { name: 'Warning', tone: 'warning', kind: 'flagged' }
  if (signals.every((signal) => signal.health_code === 1)) return { name: 'OK', tone: 'ok', kind: 'ok' }
  return { name: signals.some((signal) => signal.health_code === 1) ? 'Partly known' : 'Unknown', tone: '', kind: 'unknown' }
}

// Presentation policy, independent of the decoded broadcast health. Review this
// source when GPS L5's service status changes; an unhealthy bit cannot identify
// the reason for the flag or establish navigation accuracy.
export const GPS_L5_SERVICE_STATUS = Object.freeze({
  phase: 'pre-operational',
  reviewed: '2026-10-14',
  source: 'https://www.gps.gov/civil-navigation-cnav-message',
})

// Presentation policy for verified Galileo E5 reception whose signal-specific
// broadcast health has not been decoded into this row. Retire this exception as
// each E5 ingest path gains complete health decoding; health_code remains the
// raw contract and is never rewritten here.
export const GALILEO_E5_RECEPTION_STATUS = Object.freeze({
  phase: 'reception-only',
  reviewed: '2026-12-01',
})

function galileoSISHealth(signal) {
  switch (signal.galileo_sis_status) {
    case 'healthy':
      return { name: 'OK', tone: 'ok', kind: 'ok', galileoSISStatus: 'healthy' }
    case 'extended_operations':
      return { name: 'Extended operations', tone: 'warning', kind: 'galileoeom', galileoSISStatus: 'extended_operations', galileoEOM: true }
    case 'marginal': {
      let name = 'Marginal'
      if (signal.galileo_dvs === 1 && signal.acc_index !== 255) name = 'Working without guarantee'
      if (signal.galileo_dvs !== 1 && signal.acc_index === 255) name = 'No accuracy prediction'
      return { name, tone: 'warning', kind: 'flagged', galileoSISStatus: 'marginal' }
    }
    case 'unhealthy': {
      let name = 'Unhealthy'
      if (signal.galileo_dummy === true) name = 'Dummy navigation'
      else if (signal.galileo_shs === 1) name = 'Out of service'
      else if (signal.galileo_shs === 3) name = 'In test'
      return { name, tone: 'error', kind: 'flagged', galileoSISStatus: 'unhealthy' }
    }
    case 'inconsistent':
      return { name: 'Inconsistent status', tone: 'error', kind: 'flagged', galileoSISStatus: 'inconsistent' }
    default:
      return null
  }
}

export function signalHealth(signal, l5ServiceStatus = GPS_L5_SERVICE_STATUS, galileoE5Status = GALILEO_E5_RECEPTION_STATUS) {
  const broadcast = health([signal])
  const preOperational = l5ServiceStatus.phase === 'pre-operational'
    && signal.gnssid === 0 && [6, 7].includes(signal.sigid)
  // Match only the known CNAV carrier-health flag, with a decoded, clear alert
  // bit. Missing evidence and additional warnings must remain in the flag view.
  const expectedFlag = preOperational
    && signal.health_code === 3 && signal.health_subcode === 1 && signal.health_issue_level === 2
    && signal.alert === false && signal.wn_mismatch !== true
    && signal.acc_index !== 15 && signal.acc_index !== -16
  if (expectedFlag) return { name: 'Pre-operational', tone: 'warning', kind: 'preoperational', preOperational, galileoE5Exception: false }

  if (signal.gnssid === 2) {
    const sis = galileoSISHealth(signal)
    if (sis?.tone === 'error') return { ...sis, preOperational, galileoE5Exception: false }
    if (signal.wn_mismatch === true) {
      return { name: 'Warning', tone: 'warning', kind: 'flagged', preOperational, galileoE5Exception: false, galileoSISStatus: sis?.galileoSISStatus }
    }
    if (signal.galileo_alert_page === true) {
      return { name: 'Alert page observed', tone: 'warning', kind: 'flagged', preOperational, galileoE5Exception: false, galileoAlertPage: true, galileoSISStatus: sis?.galileoSISStatus }
    }
    if (sis) return { ...sis, preOperational, galileoE5Exception: false }
  }

  const galileoE5Exception = galileoE5Status.phase === 'reception-only'
    && signal.gnssid === 2 && [3, 5].includes(signal.sigid)
    && signal.health_code === 0
  if (galileoE5Exception && broadcast.kind === 'unknown') {
    return { name: 'Reception only', tone: 'warning', kind: 'receptiononly', preOperational, galileoE5Exception }
  }
  return { ...broadcast, preOperational, galileoE5Exception }
}

// The u-blox signal identifiers the feed serves beside each constellation's
// primary signal, as `gnssid:sigid`. GPS and QZSS number the two L2C components
// in opposite orders: GPS 3 is L2 CL and 4 is L2 CM, QZSS 4 is L2 CM and 5 is L2 CL.
const SIGNAL_NAMES = {
  '0:3': 'L2C L', '0:4': 'L2C M', '0:6': 'L5 I', '0:7': 'L5 Q',
  '2:3': 'E5a', '2:5': 'E5b',
  '3:2': 'B2I', '3:4': 'B3I', '3:8': 'B2a',
  '5:4': 'L2C M', '5:5': 'L2C L', '5:8': 'L5 I', '5:9': 'L5 Q', '5:12': 'L1 C/B',
  '6:2': 'L2OF',
}

export function signalName(signal) {
  return SIGNAL_NAMES[`${signal.gnssid}:${signal.sigid}`]
    || (signal.sigid === 0 ? systemFor(signal.gnssid).primary : `Signal ${signal.sigid}`)
}

// A receiver's capability names a signal as a whole, in the collector's canonical
// numbering, where a satellite row names the component that carries the message.
const CAPABILITY_NAMES = {
  '0:3': 'L2C', '0:6': 'L5',
  '2:3': 'E5a', '2:5': 'E5b',
  '3:2': 'B2I', '3:4': 'B3I', '3:5': 'B1C', '3:8': 'B2a',
  '5:1': 'L1S', '5:4': 'L2C', '5:8': 'L5', '5:12': 'L1 C/B',
  '6:2': 'L2OF',
}

export function capabilityName(capability) {
  return CAPABILITY_NAMES[`${capability.gnss}:${capability.sig}`]
    || (capability.sig === 0 ? systemFor(capability.gnss).primary : `Signal ${capability.sig}`)
}

// Average frames a minute since the signal was first observed (epoch seconds), so
// receivers compare whatever their time in the feed. null until a minute has passed.
export function framesPerMinute(capability, now) {
  if (!isNumber(capability.count) || capability.count < 0 || !isNumber(capability.first_seen) || capability.first_seen <= 0 || !isNumber(now)) return null
  const minutes = (now - capability.first_seen) / 60
  return minutes >= 1 ? capability.count / minutes : null
}

// How much of the sky a receiver hears: satellites in the last minute and the most
// at once over the window the collector has sampled. null when the feed has neither.
export function skyView(observer) {
  const sky = observer?.satellites
  if (!sky || !isNumber(sky.heard) || sky.heard < 0 || !isNumber(sky.peak) || sky.peak < sky.heard) return null
  const window = isNumber(sky.peak_window_s) && sky.peak_window_s >= 0 ? sky.peak_window_s : 0
  return { heard: sky.heard, peak: sky.peak, window, day: window >= 85500 }
}

export function groupSatellites(feed) {
  const groups = new Map()
  for (const signal of Object.values(feed?.svs || {})) {
    if (!signal || !isNumber(signal.gnssid) || !isNumber(signal.svid) || !isNumber(signal.sigid)) continue
    const key = `${signal.gnssid}-${signal.svid}`
    if (!groups.has(key)) {
      groups.set(key, {
        key,
        name: signal.name || `${systemFor(signal.gnssid).name} ${signal.svid}`,
        id: signal.gnssid,
        svid: signal.svid,
        signals: [],
      })
    }
    groups.get(key).signals.push(signal)
  }

  const satellites = [...groups.values()].sort((left, right) => left.id - right.id || left.svid - right.svid)
  for (const satellite of satellites) {
    satellite.signals.sort((left, right) => left.sigid - right.sigid)
    satellite.healthKinds = [...new Set(satellite.signals.map((signal) => signalHealth(signal).kind))]
  }
  return satellites
}

export function validateEnvelope(key, envelope) {
  const data = envelope?.data
  const time = Date.parse(envelope?.time)
  if (envelope?.ok !== true || !data || typeof data !== 'object' || !Number.isFinite(time) || !String(data.schema).startsWith('2.')) return null
  if (data.audience !== 'public') return null
  if (key === 'svs' && (!data.svs || typeof data.svs !== 'object' || Array.isArray(data.svs))) return null
  if (key === 'observers' && !Array.isArray(data.observers)) return null
  if (key === 'global' && !['total_live_svs', 'total_live_signals', 'total_live_receivers'].every((field) => isNumber(data[field]) && data[field] >= 0)) return null
  return { data, time }
}
