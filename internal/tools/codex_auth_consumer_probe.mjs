import { spawn } from 'node:child_process';
import { createServer } from 'node:http';
import { chmod, chown, lstat, mkdtemp, mkdir, readFile, readlink, rename, rm, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { classifyConsumerProbe, observeProbeProcess, createProbeRotation } from './codex_auth_probe_result.mjs';

const args = process.argv.slice(2);
const binary = resolve(args[0] ?? '');
const mode = args[1] === '--mode' ? args[2] : 'exec';
if (!['exec', 'tui', 'app-server'].includes(mode)) throw new Error(`unsupported mode ${mode}`);
if (process.getuid?.() !== 0) {
  console.log(JSON.stringify({ result: 'probe_error', reason: 'read_only_boundary_unavailable', mode }));
  process.exit(2);
}
const root = await mkdtemp(join(tmpdir(), 'pandbox-codex-auth-probe-'));
const workspace = join(root, 'workspace');
const home = join(root, 'codex-state');
const projection = join(root, 'projection');
await chmod(root, 0o755);
await Promise.all([mkdir(workspace, { mode: 0o700 }), mkdir(home, { mode: 0o700 }), mkdir(projection, { mode: 0o555 })]);
await Promise.all([chown(workspace, 1000, 1000), chown(home, 1000, 1000)]);
const encode = value => Buffer.from(JSON.stringify(value)).toString('base64url');
const token = generation => `${encode({ alg: 'none' })}.${encode({ sub: 'synthetic-user', exp: Math.floor(Date.now() / 1000) + 3600, probe_generation: generation, email: 'fixture@example.invalid', 'https://api.openai.com/auth': { chatgpt_user_id: 'synthetic-user', chatgpt_account_id: 'synthetic-account', chatgpt_plan_type: 'pro' } })}.synthetic-signature`;
const tokens = [token(0), token(1)];
const authPath = join(projection, 'auth.json');
const consumerAuthPath = join(home, 'auth.json');
const observed = [];
let consumerRefreshes = 0;
let publishedGeneration = -1;
async function publish(generation) {
  const next = `${authPath}.next`;
  await writeFile(next, JSON.stringify({ auth_mode: 'chatgptAuthTokens', OPENAI_API_KEY: null, tokens: { access_token: tokens[generation], id_token: tokens[generation], refresh_token: '', account_id: 'synthetic-account' }, last_refresh: new Date().toISOString() }), { mode: 0o444 });
  await chmod(next, 0o444);
  await rename(next, authPath);
  publishedGeneration = generation;
}
await publish(0);
const rotateProjection = createProbeRotation(() => publish(1));
await symlink(authPath, consumerAuthPath);

// Prove the same boundary used by production before trusting the behavior of
// a client under test. The consumer may write its state directory, but it must
// not chmod, overwrite, or replace the credential projection.
const replacementPath = join(workspace, 'replacement');
await writeFile(replacementPath, 'replacement', { mode: 0o600 });
await chown(replacementPath, 1000, 1000);
const mutation = spawn(process.execPath, ['-e', `
const fs=require('node:fs'); const p=process.argv[1]; const replacement=process.argv[2];
let denied=0;
for(const mutate of [()=>fs.chmodSync(p,0o600),()=>fs.writeFileSync(p,'mutated'),()=>fs.renameSync(replacement,p)]) {
  try { mutate(); } catch { denied++; }
}
process.exit(denied===3?0:91);`, authPath, replacementPath], { uid: 1000, gid: 1000, stdio: 'ignore' });
const mutationCode = await new Promise((resolveExit, reject) => { mutation.once('error', reject); mutation.once('exit', resolveExit); });
if (mutationCode !== 0) {
  console.log(JSON.stringify({ result: 'probe_error', reason: 'read_only_boundary_unproven', mode }));
  process.exit(2);
}
const server = createServer(async (request, response) => {
  for await (const _ of request) { /* drain */ }
  if (request.url?.endsWith('/backend-api/wham/accounts/check') || request.url?.endsWith('/api/codex/accounts/check')) {
    reply(response, 200, { accounts: [{ id: 'synthetic-account', workspace_backend_origin: 'https://chatgpt.com', account_routing_override: 'NO_CONSTRAINT' }] });
    return;
  }
  if (request.url?.includes('/oauth/token')) {
    consumerRefreshes++;
    reply(response, 400, { error: 'invalid_grant' });
    return;
  }
  if (request.url?.endsWith('/responses')) {
    const generation = tokens.findIndex(value => request.headers.authorization === `Bearer ${value}`);
    observed.push(generation);
    if (generation === 0) {
      await rotateProjection();
      reply(response, 401, { error: { message: 'expired', type: 'authentication_error', code: 'invalid_api_key' } });
      return;
    }
    if (generation !== 1) {
      reply(response, 401, { error: { message: 'missing authorization' } });
      return;
    }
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
let child;
try {
  await new Promise((resolveListen, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolveListen); });
  const address = server.address();
  if (!address || typeof address === 'string') throw new Error('provider address unavailable');
  await writeFile(join(home, 'config.toml'), `model = "gpt-6-sol"\nmodel_provider = "probe"\ncli_auth_credentials_store = "file"\nchatgpt_base_url = "http://127.0.0.1:${address.port}"\ncheck_for_update_on_startup = false\n[projects."${workspace}"]\ntrust_level = "trusted"\n[model_providers.probe]\nname = "Synthetic"\nbase_url = "http://127.0.0.1:${address.port}/v1"\nwire_api = "responses"\nrequires_openai_auth = true\nsupports_websockets = false\n`);
  const helper = dirname(fileURLToPath(import.meta.url));
  const env = { PATH: process.env.PATH, LANG: process.env.LANG ?? 'C.UTF-8', HOME: home, USER: 'sandbox', LOGNAME: 'sandbox', CODEX_HOME: home, CODEX_REFRESH_TOKEN_URL_OVERRIDE: `http://127.0.0.1:${address.port}/oauth/token`, NO_PROXY: '127.0.0.1,localhost', PANDBOX_RUNTIME_AGENT_NODE_MODULES: process.env.PANDBOX_RUNTIME_AGENT_NODE_MODULES };
  const command = mode === 'exec'
    ? [binary, ['exec', '--skip-git-repo-check', '--ephemeral', '--json', '--sandbox', 'read-only', '-C', workspace, 'Reply with projection-ok.']]
    : mode === 'tui'
      ? [process.execPath, [join(helper, 'codex_auth_tui_probe.mjs'), binary, workspace]]
      : [process.execPath, [join(helper, 'codex_auth_appserver_probe.mjs'), binary, workspace]];
  child = spawn(command[0], command[1], { uid: 1000, gid: 1000, env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  const processResult = await observeProbeProcess(child, { timeoutMS: 40_000, kill: () => { try { process.kill(-child.pid, 'SIGKILL'); } catch { child.kill('SIGKILL'); } } });
  const output = processResult.stdout.toString();
  const projectionLinkPreserved = (await lstat(consumerAuthPath)).isSymbolicLink() && await readlink(consumerAuthPath) === authPath;
  const published = JSON.parse(await readFile(authPath, 'utf8'));
  const projectionPreserved = projectionLinkPreserved && published.tokens?.access_token === tokens[publishedGeneration] && published.tokens?.refresh_token === '';
  const classification = classifyConsumerProbe({ timedOut: processResult.timedOut, launchError: processResult.launchError, exitCode: processResult.exitCode, signal: processResult.signal, observed, consumerRefreshes, output, projectionPreserved });
  console.log(JSON.stringify({ ...classification, mode, exit_code: processResult.exitCode, signal: processResult.signal, bearer_generations: observed, consumer_refresh_calls: consumerRefreshes, projection_read_only: true, projection_preserved: projectionPreserved, stdout: output.slice(-2500), stderr: processResult.stderr.toString().slice(-1000) }));
  process.exitCode = classification.result === 'compatible' ? 0 : classification.result === 'incompatible' ? 3 : 2;
} finally {
  if (child?.pid) {
    // Codex can leave short-lived helpers behind after the direct child exits.
    // The probe owns the detached process group, so terminate it before
    // removing CODEX_HOME and tolerate an already-finished group.
    try { process.kill(-child.pid, 'SIGKILL'); } catch { /* already stopped */ }
  }
  await new Promise(resolveClose => server.close(resolveClose));
  await rm(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
}

function reply(response, status, value) {
  const body = JSON.stringify(value);
  response.writeHead(status, { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) });
  response.end(body);
}
