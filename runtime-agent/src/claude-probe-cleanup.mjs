import { readdir, readFile, readlink, rm } from 'node:fs/promises';
import { join } from 'node:path';

// Claude runs each hook command in its own session and leaves a hook that
// outlives its timeout running after the CLI exits or is killed. Such a hook
// can still be writing into HOME while the probe removes it (ENOTEMPTY), so
// every process working in HOME, or started with it as its HOME, is stopped
// first, for up to 2 s. Removal is not retried: the outcome goes into the
// probe's verdict, and the tool worker logs it as claude_probe_home_cleanup,
// so a writer this does not know about yet shows up as a failed cleanup.
const STOP_ROUNDS = 40, STOP_POLL_MS = 50;

async function usesHome(directory, home) {
  try {
    const cwd = await readlink(join(directory, 'cwd'));
    if (cwd === home || cwd.startsWith(home + '/')) return true;
  } catch {}
  try {
    return (await readFile(join(directory, 'environ'), 'latin1')).split('\0').includes('HOME=' + home);
  } catch {
    return false;
  }
}

async function processesUsing(home) {
  const names = await readdir('/proc').catch(() => []);
  const found = [];
  for (const name of names)
    if (/^\d+$/.test(name) && Number(name) !== process.pid && await usesHome(join('/proc', name), home)) found.push(Number(name));
  return found;
}

// Returns how many distinct processes were stopped.
async function stopProcessesUsing(home) {
  const stopped = new Set();
  for (let round = 0; round < STOP_ROUNDS; round++) {
    const pids = await processesUsing(home);
    if (pids.length === 0) break;
    for (const pid of pids) try { process.kill(pid, 'SIGKILL'); stopped.add(pid); } catch {}
    await new Promise((resolve) => setTimeout(resolve, STOP_POLL_MS));
  }
  return stopped.size;
}

// Only an errno-style code leaves the probe: never a path or a message.
const cleanupCode = (error) => (/^E[A-Z0-9]{1,30}$/.test(error?.code ?? '') ? error.code : 'unknown');

// removeProbeHome never throws: the verdict is already decided, so a HOME that
// still cannot be removed is reported as { status: 'failed', code } and does
// not fail the probe.
export async function removeProbeHome(home, remove = rm) {
  let stopped = 0;
  try {
    stopped = await stopProcessesUsing(home);
    await remove(home, { recursive: true, force: true });
    return { status: 'removed', stopped_processes: stopped };
  } catch (error) {
    return { status: 'failed', code: cleanupCode(error), stopped_processes: stopped };
  }
}
