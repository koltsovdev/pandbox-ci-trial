import { createHash, randomUUID } from 'node:crypto';
import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';
import { chmod, mkdir, open, readFile, rm } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { atomicJSON } from './durable-store.mjs';
import { codexAuthArgv } from './codex-auth-context.mjs';

const DEFAULT_CHECK_EVERY = 60_000;
const DEFAULT_RETRY = 5_000;
const DEFAULT_TIMEOUT = 10_000;
const DEFAULT_REFRESH_BEFORE = 5 * 60_000;
const SANDBOX_UID = 1000;
const SANDBOX_GID = 1000;

export async function startCodexAuthOwner(options = {}) {
	const authFile = options.authFile;
	const projectionFile = options.projectionFile;
	const generation = options.generation;
	if (!authFile || !projectionFile || !generation) throw new Error('Codex auth owner paths and generation are required');
	if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(generation)) throw new Error('Codex auth owner generation is invalid');
	const projectionDirectory = dirname(projectionFile);
	const publicStatusFile = options.statusFile ?? `${projectionDirectory}/status.json`;
	const instance = options.instance ?? randomUUID();
 if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(instance)) throw new Error('Codex auth owner instance is invalid');
 const connectionDirectory = join(projectionDirectory, 'generations', generation);
 const generationDirectory = join(connectionDirectory, 'instances', instance);
 const fenceFile = join(connectionDirectory, 'instance.json');
	const generationProjectionFile = join(generationDirectory, 'auth.json');
	const generationStatusFile = join(generationDirectory, 'status.json');
	await mkdir(generationDirectory, { recursive: true, mode: 0o700 });
	if (options.projectionUID !== undefined) {
		// The runtime agent owns the volume while the payload UID performs the
		// credential fsync/rename. Every directory in the generation path must be
		// traversable by that UID; workspace containers still mount the volume
		// read-only.
		await Promise.all([
			projectionDirectory,
			dirname(connectionDirectory),
            connectionDirectory,
            dirname(generationDirectory),
			generationDirectory,
		].map(directory => chmod(directory, 0o777)));
	}
	const checkEvery = options.checkEvery ?? DEFAULT_CHECK_EVERY;
	const retryEvery = options.retryEvery ?? DEFAULT_RETRY;
	const timeout = options.timeout ?? DEFAULT_TIMEOUT;
	const publicationTimeout = options.publicationTimeout ?? DEFAULT_TIMEOUT;
	const refreshBefore = options.refreshBefore ?? DEFAULT_REFRESH_BEFORE;
	let startingClient = null;
	const createClient = options.createClient ?? (signal => startAppServer({
		...options,
		onSpawn: handle => { startingClient = handle; },
	}, signal));
	const readPrivateAuth = options.readPrivateAuth ?? (async () => {
		try { return await readPrivateJSON(authFile, options); }
		catch (error) { if (error?.code === 'ENOENT' || /no such file/i.test(error?.message ?? '')) return null; throw error; }
	});
	const writeJSON = options.writeJSON ?? atomicJSON;
	const writeProjectionJSON = options.writeProjectionJSON ?? (options.projectionUID === undefined
		? writeJSON
		: ((filename, value, mode) => writeJSONAsUser(filename, value, mode, options.projectionUID, options.projectionGID ?? options.projectionUID)));
	const now = options.now ?? (() => Date.now());
	const logger = options.logger ?? console;
	let closed = false;
	let timer = null;
	let client = null;
	let revision = 0;
	let credentialRevision = 0;
	let running = false;
	let activeController = null;
	const lifecycleController = new AbortController();
	let lastSuccessAt = null;
	const durableStatus = await readFile(publicStatusFile, 'utf8').then(value => {
		try { return JSON.parse(value); } catch { return null; }
	}).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
	if (durableStatus?.generation === generation) {
		revision = Number.isSafeInteger(durableStatus.revision) && durableStatus.revision >= 0 ? durableStatus.revision : 0;
		credentialRevision = Number.isSafeInteger(durableStatus.credential_revision) && durableStatus.credential_revision >= 0 ? durableStatus.credential_revision : 0;
		lastSuccessAt = typeof durableStatus.last_success_at === 'string' ? durableStatus.last_success_at : null;
	}

	const schedule = delay => {
		if (closed) return;
		clearTimeout(timer);
		timer = setTimeout(() => { void cycle(); }, delay);
		timer.unref?.();
	};
	const publication = { signal:lifecycleController.signal, timeout:publicationTimeout, fenceFile, instance };
 let claimInstance = true;
 const publishStatus = async fields => {
		await writeJSON(generationStatusFile, {
			version: 1,
			generation,
            instance_id: instance,
			revision,
			observed_at: new Date(now()).toISOString(),
			...fields,
		}, 0o444);
		await publishGenerationLink(publicStatusFile, generationStatusFile, { ...publication, claim:claimInstance });
        claimInstance = false;
	};
	const resetClient = async () => {
		const current = client;
		const starting = startingClient;
		client = null;
		startingClient = null;
		await current?.close().catch(() => {});
		if (starting && starting !== current) await starting.close().catch(() => {});
	};
	const stop = async () => {
		closed = true;
		clearTimeout(timer);
		lifecycleController.abort(ownerError('unavailable', 'owner_stopped', true));
		activeController?.abort(ownerError('unavailable', 'owner_stopped', true));
		await resetClient();
		while (running) await new Promise(resolve => setTimeout(resolve, 10));
	};
	const cycle = async () => {
		if (closed || running) return;
		running = true;
		const controller = new AbortController();
		activeController = controller;
		let nextDelay = checkEvery;
		try {
			const auth = await readPrivateAuth();
			if (auth === null) {
				revision++;
				await publishStatus({ state: 'checking', reason: 'awaiting_login' });
				return;
			}
			if (!validPrivateAuth(auth)) throw ownerError('reconnect_required', 'credential_invalid');
			client ??= await withTimeout(createClient(controller.signal), timeout, controller);
			startingClient = null;
			const observedAt = now();
			const currentExpiry = tokenExpiry(auth.tokens.access_token);
			const refreshRequired = !currentExpiry || currentExpiry <= observedAt + refreshBefore;
			const beforeRefresh = credentialFingerprint(auth);
			await withTimeout(client.request('account/read', { refreshToken: refreshRequired }), timeout, controller);
			let refreshed = await readPrivateAuth();
			if (refreshRequired && credentialFingerprint(refreshed) === beforeRefresh) {
				throw ownerError('unavailable', 'refresh_unconfirmed', true);
			}
			try {
				await withTimeout(client.request('account/rateLimits/read', {}), timeout, controller);
			} catch (error) {
				if (refreshRequired || !isAuthorizationRejection(error)) throw error;
				// A provider can revoke an access token before its JWT exp. Give the
				// sole refresh owner exactly one recovery attempt, require a durable
				// credential change, then verify the protected endpoint once more.
				const beforeRecovery = credentialFingerprint(refreshed);
				try {
					await withTimeout(client.request('account/read', { refreshToken: true }), timeout, controller);
				} catch (refreshError) {
					if (isAuthorizationRejection(refreshError)) throw ownerError('reconnect_required', 'refresh_rejected');
					throw refreshError;
				}
				refreshed = await readPrivateAuth();
				// A successful account/read RPC only means the app-server completed
				// its refresh attempt. If the provider returned a transient 429/5xx,
				// some Codex versions keep the old credential and still complete the
				// RPC. An unchanged durable file therefore proves neither invalid_grant
				// nor revocation; keep the owner and retry instead of inventing a
				// permanent authentication failure.
				if (credentialFingerprint(refreshed) === beforeRecovery) throw ownerError('unavailable', 'refresh_unconfirmed', true);
				try {
					await withTimeout(client.request('account/rateLimits/read', {}), timeout, controller);
				} catch (verificationError) {
					if (isAuthorizationRejection(verificationError)) throw ownerError('reconnect_required', 'authorization_rejected');
					throw verificationError;
				}
			}
			const projection = accessProjection(refreshed);
			const expiry = tokenExpiry(projection.tokens.access_token);
			if (!expiry || expiry <= observedAt + 30_000) throw ownerError('unavailable', 'access_expired');
			const published = await readFile(projectionFile, 'utf8').then(JSON.parse).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
			if (published?.tokens?.account_id && published.tokens.account_id !== projection.tokens.account_id) {
				throw ownerError('reconnect_required', 'account_changed');
			}
			const previous = await readFile(generationProjectionFile, 'utf8').then(JSON.parse).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
			if (JSON.stringify(previous) !== JSON.stringify(projection)) {
				await writeProjectionJSON(generationProjectionFile, projection, 0o444);
				credentialRevision++;
			}
			// Reassert the stable consumer path even when this generation's payload
			// is unchanged (for example after restart or a predecessor's delayed
			// cleanup). The atomic rename never exposes a partial credential.
			await publishGenerationLink(projectionFile, generationProjectionFile, publication);
			revision++;
			const checkedAt = new Date(observedAt).toISOString();
			lastSuccessAt = checkedAt;
			await publishStatus({
				state: 'connected', reason: '', checked_at: checkedAt,
				last_success_at: checkedAt,
				fresh_until: new Date(Math.min(observedAt + 120_000, expiry - 30_000)).toISOString(),
				access_expires_at: new Date(expiry).toISOString(),
				account_id: projection.tokens.account_id,
				credential_revision: credentialRevision,
			});
		} catch (error) {
			const classified = classifyOwnerError(error);
			logger.warn?.('Codex auth owner check failed', { state: classified.state, reason: classified.reason, code: safeOwnerErrorCode(error) });
			nextDelay = classified.state === 'reconnect_required' ? checkEvery : retryEvery;
			if (!closed) await publishStatus({ state: classified.state, reason: classified.reason, checked_at: new Date(now()).toISOString(), ...(lastSuccessAt ? { last_success_at: lastSuccessAt } : {}) }).catch(statusError => logger.warn?.('persist Codex auth status', statusError));
			if (classified.restart) await resetClient();
		} finally {
			if (activeController === controller) activeController = null;
			running = false;
			schedule(nextDelay);
		}
	};

	await publishStatus({ state: 'checking', reason: 'awaiting_verification' });
	if (options.startImmediately !== false) schedule(0);
	return {
		async checkNow() { clearTimeout(timer); await cycle(); },
		async status() { return JSON.parse(await readFile(generationStatusFile, 'utf8')); },
		async revoke() {
			await stop();
			// Cleanup is physically confined to this incarnation. The stable paths
			// intentionally remain as dangling symlinks until a later generation
			// atomically replaces them; an old owner can therefore never unlink a
			// newer owner's credentials.
			await rm(generationDirectory, { recursive: true, force: true });
			const directory = await open(projectionDirectory, 'r');
			try { await directory.sync(); } finally { await directory.close(); }
		},
		async close() {
			await stop();
		},
	};
}

