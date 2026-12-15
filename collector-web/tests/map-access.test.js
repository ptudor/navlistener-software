import test from 'node:test'
import assert from 'node:assert/strict'
import { useCoverageAccess } from '../src/map/access.js'

function setup(t) {
  const jobs = []
  globalThis.document = { hidden: false }
  t.mock.method(globalThis, 'fetch', (url, options) => new Promise((resolve) => {
    jobs.push({ ...options, path: url.split('/').at(-1), resolve })
  }))
  let drawn = []
  const map = useCoverageAccess(true, (k) => k, () => { drawn = [] }, () => { drawn = map.areas.value })
  t.after(() => { map.dispose(); delete globalThis.document })
  function reply(key, options = {}) {
    const pending = jobs.splice(0)
    for (const { path, resolve } of pending) {
      const data = { schema: '2.0', audience: key }
      if (path === 'audiences') {
        if (options.delay) { jobs.push(pending.find((job) => job.path === path)); continue }
        data.audiences = key === 'public' ? ['public'] : ['public', key]
        if (key !== 'public') data.principal = 'user'
      }
      if (path === 'observers') {
        data.schema = options.schema ?? data.schema
        data.audience = options.observer ?? key
        data.observers = [{ id: 's', position_source: 'surveyed', lat_deg: 36, lon_deg: -118 }]
      }
      resolve({ ok: !(options.fail && path === 'audiences'), status: 403,
        headers: new Headers({ Date: options.date ?? new Date().toUTCString() }),
        json: async () => ({ ok: true, data }) })
    }
  }
  return { map, jobs, reply, drawn: () => drawn }
}

test('older discovery cannot restore the account after Clear, login or unmount', async (t) => {
  const { map, jobs, reply } = setup(t)
  for (const replacement of ['', 'second']) {
    map.tokenInput.value = 'first'
    const old = map.connect()
    reply('operator:first', { delay: true })
    const late = jobs.pop()
    map.tokenInput.value = replacement
    const fresh = replacement ? map.connect() : map.clearAccess()
    assert.equal(late.signal.aborted, true)
    const key = replacement ? 'operator:second' : 'public'
    reply(key)
    await fresh
    jobs.push(late)
    reply('operator:first', { date: 'Mon, 01 Jan 2001 00:00:00 GMT' })
    await old
    assert.equal(map.envelope.value.data.audience, key)
    assert.deepEqual(map.audiences.value, replacement ? ['public', key] : ['public'])
    assert.equal(map.accessStatus.value, replacement ? 'map.authenticated' : 'map.public_view')
    assert.ok(Math.abs(map.now() - Date.now()) < 5000)
  }
  const pending = map.refresh()
  map.dispose()
  reply('operator:second')
  await pending
  assert.deepEqual(map.audiences.value, [])
  assert.equal(map.envelope.value, null)
})

test('default and explicit scopes agree, clear removes station fields and keeps manual edits', async (t) => {
  const { map, jobs, reply, drawn } = setup(t)
  map.tokenInput.value = 'one'
  let pending = map.connect()
  assert.ok(jobs.every((job) => !job.headers['X-GNSS-Audience']))
  reply('operator:one')
  await pending
  assert.equal(drawn().length, 1)
  map.audience.value = 'organization:other'
  pending = map.changeAccess()
  assert.ok(jobs.every((job) => job.headers['X-GNSS-Audience'] === map.audience.value))
  reply(map.audience.value)
  await pending
  map.setArea(drawn()[0])
  map.longitude.value = '4'
  pending = map.clearAccess()
  assert.deepEqual(drawn(), [])
  assert.equal(map.latitude.value, '')
  assert.equal(map.longitude.value, '4')
  assert.equal(map.accessStatus.value, '')
  reply('public')
  await pending
  for (const options of [{ observer: 'operator:other' }, { schema: '2.1' }, { schema: '3.0' }, { fail: true }, { wrong: true }]) {
    map.audience.value = 'public'
    map.setArea({ lat: 7, lon: 8 })
    pending = map.refresh()
    reply(options.wrong ? 'operator:other' : 'public', options)
    await pending
    assert.deepEqual(drawn(), [])
    assert.equal(map.latitude.value, '')
    assert.equal(map.longitude.value, '')
    assert.deepEqual(map.audiences.value, [])
    assert.equal(map.accessStatus.value, '')
    assert.equal(map.envelope.value, null)
  }
})
