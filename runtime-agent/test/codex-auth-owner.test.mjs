import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { existsSync } from 'node:fs';
import { chmod, mkdtemp, mkdir, readFile, readdir, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { atomicJSON } from '../src/durable-store.mjs';
import { startCodexAuthOwner } from '../src/codex-auth-owner.mjs';

function jwt(expiresIn = 3600, marker = 'token') {
  const encode = value => Buffer.from(JSON.stringify(value)).toString('base64url');
  return `${encode({ alg: 'none' })}.${encode({ exp: Math.floor(Date.now() / 1000) + expiresIn, marker })}.x`;
}

function auth(marker, account = 'account-1', expiresIn = 3600) {
  return { auth_mode: 'chatgpt', tokens: { access_token: jwt(expiresIn, marker), id_token: jwt(expiresIn, `id-${marker}`), refresh_token: `refresh-${marker}`, account_id: account }, last_refresh: '2026-09-16T00:00:00.000Z' };
}

async function fixture(t) {
  const root = await mkdtemp(join(tmpdir(), 'pandbox-auth-owner-'));
  const privateDir = join(root, 'private');
  t.after(async () => {
    if (process.getuid?.() === 0) await runAsSandbox(process.execPath, ['-e', `require('node:fs').rmSync(process.argv[1],{recursive:true,force:true})`, privateDir]);
    await rm(root, { recursive: true, force: true });
  });
  const publicDir = join(root, 'projection');
  await mkdir(publicDir);
  if (process.getuid?.() === 0) {
    await chmod(root, 0o777);
    await runAsSandbox(process.execPath, ['-e', `const fs=require('node:fs');fs.mkdirSync(process.argv[1],{mode:0o777});fs.chmodSync(process.argv[1],0o777)`, privateDir]);
  } else await mkdir(privateDir);
  return { authFile: join(privateDir, 'auth.json'), projectionFile: join(publicDir, 'auth.json'), statusFile: join(publicDir, 'status.json') };
}

async function writePrivate(filename, value) {
  if (process.getuid?.() === 0) {
    await runAsSandbox(process.execPath, ['-e', `require('node:fs').writeFileSync(process.argv[1],process.argv[2],{mode:0o600})`, filename, JSON.stringify(value)]);
  } else await writeFile(filename, JSON.stringify(value), { mode: 0o600 });
}

async function runAsSandbox(command, args) {
  const child = spawn(command, args, { uid: 1000, gid: 1000, stdio: ['ignore', 'pipe', 'pipe'] });
  const output = [];
  const errors = [];
  child.stdout.on('data', chunk => output.push(chunk));
  child.stderr.on('data', chunk => errors.push(chunk));
  const code = await new Promise((resolve, reject) => { child.once('error', reject); child.once('close', resolve); });
  if (code !== 0) throw new Error(Buffer.concat(errors).toString('utf8') || `${command} exited ${code}`);
  return Buffer.concat(output);
}

async function readPrivate(filename) {
  if (process.getuid?.() === 0) {
    return runAsSandbox(process.execPath, ['-e', `process.stdout.write(require('node:fs').readFileSync(process.argv[1]))`, filename]);
  }
  return readFile(filename);
}

async function waitUntil(check, description, timeout = 3_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const result = await check();
    if (result) return result;
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  throw new Error(`timed out waiting for ${description}`);
}

test('empty private auth storage waits for production login without starting app-server', async t => {
	const files = await fixture(t);
	let clients = 0;
	const owner = await startCodexAuthOwner({ ...files, generation: 'generation-empty', startImmediately: false, readPrivateAuth: async () => null, createClient: async () => { clients++; throw new Error('must not start'); } });
	t.after(() => owner.close());
	await owner.checkNow();
	const status = await owner.status();
	assert.equal(status.state, 'checking');
	assert.equal(status.reason, 'awaiting_login');
	assert.equal(clients, 0);
});

test('owner refreshes with official client and atomically publishes access-only credentials', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('r0'));
  const calls = [];
  const client = {
    async request(method, params) {
      calls.push([method, params]);
      if (method === 'account/read') await writePrivate(files.authFile, auth('r1'));
      return {};
    },
    async close() {},
  };
  const projectionUID = process.getuid?.() === 0 ? 1000 : process.getuid();
  const projectionGID = process.getgid?.() === 0 ? 1000 : process.getgid();
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-1', projectionUID, projectionGID, createClient: async () => client, startImmediately: false });
  t.after(() => owner.close());
  await owner.checkNow();
  const projection = JSON.parse(await readFile(files.projectionFile, 'utf8'));
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.deepEqual(calls.map(([method]) => method), ['account/read', 'account/rateLimits/read']);
  assert.equal(calls[0][1].refreshToken, false);
  assert.equal(projection.auth_mode, 'chatgptAuthTokens');
  assert.equal(projection.tokens.refresh_token, '');
  assert.equal(JSON.parse(Buffer.from(projection.tokens.access_token.split('.')[1], 'base64url')).marker, 'r1');
  assert.doesNotMatch(JSON.stringify(projection), /refresh-r1/);
  const projectionMetadata = await stat(files.projectionFile);
  assert.equal(projectionMetadata.mode & 0o777, 0o444);
  assert.equal(projectionMetadata.uid, projectionUID);
  assert.equal(projectionMetadata.gid, projectionGID);
  assert.equal(status.state, 'connected');
  assert.equal(status.generation, 'generation-1');
  assert.equal(status.credential_revision, 1);
  await owner.revoke();
  await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
  await assert.rejects(readFile(files.statusFile), { code: 'ENOENT' });
});

