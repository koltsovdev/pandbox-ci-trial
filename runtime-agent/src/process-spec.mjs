import { readFileSync, existsSync } from 'node:fs';
import { createHash, randomUUID } from 'node:crypto';
import { chmod, lstat, mkdir, readFile, rm, stat } from 'node:fs/promises';
import net from 'node:net';
import { PROCESS_CONTRACT } from './current-contract.mjs';
import { join, resolve } from 'node:path';
import { encodeFrame, frameByteLength, MAX_FRAME_BYTES } from './framing.mjs';

export const PROCESS_SPEC_VERSION = 1;
export const PROCESS_PROFILE_ID = PROCESS_CONTRACT.id;
const policyPackaged = new URL('./trusted-environment.json', import.meta.url);
export const TRUSTED_ENVIRONMENT = Object.freeze(JSON.parse(readFileSync(existsSync(policyPackaged) ? policyPackaged : new URL('../../internal/processpolicy/trusted-environment.json', import.meta.url))));
const environmentName = /^[A-Za-z_][A-Za-z0-9_]*$/;

export async function loadProcessProfile(path, injected) {
  let raw;
  if (injected) {
    raw = Buffer.from(JSON.stringify(injected));
  } else {
    const metadata = await stat(path);
    if (metadata.uid !== 0 || (metadata.mode & 0o022) !== 0 || !metadata.isFile()) throw new Error('runtime process profile must be an immutable root-owned file');
    raw = await readFile(path);
  }
  const profile = JSON.parse(raw.toString('utf8'));
  validateProfile(profile);
	if (!injected) await validateInstalledProfile(profile);
  const digest = createHash('sha256').update(raw).digest('hex');
  return Object.freeze({ ...profile, environment: Object.freeze({ ...profile.environment }), groups: Object.freeze([...profile.groups]), digest });
}

async function validateInstalledProfile(profile) {
	const passwd = await readFile('/etc/passwd', 'utf8');
	const entry = passwd.split('\n').find(line => line.startsWith(`${profile.user}:`));
	const fields = entry?.split(':') ?? [];
	const loginShell = profile.login_shell ?? profile.shell;
	if (Number(fields[2]) !== profile.uid || Number(fields[3]) !== profile.gid || fields[5] !== profile.home || fields[6] !== loginShell) {
		const expected = { user: profile.user, uid: profile.uid, gid: profile.gid, home: profile.home, shell: loginShell };
		const installed = fields.length === 7 ? { user: fields[0], uid: Number(fields[2]), gid: Number(fields[3]), home: fields[5], shell: fields[6] } : null;
		throw new Error(`runtime process profile does not match the installed user: expected=${JSON.stringify(expected)} installed=${JSON.stringify(installed)}`);
	}
	if (loginShell === '/opt/pandbox/runtime/bin/bash') {
		const metadata = await lstat(loginShell);
		if (!metadata.isFile() || metadata.uid !== 0 || (metadata.mode & 0o022) !== 0 || (metadata.mode & 0o111) === 0) {
			throw new Error('runtime Codex shell launcher must be an immutable root-owned file');
		}
	}
	for (const directory of [profile.home, join(profile.home, '.config'), '/workspace', '/workspace/repo']) {
		const metadata = await stat(directory);
		if (!metadata.isDirectory() || metadata.uid !== profile.uid || metadata.gid !== profile.gid) {
			throw new Error(`runtime process profile directory ownership mismatch: ${directory}`);
		}
	}
	if (profile.environment.TMPDIR) {
		const scratch = await lstat(profile.environment.TMPDIR);
		if (!scratch.isDirectory() || scratch.uid !== profile.uid || scratch.gid !== profile.gid || (scratch.mode & 0o077) !== 0) {
			throw new Error('runtime process profile executable scratch directory is not private');
		}
	}
}

export function processProfileEnvironment(profile) {
  const effective = new Map(Object.entries(profile.environment));
  effective.set('HOME', profile.home);
  effective.set('USER', profile.user);
  effective.set('LOGNAME', profile.user);
  effective.set('SHELL', profile.shell);
  effective.set('PATH', profile.path);
  effective.set('XDG_CONFIG_HOME', join(profile.home, '.config'));
  effective.set('LANG', profile.locale);
  effective.set('LC_ALL', profile.locale);
  return Object.fromEntries(effective);
}

