import { readFile, writeFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

const namePattern = /^[A-Za-z_][A-Za-z0-9_]*$/;
const protectedNames = /^(?:PANDBOX_|MISE_|__MISE|GOCACHE$|GOMODCACHE$|GOPATH$|GOENV$|GOTOOLCHAIN$|CGO_ENABLED$|CC$|CXX$|NPM_CONFIG_|npm_config_|CI_|GITLAB_|LD_|NODE_|HOME$|USER$|LOGNAME$|SHELL$|XDG_|TMPDIR$|LANG$|LC_|CODEX_|.*(?:TOKEN|PASSWORD|SECRET|CREDENTIAL|AUTH))/;
const installationRoot = '/opt/pandbox/environment/';

// Provider output is data, never shell code. Only immutable installation paths
// are added; the build's PATH, HOME, credentials and temporary roots are not
// part of the user profile.
export function mergeActivation(base, provider, browser = false) {
  const environment = { ...base.environment };
  const paths = [];
  for (const directory of (provider.PATH ?? '').split(':')) {
    if (!directory || !directory.startsWith(installationRoot)) continue;
    if (directory !== resolve(directory) || directory.includes('\0')) throw new Error('invalid installation bin directory');
    paths.push(directory);
  }
  for (const [name, value] of Object.entries(provider)) {
    if (!namePattern.test(name) || typeof value !== 'string' || value.includes('\0')) throw new Error('invalid installation environment');
    if (name === 'PATH' || protectedNames.test(name)) continue;
    if (/(?:\/tmp\/|\/root(?:\/|$)|\/builds\/|\/environment\/build(?:\/|$))/.test(value)) throw new Error(`temporary installation environment: ${name}`);
    environment[name] = value;
  }
  if (paths.some(path => /\/installs\/go\//.test(path))) {
    environment.GOCACHE = "/home/sandbox/.cache/go-build";
    environment.GOMODCACHE = "/home/sandbox/go/pkg/mod";
    environment.GOPATH = "/home/sandbox/go";
  }
  if (browser) {
    paths.push('/opt/pandbox/environment/browser/node_modules/.bin');
    environment.PLAYWRIGHT_BROWSERS_PATH = '/opt/pandbox/environment/browsers';
  }
  for (const directory of base.path.split(':')) {
    if (!directory.startsWith('/') || directory !== resolve(directory) || directory.includes('\0')) throw new Error('invalid base bin directory');
    paths.push(directory);
  }
  return { ...base, path: [...new Set(paths)].join(':'), environment: Object.fromEntries(Object.entries(environment).sort(([a], [b]) => a.localeCompare(b))) };
}

const quote = value => `'${value.replaceAll("'", "'\\''")}'`;
export function shellProjection(profile) {
  // Preserve deliberate execution overrides (including through bash -lc).
  // /etc/profile otherwise replaces PATH before sourcing profile.d.
  return `# Generated from immutable process-profile.json.\nif [ "\${PANDBOX_PROCESS_PATH_OVERRIDE+x}" = x ]; then export PATH="$PANDBOX_PROCESS_PATH_OVERRIDE"; else export PATH=${quote(profile.path)}; fi\n` +
    Object.entries(profile.environment).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => `if [ "\${${name}+x}" != x ]; then export ${name}=${quote(value)}; fi\n`).join('');
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const [profilePath, shellPath, providerPath, browser] = process.argv.slice(2);
  const base = JSON.parse(await readFile(profilePath, 'utf8'));
  const provider = providerPath ? JSON.parse(await readFile(providerPath, 'utf8')) : {};
  const profile = mergeActivation(base, provider, browser === '1');
  await writeFile(profilePath, JSON.stringify(profile) + '\n', { mode: 0o444 });
  await writeFile(shellPath, shellProjection(profile), { mode: 0o444 });
}