test('required refresh must change the private credential before publication', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('old', 'account-1', 60));
  const calls = [];
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-refresh-unconfirmed', startImmediately: false, createClient: async () => ({
    async request(method, params) { calls.push([method, params]); return {}; }, async close() {},
  }) });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.equal(calls[0][0], 'account/read');
  assert.equal(calls[0][1].refreshToken, true);
  assert.equal(calls.some(([method]) => method === 'account/rateLimits/read'), false);
  assert.equal(status.state, 'unavailable');
  assert.equal(status.reason, 'refresh_unconfirmed');
  await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
});

test('successful required refresh verifies and publishes the changed generation', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('old', 'account-1', 60));
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-refresh', startImmediately: false, createClient: async () => ({
    async request(method, params) {
      if (method === 'account/read' && params.refreshToken) await writePrivate(files.authFile, auth('new'));
      return {};
    }, async close() {},
  }) });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  const projection = JSON.parse(await readFile(files.projectionFile, 'utf8'));
  assert.equal(status.state, 'connected');
  assert.equal(JSON.parse(Buffer.from(projection.tokens.access_token.split('.')[1], 'base64url')).marker, 'new');
});

test('initialization timeout cancels the client startup and bounds shutdown', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('timeout'));
  let canceled = false;
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-init-timeout', timeout: 30, startImmediately: false, createClient: signal => new Promise((_, reject) => {
    signal.addEventListener('abort', () => { canceled = true; reject(signal.reason); }, { once: true });
  }) });
  const started = Date.now();
  await owner.checkNow();
  await owner.close();
  assert.equal(canceled, true);
  assert.ok(Date.now() - started < 500);
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.equal(status.state, 'unavailable');
  assert.equal(status.reason, 'verification_timeout');
});

test('initialization timeout kills and waits for a silent app-server process', { timeout: 10_000 }, async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('silent'));
  const root = join(files.authFile, '..', '..');
  const server = join(root, 'silent-app-server.mjs');
  const command = join(root, 'silent-codex');
  const pidFile = join(root, 'silent.pid');
  await writeFile(server, `
import {writeFile} from 'node:fs/promises';
process.on('SIGTERM',()=>{});
await writeFile(process.env.PANDBOX_TEST_PID_FILE,String(process.pid));
process.stdin.resume();
setInterval(()=>{},1000);
`);
  await writeFile(command, `#!/bin/sh\nexec "${process.execPath}" "${server}" "$@"\n`, { mode: 0o755 });
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-silent-init', timeout: 250, startImmediately: false,
    codexCommand: command,
    environment: { ...process.env, CODEX_HOME: join(root, 'private'), PANDBOX_TEST_PID_FILE: pidFile },
  });
  await owner.checkNow();
  await owner.close();
  const pid = Number(await readFile(pidFile, 'utf8'));
  assert.throws(() => process.kill(pid, 0), error => error?.code === 'ESRCH');
});

