import assert from 'node:assert/strict'
import test from 'node:test'

import { capabilityName, duration, framesPerMinute, groupSatellites, hasService, health, isHASSignal, isL1SSignal, l1sService, sensorName, signalHealth, signalName, skyView, validateEnvelope } from '../src/model.js'

test('rail labels use the reported channel and localized rail, with a verbatim fallback', () => {
  const t = key => ({
    'receiver.rails.input': 'Entrée 5 V',
    'receiver.rails.gnss': 'GNSS + antenne',
    'receiver.rails.system': 'ESP32 + logique du panneau',
  })[key]
  const sensor = 'label from collector'
  assert.equal(sensorName({ sensor, channel: 1, rail: '+5V' }, t), 'INA3221 CH1 (Entrée 5 V)')
  assert.equal(sensorName({ sensor, channel: 2, rail: '3V3_GNSS' }, t), 'INA3221 CH2 (GNSS + antenne)')
  assert.equal(sensorName({ sensor, channel: 3, rail: '3V3_SYS' }, t), 'INA3221 CH3 (ESP32 + logique du panneau)')
  for (const row of [{}, { channel: 2 }, { channel: 3, rail: 'future' }, { channel: 0, rail: '+5V' }]) {
    assert.equal(sensorName({ sensor, ...row }, t), sensor)
  }
})

test('satellites retain every signal health category and reception age', () => {
  const satellites = groupSatellites({ svs: {
    second: { gnssid: 2, svid: 12, sigid: 3, name: 'E12', health_code: 1, last_seen_s: 7 },
    first: { gnssid: 0, svid: 3, sigid: 0, name: 'G03', health_code: 1, last_seen_s: 4 },
    warning: { gnssid: 0, svid: 3, sigid: 2, name: 'G03', health_issue_level: 1, last_seen_s: 9 },
  } })
  assert.deepEqual(satellites.map(({ key }) => key), ['0-3', '2-12'])
  assert.deepEqual(satellites[0].healthKinds, ['ok', 'flagged'])
  assert.deepEqual(satellites[0].signals.map(({ last_seen_s }) => last_seen_s), [4, 9])
  assert.deepEqual(satellites[0].signals.map(({ sigid }) => sigid), [0, 2])
})

const l5Flag = Object.freeze({
  gnssid: 0, svid: 6, sigid: 6, name: 'G06',
  health_code: 3, health_subcode: 1, health_issue_level: 2, alert: false,
  acc_index: 0, last_seen_s: 48,
})

test('GPS L5 pre-operational context preserves the broadcast health', () => {
  for (const sigid of [6, 7]) {
    const signal = Object.freeze({ ...l5Flag, sigid })
    assert.equal(signalHealth(signal).name, 'Pre-operational')
    assert.equal(signalHealth(signal).kind, 'preoperational')
    assert.equal(health([signal]).name, 'Do not use')
    assert.equal(signal.health_code, 3)
    assert.equal(signal.health_subcode, 1)
  }
})

test('the L5 service policy is scoped to GPS L5 and can be retired', () => {
  for (const signal of [
    { ...l5Flag, sigid: 0 },
    { ...l5Flag, sigid: 3 },
    { ...l5Flag, sigid: 4 },
    { ...l5Flag, gnssid: 5, sigid: 8 },
    { ...l5Flag, gnssid: 5, sigid: 9 },
    { ...l5Flag, gnssid: 7, sigid: 0 },
  ]) {
    assert.equal(signalHealth(signal).kind, 'flagged')
    assert.equal(signalHealth(signal).preOperational, false)
  }
  const operational = signalHealth(l5Flag, { phase: 'operational' })
  assert.equal(operational.kind, 'flagged')
  assert.equal(operational.preOperational, false)
})

test('additional L5 alerts and missing evidence remain flagged', () => {
  for (const change of [
    { alert: true },
    { alert: undefined },
    { wn_mismatch: true },
    { acc_index: 15 },
    { acc_index: -16 },
    { health_subcode: undefined },
    { health_subcode: 2 },
    { health_issue_level: undefined },
    { health_code: 2 },
  ]) {
    assert.equal(signalHealth({ ...l5Flag, ...change }).kind, 'flagged', JSON.stringify(change))
  }
  assert.equal(signalHealth({ gnssid: 0, sigid: 6, health_code: 0 }).kind, 'receptiononly')
  assert.equal(signalHealth({ ...l5Flag, health_code: 1, health_subcode: 0, health_issue_level: 0 }).kind, 'ok')
})

test('a received signal without decoded health is reception only in every constellation', () => {
  for (const [gnssid, sigid] of [
    [0, 0], [0, 4], [2, 0], [2, 3], [2, 5], [3, 0], [3, 2], [3, 4], [3, 8], [5, 0], [6, 0], [6, 2],
  ]) {
    const signal = Object.freeze({ gnssid, svid: 21, sigid, health_code: 0, health_issue_level: 0, health_subcode: 0, last_seen_s: 7 })
    const presented = signalHealth(signal)
    assert.equal(presented.name, 'Reception only', `${gnssid}:${sigid}`)
    assert.equal(presented.kind, 'receptiononly', `${gnssid}:${sigid}`)
    assert.equal(presented.tone, '', `${gnssid}:${sigid}`)
    assert.equal(presented.receptionOnly, true, `${gnssid}:${sigid}`)
    assert.equal(health([signal]).name, 'Not decoded')
    assert.equal(signal.health_code, 0)
  }
})