export function buildProcessSpec(profile, { mode, resourceID, operationFingerprint, argv, cwd, defaultEnvironment = {}, environment = {}, trustedEnvironment = {} }) {
  if (!['terminal', 'execution', 'initializer'].includes(mode) || !validID(resourceID) || !validDigest(operationFingerprint)) throw processSpecError('process specification identity is invalid');
  if (!Array.isArray(argv) || argv.length === 0 || argv.length > 256 || typeof argv[0] !== 'string' || argv[0].length === 0 || argv.some(value => typeof value !== 'string' || value.includes('\0'))) throw processSpecError('process specification argv is invalid');
  if (typeof cwd !== 'string' || !cwd.startsWith('/') || cwd.includes('\0')) throw processSpecError('process specification working directory is invalid');
  const effective = new Map(Object.entries(processProfileEnvironment(profile)));
  if (mode === 'terminal') {
    effective.set('TERM', 'xterm-256color');
    effective.set('COLORTERM', 'truecolor');
    effective.set('CODEX_TUI_DISABLE_KEYBOARD_ENHANCEMENT', '1');
  }
  for (const [name, value] of Object.entries(defaultEnvironment ?? {})) {
    if (!environmentName.test(name) || name.startsWith('PANDBOX_') || typeof value !== 'string' || value.includes('\0')) throw processSpecError('default process environment is invalid');
    effective.set(name, value);
  }
  for (const [name, value] of Object.entries(environment ?? {})) {
    if (!environmentName.test(name) || name.startsWith('PANDBOX_') || typeof value !== 'string' || value.includes('\0')) throw processSpecError('process specification environment is invalid');
    effective.set(name, value);
  }
  for (const [name, value] of Object.entries(trustedEnvironment ?? {})) {
    if (!environmentName.test(name) || !name.startsWith('PANDBOX_') || typeof value !== 'string' || value.includes('\0')) throw processSpecError('trusted process specification environment is invalid');
    if (!Object.hasOwn(TRUSTED_ENVIRONMENT, name) || !['any', mode].includes(TRUSTED_ENVIRONMENT[name])) throw processSpecError(`trusted process environment is not allowed: ${name}`);
    effective.set(name, value);
  }
  if (Object.hasOwn(environment ?? {}, 'PATH')) effective.set('PANDBOX_PROCESS_PATH_OVERRIDE', environment.PATH);
  const entries = [...effective.entries()].sort(([left], [right]) => left.localeCompare(right)).map(([name, value]) => `${name}=${value}`);
  if (entries.length > 256) throw processSpecError('process specification environment is too large');
  const spec = {
    version: PROCESS_SPEC_VERSION, profile_id: profile.id, profile_digest: profile.digest,
    mode, resource_id: resourceID, operation_fingerprint: operationFingerprint,
    argv: [...argv], cwd, environment: entries,
    uid: profile.uid, gid: profile.gid, groups: [...profile.groups], digest: '',
  };
  spec.digest = digestSpec(spec);
  if (frameByteLength(spec) > MAX_FRAME_BYTES) throw processSpecError('process specification exceeds its size limit');
  return Object.freeze(spec);
}