async function publishGenerationLink(publicFile, generationFile, { signal, timeout = DEFAULT_TIMEOUT, fenceFile, instance, claim = false } = {}) {
	const directory = dirname(publicFile);
	await mkdir(directory, { recursive: true, mode: 0o700 });
	if (signal?.aborted) throw signal.reason ?? ownerError('unavailable', 'owner_stopped', true);
	const temporary = `${publicFile}.${randomUUID()}.tmp-link`;
	const script = `
const fs = require('node:fs');
const path = require('node:path');
const publicFile = process.argv[1];
const temporary = process.argv[2];
const generationFile = process.argv[3];
const fenceFile = process.argv[4];
const instance = process.argv[5];
if (process.argv[6] === 'claim') {
 const temporaryFence = fenceFile + '.' + instance + '.tmp';
 let fd;
 try { fd=fs.openSync(temporaryFence,'wx',0o444);fs.writeFileSync(fd,JSON.stringify({instance}));fs.fsyncSync(fd);fs.closeSync(fd);fd=undefined;fs.renameSync(temporaryFence,fenceFile); }
 finally {if(fd!==undefined)fs.closeSync(fd);fs.rmSync(temporaryFence,{force:true});}
}
if(JSON.parse(fs.readFileSync(fenceFile,'utf8')).instance !== instance) process.exit(73);
try {
  fs.symlinkSync(path.relative(path.dirname(publicFile), generationFile), temporary);
  fs.renameSync(temporary, publicFile);
  const handle = fs.openSync(path.dirname(publicFile), 'r');
  try { fs.fsyncSync(handle); } finally { fs.closeSync(handle); }
} finally {
  try { fs.rmSync(temporary, { force: true }); } catch {}
}`;
	const lockFile = join(directory, '.pandbox-auth-projection.lock');
	// --no-fork makes the tracked lock holder exec the writer. Its exit therefore
	// proves that no untracked child can publish after close/revoke returns.
	const child = spawn('flock', ['--no-fork', '-x', lockFile, process.execPath, '-e', script, publicFile, temporary, generationFile, fenceFile, instance, claim ? 'claim' : 'observe'], {
		detached: true,
		stdio: ['ignore', 'ignore', 'pipe'],
	});
	const errors = [];
	child.stderr.on('data', chunk => errors.push(chunk));
	let cancellation = null;
	const terminate = reason => {
		if (cancellation || child.exitCode !== null || child.signalCode !== null) return;
		cancellation = reason;
		killOwnedProcessGroup(child);
	};
	const abort = () => terminate(signal.reason ?? ownerError('unavailable', 'owner_stopped', true));
	signal?.addEventListener('abort', abort, { once: true });
	const timer = setTimeout(() => terminate(ownerError('unavailable', 'projection_publication_timeout', true)), timeout);
	timer.unref?.();
	if (signal?.aborted) abort();
	let result;
	try {
		result = await new Promise((resolve, reject) => {
			child.once('error', reject);
			child.once('exit', (...exit) => resolve(exit));
		});
	} finally {
		clearTimeout(timer);
		signal?.removeEventListener('abort', abort);
		await rm(temporary, { force: true }).catch(() => {});
	}
	const [code, exitSignal] = result;
	if (cancellation) throw cancellation;
	if (code === 73) throw ownerError('unavailable', 'owner_instance_superseded', true);
 if (code !== 0 || exitSignal) throw new Error(`publish Codex projection link failed (${code ?? exitSignal}): ${Buffer.concat(errors).toString('utf8').trim()}`);
}