test('reception only never hides decoded health or additional flags', () => {
  for (const [signal, kind] of [
    [{ gnssid: 2, sigid: 3, health_code: 1 }, 'ok'],
    [{ gnssid: 2, sigid: 5, health_code: 2 }, 'flagged'],
    [{ gnssid: 2, sigid: 5, health_code: 0, alert: true }, 'flagged'],
    [{ gnssid: 2, sigid: 0, health_code: 0, galileo_alert_page: true }, 'flagged'],
    [{ gnssid: 3, sigid: 0, health_code: 1 }, 'ok'],
    [{ gnssid: 3, sigid: 8, health_code: 3 }, 'flagged'],
    [{ gnssid: 3, sigid: 4, health_code: 0, health_issue_level: 1 }, 'flagged'],
    [{ gnssid: 6, sigid: 0, health_code: 2 }, 'flagged'],
    [{ gnssid: 6, sigid: 2, health_code: 0, wn_mismatch: true, alert: true }, 'flagged'],
  ]) {
    const presented = signalHealth(signal)
    assert.equal(presented.kind, kind, JSON.stringify(signal))
    assert.equal(presented.receptionOnly, false, JSON.stringify(signal))
  }
})

test('Galileo SIS states retain their exact operational meaning and precedence', () => {
  const base = { gnssid: 2, sigid: 0, health_subcode: 0, health_issue_level: 0 }
  assert.deepEqual(
    { name: signalHealth({ ...base, health_code: 1, galileo_sis_status: 'healthy', galileo_shs: 0, galileo_dvs: 0 }).name,
      kind: signalHealth({ ...base, health_code: 1, galileo_sis_status: 'healthy', galileo_shs: 0, galileo_dvs: 0 }).kind },
    { name: 'OK', kind: 'ok' },
  )
  const eom = signalHealth({ ...base, health_code: 2, health_issue_level: 1, galileo_sis_status: 'extended_operations', galileo_shs: 2, galileo_dvs: 0, acc_index: 125 })
  assert.equal(eom.name, 'Extended operations')
  assert.equal(eom.kind, 'galileoeom')
  assert.equal(eom.galileoEOM, true)
  assert.equal(signalHealth({ ...base, health_code: 2, galileo_sis_status: 'marginal', galileo_shs: 0, galileo_dvs: 1, acc_index: 0 }).name, 'Working without guarantee')
  assert.equal(signalHealth({ ...base, health_code: 2, galileo_sis_status: 'marginal', galileo_shs: 0, galileo_dvs: 0, acc_index: 255 }).name, 'No accuracy prediction')
  assert.equal(signalHealth({ ...base, health_code: 3, galileo_sis_status: 'unhealthy', galileo_shs: 1 }).name, 'Out of service')
  assert.equal(signalHealth({ ...base, health_code: 3, galileo_sis_status: 'unhealthy', galileo_shs: 3 }).name, 'In test')
  assert.equal(signalHealth({ ...base, health_code: 3, galileo_sis_status: 'unhealthy', galileo_dummy: true }).name, 'Dummy navigation')
  assert.equal(signalHealth({ ...base, health_code: 2, galileo_sis_status: 'inconsistent' }).name, 'Inconsistent status')
  assert.equal(signalHealth({ ...base, health_code: 1, galileo_sis_status: 'healthy', galileo_alert_page: true }).name, 'Alert page observed')
  assert.equal(signalHealth({ ...base, health_code: 3, galileo_sis_status: 'unhealthy', galileo_shs: 1, galileo_alert_page: true }).name, 'Out of service')
  assert.equal(signalHealth({ ...base, health_code: 1, galileo_sis_status: 'healthy', osnma_data_status: 'distributing' }).name, 'OK')
  assert.equal(signalHealth({ ...base, health_code: 2, galileo_sis_status: 'extended_operations', wn_mismatch: true }).kind, 'flagged')
})

test('mixed signal filters distinguish L5 context from other flags without hiding either', () => {
  const l1 = { ...l5Flag, sigid: 0, health_code: 1, health_subcode: 0, health_issue_level: 0, last_seen_s: 3600 }
  const feed = { svs: { l1, l5: l5Flag } }
  const before = JSON.stringify(feed)
  const [satellite] = groupSatellites(feed)
  assert.deepEqual(satellite.healthKinds, ['ok', 'preoperational'])
  assert.deepEqual(satellite.signals.map(({ last_seen_s }) => last_seen_s), [3600, 48])
  assert.equal(JSON.stringify(feed), before)

  const [flagged] = groupSatellites({ svs: { l1: { ...l1, health_code: 3 }, l5: l5Flag } })
  assert.deepEqual(flagged.healthKinds, ['flagged', 'preoperational'])
})

