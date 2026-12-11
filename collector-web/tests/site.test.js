import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import path from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import { SUPPORTED_LOCALES } from '../src/i18n/localeLabels.js'
import { mapPagePath, pageFromPath, pagePath } from '../src/siteRoutes.js'

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')

test('the collector publishes five real English locale paths under /in/', () => {
  assert.deepEqual(SUPPORTED_LOCALES, ['en', 'en-US', 'en-GB', 'en-CA', 'en-AU'])
  assert.deepEqual(SUPPORTED_LOCALES.map(pagePath), ['/in/', '/in/en-US/', '/in/en-GB/', '/in/en-CA/', '/in/en-AU/'])
  assert.deepEqual(SUPPORTED_LOCALES.map(mapPagePath), ['/in/map/', '/in/en-US/map/', '/in/en-GB/map/', '/in/en-CA/map/', '/in/en-AU/map/'])
  assert.equal(pageFromPath('/in/map/'), 'map')
  assert.equal(pageFromPath('/in/en-GB/map/'), 'map')
  assert.equal(pageFromPath('/in/en-GB/'), 'overview')
})

test('branding and legal destinations stay in the Vue template', async () => {
  const app = await readFile(path.join(root, 'src/App.vue'), 'utf8')
  assert.match(app, />NavListen</)
  assert.match(app, /brand\.station_network/)
  assert.match(app, /https:\/\/intsat\.space\/intsat\/terms\//)
  assert.match(app, /https:\/\/intsat\.space\/intsat\/privacy\//)
  assert.doesNotMatch(app, /\s:style=/)
})

test('the coverage map is rendered by Vue without inline styles', async () => {
  const map = await readFile(path.join(root, 'src/components/CoverageMap.vue'), 'utf8')
  assert.match(map, /id="monitoring-map"/)
  assert.match(map, /\/gnss\/api\/v2\//)
  assert.match(map, /mapPagePath/)
  assert.doesNotMatch(map, /\s:style=/)
  // A hatched swatch must match hatching on the canvas. Only unassessed sky is
  // hatched there; the reference-incomplete swatch stays a flat tint.
  assert.equal(map.match(/repeating-linear-gradient/g)?.length, 1)
  assert.match(map, /\.map-swatch\.unmapped \{ background: repeating-linear-gradient/)
  assert.match(map, /function drawUnmappedHatch/)
})

test('constellation activity uses explicit heard and expected reference totals', async () => {
  const app = await readFile(path.join(root, 'src/App.vue'), 'utf8')
  assert.match(app, /:max="Math\.max\(1, system\.expected\)"/)
  assert.match(app, /:value="system\.heard"/)
  assert.doesNotMatch(app, /mixMaximum/)
})

test('main navigation is Map, Satellites, Receivers', async () => {
  const app = await readFile(path.join(root, 'src/App.vue'), 'utf8')
  const locale = JSON.parse(await readFile(path.join(root, 'src/i18n/locales/en.json'), 'utf8'))
  assert.equal(locale.nav.coverage_map, 'Map')
  assert.match(app, /nav\.coverage_map[\s\S]*nav\.satellites[\s\S]*nav\.receivers/)
})

test('a receiver card states firmware, lock state and uptime on one line', async () => {
  const app = await readFile(path.join(root, 'src/App.vue'), 'utf8')
  assert.match(app, /clientStatus: \[\s*observer\.firmware_version &&[^\n]*\n\s*observer\.hardware_trust &&[^\n]*\n\s*isNumber\(observer\.uptime_s\) &&/)
  assert.equal(app.match(/<p v-if="observer\.clientStatus\.length" class="receiver-note">/g)?.length, 1)
  assert.doesNotMatch(app, /v-if="observer\.(hardware_trust|firmware_version)/)
  for (const localeName of SUPPORTED_LOCALES) {
    const locale = JSON.parse(await readFile(path.join(root, `src/i18n/locales/${localeName}.json`), 'utf8'))
    assert.equal(locale.receiver.trust_locked, 'Locked')
    assert.equal(locale.receiver.trust_unlocked, 'Unlocked')
  }
})

test('receiver and statistical copy stays direct', async () => {
  for (const localeName of SUPPORTED_LOCALES) {
    const locale = JSON.parse(await readFile(path.join(root, `src/i18n/locales/${localeName}.json`), 'utf8'))
    assert.equal(locale.receiver.heading, 'Receivers')
    assert.equal(locale.about.context_heading, 'Statistical scope')
    assert.doesNotMatch(locale.about.context_copy, /GNSS is the family|little context/i)
  }
})

test('the High Accuracy Service has its own section and never fails the page status', async () => {
  const app = await readFile(path.join(root, 'src/App.vue'), 'utf8')
  const section = await readFile(path.join(root, 'src/components/HighAccuracyService.vue'), 'utf8')
  // The section's feed is fetched with the others but an absent service is not a failed update.
  assert.match(app, /const FEED_KEYS = \['global', 'svs', 'observers'\]/)
  assert.match(app, /const SECTION_FEED_KEYS = \[\.\.\.FEED_KEYS, 'has'\]/)
  assert.match(app, /Promise\.allSettled\(SECTION_FEED_KEYS\.map\(fetchFeed\)\)/)
  assert.match(app, /<HighAccuracyService :data="feeds\.has\.data" :elapsed="elapsed\(feeds\.has\)"/)
  // Nothing is drawn until the collector has received the service.
  assert.match(section, /<section v-if="view" id="has"/)
  assert.match(section, /hasService\(props\.data, props\.elapsed\)/)
  assert.doesNotMatch(section, /\s:style=/)
  for (const localeName of SUPPORTED_LOCALES) {
    const locale = JSON.parse(await readFile(path.join(root, `src/i18n/locales/${localeName}.json`), 'utf8'))
    assert.equal(locale.has.heading, 'High Accuracy Service')
    // The view reports the broadcast and claims nothing about a position.
    assert.match(locale.has.feed_note, /does not apply the corrections or assess their accuracy/)
  }
})

test('E6 rows are labelled by the service state the has feed reports', async () => {
  const app = await readFile(path.join(root, 'src/App.vue'), 'utf8')
  assert.match(app, /const hasRelays = computed\(\(\) => hasService\(feeds\.has\.data, elapsed\(feeds\.has\)\)\?\.relays \|\| \[\]\)/)
  assert.match(app, /groupSatellites\(feeds\.svs\.data, hasRelays\.value\)/)
  assert.match(app, /id="has-signal-note"/)
  assert.match(app, /rawHealthText\(signal\)/)
  for (const localeName of SUPPORTED_LOCALES) {
    const locale = JSON.parse(await readFile(path.join(root, `src/i18n/locales/${localeName}.json`), 'utf8'))
    assert.equal(locale.health.has_relaying, 'Relaying HAS')
    assert.equal(locale.health.has_dummy, 'Dummy pages')
    // The note says outright that the row is not a health statement.
    assert.match(locale.satellite.has_signal_note, /neither is a statement about the satellite’s health/)
  }
})
