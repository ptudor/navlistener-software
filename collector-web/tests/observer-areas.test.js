import assert from 'node:assert/strict'
import test from 'node:test'
import { observerAreas } from '../src/map/observers.js'

test('three observers in one published cell share one marker', () => {
  const rows = ['a', 'b', 'c'].map(id => ({ id, position_source: 'derived', lat_deg: 12.3, lon_deg: -45.6 }))
  const absent = { id: 'hidden' }
  assert.deepEqual(observerAreas([...rows, rows[0], absent]), [{ key: '12.3,-45.6', lat: 12.3, lon: -45.6, count: 3 }])
  rows[0].lon_deg = 22
  assert.deepEqual(observerAreas(rows).map(area => area.count), [1, 2])
})
