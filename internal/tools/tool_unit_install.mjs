import { chmod, lstat, mkdir, open, readFile, readdir, realpath, writeFile } from 'node:fs/promises';
import { basename, join, resolve } from 'node:path';
import { prepareClaudeInstallation } from './workspace-installation.mjs';

const root = process.cwd();
const [backend, check, version] = process.argv.slice(2);
const exports = { bin_directories: ['bin'], executables: [], environment: {} };
const binaries = new Map();
const installation = resolve(root, 'data', 'installs') + '/';
const state = join(root, '.build');
const quote = value => "'" + value.replaceAll("'", "'\\''") + "'";

function addBinary(name, target) {
  if (!/^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$/.test(name)) throw new Error('unsupported executable name in tool package');
  if (binaries.has(name)) return; // Preserve this tool's own PATH ordering.
  binaries.set(name, target);
}

if (backend === 'playwright') {
  addBinary('playwright', join(root, 'browser/node_modules/playwright/cli.js'));
  exports.environment.PLAYWRIGHT_BROWSERS_PATH = join(root, 'browsers');
} else {
  const profile = JSON.parse(await readFile(join(state, 'environment.json'), 'utf8'));
  const installed = JSON.parse(await readFile(join(state, 'installed.json'), 'utf8'));
  const record = installed.find(entry => entry.version === version && entry.installed && entry.active);
  if (!record?.install_path.startsWith(installation)) throw new Error('tool installation differs from its lock');
  if (backend === 'npm:@anthropic-ai/claude-code') prepareClaudeInstallation(record);
  // A consumer probe can require the underlying package identity even when
  // the public entry point is a wrapper pinned to the prerequisite Node.
  await writeFile(join(root, 'installed.json'), JSON.stringify([{ id: check, backend, version, path: record.install_path }]) + '\n', { mode: 0o444 });
  for (const entry of (profile.PATH ?? '').split(':')) {
    const dir = resolve(entry);
    if (!dir.startsWith(installation)) continue;
    for (const file of await readdir(dir)) {
      const target = join(dir, file);
      const resolved = await realpath(target).catch(error => { if (error.code === 'ENOENT') return ''; throw error; });
      if (!resolved.startsWith(installation)) continue;
      const metadata = await lstat(resolved);
      if (metadata.isFile() && (metadata.mode & 0o111) !== 0) addBinary(file, resolved);
    }
  }
  // Keep the backend's immutable package paths. Build scratch and the
  // installer's own shell settings are outside the published unit.
  for (const [key, value] of Object.entries(profile)) {
    if (key !== 'PATH' && typeof value === 'string' && value.split(':').every(path => path.startsWith(installation) && resolve(path) === path)) {
      exports.environment[key] = value;
    }
  }
  if (backend === 'core:go') {
    Object.assign(exports.environment, {
      GOCACHE: '/home/sandbox/.cache/go-build',
      GOMODCACHE: '/home/sandbox/go/pkg/mod',
      GOPATH: '/home/sandbox/go',
    });
  }
}

if (!binaries.size) throw new Error('tool package exposes no executables');
await mkdir(join(root, 'bin'), { mode: 0o755 });
for (const [name, target] of [...binaries].sort(([a], [b]) => a.localeCompare(b, 'en'))) {
  let launch = quote(target);
  if (backend.startsWith('npm:') || backend === 'playwright') {
    // Keep the application CLI on the prerequisite Node even when the user
    // selected a different Node unit. Native npm package binaries still exec
    // directly, and normal shell commands still use the selected Node.
    const file = await open(target, 'r');
    try {
      const bytes = Buffer.alloc(192);
      const { bytesRead } = await file.read(bytes);
      const first = bytes.subarray(0, bytesRead).toString().split('\n', 1)[0];
      if (/^#![^\n]*\bnode(?:\s|$)/.test(first)) launch = '/usr/local/bin/node ' + launch;
    } finally {
      await file.close();
    }
  }
  const entrypoint = join(root, 'bin', basename(name));
  await writeFile(entrypoint, '#!/bin/sh\nexec ' + launch + ' "$@"\n', { flag: 'wx', mode: 0o755 });
  await chmod(entrypoint, 0o755);
  exports.executables.push(name);
}
process.stdout.write(JSON.stringify(exports) + '\n');