test('satellite filters retain reception-only signals beside decoded health', () => {
  const satellites = groupSatellites({ svs: {
    e1: { gnssid: 2, svid: 21, sigid: 0, health_code: 1 },
    e5a: { gnssid: 2, svid: 21, sigid: 3, health_code: 0 },
    e5b: { gnssid: 2, svid: 21, sigid: 5, health_code: 0 },
    b1i: { gnssid: 3, svid: 19, sigid: 0, health_code: 1 },
    b3i: { gnssid: 3, svid: 19, sigid: 4, health_code: 0 },
    b2a: { gnssid: 3, svid: 19, sigid: 8, health_code: 0 },
    heardOnly: { gnssid: 3, svid: 36, sigid: 0, health_code: 0 },
    l1of: { gnssid: 6, svid: 5, sigid: 0, health_code: 1 },
    l2of: { gnssid: 6, svid: 5, sigid: 2, health_code: 0 },
  } })
  assert.deepEqual(satellites.map(({ name, healthKinds }) => [name, healthKinds]), [
    ['Galileo 21', ['ok', 'receptiononly']],
    ['BeiDou 19', ['ok', 'receptiononly']],
    ['BeiDou 36', ['receptiononly']],
    ['GLONASS 5', ['ok', 'receptiononly']],
  ])
})

test('satellite filters retain Galileo extended operations as its own condition', () => {
  const [satellite] = groupSatellites({ svs: {
    e1: { gnssid: 2, svid: 12, sigid: 0, health_code: 2, health_issue_level: 1, galileo_sis_status: 'extended_operations', galileo_shs: 2, galileo_dvs: 0, acc_index: 125 },
  } })
  assert.deepEqual(satellite.healthKinds, ['galileoeom'])
})

test('GPS and QZSS CNAV signals use carrier names with distinct components', () => {
  for (const [gnssid, sigid, expected] of [
    [0, 0, 'L1 C/A'], [0, 3, 'L2C L'], [0, 4, 'L2C M'], [0, 6, 'L5 I'], [0, 7, 'L5 Q'],
    [5, 4, 'L2C M'], [5, 5, 'L2C L'], [5, 8, 'L5 I'], [5, 9, 'L5 Q'], [5, 12, 'L1 C/B'], [5, 64, 'L6D'], [5, 65, 'L6E'],
    [2, 0, 'E1'], [2, 3, 'E5a'], [2, 5, 'E5b'], [3, 0, 'B1I'], [3, 2, 'B2I'], [3, 4, 'B3I'], [3, 8, 'B2a'],
    [6, 0, 'L1OF'], [6, 2, 'L2OF'], [0, 99, 'Signal 99'],
  ]) assert.equal(signalName({ gnssid, sigid }), expected)
})

test('receiver capabilities name whole signals and report a rate with a unit of time', () => {
  for (const [gnss, sig, expected] of [
    [0, 0, 'L1 C/A'], [0, 3, 'L2C'], [0, 6, 'L5'], [1, 0, 'L1'], [2, 0, 'E1'], [2, 3, 'E5a'], [2, 5, 'E5b'],
    [3, 0, 'B1I'], [3, 2, 'B2I'], [3, 4, 'B3I'], [3, 8, 'B2a'], [5, 4, 'L2C'], [5, 12, 'L1 C/B'], [5, 64, 'L6D'], [5, 65, 'L6E'], [6, 0, 'L1OF'], [6, 2, 'L2OF'],
    [7, 0, 'L5'], [0, 99, 'Signal 99'],
  ]) assert.equal(capabilityName({ gnss, sig }), expected)
  const now = 1_800_000_600
  assert.equal(framesPerMinute({ count: 177, first_seen: now - 600 }, now), 17.7)
  assert.equal(framesPerMinute({ count: 5, first_seen: now - 30 }, now), null, 'under a minute of history')
  for (const capability of [{ count: 5 }, { first_seen: now - 600 }, { count: -1, first_seen: now - 600 }, { count: 5, first_seen: 0 }]) {
    assert.equal(framesPerMinute(capability, now), null)
  }
})

test('a receiver card reports the sky it hears only from a complete feed value', () => {
  assert.deepEqual(skyView({ satellites: { heard: 9, peak: 14, peak_window_s: 86400 } }), { heard: 9, peak: 14, window: 86400, day: true })
  assert.deepEqual(skyView({ satellites: { heard: 9, peak: 9, peak_window_s: 5400 } }), { heard: 9, peak: 9, window: 5400, day: false })
  assert.deepEqual(skyView({ satellites: { heard: 0, peak: 3 } }), { heard: 0, peak: 3, window: 0, day: false })
  for (const observer of [{}, null, { satellites: null }, { satellites: { heard: '9', peak: 14 } }, { satellites: { heard: 9 } },
    { satellites: { heard: 9, peak: 3 } }, { satellites: { heard: -1, peak: 3 } }]) {
    assert.equal(skyView(observer), null)
  }
})

