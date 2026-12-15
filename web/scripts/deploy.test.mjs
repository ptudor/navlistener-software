import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { execFile } from 'node:child_process'
import { cp, mkdir, mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { promisify } from 'node:util'
import test from 'node:test'

const execute = promisify(execFile)

test('parallel deploy digests the finished build and removes stale sidecars', async () => {
  const root = await mkdtemp(join(tmpdir(), 'navlistener-deploy-test-'))
  try {
    const bin = join(root, 'bin')
    const destination = join(root, 'published')
    await mkdir(bin)
    await mkdir(join(root, 'dist', 'assets'), { recursive: true })
    await mkdir(destination)
    await cp(new URL('../Makefile', import.meta.url), join(root, 'Makefile'))
    await writeFile(join(root, 'dist', 'index.html'), 'old page')
    await writeFile(join(root, 'dist', 'index.html.sha256'), 'old checksum')
    await writeFile(join(root, 'dist', 'removed.js'), 'old asset')
    await writeFile(join(root, 'dist', 'removed.js.sha256'), 'old checksum')
    await writeFile(join(destination, 'removed.js'), 'previous deployment')
    await writeFile(join(destination, 'removed.js.sha256'), 'previous checksum')
    await writeFile(join(bin, 'npm'), `#!/usr/bin/env node
const fs = require('node:fs/promises');
(async () => {
  if (process.argv.slice(2).join(' ') === 'test') return;
  if (process.argv.slice(2).join(' ') !== 'run build') throw Error('unexpected npm command');
  await fs.appendFile('build-count', 'build\\n');
  await fs.unlink('dist/removed.js');
  await fs.writeFile('dist/index.html', 'unfinished');
  await new Promise(resolve => setTimeout(resolve, 300));
  await fs.writeFile('dist/index.html', 'final page');
  await fs.writeFile('dist/assets/new file.js', 'final asset');
})().catch(error => { console.error(error); process.exitCode = 1; });
`, { mode: 0o755 })
    // The stub accepts only the test's private destination, checks the actual
    // deploy flags, and mirrors --delete locally. It cannot reach the real site.
    await writeFile(join(bin, 'rsync'), `#!/usr/bin/env node
const fs = require('node:fs/promises');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
(async () => {
  assert.deepEqual(process.argv.slice(2), [
    '-rlpt', '--delete', '--delay-updates',
    '--exclude=/assets/boards/*.png', '--exclude=/assets/boards/*.png.sha256',
    '--exclude=/assets/boards/*.jpg', '--exclude=/assets/boards/*.jpg.sha256',
    'dist/', process.env.TEST_DESTINATION + '/',
  ]);
  for (const file of ['index.html', 'assets/new file.js']) {
    const digest = crypto.createHash('sha256').update(await fs.readFile('dist/' + file)).digest('hex');
    assert.equal((await fs.readFile('dist/' + file + '.sha256', 'utf8')).slice(0, 64), digest);
  }
  await fs.rm(process.env.TEST_DESTINATION, { recursive: true });
  await fs.cp('dist', process.env.TEST_DESTINATION, { recursive: true });
})().catch(error => { console.error(error); process.exitCode = 1; });
`, { mode: 0o755 })

    await execute('make', ['-j8', 'deploy-local', `DEPLOY_DIR=${destination}`], {
      cwd: root,
      env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, TEST_DESTINATION: destination },
    })
    assert.equal(await readFile(join(root, 'build-count'), 'utf8'), 'build\n')
    for (const directory of [join(root, 'dist'), destination]) {
      const files = (await readdir(directory, { recursive: true, withFileTypes: true }))
        .filter(entry => entry.isFile())
      assert.equal(files.length, 4)
      for (const file of ['index.html', 'assets/new file.js']) {
        const digest = createHash('sha256').update(await readFile(join(directory, file))).digest('hex')
        assert.equal((await readFile(join(directory, `${file}.sha256`), 'utf8')).slice(0, 64), digest)
      }
      await assert.rejects(readFile(join(directory, 'removed.js')), { code: 'ENOENT' })
      await assert.rejects(readFile(join(directory, 'removed.js.sha256')), { code: 'ENOENT' })
    }
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})

test('board previews are optimized and converted before they are pushed to the web host', async () => {
  const root = await mkdtemp(join(tmpdir(), 'navlistener-boards-test-'))
  try {
    const bin = join(root, 'bin')
    const boards = ['max-top-3d.png', 'neo-bottom-3d.png', 'neo-top-3d.png']
    await mkdir(bin)
    await mkdir(join(root, 'public', 'assets', 'boards'), { recursive: true })
    await cp(new URL('../Makefile', import.meta.url), join(root, 'Makefile'))
    for (const board of boards) await writeFile(join(root, 'public', 'assets', 'boards', board), 'png')
    await writeFile(join(bin, 'oxipng'), `#!/usr/bin/env node
const fs = require('node:fs');
fs.appendFileSync('commands', JSON.stringify(['oxipng', ...process.argv.slice(2)]) + '\\n');
`, { mode: 0o755 })
    await writeFile(join(bin, 'convert'), `#!/usr/bin/env node
const fs = require('node:fs');
fs.appendFileSync('commands', JSON.stringify(['convert', ...process.argv.slice(2)]) + '\\n');
fs.writeFileSync(process.argv.at(-1), 'jpeg');
`, { mode: 0o755 })
    // Records the transfer; it never opens a connection.
    await writeFile(join(bin, 'rsync'), `#!/usr/bin/env node
const fs = require('node:fs');
fs.appendFileSync('commands', JSON.stringify(['rsync', ...process.argv.slice(2)]) + '\\n');
`, { mode: 0o755 })

    const sshConfig = join(root, 'ssh-config')
    const sshKey = join(root, 'ssh-key')
    await writeFile(sshConfig, '')
    await writeFile(sshKey, '')
    await execute('make', ['publish-boards', `SSH_CONF=${sshConfig}`, `SSH_KEY=${sshKey}`], {
      cwd: root,
      env: { ...process.env, PATH: `${bin}:${process.env.PATH}` },
    })
    const sources = boards.map(board => `public/assets/boards/${board}`)
    const copies = sources.map(source => source.replace(/\.png$/, '.jpg'))
    const commands = (await readFile(join(root, 'commands'), 'utf8')).trim().split('\n').map(line => JSON.parse(line))
    assert.deepEqual(commands, [
      ['oxipng', '-o', '4', '--strip', 'safe', ...sources],
      ...sources.map((source, index) => [
        'convert', source, '-background', 'rgb(18,23,32)', '-alpha', 'remove', '-alpha', 'off', '-strip',
        '-interlace', 'JPEG', '-sampling-factor', '4:2:0', '-quality', '80', copies[index],
      ]),
      ['rsync', '-vrlpt', '--delay-updates',
        '-e', `ssh -F ${sshConfig} -i ${sshKey} -o IdentitiesOnly=yes -o IdentityAgent=none`,
        ...sources, ...copies, 'junia:/usr/local/www/navlistener/web/assets/boards/'],
    ])
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})

test('only an installed entry invokes service validation and the checkout runs unprivileged', async () => {
  const root = await mkdtemp(join(tmpdir(), 'navlisten-admin-'))
  const source = name => readFile(new URL('../deploy/freebsd/' + name, import.meta.url), 'utf8')
  try {
    const entry = await source('navlisten-deploy')
    const wrapper = await source('deploy-from-git')
    const host = await source('deploy-host')
    assert.doesNotMatch(wrapper + host, /\bsudo\b|\bchown\b|\bservice\b/)
    assert.match(entry, /\/usr\/local\/bin\/sudo -n -u navlistenbuild \/usr\/bin\/env -i/)
    assert.match(entry, /-l -U navlistenbuild \/bin\/sh/)
    assert.match(entry, /HOME=\/var\/db\/navlistenbuild /)
    assert.match(wrapper, /^repo=\/var\/db\/navlistenbuild\/navlistener-software$/m)
    assert.match(host, /\[ ! -w "\$base" \]/)
    assert.doesNotMatch(host, /chmod .*\$base/)
    assert.match(entry, /\/usr\/sbin\/service apache24 configtest/)
    assert.match(await source('QUICKSTART.md'), /install -o root -g wheel -m 0555 /)
    const fixture = join(root, 'installed')
    const log = join(root, 'actions')
    for (const command of ['drop', 'service']) {
      await writeFile(join(root, command), '#!/bin/sh\necho "' + command + ' $*" >> "' + log + '"\n', { mode: 0o755 })
    }
    const audit = join(root, 'audit')
    await writeFile(audit, '#!/bin/sh\nexit 0\n', { mode: 0o755 })
    await writeFile(fixture, entry.replace('/usr/local/bin/sudo', audit).replace('/usr/local/bin/sudo', join(root, 'drop'))
      .replace('/usr/sbin/service', join(root, 'service')), { mode: 0o555 })
    if (process.getuid() !== 0) await assert.rejects(writeFile(fixture, 'replace'), /EACCES|EPERM/)
    const id = 'a'.repeat(40)
    const env = { PATH: root, HOME: root }
    await assert.rejects(execute('/bin/sh', [fixture, id], { env }), /administrative shell/)
    await assert.rejects(readFile(log), /ENOENT/)
    await writeFile(audit, '#!/bin/sh\nexit 1\n')
    await execute('/bin/sh', [fixture, '--check', id], { env })
    assert.doesNotMatch(await readFile(log, 'utf8'), /service/)
    await execute('/bin/sh', [fixture, id], { env })
    await assert.rejects(execute('/bin/sh', [fixture, id, 'other'], { env }))
    const calls = (await readFile(log, 'utf8')).trim().split('\n')
    assert.equal(calls.length, 3)
    assert.match(calls[1], /^drop -n -u navlistenbuild .*\/bin\/sh \/var\/db\/navlistenbuild\/navlistener-software\/web\/deploy\/freebsd\/deploy-from-git [a-f0-9]{40}$/)
    assert.equal(calls[2], 'service apache24 configtest')
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})

test('deployment accepts only clean fast-forwards and builds the locked commit export', async () => {
  const root = await mkdtemp(join(tmpdir(), 'navlisten-checkout-'))
  const repo = join(root, 'checkout')
  const remote = join(root, 'remote')
  const env = { ...process.env, HOME: root, GIT_AUTHOR_NAME: 'Test', GIT_AUTHOR_EMAIL: 'test@example.invalid',
    GIT_COMMITTER_NAME: 'Test', GIT_COMMITTER_EMAIL: 'test@example.invalid' }
  const git = (dir, ...args) => execute('git', ['-C', dir, ...args], { env })
  const log = join(root, 'published')
  try {
    await execute('git', ['init', '-b', 'main', remote], { env })
    await mkdir(join(remote, 'web/deploy/freebsd'), { recursive: true })
    await writeFile(join(remote, 'web/deploy/freebsd/deploy-host'),
      '#!/bin/sh\nset -eu\ncd "$(dirname "$0")/../.."\ntest ! -e extra\ncat input >> "' + log + '"\n')
    const commit = async (dir, value) => {
      await writeFile(join(dir, 'web/input'), value)
      await git(dir, 'add', 'web')
      await git(dir, 'commit', '-m', value)
      return (await git(dir, 'rev-parse', 'HEAD')).stdout.trim()
    }
    const first = await commit(remote, 'a')
    await execute('git', ['clone', remote, repo], { env })
    const script = join(root, 'deploy')
    const original = (await readFile(new URL('../deploy/freebsd/deploy-from-git', import.meta.url), 'utf8'))
      .replace(/^repo=.*$/m, 'repo="' + repo + '"').replace(/^source_repo=.*$/m, 'source_repo="' + remote + '"')
      .replace('$(id -un)', 'navlistenbuild').replace(/^PATH=.*$/m, 'PATH="' + process.env.PATH + '"')
    const run = (...args) => execute('/bin/sh', [script, ...args], { env })
    await writeFile(script, original)
    await run('--check', first)
    await run(first)
    const next = await commit(remote, 'b')
    await writeFile(join(repo, 'web/extra'), 'untracked')
    await run('--check', next)
    await run(next)
    await writeFile(join(repo, 'web/input'), 'dirty')
    for (const mode of [[], ['--check']]) await assert.rejects(run(...mode, next))
    await git(repo, 'restore', 'web/input')
    const later = await commit(remote, 'c')
    await writeFile(script, original.replace('git -C "$repo" archive',
      'git -C "$repo" switch --detach ' + next + '\ngit -C "$repo" archive'))
    await assert.rejects(run(later))
    await git(repo, 'switch', 'main')
    await writeFile(script, original.replace('check_checkout\n\ngit -c', 'check_checkout\nsleep 1\n\ngit -c'))
    const running = run('--check', later)
    for (let i = 0; i < 100; i++) {
      if ((await readdir(join(repo, '.git'))).includes('navlisten-deploy.lock')) break
      await new Promise(resolve => setTimeout(resolve, 10))
    }
    await assert.rejects(run('--check', later), /another deployment/)
    await running
    await writeFile(script, original)
    await rm(join(repo, 'web/extra'))
    const local = await commit(repo, 'local')
    for (const mode of [[], ['--check']]) await assert.rejects(run(...mode, later))
    const diverged = await commit(remote, 'd')
    for (const mode of [[], ['--check']]) await assert.rejects(run(...mode, diverged))
    assert.equal((await git(repo, 'rev-parse', 'HEAD')).stdout.trim(), local)
    assert.equal(await readFile(log, 'utf8'), 'ab')
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})
