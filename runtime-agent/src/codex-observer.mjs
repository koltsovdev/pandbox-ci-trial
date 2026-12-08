import { failureDiagnostic, sanitizeFailure } from './failure-diagnostics.mjs';
import http from 'node:http';
import net from 'node:net';
import { fork } from 'node:child_process';
import { chmod, mkdir, rm } from 'node:fs/promises';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { WebSocket, WebSocketServer } from 'ws';

const HUMAN_REQUEST_METHODS = new Set([
	'item/commandExecution/requestApproval',
	'item/fileChange/requestApproval',
	'item/tool/requestUserInput',
	'mcpServer/elicitation/request',
	'item/permissions/requestApproval',
	'applyPatchApproval',
	'execCommandApproval',
]);

const idKey = value => typeof value === 'string' ? `string:${value}` : typeof value === 'number' ? `number:${value}` : '';
const threadKey = value => String(value ?? '').toLowerCase().replaceAll('-', '');

export function createCodexProtocolReducer(onSnapshot = () => {}) {
	const state = {
		binding: '', bindingKey: '', activity: 'unknown', model: '', effort: '', cwd: '',
		pending: new Map(), requests: new Map(), revision: 0, bindingSequence: 0, boundSequence: 0,
		status_reason: 'Waiting for Codex session', status_reason_code: 'observer_initializing',
	};
	const publish = () => onSnapshot({
		kind: 'codex', activity: state.pending.size ? 'needs_input' : state.activity,
		model: state.model || undefined, effort: state.effort || undefined,
		binding: state.binding || undefined, cwd: state.cwd || undefined,
		binding_state: state.binding ? 'bound' : 'unbound',
		observer_state: ['observer_error', 'observer_disconnected'].includes(state.status_reason_code) ? 'degraded' : (state.binding ? 'available' : 'initializing'),
		model_state: state.model ? 'known' : 'pending', effort_state: state.effort ? 'known' : 'pending', repository_state: 'pending',
		pending_input_count: state.pending.size, revision: ++state.revision,
		status_reason: state.status_reason, status_reason_code: state.status_reason_code, observed_at: new Date().toISOString(),
	});
	const bindThread = thread => {
		if (!thread?.id) return;
		const next = String(thread.id);
		if (state.binding && state.binding !== next) state.pending.clear();
		state.binding = next;
		state.bindingKey = threadKey(next);
		state.model = String(thread.model ?? state.model ?? '');
		state.effort = thread.reasoningEffort === null || thread.effort === null ? 'default' : String(thread.reasoningEffort ?? thread.effort ?? state.effort ?? '');
		state.cwd = String(thread.cwd ?? state.cwd ?? '');
		state.status_reason = ''; state.status_reason_code = '';
		applyStatus(thread.status);
	};
	const applyStatus = status => {
		if (!status) return;
		const type = typeof status === 'string' ? status : status.type;
		if (type === 'active') { state.activity = 'working'; state.status_reason = ''; state.status_reason_code = ''; }
		else if (type === 'idle') { state.activity = 'idle'; state.status_reason = ''; state.status_reason_code = ''; }
		else if (type === 'systemError') { state.activity = 'error'; state.status_reason = 'Codex status source failed'; state.status_reason_code = 'observer_error'; }
		else if (type === 'notLoaded') { state.activity = 'unknown'; state.status_reason = 'Codex session is not loaded'; state.status_reason_code = 'session_not_loaded'; }
		if (type !== 'active') state.pending.clear();
	};
	const inspect = (direction, value) => {
		if (!value || typeof value !== 'object') return;
		let relevant = false;
		const requestID = idKey(value.id);
		if (direction === 'client' && value.method && requestID) {
			const bindsThread = ['thread/start', 'thread/resume', 'thread/fork'].includes(value.method);
			// Codex can create auxiliary threads (for example title generation)
			// while the user's root turn is awaiting input. Those internal threads
			// must not replace the terminal binding or erase its pending request.
			const auxiliarySource = ['system', 'thread_title'].includes(value.params?.threadSource);
			const rootBinding = bindsThread && !auxiliarySource;
			state.requests.set(requestID, { method: value.method, rootBinding, sequence: rootBinding ? ++state.bindingSequence : 0 });
		}
		if (direction === 'client' && requestID && !value.method && state.pending.delete(requestID)) relevant = true;
		if (direction === 'server' && requestID && !value.method) {
			const request = state.requests.get(requestID);
			state.requests.delete(requestID);
			if (request && !value.error) {
				if (request.rootBinding && request.sequence >= state.boundSequence) {
					state.boundSequence = request.sequence;
					bindThread(value.result?.thread);
					relevant = true;
				}
			}
		}
		if (direction === 'server' && value.method && requestID && HUMAN_REQUEST_METHODS.has(value.method)) {
			const threadID = String(value.params?.threadId ?? '');
			if (state.binding && threadKey(threadID) === state.bindingKey) {
				state.pending.set(requestID, true);
				relevant = true;
			}
		}
		if (direction === 'server' && value.method === 'thread/status/changed') {
			if (threadKey(value.params?.threadId) === state.bindingKey) { applyStatus(value.params?.status); relevant = true; }
		}
		if (direction === 'server' && value.method === 'thread/settings/updated') {
			if (threadKey(value.params?.threadId) === state.bindingKey) {
				const settings = value.params?.threadSettings ?? {};
				state.model = String(settings.model ?? state.model ?? '');
				state.effort = settings.effort === null ? 'default' : String(settings.effort ?? state.effort ?? '');
				state.cwd = String(settings.cwd ?? state.cwd ?? '');
				relevant = true;
			}
		}
		if (direction === 'server' && value.method === 'serverRequest/resolved') {
			if (state.pending.delete(idKey(value.params?.requestId ?? value.params?.id))) relevant = true;
		}
		if (relevant) publish();
	};
	return { inspect, disconnected(reason = 'Codex status source disconnected') { state.activity = 'unknown'; state.pending.clear(); state.status_reason = reason; state.status_reason_code = 'observer_disconnected'; publish(); } };
}

