import test from 'node:test';
import assert from 'node:assert/strict';
import { chmod, lstat, mkdir, mkdtemp, readdir, readFile, readlink, rm, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawn } from 'node:child_process';
import fsPromises from 'node:fs/promises';
import { syncBuiltinESMExports } from 'node:module';
import { DEFAULT_CONTEXT_SETTINGS } from '../src/claude-context.mjs';
import { configureTerminal } from '../src/claude-terminal-settings.mjs';

const headless = new URL('../src/claude-headless.mjs', import.meta.url).pathname;
const terminal = new URL('../src/claude-context-terminal.mjs', import.meta.url).pathname;
const original = '{\n  "model": "opus", "autoCompactWindow": 765432\n}\n';

async function settingsFixture(t, kind) {
  const home = await mkdtemp(join(tmpdir(), 'claude-settings-'));
  t.after(() => rm(home, {recursive: true, force: true}));
  const directory = join(home, '.claude'), path = join(directory, 'settings.json');
  await mkdir(directory);
  // A root CI runner drops the child to UID 1000 for real permission checks.
  await chmod(home, 0o777); await chmod(directory, 0o777);
  const cli = join(home, 'claude');
  await writeFile(cli, '#!/usr/bin/env node\nprocess.stdout.write(JSON.stringify(process.argv.slice(2)));\n', {mode: 0o755});
  const value = kind === 'malformed' ? '{"private-setting": invalid}' : kind === 'non-object' ? 'null' : original;
  const target = kind === 'symlink' ? join(home, 'dotfile.json') : path;
  await writeFile(target, value, {mode: 0o666});
  // Apply access after creation so umask 022 cannot make this fixture read-only
  // for the dropped child. CI deliberately has no CHOWN capability.
  await chmod(target, 0o666);
  if (kind === 'symlink') await symlink(target, path);
  if (kind === 'unreadable') await chmod(path, 0);
  return {home, directory, path, target, cli, value};
}
async function launch(fixture, mode) {
  const args = mode === 'headless' ? [headless, '-p', '--', 'prompt'] :
    ['-ec', '"$TEST_NODE" "$TEST_TERMINAL"\nexec "$TEST_CLI" terminal'];
  const env = {...process.env, HOME: fixture.home, CLAUDE_CONFIG_DIR: fixture.directory,
    PATH: fixture.home + ':' + process.env.PATH, PANDBOX_CLAUDE_CONTEXT_SETTINGS: fixture.settings ?? '',
    PANDBOX_CLAUDE_CONTEXT_SOCKET: '', TEST_NODE: process.execPath, TEST_TERMINAL: terminal, TEST_CLI: fixture.cli};
  const identity = process.getuid() === 0 ? {uid: 1000, gid: 1000} : {};
  const child = spawn(mode === 'headless' ? process.execPath : '/bin/sh', args,
    {env, ...identity, stdio: ['ignore', 'pipe', 'pipe']});
  let stdout = '', stderr = '';
  child.stdout.on('data', chunk => stdout += chunk); child.stderr.on('data', chunk => stderr += chunk);
  const code = await new Promise((resolve, reject) => { child.once('error', reject); child.once('close', resolve); });
  assert.equal(code, 0, stderr);
  return {stdout, stderr};
}
// A file the launcher created is private to its user. A root runner without
// DAC override cannot read it directly, so read it as the launcher's user.
async function readAsLauncher(path) {
  const identity = process.getuid() === 0 ? {uid: 1000, gid: 1000} : {};
  const child = spawn(process.execPath, ['-e', 'process.stdout.write(require("fs").readFileSync(process.argv[1], "utf8"))', path], {...identity, stdio: ['ignore', 'pipe', 'pipe']});
  let stdout = '', stderr = '';
  child.stdout.on('data', chunk => stdout += chunk); child.stderr.on('data', chunk => stderr += chunk);
  const code = await new Promise((resolve, reject) => { child.once('error', reject); child.once('close', resolve); });
  assert.equal(code, 0, stderr);
  return stdout;
}
async function assertSettingsPreserved(fixture, kind) {
  if (kind === 'unreadable') await chmod(fixture.path, 0o666);
  assert.equal(await readFile(fixture.target, 'utf8'), fixture.value);
  if (kind === 'symlink') {
    assert.equal((await lstat(fixture.path)).isSymbolicLink(), true);
    assert.equal(await readlink(fixture.path), fixture.target);
  }
}
for (const kind of ['valid', 'malformed', 'non-object', 'unreadable', 'symlink']) {
  test(`headless launch leaves ${kind} user settings untouched and applies the flag`, async t => {
    const fixture = await settingsFixture(t, kind);
    const result = await launch(fixture, 'headless');
    assert.deepEqual(JSON.parse(result.stdout), ['-p', '--autocompact', '400000', '--', 'prompt']);
    assert.equal(result.stderr, '');
    await assertSettingsPreserved(fixture, kind);
  });
}
for (const kind of ['malformed', 'non-object', 'unreadable', 'symlink']) {
  test(`terminal launch warns and preserves ${kind} user settings`, async t => {
    const fixture = await settingsFixture(t, kind);
    const result = await launch(fixture, 'terminal');
    assert.deepEqual(JSON.parse(result.stdout), ['terminal']);
    assert.match(result.stderr, /Claude context settings warning/);
    assert.doesNotMatch(result.stderr, /private-setting|SyntaxError|stack|Error:/);
    await assertSettingsPreserved(fixture, kind);
  });
}
test('terminal updates changed settings in place, keeping mode and unrelated preferences', async t => {
  const fixture = await settingsFixture(t, 'valid');
  const before = await lstat(fixture.path);
  const result = await launch(fixture, 'terminal');
  assert.deepEqual(JSON.parse(result.stdout), ['terminal']); assert.equal(result.stderr, '');
  const after = await lstat(fixture.path);
  // Written through the opened file: the same inode, no sibling copy.
  assert.equal(after.ino, before.ino);
  assert.equal(after.mode & 0o777, 0o666);
  assert.equal(await readFile(fixture.path, 'utf8'), '{\n  "model": "opus",\n  "autoCompactWindow": 400000\n}\n');
  assert.deepEqual(await readdir(fixture.directory), ['settings.json']);
});
test('terminal leaves a pretty-printed file with the managed value untouched', async t => {
  const fixture = await settingsFixture(t, 'valid');
  const current = '{\n    "model": "opus",\n    "autoCompactWindow": 400000\n}\n';
  await writeFile(fixture.path, current);
  const before = await lstat(fixture.path);
  const result = await launch(fixture, 'terminal');
  assert.equal(result.stderr, '');
  const after = await lstat(fixture.path);
  assert.equal(after.ino, before.ino); assert.equal(after.mtimeMs, before.mtimeMs);
  assert.equal(await readFile(fixture.path, 'utf8'), current);
});
test('terminal creates missing settings only when a managed value is needed', async t => {
  const fixture = await settingsFixture(t, 'valid');
  await rm(fixture.path);
  await launch(fixture, 'terminal');
  assert.equal(await readAsLauncher(fixture.path), '{\n  "autoCompactWindow": 400000\n}\n');
  assert.equal((await lstat(fixture.path)).mode & 0o777, 0o600);
  await rm(fixture.path);
  await launch({...fixture, settings: '{"auto_compact":false,"threshold":400000,"percentage_base":"window"}'}, 'terminal');
  assert.deepEqual(await readdir(fixture.directory), []);
});
// Interposes on the filesystem calls of configureTerminal: `publish` runs
// once, right before the first call that would put new content at
// settings.json (a write through any file, or a rename or link by pathname);
// `fail` makes such a call on settings.json fail like a disk error.
async function interpose(t, fixture, {publish, fail}) {
  const probe = await fsPromises.open(fixture.cli);
  const handle = Object.getPrototypeOf(probe); await probe.close();
  const real = {open: fsPromises.open, rename: fsPromises.rename, link: fsPromises.link, write: handle.write, truncate: handle.truncate};
  const opened = new WeakSet();
  let pending = publish;
  const before = async () => { if (pending) { const run = pending; pending = null; await run(); } };
  const eio = () => Object.assign(Error('injected write failure'), {code: 'EIO'});
  fsPromises.open = async (path, ...rest) => {
    const file = await real.open(path, ...rest);
    if (path === fixture.path) opened.add(file);
    return file;
  };
  for (const name of ['rename', 'link']) {
    fsPromises[name] = async (source, destination) => {
      await before();
      if (fail && destination === fixture.path) throw eio();
      return real[name](source, destination);
    };
  }
  handle.write = async function (...args) {
    await before();
    if (fail && opened.has(this)) throw eio();
    return real.write.apply(this, args);
  };
  handle.truncate = async function (...args) {
    if (fail && opened.has(this)) throw eio();
    return real.truncate.apply(this, args);
  };
  syncBuiltinESMExports();
  t.after(() => {
    Object.assign(fsPromises, {open: real.open, rename: real.rename, link: real.link});
    Object.assign(handle, {write: real.write, truncate: real.truncate});
    syncBuiltinESMExports();
  });
}
const terminalEnvironment = fixture => ({HOME: fixture.home, CLAUDE_CONFIG_DIR: fixture.directory});
const managedOriginal = '{\n  "model": "opus",\n  "autoCompactWindow": 400000\n}\n';
test('a second terminal launch during the update keeps unrelated settings', async t => {
  const fixture = await settingsFixture(t, 'valid');
  const warnings = [];
  const configure = () => configureTerminal(DEFAULT_CONTEXT_SETTINGS, terminalEnvironment(fixture), error => warnings.push(error.code));
  let second;
  await interpose(t, fixture, {publish: () => (second = configure())});
  await configure(); await second;
  assert.equal(await readFile(fixture.path, 'utf8'), managedOriginal);
  assert.deepEqual(warnings, []);
  assert.deepEqual(await readdir(fixture.directory), ['settings.json']);
});
test('concurrent terminal launches keep unrelated settings', async t => {
  const fixture = await settingsFixture(t, 'valid');
  await Promise.all(Array.from({length: 4}, () => configureTerminal(DEFAULT_CONTEXT_SETTINGS, terminalEnvironment(fixture), () => {})));
  assert.equal(await readFile(fixture.path, 'utf8'), managedOriginal);
  assert.deepEqual(await readdir(fixture.directory), ['settings.json']);
});
test('a failed settings write leaves settings.json in place', async t => {
  const fixture = await settingsFixture(t, 'valid');
  const warnings = [];
  await interpose(t, fixture, {fail: true});
  await configureTerminal(DEFAULT_CONTEXT_SETTINGS, terminalEnvironment(fixture), error => warnings.push(error.code));
  assert.deepEqual(warnings, ['EIO']);
  assert.equal(await readFile(fixture.path, 'utf8'), fixture.value);
  assert.deepEqual(await readdir(fixture.directory), ['settings.json']);
});
test('an empty settings file is reported, not taken for empty settings', async t => {
  const fixture = await settingsFixture(t, 'valid');
  await writeFile(fixture.path, '');
  const warnings = [];
  await configureTerminal(DEFAULT_CONTEXT_SETTINGS, terminalEnvironment(fixture), error => warnings.push(error));
  assert.equal(warnings.length, 1); assert.ok(warnings[0] instanceof SyntaxError);
  assert.equal(await readFile(fixture.path, 'utf8'), '');
});
test('a settings symlink installed after open is left alone', async t => {
  const fixture = await settingsFixture(t, 'valid');
  const dotfile = join(fixture.home, 'dotfile.json');
  await writeFile(dotfile, '{"theme": "dark"}\n');
  await interpose(t, fixture, {publish: async () => { await rm(fixture.path); await symlink(dotfile, fixture.path); }});
  await configureTerminal(DEFAULT_CONTEXT_SETTINGS, terminalEnvironment(fixture), () => {});
  assert.equal((await lstat(fixture.path)).isSymbolicLink(), true);
  assert.equal(await readlink(fixture.path), dotfile);
  assert.equal(await readFile(dotfile, 'utf8'), '{"theme": "dark"}\n');
});
