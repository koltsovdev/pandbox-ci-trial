import { readFile } from 'node:fs/promises';

// A PID alone can be reused. Linux starttime stays stable across exec and
// identifies the launcher which becomes the native interactive Claude process.
export async function claudeProcessIdentity(pid) {
  if (!/^[1-9][0-9]*$/.test(String(pid))) return '';
  try {
    const stat = await readFile(`/proc/${pid}/stat`, 'utf8');
    const fields = stat.slice(stat.lastIndexOf(')') + 2).split(' ');
    if (['Z', 'X'].includes(fields[0])) return '';
    return `${pid}:${fields[19]}`;
  } catch { return ''; }
}

export async function claudeProcessAlive(identity) {
  if (!/^[1-9][0-9]*:[0-9]+$/.test(identity ?? '')) return false;
  return await claudeProcessIdentity(identity.split(':')[0]) === identity;
}

if (process.argv[2] === '--identity') {
  process.stdout.write(await claudeProcessIdentity(process.argv[3]));
}
