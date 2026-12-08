import { randomUUID } from 'node:crypto';
import { mkdir, open, readFile, rename, rm } from 'node:fs/promises';
import { dirname } from 'node:path';

export async function readJSON(filename) {
  return JSON.parse(await readFile(filename, 'utf8'));
}

export async function atomicJSON(filename, value, mode = 0o600) {
  const directoryName = dirname(filename);
  const created = await mkdir(directoryName, { recursive: true, mode: 0o700 });
  const temporary = `${filename}.${randomUUID()}.tmp`;
  let file;
  try {
    file = await open(temporary, 'wx', mode);
    await file.writeFile(`${JSON.stringify(value)}\n`);
    await file.chmod(mode);
    await file.sync();
    await file.close();
    file = undefined;
    await rename(temporary, filename);
  } catch (error) {
    await file?.close().catch(() => {});
    await rm(temporary, { force: true }).catch(() => {});
    throw error;
  }
  await syncDirectory(directoryName);
  if (created) await syncDirectory(dirname(created));
}

async function syncDirectory(path) {
  const directory = await open(path, 'r');
  try { await directory.sync(); }
  finally { await directory.close(); }
}