test('public v2 envelope validation keeps malformed and private feeds out', () => {
  const envelope = { ok: true, time: '2026-09-30T12:00:00Z', data: { schema: '2.1', audience: 'public', total_live_svs: 1, total_live_signals: 2, total_live_receivers: 1 } }
  assert.ok(validateEnvelope('global', envelope))
  assert.equal(validateEnvelope('global', { ...envelope, data: { ...envelope.data, audience: 'private' } }), null)
  assert.equal(validateEnvelope('observers', envelope), null)
})

test('age and broadcast health formatting preserve dashboard semantics', () => {
  assert.equal(duration(3665), '1h 1m')
  assert.equal(health([{ health_code: 3 }]).name, 'Do not use')
  assert.equal(health([{ health_code: 1 }]).kind, 'ok')
})

const hasFeed = Object.freeze({ has: {
  status: 'operational', last_page: 1000, last_page_s: 2, last_message: 995, last_message_s: 7,
  relays: {
    E36: { svid: 36, last_seen_s: 2, data: true, last_data_s: 2, status: 'operational' },
    E05: { svid: 5, last_seen_s: 1, data: false },
    E02: { svid: 2, last_seen_s: 280, data: true, last_data_s: 280, status: 'operational' },
  },
  mask_id: 20, iod_set_id: 1,
  orbit: { time: 900, age_s: 100, validity_s: 300, mask_id: 20, iod_set_id: 1 },
  clock: { time: 990, age_s: 10, validity_s: 60, mask_id: 20, iod_set_id: 1 },
  code_bias: { time: 900, age_s: 100, validity_s: 3600, mask_id: 20, iod_set_id: 1 },
  systems: [{ gnssid: 0, satellites: 2, signals: ['L1 C/A'], nav_message: 0 }, { gnssid: 2, satellites: 1, signals: ['E1-C'], nav_message: 0 }],
  satellites: {
    E36: { gnssid: 2, svid: 36, iod_ref: 107, orbit_state: 'ok', radial_m: -0.21, in_track_m: 0.224, cross_track_m: 0.184, clock_state: 'ok', clock_m: -0.2675, code_bias_m: { 'E1-C': 1.94 } },
    G12: { gnssid: 0, svid: 12, iod_ref: 0, orbit_state: 'not_available', clock_state: 'not_available' },
    G05: { gnssid: 0, svid: 5, iod_ref: 68, orbit_state: 'ok', radial_m: -0.045, in_track_m: 0.32, cross_track_m: -0.52, clock_state: 'do_not_use' },
  },
} })

test('the High Accuracy Service view orders satellites and keeps what the service withholds', () => {
  const view = hasService(hasFeed)
  assert.equal(view.status, 'operational')
  assert.equal(view.tone, 'ok')
  assert.equal(view.messageAge, 7)
  assert.deepEqual(view.satellites.map(({ name }) => name), ['G05', 'G12', 'E36'])
  assert.deepEqual(view.corrected, [{ id: 0, count: 2 }, { id: 2, count: 1 }])
  const [g05, g12, e36] = view.satellites
  assert.deepEqual(e36.orbit, { radial: -0.21, inTrack: 0.224, crossTrack: 0.184 })
  assert.equal(e36.issue, 107)
  assert.equal(e36.clock, -0.2675)
  assert.deepEqual(e36.codeBiases, [{ signal: 'E1-C', bias: 1.94 }])
  // Not available is a state the service sent, not a zero correction.
  assert.equal(g12.orbit, null)
  assert.equal(g12.orbitState, 'not_available')
  assert.equal(g12.clock, null)
  assert.equal(g05.clockState, 'do_not_use')
  assert.deepEqual(view.excluded, ['G05'])
  // Relays are the satellites heard in the last five minutes; one sends dummy pages.
  assert.deepEqual(view.relays.map(({ name, data, status }) => [name, data, status]), [['E02', true, 'operational'], ['E05', false, ''], ['E36', true, 'operational']])
  assert.equal(view.relaying, 2)
})

test('High Accuracy Service corrections age out with the snapshot', () => {
  // The clock set is 10 s old and valid for 60: 51 s after the snapshot it has expired.
  const view = hasService(hasFeed, 51)
  assert.equal(view.blocks.clock, null)
  assert.ok(view.blocks.orbit)
  assert.equal(view.satellites.find(({ name }) => name === 'E36').clock, null)
  assert.equal(view.satellites.find(({ name }) => name === 'G05').clockState, '')
  assert.deepEqual(view.excluded, [])
  assert.deepEqual(view.relays.map(({ name }) => name), ['E05', 'E36'])
  // Past the orbit block too, the code biases still list their satellite.
  assert.deepEqual(hasService(hasFeed, 250).satellites.map(({ name }) => name), ['E36'])
  // Five minutes without a page: the last status is no longer the present one.
  const silent = hasService(hasFeed, 300)
  assert.equal(silent.status, 'silent')
  assert.equal(silent.tone, 'warning')
  assert.equal(silent.pageAge, 302)
  assert.deepEqual(silent.relays, [])
})