export async function createProcessSpecTransfer(stateDir, spec, timeout = 10_000) {
  const directory = join(stateDir, 'launch');
  // Keep the AF_UNIX path bounded independently of public resource ID length.
  // The framed spec itself carries and authenticates the resource identity.
  const socketPath = join(directory, `${randomUUID()}.sock`);
  let settled = false;
  let activeSocket = null;
  let timer = null;
  let resolveDelivery;
  let rejectDelivery;
  const delivered = new Promise((resolvePromise, rejectPromise) => { resolveDelivery = resolvePromise; rejectDelivery = rejectPromise; });
	// Setup itself can fail before a transfer object is returned to the caller.
	// Observe that rejection here; successful callers still await completion.
	delivered.catch(() => {});
  const settle = error => {
    if (settled) return;
    settled = true;
    error ? rejectDelivery(error) : resolveDelivery();
  };
  const server = net.createServer(socket => {
    if (settled || activeSocket) return socket.destroy();
    activeSocket = socket;
    socket.once('error', settle);
    let acknowledgement = Buffer.alloc(0);
    socket.on('data', chunk => {
      acknowledgement = Buffer.concat([acknowledgement, chunk]);
      if (acknowledgement.length > 9 || (acknowledgement.length === 9 && acknowledgement.toString() !== 'accepted\n')) {
        settle(processSpecError('supervisor returned an invalid process specification acknowledgement'));
        socket.destroy();
        return;
      }
      if (acknowledgement.length === 9) {
        settle();
        socket.end();
      }
    });
    socket.once('close', () => {
      if (!settled) settle(processSpecError('process specification transfer was interrupted'));
    });
    socket.write(encodeFrame(spec), error => {
      if (error) settle(error);
    });
    server.close();
  });
  server.on('error', settle);
  const closeServer = async () => {
    if (!server.listening) return;
    await new Promise(resolveClose => server.close(resolveClose));
  };
  const removeTransport = async () => {
    if (timer) clearTimeout(timer);
    await closeServer().catch(() => {});
    await rm(socketPath, { force: true });
  };
	try {
		await mkdir(directory, { recursive: true, mode: 0o700 });
		await new Promise((resolveListen, rejectListen) => {
			server.once('error', rejectListen);
			server.listen(socketPath, resolveListen);
		});
		await chmod(socketPath, 0o600);
	} catch (error) {
		settle(error);
		activeSocket?.destroy();
		await removeTransport();
		throw error;
	}
	timer = setTimeout(() => {
		if (!settled) {
			settle(processSpecError('supervisor did not receive process specification'));
			activeSocket?.destroy();
			void closeServer();
		}
	}, timeout);
	timer.unref();
	const cleanup = async () => {
		if (!settled) {
			settle(processSpecError('process specification transfer was canceled'));
		}
		activeSocket?.destroy();
		await removeTransport();
	};
	const completion = delivered.finally(removeTransport);
	// A synchronous spawn failure can cancel the transfer before the caller has
	// entered its await expression. Install a rejection observer immediately;
	// awaiting completion still receives the original failure.
	completion.catch(() => {});
  return { socketPath, delivered: completion, cleanup };
}

function validateProfile(profile) {
	if (!profile || profile.version !== PROCESS_CONTRACT.version || profile.id !== PROCESS_PROFILE_ID || profile.user !== PROCESS_CONTRACT.user ||
	  profile.uid !== PROCESS_CONTRACT.uid || profile.gid !== PROCESS_CONTRACT.gid || !Array.isArray(profile.groups) || profile.groups.length !== 0 ||
	  profile.home !== PROCESS_CONTRACT.home || profile.shell !== PROCESS_CONTRACT.shell || (profile.login_shell !== undefined && !['/bin/bash', '/opt/pandbox/runtime/bin/bash'].includes(profile.login_shell)) || typeof profile.path !== 'string' || !profile.path.split(':').includes('/opt/pandbox/tools/bin') ||
	  profile.locale !== PROCESS_CONTRACT.locale || !profile.environment || Array.isArray(profile.environment)) throw new Error('runtime process profile is invalid');
  if (profile.path.split(':').some(directory => !directory.startsWith('/') || directory !== resolve(directory) || directory.includes('\0'))) throw new Error('runtime process profile path is invalid');
  for (const [name, value] of Object.entries(profile.environment)) {
    if (!environmentName.test(name) || name.startsWith('PANDBOX_') || typeof value !== 'string' || value.includes('\0')) throw new Error('runtime process profile environment is invalid');
  }
}

export function publicProcessProfile(profile) {
  const configHome = join(profile.home, '.config');
  const codexHome = profile.environment.CODEX_HOME ?? join(profile.home, '.codex');
  return {
    version: profile.version, id: profile.id, digest: profile.digest, user: profile.user,
    uid: profile.uid, gid: profile.gid, groups: [...profile.groups], home: profile.home,
    shell: profile.shell, path: profile.path, locale: profile.locale,
    config_home: configHome, codex_home: codexHome,
  };
}

function digestSpec(spec) {
  return createHash('sha256').update(JSON.stringify({ ...spec, digest: '' })).digest('hex');
}

function validID(value) { return typeof value === 'string' && /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(value); }
function validDigest(value) { return typeof value === 'string' && /^[a-f0-9]{64}$/.test(value); }
function processSpecError(message) { const error = new Error(message); error.code = 'invalid_process_spec'; error.safeMessage = message; return error; }
