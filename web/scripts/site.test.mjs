import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import path from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

const webRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')

test('the project page has a complete story and contact paths', async () => {
  const app = await readFile(path.join(webRoot, 'src', 'App.vue'), 'utf8')

  for (const phrase of [
    'Satellites broadcast.',
    'From antenna to evidence.',
    'Meet the observer.',
    'Revisit every recorded message.',
    'Come help us listen.',
    'Tell us what you want to achieve.',
    'Terms &amp; Conditions',
    'Privacy Policy',
  ]) {
    assert.ok(app.includes(phrase), `missing core copy: ${phrase}`)
  }

  assert.ok(!app.includes('buy now'), 'the project site must not pretend the board is a retail product')
  assert.ok(!app.includes('military-grade'), 'the site avoids empty security language')
})

test('every constellation has a distinct Integrity Station identity', async () => {
  const app = await readFile(path.join(webRoot, 'src', 'App.vue'), 'utf8')
  const names = ['GPS', 'SBAS', 'Galileo', 'BeiDou', 'QZSS', 'GLONASS', 'NavIC']
  for (const name of names) assert.ok(app.includes(`name: '${name}'`), `missing ${name}`)
})

test('the system story represents both supported receiver families', async () => {
  const app = await readFile(path.join(webRoot, 'src', 'App.vue'), 'utf8')
  assert.match(app, /u-blox \+ Septentrio/)
  assert.match(app, /purpose-built ESP32-S3 observer/)
  assert.match(app, /Hardware-backed station identity/)
  assert.doesNotMatch(app, /tags: \[[^\]]*\bNEO\b/, 'the receive layer stays receiver-neutral')
  assert.doesNotMatch(app, /existing station/i)
})

test('public copy avoids adversarial contrast and deficit framing', async () => {
  const app = await readFile(path.join(webRoot, 'src', 'App.vue'), 'utf8')
  const discouraged = [
    [/—not\b/i, 'em-dash false contrast'],
    [/,\s+not\s+\w+/i, 'comma false contrast'],
    [/no mystery boxes/i, 'combative shortcut'],
    [/rarely checks/i, 'reader accusation'],
    [/missing perspective/i, 'deficit framing'],
  ]

  for (const [pattern, label] of discouraged) {
    assert.doesNotMatch(app, pattern, label)
  }
})

test('board preview JPEGs are flattened onto the hardware section background', async () => {
  const [makefile, styles] = await Promise.all([
    readFile(path.join(webRoot, 'Makefile'), 'utf8'),
    readFile(path.join(webRoot, 'src', 'styles.css'), 'utf8'),
  ])
  const background = styles.match(/^\.hardware \{[^}]*background: #([0-9a-f]{6});/m)?.[1]
  assert.ok(background, 'the hardware section has a solid background')
  const [red, green, blue] = background.match(/../g).map(pair => parseInt(pair, 16))
  assert.match(makefile, new RegExp(`^BOARDS_MATTE\\s*= rgb\\(${red},${green},${blue}\\)$`, 'm'))
})

test('the site uses family typography and product colors', async () => {
  const styles = await readFile(path.join(webRoot, 'src', 'styles.css'), 'utf8')

  for (const family of ['Public Sans', 'Space Grotesk', 'IBM Plex Mono', 'Charis']) {
    assert.match(styles, new RegExp(`font-family: "${family}"`), `missing ${family}`)
  }

  const brandColors = { teal: '#2dd4bf', blue: '#58a6ff', purple: '#bc8cff', orange: '#f0883e' }
  for (const [name, color] of Object.entries(brandColors)) {
    assert.ok(styles.includes(`--${name}: ${color};`), `Integrity Satellite ${name}`)
  }
  assert.match(styles, /--signal: #67f5c7;/, 'NavListen turquoise identity')
  assert.match(styles, /--status-ok: var\(--blue\);/, 'IntSat healthy\/info blue')
})