function killOwnedProcessGroup(child) {
	if (child.exitCode !== null || child.signalCode !== null) return;
	try { process.kill(-child.pid, 'SIGKILL'); }
	catch (error) {
		if (error?.code !== 'ESRCH') child.kill('SIGKILL');
	}
}

async function writeJSONAsUser(filename, value, mode, uid, gid) {
	const directory = dirname(filename);
	await mkdir(directory, { recursive: true, mode: 0o700 });
	// The dedicated projection volume is writable only in the login container;
	// workspace containers mount it read-only. Let the payload UID own the
	// atomic rename without granting CHOWN or DAC_OVERRIDE to the agent.
	await chmod(directory, 0o777);
	const script = `
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const filename = process.argv[1];
const mode = Number(process.argv[2]);
const temporary = filename + '.' + crypto.randomUUID() + '.tmp';
const chunks = [];
process.stdin.on('data', chunk => chunks.push(chunk));
process.stdin.on('end', () => {
  let fd;
  try {
    fd = fs.openSync(temporary, 'wx', mode);
    fs.writeFileSync(fd, Buffer.concat(chunks));
    fs.fchmodSync(fd, mode);
    fs.fsyncSync(fd);
    fs.closeSync(fd);
    fd = undefined;
    fs.renameSync(temporary, filename);
    const directory = fs.openSync(path.dirname(filename), 'r');
    try { fs.fsyncSync(directory); } finally { fs.closeSync(directory); }
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
    try { fs.rmSync(temporary, { force: true }); } catch {}
  }
});`;
	const child = spawn(process.execPath, ['-e', script, filename, String(mode)], {
		uid, gid, stdio: ['pipe', 'ignore', 'pipe'],
	});
	const errors = [];
	child.stderr.on('data', chunk => errors.push(chunk));
	child.stdin.end(`${JSON.stringify(value)}\n`);
	const [code, signal] = await new Promise((resolve, reject) => {
		child.once('error', reject);
		child.once('exit', (...result) => resolve(result));
	});
	if (code !== 0 || signal) throw new Error(`write Codex projection as payload failed (${code ?? signal}): ${Buffer.concat(errors).toString('utf8').trim()}`);
}

