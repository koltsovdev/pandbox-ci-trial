import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { createServer } from 'node:http';
import { chmod, mkdtemp, mkdir, readFile, rm, symlink, writeFile } from 'node:fs/promises';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';
import { startCodexAuthOwner } from '../src/codex-auth-owner.mjs';

const binary = process.env.PANDBOX_CODEX_E2E_BINARY;

async function runAsSandbox(command, args) {
  const result = await runAsSandboxCapture(command, args);
  if (result.code !== 0) throw new Error(result.stderr || `${command} exited ${result.code}`);
  return result;
}

async function runAsSandboxCapture(command, args, environment) {
  const child = spawn(command, args, {
    uid: process.getuid?.() === 0 ? 1000 : undefined,
    gid: process.getuid?.() === 0 ? 1000 : undefined,
    env: environment,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  const output = [];
  const errors = [];
  child.stdout.on('data', chunk => output.push(chunk));
  child.stderr.on('data', chunk => errors.push(chunk));
  const code = await new Promise((resolve, reject) => { child.once('error', reject); child.once('exit', resolve); });
  return { code, stdout: Buffer.concat(output).toString('utf8'), stderr: Buffer.concat(errors).toString('utf8') };
}

async function writeSandboxFile(filename, value, mode = 0o600) {
  if (process.getuid?.() === 0) {
    await runAsSandbox(process.execPath, ['-e', `require('node:fs').writeFileSync(process.argv[1],process.argv[2],{mode:Number(process.argv[3])})`, filename, value, String(mode)]);
  } else await writeFile(filename, value, { mode });
}

function jwt(marker) {
  const encode = value => Buffer.from(JSON.stringify(value)).toString('base64url');
  return `${encode({ alg: 'none' })}.${encode({ exp: Math.floor(Date.now() / 1000) + 3600, marker, email: 'fixture@example.invalid', 'https://api.openai.com/auth': { chatgpt_user_id: 'synthetic-user', chatgpt_account_id: 'account', chatgpt_plan_type: 'pro' } })}.synthetic`;
}

test('production owner reads a 0600 login credential and publishes through real Codex', { skip: !binary, timeout: 30_000 }, async t => {
  const root = await mkdtemp(join(tmpdir(), 'pandbox-real-auth-owner-'));
  const privateDir = join(root, 'private');
  let owner;
  let server;
  t.after(async () => {
    await owner?.close();
    server?.closeAllConnections?.();
    if (server) await new Promise(resolve => server.close(resolve));
    if (process.getuid?.() === 0) await runAsSandbox(process.execPath, ['-e', `require('node:fs').rmSync(process.argv[1],{recursive:true,force:true})`, privateDir]);
    await rm(root, { recursive: true, force: true });
  });
  const projectionDir = join(root, 'projection');
  await mkdir(projectionDir);
  if (process.getuid?.() === 0) {
    await chmod(root, 0o777);
    await runAsSandbox(process.execPath, ['-e', `const fs=require('node:fs');fs.mkdirSync(process.argv[1],{mode:0o777});fs.chmodSync(process.argv[1],0o777)`, privateDir]);
  } else await mkdir(privateDir);
  const access = jwt('access-0');
  const authFile = join(privateDir, 'auth.json');
  await writeSandboxFile(authFile, JSON.stringify({
    auth_mode: 'chatgpt',
    tokens: { access_token: access, id_token: access, refresh_token: 'synthetic-refresh', account_id: 'account' },
    last_refresh: '2026-09-16T00:00:00.000Z',
  }), 0o600);

  const usageTokens = [];
  server = createServer((request, response) => {
    if (request.url?.endsWith('/backend-api/wham/accounts/check') || request.url?.endsWith('/api/codex/accounts/check')) {
      reply(response, 200, { accounts: [{ id: 'account', workspace_backend_origin: 'https://chatgpt.com', account_routing_override: 'NO_CONSTRAINT' }] });
      return;
    }
    if (request.url?.endsWith('/usage')) usageTokens.push(request.headers.authorization ?? '');
    const value = request.url?.endsWith('/usage')
      ? { account_id: 'account', plan_type: 'pro', rate_limit: { allowed: true, limit_reached: false, primary_window: { used_percent: 0, limit_window_seconds: 3600, reset_after_seconds: 3600, reset_at: Math.floor(Date.now() / 1000) + 3600 } } }
      : {};
    const body = JSON.stringify(value);
    response.writeHead(200, { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) });
    response.end(body);
  });
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  const address = server.address();
  assert.ok(address && typeof address === 'object');
  await writeSandboxFile(join(privateDir, 'config.toml'), `cli_auth_credentials_store="file"\nchatgpt_base_url="http://127.0.0.1:${address.port}"\ncheck_for_update_on_startup=false\n`, 0o600);

  owner = await startCodexAuthOwner({
    authFile,
    projectionFile: join(projectionDir, 'auth.json'),
    generation: 'real-owner-generation',
    codexCommand: binary,
    environment: { PATH: process.env.PATH, LANG: 'C.UTF-8', HOME: root, USER: 'sandbox', LOGNAME: 'sandbox', CODEX_HOME: privateDir, NO_PROXY: '127.0.0.1,localhost' },
    ...(process.getuid?.() === 0 ? { projectionUID: 1000, projectionGID: 1000 } : {}),
    startImmediately: false,
  });
  await owner.checkNow();
  const status = await owner.status();
  const projection = JSON.parse(await readFile(join(projectionDir, 'auth.json'), 'utf8'));
  assert.equal(status.state, 'connected');
  assert.deepEqual(usageTokens, [`Bearer ${access}`]);
  assert.equal(projection.tokens.access_token, access);
  assert.equal(projection.tokens.refresh_token, '');
  assert.doesNotMatch(JSON.stringify(projection), /synthetic-refresh/);
});

test('one production owner rotates an access-only projection for two live Codex consumers', { skip: !binary, timeout: 90_000 }, async t => {
  // Codex deliberately refuses to create helper binaries below the operating
  // system temporary directory. Exercise the production exec path from a real
  // home hierarchy so the test validates auth rotation rather than that
  // unrelated safety guard. The CI image runs this harness as root and its
  // consumers as uid 1000, hence /home; local non-root runs use their home.
  const homeBase = process.env.PANDBOX_REAL_AUTH_HOME || (process.getuid?.() === 0 ? '/home' : homedir());
  const root = await mkdtemp(join(homeBase, 'pandbox-real-auth-rotation-'));
  await chmod(root, 0o777);
  const privateDir = join(root, 'private');
  const projectionDir = join(root, 'projection');
  await mkdir(projectionDir, { mode: 0o777 });
  await chmod(projectionDir, 0o777);
  if (process.getuid?.() === 0) await runAsSandbox(process.execPath, ['-e', `require('node:fs').mkdirSync(process.argv[1],{mode:0o700})`, privateDir]);
  else await mkdir(privateDir);
  let owner;
  let server;
  const consumers = [];
  let releaseRejectedResponses;
  t.after(async () => {
    releaseRejectedResponses?.();
    for (const child of consumers) if (child.exitCode === null) child.kill('SIGKILL');
    await Promise.all(consumers.map(child => child.done).filter(Boolean));
    await owner?.close();
    server?.closeAllConnections?.();
    if (server) await new Promise(resolve => server.close(resolve));
    if (process.getuid?.() === 0) await runAsSandbox(process.execPath, ['-e', `require('node:fs').rmSync(process.argv[1],{recursive:true,force:true})`, root]);
    else await rm(root, { recursive: true, force: true });
  });

  const access = [jwt('shared-access-0'), jwt('shared-access-1')];
  await writeSandboxFile(join(privateDir, 'auth.json'), JSON.stringify({ auth_mode: 'chatgpt', tokens: { access_token: access[0], id_token: access[0], refresh_token: 'shared-refresh-0', account_id: 'account' }, last_refresh: new Date().toISOString() }), 0o600);
  let rejectOldUsage = false;
  let transientRefreshFailures = 1;
  const usageTokens = [];
  const responseGenerations = [];
  const rejectedResponsesReleased = new Promise(resolve => { releaseRejectedResponses = resolve; });
  let refreshCalls = 0;
  server = createServer(async (request, response) => {
    const chunks = [];
    for await (const chunk of request) chunks.push(chunk);
    const bearer = request.headers.authorization ?? '';
    if (request.url?.endsWith('/backend-api/wham/accounts/check') || request.url?.endsWith('/api/codex/accounts/check')) {
      reply(response, 200, { accounts: [{ id: 'account', workspace_backend_origin: 'https://chatgpt.com', account_routing_override: 'NO_CONSTRAINT' }] });
      return;
    }
    if (request.url === '/oauth/token') {
      refreshCalls += 1;
      const body = JSON.parse(Buffer.concat(chunks).toString('utf8'));
      if (body.refresh_token !== 'shared-refresh-0') return reply(response, 400, { error: 'invalid_grant' });
      if (transientRefreshFailures > 0) {
        transientRefreshFailures -= 1;
        return reply(response, 503, { error: 'temporarily_unavailable' });
      }
      return reply(response, 200, { access_token: access[1], id_token: access[1], refresh_token: 'shared-refresh-1', token_type: 'Bearer', expires_in: 3600 });
    }
    if (request.url?.endsWith('/usage')) {
      usageTokens.push(bearer);
      if (rejectOldUsage && bearer === `Bearer ${access[0]}`) return reply(response, 401, { error: { message: 'expired', type: 'authentication_error' } });
      return reply(response, 200, { account_id: 'account', plan_type: 'pro', rate_limit: { allowed: true, limit_reached: false, primary_window: { used_percent: 0, limit_window_seconds: 3600, reset_after_seconds: 3600, reset_at: Math.floor(Date.now() / 1000) + 3600 } } });
    }
    if (request.url?.endsWith('/responses')) {
      const generation = access.findIndex(value => bearer === `Bearer ${value}`);
      responseGenerations.push(generation);
      if (generation === 0) {
        // Keep every old-generation request in flight until the owner has
        // published its replacement. The second live consumer may still be in
        // startup on a constrained host; requiring both HTTP requests here
        // would turn scheduler latency into an auth assertion.
        await rejectedResponsesReleased;
        return reply(response, 401, { error: { message: 'expired', type: 'authentication_error', code: 'invalid_api_key' } });
      }
      if (generation !== 1) return reply(response, 401, { error: { message: 'missing authorization' } });
      const message = { id: 'msg', type: 'message', role: 'assistant', status: 'completed', content: [{ type: 'output_text', text: 'projection-ok', annotations: [] }] };
      const complete = { id: 'resp', object: 'response', status: 'completed', output: [message], usage: { input_tokens: 1, output_tokens: 1, total_tokens: 2 } };
      const events = [{ type: 'response.created', response: { id: 'resp', status: 'in_progress' } }, { type: 'response.output_item.added', output_index: 0, item: { ...message, status: 'in_progress', content: [] } }, { type: 'response.output_text.delta', item_id: 'msg', output_index: 0, content_index: 0, delta: 'projection-ok' }, { type: 'response.output_item.done', output_index: 0, item: message }, { type: 'response.completed', response: complete }];
      const body = events.map(value => `data: ${JSON.stringify(value)}\n\n`).join('');
      response.writeHead(200, { 'content-type': 'text/event-stream', 'content-length': Buffer.byteLength(body) });
      response.end(body);
      return;
    }
    reply(response, 200, request.url?.includes('/models') ? { models: [] } : {});
  });
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  const address = server.address();
  assert.ok(address && typeof address === 'object');
  await writeSandboxFile(join(privateDir, 'config.toml'), `cli_auth_credentials_store="file"\nchatgpt_base_url="http://127.0.0.1:${address.port}"\ncheck_for_update_on_startup=false\n`, 0o600);
  owner = await startCodexAuthOwner({ authFile: join(privateDir, 'auth.json'), projectionFile: join(projectionDir, 'auth.json'), generation: 'shared-owner-generation', codexCommand: binary, environment: { PATH: process.env.PATH, LANG: 'C.UTF-8', HOME: root, USER: 'sandbox', LOGNAME: 'sandbox', CODEX_HOME: privateDir, CODEX_REFRESH_TOKEN_URL_OVERRIDE: `http://127.0.0.1:${address.port}/oauth/token`, NO_PROXY: '127.0.0.1,localhost' }, ...(process.getuid?.() === 0 ? { projectionUID: 1000, projectionGID: 1000 } : {}), startImmediately: false });
  await owner.checkNow();
  const ownerStatus = await owner.status();
  assert.equal(ownerStatus.state, 'connected', JSON.stringify(ownerStatus));

  for (let index = 0; index < 2; index += 1) {
    const consumerHome = join(root, `consumer-${index}`);
    const workspace = join(root, `workspace-${index}`);
    const configFile = join(consumerHome, 'config.toml');
    const config = `model="gpt-5.6-terra"\nmodel_provider="probe"\ncli_auth_credentials_store="file"\nchatgpt_base_url="http://127.0.0.1:${address.port}"\ncheck_for_update_on_startup=false\n[projects."${workspace}"]\ntrust_level="trusted"\n[model_providers.probe]\nname="Synthetic"\nbase_url="http://127.0.0.1:${address.port}/v1"\nwire_api="responses"\nrequires_openai_auth=true\nsupports_websockets=false\n`;
    if (process.getuid?.() === 0) {
      await runAsSandbox(process.execPath, ['-e', `const fs=require('node:fs');fs.mkdirSync(process.argv[1]);fs.mkdirSync(process.argv[2]);fs.symlinkSync(process.argv[3],process.argv[4]);fs.writeFileSync(process.argv[5],process.argv[6])`, consumerHome, workspace, join(projectionDir, 'auth.json'), join(consumerHome, 'auth.json'), configFile, config]);
    } else {
      await mkdir(consumerHome);
      await mkdir(workspace);
      await symlink(join(projectionDir, 'auth.json'), join(consumerHome, 'auth.json'));
      await writeFile(configFile, config);
    }
    const consumerEnvironment = { PATH: process.env.PATH, LANG: 'C.UTF-8', HOME: consumerHome, CODEX_HOME: consumerHome, CODEX_REFRESH_TOKEN_URL_OVERRIDE: `http://127.0.0.1:${address.port}/oauth/token`, NO_PROXY: '127.0.0.1,localhost' };
    const visibleProjection = JSON.parse((await runAsSandboxCapture(process.execPath, ['-e', `process.stdout.write(require('node:fs').readFileSync(process.argv[1],'utf8'))`, join(consumerHome, 'auth.json')], consumerEnvironment)).stdout);
    assert.equal(visibleProjection.tokens.access_token, access[0]);
    const login = await runAsSandboxCapture(binary, ['login', 'status'], consumerEnvironment);
    assert.equal(login.code, 0, `consumer ${index} does not recognize its access projection: stdout=${login.stdout} stderr=${login.stderr}`);
    const child = spawn(binary, ['exec', '--skip-git-repo-check', '--ephemeral', '--json', '--sandbox', 'read-only', '-C', workspace, 'Reply with projection-ok.'], { uid: process.getuid?.() === 0 ? 1000 : undefined, gid: process.getuid?.() === 0 ? 1000 : undefined, env: { PATH: process.env.PATH, LANG: 'C.UTF-8', HOME: consumerHome, CODEX_HOME: consumerHome, CODEX_REFRESH_TOKEN_URL_OVERRIDE: `http://127.0.0.1:${address.port}/oauth/token`, NO_PROXY: '127.0.0.1,localhost' }, stdio: ['ignore', 'pipe', 'pipe'] });
    child.output = [];
    child.errors = [];
    child.stdout.on('data', chunk => child.output.push(chunk));
    child.stderr.on('data', chunk => child.errors.push(chunk));
    child.done = new Promise((resolve, reject) => { child.once('error', reject); child.once('exit', code => resolve(code)); });
    consumers.push(child);
  }
  const originalPIDs = consumers.map(child => child.pid);
  await waitFor(() => responseGenerations.includes(0), 'a live consumer to use the original access generation', consumers);
  rejectOldUsage = true;
  await owner.checkNow();
  const transientStatus = await owner.status();
  assert.equal(transientStatus.state, 'unavailable', JSON.stringify(transientStatus));
  assert.equal(transientStatus.reason, 'refresh_unconfirmed', JSON.stringify(transientStatus));
  assert.equal(JSON.parse(await readFile(join(projectionDir, 'auth.json'), 'utf8')).tokens.access_token, access[0]);
  // The same production owner must recover after provider availability returns;
  // no new login, owner process or refresh-capable credential is introduced.
  await owner.checkNow();
  releaseRejectedResponses();
  const results = await withDeadline(
    Promise.all(consumers.map(child => child.done)),
    30_000,
    () => `consumers did not finish after credential rotation: ${consumers.map(child => Buffer.concat(child.errors).toString('utf8')).join('\n')}`,
  );
  assert.deepEqual(results, [0, 0]);
  assert.deepEqual(consumers.map(child => child.pid), originalPIDs);
  assert.equal(refreshCalls, 2);
  assert.ok(responseGenerations.filter(value => value === 1).length >= 2, JSON.stringify(responseGenerations));
  assert.ok(consumers.every(child => Buffer.concat(child.output).includes('projection-ok')), consumers.map(child => Buffer.concat(child.errors).toString('utf8')).join('\n'));
  const projection = JSON.parse(await readFile(join(projectionDir, 'auth.json'), 'utf8'));
  assert.equal(projection.tokens.access_token, access[1]);
  assert.equal(projection.tokens.refresh_token, '');
  assert.ok(usageTokens.includes(`Bearer ${access[0]}`) && usageTokens.includes(`Bearer ${access[1]}`));
});

function reply(response, status, value) {
  const body = JSON.stringify(value);
  response.writeHead(status, { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) });
  response.end(body);
}

async function waitFor(predicate, description, children = []) {
  const deadline = Date.now() + 30_000;
  while (!predicate()) {
    const exited = children.find(child => child.exitCode !== null);
    if (exited) throw new Error(`${description}: consumer exited ${exited.exitCode}: stdout=${Buffer.concat(exited.output).toString('utf8')} stderr=${Buffer.concat(exited.errors).toString('utf8')}`);
    if (Date.now() >= deadline) throw new Error(`timed out waiting for ${description}: ${children.map(child => `stdout=${Buffer.concat(child.output).toString('utf8')} stderr=${Buffer.concat(child.errors).toString('utf8')}`).join('\n')}`);
    await new Promise(resolve => setTimeout(resolve, 10));
  }
}

async function withDeadline(promise, milliseconds, message) {
  let timer;
  try {
    return await Promise.race([
      promise,
      new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(message())), milliseconds); }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}
