import { fork } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { rm } from 'node:fs/promises';
import { dirname } from 'node:path';

// Like the Codex observer, socket ownership comes from the worker's effective
// identity. Workspace containers intentionally do not have CAP_CHOWN.
export async function startClaudeObserverProcess({
  socket, uid, gid, home, onSnapshot, onHealth = () => {}, onLiveness = () => {},
}) {
  const child = fork(fileURLToPath(new URL('./claude-observer-worker.mjs', import.meta.url)), [], {
    execArgv: [], env: { PATH: '/usr/bin:/bin', LANG: 'C.UTF-8' },
    stdio: ['ignore', 'ignore', 'ignore', 'ipc'],
  });
  let closed = false, didExit = false, ready = false, timer, resolveExit;
  const exited = new Promise(resolve => { resolveExit = resolve; });
  const started = new Promise((resolve, reject) => {
    timer = setTimeout(() => reject(new Error('Claude observer startup timed out')), 5000);
    child.on('message', message => {
      if (message?.type === 'ready') { ready = true; resolve(); }
      if (message?.type === 'startup_error') {
        reject(Object.assign(new Error('Claude observer startup failed'), { code: message.code }));
      }
      if (message?.type === 'snapshot' && !closed) onSnapshot(message.value);
      if (message?.type === 'liveness' && !closed) onLiveness(message.value);
    });
    child.once('error', reject);
    child.once('exit', () => {
      didExit = true;
      resolveExit();
      if (!ready) reject(new Error('Claude observer exited before startup'));
      if (!closed) { onHealth(false); onLiveness(false); }
    });
    child.send({ socket, uid, gid, home });
  });
  const wait = ms => new Promise(resolve => {
    const deadline = setTimeout(() => resolve(false), ms);
    exited.then(() => { clearTimeout(deadline); resolve(true); });
  });
  const close = async () => {
    if (closed) return;
    closed = true;
    if (!didExit && child.connected) child.send({ type: 'close' }, () => {});
    if (!didExit && !await wait(1000)) {
      child.kill('SIGKILL');
      if (!await wait(2000)) throw new Error('Claude observer cleanup unconfirmed');
    }
    await rm(dirname(socket), { recursive: true, force: true });
  };
  try {
    await started;
    onHealth(true);
  } catch (error) {
    await close();
    throw error;
  } finally {
    clearTimeout(timer);
  }
  return close;
}
