import assert from 'node:assert/strict';
import http from 'node:http';
import net from 'node:net';
import test from 'node:test';
import { lstat, rm } from 'node:fs/promises';
import { WebSocket, WebSocketServer } from 'ws';
import { createCodexProtocolReducer, startCodexObserverProcess } from '../src/codex-observer.mjs';

test('Codex reducer binds the exact TUI thread and projects settings and status', () => {
	const snapshots = [];
	const reducer = createCodexProtocolReducer(snapshot => snapshots.push(snapshot));
	reducer.inspect('client', { id: 7, method: 'thread/start', params: { cwd: '/workspace/repo' } });
	reducer.inspect('server', { id: 7, result: { thread: { id: 'thread-a', model: 'gpt-6-astra', reasoningEffort: 'high', cwd: '/workspace/repo', status: { type: 'idle' } } } });
	assert.equal(snapshots.at(-1).binding, 'thread-a');
	assert.equal(snapshots.at(-1).activity, 'idle');
	assert.equal(snapshots.at(-1).model, 'gpt-6-astra');
	assert.equal(snapshots.at(-1).effort, 'high');
	reducer.inspect('server', { method: 'thread/status/changed', params: { threadId: 'thread-a', status: { type: 'active', activeFlags: [] } } });
	assert.equal(snapshots.at(-1).activity, 'working');
	reducer.inspect('server', { method: 'thread/settings/updated', params: { threadId: 'thread-a', threadSettings: { model: 'o4-mini', effort: 'medium', cwd: '/workspace/other' } } });
	assert.equal(snapshots.at(-1).model, 'o4-mini');
	assert.equal(snapshots.at(-1).effort, 'medium');
	assert.equal(snapshots.at(-1).cwd, '/workspace/other');
});

test('only unresolved human-routed server requests produce needs input', () => {
	const snapshots = [];
	const reducer = createCodexProtocolReducer(snapshot => snapshots.push(snapshot));
	reducer.inspect('client', { id: 1, method: 'thread/start', params: {} });
	reducer.inspect('server', { id: 1, result: { thread: { id: 'thread-a', model: 'm', reasoningEffort: 'low', cwd: '/workspace', status: { type: 'active', activeFlags: [] } } } });
	// Guardian activity is a notification, not a human request.
	reducer.inspect('server', { method: 'item/autoApprovalReview/started', params: { threadId: 'thread-a' } });
	assert.equal(snapshots.at(-1).activity, 'working');
	reducer.inspect('server', { id: 41, method: 'item/commandExecution/requestApproval', params: { threadId: 'thread-a' } });
	reducer.inspect('server', { id: 42, method: 'item/tool/requestUserInput', params: { threadId: 'thread-a' } });
	assert.equal(snapshots.at(-1).activity, 'needs_input');
	assert.equal(snapshots.at(-1).pending_input_count, 2);
	reducer.inspect('client', { id: 41, result: { decision: 'accept' } });
	assert.equal(snapshots.at(-1).activity, 'needs_input');
	assert.equal(snapshots.at(-1).pending_input_count, 1);
	reducer.inspect('server', { method: 'serverRequest/resolved', params: { requestId: 42 } });
	assert.equal(snapshots.at(-1).activity, 'working');
	assert.equal(snapshots.at(-1).pending_input_count, 0);
});

test('client request IDs cannot resolve server requests and ID types remain distinct', () => {
	const snapshots = [];
	const reducer = createCodexProtocolReducer(snapshot => snapshots.push(snapshot));
	reducer.inspect('client', { id: 'start', method: 'thread/start', params: {} });
	reducer.inspect('server', { id: 'start', result: { thread: { id: 'thread-a', status: { type: 'active' } } } });
	reducer.inspect('server', { id: 41, method: 'item/tool/requestUserInput', params: { threadId: 'thread-a' } });
	reducer.inspect('server', { id: '41', method: 'item/commandExecution/requestApproval', params: { threadId: 'thread-a' } });
	assert.equal(snapshots.at(-1).pending_input_count, 2);
	reducer.inspect('client', { id: 41, method: 'thread/read', params: { threadId: 'thread-a' } });
	assert.equal(snapshots.at(-1).pending_input_count, 2);
	reducer.inspect('client', { id: 41, result: { decision: 'accept' } });
	assert.equal(snapshots.at(-1).pending_input_count, 1);
	assert.equal(snapshots.at(-1).activity, 'needs_input');
	reducer.inspect('server', { method: 'serverRequest/resolved', params: { requestId: '41' } });
	assert.equal(snapshots.at(-1).pending_input_count, 0);
	assert.equal(snapshots.at(-1).activity, 'working');
});