export function accessProjection(auth) {
	if (!validPrivateAuth(auth)) throw ownerError('reconnect_required', 'credential_invalid');
	return {
		auth_mode: 'chatgptAuthTokens',
		OPENAI_API_KEY: null,
		tokens: {
			access_token: auth.tokens.access_token,
			id_token: auth.tokens.id_token,
			refresh_token: '',
			account_id: auth.tokens.account_id,
		},
		last_refresh: auth.last_refresh ?? '1970-01-01T00:00:00.000Z',
	};
}

function validPrivateAuth(auth) {
	return auth && typeof auth === 'object' && auth.tokens &&
		typeof auth.tokens.access_token === 'string' && auth.tokens.access_token.length > 0 &&
		typeof auth.tokens.id_token === 'string' && auth.tokens.id_token.length > 0 &&
		typeof auth.tokens.refresh_token === 'string' && auth.tokens.refresh_token.length > 0 &&
		typeof auth.tokens.account_id === 'string' && auth.tokens.account_id.length > 0;
}

function tokenExpiry(token) {
	try {
		const payload = JSON.parse(Buffer.from(token.split('.')[1], 'base64url').toString('utf8'));
		return Number.isFinite(payload.exp) ? payload.exp * 1000 : 0;
	} catch { return 0; }
}

