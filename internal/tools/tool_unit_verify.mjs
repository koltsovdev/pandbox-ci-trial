import { readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';
import { verifyWorkspace } from './workspace-verify.mjs';

const [unit, checkJSON] = process.argv.slice(2);
const manifest = JSON.parse(readFileSync(join(unit, 'complete.json'), 'utf8'));
const base = JSON.parse(readFileSync('/opt/pandbox/runtime/process-profile.json', 'utf8'));
const { bin_directories, executables, environment } = manifest.exports;
const path = [...bin_directories.map(dir => join(unit, dir)), base.path].join(':');
for (const exe of executables) {
  const file = statSync(join(unit, 'bin', exe));
  if (!file.isFile() || file.uid !== 0 || (file.mode & 0o022) !== 0 || (file.mode & 0o111) === 0) {
    throw new Error('a published executable is missing or mutable');
  }
}
const profile = { ...base, path, environment: { ...base.environment, ...environment } };
Object.assign(process.env, profile.environment, { PATH: path });
const result = verifyWorkspace(profile, JSON.parse(checkJSON), undefined, unit);
process.stdout.write(JSON.stringify(result.checks) + '\n');