test('production private reads and app-server use the sandbox file identity', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('identity'));
  const root = join(files.authFile, '..', '..');
  const server = join(root, 'fake-app-server.mjs');
  const command = join(root, 'fake-codex');
  const uidFile = join(root, 'app-server.uid');
  await writeFile(server, `
import {createInterface} from 'node:readline';
import {writeFile} from 'node:fs/promises';
await writeFile(process.env.PANDBOX_TEST_UID_FILE, String(process.getuid()));
createInterface({input:process.stdin}).on('line', line => {
  const value=JSON.parse(line); if(value.id!==undefined) process.stdout.write(JSON.stringify({id:value.id,result:{}})+'\\n');
});
`);
  await writeFile(command, `#!/bin/sh\nexec "${process.execPath}" "${server}" "$@"\n`, { mode: 0o755 });
  await chmod(command, 0o755);
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-identity', startImmediately: false,
    codexCommand: command,
    environment: { ...process.env, CODEX_HOME: join(root, 'private'), PANDBOX_TEST_UID_FILE: uidFile },
  });
  t.after(() => owner.close());
  await owner.checkNow();
  assert.equal(await readFile(uidFile, 'utf8'), String(process.getuid?.() === 0 ? 1000 : process.getuid()));
  assert.equal(JSON.parse(await readFile(files.statusFile, 'utf8')).state, 'connected');
});

test('protected request rejection requires a changed refresh generation', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('rejected'));
  const calls = [];
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-2', startImmediately: false, createClient: async () => ({
    async request(method, params) { calls.push([method, params]); if (method === 'account/rateLimits/read') throw new Error('401 unauthorized'); return {}; },
    async close() {},
  }) });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.equal(status.state, 'unavailable');
  assert.equal(status.reason, 'refresh_unconfirmed');
  assert.deepEqual(calls.map(([method]) => method), ['account/read', 'account/rateLimits/read', 'account/read']);
  assert.equal(calls[2][1].refreshToken, true);
  await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
});

test('rejected future access token recovers once through the sole refresh owner', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('access-0'));
  const calls = [];
  let generation = 0;
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-access-recovery', startImmediately: false, createClient: async () => ({
    async request(method, params) {
      calls.push([method, params]);
      if (method === 'account/rateLimits/read' && generation === 0) throw new Error('401 unauthorized');
      if (method === 'account/read' && params.refreshToken) {
        generation = 1;
        await writePrivate(files.authFile, auth('access-1'));
      }
      return {};
    },
    async close() {},
  }) });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  const projection = JSON.parse(await readFile(files.projectionFile, 'utf8'));
  assert.equal(status.state, 'connected');
  assert.equal(JSON.parse(Buffer.from(projection.tokens.access_token.split('.')[1], 'base64url')).marker, 'access-1');
  assert.deepEqual(calls.map(([method]) => method), ['account/read', 'account/rateLimits/read', 'account/read', 'account/rateLimits/read']);
});

test('second authorization rejection after recovery requires login', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('access-0'));
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-access-rejected-twice', startImmediately: false, createClient: async () => ({
    async request(method, params) {
      if (method === 'account/read' && params.refreshToken) await writePrivate(files.authFile, auth('access-1'));
      if (method === 'account/rateLimits/read') throw new Error('401 unauthorized');
      return {};
    },
    async close() {},
  }) });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.equal(status.state, 'reconnect_required');
  assert.equal(status.reason, 'authorization_rejected');
  await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
});

test('publication failure and account replacement fail closed', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('next'));
  await atomicJSON(files.projectionFile, { auth_mode: 'chatgptAuthTokens', tokens: { access_token: jwt(), id_token: jwt(), refresh_token: '', account_id: 'other-account' } }, 0o444);
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-3', startImmediately: false, createClient: async () => ({ async request() { return {}; }, async close() {} }) });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  const unchanged = JSON.parse(await readFile(files.projectionFile, 'utf8'));
  assert.equal(status.state, 'reconnect_required');
  assert.equal(status.reason, 'account_changed');
  assert.equal(unchanged.tokens.account_id, 'other-account');
});

test('projection storage failure cannot publish Connected', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('storage'));
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-storage', startImmediately: false,
    createClient: async () => ({ async request() { return {}; }, async close() {} }),
    writeJSON: async (filename, value, mode) => {
      if (filename.endsWith('/auth.json')) throw new Error('injected projection fsync failure');
      return atomicJSON(filename, value, mode);
    },
  });
  t.after(() => owner.close());
  await owner.checkNow();
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.equal(status.state, 'unavailable');
  assert.notEqual(status.state, 'connected');
  await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
});