test('Codex thread IDs match across canonical and wire UUID forms', () => {
	const snapshots = [];
	const reducer = createCodexProtocolReducer(snapshot => snapshots.push(snapshot));
	reducer.inspect('client', { id: 1, method: 'thread/start', params: {} });
	reducer.inspect('server', { id: 1, result: { thread: { id: '01A0980E-B495-7BA3-9599-819983DF8976', model: 'm', reasoningEffort: 'low', cwd: '/workspace', status: { type: 'active' } } } });
	reducer.inspect('server', { id: 2, method: 'item/commandExecution/requestApproval', params: { threadId: '01a0980eb4957ba39599819983df8976' } });
	assert.equal(snapshots.at(-1).activity, 'needs_input');
});

test('events from another thread cannot replace the bound root thread', () => {
	const snapshots = [];
	const reducer = createCodexProtocolReducer(snapshot => snapshots.push(snapshot));
	reducer.inspect('client', { id: 'start', method: 'thread/start', params: {} });
	reducer.inspect('server', { id: 'start', result: { thread: { id: 'root', model: 'root-model', reasoningEffort: 'high', cwd: '/workspace', status: { type: 'idle' } } } });
	reducer.inspect('server', { method: 'thread/status/changed', params: { threadId: 'child', status: { type: 'active', activeFlags: ['waitingOnUserInput'] } } });
	assert.equal(snapshots.at(-1).binding, 'root');
	assert.equal(snapshots.at(-1).activity, 'idle');
	reducer.inspect('client', { id: 'old', method: 'thread/start', params: {} });
	reducer.inspect('client', { id: 'new', method: 'thread/start', params: {} });
	reducer.inspect('server', { id: 'new', result: { thread: { id: 'new-root', model: 'new-model', reasoningEffort: 'low', cwd: '/workspace', status: { type: 'idle' } } } });
	reducer.inspect('server', { id: 'old', result: { thread: { id: 'late-old-root', model: 'old-model', reasoningEffort: 'high', cwd: '/workspace', status: { type: 'active', activeFlags: [] } } } });
	assert.equal(snapshots.at(-1).binding, 'new-root');
	assert.equal(snapshots.at(-1).model, 'new-model');
	reducer.inspect('client', { id: 'reviewer', method: 'thread/start', params: { threadSource: 'system' } });
	reducer.inspect('server', { id: 'reviewer', result: { thread: { id: 'automatic-reviewer', model: 'review-model', reasoningEffort: 'medium', cwd: '/workspace', status: { type: 'active' } } } });
	assert.equal(snapshots.at(-1).binding, 'new-root');
	reducer.inspect('server', { id: 99, method: 'item/tool/requestUserInput', params: { threadId: 'new-root' } });
	assert.equal(snapshots.at(-1).activity, 'needs_input');
	reducer.inspect('client', { id: 'title', method: 'thread/start', params: { threadSource: 'thread_title' } });
	reducer.inspect('server', { id: 'title', result: { thread: { id: 'temporary-title', model: 'title-model', reasoningEffort: 'low', cwd: '/workspace', status: { type: 'idle' } } } });
	assert.equal(snapshots.at(-1).binding, 'new-root');
	assert.equal(snapshots.at(-1).activity, 'needs_input');
	assert.equal(snapshots.at(-1).pending_input_count, 1);
});