export async function startCodexObserver({ proxyPath, upstreamPath, onSnapshot, onHealth = () => {}, onProtocolMessage = () => {}, onDiagnostic = () => {}, logger }) {
	await rm(proxyPath, { force: true });
	const reducer = createCodexProtocolReducer(onSnapshot);
	const server = http.createServer();
	const downstreamServer = new WebSocketServer({ server, maxPayload: 16 * 1024 * 1024 });
	const sockets = new Set();
	let healthyConnections = 0;
	let activeDownstream = null;
	const parse = (direction, data) => {
		try { const value = JSON.parse(data.toString()); onProtocolMessage(direction, value); reducer.inspect(direction, value); }
		catch (error) { logger?.warn?.('ignored malformed Codex protocol message', { error }); }
	};
	downstreamServer.on('connection', downstream => {
		if (activeDownstream && activeDownstream.readyState < WebSocket.CLOSING) {
			downstream.close(1013, 'Codex observer already has a TUI connection');
			return;
		}
		activeDownstream = downstream;
		const upstream = new WebSocket('ws://localhost/rpc', { maxPayload: 16 * 1024 * 1024, perMessageDeflate: false, createConnection: () => net.connect(upstreamPath) });
		sockets.add(downstream); sockets.add(upstream);
		let closed = false;
		let healthy = false;
		const closeBoth = reason => {
			if (!closed) {
				closed = true;
				if (activeDownstream === downstream) activeDownstream = null;
				sockets.delete(downstream); sockets.delete(upstream);
				if (healthy) { healthy = false; healthyConnections--; onHealth(healthyConnections > 0); }
				reducer.disconnected(reason);
			}
			if (downstream.readyState < WebSocket.CLOSING) downstream.close();
			if (upstream.readyState < WebSocket.CLOSING) upstream.close();
		};
		const relay = (source, target, data, isBinary = false) => {
			source.pause();
			try {
				target.send(data, { binary: isBinary }, error => { source.resume(); if (error) closeBoth('Codex status proxy relay failed'); });
			} catch {
				source.resume();
				closeBoth('Codex status proxy relay failed');
			}
		};
		upstream.on('message', (data, isBinary) => { parse('server', data); if (downstream.readyState === WebSocket.OPEN) relay(upstream, downstream, data, isBinary); });
		downstream.on('close', () => closeBoth('Codex exited'));
		upstream.on('close', () => closeBoth('Codex status source disconnected'));
		downstream.on('error', async error => { onDiagnostic(await failureDiagnostic(error,{stage:'relay',path:proxyPath})); closeBoth('Codex status proxy failed'); });
		upstream.on('error', async error => { onDiagnostic(await failureDiagnostic(error,{stage:'upstream_connect',path:upstreamPath})); closeBoth('Codex status source failed'); });
		const queued = [];
		let queuedBytes = 0;
		// The TUI can finish its WebSocket handshake before app-server creates the
		// upstream socket. Queue only complete protocol messages during that short gap.
		downstream.removeAllListeners('message');
		downstream.on('message', (data, isBinary) => {
			parse('client', data);
			if (upstream.readyState === WebSocket.OPEN) relay(downstream, upstream, data, isBinary);
			else {
				queuedBytes += data.length;
				if (queuedBytes > 16 * 1024 * 1024) closeBoth('Codex status proxy queue exceeded its limit');
				else queued.push([data, isBinary]);
			}
		});
		upstream.once('open', () => {
			if (closed) return;
			healthy = true; healthyConnections++; onHealth(true);
			try {
				for (const [data, isBinary] of queued) upstream.send(data, { binary: isBinary });
			} catch {
				closeBoth('Codex status proxy relay failed');
			}
			queued.length = 0; queuedBytes = 0;
		});
	});
	try {
		await new Promise((resolve, reject) => { server.once('error', reject); server.listen(proxyPath, resolve); });
		await chmod(proxyPath, 0o600);
	} catch (error) {
		await new Promise(resolve => downstreamServer.close(() => server.close(resolve)));
		await rm(proxyPath, { force: true });
		throw error;
	}
	return async () => {
		onHealth(false);
		for (const socket of sockets) socket.terminate();
		await new Promise(resolve => downstreamServer.close(() => server.close(resolve)));
		await rm(proxyPath, { force: true });
	};
}