test('network and quota failures are unavailable rather than revoked', async t => {
  for (const [message, reason] of [
    ['ECONNRESET', 'verification_unavailable'],
    ['429 rate limit', 'provider_rate_limited'],
    ['failed to fetch codex rate limits: Decode error', 'verification_unavailable'],
  ]) {
    const files = await fixture(t);
    await writePrivate(files.authFile, auth(message));
    const owner = await startCodexAuthOwner({ ...files, generation: `generation-${reason}`, startImmediately: false, createClient: async () => ({ async request() { throw new Error(message); }, async close() {} }) });
    await owner.checkNow();
    const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
    assert.equal(status.state, 'unavailable');
    assert.equal(status.reason, reason);
    await owner.close();
  }
});

test('revocation waits for an in-flight check and removes its late publication', async t => {
  const files = await fixture(t); await writePrivate(files.authFile, auth('late'));
  let release; const blocked = new Promise(resolve => { release = resolve; });
  let started; const entered = new Promise(resolve => { started = resolve; });
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-late', startImmediately: false, createClient: async () => ({
    async request(method) { if (method === 'account/read') { started(); await blocked; } return {}; }, async close() {},
  }) });
  const check = owner.checkNow(); await entered; const revoke = owner.revoke(); release(); await Promise.all([check, revoke]);
  await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
  await assert.rejects(readFile(files.statusFile), { code: 'ENOENT' });
});

test('delayed cleanup is physically confined to its credential generation', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('first'));
  const client = { async request() { return {}; }, async close() {} };
  const first = await startCodexAuthOwner({ ...files, generation: 'generation-cleanup-old', createClient: async () => client, startImmediately: false });
  t.after(() => first.close());
  await first.checkNow();

  // The replacement may publish byte-identical credentials. It must still
  // claim the stable path for its own generation before old cleanup resumes.
  await writePrivate(files.authFile, auth('first'));
  const second = await startCodexAuthOwner({ ...files, generation: 'generation-cleanup-new', createClient: async () => client, startImmediately: false });
  t.after(() => second.close());
  await second.checkNow();
  await first.revoke();

  const projection = JSON.parse(await readFile(files.projectionFile, 'utf8'));
  const status = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.equal(JSON.parse(Buffer.from(projection.tokens.access_token.split('.')[1], 'base64url')).marker, 'first');
  assert.equal(status.generation, 'generation-cleanup-new');
});

test('projection publication waits for the interprocess cleanup lock', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('locked'));
  const client = { async request() { return {}; }, async close() {} };
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-lock', createClient: async () => client, startImmediately: false });
  t.after(() => owner.close());
  const lockFile = join(files.projectionFile, '..', '.pandbox-auth-projection.lock');
  const blocker = spawn('flock', ['-x', lockFile, process.execPath, '-e', `process.stdout.write('locked');process.stdin.resume()`], {
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  t.after(() => { blocker.kill('SIGKILL'); });
  await new Promise((resolve, reject) => {
    blocker.once('error', reject);
    blocker.stdout.once('data', resolve);
  });
  const check = owner.checkNow();
  const early = await Promise.race([check.then(() => true), new Promise(resolve => setTimeout(() => resolve(false), 50))]);
  assert.equal(early, false, 'publication bypassed the cleanup lock');
  blocker.stdin.end();
  await new Promise((resolve, reject) => {
    blocker.once('error', reject);
    blocker.once('exit', code => code === 0 ? resolve() : reject(new Error(`lock holder exited ${code}`)));
  });
  await check;
  assert.equal(JSON.parse(await readFile(files.projectionFile, 'utf8')).tokens.account_id, 'account-1');
});

