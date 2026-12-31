import assert from 'node:assert/strict'
import test from 'node:test'
import {
  authenticity,
  centerRows,
  fieldSummary,
  stationPath,
  bufferLoad,
  classify,
  current,
  dailyFlags,
  delivery,
  history,
  incidents,
  interference,
  intervals,
  maskNames,
  resetReason,
  securityLogs,
  session,
  stationSelector,
  unpack,
} from '../src/interference.js'

test('board reset codes distinguish power, software and watchdog evidence', () => {
  assert.equal(resetReason(1), 'Power-on')
  assert.equal(resetReason(3), 'Software reset')
  assert.equal(resetReason(6), 'Task watchdog')
  assert.equal(resetReason(9), 'Brownout')
  assert.equal(resetReason(14), 'Power glitch')
  assert.equal(resetReason(253), 'Unknown')
})

test('observation freshness is independent of an authenticated session', () => {
  const r = { delivery_time: 100, connected: 1 }
  assert.deepEqual(delivery(r, 219), { age: 119, stale: false, alarm: false })
  assert.deepEqual(delivery(r, 220), { age: 120, stale: true, alarm: true })
  assert.equal(delivery({ ...r, connected: 0 }, 101).alarm, true)
  assert.equal(delivery({ connected: 1 }, 220).age, null)
  assert.equal(delivery({ delivery_time: 999 }, 220).age, null)
})

function counter(measurement, state, values) {
  return { metric: { measurement, state }, values }
}

test('security log preserves transitions, coalesces repeated polls and retains a log before it cleared', async (t) => {
  const name = 'navlistener_receiver_security_event_timestamp_seconds'
  const gauge = (field) => ({ station: 'rx', field, slot: '0' })
  const event = (slot, transition) => ({
    __name__: name,
    station: 'rx',
    slot,
    detection: 'Jamming',
    transition,
  })
  const values = (first, second) => [
    [120, first],
    [180, second],
  ]
  const series = [
    { metric: gauge('siglog_count'), values: values('3', '3') },
    { metric: gauge('siglog_time'), values: values('116', '176') },
    { metric: event('0', 'Started'), values: values('-1', '-1') },
    { metric: event('1', 'Stopped'), values: values('96', '95') },
    { metric: event('2', 'Triggered'), values: values('96', '95') },
  ]
  const bins = intervals(series, 120, 180, 60)
  assert.deepEqual(incidents(bins), [])
  const rows = series.map(({ metric, values }) => ({ metric, value: values[1] }))
  t.mock.method(globalThis, 'fetch', async (path) => {
    const q = new URL(path, 'https://example.invalid').searchParams.get('query')
    assert.equal(q, 'navlistener_receiver_reading or ' + name + ' or navlistener_push_observers_up')
    return Response.json({ data: { result: rows } })
  })
  const live = (await current()).get('rx')
  assert.equal(securityLogs(live, bins).length, 1)
  const logs = securityLogs({ siglog_count: 0, siglog_time: 236 }, bins)
  assert.equal(logs.length, 2)
  assert.deepEqual(logs[0], { at: 236, count: 0, rows: [], complete: true })
  assert.equal(logs[1].at, 176)
  assert.deepEqual(
    logs[1].rows.map((e) => e.transition),
    ['Stopped', 'Triggered', 'Started'],
  )
  assert.equal(logs[1].rows.at(-1).time, -1)
  assert.deepEqual(securityLogs({}, []), [])
  assert.equal(securityLogs({ siglog_time: 116, siglog_count: 1 }, [])[0].complete, false)
  assert.equal(securityLogs({}, bins)[0].count, 3)
})

test('log entries are bounded and cannot create a current warning', () => {
  const entry = {
    __name__: 'navlistener_receiver_security_event_timestamp_seconds',
    station: 'r',
    detection: 'Replayed signals',
    transition: 'Triggered',
  }
  const r = unpack(
    ['0', '16', '999999999'].map((slot) => ({ metric: { ...entry, slot }, value: [100, '80'] })),
  ).get('r')
  assert.equal(r.events.length, 1)
  assert.equal(authenticity(r, 100).flagged, false)
  assert.deepEqual(securityLogs(r, []), [])
})