function credentialFingerprint(auth) {
	return createHash('sha256').update(JSON.stringify({
		access_token: auth?.tokens?.access_token ?? '',
		id_token: auth?.tokens?.id_token ?? '',
		refresh_token: auth?.tokens?.refresh_token ?? '',
		account_id: auth?.tokens?.account_id ?? '',
		last_refresh: auth?.last_refresh ?? '',
	})).digest('hex');
}

function ownerError(state, reason, restart = false) {
	const error = new Error(reason);
	error.ownerState = state;
	error.ownerReason = reason;
	error.restartOwner = restart;
	return error;
}

function classifyOwnerError(error) {
	if (error?.ownerState) return { state: error.ownerState, reason: error.ownerReason, restart: error.restartOwner };
	const value = `${error?.code ?? ''} ${error?.message ?? ''}`.toLowerCase();
	if (/\b(401|invalid[_ -]?grant|unauthorized|authentication)\b/.test(value)) return { state: 'reconnect_required', reason: 'authorization_rejected', restart: false };
	if (/\b(429|quota(?: exceeded| exhausted)?|rate.?limit(?:ed)?(?: exceeded| reached))\b/.test(value)) return { state: 'unavailable', reason: 'provider_rate_limited', restart: false };
	return { state: 'unavailable', reason: 'verification_unavailable', restart: /closed|broken pipe|exited|econn|timeout/.test(value) };
}

function safeOwnerErrorCode(error) {
	if (error?.ownerReason) return error.ownerReason;
	if (typeof error?.code === 'string' && /^[A-Za-z0-9_.-]{1,80}$/.test(error.code)) return error.code;
	const message = String(error?.message ?? '').toLowerCase();
	if (message.includes('app-server exited')) return 'app_server_exited';
	if (message.includes('no such file') || message.includes('enoent')) return 'executable_missing';
	if (message.includes('timeout')) return 'timeout';
	if (message.includes('econn') || message.includes('connection')) return 'connection_failed';
	try {
		const decoded = JSON.parse(String(error?.message ?? ''));
		if (typeof decoded?.code === 'number') return `rpc_${decoded.code}`;
		if (typeof decoded?.code === 'string' && /^[A-Za-z0-9_.-]{1,80}$/.test(decoded.code)) return `rpc_${decoded.code}`;
	} catch {}
	return 'unknown';
}

function isAuthorizationRejection(error) {
	const value = `${error?.code ?? ''} ${error?.message ?? ''}`.toLowerCase();
	return /\b(401|invalid[_ -]?grant|unauthorized|authentication)\b/.test(value);
}

async function withTimeout(promise, milliseconds, controller) {
	let timer;
	try {
		return await Promise.race([
			promise,
			new Promise((_, reject) => { timer = setTimeout(() => {
				const error = ownerError('unavailable', 'verification_timeout', true);
				controller?.abort(error);
				reject(error);
			}, milliseconds); }),
		]);
	} finally { clearTimeout(timer); }
}