test('High Accuracy Service status keeps the broadcast meaning', () => {
  const withStatus = (status) => hasService({ has: { ...hasFeed.has, status } })
  assert.equal(withStatus('test').tone, 'warning')
  assert.equal(withStatus('do_not_use').tone, 'error')
  assert.equal(withStatus('reserved').tone, '')
  assert.equal(withStatus('something new').status, 'reserved')
  assert.equal(hasService({ has: null }), null)
  assert.equal(hasService(null), null)
  assert.equal(hasService({ has: { status: 'operational' } }), null)
})

test('the has envelope is null or an object and E6 is a named signal', () => {
  const envelope = { ok: true, time: '2026-12-10T12:00:00Z', data: { schema: '2.0', audience: 'public', has: null } }
  assert.ok(validateEnvelope('has', envelope))
  assert.ok(validateEnvelope('has', { ...envelope, data: { ...envelope.data, has: hasFeed.has } }))
  assert.equal(validateEnvelope('has', { ...envelope, data: { schema: '2.0', audience: 'public' } }), null)
  assert.equal(validateEnvelope('has', { ...envelope, data: { ...envelope.data, has: [] } }), null)
  assert.equal(validateEnvelope('has', { ...envelope, data: { ...envelope.data, audience: 'private' } }), null)
  assert.equal(signalName({ gnssid: 2, sigid: 8 }), 'E6')
  assert.equal(capabilityName({ gnss: 2, sig: 8 }), 'E6')
})

test('an E6 row is named for what its satellite is sending, not for a health it cannot have', () => {
  const feed = Object.freeze({ svs: Object.freeze({
    e1: Object.freeze({ gnssid: 2, svid: 36, sigid: 0, name: 'E36', health_code: 1 }),
    relaying: Object.freeze({ gnssid: 2, svid: 36, sigid: 8, name: 'E36', health_code: 0, last_seen_s: 1 }),
    dummy: Object.freeze({ gnssid: 2, svid: 5, sigid: 8, name: 'E05', health_code: 0, last_seen_s: 2 }),
    silent: Object.freeze({ gnssid: 2, svid: 12, sigid: 8, name: 'E12', health_code: 0, last_seen_s: 1900 }),
  }) })
  const satellites = groupSatellites(feed, hasService(hasFeed).relays)
  const e6 = (svid) => satellites.find((satellite) => satellite.svid === svid).signals.find(isHASSignal)

  const relaying = signalHealth(e6(36))
  assert.deepEqual([relaying.name, relaying.tone, relaying.kind, relaying.hasStatus], ['Relaying HAS', 'ok', 'service', 'operational'])
  assert.equal(relaying.receptionOnly, false)
  const dummy = signalHealth(e6(5))
  assert.deepEqual([dummy.name, dummy.tone, dummy.kind, dummy.hasStatus], ['Dummy pages', '', 'service', undefined])
  // Not among the satellites heard in the last five minutes: only what the signal is.
  const silent = signalHealth(e6(12))
  assert.deepEqual([silent.name, silent.tone, silent.kind], ['HAS signal', '', 'service'])

  // It is a service state, so it is in no health category and hides no other signal's.
  assert.deepEqual(satellites.map(({ name, healthKinds }) => [name, healthKinds]), [['E05', ['service']], ['E12', ['service']], ['E36', ['ok', 'service']]])
  // The feed row is the contract and is left as served.
  assert.equal(feed.svs.relaying.health_code, 0)
  assert.equal('hasRelay' in feed.svs.relaying, false)
  assert.equal(e6(36).last_seen_s, 1)
})

test('an E6 row carries the status of the pages its satellite relays', () => {
  const row = { gnssid: 2, svid: 36, sigid: 8, health_code: 0 }
  const withStatus = (status) => signalHealth({ ...row, hasRelay: { svid: 36, data: true, status } })
  assert.deepEqual([withStatus('test').name, withStatus('test').tone], ['HAS in test', 'warning'])
  assert.deepEqual([withStatus('do_not_use').name, withStatus('do_not_use').tone], ['HAS do not use', 'error'])
  assert.deepEqual([withStatus('reserved').name, withStatus('reserved').tone, withStatus('reserved').kind], ['Relaying HAS', '', 'service'])
  // Without the has feed every E6 row still reads as a service signal, never as reception only.
  for (const satellite of groupSatellites({ svs: { a: row } })) {
    assert.deepEqual(satellite.signals.map((signal) => signalHealth(signal).name), ['HAS signal'])
  }
  assert.equal(signalHealth(row).receptionOnly, false)
  // Only Galileo's sigid 8 is the service signal: BeiDou's sigid 8 is B2a and keeps its health.
  assert.equal(isHASSignal({ gnssid: 3, sigid: 8 }), false)
  assert.equal(signalHealth({ gnssid: 3, svid: 19, sigid: 8, health_code: 0 }).name, 'Reception only')
  assert.equal(signalHealth({ gnssid: 3, svid: 19, sigid: 8, health_code: 1 }).name, 'OK')
})