test('reports between scrapes survive, reset and missing interval stay unknown', () => {
  const bins = intervals(
    [
      counter('lamp', 'flashing', [
        [0, 0],
        [15, 1],
        [30, 0],
        [60, 0],
      ]),
      counter('cause', 'authenticity', [
        [0, 0],
        [15, 1],
        [30, 0],
        [60, 0],
      ]),
      counter('interference', 'canceled', [
        [0, 0],
        [15, 15],
        [30, 0],
        [60, 0],
      ]),
    ],
    15,
    60,
    15,
  )
  assert.equal(classify(bins[0]).lamp, 3)
  assert.equal(classify(bins[0]).rf, 1)
  assert.equal(classify(bins[0]).auth, 3)
  assert.equal(classify(bins[0]).reports, 15)
  for (const bin of bins.slice(1)) {
    const { rf, auth, pps, lamp } = classify(bin)
    assert.deepEqual([rf, auth, pps, lamp], [null, null, null, null])
  }
  assert.deepEqual(
    incidents(bins).map((e) => e.type),
    ['Authenticity', 'Canceled'],
  )
})

test('NAV-STATUS, SEC-SIG, RFStatus and the lamp can raise independent warnings', () => {
  const r = { nav_status_time: 100, nav_spoof: 1 }
  assert.deepEqual(authenticity(r, 101), { text: 'Clear', flagged: false, sources: 'NAV-STATUS' })
  assert.equal(authenticity({ ...r, nav_spoof: 0 }, 101).text, 'No recent test')
  assert.equal(authenticity(r, 145).text, 'No recent test')
  assert.equal(authenticity(r, 97).text, 'No recent test')
  Object.assign(r, { security_time: 105, security_spoof: 2 })
  assert.deepEqual(authenticity(r, 106), { text: 'Signal suspect', flagged: true, sources: 'SEC-SIG' })
  Object.assign(r, { nav_spoof: 3, security_spoof: 1 })
  assert.deepEqual(authenticity(r, 106), { text: 'Signal suspect', flagged: true, sources: 'NAV-STATUS' })
  assert.equal(authenticity(r, 146).text, 'Clear')
  assert.equal(authenticity({ rf_time: 100, auth_flags: 2 }, 101).text, 'Message failed')
  assert.ok(authenticity({ rf_time: 100, auth_flags: 0, lamp_time: 101, active: 32 }, 102).flagged)
})

test('current RF assessments distinguish mitigation from a lamp warning and unavailable tests', () => {
  const mosaic = { rf_time: 100, band_count: 1, mode: 2, active: 8 }
  assert.equal(interference(mosaic, 103).text, 'Canceled')
  assert.equal(interference({ ...mosaic, band_count: 2, 'mode.1': 8 }, 103).text, 'Unmitigated')
  assert.equal(interference({ ...mosaic, band_count: 17 }, 103).text, 'Unknown')
  assert.equal(interference(mosaic, 150).text, 'Unknown')
  assert.equal(interference({ monitor_time: 100, jam: 1, 'jam.1': 3 }, 101).text, 'Critical')
  assert.equal(interference({ monitor_time: 100, jam: 0 }, 101).text, 'Unknown')
  assert.equal(interference({ security_time: 100, security_jam: 1 }, 101).text, 'Clear')
})

test('brief status warnings survive a clear from another detector and a simultaneous RF incident', () => {
  const bins = intervals(
    [
      counter('nav_status', 'signal_suspect', [
        [0, 0],
        [15, 1],
        [30, 1],
      ]),
      counter('nav_status', 'clear', [
        [0, 0],
        [15, 14],
        [30, 29],
      ]),
      counter('authenticity', 'clear', [
        [0, 0],
        [15, 1],
        [30, 1],
      ]),
      counter('interference', 'critical', [
        [0, 1],
        [15, 2],
        [30, 3],
      ]),
    ],
    15,
    30,
    15,
  )
  assert.deepEqual(
    bins.map((bin) => classify(bin).auth),
    [3, 0],
  )
  assert.deepEqual(
    incidents(bins).map(({ type, start, end }) => [type, start, end]),
    [
      ['Critical interference', 15, 30],
      ['Authenticity', 15, 15],
    ],
  )
})

