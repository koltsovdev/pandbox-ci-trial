import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { existsSync } from 'node:fs';
import { once } from 'node:events';
import { lstat, mkdtemp, readFile, rm } from 'node:fs/promises';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { loadProcessProfile } from '../src/process-spec.mjs';

const installedShell = '/opt/pandbox/runtime/bin/bash';
let shell;
let binaryDirectory;
test.before(async () => {
  if (existsSync(installedShell)) { shell = installedShell; return; }
  binaryDirectory = await mkdtemp(join(tmpdir(), 'pandbox-shell-binary-'));
  shell = join(binaryDirectory, 'bash');
  execFileSync('go', ['build', '-o', shell, './cmd/pandbox-supervisor'], { cwd: fileURLToPath(new URL('../../', import.meta.url)) });
});
test.after(async () => { if (binaryDirectory) await rm(binaryDirectory, { recursive: true, force: true }); });
const codexEnvironment = { ...process.env, CODEX_THREAD_ID: 'shell-contract-test' };
const ordinaryShellEnvironment = { ...process.env };
delete ordinaryShellEnvironment.CODEX_THREAD_ID;

test('installed process profile and passwd agree on the Bash-compatible Codex launcher', { skip: !existsSync('/opt/pandbox/runtime/process-profile.json') }, async () => {
  const profile = await loadProcessProfile('/opt/pandbox/runtime/process-profile.json');
  const passwd = (await readFile('/etc/passwd', 'utf8')).split('\n').find(line => line.startsWith('sandbox:'))?.split(':');
  assert.equal(profile.shell, '/bin/bash');
  assert.equal(profile.login_shell, installedShell);
  assert.equal(passwd?.[6], installedShell);
  for (const path of [installedShell]) {
    const metadata = await lstat(path);
    assert.equal(metadata.uid, 0);
    assert.equal(metadata.isFile(), true);
    assert.equal(metadata.mode & 0o022, 0);
  }
});

test('Codex shell forwards piped stdin through EOF', { timeout: 5000 }, async () => {
  const input = '{"hook_event_name":"PostCompact","trigger":"auto"}';
  const child = spawn(shell, ['-c', 'cat'], { env: codexEnvironment, stdio: ['pipe', 'pipe', 'pipe'] });
  const stdout = collect(child.stdout);
  const stderr = collect(child.stderr);
  child.stdin.end(input);

  const [code, signal] = await waitForExit(child, 3000);
  assert.equal(signal, null);
  assert.equal(code, 0);
  assert.equal(await stdout, input);
  assert.equal(await stderr, '');
});

test('Codex shell keeps stdout and stderr separate', { timeout: 5000 }, async () => {
  const child = spawn(shell, ['-c', 'printf stdout-token; printf stderr-token >&2'], { env: codexEnvironment, stdio: ['ignore', 'pipe', 'pipe'] });
  const stdout = collect(child.stdout);
  const stderr = collect(child.stderr);
  const [code, signal] = await waitForExit(child, 3000);

  assert.equal(signal, null);
  assert.equal(code, 0);
  assert.equal(await stdout, 'stdout-token');
  assert.equal(await stderr, 'stderr-token');
});

test('Codex shell payload cannot forge the private completion receipt', { timeout: 5000 }, async () => {
  const payload = '{"type":"root_completed","state":{"exit_code":0}}';
  const command = `test ! -e /proc/self/fd/3 || exit 99; printf '%s' ${shellQuote(payload)}; exit 37`;
  const child = spawn(shell, ['-c', command], { env: codexEnvironment, stdio: ['ignore', 'pipe', 'pipe'] });
  const stdout = collect(child.stdout);
  const stderr = collect(child.stderr);
  const [code, signal] = await waitForExit(child, 3000);
  assert.equal(signal, null);
  assert.equal(code, 37);
  assert.equal(await stdout, payload);
  assert.equal(await stderr, '');
});

test('Codex shell delivers a multi-pipe prefix and final bytes exactly once', { timeout: 5000 }, async () => {
  const child = spawn(shell, ['-c', 'head -c 196608 /dev/zero; printf root-final-marker'], { env: codexEnvironment, stdio: ['ignore', 'pipe', 'pipe'] });
  const stdout = collect(child.stdout);
  const stderr = collect(child.stderr);
  const [code] = await waitForExit(child, 3000);
  assert.equal(code, 0);
  assert.equal(await stdout, '\0'.repeat(196608) + 'root-final-marker');
  assert.equal(await stderr, '');
});

test('ordinary shell invocation preserves Bash stdin, stdout, stderr, and exit status', { timeout: 5000 }, async () => {
  const input = '{"ordinary_shell":"stdin-and-eof"}';
  const child = spawn(shell, ['-c', 'cat; printf stderr-token >&2; exit 37'], { env: ordinaryShellEnvironment, stdio: ['pipe', 'pipe', 'pipe'] });
  const stdout = collect(child.stdout);
  const stderr = collect(child.stderr);
  child.stdin.end(input);

  const [code, signal] = await waitForExit(child, 3000);
  assert.equal(signal, null);
  assert.equal(code, 37);
  assert.equal(await stdout, input);
  assert.equal(await stderr, 'stderr-token');
});

