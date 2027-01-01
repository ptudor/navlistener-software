import assert from 'node:assert/strict'
import test from 'node:test'
import { point, sequenceCoverage, summarize, trace } from '../src/delivery.js'

const live = {
  connected: 1, delivery_epoch: 25, delivery_observed: 100, delivery_receipt: 101,
  delivery_delay: 1, network_time: 100, queue_fraction: 0.01, queue_records: 3, net_drops: 0,
  wifi_ap: 42, wifi_channel: 6,
}

test('age uses the observation clock while arrival delay disappears during silence', () => {
  assert.equal(point(live, 105).status, 'Live')
  assert.equal(point(live, 130).status, 'Delayed')
  assert.equal(point(live, 221).status, 'Interrupted')
  assert.equal(point(live, 221).delay, null)
  assert.equal(point({ connected: 1 }, 120).status, 'Unknown')
  assert.equal(point({ connected: 0 }, 120).status, 'Interrupted')
  assert.equal(point({ delivery_time: 100 }, 120).age, 20)
  assert.equal(point({ delivery_time: 100, delivery_epoch: 110 }, 120).age, null)
  assert.equal(point({ ...live, delivery_observed: 200 }, 120).age, null)
  const report = { ...live, delivery_report: 230, delivery_records: 800, delivery_load: 0.7 }
  assert.equal(point(report, 231).status, 'Interrupted')
  assert.equal(point(report, 231).records, 800)
  assert.equal(point(report, 306).records, null)
})

test('a long delay can recover completely without retroactive availability', () => {
  const delayed = {
    ...live, delivery_observed: 201, delivery_receipt: 1425, delivery_delay: 1224,
    delivery_peak_delay: 1224, delivery_start: 101, delivery_peak_records: 10140,
  }
  const replay = { ...delayed, delivery_observed: 800, delivery_receipt: 1440, delivery_delay: 640 }
  const recovered = {
    ...delayed, delivery_observed: 1620, delivery_receipt: 1621, delivery_end: 1617,
    delivery_delay: 1, delivery_expected: 12655, delivery_received: 12655,
    network_time: 1619, wifi_ap: 24, wifi_channel: 11,
  }
  const stats = summarize([
    { at: 105, readings: live }, { at: 225, readings: live },
    { at: 1425, readings: delayed }, { at: 1440, readings: replay }, { at: 1622, readings: recovered },
  ])
  assert.deepEqual(stats.series.map(p => p.status), ['Live', 'Interrupted', 'Delayed', 'Catching up', 'Live'])
  assert.equal(stats.known, 5)
  assert.equal(stats.live, 2)
  assert.equal(stats.events.length, 1)
  const e = stats.events[0]
  assert.equal(e.delay, 1224)
  assert.equal(e.apChanged, true)
  assert.equal(e.newChannel, 11)
  assert.equal(e.end, 1617)
  assert.equal(e.queue, 10140)
  assert.equal(e.drops, 0)
  assert.equal(sequenceCoverage(recovered).ratio, 1)
  assert.equal(sequenceCoverage({ ...recovered, delivery_received: 12653 }).gaps, 2)
  assert.equal(sequenceCoverage({}), null)
})

test('chart gaps and new sessions split events without fabricating recovery or drop counts', () => {
  const s = summarize([
    { at: 105, readings: live }, { at: 150, readings: live }, { at: 165, readings: {} },
    { at: 180, readings: live }, { at: 200, readings: { ...live, delivery_epoch: 196, delivery_observed: 199 } },
  ])
  assert.equal(s.known, 4)
  assert.equal(s.events.length, 2)
  assert.ok(s.events.every(e => e.uncertain && !e.end))
  assert.equal(s.events[0].drops, undefined)
  assert.equal(trace(s.series, 'age', 30).path.match(/M/g).length, 3)
  assert.equal(trace(s.series, 'missing', 1).path, '')
})

test('five-minute check-ins stay dated and never become an outage peak by repetition', () => {
  const older = { delivery_time: 100, network_time: 95, queue_records: 2, queue_fraction: 0.1,
    buffer_time: 99, buffer_fraction: 0.2, buffer_records: 12, buffer_drops: 5 }
  assert.equal(point(older, 360).records, 12)
  assert.equal(point(older, 360).queueAt, 99)
  const stats = summarize([105, 135, 360].map(at => ({ at, readings: older })))
  assert.equal(stats.series[2].load, null)
  assert.equal(stats.events[0].legacy, true)
  assert.equal(stats.events[0].queue, undefined)
  assert.equal(stats.events[0].drops, undefined)
})