test('a collector reset invalidates crossed counters but permits independent PPS observations', () => {
  const [bin] = intervals(
    [
      counter('interference', 'warning', [
        [0, 50],
        [15, 0],
      ]),
      counter('interference', 'clear', [
        [0, 1],
        [15, 5],
      ]),
      counter('nav_status', 'clear', [
        [0, 1],
        [15, 10],
      ]),
      { metric: { field: 'pps_time', slot: '0' }, values: [[15, 12]] },
      { metric: { field: 'pps', slot: '0' }, values: [[15, 1]] },
    ],
    15,
    15,
    15,
  )
  const { rf, auth, pps, lamp } = classify(bin)
  assert.deepEqual([rf, auth, pps, lamp], [null, null, 0, null])
  assert.equal(classify({ ...bin, at: 90 }).pps, null)
})

test('operator queries use server time, exact windows and the observation time of a reviewed flag', async (t) => {
  const now = 1700000000
  t.mock.method(globalThis, 'fetch', async (path, options) => {
    assert.equal(options.credentials, 'same-origin')
    assert.equal(options.cache, 'no-store')
    const url = new URL(path, 'https://example.invalid')
    if (url.pathname.endsWith('/user')) {
      return Response.json({ uid: 'abc' }, { headers: { date: new Date(now * 1000).toUTCString() } })
    }
    const query = url.searchParams.get('query')
    assert.ok(!query.includes('abc'))
    if (query.includes('increase(')) {
      assert.match(query, /nav_status/)
      return Response.json({
        data: {
          result: [
            {
              metric: { station: 'a' },
              values: [
                [now - 120, String(now - 140)],
                [now - 60, String(now - 140)],
              ],
            },
            { metric: { station: 'b' }, values: [[now - 120, '0']] },
            { metric: { station: 'c' }, values: [[now - 86399, String(now - 86401)]] },
          ],
        },
      })
    }
    assert.ok(query.includes(stationSelector('roof".*')))
    assert.ok(
      query.includes(
        'navlistener_receiver_security_event_timestamp_seconds{' + stationSelector('roof".*') + '}',
      ),
    )
    const start = Number(url.searchParams.get('start'))
    const end = Number(url.searchParams.get('end'))
    const step = Number(url.searchParams.get('step'))
    assert.equal(end, Math.floor(now / step) * step)
    return Response.json({
      data: {
        result: [
          counter('nav_status', 'clear', [
            [start, 1],
            [start + step, 2],
          ]),
        ],
      },
    })
  })
  assert.deepEqual(await session(), { id: 'abc', now })
  assert.deepEqual(
    await dailyFlags(null, now),
    new Map([
      ['a', now - 140],
      ['b', now - 120],
    ]),
  )
  for (const [minutes, size] of [
    [5, 20],
    [30, 120],
    [120, 480],
    [1440, 1440],
  ]) {
    const bins = await history('roof".*', minutes, null, now)
    assert.equal(bins.length, size)
    assert.equal(classify(bins[0]).auth, 0)
    assert.equal(classify(bins[1]).auth, null)
  }
})

test('one incident spans adjacent bins and never bridges a reporting gap', () => {
  const bins = intervals(
    [
      counter('interference', 'unmitigated', [
        [0, 0],
        [15, 2],
        [30, 3],
        [60, 4],
        [75, 5],
      ]),
    ],
    15,
    75,
    15,
  )
  assert.deepEqual(
    incidents(bins).map(({ type, start, end }) => [type, start, end]),
    [
      ['Unmitigated', 75, 75],
      ['Unmitigated', 15, 30],
    ],
  )
  assert.equal(classify(bins[0]).auth, null)
})

test('current masks retain simultaneous causes and absent panels', () => {
  assert.deepEqual(maskNames(8 | 32 | 256 | 512), [
    'Interference warning',
    'Authenticity warning',
    'Reception alarm',
    'Power rail alert',
  ])
  const value = unpack([{ metric: { station: 'a', field: 'panel', slot: '0' }, value: [1, '0'] }])
  assert.equal(value.get('a').panel, 0)
  assert.equal(value.get('a').lamp, undefined)
})