const workerIdentity = () => ({
	uid: process.getuid(), euid: process.geteuid(), gid: process.getgid(), egid: process.getegid(),
});

function enterPayloadIdentity(uid, gid) {
	if (!Number.isSafeInteger(uid) || uid < 0 || !Number.isSafeInteger(gid) || gid < 0) throw new Error('Invalid Codex observer payload identity');
	if (process.geteuid() === 0) {
		// Keep the trusted worker's real/saved UID. That lets the root parent
		// signal a stuck worker without CAP_KILL, while the effective IDs own and use
		// the payload sockets. Clearing groups happens before dropping SETGID.
		process.setgroups([]);
		process.setegid(gid);
		process.seteuid(uid);
	}
	const identity = workerIdentity();
	if (identity.euid !== uid || identity.egid !== gid) throw new Error('Codex observer could not enter the payload identity');
	return identity;
}

// The runtime agent deliberately has SETUID/SETGID but no filesystem ownership
// or signal capabilities. The worker keeps the parent's real UID for lifecycle
// control and uses only the payload effective UID/GID for socket access.
export async function startCodexObserverProcess({ socketDirectory = '', proxyPath, upstreamPath, uid, gid, onSnapshot, onHealth = () => {}, onProtocolMessage = () => {}, onWorkerSpawned = () => {}, onDiagnostic = () => {}, logger }) {
	if (socketDirectory) {
		const directory = resolve(socketDirectory);
		if (dirname(resolve(proxyPath)) !== directory || dirname(resolve(upstreamPath)) !== directory || proxyPath === upstreamPath) {
			throw new Error('Codex observer socket paths must share their managed directory');
		}
	}
	const child = fork(fileURLToPath(new URL('./codex-observer-worker.mjs',import.meta.url)), [], {
		env: { PATH: '/usr/bin:/bin', LANG: 'C.UTF-8', PANDBOX_CODEX_SOCKET_DIRECTORY: socketDirectory, PANDBOX_CODEX_PROXY: proxyPath, PANDBOX_CODEX_UPSTREAM: upstreamPath, PANDBOX_CODEX_UID: String(uid), PANDBOX_CODEX_GID: String(gid) },
		stdio: ['ignore', 'ignore', 'ignore', 'ipc'],
	});
	onWorkerSpawned(child);
	let closed = false;
	let ready = false;
	let didExit = false;
	let settleReady;
	let resolveExit;
	const exited = new Promise(resolve => { resolveExit = resolve; });
	const started = new Promise((resolve, reject) => { settleReady = { resolve, reject }; });
	const startupTimer = setTimeout(() => settleReady.reject(new Error('Codex observer worker startup timed out')), 5_000);
	startupTimer.unref();
	child.on('message', message => {
		if (!message || typeof message !== 'object') return;
		if (message.type === 'ready') {
			const identity = message.identity ?? {};
			if (identity.euid !== uid || identity.egid !== gid || identity.uid !== process.getuid()) {
				settleReady.reject(new Error('Codex observer worker reported an unsafe process identity'));
				return;
			}
			ready = true; clearTimeout(startupTimer); settleReady.resolve();
		}
		else if (message.type === 'startup_error') { clearTimeout(startupTimer); const error = new Error('Codex observer worker failed'); error.diagnostic=sanitizeFailure(message.diagnostic); settleReady.reject(error); }
		else if (message.type === 'diagnostic') onDiagnostic(sanitizeFailure(message.diagnostic));
		else if (message.type === 'snapshot') onSnapshot(message.value);
		else if (message.type === 'health') onHealth(Boolean(message.value));
		else if (message.type === 'protocol') onProtocolMessage(message.direction, message.value);
	});
	child.once('error', error => { if (!ready) settleReady.reject(error); else logger?.warn?.('Codex observer worker failed', { error }); });
	child.once('exit', (code, signal) => {
		didExit = true;
		clearTimeout(startupTimer);
		resolveExit();
		if (!ready) settleReady.reject(new Error(`Codex observer worker exited before startup (${code ?? signal})`));
		if (!closed) onHealth(false);
	});
	const waitForExit = milliseconds => new Promise(resolve => {
		const timer = setTimeout(() => resolve(false), milliseconds);
		timer.unref();
		exited.then(() => { clearTimeout(timer); resolve(true); });
	});
	const forceStop = async () => {
		if (!didExit) {
			try { child.kill('SIGKILL'); } catch (error) { logger?.warn?.('could not signal Codex observer worker', { error }); }
		}
		if (didExit || await waitForExit(2_000)) return true;
		logger?.warn?.('Codex observer worker did not exit after SIGKILL');
		if (child.connected) child.disconnect();
		child.unref();
		return false;
	};
	try { await started; } catch (error) { clearTimeout(startupTimer); await forceStop(); error.diagnostic=error.diagnostic ?? await failureDiagnostic(error,{stage:'observer_start',path:proxyPath,requestedUID:uid,requestedGID:gid}); error.diagnostic=sanitizeFailure({...error.diagnostic,exit_code:child.exitCode,signal:child.signalCode}); throw error; }
	return async () => {
		if (closed) return;
		closed = true;
		if (child.connected) child.send({ type: 'close' });
		if (!await waitForExit(2_000) && !await forceStop()) throw new Error('Codex observer worker did not exit after SIGKILL');
	};
}