for (const operation of ['close', 'revoke']) {
  test(`${operation} cancels projection publication and joins its lock waiter`, async t => {
    const files = await fixture(t);
    await writePrivate(files.authFile, auth(`cancel-${operation}`));
    const client = { async request() { return {}; }, async close() {} };
    const owner = await startCodexAuthOwner({ ...files, generation: `generation-cancel-${operation}`, publicationTimeout: 5_000, createClient: async () => client, startImmediately: false });
    const lockFile = join(files.projectionFile, '..', '.pandbox-auth-projection.lock');
    const blocker = spawn('flock', ['-x', lockFile, process.execPath, '-e', `process.stdout.write('locked');process.stdin.resume()`], {
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    t.after(() => { blocker.kill('SIGKILL'); });
    await new Promise((resolve, reject) => {
      blocker.once('error', reject);
      blocker.stdout.once('data', resolve);
    });
    const check = owner.checkNow();
    await new Promise(resolve => setTimeout(resolve, 50));
    const stopped = await Promise.race([
      owner[operation]().then(() => true),
      new Promise(resolve => setTimeout(() => resolve(false), 500)),
    ]);
    assert.equal(stopped, true, `${operation} did not join the canceled projection publisher`);
    blocker.stdin.end();
    await new Promise((resolve, reject) => {
      blocker.once('error', reject);
      blocker.once('exit', code => code === 0 ? resolve() : reject(new Error(`lock holder exited ${code}`)));
    });
    await check;
    await new Promise(resolve => setTimeout(resolve, 50));
    await assert.rejects(readFile(files.projectionFile), { code: 'ENOENT' });
    assert.equal((await readdir(join(files.projectionFile, '..'))).some(name => name.endsWith('.tmp-link')), false);
  });
}

test('startup projection publication has a bounded lock wait and leaves no late publisher', async t => {
  const files = await fixture(t);
  const lockFile = join(files.projectionFile, '..', '.pandbox-auth-projection.lock');
  const blocker = spawn('flock', ['-x', lockFile, process.execPath, '-e', `process.stdout.write('locked');process.stdin.resume()`], {
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  t.after(() => { blocker.kill('SIGKILL'); });
  await new Promise((resolve, reject) => {
    blocker.once('error', reject);
    blocker.stdout.once('data', resolve);
  });
  await assert.rejects(
    startCodexAuthOwner({ ...files, generation: 'generation-startup-timeout', publicationTimeout: 30, startImmediately: false }),
    error => error?.ownerReason === 'projection_publication_timeout',
  );
  blocker.stdin.end();
  await new Promise((resolve, reject) => {
    blocker.once('error', reject);
    blocker.once('exit', code => code === 0 ? resolve() : reject(new Error(`lock holder exited ${code}`)));
  });
  await new Promise(resolve => setTimeout(resolve, 50));
  await assert.rejects(readFile(files.statusFile), { code: 'ENOENT' });
  assert.equal((await readdir(join(files.projectionFile, '..'))).some(name => name.endsWith('.tmp-link')), false);
});

test('publisher leader exit cannot leave an untracked writer or late credentials', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('leader-exit'));
  const root = join(files.projectionFile, '..', '..');
  const marker = join(root, 'publisher.json');
  const fifo = join(root, 'resume-publisher');
  const mkfifo = spawn('mkfifo', [fifo], { stdio: 'ignore' });
  assert.equal((await once(mkfifo, 'exit'))[0], 0);
  const preload = join(root, 'publication-barrier.cjs');
  await writeFile(preload, `
const fs=require('node:fs');
const original=fs.symlinkSync.bind(fs);
fs.symlinkSync=(target,temporary,...args)=>{
  if(String(temporary).includes('/auth.json.')&&String(temporary).endsWith('.tmp-link')){
    fs.writeFileSync(${JSON.stringify(marker)},JSON.stringify({writer:process.pid,parent:process.ppid}));
    const fd=fs.openSync(${JSON.stringify(fifo)},'r');
    fs.readSync(fd,Buffer.alloc(1),0,1,null);fs.closeSync(fd);
  }
  return original(target,temporary,...args);
};
`);
  const originalNodeOptions = process.env.NODE_OPTIONS;
  process.env.NODE_OPTIONS = `${originalNodeOptions ?? ''} --require=${preload}`.trim();
  let owner;
  let checking;
  let writerPID;
  try {
    owner = await startCodexAuthOwner({
      ...files, generation: 'generation-leader-exit', publicationTimeout: 5_000, startImmediately: false,
      createClient: async () => ({ async request() { return {}; }, async close() {} }), logger: { warn() {} },
    });
    checking = owner.checkNow();
    const identity = await waitUntil(async () => {
      try { return JSON.parse(await readFile(marker, 'utf8')); } catch { return null; }
    }, 'publisher barrier');
    writerPID = identity.writer;
    assert.equal(identity.parent, process.pid, 'flock did not exec the tracked writer');
    process.kill(writerPID, 'SIGKILL');
    await checking;
    await owner.close();
    assert.equal(existsSync(`/proc/${writerPID}`), false, 'writer survived owner close');
    assert.equal(existsSync(files.projectionFile), false, 'credentials were published after writer exit');
    assert.equal((await readdir(join(files.projectionFile, '..'))).some(name => name.endsWith('.tmp-link')), false);
  } finally {
    if (originalNodeOptions === undefined) delete process.env.NODE_OPTIONS;
    else process.env.NODE_OPTIONS = originalNodeOptions;
    if (writerPID && existsSync(`/proc/${writerPID}`)) {
      try { process.kill(writerPID, 'SIGKILL'); } catch {}
    }
    await owner?.close();
    await checking;
  }
});

test('owner restart advances the durable revision without rolling projection back', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('first'));
  const client = { async request() { return {}; }, async close() {} };
  const first = await startCodexAuthOwner({ ...files, generation: 'generation-restart', createClient: async () => client, startImmediately: false });
  await first.checkNow();
  const before = JSON.parse(await readFile(files.statusFile, 'utf8'));
  await first.close();

  await writePrivate(files.authFile, auth('second'));
  const second = await startCodexAuthOwner({ ...files, generation: 'generation-restart', createClient: async () => client, startImmediately: false });
  t.after(() => second.close());
  await second.checkNow();
  const after = JSON.parse(await readFile(files.statusFile, 'utf8'));
  const projection = JSON.parse(await readFile(files.projectionFile, 'utf8'));
  assert.equal(after.credential_revision, before.credential_revision + 1);
  assert.ok(after.revision > before.revision);
  assert.equal(JSON.parse(Buffer.from(projection.tokens.access_token.split('.')[1], 'base64url')).marker, 'second');
});