test('center lanes distinguish manual and canceled reports, preserving gaps', () => {
  const bins = intervals(
    [
      {
        metric: { field: 'center_hz', slot: '0' },
        values: [
          [0, 100],
          [30, 100],
        ],
      },
      {
        metric: { field: 'mode', slot: '0' },
        values: [
          [0, 1],
          [30, 2],
        ],
      },
    ],
    0,
    30,
    15,
  )
  assert.deepEqual(centerRows(bins), [
    [
      100,
      [
        [0, 1],
        [2, 2],
      ],
    ],
  ])
})

test('only an exact, escaped station label is queried', () => {
  const id = 'station".*} or {station=~".*'
  assert.equal(stationSelector(id), 'station=' + JSON.stringify(id))
})

test('field history distinguishes session loss from unknown, mitigated seconds and boot counters', () => {
  const up = { __name__: 'navlistener_push_observers_up', observer: 'east' }
  const net = { __name__: 'navlistener_station_network_events_total', station: 'east', kind: 'tcp_failures' }
  const live = unpack([{ metric: up, value: [90, '0'] }])
  assert.equal(live.get('east').connected, 0)
  const bins = intervals(
    [
      {
        metric: up,
        values: [
          [60, '0'],
          [120, '1'],
        ],
      },
      {
        metric: net,
        values: [
          [0, '4'],
          [60, '6'],
          [120, '6'],
        ],
      },
      counter('observed_second', 'canceled', [
        [0, '1'],
        [60, '53'],
        [120, '53'],
      ]),
      counter('observed_second', 'unmitigated', [
        [0, '0'],
        [60, '8'],
        [120, '8'],
      ]),
      counter('transition', 'canceled', [
        [0, '1'],
        [60, '5'],
        [120, '5'],
      ]),
      counter('transition', 'unmitigated', [
        [0, '1'],
        [60, '5'],
        [120, '5'],
      ]),
    ],
    60,
    180,
    60,
  )
  assert.deepEqual(
    bins.map((b) => classify(b).connection),
    [3, 0, null],
  )
  const stats = fieldSummary(bins)
  assert.equal(stats.affected, 8)
  assert.equal(stats.seconds, 60)
  assert.equal(stats.changes, 8)
  assert.equal(stats.totals['network.tcp_failures'], 2)
  assert.equal(fieldSummary([]).seconds, null)
  assert.equal(
    bufferLoad({ buffer_fraction: 0.1, queue_fraction: 0.4, buffer_time: 1, network_time: 2 }),
    0.4,
  )
  assert.equal(bufferLoad({}), undefined)
  assert.equal(stationPath({ route: 1, socket: 2, ethernet_mbps: 100 }), 'Ethernet · 100 Mb/s')
  assert.equal(
    stationPath({ route: 1, wifi_ap: 123, wifi_channel: 1, wifi_rssi: -46 }),
    'Wi-Fi · AP 123 · Ch 1 · -46 dBm',
  )
})

test('chart and incidents agree on warnings mixed with cancellation', () => {
  const bins = [
    {},
    { 'interference.warning': 1 },
    { 'cause.warning': 1, 'cause.authenticity': 1 },
    {},
    { 'interference.critical': 1 },
    { 'interference.unmitigated': 1, 'interference.warning': 1 },
  ].map((counts, index) => ({
    at: 15 * index, readings: {}, counts: { 'interference.canceled': 1, ...counts },
  }))
  assert.deepEqual(bins.map((bin) => classify(bin).rf), [1, 2, 2, 1, 3, 2])
  assert.equal(classify(bins[2]).auth, 3)
  assert.deepEqual(incidents(bins).map(({ type, start, end }) => [type, start, end]), [
    ['Unmitigated', 75, 75],
    ['Critical interference', 60, 60],
    ['Canceled', 45, 45],
    ['Authenticity', 30, 30],
    ['Interference warning', 15, 30],
    ['Canceled', 0, 0],
  ])
})
