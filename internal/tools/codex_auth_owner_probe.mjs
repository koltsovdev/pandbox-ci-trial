import { spawn } from 'node:child_process';
import { createServer } from 'node:http';
import { chmod, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import readline from 'node:readline';

const binary = resolve(process.argv[2] ?? '');
const state = await mkdtemp(join(tmpdir(), 'pandbox-codex-owner-probe-'));
const encode = value => Buffer.from(JSON.stringify(value)).toString('base64url');
const token = generation => `${encode({ alg: 'none' })}.${encode({ sub: 'fixture', exp: Math.floor(Date.now() / 1000) + 3600, generation, email: 'fixture@example.invalid', 'https://api.openai.com/auth': { chatgpt_user_id: 'synthetic-user', chatgpt_account_id: 'synthetic-account', chatgpt_plan_type: 'pro' } })}.synthetic`;
const tokens = [token(0), token(1)];
const refreshes = [];
const server = createServer(async (request, response) => {
  const chunks = [];
  for await (const chunk of request) chunks.push(chunk);
  if (request.url?.endsWith('/backend-api/wham/accounts/check') || request.url?.endsWith('/api/codex/accounts/check')) {
    reply(response, 200, { accounts: [{ id: 'synthetic-account', workspace_backend_origin: 'https://chatgpt.com', account_routing_override: 'NO_CONSTRAINT' }] });
    return;
  }
  if (request.url === '/oauth/token') {
    const value = JSON.parse(Buffer.concat(chunks).toString());
    refreshes.push(value.refresh_token);
    if (refreshes.length !== 1 || refreshes[0] !== 'synthetic-R0') { reply(response, 400, { error: 'invalid_grant' }); return; }
    reply(response, 200, { access_token: tokens[1], id_token: tokens[1], refresh_token: 'synthetic-R1', token_type: 'Bearer', expires_in: 3600 });
    return;
  }
  reply(response, 200, {});
});
let child;
try {
  await new Promise((resolveListen, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolveListen); });
  const address = server.address();
  if (!address || typeof address === 'string') throw new Error('owner provider address unavailable');
  const authPath = join(state, 'auth.json');
  await writeFile(authPath, JSON.stringify({ auth_mode: 'chatgpt', tokens: { id_token: tokens[0], access_token: tokens[0], refresh_token: 'synthetic-R0', account_id: 'synthetic-account' }, last_refresh: new Date().toISOString() }), { mode: 0o600 });
  await chmod(authPath, 0o600);
  await writeFile(join(state, 'config.toml'), `cli_auth_credentials_store = "file"\nchatgpt_base_url = "http://127.0.0.1:${address.port}"\ncheck_for_update_on_startup = false\n`);
  child = spawn(binary, ['app-server', '--listen', 'stdio://'], { cwd: state, detached: true, env: { PATH: process.env.PATH, LANG: process.env.LANG ?? 'C.UTF-8', CODEX_HOME: state, CODEX_REFRESH_TOKEN_URL_OVERRIDE: `http://127.0.0.1:${address.port}/oauth/token`, NO_PROXY: '127.0.0.1,localhost' }, stdio: ['pipe', 'pipe', 'inherit'] });
  const pending = new Map();
  readline.createInterface({ input: child.stdout }).on('line', line => {
    if (!line.trim()) return;
    const value = JSON.parse(line);
    if (!pending.has(value.id)) return;
    const waiter = pending.get(value.id);
    pending.delete(value.id);
    if (value.error) waiter.reject(new Error(JSON.stringify(value.error)));
    else waiter.resolve(value.result);
  });
  let nextID = 0;
  const request = (method, params) => new Promise((resolveRequest, reject) => {
    const id = ++nextID;
    const timer = setTimeout(() => { pending.delete(id); reject(new Error('owner request deadline exceeded')); }, 15_000);
    pending.set(id, { resolve: value => { clearTimeout(timer); resolveRequest(value); }, reject: error => { clearTimeout(timer); reject(error); } });
    child.stdin.write(`${JSON.stringify({ id, method, params })}\n`);
  });
  await request('initialize', { clientInfo: { name: 'pandbox-owner-probe', version: '1' }, capabilities: { experimentalApi: true } });
  child.stdin.write(`${JSON.stringify({ method: 'initialized' })}\n`);
  await request('account/read', { refreshToken: true });
  const current = JSON.parse(await readFile(authPath, 'utf8'));
  const ok = refreshes.length === 1 && refreshes[0] === 'synthetic-R0' && current.tokens.refresh_token === 'synthetic-R1' && current.tokens.access_token === tokens[1];
  console.log(JSON.stringify({ result: ok ? 'compatible' : 'incompatible', ...(ok ? {} : { reason: 'owner_refresh_contract_mismatch' }), owner_refreshes: refreshes.length }));
  process.exitCode = ok ? 0 : 3;
} catch (error) {
  console.log(JSON.stringify({ result: 'probe_error', reason: error instanceof Error ? error.message.slice(0, 300) : 'unknown' }));
  process.exitCode = 2;
} finally {
  if (child) {
    child.stdin?.end();
    if (child.exitCode === null && child.signalCode === null) {
      try { process.kill(-child.pid, 'SIGTERM'); } catch { child.kill('SIGTERM'); }
      await new Promise(resolveExit => { const timer = setTimeout(() => { try { process.kill(-child.pid, 'SIGKILL'); } catch { child.kill('SIGKILL'); } }, 1000); child.once('exit', () => { clearTimeout(timer); resolveExit(); }); });
    }
  }
  await new Promise(resolveClose => server.close(resolveClose));
  await rm(state, { recursive: true, force: true, maxRetries: 5, retryDelay: 50 });
}

function reply(response, status, value) {
  const body = JSON.stringify(value);
  response.writeHead(status, { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) });
  response.end(body);
}