async function readPrivateJSON(filename, options) {
	if (process.getuid?.() !== 0) return JSON.parse(await readFile(filename, 'utf8'));
	const child = spawn(options.privateReaderCommand ?? 'cat', [filename], {
		stdio: ['ignore', 'pipe', 'pipe'],
		uid: options.sandboxUID ?? SANDBOX_UID,
		gid: options.sandboxGID ?? SANDBOX_GID,
	});
	const chunks = [];
	const errors = [];
	let size = 0;
	child.stdout.on('data', chunk => {
		size += chunk.length;
		if (size <= 1 << 20) chunks.push(chunk);
	});
	child.stderr.on('data', chunk => errors.push(chunk));
	const [code, signal] = await new Promise((resolve, reject) => {
		child.once('error', reject);
		child.once('exit', (...result) => resolve(result));
	});
	if (code !== 0 || signal || size > 1 << 20) throw new Error(`read private Codex credential failed (${code ?? signal}): ${Buffer.concat(errors).toString('utf8').trim()}`);
	return JSON.parse(Buffer.concat(chunks).toString('utf8'));
}

async function startAppServer(options, signal) {
	const command = options.codexCommand ?? 'codex';
	const user = process.getuid?.() === 0 ? { uid: options.sandboxUID ?? SANDBOX_UID, gid: options.sandboxGID ?? SANDBOX_GID } : {};
	const sandboxHome = options.sandboxHome ?? dirname(dirname(options.authFile));
	const child = spawn(command, codexAuthArgv(['app-server', '--listen', 'stdio://']), {
		// Node applies cwd before dropping to uid/gid. The capability-minimized
		// agent cannot enter a payload-owned 0700 credential directory even
		// though the child will run as that payload user. The app-server does not
		// need the private credential directory as its working directory; use the
		// traversable sandbox home and keep CODEX_HOME pointed at the credential.
		cwd: options.cwd ?? sandboxHome,
		env: options.environment ?? { ...process.env, HOME: sandboxHome, USER: 'sandbox', LOGNAME: 'sandbox', CODEX_HOME: dirname(options.authFile) },
		stdio: ['pipe', 'pipe', 'pipe'],
		...user,
	});
	const pending = new Map();
	let sequence = 0;
	let closedError = null;
	child.once('error', error => { closedError = error; rejectPending(error); });
	child.once('exit', (code, signal) => {
		closedError = new Error(`Codex app-server exited (${code ?? signal})`);
		rejectPending(closedError);
	});
	child.stdin.on('error', error => { closedError = error; rejectPending(error); });
	child.stderr.resume();
	const terminate = () => {
		if (child.exitCode === null && child.signalCode === null) child.kill('SIGTERM');
	};
	const handle = {
		async close() {
			child.stdin.end();
			terminate();
			await waitForExit(child);
		},
	};
	options.onSpawn?.(handle);
	if (signal?.aborted) terminate();
	signal?.addEventListener('abort', terminate, { once: true });
	function rejectPending(error) {
		for (const entry of pending.values()) entry.reject(error);
		pending.clear();
	}
	createInterface({ input: child.stdout }).on('line', line => {
		let message;
		try { message = JSON.parse(line); } catch { return; }
		if (message.id === undefined || !pending.has(message.id)) return;
		const entry = pending.get(message.id);
		pending.delete(message.id);
		if (message.error) entry.reject(new Error(JSON.stringify(message.error)));
		else entry.resolve(message.result);
	});
	const request = (method, params) => {
		if (closedError) return Promise.reject(closedError);
		const id = ++sequence;
		const promise = new Promise((resolve, reject) => pending.set(id, { resolve, reject }));
		child.stdin.write(`${JSON.stringify({ id, method, params })}\n`, error => {
			if (!error) return;
			const entry = pending.get(id);
			pending.delete(id);
			entry?.reject(error);
		});
		return promise;
	};
	try {
		await request('initialize', { clientInfo: { name: 'pandbox-auth-owner', version: '1' }, capabilities: { experimentalApi: true } });
		child.stdin.write(`${JSON.stringify({ method: 'initialized' })}\n`);
	} catch (error) {
		await handle.close();
		throw error;
	}
	return {
		request,
		close: handle.close,
		identity: createHash('sha256').update(`${child.pid}:${randomUUID()}`).digest('hex'),
	};
}

async function waitForExit(child) {
	if (child.exitCode !== null || child.signalCode !== null) return;
	let timer;
	await Promise.race([
		new Promise(resolve => child.once('exit', resolve)),
		new Promise(resolve => { timer = setTimeout(() => {
			if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL');
			resolve();
		}, 3_000); timer.unref?.(); }),
	]);
	clearTimeout(timer);
	if (child.exitCode === null && child.signalCode === null) {
		await new Promise(resolve => child.once('exit', resolve));
	}
}
