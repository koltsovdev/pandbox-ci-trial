#!/usr/bin/env node
import {failureDiagnostic} from './failure-diagnostics.mjs';
import { spawn } from 'node:child_process';
import http from 'node:http';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import headless from '@xterm/headless';
import { startCodexObserverProcess } from './codex-observer.mjs';

const binary = resolve(process.argv[2] ?? '');
const launcher = resolve(process.env.PANDBOX_CODEX_PROBE_LAUNCHER ?? '/opt/pandbox/runtime/bin/pandbox-codex-launch');
const root = await mkdtemp(join(tmpdir(), 'pandbox-codex-observer-probe-'));
const home = join(root, 'codex-home');
const workspace = join(root, 'workspace');
const socketDirectory = join(root, 'observer');
const proxyPath = join(socketDirectory, 'proxy.sock');
const upstreamPath = join(socketDirectory, 'upstream.sock');
const serverPIDPath = join(root, 'app-server.pid');
await Promise.all([mkdir(home), mkdir(workspace)]);
let child;
let closeObserver;
let provider;
let terminal;
let harnessReady = false;
const output = [];
try {
  let providerRequests = 0;
  provider = http.createServer(async (request, response) => {
    for await (const _ of request) { /* drain */ }
    providerRequests++;
    response.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
    const id = `fixture-response-${providerRequests}`;
    const message = '{"type":"message","role":"assistant","id":"fixture-message","content":[{"type":"output_text","text":"done"}]}';
    response.end(`event: response.created\ndata: {"type":"response.created","response":{"id":"${id}"}}\n\nevent: response.output_item.done\ndata: {"type":"response.output_item.done","item":${message}}\n\nevent: response.completed\ndata: {"type":"response.completed","response":{"id":"${id}","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}\n\n`);
  });
  await new Promise((resolveListen, reject) => { provider.once('error', reject); provider.listen(0, '127.0.0.1', resolveListen); });
  const address = provider.address();
  if (!address || typeof address === 'string') throw new Error('probe_error: provider address unavailable');
  await writeFile(join(home, 'config.toml'), `model = "gpt-6-sol"\nmodel_reasoning_effort = "low"\nmodel_provider = "fixture"\napproval_policy = "never"\nsandbox_mode = "read-only"\n[projects."${workspace}"]\ntrust_level = "trusted"\n[model_providers.fixture]\nname = "Deterministic local fixture"\nbase_url = "http://127.0.0.1:${address.port}/v1"\nenv_key = "OPENAI_API_KEY"\nwire_api = "responses"\n`);
  const snapshots = [];
  const listeners = new Set();
  const waitFor = predicate => new Promise((resolveWait, reject) => {
    const timer = setTimeout(() => { listeners.delete(inspect); reject(new Error('probe_error: observer deadline exceeded')); }, 10_000);
    // A wait that lost its race (an early failure) must not keep the probe
    // process alive until its deadline; the deadline itself is unchanged.
    timer.unref();
    const inspect = value => {
      if (!predicate(value)) return;
      clearTimeout(timer);
      listeners.delete(inspect);
      resolveWait(value);
    };
    listeners.add(inspect);
    for (const value of snapshots) inspect(value);
  });
  closeObserver = await startCodexObserverProcess({ socketDirectory, proxyPath, upstreamPath, uid: process.getuid(), gid: process.getgid(), onSnapshot: value => { snapshots.push(value); for (const listener of [...listeners]) listener(value); } });
  child = spawn('script', ['-qfec', `stty rows 32 cols 120; sh ${JSON.stringify(launcher)}`, '/dev/null'], {
    detached: true, cwd: workspace,
    env: { ...process.env, CODEX_HOME: home, OPENAI_API_KEY: 'fixture-key', TERM: 'xterm-256color', PATH: `${dirname(binary)}:${process.env.PATH}`, PANDBOX_CODEX_OBSERVER_PROXY: proxyPath, PANDBOX_CODEX_OBSERVER_UPSTREAM: upstreamPath, PANDBOX_CODEX_OBSERVER_PID_FILE: serverPIDPath },
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  harnessReady = true;
  let visibleTerminalText = '';
  terminal = new headless.Terminal({ cols: 120, rows: 32, allowProposedApi: true, scrollback: 100 });
  child.stderr.on('data', data => output.push(data));
  child.stdout.on('data', data => {
    output.push(data);
    const text = data.toString();
    if (text.includes('\x1b[6n')) child.stdin.write('\x1b[1;1R');
    if (text.includes('\x1b]10;?')) child.stdin.write('\x1b]10;rgb:ffff/ffff/ffff\x1b\\');
    if (text.includes('\x1b]11;?')) child.stdin.write('\x1b]11;rgb:0000/0000/0000\x1b\\');
    if (text.includes('\x1b[c')) child.stdin.write('\x1b[?1;2c');
    terminal.write(data, () => {
      const buffer = terminal.buffer.active;
      visibleTerminalText = Array.from({ length: buffer.length }, (_, row) => buffer.getLine(row)?.translateToString(true) ?? '').join('\n');
    });
  });
  const exited = new Promise((_, reject) => {
    child.once('error', reject);
    child.once('close', code => reject(new Error(`unsupported: TUI exited before observer binding (${code})`)));
  });
  const idle = await Promise.race([waitFor(value => value.binding && value.model && value.effort && value.activity === 'idle'), exited]);
  const composerDeadline = Date.now() + 10_000;
  while (!visibleTerminalText.includes('Ask Codex to do anything') && Date.now() < composerDeadline) await new Promise(resolveWait => setTimeout(resolveWait, 50));
  if (!visibleTerminalText.includes('Ask Codex to do anything')) throw new Error('probe_error: composer deadline exceeded');
  child.stdin.write('reply briefly');
  const draftDeadline = Date.now() + 5_000;
  while (!visibleTerminalText.includes('reply briefly') && Date.now() < draftDeadline) await new Promise(resolveWait => setTimeout(resolveWait, 50));
  if (!visibleTerminalText.includes('reply briefly')) throw new Error('probe_error: draft was not rendered');
  await new Promise(resolveWait => setTimeout(resolveWait, 300));
  child.stdin.write('\r');
  const working = await Promise.race([waitFor(value => value.binding === idle.binding && value.activity === 'working' && value.revision > idle.revision), exited]);
  await Promise.race([waitFor(value => value.binding === idle.binding && value.activity === 'idle' && value.revision > working.revision), exited]);
  if (providerRequests < 1) {
    console.error(JSON.stringify({ snapshots: snapshots.slice(-6), screen: visibleTerminalText.slice(-1200) }));
    throw new Error('unsupported: observer did not preserve the protected request');
  }
  console.log(JSON.stringify({ status: 'verified', adapter_contract: 'codex-app-server-v1', metadata_provider: 'proxy-v1' }));
} catch (error) {
  const reason = error instanceof Error ? error.message : String(error);
  const diagnostic=await failureDiagnostic(error,{stage:'observer_probe'});
  if (child?.exitCode != null) diagnostic.exit_code = child.exitCode;
  if (child?.signalCode != null) diagnostic.signal = child.signalCode;
  const captured = Buffer.concat(output).toString();
  const filesystemFault = /\b(EROFS|EACCES|ENOSPC|ENAMETOOLONG)\b/.exec(captured)?.[1] ??
    [ ['Read-only file system', 'EROFS'], ['No space left on device', 'ENOSPC'], ['File name too long', 'ENAMETOOLONG'] ]
      .find(([message]) => captured.includes(message))?.[1];
  if (filesystemFault) diagnostic.error_code = filesystemFault;
  const unsupported = harnessReady && !filesystemFault && reason.startsWith('unsupported:');
  console.log(JSON.stringify({ status: unsupported ? 'unsupported' : 'probe_error', reason_code: unsupported ? 'observer_contract_mismatch' : 'observer_probe_unavailable', diagnostic }));
  process.exitCode = unsupported ? 0 : 2;
} finally {
  if (child && child.exitCode === null && child.signalCode === null) {
    try { process.kill(-child.pid, 'SIGTERM'); } catch { child.kill('SIGTERM'); }
    await new Promise(resolveExit => { const timer = setTimeout(() => { try { process.kill(-child.pid, 'SIGKILL'); } catch { child.kill('SIGKILL'); } }, 500); child.once('close', () => { clearTimeout(timer); resolveExit(); }); });
  }
  const serverPID = Number.parseInt(await readFile(serverPIDPath, 'utf8').catch(() => ''), 10);
  if (Number.isSafeInteger(serverPID)) { try { process.kill(serverPID, 'SIGKILL'); } catch { /* exited */ } }
  if (closeObserver) await closeObserver();
  terminal?.dispose();
  if (provider) await new Promise(resolveClose => provider.close(resolveClose));
  await rm(root, { recursive: true, force: true, maxRetries: 5, retryDelay: 50 });
}