// The `l1s` feed as the collector serves it: one satellite relaying, its
// augmentation set and two reports.
const l1sFeed = Object.freeze({ l1s: {
  last_message: 1796967834, last_message_s: 2,
  relays: {
    J03: { svid: 3, last_seen_s: 40, last_type: 0, test_mode: true },
    J02: { svid: 2, last_seen_s: 2, last_type: 50, test_mode: false, slas_s: 2, dc_report_s: 3, dcx_s: 4 },
    J07: { svid: 7, last_seen_s: 280, last_type: 63, test_mode: false },
  },
  slas: {
    satellite: 'J02', iodp: 2, iodi: 2, mask_age_s: 10,
    satellites: {
      J02: { gnssid: 5, svid: 2, augmented: true, iod: 53 },
      G04: { gnssid: 0, svid: 4, augmented: true, iod: 174 },
      G02: { gnssid: 0, svid: 2, augmented: false },
      G07: { gnssid: 0, svid: 7, augmented: true, iod: 49, unhealthy: true },
    },
    stations: {
      9: { code: 9, name: 'Tanegashima', lat: 30.55, lon: 130.94, height_m: 100, healthy: true, age_s: 20, iodi: 2,
        corrections_m: { J02: 4.48, G04: -0.12 }, excluded: ['G07'] },
      0: { code: 0, name: 'Sapporo', lat: 43.15, lon: 141.22, height_m: 50, healthy: true, age_s: 5, iodi: 2,
        corrections_m: { G04: -2.96, J02: 4, G99: 1 } },
      3: { code: 3, name: 'Hitachiota', lat: 36.58, lon: 140.55, height_m: 150, healthy: false, age_s: 8, iodi: 2 },
      6: { code: 6, name: 'Kobe', lat: 34.71, lon: 135.04, height_m: 200 },
      40: { code: 40 },
    },
  },
  report_terms: {
    source: 'IS-QZSS-DCR-016',
    disclaimer_of_liability: ['The Cabinet Office, Government of Japan…', '(1) …', '(2) …', '(3) …'],
    additional_terms_of_use: ['The term of “QSS”…', 'Subject to the following terms, you may redistribute…'],
  },
  reports: [
    { classification: 'regular', classification_code: 3, category: 'marine', category_code: 14, info_type: 'issue',
      issued: 1796956500, version: 1, first_seen: 1796967000, last_seen: 1796967831, last_seen_s: 5, relays: ['J02'],
      data: '7d8b14600151f92a5e154bccaaf1c00000000000000000000004e0' },
    { classification: 'maximum_priority', classification_code: 1, category: 'earthquake_early_warning', category_code: 1, info_type: 'cancellation',
      issued: 1796950000, version: 1, first_seen: 1796950010, last_seen: 1796950300, last_seen_s: 17536, relays: ['J02', 'J03'],
      data: '2d8b14600151f92a5e154bccaaf1c0000000000000000000000410' },
    { classification: 'reserved', classification_code: 5, category: 'unused', category_code: 13, info_type: 'reserved',
      version: 2, first_seen: 1796950010, last_seen: 1796950300, last_seen_s: 17536, relays: [],
      data: 'ad8b14600151f92a5e154bccaaf1c0000000000000000000000410' },
  ],
} })

test('the L1S view lists relays, the augmentation set in order and the reports as relayed', () => {
  const view = l1sService(l1sFeed)
  assert.deepEqual([view.status, view.tone, view.messageAge], ['relaying', 'ok', 2])
  assert.deepEqual(view.relays, [{ name: 'J02', svid: 2, testMode: false }, { name: 'J03', svid: 3, testMode: true }, { name: 'J07', svid: 7, testMode: false }])

  const slas = view.slas
  assert.equal(slas.satellite, 'J02')
  assert.deepEqual(slas.satellites.map(({ name, augmented, issue, unhealthy }) => [name, augmented, issue, unhealthy]),
    [['G02', false, null, false], ['G04', true, 174, false], ['G07', true, 49, true], ['J02', true, 53, false]])
  assert.deepEqual(slas.systems, [{ id: 0, count: 3 }, { id: 5, count: 1 }])
  assert.deepEqual(slas.unhealthySatellites, ['G07'])
  assert.deepEqual(slas.stations.map((station) => station.code), [0, 3, 6, 9, 40])
  const [sapporo, hitachiota, kobe, tanegashima, spare] = slas.stations
  // Corrections follow the mask's order, and one for a satellite outside it is dropped.
  assert.deepEqual(sapporo.corrections, [{ name: 'G04', value: -2.96 }, { name: 'J02', value: 4 }])
  assert.deepEqual(sapporo.position, { lat: 43.15, lon: 141.22, height: 50 })
  assert.deepEqual([tanegashima.corrections.map((c) => c.name), tanegashima.excluded], [['G04', 'J02'], ['G07']])
  // An unhealthy station's corrections are never shown; one with no message is not called healthy.
  assert.deepEqual([hitachiota.healthy, hitachiota.corrections], [false, []])
  assert.deepEqual([kobe.healthy, kobe.corrections, kobe.name], [null, [], 'Kobe'])
  assert.deepEqual([spare.name, spare.position, spare.healthy], ['', null, null])
  assert.equal(slas.correcting, 2)
  assert.deepEqual(slas.unhealthyStations, ['Hitachiota'])

  assert.deepEqual(view.reports.map(({ category, classification, tone, type, age, relays }) => [category, classification, tone, type, age, relays]), [
    ['marine', 'regular', '', 'issue', 5, ['J02']],
    ['earthquake_early_warning', 'maximum_priority', 'error', 'cancellation', 17536, ['J02', 'J03']],
    ['unused', 'reserved', '', 'reserved', 17536, []],
  ])
  assert.deepEqual([view.reports[0].issued, view.reports[2].issued, view.reports[2].categoryCode], [1796956500000, null, 13])
  // One of the three was relayed in the last five minutes.
  assert.equal(view.relayed, 1)
  // The same report with another transmission count is the same row.
  assert.equal(new Set(view.reports.map((report) => report.key)).size, 3)
})