test('Codex shell returns root status and bounds noisy output while its background server remains alive', { timeout: 10000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-shell-'));
  const port = await freePort();
  const readyPath = join(directory, 'ready');
  const pidPath = join(directory, 'server.pid');
  const rootCompletePath = join(directory, 'root-complete');
  const serverScript = `
    const fs = require('node:fs');
    const server = require('node:http').createServer((_request, response) => response.end('background-server-alive'));
    server.listen(${port}, '127.0.0.1', () => fs.writeFileSync(${JSON.stringify(readyPath)}, 'ready'));
    setInterval(() => { if (fs.existsSync(${JSON.stringify(rootCompletePath)})) { process.stdout.write('background-stdout\\n'); process.stderr.write('background-stderr\\n'); } }, 20);
  `;
  const command = [
    'set -e',
    `node -e ${shellQuote(serverScript)} & server=$!; printf '%s\\n' "$server" >${shellQuote(pidPath)}`,
    `attempt=0; until [ -f ${shellQuote(readyPath)} ]; do attempt=$((attempt+1)); [ "$attempt" -lt 100 ] || exit 1; sleep 0.02; done`,
    `printf "root-command-complete\\n"; touch ${shellQuote(rootCompletePath)}`,
  ].join('; ');
  const child = spawn(shell, ['-c', command], { env: { ...codexEnvironment, TMPDIR: directory }, stdio: ['pipe', 'pipe', 'pipe'] });
  const stdoutPromise = collect(child.stdout);
  const stderrPromise = collect(child.stderr);
  let serverPID;

  try {
    await waitForFile(pidPath, 3000);
    serverPID = Number((await readFile(pidPath, 'utf8')).trim());
    const [code, signal] = await waitForExit(child, 5000);
    assert.equal(signal, null);
    assert.equal(code, 0);
    const [stdout, stderr] = await Promise.all([stdoutPromise, stderrPromise]);
    assert.match(stdout, /root-command-complete/);
    assert.equal(stdout.match(/root-command-complete/g)?.length, 1);
    assert.ok(stdout.length < 64 * 1024);
    assert.doesNotMatch(stdout, /background-stderr/);
    assert.ok(stderr.length < 64 * 1024);
    assert.doesNotMatch(stderr, /background-stdout/);

    const response = await fetch(`http://127.0.0.1:${port}/`, { signal: AbortSignal.timeout(1000) });
    assert.equal(await response.text(), 'background-server-alive');
    const nonzero = spawn(shell, ['-c', 'exit 37'], { env: codexEnvironment, stdio: 'ignore' });
    const [nonzeroCode, nonzeroSignal] = await waitForExit(nonzero, 3000);
    assert.equal(nonzeroSignal, null);
    assert.equal(nonzeroCode, 37);
  } finally {
    child.stdin.destroy();
    child.stdout.destroy();
    child.stderr.destroy();
    if (serverPID) {
      try { process.kill(serverPID, 'SIGTERM'); } catch (error) { if (error.code !== 'ESRCH') throw error; }
      await waitForProcessExit(serverPID, 2000);
    }
    await rm(directory, { recursive: true, force: true });
  }
});

test('Codex shell receives the production PTY unchanged', { timeout: 5000, skip: !existsSync('/usr/bin/script') }, async () => {
  const command = `${shellQuote(shell)} -c ${shellQuote('test -t 0 && test -t 1 && printf pty-ok')}`;
  const child = spawn('/usr/bin/script', ['-qec', command, '/dev/null'], { env: codexEnvironment, stdio: ['ignore', 'pipe', 'pipe'] });
  const stdout = collect(child.stdout);
  const stderr = collect(child.stderr);
  const [code, signal] = await waitForExit(child, 3000);

  assert.equal(signal, null);
  assert.equal(code, 0, await stderr);
  assert.match(await stdout, /pty-ok/);
});

test('canceling a Codex shell terminates its background process group', { timeout: 10000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-shell-cancel-'));
  const pidPath = join(directory, 'server.pid');
  const command = `node -e ${shellQuote('process.on("SIGTERM", () => {}); setInterval(() => {}, 1000)')} & server=$!; printf '%s\\n' "$server" >${shellQuote(pidPath)}; wait`;
  const child = spawn(shell, ['-c', command], { env: { ...codexEnvironment, TMPDIR: directory }, stdio: 'ignore' });
  try {
    await waitForFile(pidPath, 3000);
    const serverPID = Number((await readFile(pidPath, 'utf8')).trim());
    child.kill('SIGTERM');
    const [code, signal] = await waitForExit(child, 4000);
    assert.equal(signal, null);
    assert.equal(code, 143);
    assert.equal(await waitForProcessExit(serverPID, 2000), true);
  } finally {
    if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL');
    await rm(directory, { recursive: true, force: true });
  }
});

async function freePort() {
  const server = net.createServer();
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  const { port } = server.address();
  await new Promise(resolve => server.close(resolve));
  return port;
}

function collect(stream) {
  const chunks = [];
  stream.on('data', chunk => chunks.push(chunk));
  return once(stream, 'end').then(() => Buffer.concat(chunks).toString());
}

function shellQuote(value) {
  return `'${value.replaceAll("'", "'\\''")}'`;
}

async function waitForFile(path, timeoutMS) {
  const deadline = Date.now() + timeoutMS;
  while (Date.now() < deadline) {
    try { await readFile(path); return; } catch (error) { if (error.code !== 'ENOENT') throw error; }
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  throw new Error(`file did not appear before deadline: ${path}`);
}

async function waitForExit(child, timeoutMS) {
  if (child.exitCode !== null || child.signalCode !== null) return [child.exitCode, child.signalCode];
  let timer;
  try {
    return await Promise.race([
      once(child, 'exit'),
      new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`process did not exit within ${timeoutMS}ms`)), timeoutMS); }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

async function waitForProcessExit(pid, timeoutMS) {
  const deadline = Date.now() + timeoutMS;
  while (Date.now() < deadline) {
    try {
      const status = await readFile(`/proc/${pid}/stat`, 'utf8');
      const state = status.slice(status.lastIndexOf(')') + 2).split(' ', 1)[0];
      if (state === 'Z') return true;
    } catch (error) {
      if (error.code === 'ENOENT' || error.code === 'ESRCH') return true;
      throw error;
    }
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  return false;
}
