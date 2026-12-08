import { createHash, randomUUID } from 'node:crypto';
import { constants } from 'node:fs';
import { lstat, mkdir, open, readFile, rename, writeFile } from 'node:fs/promises';
import { dirname, join, resolve } from 'node:path';

const projection = '/run/pandbox/tool-profile';
const unitPath = /^\/opt\/pandbox\/environment\/units\/[0-9a-f]{64}$/;
const digest = /^[0-9a-f]{64}$/;
const name = /^[A-Z][A-Z0-9_]{0,63}$/;

export class ToolMountRejected extends Error {
  constructor(index, cause) {
    super('The frozen tool installation is missing or was replaced', { cause });
    // Paired with RejectedToolUnit in internal/runtime. This process has not
    // started a user command or published a runtime socket yet.
    this.exitCode = 80 + index;
  }
}

async function checkReadonlyMount({ path, manifest_sha256 }, mounts) {
  if (!unitPath.test(path) || !digest.test(manifest_sha256) ||
      !mounts.some(fields => fields[4] === path && fields[5]?.split(',').includes('ro'))) {
    throw new Error('invalid tool mount');
  }
  const file = await open(join(path, 'complete.json'), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const stat = await file.stat();
    if (!stat.isFile() || stat.uid !== 0 || (stat.mode & 0o222) !== 0 || stat.size > 16_384) {
      throw new Error('invalid tool manifest');
    }
    const bytes = await file.readFile();
    if (createHash('sha256').update(bytes).digest('hex') !== manifest_sha256) throw new Error('unexpected tool generation');
  } finally {
    await file.close();
  }
}

async function assertRootDirectory(path) {
  const stat = await lstat(path);
  if (!stat.isDirectory() || stat.uid !== 0 || (stat.mode & 0o022) !== 0) {
    throw new Error('invalid tool profile projection directory');
  }
}

// Docker and Manager prepare the attachments. The container independently
// checks what was actually attached before it accepts any user work.
export async function activateToolLaunch(source, basePath) {
  if (!source) return basePath;
  const { mounts, path, environment } = JSON.parse(source);
  const mountInfo = (await readFile('/proc/self/mountinfo', 'utf8')).split('\n').map(line => line.split(' '));
  for (let index = 0; index < mounts.length; index++) {
    try {
      await checkReadonlyMount(mounts[index], mountInfo);
    } catch (cause) {
      throw new ToolMountRejected(index, cause);
    }
  }
  const roots = mounts.map(unit => unit.path);
  if (path.some(entry => resolve(entry) !== entry || !roots.some(root => entry.startsWith(root + '/'))) ||
      Object.entries(environment).some(([key, value]) => !name.test(key) || typeof value !== 'string')) {
    throw new Error('invalid tool launch projection');
  }
  const base = JSON.parse(await readFile(basePath, 'utf8'));
  const profile = { ...base, path: [...path, base.path].join(':'), environment: { ...base.environment, ...environment } };
  const { shellProjection } = await import('./workspace-activation.mjs');
  await assertRootDirectory(dirname(projection));
  await mkdir(projection, { mode: 0o755 }).catch(error => { if (error.code !== 'EEXIST') throw error; });
  await assertRootDirectory(projection);
  for (const [file, content] of [['process-profile.json', JSON.stringify(profile) + '\n'], ['process-profile.sh', shellProjection(profile)]]) {
    const pending = join(projection, randomUUID() + '.next');
    await writeFile(pending, content, { flag: 'wx', mode: 0o444 });
    await rename(pending, join(projection, file));
  }
  return join(projection, 'process-profile.json');
}
