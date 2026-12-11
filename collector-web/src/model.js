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
  return { name: signals.some((signal) => signal.health_code === 1) ? 'Partly known' : 'Not decoded', tone: '', kind: 'unknown' }
}

// Presentation policy, independent of the decoded broadcast health. Review this
// source when GPS L5's service status changes; an unhealthy bit cannot identify
// the reason for the flag or establish navigation accuracy.
export const GPS_L5_SERVICE_STATUS = Object.freeze({
  phase: 'pre-operational',
  reviewed: '2026-10-14',
  source: 'https://www.gps.gov/civil-navigation-cnav-message',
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

// E6-B carries the Galileo High Accuracy Service, not a health report for the
// satellite sending it, and no Galileo message carries a health for E6. So an
// E6 row is named for what the satellite is sending, which the `has` feed
// knows (groupSatellites attaches it): the service's messages, with the
// status their pages carry, or dummy pages. Without that feed, or once the
// satellite's last page is five minutes old, the row says only what the
// signal is. None of these is a health state: they have their own kind, so
// they stay out of the health filters and the flag counts.
const HAS_RELAY_STATES = {
  operational: { name: 'Relaying HAS', tone: 'ok' },
  test: { name: 'HAS in test', tone: 'warning' },
  do_not_use: { name: 'HAS do not use', tone: 'error' },
}

export const isHASSignal = (signal) => signal.gnssid === 2 && signal.sigid === 8

function hasSignalState(signal) {
  const relay = signal.hasRelay
  const state = { kind: 'service', service: true, preOperational: false, receptionOnly: false }
  if (!relay) return { ...state, name: 'HAS signal', tone: '' }
  if (!relay.data) return { ...state, name: 'Dummy pages', tone: '' }
  // A status this page does not know is still a satellite relaying the service.
  return { ...state, ...(HAS_RELAY_STATES[relay.status] || { name: 'Relaying HAS', tone: '' }), hasStatus: relay.status }
}

export function signalHealth(signal, l5ServiceStatus = GPS_L5_SERVICE_STATUS) {
  if (isHASSignal(signal)) return hasSignalState(signal)
  const broadcast = health([signal])
  const preOperational = l5ServiceStatus.phase === 'pre-operational'
    && signal.gnssid === 0 && [6, 7].includes(signal.sigid)
  // Match only the known CNAV carrier-health flag, with a decoded, clear alert
  // bit. Missing evidence and additional warnings must remain in the flag view.
  const expectedFlag = preOperational
    && signal.health_code === 3 && signal.health_subcode === 1 && signal.health_issue_level === 2
    && signal.alert === false && signal.wn_mismatch !== true
    && signal.acc_index !== 15 && signal.acc_index !== -16
  if (expectedFlag) return { name: 'Pre-operational', tone: 'warning', kind: 'preoperational', preOperational, receptionOnly: false }

  if (signal.gnssid === 2) {
    const sis = galileoSISHealth(signal)
    if (sis?.tone === 'error') return { ...sis, preOperational, receptionOnly: false }
    if (signal.wn_mismatch === true) {
      return { name: 'Warning', tone: 'warning', kind: 'flagged', preOperational, receptionOnly: false, galileoSISStatus: sis?.galileoSISStatus }
    }
    if (signal.galileo_alert_page === true) {
      return { name: 'Alert page observed', tone: 'warning', kind: 'flagged', preOperational, receptionOnly: false, galileoAlertPage: true, galileoSISStatus: sis?.galileoSISStatus }
    }
    if (sis) return { ...sis, preOperational, receptionOnly: false }
  }

  // The collector serves health_code 0 for a signal it has received but whose
  // broadcast health it has not decoded: a signal with no decoder here, a page
  // the collector does not decode, or a health word still to arrive. Reception
  // is all such a row establishes, so it is named for that.
  // It is no claim about the satellite and takes no warning tone; health_code
  // remains the raw contract and is never rewritten here.
  if (broadcast.kind === 'unknown') {
    return { name: 'Reception only', tone: '', kind: 'receptiononly', preOperational, receptionOnly: true }
  }
  return { ...broadcast, preOperational, receptionOnly: false }
}

// The u-blox signal identifiers the feed serves beside each constellation's
// primary signal, as `gnssid:sigid`. GPS and QZSS number the two L2C components
// in opposite orders: GPS 3 is L2 CL and 4 is L2 CM, QZSS 4 is L2 CM and 5 is L2 CL.
const SIGNAL_NAMES = {
  '0:3': 'L2C L', '0:4': 'L2C M', '0:6': 'L5 I', '0:7': 'L5 Q',
  '2:3': 'E5a', '2:5': 'E5b', '2:8': 'E6',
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
  '2:3': 'E5a', '2:5': 'E5b', '2:8': 'E6',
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

// relays are the satellites the `has` feed lists as heard on E6 (hasService);
// an E6 row takes its satellite's entry as `hasRelay`, on a copy of the row.
export function groupSatellites(feed, relays = []) {
  const groups = new Map()
  const relayBySatellite = new Map(relays.map((relay) => [relay.svid, relay]))
  for (const row of Object.values(feed?.svs || {})) {
    if (!row || !isNumber(row.gnssid) || !isNumber(row.svid) || !isNumber(row.sigid)) continue
    const signal = isHASSignal(row) ? { ...row, hasRelay: relayBySatellite.get(row.svid) || null } : row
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
  // null until the collector has received a High Accuracy Service page.
  if (key === 'has' && (data.has === undefined || (data.has !== null && (typeof data.has !== 'object' || Array.isArray(data.has))))) return null
  return { data, time }
}

const HAS_STATUS_TONES = { operational: 'ok', test: 'warning', do_not_use: 'error', reserved: '' }

// The Galileo High Accuracy Service as the page shows it, from the `has` feed.
// elapsed is the age of the snapshot in seconds: every age grows by it, and a
// block of corrections is shown only while it is inside its own validity. null
// when the feed has no service to show.
export function hasService(data, elapsed = 0) {
  const has = data?.has
  if (!has || typeof has !== 'object' || !isNumber(has.last_page_s) || has.last_page_s < 0) return null
  const pageAge = has.last_page_s + elapsed
  // With no page for five minutes the last status describes the past.
  const heard = pageAge <= 300
  const status = heard && Object.hasOwn(HAS_STATUS_TONES, has.status) ? has.status : heard ? 'reserved' : 'silent'
  const block = (value) => {
    if (!value || !isNumber(value.age_s) || !isNumber(value.validity_s) || !isNumber(value.time)) return null
    return value.age_s + elapsed <= value.validity_s ? { time: value.time * 1000, validity: value.validity_s } : null
  }
  const blocks = { orbit: block(has.orbit), clock: block(has.clock), codeBias: block(has.code_bias) }
  const satellites = Object.entries(has.satellites && typeof has.satellites === 'object' ? has.satellites : {})
    .filter(([, satellite]) => satellite && isNumber(satellite.gnssid) && isNumber(satellite.svid))
    .map(([name, satellite]) => ({
      name,
      id: satellite.gnssid,
      svid: satellite.svid,
      orbit: blocks.orbit && satellite.orbit_state === 'ok' && [satellite.radial_m, satellite.in_track_m, satellite.cross_track_m].every(isNumber)
        ? { radial: satellite.radial_m, inTrack: satellite.in_track_m, crossTrack: satellite.cross_track_m } : null,
      orbitState: blocks.orbit ? satellite.orbit_state || '' : '',
      issue: blocks.orbit && isNumber(satellite.iod_ref) ? satellite.iod_ref : null,
      clock: blocks.clock && satellite.clock_state === 'ok' && isNumber(satellite.clock_m) ? satellite.clock_m : null,
      clockState: blocks.clock ? satellite.clock_state || '' : '',
      codeBiases: blocks.codeBias && satellite.code_bias_m && typeof satellite.code_bias_m === 'object'
        ? Object.entries(satellite.code_bias_m).filter(([, bias]) => isNumber(bias)).map(([signal, bias]) => ({ signal, bias })) : [],
    }))
    .filter((satellite) => satellite.orbitState || satellite.clockState || satellite.codeBiases.length)
    .sort((left, right) => left.id - right.id || left.svid - right.svid)
  const relays = Object.entries(has.relays && typeof has.relays === 'object' ? has.relays : {})
    .filter(([, relay]) => relay && isNumber(relay.svid) && isNumber(relay.last_seen_s) && relay.last_seen_s + elapsed <= 300)
    .map(([name, relay]) => ({ name, svid: relay.svid, data: relay.data === true, status: relay.data === true && typeof relay.status === 'string' ? relay.status : '' }))
    .sort((left, right) => left.svid - right.svid)
  const corrected = [...new Set(satellites.map((satellite) => satellite.id))]
    .map((id) => ({ id, count: satellites.filter((satellite) => satellite.id === id).length }))
  return {
    status,
    tone: status === 'silent' ? 'warning' : HAS_STATUS_TONES[status],
    pageAge,
    messageAge: isNumber(has.last_message_s) && has.last_message_s >= 0 ? has.last_message_s + elapsed : null,
    blocks,
    satellites,
    corrected,
    // Satellites the service itself tells its users to leave out.
    excluded: satellites.filter((satellite) => satellite.clockState === 'do_not_use').map((satellite) => satellite.name),
    relays,
    relaying: relays.filter((relay) => relay.data).length,
  }
}
