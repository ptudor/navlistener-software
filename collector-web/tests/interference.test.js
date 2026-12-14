import assert from 'node:assert/strict'
import test from 'node:test'
import {
  centerRows,
  classify,
  incidents,
  intervals,
  maskNames,
  stationSelector,
  unpack,
} from '../src/interference.js'

function counter(measurement, state, values) {
  return { metric: { measurement, state }, values }
}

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
  assert.equal(incidents(bins)[0].type, 'Authenticity')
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
