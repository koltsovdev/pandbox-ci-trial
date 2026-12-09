import assert from 'node:assert/strict';
import { mkdtemp, rm } from 'node:fs/promises';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

import { buildProcessSpec, createProcessSpecTransfer, loadProcessProfile, publicProcessProfile } from '../src/process-spec.mjs';

const descriptor = {
  version: 1, id: 'sandbox-user-v1', user: 'sandbox', uid: 1000, gid: 1000,
  groups: [], home: '/home/sandbox', shell: '/bin/bash',
  path: '/opt/pandbox/tools/bin:/usr/local/bin:/usr/bin:/bin', locale: 'C.UTF-8',
  environment: { CODEX_HOME: '/home/sandbox/.codex' },
};
const fingerprint = 'a'.repeat(64);

test('process profile keeps Bash as its shell contract and validates the login launcher separately', async () => {
  const profile = await loadProcessProfile('', { ...descriptor, login_shell: '/opt/pandbox/runtime/bin/bash' });
  assert.equal(profile.shell, '/bin/bash');
  assert.equal(profile.login_shell, '/opt/pandbox/runtime/bin/bash');
  assert.equal(publicProcessProfile(profile).shell, '/bin/bash');
  await assert.rejects(loadProcessProfile('', { ...descriptor, shell: '/opt/pandbox/runtime/bin/bash' }), /process profile is invalid/);
  await assert.rejects(loadProcessProfile('', { ...descriptor, login_shell: '/bin/sh' }), /process profile is invalid/);
});

test('profile scratch directory reaches terminal and managed payloads', async () => {
  const profile = await loadProcessProfile('', { ...descriptor, environment: { ...descriptor.environment, TMPDIR: '/workspace/.pandbox-tmp' } });
  for (const mode of ['terminal', 'execution']) {
    const spec = buildProcessSpec(profile, { mode, resourceID: `scratch-${mode}`, operationFingerprint: fingerprint, argv: ['/bin/sh'], cwd: '/workspace/repo' });
    assert(spec.environment.includes('TMPDIR=/workspace/.pandbox-tmp'));
  }
});

test('payload environment comes only from the profile and explicit overrides', async () => {
  const previous = { HOME: process.env.HOME, USER: process.env.USER, PATH: process.env.PATH, SENTINEL: process.env.SENTINEL, LD_PRELOAD: process.env.LD_PRELOAD, NODE_OPTIONS: process.env.NODE_OPTIONS };
  Object.assign(process.env, { HOME: '/root', USER: 'root', PATH: '/host-secret-bin', SENTINEL: 'must-not-leak', LD_PRELOAD: '/host-secret.so', NODE_OPTIONS: '--require=/host-secret.js' });
  try {
    const profile = await loadProcessProfile('', descriptor);
    const base = buildProcessSpec(profile, { mode: 'initializer', resourceID: 'init-1', operationFingerprint: fingerprint, argv: ['env'], cwd: '/workspace' });
    assert(base.environment.includes('HOME=/home/sandbox'));
    assert(base.environment.includes('USER=sandbox'));
    assert(base.environment.includes('CODEX_HOME=/home/sandbox/.codex'));
    assert(!base.environment.some(value => value.includes('must-not-leak') || value.includes('/host-secret-bin') || value.includes('/host-secret.so') || value.includes('/host-secret.js')));

    const customized = buildProcessSpec(profile, { mode: 'execution', resourceID: 'exec-1', operationFingerprint: fingerprint, argv: ['env'], cwd: '/workspace/repo', environment: { HOME: '/workspace/repo/custom-home', PATH: '/custom/bin', EMPTY: '' } });
    assert(customized.environment.includes('HOME=/workspace/repo/custom-home'));
    assert(customized.environment.includes('PATH=/custom/bin'));
    assert(customized.environment.includes('EMPTY='));
    assert.deepEqual(customized.environment, [...customized.environment].sort());
    const service = buildProcessSpec(profile, { mode: 'terminal', resourceID: 'terminal-service', operationFingerprint: fingerprint, argv: ['env'], cwd: '/workspace', defaultEnvironment: { MONGO_URL: 'mongodb://mongo:27017/pandbox' } });
    assert(service.environment.includes('MONGO_URL=mongodb://mongo:27017/pandbox'));
    assert.throws(() => buildProcessSpec(profile, { mode: 'execution', resourceID: 'exec-2', operationFingerprint: fingerprint, argv: ['true'], cwd: '/', environment: { PANDBOX_SUPERVISOR: '/tmp/evil' } }), /environment is invalid/);
    const trusted = buildProcessSpec(profile, { mode: 'terminal', resourceID: 'terminal-codex', operationFingerprint: fingerprint, argv: ['true'], cwd: '/', trustedEnvironment: { PANDBOX_CODEX_OBSERVER_PROXY: '/tmp/proxy.sock' } });
    assert(trusted.environment.includes('PANDBOX_CODEX_OBSERVER_PROXY=/tmp/proxy.sock'));
    assert.throws(() => buildProcessSpec(profile, { mode: 'terminal', resourceID: 'terminal-bad-trust', operationFingerprint: fingerprint, argv: ['true'], cwd: '/', trustedEnvironment: { PATH: '/tmp/evil' } }), /trusted process specification environment is invalid/);
  } finally {
    for (const [key, value] of Object.entries(previous)) value === undefined ? delete process.env[key] : process.env[key] = value;
  }
});