test('repeated health checks verify access without rotating or republishing credentials', async t => {
  const files = await fixture(t);
  await writePrivate(files.authFile, auth('stable'));
  const calls = [];
  const owner = await startCodexAuthOwner({ ...files, generation: 'generation-stable', createClient: async () => ({
    async request(method, params) { calls.push([method, params]); return {}; }, async close() {},
  }), startImmediately: false });
  t.after(() => owner.close());
  await owner.checkNow();
  const first = JSON.parse(await readFile(files.statusFile, 'utf8'));
  await owner.checkNow();
  const second = JSON.parse(await readFile(files.statusFile, 'utf8'));
  assert.deepEqual(calls.filter(([method]) => method === 'account/read').map(([, params]) => params.refreshToken), [false, false]);
  assert.equal(second.credential_revision, first.credential_revision);
  assert.ok(second.revision > first.revision);
});

test('same-connection turnover preserves private rotation and fences stale publication and cleanup', async t => {
 const files = await fixture(t);
 await writePrivate(files.authFile,auth('saved'));
 const client={async request(){return {};},async close(){}};
 const first=await startCodexAuthOwner({...files,generation:'stable-connection',instance:'old-instance',createClient:async()=>client,startImmediately:false,logger:{warn(){}}});
 t.after(()=>first.close());await first.checkNow();
 const before=await readPrivate(files.authFile);
 await first.close();assert.deepEqual(await readPrivate(files.authFile),before);
 await writePrivate(files.authFile,auth('rotated'));
 const second=await startCodexAuthOwner({...files,generation:'stable-connection',instance:'new-instance',createClient:async()=>client,startImmediately:false});
 t.after(()=>second.close());await second.checkNow();
 const current=JSON.parse(await readFile(files.statusFile,'utf8'));
 assert.equal(current.instance_id,'new-instance');assert.equal(current.state,'connected');
 await first.revoke();
 assert.equal(JSON.parse(await readFile(files.statusFile,'utf8')).instance_id,'new-instance');
 assert.equal(JSON.parse(await readPrivate(files.authFile)).tokens.refresh_token,'refresh-rotated');
 assert.equal(JSON.parse(Buffer.from(JSON.parse(await readFile(files.projectionFile,'utf8')).tokens.access_token.split('.')[1],'base64url')).marker,'rotated');
});

test('a late same-generation publisher cannot replace a newer incarnation',async t=>{
 const files=await fixture(t);await writePrivate(files.authFile,auth('valid'));
 let entered,release;const blocked=new Promise(r=>release=r);const reached=new Promise(r=>entered=r);
 const first=await startCodexAuthOwner({...files,generation:'same',instance:'old',startImmediately:false,logger:{warn(){}},createClient:async()=>({async request(method){if(method==='account/read'){entered();await blocked;}return{};},async close(){}})});
 t.after(()=>first.close());const pending=first.checkNow();await reached;
 const second=await startCodexAuthOwner({...files,generation:'same',instance:'new',startImmediately:false,createClient:async()=>({async request(){return{};},async close(){}})});
 t.after(()=>second.close());await second.checkNow();release();await pending;
 assert.equal(JSON.parse(await readFile(files.statusFile,'utf8')).instance_id,'new');
 assert.equal((await second.status()).state,'connected');await first.revoke();assert.equal(JSON.parse(await readFile(files.statusFile,'utf8')).instance_id,'new');
});