export async function runObserverWorker() {
	let closeObserver;
	let stage = 'identity';
	const socketDirectory = process.env.PANDBOX_CODEX_SOCKET_DIRECTORY;
	try {
		const identity = enterPayloadIdentity(Number(process.env.PANDBOX_CODEX_UID), Number(process.env.PANDBOX_CODEX_GID));
		stage='setup';
		if (socketDirectory) await mkdir(socketDirectory, { mode: 0o700 });
		stage='socket_create';
		closeObserver = await startCodexObserver({
			proxyPath: process.env.PANDBOX_CODEX_PROXY,
			upstreamPath: process.env.PANDBOX_CODEX_UPSTREAM,
			onSnapshot: value => process.send?.({ type: 'snapshot', value }),
			onHealth: value => process.send?.({ type: 'health', value }),
			onProtocolMessage: (direction, value) => process.send?.({ type: 'protocol', direction, value }),
			onDiagnostic: diagnostic => process.send?.({type:'diagnostic',diagnostic}),
		});
		process.send?.({ type: 'ready', identity });
		process.on('message', async message => {
			if (message?.type !== 'close') return;
			await closeObserver();
			if (socketDirectory) await rm(socketDirectory, { recursive: true, force: true });
			process.exit(0);
		});
	} catch (error) {
		const diagnostic = await failureDiagnostic(error,{stage,path:socketDirectory,requestedUID:Number(process.env.PANDBOX_CODEX_UID),requestedGID:Number(process.env.PANDBOX_CODEX_GID)});
		if (socketDirectory) await rm(socketDirectory, { recursive: true, force: true }).catch(() => {});
		if (process.connected) process.send({ type: 'startup_error', diagnostic }, () => process.exit(1)); else process.exit(1);
	}
}