test('one-shot process spec socket transfers one complete frame and is removed', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-process-spec-'));
  try {
    const profile = await loadProcessProfile('', descriptor);
    const spec = buildProcessSpec(profile, { mode: 'execution', resourceID: 'exec-transfer', operationFingerprint: fingerprint, argv: ['true'], cwd: '/' });
    const transfer = await createProcessSpecTransfer(directory, spec, 1_000);
    const bytes = await new Promise((resolve, reject) => {
      const chunks = [];
      const socket = net.createConnection(transfer.socketPath);
      socket.on('data', chunk => {
        chunks.push(chunk);
        const received = Buffer.concat(chunks);
        if (received.length >= 4 && received.length === received.readUInt32BE(0) + 4) socket.write('accepted\n');
      });
      socket.on('end', () => resolve(Buffer.concat(chunks)));
      socket.on('error', reject);
    });
    await transfer.delivered;
		const length = bytes.readUInt32BE(0);
		assert.equal(length, bytes.length - 4);
		assert.deepEqual(JSON.parse(bytes.subarray(4).toString('utf8')), spec);
    await assert.rejects(new Promise((resolve, reject) => {
      const socket = net.createConnection(transfer.socketPath);
      socket.on('connect', resolve);
      socket.on('error', reject);
    }));
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test('ProcessSpec canonical JSON stays compatible with the Go validator', async () => {
  const profile = await loadProcessProfile('', descriptor);
  const spec = buildProcessSpec(profile, {
    mode: 'execution', resourceID: 'cross-language', operationFingerprint: 'b'.repeat(64),
    argv: ['env'], cwd: '/workspace/repo', environment: { EMPTY: '', CUSTOM: 'value' },
  });
  assert.equal(profile.digest, '98cdf0ecedb822f89b7c25336cec6f2cc94b0515aceef1cd6cc2619ec01a76ae');
  assert.equal(spec.digest, 'a909e3887914376fd65641f84f8f5a0d5c1a93c3172e8ae3393f3431472cb581');
});

test('an unclaimed process specification expires and removes its socket', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-process-spec-timeout-'));
  try {
    const profile = await loadProcessProfile('', descriptor);
    const spec = buildProcessSpec(profile, { mode: 'initializer', resourceID: 'init-timeout', operationFingerprint: fingerprint, argv: ['true'], cwd: '/' });
    const transfer = await createProcessSpecTransfer(directory, spec, 20);
    await assert.rejects(transfer.delivered, /did not receive process specification/);
    await assert.rejects(new Promise((resolve, reject) => {
      const socket = net.createConnection(transfer.socketPath);
      socket.on('connect', resolve);
      socket.on('error', reject);
    }));
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test('a connected non-reading process specification peer remains bounded by the delivery deadline', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-process-spec-stalled-'));
  try {
    const profile = await loadProcessProfile('', descriptor);
    const spec = buildProcessSpec(profile, {
      mode: 'execution', resourceID: 'exec-stalled', operationFingerprint: fingerprint,
      argv: ['printf', ...Array(64).fill('x'.repeat(14_000))], cwd: '/',
    });
    const transfer = await createProcessSpecTransfer(directory, spec, 30);
    const peer = net.createConnection(transfer.socketPath);
    peer.on('error', () => {});
    await new Promise((resolveConnect, reject) => { peer.once('connect', resolveConnect); peer.once('error', reject); });
    peer.pause();
    const rejected = assert.rejects(transfer.delivered, /did not receive process specification/);
    t.mock.timers.tick(31);
    await rejected;
    peer.destroy();
    await transfer.cleanup();
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test('disconnecting a process specification peer is contained to that transfer', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-process-spec-disconnect-'));
  try {
    const profile = await loadProcessProfile('', descriptor);
    const spec = buildProcessSpec(profile, {
      mode: 'execution', resourceID: 'exec-disconnect', operationFingerprint: fingerprint,
      argv: ['printf', ...Array(64).fill('x'.repeat(14_000))], cwd: '/',
    });
    const transfer = await createProcessSpecTransfer(directory, spec, 1_000);
    const peer = net.createConnection(transfer.socketPath);
    peer.on('error', () => {});
    await new Promise((resolveConnect, reject) => { peer.once('connect', resolveConnect); peer.once('error', reject); });
    peer.pause();
    peer.destroy();
    await assert.rejects(transfer.delivered);
    await transfer.cleanup();
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test('empty non-executable argv values remain valid process arguments', async () => {
  const profile = await loadProcessProfile('', descriptor);
  assert.doesNotThrow(() => buildProcessSpec(profile, {
    mode: 'execution', resourceID: 'exec-empty-arg', operationFingerprint: fingerprint,
    argv: ['printf', '<%s>', ''], cwd: '/',
  }));
});

test('trusted launch environment enforces names and mode before supervisor dispatch', async () => {
 const { TRUSTED_ENVIRONMENT } = await import('../src/process-spec.mjs');
 const profile = await loadProcessProfile('', descriptor);
 for(const mode of ['terminal','execution','initializer']) for(const [name,scope] of Object.entries(TRUSTED_ENVIRONMENT)) {
  const input={mode,resourceID:'policy-test',operationFingerprint:fingerprint,argv:['true'],cwd:'/tmp',trustedEnvironment:{[name]:'private-value'}};
  if(scope==='any'||scope===mode) assert.ok(buildProcessSpec(profile,input).environment.includes(name+'=private-value'));
  else assert.throws(()=>buildProcessSpec(profile,input),error=>error.message.includes(name)&&!error.message.includes('private-value'));
  assert.throws(()=>buildProcessSpec(profile,{...input,trustedEnvironment:{PANDBOX_UNKNOWN:'private-value'}}),/PANDBOX_UNKNOWN/);
  assert.throws(()=>buildProcessSpec(profile,{...input,trustedEnvironment:{},environment:{[name]:'private-value'}}),/environment is invalid/);
 }
});