test('the L1S augmentation set ages out with the snapshot', () => {
  // Thirty seconds on the health message has lapsed; the rest is inside its minute.
  const later = l1sService(l1sFeed, 31)
  assert.deepEqual(later.slas.unhealthySatellites, [])
  assert.equal(later.slas.satellites.find((satellite) => satellite.name === 'G04').issue, 174)
  assert.deepEqual(later.slas.stations.map((station) => [station.code, station.corrections.length]), [[0, 2], [3, 0], [6, 0], [9, 2], [40, 0]])
  // Tanegashima's message was twenty seconds old: forty-five seconds on it has lapsed, Sapporo's has not.
  const older = l1sService(l1sFeed, 45)
  assert.deepEqual(older.slas.stations.map((station) => [station.code, station.corrections.length, station.healthy]), [[0, 2, true], [3, 0, false], [6, 0, null], [9, 0, null], [40, 0, null]])
  // The mask was ten seconds old: fifty-one seconds on there is no set to read anything against.
  const stale = l1sService(l1sFeed, 51)
  assert.equal(stale.slas, null)
  assert.deepEqual([stale.status, stale.relays.map((relay) => relay.name)], ['relaying', ['J02', 'J03']])
  // Five minutes on no satellite is relaying, and a report's age has grown with the snapshot.
  const silent = l1sService(l1sFeed, 300)
  assert.deepEqual([silent.status, silent.tone, silent.relays, silent.relayed, silent.reports[0].age], ['silent', 'warning', [], 0, 305])
  assert.equal(silent.reports.length, 3)
})

test('L1S status follows the satellites heard and null feeds show nothing', () => {
  const only = (relays) => l1sService({ l1s: { ...l1sFeed.l1s, relays } })
  assert.equal(only({ J03: l1sFeed.l1s.relays.J03 }).status, 'test')
  assert.equal(only({ J02: l1sFeed.l1s.relays.J02, J03: l1sFeed.l1s.relays.J03 }).status, 'relaying')
  assert.equal(only({}).status, 'silent')
  assert.equal(l1sService({ l1s: null }), null)
  assert.equal(l1sService(null), null)
  assert.equal(l1sService({ l1s: { relays: {} } }), null)
  const bare = l1sService({ l1s: { last_message_s: 4000 } })
  assert.deepEqual([bare.status, bare.slas, bare.reports, bare.relays], ['silent', null, [], []])
})

test('the l1s envelope is null or an object, and L1S and B1C are named signals', () => {
  const envelope = { ok: true, time: '2026-12-11T06:00:00Z', data: { schema: '2.0', audience: 'public', l1s: null } }
  assert.ok(validateEnvelope('l1s', envelope))
  assert.ok(validateEnvelope('l1s', { ...envelope, data: { ...envelope.data, l1s: l1sFeed.l1s } }))
  assert.equal(validateEnvelope('l1s', { ...envelope, data: { schema: '2.0', audience: 'public' } }), null)
  assert.equal(validateEnvelope('l1s', { ...envelope, data: { ...envelope.data, l1s: [] } }), null)
  assert.equal(validateEnvelope('l1s', { ...envelope, data: { ...envelope.data, audience: 'private' } }), null)
  assert.equal(signalName({ gnssid: 5, sigid: 1 }), 'L1S')
  assert.equal(capabilityName({ gnss: 5, sig: 1 }), 'L1S')
  // B-CNAV1 is decoded from the B1C data component, sigid 6; a receiver's capability names the signal, 3:5.
  assert.equal(signalName({ gnssid: 3, sigid: 6 }), 'B1C')
  assert.equal(capabilityName({ gnss: 3, sig: 5 }), 'B1C')
})