test('Unix WebSocket proxy relays the TUI protocol without becoming its client', async () => {
	const suffix = `${process.pid}-${Date.now()}`;
	const upstreamPath = `/tmp/pandbox-codex-upstream-${suffix}.sock`;
	const proxyPath = `/tmp/pandbox-codex-proxy-${suffix}.sock`;
	const upstreamHTTP = http.createServer();
	const upstream = new WebSocketServer({ server: upstreamHTTP });
	await new Promise((resolve, reject) => { upstreamHTTP.once('error', reject); upstreamHTTP.listen(upstreamPath, resolve); });
	upstream.once('connection', socket => socket.on('message', data => {
		const request = JSON.parse(data.toString());
		socket.send(JSON.stringify({ id: request.id, result: { thread: { id: 'proxied', model: 'm', reasoningEffort: 'low', cwd: '/workspace', status: { type: 'idle' } } } }));
	}));
	const snapshots = [];
	const health = [];
	const closeProxy = await startCodexObserverProcess({ proxyPath, upstreamPath, uid: process.getuid(), gid: process.getgid(), onSnapshot: value => snapshots.push(value), onHealth: value => health.push(value) });
	const client = new WebSocket('ws://localhost/', { createConnection: () => net.connect(proxyPath) });
	await new Promise((resolve, reject) => { client.once('open', resolve); client.once('error', reject); });
	client.send(JSON.stringify({ id: 9, method: 'thread/start', params: {} }));
	await new Promise((resolve, reject) => { client.once('message', resolve); client.once('error', reject); });
	assert.ok(snapshots.length > 0);
	assert.equal(health.at(-1), true);
	client.terminate();
	await closeProxy();
	assert.equal(health.at(-1), false);
	await new Promise(resolve => upstream.close(() => upstreamHTTP.close(resolve)));
	await Promise.all([rm(proxyPath, { force: true }), rm(upstreamPath, { force: true })]);
});

test('managed sockets use a private payload-owned directory and remove it on close', async () => {
	const suffix = `${process.pid}-${Date.now()}`;
	const socketDirectory = `/tmp/.pandbox-codex-test-${suffix}`;
	const proxyPath = `${socketDirectory}/proxy.sock`;
	const upstreamPath = `${socketDirectory}/upstream.sock`;
	const closeProxy = await startCodexObserverProcess({
		socketDirectory, proxyPath, upstreamPath,
		uid: process.getuid(), gid: process.getgid(), onSnapshot: () => {},
	});
	const directory = await lstat(socketDirectory);
	assert.equal(directory.isDirectory(), true);
	assert.equal(directory.mode & 0o777, 0o700);
	assert.equal((await lstat(proxyPath)).isSocket(), true);
	await closeProxy();
	await assert.rejects(lstat(socketDirectory), { code: 'ENOENT' });
});

test('a stopped observer worker is killed and reaped without CAP_KILL', { timeout: 6_000 }, async () => {
	const suffix = `${process.pid}-${Date.now()}`;
	const proxyPath = `/tmp/pandbox-codex-stopped-${suffix}.sock`;
	const upstreamPath = `/tmp/pandbox-codex-unused-${suffix}.sock`;
	const uid = process.geteuid() === 0 ? 1000 : process.geteuid();
	const gid = process.getegid() === 0 ? 1000 : process.getegid();
	let worker;
	const closeProxy = await startCodexObserverProcess({
		proxyPath, upstreamPath, uid, gid,
		onSnapshot: () => {},
		onWorkerSpawned: child => { worker = child; },
	});
	assert.ok(worker?.pid);
	assert.equal(worker.kill('SIGSTOP'), true);
	const started = Date.now();
	await closeProxy();
	assert.ok(Date.now() - started < 5_000, 'observer close exceeded its bounded shutdown period');
	assert.equal(worker.exitCode, null);
	assert.equal(worker.signalCode, 'SIGKILL');
	await Promise.all([rm(proxyPath, { force: true }), rm(upstreamPath, { force: true })]);
});