test('an L1S row is named for what its satellite is sending', () => {
  const feed = Object.freeze({ svs: Object.freeze({
    lnav: Object.freeze({ gnssid: 5, svid: 2, sigid: 0, name: 'J02', health_code: 1 }),
    relaying: Object.freeze({ gnssid: 5, svid: 2, sigid: 1, name: 'J02', health_code: 0, last_seen_s: 2 }),
    testing: Object.freeze({ gnssid: 5, svid: 3, sigid: 1, name: 'J03', health_code: 0, last_seen_s: 40 }),
    silent: Object.freeze({ gnssid: 5, svid: 4, sigid: 1, name: 'J04', health_code: 0, last_seen_s: 1900 }),
    e6: Object.freeze({ gnssid: 2, svid: 36, sigid: 8, name: 'E36', health_code: 0, last_seen_s: 1 }),
  }) })
  const satellites = groupSatellites(feed, hasService(hasFeed).relays, l1sService(l1sFeed).relays)
  const l1s = (svid) => satellites.find((satellite) => satellite.id === 5 && satellite.svid === svid).signals.find(isL1SSignal)

  const relaying = signalHealth(l1s(2))
  assert.deepEqual([relaying.name, relaying.tone, relaying.kind, relaying.service, relaying.receptionOnly], ['Relaying L1S', 'ok', 'service', 'l1s', false])
  const testing = signalHealth(l1s(3))
  assert.deepEqual([testing.name, testing.tone, testing.kind], ['L1S in test', 'warning', 'service'])
  // Not among the satellites heard in the last five minutes: only what the signal is.
  const silent = signalHealth(l1s(4))
  assert.deepEqual([silent.name, silent.tone, silent.kind], ['L1S signal', '', 'service'])
  // Each service row knows which service it belongs to.
  const e6 = satellites.find((satellite) => satellite.id === 2).signals.find(isHASSignal)
  assert.equal(signalHealth(e6).service, 'has')

  // A service state is in no health category and hides no other signal's.
  assert.deepEqual(satellites.filter((satellite) => satellite.id === 5).map(({ name, healthKinds }) => [name, healthKinds]),
    [['J02', ['ok', 'service']], ['J03', ['service']], ['J04', ['service']]])
  // The feed row is the contract and is left as served.
  assert.equal('l1sRelay' in feed.svs.relaying, false)
  // Without the l1s feed an L1S row still reads as a service signal, never as reception only.
  assert.equal(signalHealth({ gnssid: 5, svid: 2, sigid: 1, health_code: 0 }).name, 'L1S signal')
  // Only QZSS's sigid 1 is L1S: BeiDou's sigid 1 keeps its own reading.
  assert.equal(isL1SSignal({ gnssid: 3, sigid: 1 }), false)
  assert.equal(signalHealth({ gnssid: 3, svid: 2, sigid: 1, health_code: 0 }).name, 'Reception only')
})

test('reports are shown only with the terms they are passed on under', () => {
  const view = l1sService(l1sFeed)
  assert.equal(view.terms.source, 'IS-QZSS-DCR-016')
  assert.equal(view.terms.disclaimer.length, 4)
  assert.equal(view.terms.additional.length, 2)
  assert.equal(view.reports.length, 3)
  // Without both texts the reports are withheld; the rest of the section stands.
  for (const report_terms of [undefined, null, {}, { ...l1sFeed.l1s.report_terms, additional_terms_of_use: [] },
    { ...l1sFeed.l1s.report_terms, disclaimer_of_liability: ['', '(1) …'] }, { ...l1sFeed.l1s.report_terms, disclaimer_of_liability: 'text' }]) {
    const withheld = l1sService({ l1s: { ...l1sFeed.l1s, report_terms } })
    assert.deepEqual([withheld.terms, withheld.reports, withheld.relayed], [null, [], 0])
    assert.equal(withheld.slas.satellite, 'J02')
  }
})

test('JMA and DCX report keys preserve the version and ignore retransmission metadata', () => {
  const body = { areas: [{ region: { code: 2020, name: '三陸沖西部' }, warning: { code: 21, name: '海上強風警報' } }] }
  const base = { ...l1sFeed.l1s.reports[0], body, data: '0'.repeat(51) + '400' }
  const dcx = { ...base, message_type: 'test', severity: 'severe', instruction: { code: 126 } }
  const snapshot = { l1s: { ...l1sFeed.l1s, reports: [base], dcx: [dcx], dcx_source: 'DCX / CAMF' } }
  const view = l1sService(snapshot)
  assert.equal(view.reports[0].body.areas[0].region.name, '三陸沖西部')
  assert.deepEqual([view.dcx[0].type, view.dcx[0].severity, view.dcxSource, view.relayed], ['test', 'severe', 'DCX / CAMF', 2])
  const changed = (data) => l1sService({ l1s: { ...snapshot.l1s, dcx: [{ ...dcx, data }] } }).dcx[0].key
  assert.equal(changed('ffc' + '0'.repeat(48) + '7f0'), view.dcx[0].key)
  assert.notEqual(changed('0'.repeat(51) + '800'), view.dcx[0].key)
  assert.notEqual(changed('003' + dcx.data.slice(3)), view.dcx[0].key)
  assert.equal(l1sService(snapshot, 86400).dcx.length, 0)
  assert.equal(l1sService(snapshot, 86400).reports.length, 0)
  assert.equal(l1sService({ l1s: { ...snapshot.l1s, report_terms: null } }).dcx.length, 1)
  assert.deepEqual(l1sService({ l1s: { ...snapshot.l1s, dcx: [null, { ...dcx, data: '?' }] } }).dcx, [])
})
