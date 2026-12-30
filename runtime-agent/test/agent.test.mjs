import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { EventEmitter, once } from 'node:events';
import { chmod, lstat, mkdtemp, mkdir, readFile, readlink, rm, rmdir, symlink, writeFile } from 'node:fs/promises';
import { closeSync, constants, openSync, writeSync } from 'node:fs';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { PassThrough } from 'node:stream';
import { fileURLToPath, pathToFileURL } from 'node:url';
import headless from '@xterm/headless';
import { bindCodexProjection, startAgent } from '../src/agent.mjs';
import { codexAuthContext } from '../src/codex-auth-context.mjs';
import { createTerminalEngine, defaultVTState } from '../src/terminal-engine.mjs';
import { decodeFrames, encodeFrame, frameByteLength, MAX_FRAME_BYTES } from '../src/framing.mjs';
import { ExecutionJournalStore, SEGMENT_CHARGE, JOURNAL_CHARGE } from '../src/execution-journal.mjs';
import { CURRENT_CONTRACT_DIGEST } from '../src/current-contract.mjs';
import { atomicJSON as atomicJSONForTest } from '../src/durable-store.mjs';
import { buildProcessSpec, createProcessSpecTransfer, loadProcessProfile } from '../src/process-spec.mjs';

const packageRoot = dirname(dirname(fileURLToPath(import.meta.url)));
const repositoryRoot = resolve(packageRoot, '..');
let supervisorPath;
let fileHelperPath;

test.before(() => {
 if(process.env.PANDBOX_SUPERVISOR_TEST)execFileSync('/opt/pandbox/runtime/bin/pandbox-cgroup-probe',[],{stdio:'inherit'});
	supervisorPath = process.env.PANDBOX_SUPERVISOR_TEST || join(tmpdir(), `pandbox-supervisor-test-${process.pid}`);
	if (!process.env.PANDBOX_SUPERVISOR_TEST) execFileSync('go', ['build', '-o', supervisorPath, './cmd/pandbox-supervisor'], { cwd: repositoryRoot, stdio: 'inherit' });
	fileHelperPath = process.env.PANDBOX_FILE_HELPER_TEST || join(tmpdir(), `pandbox-runtime-bridge-test-${process.pid}`);
	if (!process.env.PANDBOX_FILE_HELPER_TEST) execFileSync('go', ['build', '-o', fileHelperPath, './cmd/pandbox-runtime-bridge'], { cwd: repositoryRoot, stdio: 'inherit' });
});

test.after(async () => {
	if (!process.env.PANDBOX_SUPERVISOR_TEST) await rm(supervisorPath, { force: true });
	if (!process.env.PANDBOX_FILE_HELPER_TEST) await rm(fileHelperPath, { force: true });
});

test('maps only dedicated runtime auth settings into the Codex owner environment', () => {
	const environment = codexAuthContext({ home: '/home/sandbox', user: 'sandbox', uid: 1000, gid: 1000, shell: '/bin/bash', path: '/opt/pandbox/tools/bin:/usr/bin', locale: 'C.UTF-8', environment: {} }, 'generation-test', {
		PATH: '/opt/pandbox/tools/bin:/usr/bin',
		PANDBOX_RUNTIME_CODEX_REFRESH_TOKEN_URL_OVERRIDE: 'http://127.0.0.1:18081/oauth/token',
		PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY: '127.0.0.1,localhost',
	}).environment;
	assert.equal(environment.HOME, '/home/sandbox');
	assert.equal(environment.CODEX_HOME, '/home/sandbox/.codex-owner');
	assert.equal(environment.CODEX_REFRESH_TOKEN_URL_OVERRIDE, 'http://127.0.0.1:18081/oauth/token');
	assert.equal(environment.NO_PROXY, '127.0.0.1,localhost');
	assert.equal(environment.no_proxy, '127.0.0.1,localhost');
});

test('installs the read-only Codex projection as the payload user', async t => {
	const directory = await mkdtemp(join(tmpdir(), 'pandbox-auth-projection-'));
	t.after(() => rm(directory, { recursive: true, force: true }));
	const home = join(directory, 'home');
	const projectionDirectory = join(directory, 'projection');
	await Promise.all([
		mkdir(join(home, '.codex'), { recursive: true }),
		mkdir(projectionDirectory),
	]);
	const payloadUID = process.getuid?.() === 0 ? 1000 : process.getuid();
	const payloadGID = process.getuid?.() === 0 ? 1000 : process.getgid();
	if (process.getuid?.() === 0) {
		await chmod(directory, 0o711);
		// The runtime test container deliberately lacks CAP_CHOWN. Make only the
		// disposable fixture writable and verify below that the helper itself
		// still ran as the payload identity.
		await chmod(join(home, '.codex'), 0o777);
	}
	const projection = join(projectionDirectory, 'auth.json');
	await writeFile(projection, '{"access_token":"fixture"}\n');
	await bindCodexProjection({ home, uid: payloadUID, gid: payloadGID }, projection);
	const link = join(home, '.codex', 'auth.json');
	assert.equal(await readlink(link), projection);
	assert.equal((await lstat(link)).uid, payloadUID);
});

test('terminal and headless execution survive every bridge disconnect', { timeout: 20_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const first = await connect(harness);
  const terminalID = 'terminal-1';
  const opened = await first.request({ type: 'terminal.open', terminal_id: terminalID, generation: 1, operation_id: 'open-1', argv: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 90, rows: 25 });
  assert.equal(opened.terminal.id, terminalID);
  // Supervisor startup may be delayed on a saturated CI host. This is a
  // liveness assertion, not a five-second product deadline.
  await until(async () => (await inspectTerminal(first))?.status === 'running', 10_000);
  await first.request({ type: 'terminal.attach', terminal_id: terminalID, generation: 1, attachment_id: 'attachment-1', client_id: 'browser-1', intent: 'attach' });
  const inspected = await inspectTerminal(first, terminalID);
	const epoch = inspected.controller_epoch;
  const stdoutTTYMarker = join(harness.workspace, 'terminal-stdout-tty');
  const terminalMarker = join(harness.workspace, 'terminal-finished');
  await first.request({ type: 'terminal.input', terminal_id: terminalID, generation: 1, attachment_id: 'attachment-1', controller_epoch: epoch, data: Buffer.from(`if [ -t 1 ]; then echo tty > ${stdoutTTYMarker}; else echo pipe > ${stdoutTTYMarker}; fi; sleep .25; echo terminal > ${terminalMarker}\n`).toString('base64') });

  const executionMarker = join(harness.workspace, 'execution-finished');
  const fingerprint = 'a'.repeat(64);
  const execution = await first.request({ type: 'execution.start', execution_id: 'execution-1', spec_fingerprint: fingerprint, argv: ['/bin/sh', '-c', `sleep .25; echo execution > ${executionMarker}`], working_dir: harness.workspace });
  assert.equal(execution.execution.status, 'running');
  first.close();

  await until(() => readFile(terminalMarker, 'utf8').catch(() => ''));
  await until(() => readFile(stdoutTTYMarker, 'utf8').catch(() => ''));
  assert.equal((await readFile(stdoutTTYMarker, 'utf8')).trim(), 'tty', 'terminal payload stdout remains attached to the PTY');
  await until(() => readFile(executionMarker, 'utf8').catch(() => ''));
  const second = await connect(harness);
  t.after(() => second.close());
  const current = await second.request({ type: 'runtime.inspect' });
  assert.equal(current.terminals[0].id, terminalID);
  assert.equal(current.runtime.incarnation, harness.agent.identity.incarnation);
  assert.equal(current.terminals[0].status, 'running');
  await until(async () => (await second.request({ type: 'execution.inspect', execution_id: 'execution-1' })).execution.status === 'succeeded');

	await second.request({ type: 'terminal.attach', terminal_id: terminalID, generation: 1, attachment_id: 'attachment-2', client_id: 'browser-2', intent: 'attach' });
	const takeover = await inspectTerminal(second, terminalID);
	await second.request({ type: 'terminal.input', terminal_id: terminalID, generation: 1, attachment_id: 'attachment-2', controller_epoch: takeover.controller_epoch, data: Buffer.from('sleep 30\n').toString('base64') });
	await new Promise(resolveWait => setTimeout(resolveWait, 50));
	await second.request({ type: 'terminal.input', terminal_id: terminalID, generation: 1, attachment_id: 'attachment-2', controller_epoch: takeover.controller_epoch, data: Buffer.from('\x03echo foreground-ok > foreground-ok\n').toString('base64') });
  await until(() => readFile(join(harness.workspace, 'foreground-ok'), 'utf8').catch(() => ''));
});

test('Codex observer reaches idle through runtime and supervisor with the payload UID', { timeout: 20_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const fixture = join(harness.workspace, 'codex-socket-fixture.mjs');
	const wsModule = resolve(packageRoot, 'node_modules/ws/wrapper.mjs');
	await writeFile(fixture, `
import http from 'node:http';
import net from 'node:net';
import { WebSocket, WebSocketServer } from ${JSON.stringify(pathToFileURL(wsModule).href)};
const upstreamHTTP = http.createServer();
const upstream = new WebSocketServer({ server: upstreamHTTP });
upstream.on('connection', socket => socket.on('message', data => {
  const request = JSON.parse(data.toString());
  socket.send(JSON.stringify({ id: request.id, result: { thread: { id: 'production-thread', model: 'fixture-model', reasoningEffort: 'high', cwd: process.cwd(), status: { type: 'idle' } } } }));
}));
await new Promise((resolve, reject) => { upstreamHTTP.once('error', reject); upstreamHTTP.listen(process.env.PANDBOX_CODEX_OBSERVER_UPSTREAM, resolve); });
const client = new WebSocket('ws://localhost/', { createConnection: () => net.connect(process.env.PANDBOX_CODEX_OBSERVER_PROXY) });
await new Promise((resolve, reject) => { client.once('open', resolve); client.once('error', reject); });
client.send(JSON.stringify({ id: 1, method: 'thread/start', params: { cwd: process.cwd() } }));
setInterval(() => {}, 1000);
`);
	// Runtime consumes the verified adapter contract bound to the immutable
	// artifact. Release numbers, including future ones, are not an allowlist.
	for (const version of ['0.153.1', '9.99.0']) {
		const terminalID = `codex-production-${version.replaceAll('.', '-')}`;
		const opened = await client.request({
			type: 'terminal.open', terminal_id: terminalID, generation: 1,
			operation_id: `codex-production-open-${version}`, launch_kind: 'codex', agent_version: version,
			agent_adapter: 'codex-app-server-v1', metadata_provider: 'proxy-v1',
			argv: [process.execPath, fixture], working_dir: harness.workspace, cols: 80, rows: 24,
		});
		assert.notEqual(opened.terminal.status, 'ended');
		const observed = await until(async () => {
			const terminal = await inspectTerminal(client, terminalID);
			return terminal.agent?.activity === 'idle' ? terminal : null;
		}, 10_000);
		assert.equal(observed.agent.model, 'fixture-model');
		assert.equal(observed.agent.effort, 'high');
		assert.equal(observed.agent.binding_state, 'bound');
		assert.equal(observed.agent.observer_state, 'available');
	}
	const unverified = await client.request({
		type: 'terminal.open', terminal_id: 'codex-production-unverified', generation: 1,
		operation_id: 'codex-production-open-unverified', launch_kind: 'codex', agent_version: '0.155.0',
		argv: ['/bin/bash', '--noprofile', '--norc', '-i'], working_dir: harness.workspace, cols: 80, rows: 24,
	});
	assert.equal(unverified.terminal.agent.observer_state, 'unverified');
	assert.equal(unverified.terminal.agent.status_reason_code, 'observer_unverified');
});

test('two terminal resources own independent PTYs and process trees', { timeout: 20_000 }, async t => {
  const harness = await startHarness({ maxTerminals: 3 });
  t.after(() => harness.close());
	const manager = await connect(harness);
	const clients = new Map();
	t.after(() => manager.close());
	for (const id of ['terminal-a', 'terminal-b']) {
		await manager.request({ type: 'terminal.open', terminal_id: id, generation: 1, operation_id: `open-${id}`, spec_fingerprint: id === 'terminal-a' ? 'a'.repeat(64) : 'b'.repeat(64), argv: ['/bin/bash', '--noprofile', '--norc', '-i'], environment: { PS1: `${id}-ready> ` }, working_dir: harness.workspace, cols: 80, rows: 24 });
		await until(async () => (await inspectTerminal(manager, id))?.status === 'running', 10_000);
		const client = await connect(harness);
		clients.set(id, client);
		t.after(() => client.close());
		await client.request({ type: 'terminal.attach', terminal_id: id, generation: 1, attachment_id: `attach-${id}`, client_id: `browser-${id}`, intent: 'attach' });
		// Running identifies the payload, not completion of Bash's tty setup.
		// Observe the actual prompt before sending this fixture's command.
		await until(() => client.messages.filter(message => ['terminal.snapshot.chunk', 'terminal.output'].includes(message.type)).map(message => Buffer.from(message.data, 'base64').toString()).join('').includes(`${id}-ready> `)).catch(async error => {
			error.message += `: ${id} prompt missing; terminal=${JSON.stringify(await inspectTerminal(manager, id))}; frames=${JSON.stringify(client.messages)}`;
			throw error;
		});
	}
	const inventory = await manager.request({ type: 'runtime.inspect' });
  assert.deepEqual(inventory.terminals.map(value => value.id), ['terminal-a', 'terminal-b']);
	const terminalDetails = await Promise.all(inventory.terminals.map(value => inspectTerminal(manager, value.id)));
  assert.notEqual(terminalDetails[0].supervisor_pid, terminalDetails[1].supervisor_pid);
  assert.notEqual(terminalDetails[0].payload_pid, terminalDetails[1].payload_pid);
	for (const id of ['terminal-a', 'terminal-b']) {
		const terminal = await inspectTerminal(manager, id);
		await clients.get(id).request({ type: 'terminal.input', terminal_id: id, generation: 1, attachment_id: `attach-${id}`, controller_epoch: terminal.controller_epoch, data: Buffer.from(`echo ${id} > ${join(harness.workspace, id)}\n`).toString('base64') });
	}
  await until(() => readFile(join(harness.workspace, 'terminal-a'), 'utf8').catch(() => ''));
  await until(() => readFile(join(harness.workspace, 'terminal-b'), 'utf8').catch(() => ''));
	await manager.request({ type: 'terminal.terminate', terminal_id: 'terminal-a', generation: 1, operation_id: 'close-a', close_after_end: true });
	await until(async () => (await inspectTerminal(manager, 'terminal-a')).status === 'ended');
	assert.equal((await inspectTerminal(manager, 'terminal-b')).status, 'running');
	await assert.rejects(
		manager.request({ type: 'terminal.attach', terminal_id: 'terminal-a', generation: 1, attachment_id: 'closed-attachment', client_id: 'closed-browser', intent: 'attach' }),
		error => error.code === 'terminal_closed',
	);
});

test('Manager takeover fences a missing terminal before a delayed open', { timeout: 20_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const terminalID = 'closed-before-open';
	const operationID = 'delayed-open-operation';
	const fingerprint = 'd'.repeat(64);
	const oldManager = await connect(harness);
	t.after(() => oldManager.close());
	const oldClaim = await oldManager.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 30_000 });
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: Date.now() + 30_000 });

	const inspect = { type: 'terminal.inspect', terminal_id: terminalID };
	await assert.rejects(client.request(inspect), error => error.code === 'terminal_not_found');
	const marker = join(harness.workspace, 'must-not-run');
	const open = {
		type: 'terminal.open', terminal_id: terminalID, generation: 1, operation_id: operationID,
		spec_fingerprint: fingerprint, argv: ['/bin/sh', '-c', `echo launched > ${marker}`],
		working_dir: harness.workspace, cols: 80, rows: 24,
	};
	await assert.rejects(client.request({
		...open, manager_generation: oldClaim.generation, manager_revision: oldClaim.revision,
		manager_not_after_unix_ms: Date.parse(oldClaim.valid_until),
	}), error => error.code === 'stale_manager');

	const closed = await client.request({
		type: 'terminal.terminate', terminal_id: terminalID, generation: 1,
		operation_id: 'close-before-open', close_after_end: true,
		open_operation_id: operationID, spec_fingerprint: fingerprint,
		process_profile_id: 'sandbox-user-v1', process_profile_digest: harness.agent.identity.process_profile.digest,
		cols: 80, rows: 24,
	});
	assert.equal(closed.terminal.status, 'ended');
	assert.equal(closed.terminal.closed, true);
	assert.equal(closed.terminal.end_reason, 'user_terminated');
	assert.equal(closed.terminal.started_at, null);
	assert.deepEqual((await client.request(inspect)).terminal, closed.terminal);
	assert.deepEqual((await client.request(open)).terminal, closed.terminal);
	await assert.rejects(client.request({ ...open, spec_fingerprint: 'e'.repeat(64) }), error => error.code === 'terminal_conflict');
	assert.deepEqual((await client.request({ type: 'runtime.inspect' })).terminals, []);
	await assert.rejects(readFile(marker), error => error.code === 'ENOENT');
});

test('a missing terminal cannot be opened or fenced with an invalid operation ID', { timeout: 20_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const terminalID = 'invalid-open-operation';
	const fingerprint = 'a'.repeat(64);
	for (const operationID of ['open tab 1', 'a'.repeat(129)]) {
		await assert.rejects(client.request({
			type: 'terminal.terminate', terminal_id: terminalID, generation: 1,
			operation_id: 'manager-restart-invalid-open', close_after_end: true,
			open_operation_id: operationID, spec_fingerprint: fingerprint,
		}), error => error.code === 'invalid_terminal');
		await assert.rejects(client.request({
			type: 'terminal.open', terminal_id: terminalID, generation: 1,
			operation_id: operationID, spec_fingerprint: fingerprint, argv: ['/bin/sh', '-i'], cols: 80, rows: 24,
		}), error => error.code === 'invalid_terminal' && error.acceptance === 'rejected_before_acceptance');
		await assert.rejects(client.request({
			type: 'terminal.inspect', terminal_id: terminalID,
		}), error => error.code === 'terminal_not_found');
	}
});

test('Manager takeover sees the terminal owner when open reached runtime first', { timeout: 20_000 }, async t => {
	const entered = deferredTest();
	const release = deferredTest();
	const inspectQueued = deferredTest();
	let watchInspect = false;
	let inspectPending;
	const terminalID = 'accepted-before-takeover';
	const harness = await startHarness({
		supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
		onInboundQueueState: state => {
			if (!watchInspect) return;
			inspectPending = state.pendingItems;
			if (inspectPending === 1) inspectQueued.resolve();
		},
		persistTerminal: async (filename, value) => {
			if (value.id === terminalID && value.status === 'starting' && !value.supervisor_pid) {
				entered.resolve();
				await release.promise;
			}
			return atomicJSONForTest(filename, value);
		},
	});
	t.after(() => { release.resolve(); return harness.close(); });

	const oldManager = await connect(harness);
	t.after(() => oldManager.close());
	await oldManager.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 30_000 });
	const open = {
		type: 'terminal.open', terminal_id: terminalID, generation: 1, operation_id: 'accepted-before-claim',
		spec_fingerprint: 'f'.repeat(64), argv: ['/bin/sh', '-i'], cols: 80, rows: 24,
	};
	const pendingOpen = oldManager.request(open).catch(() => null);
	await entered.promise;
	const newManager = await connect(harness);
	t.after(() => newManager.close());
	await newManager.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: Date.now() + 30_000 });
	await oldManager.closed;

	watchInspect = true;
	const inspection = newManager.request({ type: 'terminal.inspect', terminal_id: terminalID }).then(value => ({ value }), error => ({ error }));
	await inspectQueued.promise;
	await new Promise(resolve => setImmediate(resolve));
	assert.equal(inspectPending, 1, 'inspect must wait for the owner already inside the acceptance boundary');
	watchInspect = false;
	release.resolve();

	const result = await inspection;
	assert.ifError(result.error);
	assert.equal(result.value.terminal.id, terminalID);
	assert.equal(result.value.terminal.operation_id, open.operation_id);
	assert.equal(result.value.terminal.spec_fingerprint, open.spec_fingerprint);
	assert.notEqual(result.value.terminal.closed, true);
	await until(async () => (await inspectTerminal(newManager, terminalID)).status === 'running');
	const running = await inspectTerminal(newManager, terminalID);
	const retried = await newManager.request(open);
	assert.equal(retried.terminal.supervisor_pid, running.supervisor_pid);
	await pendingOpen;
});

test('terminal close fence is not observable before commit and a failed writer cannot erase a confirmed retry', { timeout: 20_000 }, async t => {
	const entered = deferredTest(); const release = deferredTest(); let writes = 0;
	const harness = await startHarness({ persistTerminal: async (filename, value) => {
		writes++;
		if (writes === 1) { entered.resolve(); await release.promise; throw new Error('injected tombstone fsync failure'); }
		await atomicJSONForTest(filename, value);
	} });
	t.after(() => harness.close());
	const first = await connect(harness); const retry = await connect(harness); const observer = await connect(harness);
	t.after(() => first.close()); t.after(() => retry.close()); t.after(() => observer.close());
	const terminalID = 'concurrent-close-fence';
	const openOperationID = 'delayed-open-after-close';
	const fingerprint = 'e'.repeat(64);
	const close = operationID => ({
		type: 'terminal.terminate', terminal_id: terminalID, generation: 1,
		operation_id: operationID, close_after_end: true,
		open_operation_id: openOperationID, spec_fingerprint: fingerprint,
		process_profile_id: 'sandbox-user-v1', process_profile_digest: harness.agent.identity.process_profile.digest,
		cols: 80, rows: 24,
	});
	const firstResult = first.request(close('first-close')).then(value => ({ value }), error => ({ error }));
	await entered.promise;
	const inspection = observer.request({ type: 'terminal.inspect', terminal_id: terminalID }).then(value => ({ value }), error => ({ error }));
	const listing = observer.request({ type: 'terminal.list', limit: 50 });
	const retryResult = retry.request(close('retry-close'));
	for (const read of [inspection, listing]) {
		const early = await Promise.race([read, new Promise(resolve => setTimeout(() => resolve({ pending: true }), 200))]);
		assert.equal(early.pending, true);
	}
	release.resolve();
	assert.ok((await firstResult).error);
	const confirmed = await retryResult;
	assert.equal(confirmed.terminal.closed, true);
	assert.equal((await inspection).value.terminal.closed, true);
	assert.equal((await listing).terminals.find(value => value.id === terminalID)?.closed, true);
	assert.equal(JSON.parse(await readFile(join(harness.stateDir, 'terminals', `${terminalID}.json`), 'utf8')).closed, true);
	const marker = join(harness.workspace, 'late-close-fence-payload');
	const late = await retry.request({
		type: 'terminal.open', terminal_id: terminalID, generation: 1, operation_id: openOperationID,
		spec_fingerprint: fingerprint, argv: ['/bin/sh', '-c', `echo launched > ${marker}`],
		working_dir: harness.workspace, cols: 80, rows: 24,
	});
	assert.equal(late.terminal.closed, true);
	await new Promise(resolveWait => setTimeout(resolveWait, 100));
	assert.equal(await readFile(marker, 'utf8').catch(() => ''), '');
});

test('terminal list pages only committed owners from its finite lifecycle barrier', { timeout: 20_000 }, async t => {
	for (const outcome of ['failed', 'committed']) await t.test(outcome, async t => {
		const aEntered = deferredTest(); const aRelease = deferredTest();
		const bEntered = deferredTest(); const bRelease = deferredTest(); const listDispatched = deferredTest();
		let watchList = false;
		const harness = await startHarness({
			onInboundQueueState: state => {
				if (watchList && state.pendingItems) { watchList = false; queueMicrotask(() => listDispatched.resolve()); }
			},
			persistTerminal: async (filename, value) => {
				if (value.id === `list-a-${outcome}`) { aEntered.resolve(); await aRelease.promise; return atomicJSONForTest(filename, value); }
				if (value.id === `list-b-${outcome}`) {
					bEntered.resolve(); await bRelease.promise;
					if (outcome === 'failed') throw new Error('injected second tombstone failure');
				}
				return atomicJSONForTest(filename, value);
			},
		});
		t.after(() => harness.close());
		const first = await connect(harness); const second = await connect(harness); const reader = await connect(harness);
		t.after(() => first.close()); t.after(() => second.close()); t.after(() => reader.close());
		const close = id => ({
			type: 'terminal.terminate', terminal_id: id, generation: 1,
			operation_id: `close-${id}`, close_after_end: true,
			open_operation_id: `open-${id}`, spec_fingerprint: 'f'.repeat(64),
			process_profile_id: 'sandbox-user-v1', process_profile_digest: harness.agent.identity.process_profile.digest,
			cols: 80, rows: 24,
		});
		const firstID = `list-a-${outcome}`; const secondID = `list-b-${outcome}`;
		const closeA = first.request(close(firstID));
		await aEntered.promise;
		watchList = true;
		const listing = reader.request({ type: 'terminal.list', limit: 50 });
		await listDispatched.promise;
		const closeB = second.request(close(secondID)).then(value => ({ value }), error => ({ error }));
		await bEntered.promise;
		aRelease.resolve(); await closeA;
		const page = await Promise.race([listing, new Promise(resolve => setTimeout(() => resolve({ pending: true }), 500))]);
		assert.notEqual(page.pending, true, 'list waited for a tombstone created after its finite barrier');
		assert.equal(page.terminals.some(value => value.id === firstID), true);
		assert.equal(page.terminals.some(value => value.id === secondID), false);
		bRelease.resolve();
		const secondResult = await closeB;
		if (outcome === 'failed') {
			assert.ok(secondResult.error);
			await assert.rejects(reader.request({ type: 'terminal.inspect', terminal_id: secondID }), error => error.code === 'terminal_not_found');
		} else {
			assert.equal(secondResult.value.terminal.closed, true);
			assert.equal((await reader.request({ type: 'terminal.list', limit: 50 })).terminals.some(value => value.id === secondID), true);
		}
	});
});

test('terminal protocol queries are answered by the agent without an attachment', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  assert.equal(harness.agent.identity.contract, CURRENT_CONTRACT_DIGEST);
  assert.equal(harness.agent.identity.vt_profile, 'pandbox.vt.v1');
  assert.equal(harness.agent.identity.capabilities.includes('terminal_protocol_owner_v1'), true);
  assert.equal(harness.agent.identity.capabilities.includes('multi_terminal_v1'), true);
	assert.equal(harness.agent.identity.capabilities.includes('terminal_control_state_v1'), true);
  const marker = join(harness.workspace, 'protocol-replies');
  const probe = `const fs=require('node:fs');process.stdin.setRawMode(true);let data=Buffer.alloc(0);process.stdin.on('data',chunk=>{data=Buffer.concat([data,chunk]);if(data.includes(Buffer.from('\\x1b]11;rgb:0303/0303/0303\\x1b\\\\'))&&data.includes(Buffer.from('\\x1b[1;1R'))){fs.writeFileSync(${JSON.stringify(marker)},data);process.exit(0)}});process.stdout.write('\\x1b]11;?\\x1b\\\\\\x1b[6n')`;
  const client = await connect(harness);
  await client.request({ type: 'terminal.open', terminal_id: 'protocol-probe', generation: 1, operation_id: 'protocol-probe-open', argv: [process.execPath, '-e', probe], cols: 80, rows: 24 });
  client.close();
  const result = await until(() => readFile(marker).catch(() => null));
  assert.equal(Buffer.from(result).includes(Buffer.from('\x1b]11;rgb:0303/0303/0303\x1b\\')), true);
  assert.equal(Buffer.from(result).includes(Buffer.from('\x1b[1;1R')), true);
});

test('bridge credential is mandatory and execution start is idempotent', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const socket = net.createConnection(harness.agent.socketPath);
	socket.on('error', () => {});
	await new Promise((resolveConnect, reject) => { socket.once('connect', resolveConnect); socket.once('error', reject); });
	const rejected = new Promise(resolveClose => socket.once('close', resolveClose));
	socket.resume();
  socket.write(encodeFrame({ type: 'bridge_hello', credential: 'wrong' }));
	await within(rejected, 1_000, 'unauthorized bridge did not close');

  const client = await connect(harness);
  t.after(() => client.close());
  await assert.rejects(client.request({ type: 'execution.list', runtime_incarnation: 'stale-incarnation' }), error => error.code === 'stale_runtime');
  const request = { type: 'execution.start', execution_id: 'same-execution', spec_fingerprint: 'b'.repeat(64), argv: ['/bin/sh', '-c', 'sleep .2'], working_dir: harness.workspace };
  const first = await client.request(request);
  const repeated = await client.request(request);
  assert.equal(repeated.execution.supervisor_pid, first.execution.supervisor_pid);
  await assert.rejects(client.request({ ...request, spec_fingerprint: 'c'.repeat(64) }), error => error.code === 'execution_conflict');
});

test('an accepted execution keeps its process owner when publishing running state fails', { timeout: 10_000 }, async t => {
	let injected = false;
	const fixtureDirectory = await mkdtemp(join(tmpdir(), 'pandbox-accepting-supervisor-'));
	const acceptingSupervisor = join(fixtureDirectory, 'supervisor.mjs');
	await writeFile(acceptingSupervisor, `#!/usr/bin/env node
import net from 'node:net';
import {existsSync} from 'node:fs';
// Match the production supervisor's temp-file + rename contract. A plain
// writeFile lets the agent observe a truncated JSON document and tests a
// state transition that the real supervisor never publishes.
import {atomicJSON} from ${JSON.stringify(pathToFileURL(resolve(packageRoot, 'src/durable-store.mjs')).href)};
const argument=name=>process.argv.find(value=>value.startsWith(name+'=')).slice(name.length+1);
const state=argument('--state'), resource=argument('--resource-id'), socketPath=argument('--spec-socket'), incarnation=argument('--runtime-incarnation');
process.on('SIGTERM',()=>process.exit(0));
const socket=net.createConnection(socketPath);let bytes=Buffer.alloc(0),accepted=false;
socket.on('error',()=>process.exit(2));
socket.on('data',chunk=>{bytes=Buffer.concat([bytes,chunk]);if(accepted||bytes.length<4||bytes.length!==bytes.readUInt32BE(0)+4)return;accepted=true;void (async()=>{const release=state+'.release';let current;const timer=setInterval(()=>{if(existsSync(release)){clearInterval(timer);const ended=new Date().toISOString();void atomicJSON(state,{...current,status:'ended',root_exited:true,exit_code:0,reason:'payload_exited',root_ended_at:ended,output_barrier:true,output_ended_at:ended,output_incomplete:false,ended_at:ended});}},10);current={status:'running',resource_id:resource,runtime_incarnation:incarnation,mode:'execution',supervisor_pid:process.pid,payload_pid:process.pid,started_at:new Date().toISOString()};await atomicJSON(state,current);socket.end('accepted\\n');})().catch(()=>process.exit(3));});
`, { mode: 0o755 });
	t.after(() => rm(fixtureDirectory, { recursive: true, force: true }));
	const harness = await startHarness({
		supervisorPath: acceptingSupervisor,
		persistExecution: async (stateDir, execution) => {
			// Inject at the semantic acceptance boundary. Counting writes made
			// this test depend on unrelated durable projections and occasionally
			// injected into the terminal failure written after process exit.
			if (execution.status === 'running' && !injected) {
				injected = true;
				throw Object.assign(new Error('injected running-state publication failure'), { code: 'EIO' });
			}
			return persistExecutionForTest(stateDir, execution);
		},
	});
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	let failure;
	try {
		await client.request({
			type: 'execution.start', execution_id: 'accepted-persist-error', spec_fingerprint: 'e'.repeat(64),
			argv: ['/bin/sh', '-c', 'sleep .3'], working_dir: harness.workspace,
		});
	} catch (error) {
		failure = error;
	}
	assert.equal(failure?.acceptance, 'accepted');
	assert.equal(failure?.retryable, true);
	const running = (await client.request({ type: 'execution.inspect', execution_id: 'accepted-persist-error' })).execution;
	assert.equal(running.status, 'running');
	assert.ok(running.supervisor_pid > 0);
	await writeFile(join(harness.stateDir, 'supervisors', 'accepted-persist-error.json.release'), 'release');
	const completed = await until(async () => {
		const current = (await client.request({ type: 'execution.inspect', execution_id: 'accepted-persist-error' })).execution;
		return current.status === 'succeeded' && current;
	});
	assert.equal(completed.supervisor_pid, running.supervisor_pid);
});

test('trusted output-barrier control completes the stream when persisting the barrier fails', { timeout: 10_000 }, async t => {
	const fixtureDirectory = await mkdtemp(join(tmpdir(), 'pandbox-output-barrier-supervisor-'));
	const fakeSupervisor = join(fixtureDirectory, 'supervisor.mjs');
	await writeFile(fakeSupervisor, `#!/usr/bin/env node
import net from 'node:net';
import {writeSync} from 'node:fs';
import {existsSync,readFileSync} from 'node:fs';
import {atomicJSON} from ${JSON.stringify(pathToFileURL(resolve(packageRoot, 'src/durable-store.mjs')).href)};
import {encodeFrame} from ${JSON.stringify(pathToFileURL(resolve(packageRoot, 'src/framing.mjs')).href)};
const argument=name=>process.argv.find(value=>value.startsWith(name+'=')).slice(name.length+1);
const statePath=argument('--state'), resource=argument('--resource-id'), socketPath=argument('--spec-socket'), incarnation=argument('--runtime-incarnation');
process.on('SIGTERM',()=>{const state=JSON.parse(readFileSync(statePath));void atomicJSON(statePath,{...state,status:'ended',ended_at:new Date().toISOString()}).then(()=>process.exit(0));});
const socket=net.createConnection(socketPath);let bytes=Buffer.alloc(0),accepted=false,sent=false;
socket.on('error',()=>process.exit(2));
socket.on('data',chunk=>{bytes=Buffer.concat([bytes,chunk]);if(accepted||bytes.length<4||bytes.length!==bytes.readUInt32BE(0)+4)return;accepted=true;void (async()=>{const current={status:'running',resource_id:resource,runtime_incarnation:incarnation,mode:'execution',supervisor_pid:process.pid,payload_pid:process.pid,started_at:new Date().toISOString()};await atomicJSON(statePath,current);socket.end('accepted\\n');setInterval(()=>{},1000);const timer=setInterval(()=>{if(sent||!existsSync(statePath+'.release'))return;sent=true;clearInterval(timer);const ended=new Date().toISOString();const state={...current,status:'retained',root_exited:true,exit_code:0,reason:'payload_exited',root_ended_at:ended,output_barrier:true,output_ended_at:ended,output_incomplete:true,output_failure:'output_barrier_state_write_failed',output_pending_bytes:0};void atomicJSON(statePath,{...state,output_barrier:false,output_incomplete:false,output_failure:''}).then(()=>{writeSync(3,encodeFrame({type:'output_barrier',state}));process.stdout.end();process.stderr.end();});},10);})().catch(()=>process.exit(3));});
`, { mode: 0o755 });
	t.after(() => rm(fixtureDirectory, { recursive: true, force: true }));
	const harness = await startHarness({ supervisorPath: fakeSupervisor });
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'execution.start', execution_id: 'barrier-state-write-failed', spec_fingerprint: 'd'.repeat(64), argv: ['/bin/sh', '-c', 'sleep 60'], working_dir: harness.workspace });
	await writeFile(join(harness.stateDir, 'supervisors', 'barrier-state-write-failed.json.release'), 'release');
	const completed = await until(async () => {
		const current = (await client.request({ type: 'execution.inspect', execution_id: 'barrier-state-write-failed' })).execution;
		return current.output_complete && current;
	});
	assert.equal(completed.status, 'succeeded', JSON.stringify(completed));
	assert.equal(completed.output_incomplete, true);
	assert.equal(completed.output_failure, 'output_barrier_state_write_failed');
	assert.equal(completed.resource_state, 'retained');
	// Negative control: the supervisor is still alive, so neither its close
	// event nor the old empty-group rule could have completed this command.
	assert.ok(await lstat(`/proc/${completed.supervisor_pid}`));
	const durableRoot = JSON.parse(await readFile(join(harness.stateDir, 'supervisors', 'barrier-state-write-failed.json'), 'utf8'));
  assert.equal(durableRoot.root_exited, true);
  assert.equal(durableRoot.output_barrier, false);
});

async function persistExecutionForTest(stateDir, execution) {
	const { process, journal, timer, timed_out, ...record } = execution;
	await mkdir(join(stateDir, 'executions'), { recursive: true, mode: 0o700 });
	return atomicJSONForTest(join(stateDir, 'executions', `${execution.id}.json`), record);
}

test('transport setup failure finalizes accepted resources without a child', { timeout: 10_000 }, async t => {
	for (const mode of ['execution', 'terminal']) {
		await t.test(mode, async () => {
			const harness = await startHarness();
			const client = await connect(harness);
			try {
				await writeFile(join(harness.stateDir, 'launch'), 'blocked');
				const request = mode === 'execution'
					? { type: 'execution.start', execution_id: `transport-${mode}`, spec_fingerprint: 'f'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }
					: { type: 'terminal.open', terminal_id: `transport-${mode}`, operation_id: `open-${mode}`, generation: 1, cols: 80, rows: 24 };
				if (mode === 'execution') {
					await assert.rejects(client.request(request), error => error.acceptance === 'accepted');
				} else {
					const { terminal } = await client.request(request);
					assert.equal(terminal.status, 'ended');
					assert.equal(terminal.end_reason, 'start_failed');
					assert.equal(terminal.start_failure_stage, 'process_spec');
					assert.equal(terminal.supervisor_pid, 0);
				}
				await rm(join(harness.stateDir, 'launch'));
				const repeated = await client.request(request);
				const resource = repeated[mode];
				assert.equal(resource.supervisor_pid, 0);
				assert.equal(mode === 'execution' ? resource.status : resource.status, mode === 'execution' ? 'failed' : 'ended');
				if (mode === 'terminal') {
					assert.equal(resource.end_reason, 'start_failed');
					assert.equal(resource.start_failure_stage, 'process_spec');
				}
				const stopped = await client.request(mode === 'execution'
					? { type: 'execution.cancel', execution_id: resource.id }
					: { type: 'terminal.terminate', terminal_id: resource.id, generation: 1, operation_id: `close-${mode}` });
				assert.equal(stopped[mode].status, resource.status);
			} finally {
				client.close();
				await harness.close();
			}
		});
	}
});

test('acceptance persistence failure rejects startup before creating a process', { timeout: 10_000 }, async t => {
	for (const mode of ['execution', 'terminal']) {
		await t.test(mode, async () => {
			let rejected = false;
			const options = mode === 'execution'
				? { persistExecution: async () => { rejected = true; throw new Error('injected acceptance failure'); } }
				: { persistTerminal: async () => { rejected = true; throw new Error('injected acceptance failure'); } };
			const harness = await startHarness(options);
			const client = await connect(harness);
			try {
				const request = mode === 'execution'
					? { type: 'execution.start', execution_id: `acceptance-${mode}`, spec_fingerprint: '1'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }
					: { type: 'terminal.open', terminal_id: `acceptance-${mode}`, operation_id: `open-${mode}`, generation: 1, cols: 80, rows: 24 };
				await assert.rejects(client.request(request), error => error.acceptance === 'rejected_before_acceptance');
				assert.equal(rejected, true);
				const inspected = await client.request({ type: 'runtime.inspect' });
				if (mode === 'execution') assert.deepEqual(inspected.executions, []);
				else assert.equal(inspected.terminals[0], undefined);
			} finally {
				client.close();
				await harness.close();
			}
		});
	}
});

test('manager generation fences stale bridges and lifecycle admission closes atomically', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const first = await connect(harness);
  const claimed = await first.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
  assert.equal(claimed.generation, 1);
  const closed = await first.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'delete-1' });
  assert.equal(closed.admission_open, false);
  await assert.rejects(first.request({ type: 'execution.start', execution_id: 'blocked', spec_fingerprint: '1'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }), error => error.code === 'admission_closed');
	await assert.rejects(first.request({ type: 'execution.start', admission_operation_id: 'delete-other', execution_id: 'wrong-lifecycle', spec_fingerprint: '2'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }), error => error.code === 'admission_closed');
	await assert.rejects(first.request({ type: 'execution.start', admission_operation_id: 'delete-1', execution_id: '', spec_fingerprint: '3'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }), error => error.code === 'invalid_execution' && error.acceptance === 'rejected_before_acceptance');
  await first.request({ type: 'runtime.open_admission', admission_revision: 2, operation_id: 'delete-1' });

  const second = await connect(harness);
  const firstClosed = first.closed;
  const takeover = await second.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
  assert.equal(takeover.generation, 2);
  await within(firstClosed, 1_000, 'older manager bridge was not revoked');
  const execution = await second.request({ type: 'execution.start', execution_id: 'new-manager', spec_fingerprint: '2'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace });
  assert.equal(execution.execution.id, 'new-manager');
  second.close();
});

test('closed admission replays accepted terminal and execution without a new process', { timeout: 15_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
	const terminalRequest = { type: 'terminal.open', terminal_id: 'accepted-terminal', generation: 1, operation_id: 'accepted-terminal-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 };
	const executionRequest = { type: 'execution.start', execution_id: 'accepted-execution', spec_fingerprint: '7'.repeat(64), argv: ['/bin/sh', '-c', 'sleep 30'], working_dir: harness.workspace };
	const terminal = (await client.request(terminalRequest)).terminal;
	const execution = (await client.request(executionRequest)).execution;
	await client.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'delete-accepted' });
	const repeatedTerminal = (await client.request(terminalRequest)).terminal;
	const repeatedExecution = (await client.request(executionRequest)).execution;
	assert.equal(repeatedTerminal.supervisor_pid, terminal.supervisor_pid);
	assert.equal(repeatedExecution.supervisor_pid, execution.supervisor_pid);
	await assert.rejects(client.request({ ...terminalRequest, terminal_id: 'blocked-terminal', operation_id: 'blocked-terminal-open' }), error => error.code === 'admission_closed' && !error.acceptance);
	await assert.rejects(client.request({ ...executionRequest, execution_id: 'blocked-execution', spec_fingerprint: '8'.repeat(64) }), error => error.code === 'admission_closed' && !error.acceptance);
	await client.request({ type: 'terminal.terminate', terminal_id: terminal.id, generation: terminal.generation });
	await client.request({ type: 'execution.cancel', execution_id: execution.id });
});

test('authenticated read-only inspection remains available between manager leases', { timeout: 10_000 }, async t => {
	const harness = await startHarness(); t.after(() => harness.close());
	const manager = await connect(harness); t.after(() => manager.close());
	await manager.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
	await manager.request({ type: 'execution.start', execution_id: 'inspect-between-leases', spec_fingerprint: 'e'.repeat(64), argv: ['/bin/sh', '-c', 'sleep 30'], working_dir: harness.workspace });
	const observer = await connect(harness); t.after(() => observer.close());
	const inspected = await observer.request({ type: 'execution.inspect', execution_id: 'inspect-between-leases' });
	assert.equal(inspected.execution.status, 'running');
	assert.ok(inspected.execution.supervisor_pid > 0);
	await manager.request({ type: 'execution.cancel', execution_id: 'inspect-between-leases' });
});

test('failed admission publication leaves gate and revision retryable', { timeout: 10_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
	const admissionPath = join(harness.stateDir, 'admission.json');
	await mkdir(admissionPath);
	const request = { type: 'runtime.close_admission', admission_revision: 1, operation_id: 'delete-retry' };
	await assert.rejects(client.request(request));
	await rm(admissionPath, { recursive: true });
	const retried = await client.request(request);
	assert.equal(retried.admission_open, false);
	assert.equal(retried.admission_revision, 1);
	assert.equal(retried.operation_id, 'delete-retry');
	assert.deepEqual(JSON.parse(await readFile(admissionPath, 'utf8')), { open: false, revision: 1, operation_id: 'delete-retry' });
});

test('admission revisions and manager claims have one sequential owner', { timeout: 10_000 }, async t => {
	let releaseOlder;
	let reachedOlder;
	const release = new Promise(resolve => { releaseOlder = resolve; });
	const reached = new Promise(resolve => { reachedOlder = resolve; });
	let held = false;
	const harness = await startHarness({ persistAdmission: async (filename, candidate) => {
		if (candidate.revision === 2 && !held) {
			held = true;
			reachedOlder();
			await release;
		}
		return atomicJSONForTest(filename, candidate);
	} });
	t.after(() => harness.close());
	const first = await connect(harness);
	t.after(() => first.close());
	const authority = { type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 };
	await first.request(authority);
	const second = await connect(harness);
	t.after(() => second.close());
	await second.request(authority);
	await first.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'delete-old' });
	const delayed = first.request({ type: 'runtime.open_admission', admission_revision: 2, operation_id: 'delete-old' });
	await reached;
	first.close(); // Lost response must not let this admitted operation escape ordering.
	const replacement = (async () => {
		await second.request({ type: 'runtime.open_admission', admission_revision: 2, operation_id: 'delete-old' });
		await second.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
		return second.request({ type: 'runtime.close_admission', admission_revision: 3, operation_id: 'delete-new' });
	})();
	releaseOlder();
	await delayed.catch(() => {});
	const newer = await replacement;
	assert.equal(newer.admission_revision, 3);
	const inspected = await second.request({ type: 'runtime.inspect' });
	assert.deepEqual(inspected.admission, { open: false, revision: 3, operation_id: 'delete-new' });
	assert.deepEqual(JSON.parse(await readFile(join(harness.stateDir, 'admission.json'), 'utf8')), inspected.admission);
});

test('ordered admission survives restart and rejects stale reopen', { timeout: 10_000 }, async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-admission-'));
  const stateDir = join(directory, 'state');
  const workspace = join(directory, 'workspace');
  await prepareWorkspace(directory, workspace);
  let agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  let client = await connect({ agent, stateDir });
  await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
  await client.request({ type: 'runtime.close_admission', admission_revision: 4, operation_id: 'delete-current' });
  client.close();
  await agent.close();

  agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  t.after(async () => { await agent.close(); await rm(directory, { recursive: true, force: true }); });
  client = await connect({ agent, stateDir });
  t.after(() => client.close());
  await client.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
  const inspected = await client.request({ type: 'runtime.inspect' });
  assert.deepEqual(inspected.admission, { open: false, revision: 4, operation_id: 'delete-current' });
  await assert.rejects(client.request({ type: 'runtime.open_admission', admission_revision: 3, operation_id: 'delete-old' }), error => error.code === 'stale_admission');
  await assert.rejects(client.request({ type: 'file.write.begin', root: workspace, name: 'blocked', size: 0, mode: 0o600 }), error => error.code === 'admission_closed');
  const reopened = await client.request({ type: 'runtime.open_admission', admission_revision: 5, operation_id: 'delete-current' });
  assert.equal(reopened.admission_open, true);
});

test('close admission reports a file write accepted before the gate and rejects later writes', { timeout: 10_000 }, async t => {
  const harness = await startHarness({ fileHelperPath, trustWorkspaceFiles: true });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
  await client.request({ type: 'file.write.begin', root: harness.workspace, name: 'accepted-before-close', size: 1, mode: 0o600 });

  const closed = await client.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'delete-file-write' });
  assert.equal(closed.admission_open, false);
  assert.equal(closed.active_file_writes, 1);
  await assert.rejects(
    client.request({ type: 'file.write.begin', root: harness.workspace, name: 'racing-after-close', size: 0, mode: 0o600 }),
    error => error.code === 'admission_closed',
  );

  await client.request({ type: 'file.write.chunk', data: Buffer.from('x').toString('base64') });
  await client.request({ type: 'file.write.commit' });
  const inspected = await client.request({ type: 'runtime.inspect' });
  assert.equal(inspected.active_file_writes, 0);
});

test('runtime diagnostics are bounded, sequenced, and metadata-only', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
  const first = await client.request({ type: 'runtime.diagnostics', after_sequence: 0 });
  assert.equal(first.audit.latest_sequence, 1);
  assert.equal(first.audit.events.length, 1);
  assert.equal(first.audit.events[0].action, 'manager_claimed');
  assert.equal(first.audit.events[0].sequence, 1);
  assert.equal(first.metrics.active_jobs, 0);
  assert.equal(first.metrics.queue_bytes >= 0, true);
  const encoded = JSON.stringify(first);
  for (const forbidden of ['credential', 'argv', 'environment', 'keystroke', 'output_data']) {
    assert.equal(encoded.includes(forbidden), false, `diagnostics exposed ${forbidden}`);
  }
  const replay = await client.request({ type: 'runtime.diagnostics', after_sequence: 1 });
  assert.deepEqual(replay.audit.events, []);
  assert.equal(replay.audit.latest_sequence, 1);
  await assert.rejects(client.request({ type: 'runtime.diagnostics', after_sequence: -1 }), error => error.code === 'invalid_cursor');
});

test('runtime diagnostics pages a fixed traversal within the client queue', { timeout: 20_000 }, async t => {
  const harness = await startHarness({ clientQueueBytes: 16 * 1024 });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  let revision = 0;
  for (let index = 0; index < 300; index++) {
    await client.request({ type: 'authority.claim', generation: 1, revision: ++revision, not_after_unix_ms: Date.now() + 50_000 });
  }
  let cursor = 0;
  let through;
  let pages = 0;
  const sequences = [];
  do {
    const response = await client.request({ type: 'runtime.diagnostics', after_sequence: cursor, ...(through === undefined ? {} : { through_sequence: through }) });
    through ??= response.audit.through_sequence;
    assert.equal(response.audit.through_sequence, through);
    sequences.push(...response.audit.events.map(event => event.sequence));
    cursor = response.audit.next_sequence;
    pages++;
    if (pages === 1) await client.request({ type: 'authority.claim', generation: 1, revision: ++revision, not_after_unix_ms: Date.now() + 50_000 });
    if (!response.audit.has_more) break;
  } while (pages < 100);
  assert.ok(pages > 1);
  assert.equal(cursor, through);
  assert.equal(sequences.at(-1), through);
  const later = await client.request({ type: 'runtime.diagnostics', after_sequence: cursor });
  assert.ok(later.audit.events.some(event => event.sequence > through));
});

// An accumulated journal of snapshot parts makes pages byte-bound.
// A page whose unwrapped reply leaves fewer than 83 bytes below the frame
// limit used to overflow once the logical channel wrapped it; the collector
// then asked for the same page again and again without progress.
test('runtime diagnostics on a logical channel advance through a page sized near the frame limit', { timeout: 60_000 }, async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-agent-'));
  let running = null;
  t.after(async () => {
    await running?.close();
    await rm(directory, { recursive: true, force: true, maxRetries: 5, retryDelay: 20 });
  });
  const workspace = join(directory, 'workspace');
  const stateDir = join(directory, 'state');
  await prepareWorkspace(directory, workspace);
  await mkdir(stateDir, { recursive: true });
  const journal = join(stateDir, 'diagnostic-audit.jsonl');
  const total = 400;
  const event = (sequence, pad = 0) => ({
    action: 'diagnostic_snapshot_part', attempt: 0, runtime_incarnation: 'previous-incarnation', resource_type: 'runtime', resource_id: 'previous-incarnation',
    operation_id: '', actor_id: '', attachment_id: '', reason: 'periodic', outcome: 'succeeded', occurred_at: '2026-11-14T10:00:00.000Z', sequence,
    liveness: { authority: 'trusted_runtime', part_index: 0, part_count: 1, snapshot_data: 'A'.repeat(8000 + pad) },
  });
  const writeJournal = pads => writeFile(journal, Array.from({ length: total }, (_, index) => JSON.stringify({
    cursor: index + 1, stream: 'periodic', data: Buffer.from(JSON.stringify(event(index + 1, pads[index + 1] ?? 0))).toString('base64'),
  })).join('\n') + '\n', { mode: 0o600 });
  const start = async () => {
    const agent = await startAgent({ outputOwner: 'owner', outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), claudeContextDirectory: join(directory, 'c'), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
    const client = await connect({ stateDir, agent });
    return { agent, client, async close() { client.close(); await agent.close({ terminate: true }); } };
  };
  const firstPage = { type: 'runtime.diagnostics', after_sequence: 0 };

  // Measure the first page over a physical connection, then grow its last
  // event so the unwrapped reply is MAX_FRAME_BYTES - 40.
  await writeJournal({});
  running = await start();
  const measured = await running.client.request(firstPage);
  await running.close();
  running = null;
  const fitted = measured.audit.events.length;
  assert.ok(fitted > 0 && fitted < 256, 'the first page is bounded by bytes, not by its event limit');
  await writeJournal({ [fitted]: MAX_FRAME_BYTES - 40 - frameByteLength(measured) });

  running = await start();
  const arranged = await running.client.request(firstPage);
  assert.equal(arranged.audit.events.length, fitted);
  const spare = MAX_FRAME_BYTES - frameByteLength(arranged);
  assert.ok(spare > 0 && spare < 83, `the unwrapped first page leaves ${spare} bytes, inside the 83-byte wrapper window`);
  t.diagnostic(`unwrapped first page: ${fitted} events, ${spare} bytes below MAX_FRAME_BYTES`);

  // The channel identity has the length of the Go client's NewRequestID("channel").
  const channel_id = 'channel-' + 'abcdefghijklmnopqrstuvwxyz';
  let cursor = 0;
  let through;
  let pages = 0;
  const sequences = [];
  for (;;) {
    const reply = await running.client.request({ type: 'channel.message', channel_id, payload: { type: 'runtime.diagnostics', after_sequence: cursor, ...(through === undefined ? {} : { through_sequence: through }) } })
      .catch(error => ({ refused: error.code }));
    // A refused page leaves the collector's cursor where it was.
    assert.equal(reply.refused, undefined, `page ${pages + 1} after sequence ${cursor} makes no progress: ${reply.refused}`);
    through ??= reply.audit.through_sequence;
    sequences.push(...reply.audit.events.map(item => item.sequence));
    assert.ok(reply.audit.next_sequence > cursor, `page ${pages + 1} advances the cursor`);
    cursor = reply.audit.next_sequence;
    pages++;
    if (!reply.audit.has_more) break;
    assert.ok(pages < 20);
  }
  assert.equal(cursor, total);
  assert.deepEqual(sequences, Array.from({ length: total }, (_, index) => index + 1));
});

test('a failed logical request is reported to the agent logger with its type and error only', { timeout: 10_000 }, async t => {
  const warnings = [];
  const harness = await startHarness({ logger: { warn: (message, fields) => warnings.push({ message, fields }) } });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  await assert.rejects(
    client.request({ type: 'channel.message', channel_id: 'channel-' + 'abcdefghijklmnopqrstuvwxyz', payload: { type: 'runtime.diagnostics', after_sequence: -1 } }),
    error => error.code === 'invalid_cursor',
  );
  const reported = warnings.filter(entry => entry.message === 'runtime channel operation failed');
  assert.equal(reported.length, 1);
  assert.deepEqual(Object.keys(reported[0].fields).sort(), ['error', 'type']);
  assert.equal(reported[0].fields.type, 'runtime.diagnostics');
  assert.equal(reported[0].fields.error.code, 'invalid_cursor');
});

test('a delayed authority frame cannot revive an expired manager lease', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const notAfter = Date.now() + 150;
  await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: notAfter });
  await assert.rejects(
    client.requestAfter({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: notAfter }, 250),
    error => error.code === 'stale_manager',
  );
  await assert.rejects(client.request({ type: 'runtime.close_admission' }), error => error.code === 'stale_manager');
});

test('the first operation after renewal advances authority without a heartbeat race', { timeout: 10_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const firstNotAfter = Date.now() + 5_000;
	await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: firstNotAfter });
	const renewedNotAfter = Date.now() + 10_000;
	const result = await client.request({
		type: 'runtime.close_admission',
		admission_revision: 1,
		operation_id: 'delete-1',
		manager_generation: 1,
		manager_revision: 2,
		manager_not_after_unix_ms: renewedNotAfter,
	});
	assert.equal(result.admission_open, false);
	const reopened = await client.request({
		type: 'runtime.open_admission',
		admission_revision: 2,
		operation_id: 'delete-1',
		manager_generation: 1,
		manager_revision: 1,
		manager_not_after_unix_ms: firstNotAfter,
	});
	assert.equal(reopened.admission_open, true);
	const claim = await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: firstNotAfter });
	assert.equal(claim.revision, 2);
	assert.equal(Date.parse(claim.valid_until), renewedNotAfter);
});

test('out-of-order bridges retain a live lease without renewing or weakening its fence', { timeout: 10_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const a = await connect(harness);
	t.after(() => a.close());
	// Control monotonic time only: wall-clock stamps remain valid throughout.
	const realNow = performance.now.bind(performance);
	let elapsed = 0;
	t.mock.method(performance, 'now', () => realNow() + elapsed);
	const firstNotAfter = Date.now() + 30_000;
	const renewedNotAfter = Date.now() + 40_000;
	await a.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: firstNotAfter });
	const b = await connect(harness);
	t.after(() => b.close());
	await b.request({ type: 'authority.claim', generation: 2, revision: 2, not_after_unix_ms: renewedNotAfter });
	const closed = await a.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'delete-race' });
	assert.equal(closed.admission_open, false, 'the other bridge renewing must not reject a queued mutation');
	// Neither an old nor a repeated claim may replace the accepted deadline.
	for (const revision of [1, 2]) {
		const claim = await a.request({ type: 'authority.claim', generation: 2, revision, not_after_unix_ms: Date.now() + 50_000 });
		assert.equal(claim.revision, 2);
		assert.equal(Date.parse(claim.valid_until), renewedNotAfter);
	}
	const rejects = async message => assert.rejects(a.request(message), error => error.code === 'stale_manager');
	const operation = { type: 'runtime.open_admission', admission_revision: 2, operation_id: 'delete-race' };
	await rejects({ ...operation, manager_generation: 1 });
	await rejects({ ...operation, manager_not_after_unix_ms: Date.now() - 1 });
	await rejects({ ...operation, manager_not_after_unix_ms: Date.now() + 120_000 });
	elapsed = 41_000;
	await rejects({ ...operation, manager_revision: 1, manager_not_after_unix_ms: Date.now() + 50_000 });
	await rejects({ type: 'authority.claim', generation: 2, revision: 2, not_after_unix_ms: Date.now() + 50_000 });
	// Only a newer renewal may restore authority; it also lets us read the audit.
	await b.request({ type: 'authority.claim', generation: 2, revision: 3, not_after_unix_ms: Date.now() + 50_000 });
	const events = await until(async () => {
		const diagnostics = await b.request({ type: 'runtime.diagnostics', after_sequence: 0 });
		const rejected = diagnostics.audit.events.filter(event => event.action === 'manager_rejected');
		return rejected.length === 5 ? rejected : null;
	});
	assert.deepEqual(events.map(event => event.reason), ['older_generation', 'stamp_expired', 'lease_out_of_bound', 'lease_expired', 'lease_expired']);
	for (const event of events) {
		assert.equal(event.liveness.manager_generation, 2);
		assert.equal(event.liveness.manager_revision, 2, 'audit captures the rejecting authority, not the later renewal');
		assert.equal(event.liveness.remaining_ms > 0, event.reason !== 'lease_expired');
	}
	assert.equal(events[0].liveness.requested_generation, 1);
	assert.equal(events[3].liveness.requested_revision, 1);
	assert.equal(events[4].liveness.requested_revision, 2);
	assert.equal((await b.request({ type: 'runtime.inspect' })).admission.open, false, 'rejected mutations must not run');
});

test('authenticated file operations are bounded by an os.Root scope', { timeout: 10_000 }, async t => {
	const harness = await startHarness({ fileHelperPath, trustWorkspaceFiles: true });
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const contents = Buffer.from('scoped credential');
	await client.request({ type: 'file.write.begin', root: harness.workspace, name: 'credential.json', size: contents.length, mode: 0o600 });
	await client.request({ type: 'file.write.chunk', data: contents.toString('base64') });
	await client.request({ type: 'file.write.commit' });
	const opened = await client.request({ type: 'file.read.begin', root: harness.workspace, name: 'credential.json', limit: 1024 });
	assert.equal(opened.size, contents.length);
	const page = await client.request({ type: 'file.read.page', offset: 0 });
	assert.equal(Buffer.from(page.data, 'base64').toString(), contents.toString());

	const privateDirectory = join(harness.directory, 'private');
	await mkdir(privateDirectory);
	await writeFile(join(privateDirectory, 'runtime.json'), 'private');
	await symlink(privateDirectory, join(harness.workspace, 'escape'));
	await assert.rejects(
		client.request({ type: 'file.read.begin', root: harness.workspace, name: 'escape/runtime.json', limit: 1024 }),
		error => error.code === 'file_operation_failed',
	);
	await assert.rejects(
		client.request({ type: 'file.read.begin', root: harness.workspace, name: 'escape/runtime.json', limit: 1024, read_error_codes: true }),
		error => error.code === 'file_changed',
	);
	await assert.rejects(
		client.request({ type: 'file.read.begin', root: harness.workspace, name: 'credential.json', limit: contents.length - 1, read_error_codes: true }),
		error => error.code === 'file_too_large',
	);
	await client.request({ type: 'file.write.begin', root: harness.workspace, name: 'escape/runtime.json', size: 9, mode: 0o600 });
	let writeFailure;
	try {
		await client.request({ type: 'file.write.chunk', data: Buffer.from('overwrite').toString('base64') });
		await client.request({ type: 'file.write.commit' });
	} catch (error) { writeFailure = error; }
	assert.equal(writeFailure?.code, 'file_operation_failed');
	assert.equal(await readFile(join(privateDirectory, 'runtime.json'), 'utf8'), 'private');
	const reopened = await client.request({ type: 'file.read.begin', root: harness.workspace, name: 'credential.json', limit: 1024 });
	assert.equal(reopened.size, contents.length);
	await client.request({ type: 'file.read.page', offset: 0 });
	// The helper writes as uid 1000. The test process must own the file it
	// changes because the CI container deliberately lacks CAP_FOWNER.
	const revocableName = 'revocable.txt';
	const revocable = join(harness.workspace, revocableName);
	await writeFile(revocable, contents, { mode: 0o644 });
	const readRequest = { type: 'file.read.begin', root: harness.workspace, name: revocableName, limit: 1024 };
	assert.equal((await client.request(readRequest)).size, contents.length);
	await client.request({ type: 'file.read.page', offset: 0 });
	await chmod(revocable, 0);
	await assert.rejects(client.request(readRequest), error => error.code === 'file_operation_failed');
	await assert.rejects(
		client.request({ ...readRequest, read_error_codes: true }),
		error => error.code === 'file_changed',
	);
});

test('file helpers reject special files and cannot outlive their client', { timeout: 10_000 }, async () => {
	const harness = await startHarness({ fileHelperPath, trustWorkspaceFiles: true });
	const client = await connect(harness);
	execFileSync('mkfifo', [join(harness.workspace, 'pipe')]);
	await assert.rejects(
		client.request({ type: 'file.read.begin', root: harness.workspace, name: 'pipe', limit: 1024 }),
		error => error.code === 'file_operation_failed',
	);
	await client.request({ type: 'file.write.begin', root: harness.workspace, name: 'upload', size: 1024 * 1024, mode: 0o600 });
	client.close();
	await Promise.race([
		harness.close(),
		new Promise((_, reject) => setTimeout(() => reject(new Error('agent shutdown waited on a disconnected file helper')), 2_000)),
	]);
});

test('agent shutdown waits for file helper close after an abort error', { timeout: 10_000 }, async () => {
	let releaseClose;
	let observeAbort;
	const aborted = new Promise(resolveAbort => { observeAbort = resolveAbort; });
	const spawnFileHelper = (_path, _args, options) => {
		assert.equal(options.killSignal, 'SIGKILL');
		const child = new EventEmitter();
		child.stdin = new PassThrough();
		child.stdout = new PassThrough();
		child.stderr = new PassThrough();
		child.exitCode = null;
		child.signalCode = null;
		child.kill = () => true;
		options.signal.addEventListener('abort', () => {
			const error = new Error('aborted');
			error.name = 'AbortError';
			child.emit('error', error);
			observeAbort();
		}, { once: true });
		releaseClose = () => {
			child.signalCode = 'SIGKILL';
			child.emit('close', null, 'SIGKILL');
		};
		return child;
	};
	const harness = await startHarness({ fileHelperPath, trustWorkspaceFiles: true, spawnFileHelper });
	const client = await connect(harness);
	await client.request({ type: 'file.write.begin', root: harness.workspace, name: 'upload', size: 1024, mode: 0o600 });
	client.close();
	await client.closed;
	let closed = false;
	const closing = harness.close().then(() => { closed = true; });
	await aborted;
	await new Promise(resolveImmediate => setImmediate(resolveImmediate));
	assert.equal(closed, false, 'shutdown returned after error but before child close');
	releaseClose();
	await closing;
	assert.equal(closed, true);
});

test('a write chunk observes an already failed helper', { timeout: 10_000 }, async t => {
	const harness = await startHarness({ fileHelperPath, trustWorkspaceFiles: true });
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'file.write.begin', root: harness.workspace, name: 'missing-parent/file', size: 1, mode: 0o600 });
	await new Promise(resolveDelay => setTimeout(resolveDelay, 100));
	await assert.rejects(
		client.request({ type: 'file.write.chunk', data: Buffer.from('x').toString('base64') }),
		error => error.code === 'file_operation_failed',
	);
});

test('same browser resumes controller only after a new snapshot is ready', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const first = await connect(harness);
  await first.request({ type: 'terminal.open', terminal_id: 'resume-terminal', generation: 1, operation_id: 'resume-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
  await first.request({ type: 'terminal.attach', terminal_id: 'resume-terminal', generation: 1, attachment_id: 'attachment-old', client_id: 'stable-browser', intent: 'attach' });
  first.close();

  const resumed = await connect(harness);
  t.after(() => resumed.close());
  // Force the disconnect cleanup to win the race. Resume must still recognize
  // the stable browser identity after the old transport attachment is gone.
  await until(async () => (await inspectTerminal(resumed)).controller_id === '');
  await resumed.request({ type: 'terminal.attach', terminal_id: 'resume-terminal', generation: 1, attachment_id: 'attachment-new', client_id: 'stable-browser', intent: 'resume' });
  assert.equal((await inspectTerminal(resumed, 'resume-terminal')).controller_id, 'attachment-new');

  const observer = await connect(harness);
  t.after(() => observer.close());
  await observer.request({ type: 'terminal.attach', terminal_id: 'resume-terminal', generation: 1, attachment_id: 'attachment-observer', client_id: 'stable-browser', intent: 'observe' });
  assert.equal((await inspectTerminal(observer)).controller_id, 'attachment-new');
  await resumed.request({ type: 'terminal.terminate', terminal_id: 'resume-terminal', generation: 1 });
});

test('durable terminal control intents make retries exact and takeovers fenced', { timeout: 20_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const first = await connect(harness);
	const second = await connect(harness);
	t.after(() => first.close());
	t.after(() => second.close());
	await first.request({ type: 'terminal.open', terminal_id: 'control-intents', generation: 1, operation_id: 'control-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	const operation = { type: 'terminal.control.prepare', terminal_id: 'control-intents', generation: 1, operation_id: 'control-acquire', client_id: 'browser-one', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 };
	assert.equal((await first.request(operation)).status, 'prepared');
	assert.equal((await first.request(operation)).status, 'prepared');
	await assert.rejects(first.request({ ...operation, desired_access: 'observe' }), error => error.code === 'operation_conflict');
	await assert.rejects(second.request({ type: 'terminal.attach', terminal_id: 'control-intents', generation: 1, attachment_id: 'wrong-client', client_id: 'browser-two', intent: 'resume', control_operation_id: 'control-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }), error => error.code === 'control_intent_not_found');
	await first.request({ type: 'terminal.attach', terminal_id: 'control-intents', generation: 1, attachment_id: 'first-attachment', client_id: 'browser-one', intent: 'resume', control_operation_id: 'control-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	const controlled = await inspectTerminal(first, 'control-intents');
	assert.equal(controlled.controller_id, 'first-attachment');
	assert.equal(controlled.controller_epoch, 1);
	await assert.rejects(second.request({ type: 'terminal.control.prepare', terminal_id: 'control-intents', generation: 1, operation_id: 'stale-takeover', client_id: 'browser-two', desired_access: 'takeover', expected_controller_epoch: 0 }), error => error.code === 'stale_controller');
	const takeover = { type: 'terminal.control.prepare', terminal_id: 'control-intents', generation: 1, operation_id: 'fresh-takeover', client_id: 'browser-two', desired_access: 'takeover', expected_controller_epoch: controlled.controller_epoch };
	assert.equal((await second.request(takeover)).status, 'prepared');
	await second.request({ type: 'terminal.attach', terminal_id: 'control-intents', generation: 1, attachment_id: 'second-attachment', client_id: 'browser-two', intent: 'resume', control_operation_id: 'fresh-takeover', desired_access: 'takeover', expected_controller_epoch: controlled.controller_epoch });
	const replaced = await inspectTerminal(first, 'control-intents');
	assert.equal(replaced.controller_id, 'second-attachment');
	assert.equal(replaced.controller_epoch, 2);
	for (let index = 0; index < 70; index++) {
		await first.request({ type: 'terminal.control.prepare', terminal_id: 'control-intents', generation: 1, operation_id: `observe-${index}`, client_id: 'observer', desired_access: 'observe', expected_controller_epoch: replaced.controller_epoch });
	}
	const durable = JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'control-intents.json'), 'utf8'));
	assert.equal(Object.keys(durable.control_operations).length, 64);
	await first.request({ type: 'terminal.terminate', terminal_id: 'control-intents', generation: 1 });
	await until(async () => (await inspectTerminal(first, 'control-intents')).status === 'ended');
});

test('a disconnected controller has bounded reconnect priority and expiry does not restart the process', { timeout: 10_000 }, async t => {
	// Fsync and bridge round trips must not consume the policy window under test.
	let clock = Date.now();
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), controlNow: () => clock, controlPolicy: { reconnectGraceMs: 75, transferTimeoutMs: 75 } });
	t.after(() => harness.close());
	const first = await connect(harness);
	const second = await connect(harness);
	t.after(() => first.close());
	t.after(() => second.close());
	await first.request({ type: 'terminal.open', terminal_id: 'bounded-reconnect', generation: 1, operation_id: 'bounded-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await first.request({ type: 'terminal.control.prepare', terminal_id: 'bounded-reconnect', generation: 1, operation_id: 'first-acquire', client_id: 'browser-a', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	await first.request({ type: 'terminal.attach', terminal_id: 'bounded-reconnect', generation: 1, attachment_id: 'attachment-a', client_id: 'browser-a', intent: 'resume', control_operation_id: 'first-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	const before = await inspectTerminal(first, 'bounded-reconnect');
	first.close();
	await until(async () => (await inspectTerminal(second, 'bounded-reconnect')).controller_id === '');
	await second.request({ type: 'terminal.control.prepare', terminal_id: 'bounded-reconnect', generation: 1, operation_id: 'early-acquire', client_id: 'browser-b', desired_access: 'acquire_or_resume', expected_controller_epoch: before.controller_epoch + 1 });
	await second.request({ type: 'terminal.attach', terminal_id: 'bounded-reconnect', generation: 1, attachment_id: 'attachment-b-early', client_id: 'browser-b', intent: 'resume', control_operation_id: 'early-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: before.controller_epoch + 1 });
	assert.equal((await inspectTerminal(second, 'bounded-reconnect')).controller_id, '');
	clock += 100;
	const free = await inspectTerminal(second, 'bounded-reconnect');
	await second.request({ type: 'terminal.control.prepare', terminal_id: 'bounded-reconnect', generation: 1, operation_id: 'late-acquire', client_id: 'browser-b', desired_access: 'acquire_or_resume', expected_controller_epoch: free.controller_epoch });
	await second.request({ type: 'terminal.attach', terminal_id: 'bounded-reconnect', generation: 1, attachment_id: 'attachment-b', client_id: 'browser-b', intent: 'resume', control_operation_id: 'late-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: free.controller_epoch });
	const after = await inspectTerminal(second, 'bounded-reconnect');
	assert.equal(after.controller_id, 'attachment-b');
	assert.equal(after.payload_pid, before.payload_pid);
});

test('concurrent free-terminal acquisitions produce one writer', { timeout: 10_000 }, async t => {
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
	t.after(() => harness.close());
	const manager = await connect(harness); const b = await connect(harness); const c = await connect(harness);
	t.after(() => manager.close()); t.after(() => b.close()); t.after(() => c.close());
	await manager.request({ type: 'terminal.open', terminal_id: 'concurrent-acquire', generation: 1, operation_id: 'concurrent-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	for (const [client, operation] of [['browser-b', 'operation-b'], ['browser-c', 'operation-c']]) {
		await manager.request({ type: 'terminal.control.prepare', terminal_id: 'concurrent-acquire', generation: 1, operation_id: operation, client_id: client, desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	}
	await Promise.all([
		b.request({ type: 'terminal.attach', terminal_id: 'concurrent-acquire', generation: 1, attachment_id: 'attachment-b', client_id: 'browser-b', intent: 'resume', control_operation_id: 'operation-b', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }),
		c.request({ type: 'terminal.attach', terminal_id: 'concurrent-acquire', generation: 1, attachment_id: 'attachment-c', client_id: 'browser-c', intent: 'resume', control_operation_id: 'operation-c', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }),
	]);
	const current = await inspectTerminal(manager, 'concurrent-acquire');
	assert.ok(['attachment-b', 'attachment-c'].includes(current.controller_id));
	const loser = current.controller_id === 'attachment-b' ? { client: c, attachment: 'attachment-c' } : { client: b, attachment: 'attachment-b' };
	await assert.rejects(loser.client.request({ type: 'terminal.input', terminal_id: 'concurrent-acquire', generation: 1, attachment_id: loser.attachment, controller_epoch: current.controller_epoch, data: Buffer.from('rejected').toString('base64') }), error => error.code === 'stale_controller');
});

test('control receipts are published only after durable persistence and stale managers cannot prepare', { timeout: 20_000 }, async t => {
	let failPrepareOnce = true;
	let failGrantOnce = true;
	const harness = await startHarness({ persistTerminal: async (filename, value) => {
		if (failPrepareOnce && value.control_operations?.['durable-prepare']?.status === 'prepared') {
			failPrepareOnce = false;
			throw new Error('injected prepare persistence failure');
		}
		if (failGrantOnce && value.control_operations?.['durable-prepare']?.status === 'granted') {
			failGrantOnce = false;
			throw new Error('injected grant persistence failure');
		}
		return atomicJSONForTest(filename, value);
	} });
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const reader = await connect(harness);
	t.after(() => reader.close());
	await client.request({ type: 'terminal.open', terminal_id: 'durable-control', generation: 1, operation_id: 'durable-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	const prepare = { type: 'terminal.control.prepare', terminal_id: 'durable-control', generation: 1, operation_id: 'durable-prepare', client_id: 'browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 };
	await assert.rejects(client.request(prepare));
	assert.equal((JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'durable-control.json'), 'utf8')).control_operations ?? {})['durable-prepare'], undefined);
	assert.equal((await client.request(prepare)).status, 'prepared');
	await client.request({ type: 'terminal.attach', terminal_id: 'durable-control', generation: 1, attachment_id: 'durable-attachment', client_id: 'browser', intent: 'resume', control_operation_id: 'durable-prepare', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }).catch(() => {});
	assert.equal((await reader.request(prepare)).status, 'prepared');
	assert.equal((await inspectTerminal(reader, 'durable-control')).controller_id, '');
	await reader.request({ type: 'authority.claim', generation: 7, revision: 1, not_after_unix_ms: Date.now() + 30_000 });
	await assert.rejects(reader.request({ ...prepare, operation_id: 'stale-prepare', manager_generation: 1, manager_revision: 1, manager_not_after_unix_ms: Date.now() + 30_000 }), error => error.code === 'stale_manager');
	const disk = JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'durable-control.json'), 'utf8'));
	assert.equal(disk.control_operations['stale-prepare'], undefined);
});

test('controller publication requires a successful durable commit', { timeout: 10_000 }, async t => {
	let failDirect = false;
	const harness = await startHarness({
		supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
		persistTerminal: async (filename, value) => {
			if (failDirect && value.controller_id === 'second-attachment') throw new Error('injected controller fsync failure');
			return atomicJSONForTest(filename, value);
		},
	});
	t.after(() => harness.close());
	const first = await connect(harness);
	const second = await connect(harness);
	t.after(() => first.close());
	t.after(() => second.close());
	await first.request({ type: 'terminal.open', terminal_id: 'durable-controller', generation: 1, operation_id: 'durable-controller-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await first.request({ type: 'terminal.attach', terminal_id: 'durable-controller', generation: 1, attachment_id: 'first-attachment', client_id: 'first-browser', intent: 'attach' });
	await second.request({ type: 'terminal.attach', terminal_id: 'durable-controller', generation: 1, attachment_id: 'second-attachment', client_id: 'second-browser', intent: 'observe' });
	failDirect = true;
	await assert.rejects(takeoverTerminal(second, 'durable-controller', 'second-attachment'));
	assert.equal((await inspectTerminal(first, 'durable-controller')).controller_id, 'first-attachment');
	assert.equal(JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'durable-controller.json'), 'utf8')).controller_id, 'first-attachment');
	failDirect = false;
 await takeoverTerminal(second, 'durable-controller', 'second-attachment');
	await until(async () => (await inspectTerminal(first, 'durable-controller')).controller_id === 'second-attachment');
	assert.equal(JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'durable-controller.json'), 'utf8')).controller_id, 'second-attachment');
});

test('controller detach is not published before fsync and retries without PTY output', { timeout: 10_000 }, async t => {
	let failRelease = true;
	const harness = await startHarness({
		supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
		controlPolicy: { reconnectGraceMs: 2_000, transferTimeoutMs: 2_000 },
		persistTerminal: async (filename, value) => {
			if (failRelease && value.control?.reservation?.client_id === 'release-browser') throw new Error('injected release fsync failure');
			return atomicJSONForTest(filename, value);
		},
	});
	t.after(() => harness.close());
	const manager = await connect(harness);
	const controller = await connect(harness);
	t.after(() => manager.close());
	await manager.request({ type: 'terminal.open', terminal_id: 'release-retry', generation: 1, operation_id: 'release-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await controller.request({ type: 'terminal.attach', terminal_id: 'release-retry', generation: 1, attachment_id: 'release-attachment', client_id: 'release-browser', intent: 'attach' });
	assert.equal((await inspectTerminal(manager, 'release-retry')).controller_id, 'release-attachment');
	await controller.close();
	await new Promise(resolve => setTimeout(resolve, 150));
	assert.equal((await inspectTerminal(manager, 'release-retry')).controller_id, 'release-attachment');
	failRelease = false;
	await until(async () => (await inspectTerminal(manager, 'release-retry')).controller_id === '');
	const durable = JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'release-retry.json'), 'utf8'));
	assert.equal(durable.control.reservation.client_id, 'release-browser');
});

test('failed grant persistence cannot extend the original transfer deadline', { timeout: 10_000 }, async t => {
	const transferTimeoutMs = 50;
	let clock = Date.now();
	let failGrant = true;
	let failureInjected = false;
	const harness = await startHarness({
		supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
		controlNow: () => clock,
		controlPolicy: { reconnectGraceMs: 100, transferTimeoutMs },
		persistTerminal: async (filename, value) => {
			if (failGrant && value.controller_id === 'late-attachment') {
				failureInjected = true;
				throw new Error('injected late grant fsync failure');
			}
			return atomicJSONForTest(filename, value);
		},
	});
	t.after(() => harness.close());
	const first = await connect(harness);
	const late = await connect(harness);
	t.after(() => first.close());
	t.after(() => late.close());
	await first.request({ type: 'terminal.open', terminal_id: 'bounded-grant', generation: 1, operation_id: 'bounded-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await first.request({ type: 'terminal.attach', terminal_id: 'bounded-grant', generation: 1, attachment_id: 'first-attachment', client_id: 'first-browser', intent: 'attach' });
	await late.request({ type: 'terminal.attach', terminal_id: 'bounded-grant', generation: 1, attachment_id: 'late-attachment', client_id: 'late-browser', intent: 'observe' });
	await assert.rejects(takeoverTerminal(late, 'bounded-grant', 'late-attachment'));
	assert.ok(failureInjected);
	clock += transferTimeoutMs + 1;
	failGrant = false;
	// The expiry and retry timers still run on real time.
	await new Promise(resolve => setTimeout(resolve, 150));
	const durable = JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'bounded-grant.json'), 'utf8'));
	assert.equal(durable.controller_id, 'first-attachment');
	assert.equal((await inspectTerminal(first, 'bounded-grant')).controller_id, 'first-attachment');
});

test('authority claim is ordered after an already committing controller grant', { timeout: 20_000 }, async t => {
	const entered = deferredTest();
	const release = deferredTest();
	let blockGrant = true;
	const harness = await startHarness({
		supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
		persistTerminal: async (filename, value) => {
			if (blockGrant && value.control_operations?.['ordered-grant']?.status === 'granted') {
				blockGrant = false;
				entered.resolve();
				await release.promise;
			}
			return atomicJSONForTest(filename, value);
		},
	});
	t.after(() => { release.resolve(); return harness.close(); });
	const oldManager = await connect(harness);
	t.after(() => oldManager.close());
	await oldManager.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 30_000 });
	await oldManager.request({ type: 'terminal.open', terminal_id: 'ordered-controller', generation: 1, operation_id: 'ordered-controller-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await oldManager.request({ type: 'terminal.control.prepare', terminal_id: 'ordered-controller', generation: 1, operation_id: 'ordered-grant', client_id: 'old-browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	const attach = oldManager.request({ type: 'terminal.attach', terminal_id: 'ordered-controller', generation: 1, attachment_id: 'old-attachment', client_id: 'old-browser', intent: 'resume', control_operation_id: 'ordered-grant', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }).catch(() => null);
	await entered.promise;
	const newManager = await connect(harness);
	t.after(() => newManager.close());
	let claimFinished = false;
	const claim = newManager.request({ type: 'authority.claim', generation: 2, revision: 1, not_after_unix_ms: Date.now() + 30_000 }).then(value => { claimFinished = true; return value; });
	await new Promise(resolveWait => setTimeout(resolveWait, 25));
	assert.equal(claimFinished, false);
	release.resolve();
	await attach;
	assert.equal((await claim).generation, 2);
	const durable = JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'ordered-controller.json'), 'utf8'));
	assert.equal(durable.control_operations['ordered-grant'].status, 'granted');
});

test('same-manager lease renewal preserves pending initial, resume, and takeover grants', { timeout: 20_000 }, async t => {
	let pendingSnapshot = null;
	const harness = await startHarness({
		supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
		beforeSnapshotFrame: async frame => {
			if (frame.type === 'terminal.snapshot.end' && pendingSnapshot?.attachmentID === frame.attachmentID) {
				pendingSnapshot.blocked.resolve();
				await pendingSnapshot.release.promise;
			}
		},
	});
	t.after(() => { pendingSnapshot?.release.resolve(); return harness.close(); });
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 30_000 });
	const terminalID = 'renewal-sequence';
	await client.request({ type: 'terminal.open', terminal_id: terminalID, generation: 1, operation_id: 'open-renewal-sequence', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	let browser = 'initial-browser';
	for (const [index, scenario] of ['initial', 'resume', 'takeover'].entries()) {
		await t.test(scenario, async () => {
			const current = await inspectTerminal(client, terminalID);
			if (scenario === 'takeover') browser = 'takeover-browser';
			const desired = scenario === 'takeover' ? 'takeover' : 'acquire_or_resume';
			const operationID = `renewed-${scenario}`;
			const attachmentID = `${scenario}-renewed-attachment`;
			await client.request({ type: 'terminal.control.prepare', terminal_id: terminalID, generation: 1, operation_id: operationID, client_id: browser, desired_access: desired, expected_controller_epoch: current.controller_epoch });
			pendingSnapshot = { attachmentID, blocked: deferredTest(), release: deferredTest() };
			const attach = client.request({ type: 'terminal.attach', terminal_id: terminalID, generation: 1, attachment_id: attachmentID, client_id: browser, intent: 'resume', control_operation_id: operationID, desired_access: desired, expected_controller_epoch: current.controller_epoch });
			await pendingSnapshot.blocked.promise;
			await client.request({ type: 'authority.claim', generation: 1, revision: index + 2, not_after_unix_ms: Date.now() + 30_000 });
			pendingSnapshot.release.resolve();
			await attach;
			const state = await inspectTerminal(client, terminalID);
			assert.equal(state.controller_id, attachmentID);
			const durable = JSON.parse(await readFile(join(harness.stateDir, 'terminals', `${terminalID}.json`), 'utf8'));
			assert.equal(durable.control_operations[operationID].status, 'granted');
		});
	}
});

test('new runtime incarnation reports previously live resources as lost without replay', { timeout: 10_000 }, async t => {
	const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-recovery-'));
	const stateDir = join(directory, 'state');
	const workspace = join(directory, 'workspace');
	await mkdir(join(stateDir, 'executions'), { recursive: true });
	await prepareWorkspace(directory, workspace);
	await mkdir(join(stateDir, 'terminals'), { recursive: true });
	await writeFile(join(stateDir, 'terminals', 'previous-terminal.json'), JSON.stringify({
		id: 'previous-terminal', operation_id: 'previous-terminal-operation', generation: 1,
		spec_fingerprint: 'a'.repeat(64), status: 'running', cols: 80, rows: 24, latest_cursor: 9,
	}));
	await writeFile(join(stateDir, 'executions', 'old-execution.json'), JSON.stringify({ id: 'old-execution', status: 'running', latest_cursor: 3 }));
	const agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
	t.after(async () => { await agent.close(); await rm(directory, { recursive: true, force: true }); });
	const client = await connect({ agent, stateDir });
	t.after(() => client.close());
	const terminalState = await client.request({ type: 'terminal.inspect', terminal_id: 'previous-terminal', generation: 1 });
	const executionState = await client.request({ type: 'execution.inspect', execution_id: 'old-execution' });
	assert.equal(terminalState.terminal.status, 'ended');
	assert.equal(terminalState.terminal.end_reason, 'runtime_lost');
	assert.equal(executionState.execution.status, 'lost');
	assert.equal(executionState.execution.reason, 'runtime_lost');
	assert.equal(executionState.execution.id, 'old-execution');
});

test('initializer recovery restores required-group outcome rather than only its successful root', async t => {
  for (const operationReason of ['payload_exited', 'execution_cancelled', 'runtime_stopped']) await t.test(operationReason, async () => {
    const directory = await mkdtemp(join(tmpdir(), 'pandbox-initializer-recovery-'));
    const stateDir = join(directory, 'state'), workspace = join(directory, 'workspace');
    await prepareWorkspace(directory, workspace);
    await mkdir(join(stateDir, 'executions'), { recursive: true });
    await mkdir(join(stateDir, 'supervisors'), { recursive: true });
    const rootTime = '2026-10-13T00:00:01Z', groupTime = '2026-10-13T00:00:05Z';
    await atomicJSONForTest(join(stateDir, 'executions', 'prepare.json'), {
      id: 'prepare', runtime_incarnation: 'previous-runtime', status: 'running', process_mode: 'initializer',
      output_scope: 'operation', cancel_reason: 'deadline_exceeded', output_complete: true, latest_cursor: 0,
    });
    await atomicJSONForTest(join(stateDir, 'supervisors', 'prepare.json'), {
      resource_id: 'prepare', runtime_incarnation: 'previous-runtime', status: 'ended',
      root_exited: true, exit_code: 0, reason: 'payload_exited', root_ended_at: rootTime,
      operation_reason: operationReason, output_barrier: true, ended_at: groupTime,
    });
    const agent = await startAgent({ outputOwner: 'owner', outputAllocationBytes: 64 * 1024 * 1024,
      skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath,
      installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
    const client = await connect({ agent, stateDir });
    const current = (await client.request({ type: 'execution.inspect', execution_id: 'prepare' })).execution;
    assert.equal(current.exit_code, 0);
    assert.equal(current.resource_state, 'drained');
    assert.equal(current.status, operationReason==='payload_exited'?'succeeded':operationReason==='execution_cancelled'?'failed':'lost');
    if (current.status==='failed') assert.equal(current.reason, 'deadline_exceeded');
    if (current.status!=='lost') assert.equal(current.finished_at, groupTime);
    client.close();
    await agent.close();
    await rm(directory, { recursive: true, force: true });
  });
});

test('recovery preserves committed root outcome but cannot confirm an unfenced retained owner', async t => {
  for (const matching of [true, false]) await t.test(matching ? 'matching root receipt' : 'foreign drain receipt', async () => {
    const directory = await mkdtemp(join(tmpdir(), 'pandbox-retained-owner-recovery-'));
    const stateDir = join(directory, 'state'), workspace = join(directory, 'workspace');
    await prepareWorkspace(directory, workspace);
    await mkdir(join(stateDir, 'executions'), { recursive: true });
    await mkdir(join(stateDir, 'supervisors'), { recursive: true });
    const rootTime = '2026-10-13T00:00:01Z';
    await atomicJSONForTest(join(stateDir, 'executions', 'prior.json'), {
      id: 'prior', runtime_incarnation: 'previous-runtime', status: matching ? 'running' : 'succeeded',
      exit_code: matching ? undefined : 0, spec_fingerprint: 'a'.repeat(64),
      resource_state: 'retained', output_complete: true, latest_cursor: 0,
    });
    await atomicJSONForTest(join(stateDir, 'supervisors', 'prior.json'), {
      resource_id: 'prior', runtime_incarnation: matching ? 'previous-runtime' : 'foreign-runtime',
      supervisor_pid: 9999999, cgroup: 'prior-resource', status: matching ? 'retained' : 'ended',
      root_exited: true, exit_code: 0, reason: 'payload_exited', root_ended_at: rootTime,
      output_barrier: true, ended_at: rootTime,
    });
    const agent = await startAgent({ outputOwner: 'owner', outputAllocationBytes: 64 * 1024 * 1024,
      skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath,
      installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
    const client = await connect({ agent, stateDir });
    const current = (await client.request({ type: 'execution.inspect', execution_id: 'prior' })).execution;
    assert.equal(current.status, 'succeeded');
    assert.equal(current.exit_code, 0);
    if (matching) assert.equal(current.finished_at, rootTime);
    assert.equal(current.resource_state, 'unknown');
    assert.equal(current.resource_owner_lost, true);
    client.close();
    await assert.rejects(agent.close({ terminate: true }), /resource cleanup is unconfirmed/);
    await rm(directory, { recursive: true, force: true });
  });
});

test('agent rejects singleton or incomplete terminal state instead of importing it', async t => {
	const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-current-state-'));
	const stateDir = join(directory, 'state');
	const workspace = join(directory, 'workspace');
	await mkdir(join(stateDir, 'terminals'), { recursive: true });
	await prepareWorkspace(directory, workspace);
	await writeFile(join(stateDir, 'terminals', 'incomplete.json'), JSON.stringify({ id: 'incomplete', generation: 1, status: 'running' }));
	t.after(() => rm(directory, { recursive: true, force: true }));
	await assert.rejects(
		startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' }),
		/invalid terminal state/,
	);
});

test('agent shutdown waits for supervisor cleanup before returning', { timeout: 10_000 }, async () => {
  const harness = await startHarness();
  const client = await connect(harness);
  await client.request({
    type: 'execution.start', execution_id: 'shutdown-execution', spec_fingerprint: 'd'.repeat(64),
    argv: ['/bin/sh', '-c', 'sleep 30'], working_dir: harness.workspace,
  });
  client.close();
  await harness.close();
});

test('resource cgroups own rapid detached forks and preserve neighboring work', { timeout: 40_000 }, async t => {
  if (!await requireWritableTestCgroup(t)) return;
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const chain = join(harness.workspace, 'fork-chain.cjs');
  await writeFile(chain, `const {spawn}=require('node:child_process');const fs=require('node:fs');const n=Number(process.argv[2]);const marker=process.argv[3];const release=process.argv[4];if(n===0){const timer=setInterval(()=>{if(fs.existsSync(release)){clearInterval(timer);fs.writeFileSync(marker,'late')}},10)}else{const child=spawn(process.execPath,[__filename,String(n-1),marker,release],{detached:true,stdio:'ignore'});child.unref()}`);

  const terminalMarker = join(harness.workspace, 'terminal-descendant-survived');
  const neighborMarker = join(harness.workspace, 'neighbor-survived');
  await client.request({ type: 'execution.start', execution_id: 'neighbor-execution', spec_fingerprint: '8'.repeat(64), argv: ['/bin/sh', '-c', `sleep .4; echo yes > ${neighborMarker}`], working_dir: harness.workspace });
  await client.request({ type: 'terminal.open', terminal_id: 'fork-terminal', generation: 1, operation_id: 'fork-terminal-open', argv: [process.execPath, chain, '50', terminalMarker], cols: 80, rows: 24 });
  await until(async () => (await inspectTerminal(client)).status === 'ended');
  await new Promise(resolveWait => setTimeout(resolveWait, 600));
  await assert.rejects(readFile(terminalMarker));
  assert.equal((await readFile(neighborMarker, 'utf8')).trim(), 'yes');

  const executionMarker = join(harness.workspace, 'execution-descendant-finished');
  const releaseDescendant = join(harness.workspace, 'release-execution-descendant');
  await client.request({ type: 'execution.start', execution_id: 'fork-execution', spec_fingerprint: '9'.repeat(64), argv: [process.execPath, chain, '50', executionMarker, releaseDescendant], working_dir: harness.workspace });
  const completed = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'fork-execution' })).execution;
    return execution.status === 'succeeded' && execution.output_complete && execution;
  }, 30_000);
  assert.equal(completed.exit_code, 0);
  assert.equal(completed.resource_state, 'retained');
  await assert.rejects(readFile(executionMarker));
  await writeFile(releaseDescendant, 'release');
  await until(() => readFile(executionMarker, 'utf8').then(value => value === 'late').catch(() => false), 10_000);
  assert.equal((await readFile(executionMarker, 'utf8')).trim(), 'late');
});

test('initializer timeout stops descendants after a successful root exit without declaring preparation ready', { timeout: 15000 }, async t => {
  if (!await requireWritableTestCgroup(t)) return;
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const marker = join(harness.workspace, 'initializer-child.ready');
  const script = `(trap '' TERM; echo ready > ${marker}; while :; do sleep .01; done) & while [ ! -f ${marker} ]; do sleep .01; done; exit 0`;
  await client.request({ type: 'execution.start', execution_id: 'initializer-after-root', spec_fingerprint: 'f'.repeat(64),
    argv: ['/bin/sh', '-c', script], working_dir: harness.workspace, process_mode: 'initializer', timeout_seconds: 1 });
  const ended = await until(async () => {
    const current = (await client.request({ type: 'execution.inspect', execution_id: 'initializer-after-root' })).execution;
    assert.notEqual(current.status, 'succeeded');
    return current.status === 'failed' && current.output_complete && current;
  }, 10000);
  assert.equal(ended.exit_code, 0);
  assert.equal(ended.reason, 'deadline_exceeded');
  assert.equal(ended.resource_state, 'drained');
  const receipt = JSON.parse(await readFile(join(harness.stateDir, 'supervisors', ended.id+'.json'), 'utf8'));
  assert.equal(receipt.reason, 'payload_exited');
  assert.equal(receipt.operation_reason, 'deadline_exceeded');
  assert.equal(ended.finished_at, receipt.ended_at);
});

test('initializer cancellation drains descendants when its root receipt cannot be persisted', { timeout: 15000 }, async t => {
  if (!await requireWritableTestCgroup(t)) return;
  const failedReceipt = deferredTest();
  const harness = await startHarness({ logger: { warn(message) {
    if (message === 'execution supervisor receipt uncommitted') failedReceipt.resolve();
  } } });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const childFile = join(harness.workspace, 'receipt-failure-child.pid');
  const release = join(harness.workspace, 'receipt-failure-root.release');
  const response = await client.request({ type: 'execution.start', execution_id: 'initializer-receipt-failure',
    spec_fingerprint: 'a'.repeat(64), process_mode: 'initializer', working_dir: harness.workspace,
    argv: ['/bin/sh', '-c', `sleep 300 & echo $! > ${childFile}; while [ ! -f ${release} ]; do sleep .01; done; exit 7`] });
  const childPID = Number(await until(() => readFile(childFile, 'utf8').catch(() => false)));
  assert.ok(Number.isInteger(childPID) && childPID > 1);
  const receiptFile = join(harness.stateDir, 'supervisors', 'initializer-receipt-failure.json');
  await mkdir(receiptFile+'.tmp'); // Fail actual fsync/rename preparation after acceptance.
  await writeFile(release, 'release');
  await within(failedReceipt.promise, 3000, 'root receipt failure was not observed');
  assert.ok(await lstat(`/proc/${childPID}`));
  await client.request({ type: 'execution.cancel', execution_id: response.execution.id });
  const ended = await until(async () => {
    const current = (await client.request({ type: 'execution.inspect', execution_id: response.execution.id })).execution;
    assert.notEqual(current.status, 'succeeded');
    return ['lost', 'failed', 'canceled'].includes(current.status) && current.output_complete && current;
  }, 5000);
  assert.ok(ended.exit_code === undefined || ended.exit_code === null, 'an uncommitted root result must not become public evidence');
  assert.equal(ended.resource_state, 'drained', 'confirmed kernel cleanup must be separate from the missing root result');
  await until(() => lstat(`/proc/${childPID}`).then(() => false, () => true), 3000);
  const receipt = JSON.parse(await readFile(receiptFile, 'utf8'));
  assert.equal(receipt.root_exited, false, 'the old accepted receipt remains truthful');
});

test('production supervisor cancellation survives a full control pipe and failed root receipt', { timeout: 15000 }, async t => {
  if (!await requireWritableTestCgroup(t)) return;
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-control-stall-'));
  const workspace = join(directory, 'workspace');
  await prepareWorkspace(directory, workspace);
  const stateDir = join(directory, 'state');
  const stateFile = join(stateDir, 'owner.json');
  const childFile = join(workspace, 'child.pid');
  const release = join(workspace, 'root.release');
  const fifo = join(directory, 'control.fifo');
  execFileSync('mkfifo', ['-m', '600', fifo]);
  const controlFD = openSync(fifo, constants.O_RDWR | constants.O_NONBLOCK);
  for (;;) {
    try { writeSync(controlFD, Buffer.alloc(4096)); }
    catch (error) { if (error.code === 'EAGAIN') break; throw error; }
  }
  const resourceID = 'control-stall-owner';
  const profile = await loadProcessProfile('', testProcessProfile());
  const spec = buildProcessSpec(profile, { mode: 'initializer', resourceID, operationFingerprint: 'b'.repeat(64),
    argv: ['/bin/sh', '-c', `sleep 300 & echo $! > ${childFile}; while [ ! -f ${release} ]; do sleep .01; done; exit 7`], cwd: workspace });
  const transfer = await createProcessSpecTransfer(stateDir, spec);
  const supervisor = spawn(supervisorPath, ['--mode', 'initializer', '--resource-id', resourceID,
    '--runtime-incarnation', 'control-stall-test', '--state', stateFile, '--spec-socket', transfer.socketPath],
    { stdio: ['ignore', 'ignore', 'ignore', controlFD] });
  const exited = once(supervisor, 'exit');
  let accepted;
  t.after(async () => {
    await transfer.cleanup();
    closeSync(controlFD);
    if (supervisor.exitCode === null && supervisor.signalCode === null) {
      if (accepted?.resource_id === resourceID) {
        await writeFile(join('/sys/fs/cgroup', accepted.cgroup.replace(/^\/+/, ''), 'cgroup.kill'), '1').catch(() => {});
      }
      supervisor.kill('SIGKILL');
      await exited;
    }
    await rm(directory, { recursive: true, force: true });
  });
  await transfer.delivered;
  accepted = await until(() => readFile(stateFile, 'utf8').then(JSON.parse).catch(() => false), 3000);
  const childPID = Number(await until(() => readFile(childFile, 'utf8').catch(() => false), 3000));
  assert.ok(Number.isInteger(childPID) && childPID > 1);
  await mkdir(stateFile+'.tmp');
  await writeFile(release, 'release');
  await until(() => lstat(`/proc/${accepted.payload_pid}`).then(() => false, () => true), 3000);
  assert.ok(await lstat(`/proc/${childPID}`));
  supervisor.kill('SIGUSR1');
  const [code, signal] = await within(exited, 5000, 'a full control pipe prevented supervisor cancellation');
  assert.equal(signal, null);
  assert.equal(code, 125, 'receipt failure must not report successful completion');
  await until(() => lstat(`/proc/${childPID}`).then(() => false, () => true), 3000);
  const durable = JSON.parse(await readFile(stateFile, 'utf8'));
  assert.equal(durable.root_exited, false);
  assert.equal(durable.exit_code, undefined);
});

test('root completion releases execution capacity while its background HTTP server remains owned', { timeout: 20_000 }, async t => {
	if (!await requireWritableTestCgroup(t)) return;
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const serverFile = join(harness.workspace, 'root-completion-http-server.mjs');
	const readyFile = join(harness.workspace, 'root-completion-http-server.port');
	await writeFile(serverFile, `import http from 'node:http'; import {writeFileSync} from 'node:fs';
const server=http.createServer((_request,response)=>response.end('background-ok'));
server.listen(0,'127.0.0.1',()=>{writeFileSync(process.argv[2],String(server.address().port));});
setInterval(()=>{},1000);
`);
	const quote = value => `'${value.replaceAll("'", "'\\''")}'`;
	const root = [
		`${quote(process.execPath)} ${quote(serverFile)} ${quote(readyFile)} >/dev/null 2>&1 &`,
		`while [ ! -s ${quote(readyFile)} ]; do sleep .01; done`,
		'exit 0',
	].join('\n');
	const startedAt = performance.now();
	await client.request({ type: 'execution.start', execution_id: 'root-completion-http', spec_fingerprint: '1'.repeat(64), argv: ['/bin/sh', '-c', root], working_dir: harness.workspace });
	let latestExecution;
	let completed;
	try {
		completed = await until(async () => {
			latestExecution = (await client.request({ type: 'execution.inspect', execution_id: 'root-completion-http' })).execution;
			return latestExecution.status === 'succeeded' && latestExecution.output_complete && latestExecution;
		}, 10_000);
	} catch (error) {
		const stateFile = await readFile(join(harness.stateDir, 'supervisors', 'root-completion-http.json'), 'utf8').catch(() => 'unavailable');
		throw new Error(`${error.message}; execution=${JSON.stringify(latestExecution)}; supervisor=${stateFile}`);
	}
	assert.ok(performance.now() - startedAt < 10_000, 'execution did not complete within the root-completion bound');
	assert.equal(completed.exit_code, 0);
	assert.ok(completed.finished_at);
	assert.equal(completed.resource_state, 'retained');
	// Negative control: the supervisor is still alive, so neither its close
	// event nor the old empty-group rule could have completed this command.
	assert.ok(await lstat(`/proc/${completed.supervisor_pid}`));
	const port = Number(await readFile(readyFile, 'utf8'));
	const readServer = async () => {
		const response = await fetch(`http://127.0.0.1:${port}`, { signal: AbortSignal.timeout(1_000) });
		return response.text();
	};
	assert.equal(await readServer(), 'background-ok');
	await client.request({ type: 'execution.start', execution_id: 'root-completion-next', spec_fingerprint: '2'.repeat(64), argv: ['/bin/sh', '-c', 'printf next-turn'], working_dir: harness.workspace });
	const nextCompleted = await until(async () => {
		const value = (await client.request({ type: 'execution.inspect', execution_id: 'root-completion-next' })).execution;
		return value.status === 'succeeded' && value.output_complete && value;
	}, 10_000);
	assert.equal(nextCompleted.exit_code, 0);
	assert.equal(await readServer(), 'background-ok');
});

test('a signaled root keeps its immutable failure while a descendant remains owned', { timeout: 15_000 }, async t => {
	if (!await requireWritableTestCgroup(t)) return;
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const childFile = join(harness.workspace, 'signaled-root-child.cjs');
	const readyFile = join(harness.workspace, 'signaled-root-child.ready');
	const releaseFile = join(harness.workspace, 'signaled-root-child.release');
	const finishedFile = join(harness.workspace, 'signaled-root-child.finished');
	await writeFile(childFile, `const fs=require('node:fs');
if(process.argv[2]==='child'){fs.writeFileSync(process.argv[3],'ready');const timer=setInterval(()=>{if(fs.existsSync(process.argv[4])){clearInterval(timer);fs.writeFileSync(process.argv[5],'finished')}},10)}
else{const {spawn}=require('node:child_process');const child=spawn(process.execPath,[__filename,'child',process.argv[2],process.argv[3],process.argv[4]],{detached:true,stdio:'ignore'});child.unref();const timer=setInterval(()=>{if(fs.existsSync(process.argv[2])){clearInterval(timer);process.kill(process.pid,'SIGTERM')}},10)}
`);
	await client.request({ type: 'execution.start', execution_id: 'signaled-root', spec_fingerprint: '5'.repeat(64), argv: [process.execPath, childFile, readyFile, releaseFile, finishedFile], working_dir: harness.workspace });
	const failed = await until(async () => {
		const value = (await client.request({ type: 'execution.inspect', execution_id: 'signaled-root' })).execution;
		return value.status === 'failed' && value.output_complete && value;
	}, 10_000);
	assert.equal(failed.exit_code, -1);
	assert.ok(failed.signal);
	assert.equal(failed.resource_state, 'retained');
	await assert.rejects(readFile(finishedFile));
	const repeated = (await client.request({ type: 'execution.inspect', execution_id: 'signaled-root' })).execution;
	assert.equal(repeated.status, 'failed');
	assert.equal(repeated.signal, failed.signal);
	await writeFile(releaseFile, 'release');
	await until(async () => {
		const execution = (await client.request({ type: 'execution.inspect', execution_id: 'signaled-root' })).execution;
		return execution.resource_state === 'drained' && execution;
	}, 10_000);
	assert.equal((await readFile(finishedFile, 'utf8')).trim(), 'finished');
});

test('inherited stdout and stderr have one finite root-completion cursor', { timeout: 20_000 }, async t => {
	if (!await requireWritableTestCgroup(t)) return;
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const writerFile = join(harness.workspace, 'root-completion-output-writer.mjs');
	const readyFile = join(harness.workspace, 'root-completion-output-ready');
	const progressFile = join(harness.workspace, 'root-completion-output-progress');
	await writeFile(writerFile, `import {writeFileSync} from 'node:fs';
let count=0; writeFileSync(process.argv[2],'ready'); writeFileSync(process.argv[3],'0');
setInterval(()=>{count++;process.stdout.write('background-stdout-'+count+'\\n');process.stderr.write('background-stderr-'+count+'\\n');writeFileSync(process.argv[3],String(count));},5);
`);
	const quote = value => `'${value.replaceAll("'", "'\\''")}'`;
	const root = [
		`${quote(process.execPath)} ${quote(writerFile)} ${quote(readyFile)} ${quote(progressFile)} &`,
		`while [ ! -s ${quote(readyFile)} ]; do sleep .01; done`,
		`printf 'root-final-marker\\n'; printf 'root-final-error\\n' >&2`,
		'exit 0',
	].join('\n');
	await client.request({ type: 'execution.start', execution_id: 'root-output-barrier', spec_fingerprint: '3'.repeat(64), argv: ['/bin/sh', '-c', root], working_dir: harness.workspace });
	let latestExecution;
	let completed;
	try {
		completed = await until(async () => {
			latestExecution = (await client.request({ type: 'execution.inspect', execution_id: 'root-output-barrier' })).execution;
			return latestExecution.status === 'succeeded' && latestExecution.output_complete && latestExecution;
		}, 10_000);
	} catch (error) {
		const stateFile = await readFile(join(harness.stateDir, 'supervisors', 'root-output-barrier.json'), 'utf8').catch(() => 'unavailable');
		throw new Error(`${error.message}; execution=${JSON.stringify(latestExecution)}; supervisor=${stateFile}`);
	}
	assert.equal(completed.resource_state, 'retained');
	// Negative control: the supervisor is still alive, so neither its close
	// event nor the old empty-group rule could have completed this command.
	assert.ok(await lstat(`/proc/${completed.supervisor_pid}`));
	const boundaryCursor = completed.latest_cursor;
	const progressAtBarrier = Number(await readFile(progressFile, 'utf8'));
	await until(async () => Number(await readFile(progressFile, 'utf8')) > progressAtBarrier, 2_000);
	const afterBackgroundWrites = (await client.request({ type: 'execution.inspect', execution_id: 'root-output-barrier' })).execution;
	assert.equal(afterBackgroundWrites.latest_cursor, boundaryCursor, 'retained output extended the completed execution journal');
	const replay = await client.request({ type: 'execution.subscribe', execution_id: 'root-output-barrier', after_cursor: 0 });
	const output = replay.output.chunks.map(chunk => Buffer.from(chunk.data, 'base64').toString()).join('');
	assert.equal(output.match(/root-final-marker/g)?.length, 1, 'root stdout marker was not delivered exactly once');
	assert.equal(output.match(/root-final-error/g)?.length, 1, 'root stderr marker was not delivered exactly once');
	await client.request({ type: 'execution.start', execution_id: 'root-output-next', spec_fingerprint: '4'.repeat(64), argv: ['/bin/sh', '-c', 'printf next-turn-marker'], working_dir: harness.workspace });
	await until(async () => {
		const execution = (await client.request({ type: 'execution.inspect', execution_id: 'root-output-next' })).execution;
		return execution.status === 'succeeded' && execution.output_complete;
	}, 10_000);
	const priorReplay = await client.request({ type: 'execution.subscribe', execution_id: 'root-output-barrier', after_cursor: 0 });
	const priorOutput = priorReplay.output.chunks.map(chunk => Buffer.from(chunk.data, 'base64').toString()).join('');
	assert.equal(priorOutput.includes('next-turn-marker'), false, 'later execution output leaked into the completed journal');
});

test('accepted execution cancellation converges before, after and around root exit', { timeout: 20_000 }, async t => {
	if (!await requireWritableTestCgroup(t)) return;
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());

  await client.request({ type: 'execution.start', execution_id: 'cancel-running', spec_fingerprint: '4'.repeat(64), argv: ['/bin/sh', '-c', 'sleep 30'], working_dir: harness.workspace });
  assert.equal((await client.request({ type: 'execution.cancel', execution_id: 'cancel-running' })).execution.status, 'canceling');
  const canceled = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'cancel-running' })).execution;
    return execution.status === 'canceled' && execution;
  });
	assert.equal(canceled.reason, 'user_requested');
  assert.equal((await client.request({ type: 'execution.cancel', execution_id: 'cancel-running' })).execution.status, 'canceled');

  const childMarker = join(harness.workspace, 'cancel-after-root-child');
	await client.request({ type: 'execution.start', execution_id: 'cancel-after-root', spec_fingerprint: '5'.repeat(64), argv: ['/bin/sh', '-c', `(sleep 2; echo bad > ${childMarker}) & exit 0`], working_dir: harness.workspace });
	await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'cancel-after-root' })).execution.status === 'succeeded');
	assert.equal((await client.request({ type: 'execution.cancel', execution_id: 'cancel-after-root' })).execution.status, 'succeeded');
	await new Promise(resolveWait => setTimeout(resolveWait, 2_100));
	assert.equal((await readFile(childMarker, 'utf8')).trim(), 'bad');

  await client.request({ type: 'execution.start', execution_id: 'cancel-finished', spec_fingerprint: '6'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace });
  await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'cancel-finished' })).execution.status === 'succeeded');
  assert.equal((await client.request({ type: 'execution.cancel', execution_id: 'cancel-finished' })).execution.status, 'succeeded');
});

test('an explicit release stops what a finished root left running', { timeout: 20_000 }, async t => {
	if (!await requireWritableTestCgroup(t)) return;
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());

  // The root exits at once and leaves a long-lived child; the release must
  // stop that exact process. A zombie has already been stopped.
  const pidFile = join(harness.workspace, 'release-retained-child.pid');
  const running = async pid => {
    const stat = await readFile(`/proc/${pid}/stat`, 'utf8').catch(error => { if (error.code === 'ENOENT') return ''; throw error; });
    return stat !== '' && !/^[ZX]$/.test(stat.slice(stat.lastIndexOf(')') + 2, stat.lastIndexOf(')') + 3));
  };
  await client.request({ type: 'execution.start', execution_id: 'release-retained', spec_fingerprint: '7'.repeat(64), argv: ['/bin/sh', '-c', `sleep 30 & echo $! > ${pidFile}; exit 0`], working_dir: harness.workspace });
  await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'release-retained' })).execution;
    return execution.status === 'succeeded' && execution.resource_state === 'retained';
  }, 10_000);
  const child = Number((await readFile(pidFile, 'utf8')).trim());
  assert.ok(child > 0 && await running(child), 'the finished root left its child running');
  const released = await client.request({ type: 'execution.cancel', execution_id: 'release-retained', release_resources: true });
  assert.equal(released.execution.status, 'succeeded', 'a release does not reopen the finished execution');
  const drained = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'release-retained' })).execution;
    return execution.resource_state === 'drained' && execution;
  }, 10_000);
  assert.equal(drained.status, 'succeeded');
  assert.equal(await running(child), false, 'the retained child was stopped');
});

test('concurrent terminal attach is serialized and keeps the agent alive', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  await owner.request({ type: 'terminal.open', terminal_id: 'attach-terminal', generation: 1, operation_id: 'attach-open', argv: ['/bin/sh', '-c', 'sleep 5'], cols: 80, rows: 24 });
  await Promise.all([
    owner.request({ type: 'terminal.attach', terminal_id: 'attach-terminal', generation: 1, attachment_id: 'owner-attachment', client_id: 'owner-client', intent: 'attach' }),
    viewer.request({ type: 'terminal.attach', terminal_id: 'attach-terminal', generation: 1, attachment_id: 'viewer-attachment', client_id: 'viewer-client', intent: 'attach' }),
  ]);
  assert.equal((await inspectTerminal(owner)).id, 'attach-terminal');
});

test('one attachment admits only one snapshot transfer and bounded duplicate acknowledgements', { timeout: 15_000 }, async t => {
  let releaseSnapshot;
  let snapshotEntered;
  let blocked = true;
  const entered = new Promise(resolve => { snapshotEntered = resolve; });
  const released = new Promise(resolve => { releaseSnapshot = resolve; });
  const harness = await startHarness({
    beforeSnapshotFrame: async frame => {
      if (!blocked || frame.clientID !== 'flood-client' || frame.type !== 'terminal.snapshot.begin') return;
      blocked = false;
      snapshotEntered();
      await released;
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  await owner.request({ type: 'terminal.open', terminal_id: 'snapshot-admission', generation: 1, operation_id: 'snapshot-admission-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
  const attach = { type: 'terminal.attach', terminal_id: 'snapshot-admission', generation: 1, attachment_id: 'flood-attachment', client_id: 'flood-client', intent: 'resume' };
  const admitted = viewer.request(attach);
  await entered;
  const duplicates = await Promise.allSettled(Array.from({ length: 100 }, () => viewer.request(attach)));
  assert.ok(duplicates.every(result => result.status === 'rejected' && result.reason.code === 'snapshot_in_progress' && result.reason.retryable));
  releaseSnapshot();
  assert.equal((await admitted).attached, true);
  await owner.request({ type: 'terminal.terminate', terminal_id: 'snapshot-admission', generation: 1 });
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
});

test('controller changes only after snapshot readiness and survives failed replacement', { timeout: 15_000 }, async t => {
  let releaseSnapshot;
  let snapshotEntered;
  let blocked = true;
  const entered = new Promise(resolve => { snapshotEntered = resolve; });
  const released = new Promise(resolve => { releaseSnapshot = resolve; });
  const harness = await startHarness({
    beforeSnapshotFrame: async frame => {
      if (!blocked || frame.clientID !== 'slow-client' || frame.type !== 'terminal.snapshot.begin') return;
      blocked = false;
      snapshotEntered();
      await released;
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const slow = await connect(harness);
  const ready = await connect(harness);
  t.after(() => owner.close());
  t.after(() => ready.close());
  await owner.request({ type: 'terminal.open', terminal_id: 'controller-ready', generation: 1, operation_id: 'controller-ready-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
  await owner.request({ type: 'terminal.attach', terminal_id: 'controller-ready', generation: 1, attachment_id: 'owner-ready', client_id: 'owner-client', intent: 'attach' });
  const ownerState = (await inspectTerminal(owner));
  const slowAttach = slow.request({ type: 'terminal.attach', terminal_id: 'controller-ready', generation: 1, attachment_id: 'slow-ready', client_id: 'slow-client', intent: 'attach' });
  await entered;
  assert.equal((await inspectTerminal(owner)).controller_id, 'owner-ready');
  assert.equal((await owner.request({ type: 'terminal.input', terminal_id: 'controller-ready', generation: 1, attachment_id: 'owner-ready', controller_epoch: ownerState.controller_epoch, data: Buffer.from('still-owner').toString('base64') })).accepted, true);
  slow.close();
  releaseSnapshot();
  await slowAttach.catch(() => {});
  await until(async () => (await inspectTerminal(owner)).controller_id === 'owner-ready');

  await ready.request({ type: 'terminal.attach', terminal_id: 'controller-ready', generation: 1, attachment_id: 'ready-replacement', client_id: 'ready-client', intent: 'attach' });
  const replacement = (await inspectTerminal(owner));
  assert.equal(replacement.controller_id, 'ready-replacement');
  assert.equal(replacement.controller_epoch, ownerState.controller_epoch + 1);
  await owner.request({ type: 'terminal.terminate', terminal_id: 'controller-ready', generation: 1 });
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
});

test('recovery after an old snapshot is sent requires a replacement before controller readiness', { timeout: 20_000 }, async t => {
  let releaseOldPlan;
  let oldPlanSent;
  let holdOldPlan = true;
  const oldPlanBlocked = new Promise(resolve => { oldPlanSent = resolve; });
  const oldPlanReleased = new Promise(resolve => { releaseOldPlan = resolve; });
  const harness = await startHarness({
    parserReplayBytes: 1024,
    afterSnapshotPlan: async plan => {
      if (!holdOldPlan || plan.clientID !== 'recovery-client' || plan.cursor !== 0) return;
      holdOldPlan = false;
      oldPlanSent();
      await oldPlanReleased;
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  const pauseTrigger = join(harness.workspace, 'recovery-pause');
  const resumeTrigger = join(harness.workspace, 'recovery-resume');
  const code = `const fs=require('node:fs');process.stdin.setRawMode(true);process.stdin.resume();let paused=false;const timer=setInterval(()=>{if(!paused&&fs.existsSync(${JSON.stringify(pauseTrigger)})){paused=true;process.stdout.write('\\x1b]0;'+'x'.repeat(4096))}if(paused&&fs.existsSync(${JSON.stringify(resumeTrigger)})){clearInterval(timer);process.stdout.write('\\x07RECOVERED')}},10);process.stdout.write('READY')`;
  await owner.request({ type: 'terminal.open', terminal_id: 'recovery-ready', generation: 1, operation_id: 'recovery-ready-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
  await owner.request({ type: 'terminal.attach', terminal_id: 'recovery-ready', generation: 1, attachment_id: 'recovery-owner', client_id: 'owner-client', intent: 'attach' });
  const initial = (await inspectTerminal(owner));
  const input = data => owner.request({ type: 'terminal.input', terminal_id: 'recovery-ready', generation: 1, attachment_id: 'recovery-owner', controller_epoch: initial.controller_epoch, data: Buffer.from(data).toString('base64') });
  await writeFile(pauseTrigger, 'pause');
  await until(async () => (await inspectTerminal(owner)).display_state === 'paused');
  const attaching = viewer.request({ type: 'terminal.attach', terminal_id: 'recovery-ready', generation: 1, attachment_id: 'recovery-viewer', client_id: 'recovery-client', intent: 'attach' });
  await oldPlanBlocked;
  await writeFile(resumeTrigger, 'resume');
  await until(async () => (await inspectTerminal(owner)).display_state === 'live');
  assert.equal((await input('z')).accepted, true);
  assert.equal((await inspectTerminal(owner)).controller_id, 'recovery-owner');
  releaseOldPlan();
  await attaching;
  const current = (await inspectTerminal(owner));
  assert.equal(current.controller_id, 'recovery-viewer');
  assert.ok(viewer.messages.filter(message => message.type === 'terminal.snapshot.begin').length >= 2);
  assert.ok((await renderLatestTerminal(viewer.messages)).some(line => line.includes('RECOVERED')));
  await owner.request({ type: 'terminal.terminate', terminal_id: 'recovery-ready', generation: 1 });
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
});

test('replacement capture and cursor commit share the terminal owner', { timeout: 20_000 }, async t => {
  let releaseOldBegin;
  let oldBeginEntered;
  let releaseTailCommit;
  let tailCommitEntered;
  let holdOldBegin = true;
  let holdTailCommit = true;
  const oldBeginBlocked = new Promise(resolve => { oldBeginEntered = resolve; });
  const oldBeginReleased = new Promise(resolve => { releaseOldBegin = resolve; });
  const tailCommitBlocked = new Promise(resolve => { tailCommitEntered = resolve; });
  const tailCommitReleased = new Promise(resolve => { releaseTailCommit = resolve; });
  const harness = await startHarness({
    parserReplayBytes: 1024,
    beforeSnapshotFrame: async frame => {
      if (!holdOldBegin || frame.clientID !== 'cursor-client' || frame.type !== 'terminal.snapshot.begin') return;
      holdOldBegin = false;
      oldBeginEntered();
      await oldBeginReleased;
    },
    beforeTerminalCursorCommit: async transition => {
      if (!holdTailCommit || !transition.data.includes(Buffer.from('TAIL'))) return;
      holdTailCommit = false;
      tailCommitEntered();
      await tailCommitReleased;
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  const pauseTrigger = join(harness.workspace, 'cursor-pause');
  const resumeTrigger = join(harness.workspace, 'cursor-resume');
  const code = `const fs=require('node:fs');process.stdin.setRawMode(true);process.stdin.resume();process.stdin.on('data',value=>{if(value.includes(116))process.stdout.write('TAIL')});let paused=false;const timer=setInterval(()=>{if(!paused&&fs.existsSync(${JSON.stringify(pauseTrigger)})){paused=true;process.stdout.write('\\x1b]0;'+'x'.repeat(4096))}if(paused&&fs.existsSync(${JSON.stringify(resumeTrigger)})){clearInterval(timer);process.stdout.write('\\x07RECOVERED')}},10);process.stdout.write('READY')`;
  await owner.request({ type: 'terminal.open', terminal_id: 'cursor-boundary', generation: 1, operation_id: 'cursor-boundary-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
  await owner.request({ type: 'terminal.attach', terminal_id: 'cursor-boundary', generation: 1, attachment_id: 'cursor-owner', client_id: 'owner-client', intent: 'attach' });
  const initial = (await inspectTerminal(owner));
  const input = data => owner.request({ type: 'terminal.input', terminal_id: 'cursor-boundary', generation: 1, attachment_id: 'cursor-owner', controller_epoch: initial.controller_epoch, data: Buffer.from(data).toString('base64') });
  await writeFile(pauseTrigger, 'pause');
  await until(async () => (await inspectTerminal(owner)).display_state === 'paused');
  const attaching = viewer.request({ type: 'terminal.attach', terminal_id: 'cursor-boundary', generation: 1, attachment_id: 'cursor-viewer', client_id: 'cursor-client', intent: 'resume' });
  await oldBeginBlocked;
  await writeFile(resumeTrigger, 'resume');
  await until(async () => (await inspectTerminal(owner)).display_state === 'live');
  await input('t');
  await tailCommitBlocked;
  releaseOldBegin();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(viewer.messages.filter(message => message.type === 'terminal.snapshot.begin').length, 0);
  releaseTailCommit();
  await attaching;
  const lines = await renderLatestTerminal(viewer.messages);
  assert.ok(lines.some(line => line.includes('READYRECOVEREDTAIL')));
  assert.ok(lines.every(line => !line.includes('TAILTAIL')));
  const tailFrames = viewer.messages.filter(message => message.data && Buffer.from(message.data, 'base64').includes(Buffer.from('TAIL')));
  assert.equal(tailFrames.length, 1);
  await owner.request({ type: 'terminal.terminate', terminal_id: 'cursor-boundary', generation: 1 });
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
});

test('inspect and list cross finite barriers while terminal and execution keep printing', { timeout: 20_000 }, async t => {
  const harness = await startHarness({ workQueueBytes: 128 * 1024 });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const printer = `const chunk='x'.repeat(16384);function write(){while(process.stdout.write(chunk)){}process.stdout.once('drain',write)}write()`;
  await client.request({ type: 'terminal.open', terminal_id: 'busy-inspect', generation: 1, operation_id: 'busy-inspect-open', argv: [process.execPath, '-e', printer], cols: 80, rows: 24 });
  const inspected = await within(client.request({ type: 'runtime.inspect' }), 2_000, 'inspect waited for continuous terminal output to become idle');
  assert.equal(inspected.terminals[0].status, 'running');
  await within(client.request({ type: 'terminal.terminate', terminal_id: 'busy-inspect', generation: 1 }), 2_000, 'terminate was blocked behind inspect');
  await until(async () => (await inspectTerminal(client)).status === 'ended');

  await client.request({ type: 'execution.start', execution_id: 'busy-list', spec_fingerprint: '9'.repeat(64), argv: [process.execPath, '-e', printer], working_dir: harness.workspace });
  const listed = await within(client.request({ type: 'execution.list' }), 2_000, 'list waited for continuous execution output to become idle');
  assert.ok(listed.executions.some(execution => execution.id === 'busy-list'));
  await within(client.request({ type: 'execution.cancel', execution_id: 'busy-list' }), 2_000, 'cancel was blocked behind list');
  await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'busy-list' })).execution.status === 'canceled');
});

test('execution spawn failures and fast exits are isolated and terminal', { timeout: 10_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  await client.request({ type: 'execution.start', execution_id: 'missing-cwd', spec_fingerprint: 'e'.repeat(64), argv: ['/bin/true'], working_dir: join(harness.workspace, 'missing') });
  const failed = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'missing-cwd' })).execution;
    return execution.status === 'failed' && execution;
  });
  assert.equal(failed.reason, 'spawn_failed');
  await client.request({ type: 'execution.start', execution_id: 'fast-exit', spec_fingerprint: 'f'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace });
  const succeeded = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'fast-exit' })).execution;
    return execution.status === 'succeeded' && execution;
  });
  assert.equal(succeeded.exit_code, 0);
});

// Admission tests use the existing supervisor boundary fixture; native API
// acceptance separately executes real payloads and verifies their resource drain.
test('direct runtime default permits control work beside four waiting executions', { timeout: 15000 }, async t => {
  const prior = process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS;
  delete process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS;
  t.after(() => { if (prior === undefined) delete process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS; else process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS = prior; });
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  for (let index = 0; index < 4; index++) {
    await client.request({ type: 'execution.start', execution_id: 'waiting-'+index, spec_fingerprint: 'a'.repeat(64), argv: ['/bin/sleep', '60'], working_dir: harness.workspace });
  }
  await client.request({ type: 'execution.start', execution_id: 'control', spec_fingerprint: 'b'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace });
  await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'control' })).execution.status === 'running');
  await client.request({ type: 'execution.cancel', execution_id: 'control' });
  await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'control' })).execution.resource_state === 'drained');
  for (let index = 0; index < 4; index++) assert.equal((await client.request({ type: 'execution.inspect', execution_id: 'waiting-'+index })).execution.status, 'running');
});

test('execution.cancel records the manager cause and refuses unknown causes', { timeout: 15000 }, async t => {
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  for (const [id, reason, expected] of [['idle-stop', 'pair_idle', 'pair_idle'], ['odd-stop', 'because', 'user_requested'], ['plain-stop', undefined, 'user_requested']]) {
    await client.request({ type: 'execution.start', execution_id: id, spec_fingerprint: 'd'.repeat(64), argv: ['/bin/sleep', '60'], working_dir: harness.workspace });
    await until(async () => (await client.request({ type: 'execution.inspect', execution_id: id })).execution.status === 'running');
    await client.request({ type: 'execution.cancel', execution_id: id, ...(reason ? { reason } : {}) });
    const ended = await until(async () => {
      const execution = (await client.request({ type: 'execution.inspect', execution_id: id })).execution;
      return execution.status === 'canceled' && execution;
    });
    assert.equal(ended.reason, expected);
    const requested = await until(async () => {
      const response = await client.request({ type: 'runtime.diagnostics', after_sequence: 0 });
      return response.audit.events.find(event => event.action === 'execution_cancel_requested' && event.resource_id === id);
    }, 3000);
    assert.equal(requested.reason, expected);
  }
});

test('direct runtime keeps an explicit execution-limit override', { timeout: 10000 }, async t => {
  const prior = process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS;
  process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS = '1';
  t.after(() => { if (prior === undefined) delete process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS; else process.env.PANDBOX_RUNTIME_MAX_EXECUTIONS = prior; });
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  await client.request({ type: 'execution.start', execution_id: 'waiting', spec_fingerprint: 'c'.repeat(64), argv: ['/bin/sleep', '60'], working_dir: harness.workspace });
  await assert.rejects(client.request({ type: 'execution.start', execution_id: 'control', spec_fingerprint: 'd'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }), error => error.code === 'capacity_exhausted' && error.acceptance === 'rejected_before_acceptance');
});

test('retained owner capacity rejects excess work explicitly and recovers after successive drains', { timeout: 10000 }, async t => {
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), maxExecutions: 1, maxResourceOwners: 1 });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  for (let turn=0; turn<3; turn++) {
    const id = 'bounded-owner-'+turn, drain = join(harness.workspace, id+'.drain');
    await client.request({ type: 'execution.start', execution_id: id, spec_fingerprint: 'd'.repeat(64),
      argv: ['fixture-fast-retained-root', drain], working_dir: harness.workspace });
    await until(async () => (await client.request({ type: 'execution.inspect', execution_id: id })).execution.output_complete);
    const metrics = (await client.request({ type: 'runtime.diagnostics', after_sequence: 0 })).metrics;
    assert.equal(metrics.active_jobs, 0);
    assert.equal(metrics.owned_execution_supervisors, 1);
    assert.equal(metrics.retained_resource_owners, 1);
    await assert.rejects(client.request({ type: 'execution.start', execution_id: 'excess-'+turn,
      spec_fingerprint: 'e'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }),
      error => error.code === 'resource_capacity_exhausted' && error.acceptance === 'rejected_before_acceptance');
    // Canceling a completed command preserves its retained resource owner.
    assert.equal((await client.request({ type: 'execution.cancel', execution_id: id })).execution.status, 'succeeded');
    await writeFile(drain, 'release fixture owner');
    await until(async () => (await client.request({ type: 'execution.inspect', execution_id: id })).execution.resource_state === 'drained');
    await until(async () => (await client.request({ type: 'runtime.diagnostics', after_sequence: 0 })).metrics.owned_execution_supervisors === 0);
    assert.equal((await client.request({ type: 'execution.inspect', execution_id: id })).execution.status, 'succeeded');
  }
});

test('drained execution keeps its admission owner until child close is finalized', { timeout: 10000 }, async t => {
  const childClosed = deferredTest(), releaseClose = deferredTest();
  let firstChild;
  const harness = await startHarness({
    supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), maxExecutions: 1, maxResourceOwners: 1,
    spawnSupervisor(path, args, options) {
      const child = spawn(process.execPath, [path, ...args], options);
      if (firstChild) return child;
      firstChild = child;
      const emit = child.emit;
      // Hold only delivery of the real child's close event. Its durable ended
      // receipt, streams and actual OS exit remain observable by production code.
      child.emit = function (event, ...values) {
        if (event !== 'close') return emit.call(this, event, ...values);
        child.emit = emit;
        childClosed.resolve();
        void releaseClose.promise.then(() => emit.call(child, event, ...values));
        return true;
      };
      return child;
    },
  });
  t.after(async () => { releaseClose.resolve(); await harness.close(); });
  const client = await connect(harness);
  t.after(() => client.close());
  await client.request({ type: 'execution.start', execution_id: 'closing-owner', spec_fingerprint: 'c'.repeat(64),
    argv: ['/bin/sleep', '60'], working_dir: harness.workspace });
  await client.request({ type: 'execution.cancel', execution_id: 'closing-owner' });
  await within(childClosed.promise, 5000, 'real supervisor did not close');
  assert.equal(firstChild.exitCode, 0, 'the OS child has already exited');
  const receipt = JSON.parse(await readFile(join(harness.stateDir, 'supervisors', 'closing-owner.json'), 'utf8'));
  assert.equal(receipt.status, 'ended');
  assert.equal(receipt.root_exited, true);
  const drained = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'closing-owner' })).execution;
    return execution.resource_state === 'drained' && execution.output_complete && execution;
  });
  assert.equal(drained.status, 'canceled');
  const beforeRelease = (await client.request({ type: 'runtime.diagnostics', after_sequence: 0 })).metrics;
  assert.equal(beforeRelease.active_jobs, 0);
  assert.equal(beforeRelease.retained_resource_owners, 0);
  assert.equal(beforeRelease.owned_execution_supervisors, 1);
  const next = { type: 'execution.start', execution_id: 'replacement-owner', spec_fingerprint: 'd'.repeat(64),
    argv: ['/bin/sleep', '60'], working_dir: harness.workspace };
  // Negative control: ended + drained + output complete cannot release the
  // agent's owner reservation before the asynchronous close path finishes.
  await assert.rejects(client.request(next), error => error.code === 'resource_capacity_exhausted'
    && error.acceptance === 'rejected_before_acceptance' && error.message === 'Sandbox process-owner capacity is exhausted');
  await assert.rejects(client.request({ type: 'execution.inspect', execution_id: next.execution_id }),
    error => error.code === 'execution_not_found');
  releaseClose.resolve();
  await until(async () => (await client.request({ type: 'runtime.diagnostics', after_sequence: 0 })).metrics.owned_execution_supervisors === 0);
  assert.equal((await client.request(next)).execution.status, 'running');
});

test('concurrent traced starts share the execution and terminal owner reservation', { timeout: 15000 }, async t => {
  const traceDirectory = await mkdtemp(join(tmpdir(), 'pandbox-admission-traces-'));
  t.after(() => rm(traceDirectory, { recursive: true, force: true }));
  for (const [otherKind, maxResourceOwners, errorCode] of [
    ['execution', 1, 'resource_capacity_exhausted'],
    ['execution', 2, 'capacity_exhausted'],
    ['terminal', 1, 'resource_capacity_exhausted'],
    ['terminal-first', 1, 'resource_capacity_exhausted'],
  ]) {
    await t.test(otherKind + ': ' + errorCode, async t => {
      const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
        providerTraceDir: traceDirectory, maxResourceOwners, maxExecutions: 1 });
      t.after(() => harness.close());
      const first = await connect(harness), second = await connect(harness);
      t.after(() => first.close()); t.after(() => second.close());
      const execution = id => ({ type: 'execution.start', execution_id: id, spec_fingerprint: 'a'.repeat(64),
        argv: ['/bin/sleep', '60'], working_dir: harness.workspace,
        environment: { CODEX_ROLLOUT_TRACE_ROOT: 'pandbox-managed' } });
      const other = otherKind === 'execution' ? execution('traced-second') : {
        type: 'terminal.open', terminal_id: 'competing-terminal', generation: 1,
        operation_id: 'open-competing', argv: ['/bin/sleep', '60'], cols: 80, rows: 24,
        ...(otherKind === 'terminal-first' ? { launch_kind: 'codex' } : {}),
      };
      const starts = otherKind === 'terminal-first' ? [other, execution('traced-first')] : [execution('traced-first'), other];
      const outcomes = await Promise.allSettled([
        first.request(starts[0]), second.request(starts[1]),
      ]);
      assert.equal(outcomes.filter(result => result.status === 'fulfilled').length, 1,
        'trace setup must not admit a second process owner');
      const rejected = outcomes.find(result => result.status === 'rejected').reason;
      assert.equal(rejected.code, errorCode);
      assert.equal(rejected.acceptance, 'rejected_before_acceptance');
    });
  }
});

test('failed trace setup releases its unaccepted owner for an exact retry', { timeout: 10000 }, async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-trace-rejection-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const traceRoot = join(directory, 'blocked');
  await writeFile(traceRoot, 'not a directory');
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
    providerTraceDir: traceRoot, maxResourceOwners: 1, maxExecutions: 1 });
  t.after(() => harness.close());
  const client = await connect(harness); t.after(() => client.close());
  const request = { type: 'execution.start', execution_id: 'retry-trace-setup', spec_fingerprint: 'c'.repeat(64),
    argv: ['/bin/sleep', '60'], working_dir: harness.workspace,
    environment: { CODEX_ROLLOUT_TRACE_ROOT: 'pandbox-managed' } };
  await assert.rejects(client.request(request), error => error.acceptance === 'rejected_before_acceptance');
  assert.deepEqual((await client.request({ type: 'execution.list' })).executions, []);
  await rm(traceRoot);
  const accepted = await client.request(request);
  assert.equal(accepted.execution.status, 'running');
  assert.equal((await client.request(request)).execution.id, accepted.execution.id);
  assert.equal((await client.request({ type: 'execution.list' })).executions.length, 1);
});

test('production audit failure retains the original incident snapshot through drain', { timeout: 10000 }, async t => {
  const failedAudit = deferredTest();
  let captures = 0;
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'),
    logger: { warn(message, fields) {
      if (message === 'persist runtime audit event' &&
          ['diagnostic_snapshot_part', 'diagnostic_collection_failed'].includes(fields.action)) failedAudit.resolve();
    } },
    executionDiagnostics: { tickMillis: 20, snapshot: async options => ({ groups: [], processes: [],
      marker: options?.inventory !== undefined ? 'periodic' : 'original-incident-' + (++captures) }) },
  });
  t.after(() => harness.close());
  const client = await connect(harness); t.after(() => client.close());
  await client.request({ type: 'execution.start', execution_id: 'audit-null-contract',
    spec_fingerprint: 'b'.repeat(64), argv: ['/bin/sleep', '60'], working_dir: harness.workspace });
  const journalPath = join(harness.stateDir, 'diagnostic-audit.jsonl');
  await rm(journalPath, { force: true });
  await mkdir(journalPath); // Actual journal I/O failure: recordAudit resolves null.
  await client.request({ type: 'execution.cancel', execution_id: 'audit-null-contract' });
  await within(failedAudit.promise, 3000, 'production audit failure was not observed');
  await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'audit-null-contract' })).execution.resource_state === 'drained');
  await rmdir(journalPath);
  const parts = await until(async () => {
    const response = await client.request({ type: 'runtime.diagnostics', after_sequence: 0 });
    const parts = response.audit.events.filter(event => event.action === 'diagnostic_snapshot_part' && event.reason === 'stop_requested');
    return parts.length && parts;
  }, 3000);
  const raw = Buffer.concat(parts.sort((a, b) => a.liveness.part_index - b.liveness.part_index)
    .map(event => Buffer.from(event.liveness.snapshot_data, 'base64')));
  assert.equal(JSON.parse(raw).marker, 'original-incident-1');
});

test('a retained root receipt that precedes acceptance polling does not time out or stop its owner', { timeout: 10000 }, async t => {
  // The fake writes only retained state before acknowledging acceptance. Use
  // the production startup budget: Node launch/fsync latency is not the oracle.
  const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const started = await client.request({ type: 'execution.start', execution_id: 'fast-retained-root', spec_fingerprint: 'e'.repeat(64),
    argv: ['fixture-fast-retained-root'], working_dir: harness.workspace });
  assert.ok(['running', 'succeeded'].includes(started.execution.status), JSON.stringify(started.execution));
  const completed = await until(async () => {
    const current = (await client.request({ type: 'execution.inspect', execution_id: 'fast-retained-root' })).execution;
    return current.status === 'succeeded' && current.output_complete && current;
  });
  assert.equal(completed.resource_state, 'retained');
  const receipt = JSON.parse(await readFile(join(harness.stateDir, 'supervisors', completed.id+'.json'), 'utf8'));
  assert.equal(receipt.status, 'retained');
  assert.equal(completed.finished_at, receipt.root_ended_at);
  assert.ok(await lstat(`/proc/${completed.supervisor_pid}`));
});

test('startup timeout stops its supervisor before publishing a terminal failure', { timeout: 20_000 }, async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-agent-late-start-'));
  const stateDir = join(directory, 'state');
  const workspace = join(directory, 'workspace');
  await mkdir(stateDir);
  await mkdir(workspace);
  const release = join(directory, 'release');
  const effect = join(directory, 'effect');
  const delayedSupervisor = join(directory, 'delayed-supervisor.mjs');
  await writeFile(delayedSupervisor, `#!/usr/bin/env node
import net from 'node:net'; import { access, writeFile } from 'node:fs/promises';
const socketPath = process.argv.find(value => value.startsWith('--spec-socket=')).split('=')[1];
const socket = net.createConnection(socketPath); socket.on('data', () => {}); socket.on('error', () => process.exit(1));
setInterval(async () => { try { await access(${JSON.stringify(release)}); } catch { return; } await writeFile(${JSON.stringify(effect)}, 'late'); }, 10);
`);
  await chmod(delayedSupervisor, 0o755);
  const agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath: delayedSupervisor, supervisorAcceptanceTimeout: 100, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  t.after(async () => { await agent.close({ terminate: true }); await rm(directory, { recursive: true, force: true }); });
  const client = await connect({ agent, stateDir });
  t.after(() => client.close());
  const response = await client.request({ type: 'execution.start', execution_id: 'late-start', spec_fingerprint: 'a'.repeat(64), argv: ['/bin/true'], working_dir: workspace });
  assert.equal(response.execution.status, 'failed');
  assert.equal(response.execution.resource_state, 'drained');
  assert.throws(() => process.kill(response.execution.supervisor_pid, 0));
  await writeFile(release, 'go');
  await new Promise(resolveWait => setTimeout(resolveWait, 100));
  await assert.rejects(readFile(effect));
});

test('execution replay is paginated below the frame limit', { timeout: 20_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  await client.request({ type: 'execution.start', execution_id: 'large-output', spec_fingerprint: '1'.repeat(64), argv: [process.execPath, '-e', 'process.stdout.write("x".repeat(1200 * 1024))'], working_dir: harness.workspace });
  const completed = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'large-output' })).execution;
    return ['succeeded', 'failed'].includes(execution.status) && execution.output_complete && execution;
  }, 15_000);
  assert.equal(completed.status, 'succeeded');
  let cursor = 0;
  let bytes = 0;
  let pages = 0;
  for (;;) {
    const page = (await client.request({ type: 'execution.subscribe', execution_id: 'large-output', after_cursor: cursor })).output;
    pages++;
    for (const chunk of page.chunks) bytes += Buffer.from(chunk.data, 'base64').length;
    cursor = page.next_cursor;
    if (!page.has_more) break;
  }
  assert.equal(bytes, 1200 * 1024);
  assert.ok(pages > 1);
});

test('aggregate execution replay stays within its configured byte budget', { timeout: 20_000 }, async t => {
  const harness = await startHarness({ outputAllocationBytes: SEGMENT_CHARGE + 2 * JOURNAL_CHARGE });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  for (const [index, id] of ['budget-oldest', 'budget-newest'].entries()) {
    await client.request({
      type: 'execution.start', execution_id: id, spec_fingerprint: String(index + 1).repeat(64),
      argv: [process.execPath, '-e', `process.stdout.write('x'.repeat(60*1024))`], working_dir: harness.workspace,
    });
    await until(async () => {
      const execution = (await client.request({ type: 'execution.inspect', execution_id: id })).execution;
      return execution.status === 'succeeded' && execution.output_complete;
    });
  }
  const oldest = (await client.request({ type: 'execution.subscribe', execution_id: 'budget-oldest', after_cursor: 0 })).output;
  const newest = (await client.request({ type: 'execution.subscribe', execution_id: 'budget-newest', after_cursor: 0 })).output;
  assert.equal(oldest.truncated, true);
  assert.equal(oldest.chunks.length, 0);
  assert.ok(newest.chunks.length > 0);
  const diagnostics = await client.request({ type: 'runtime.diagnostics', after_sequence: 0 });
  assert.equal(diagnostics.metrics.output_truncations_total >= 1, true);
  assert.equal(diagnostics.metrics.journal_bytes <= SEGMENT_CHARGE + 2 * JOURNAL_CHARGE, true);
  assert.equal(diagnostics.metrics.queue_bytes >= 0, true);
});

test('segment reclamation cannot remove concurrent output from its victim', { timeout: 20_000 }, async t => {
  let enteredRename;
  let releaseRename;
  let blockOnce = true;
  const renameEntered = new Promise(resolve => { enteredRename = resolve; });
  const renameReleased = new Promise(resolve => { releaseRename = resolve; });
  const harness = await startHarness({
    outputAllocationBytes: SEGMENT_CHARGE + 2 * JOURNAL_CHARGE,
    outputStorageHooks: {
      beforeRemove: async () => {
        if (!blockOnce) return;
        blockOnce = false;
        enteredRename();
        await renameReleased;
      },
    },
  });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const trigger = join(harness.workspace, 'journal-race-trigger');
  const oldCode = `const fs=require('node:fs');process.stdout.write('a'.repeat(60*1024));const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(trigger)})){clearInterval(timer);process.stdout.write('must-survive');process.exit(0)}},10)`;
  await client.request({ type: 'execution.start', execution_id: 'race-oldest', spec_fingerprint: '7'.repeat(64), argv: [process.execPath, '-e', oldCode], working_dir: harness.workspace });
  await until(async () => (await client.request({ type: 'execution.inspect', execution_id: 'race-oldest' })).execution.latest_cursor > 0);
  await client.request({ type: 'execution.start', execution_id: 'race-newest', spec_fingerprint: '8'.repeat(64), argv: [process.execPath, '-e', `process.stdout.write('b'.repeat(60*1024))`], working_dir: harness.workspace });
  await renameEntered;
  await writeFile(trigger, 'go');
  await new Promise(resolveWait => setTimeout(resolveWait, 25));
  releaseRename();
  await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'race-oldest' })).execution;
    return execution.status === 'succeeded' && execution.output_complete;
  });
  await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: 'race-newest' })).execution;
    return execution.status === 'succeeded' && execution.output_complete;
  });

  const store = await ExecutionJournalStore.open(join(harness.stateDir, 'execution-output'), { limit: SEGMENT_CHARGE + 2 * JOURNAL_CHARGE });
  const retained = (await store.journals.get('race-oldest').range(0)).chunks.map(chunk => Buffer.from(chunk.data, 'base64').toString()).join('');
  assert.match(retained, /must-survive/);
});

test('snapshot replay follows the pinned xterm parser for split controls', { timeout: 30_000 }, async t => {
  const scenarios = [
    { name: 'standard CSI', prefix: '\x1b[31', tail: 'mRED\x1b[0m\r\n' },
    { name: 'C1 CSI', prefix: '\u009b31', tail: 'mRED\x1b[0m\r\n' },
    { name: 'OSC canceled by CAN', prefix: '\x1b]0;title\x18VISIBLE', tail: ' NEXT\r\n' },
    { name: 'OSC interrupted by ESC', prefix: '\x1b]0;title\x1b[31mRED', tail: ' NEXT\x1b[0m\r\n' },
    { name: 'OSC terminated by C1 ST', prefix: '\x1b]0;title\u009cVISIBLE', tail: ' NEXT\r\n' },
    {
      name: 'saved cursor continuation',
      prefix: '\x1b[10;20H\x1b7\x1b[H' + '\x1b[31m\x1b[0m'.repeat(20_000),
      prefixCode: `"\\x1b[10;20H\\x1b7\\x1b[H"+"\\x1b[31m\\x1b[0m".repeat(20_000)`,
      tail: '\x1b8Z',
    },
    {
      name: 'saved charset continuation',
      prefix: '\x1b(0\x1b[5;5H\x1b7\x1b(B\x1b[H' + '\x1b[31m\x1b[0m'.repeat(20_000),
      prefixCode: `"\\x1b(0\\x1b[5;5H\\x1b7\\x1b(B\\x1b[H"+"\\x1b[31m\\x1b[0m".repeat(20_000)`,
      tail: '\x1b8q',
    },
    {
      name: 'scroll margins and origin mode continuation',
      prefix: '\x1b[5;15r\x1b[?6h\x1b[3;4H\x1b7\x1b[1;1H' + '\x1b[31m\x1b[0m'.repeat(20_000),
      prefixCode: `"\\x1b[5;15r\\x1b[?6h\\x1b[3;4H\\x1b7\\x1b[1;1H"+"\\x1b[31m\\x1b[0m".repeat(20_000)`,
      tail: '\x1b8Z',
    },
    {
      name: 'alternate buffer and insert mode continuation',
      prefix: 'NORMAL\x1b[?1049hALT\x1b[4h\x1b[H' + '\x1b[31m\x1b[0m'.repeat(20_000),
      prefixCode: `"NORMAL\\x1b[?1049hALT\\x1b[4h\\x1b[H"+"\\x1b[31m\\x1b[0m".repeat(20_000)`,
      tail: 'Z',
    },
    {
      name: 'unicode continuation',
      prefix: 'øøøøøø 👩‍💻 e\u0301\r\n' + '\x1b[31m\x1b[0m'.repeat(20_000),
      prefixCode: `"øøøøøø 👩‍💻 e\\u0301\\r\\n"+"\\x1b[31m\\x1b[0m".repeat(20_000)`,
      tail: '界界 🌍\r\n',
    },
  ];
  for (const scenario of scenarios) await t.test(scenario.name, async t => {
    const harness = await startHarness();
    t.after(() => harness.close());
    const owner = await connect(harness);
    const viewer = await connect(harness);
    t.after(() => owner.close());
    t.after(() => viewer.close());
    const marker = join(harness.workspace, 'ansi-ready');
    const release = join(harness.workspace, 'ansi-release');
    const code = `const fs=require('node:fs');process.stdout.write(${scenario.prefixCode ?? JSON.stringify(scenario.prefix)});fs.writeFileSync(${JSON.stringify(marker)},'');const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(release)})){clearInterval(timer);process.stdout.write(${JSON.stringify(scenario.tail)})}},10)`;
    await owner.request({ type: 'terminal.open', terminal_id: 'ansi-terminal', generation: 1, operation_id: 'ansi-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
    await until(() => readFile(marker).catch(() => null));
    await until(async () => (await inspectTerminal(owner)).latest_cursor >= 1);
    await viewer.request({ type: 'terminal.attach', terminal_id: 'ansi-terminal', generation: 1, attachment_id: 'ansi-viewer', client_id: 'ansi-client', intent: 'resume' });
    await writeFile(release, 'go');
    await until(async () => (await inspectTerminal(owner)).status === 'ended');
    assert.deepEqual(await renderTerminal(viewer.messages), await renderData(scenario.prefix + scenario.tail));
  });
});

test('unfinished control replay is split into bounded snapshot frames', { timeout: 15_000 }, async t => {
  const harness = await startHarness();
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  const marker = join(harness.workspace, 'osc-ready');
  const release = join(harness.workspace, 'osc-release');
  const code = `const fs=require('node:fs');process.stdout.write('\\x1b]0;'+'x'.repeat(800*1024));fs.writeFileSync(${JSON.stringify(marker)},'');const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(release)})){clearInterval(timer);process.stdout.write('\\x07OK\\r\\n')}},10)`;
  await owner.request({ type: 'terminal.open', terminal_id: 'large-osc', generation: 1, operation_id: 'large-osc-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
  await until(() => readFile(marker).catch(() => null));
  await until(async () => (await inspectTerminal(owner)).latest_cursor >= 1);
  const attached = await viewer.request({ type: 'terminal.attach', terminal_id: 'large-osc', generation: 1, attachment_id: 'large-osc-viewer', client_id: 'large-osc-client', intent: 'resume' });
  assert.equal(attached.attached, true);
  const chunks = viewer.messages.filter(message => message.type === 'terminal.snapshot.chunk');
  assert.ok(chunks.length > 3);
  assert.ok(chunks.every(chunk => Buffer.from(chunk.data, 'base64').length <= 256 * 1024));
  await writeFile(release, 'go');
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
  assert.ok((await renderTerminal(viewer.messages)).some(line => line.includes('OK')));
});

test('snapshot larger than the client queue is streamed to a fast viewer', { timeout: 30_000 }, async t => {
  let peakOutputBytes = 0;
  const harness = await startHarness({
    clientQueueBytes: 128 * 1024,
    scrollback: 2_000,
    workQueueBytes: 128 * 1024,
    onTerminalOutputQueueState: state => { peakOutputBytes = Math.max(peakOutputBytes, state.pendingBytes); },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  const marker = join(harness.workspace, 'large-snapshot-ready');
  const release = join(harness.workspace, 'large-snapshot-release');
  const code = `const fs=require('node:fs');const output=('x'.repeat(499)+'\\r\\n').repeat(400);process.stdout.write(output,()=>fs.writeFileSync(${JSON.stringify(marker)},''));const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(release)})){clearInterval(timer);process.exit(0)}},10)`;
  await owner.request({ type: 'terminal.open', terminal_id: 'large-snapshot', generation: 1, operation_id: 'large-snapshot-open', argv: [process.execPath, '-e', code], cols: 500, rows: 30 });
  await until(() => readFile(marker).catch(() => null), 15_000);
  let latestCursor = -1;
  let stableSince = performance.now();
  await until(async () => {
    const state = await inspectTerminal(owner);
    if (state.latest_cursor !== latestCursor) {
      latestCursor = state.latest_cursor;
      stableSince = performance.now();
    }
    return latestCursor > 0 && performance.now() - stableSince >= 250;
  }, 15_000);
  await owner.request({ type: 'runtime.inspect' });

  const attached = await viewer.request({ type: 'terminal.attach', terminal_id: 'large-snapshot', generation: 1, attachment_id: 'large-snapshot-viewer', client_id: 'large-snapshot-client', intent: 'resume' });
  assert.equal(attached.attached, true);
  const begin = viewer.messages.find(message => message.type === 'terminal.snapshot.begin');
  assert.equal(begin.scrollback, 2_000);
  assert.equal(begin.xterm_version, '6.0.0+pandbox.6');
  assert.deepEqual(begin.vt_defaults, defaultVTState());
  assert.ok(begin.bytes > 128 * 1024);
  assert.ok(viewer.messages.some(message => message.type === 'terminal.snapshot.end'));
  // node-pty can deliver one final chunk after pause, but retained work stays
  // within one source chunk of the configured high watermark.
  assert.ok(peakOutputBytes <= 256 * 1024, `peak terminal output backlog was ${peakOutputBytes}`);
  await writeFile(release, 'done');
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
});

test('unfinished parser state pauses recovery without terminating work and automatically resyncs', { timeout: 30_000 }, async t => {
  const capture = { failures: 0, attempts: 0 };
  const harness = await startHarness({
    parserReplayBytes: 64 * 1024,
    captureRetryDelays: [10, 20, 40],
    createTerminalEngine: options => {
      const engine = createTerminalEngine(options);
      return { ...engine, capture(captureOptions) {
        capture.attempts++;
        if (capture.failures > 0) { capture.failures--; throw new Error('injected capture failure after parser recovery'); }
        return engine.capture(captureOptions);
      } };
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());
  const marker = join(harness.workspace, 'long-control-work-finished');
  const release = join(harness.workspace, 'long-control-release');
  const code = `const fs=require('node:fs');process.stdout.write('\\x1b]0;'+'x'.repeat(80*1024));fs.writeFileSync(${JSON.stringify(marker)},'done');const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(release)})){clearInterval(timer);process.stdout.write('\\x07VISIBLE\\r\\n');setInterval(()=>{},1000)}},10)`;
  const opened = await owner.request({ type: 'terminal.open', terminal_id: 'limited-osc', generation: 1, operation_id: 'limited-osc-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
  const paused = await until(async () => {
    const current = (await inspectTerminal(owner));
    return current.display_state === 'paused' && current;
  });
  assert.equal(paused.status, 'running');
  await viewer.request({ type: 'terminal.attach', terminal_id: 'limited-osc', generation: 1, attachment_id: 'paused-viewer', client_id: 'paused-client', intent: 'attach' });
  assert.equal(viewer.messages.find(message => message.type === 'terminal.snapshot.begin').terminal.display_state, 'paused');
  const pausedEpoch = (await inspectTerminal(viewer, 'limited-osc')).controller_epoch;
  const pausedTakeover = await takeoverTerminal(viewer, 'limited-osc', 'paused-viewer-takeover');
  assert.equal(pausedTakeover.control.grant, false);
  assert.equal((await inspectTerminal(viewer, 'limited-osc')).controller_epoch, pausedEpoch);
  await until(() => readFile(marker, 'utf8').catch(() => ''));
  capture.failures = 1;
  const attemptsBeforeParserRecovery = capture.attempts;
  await writeFile(release, 'continue');
  const recovered = await until(async () => {
    const current = (await inspectTerminal(owner));
    return current.display_state === 'live' && current;
  });
  assert.equal(recovered.id, opened.terminal.id);
  assert.equal(recovered.generation, opened.terminal.generation);
  assert.equal(recovered.payload_pid, paused.payload_pid);
  assert.ok(capture.attempts >= attemptsBeforeParserRecovery + 2, 'capture failure at the recovered parser boundary must schedule an independent retry');
  await until(() => viewer.messages.filter(message => message.type === 'terminal.snapshot.begin').length >= 2);
});

test('capture failures preserve accepted output, bound replay, and recover without replacing the PTY', { timeout: 30_000 }, async t => {
  const capture = { failures: 0, attempts: 0 };
  let failFirstPausedCommit = true;
  const harness = await startHarness({
    parserReplayBytes: 1024,
    captureRetryDelays: [10, 20, 40],
    persistTerminal: async (filename, value) => {
      if (failFirstPausedCommit && value.display_state === 'paused') {
        failFirstPausedCommit = false;
        throw new Error('injected first paused projection failure');
      }
      await atomicJSONForTest(filename, value);
    },
    createTerminalEngine: options => {
      const engine = createTerminalEngine(options);
      return { ...engine, capture(captureOptions) {
        capture.attempts++;
        if (capture.failures > 0) { capture.failures--; throw new Error('injected capture failure'); }
        return engine.capture(captureOptions);
      } };
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness); const viewer = await connect(harness);
  t.after(() => owner.close()); t.after(() => viewer.close());
  const trigger = join(harness.workspace, 'capture-trigger');
  const emitted = join(harness.workspace, 'capture-emitted');
  const recover = join(harness.workspace, 'capture-recover');
  const code = `const fs=require('node:fs');const wait=setInterval(()=>{if(!fs.existsSync(${JSON.stringify(trigger)}))return;clearInterval(wait);let sent=0;const output=setInterval(()=>{process.stdout.write((sent++?'x':'CAPTURED-OUTPUT-')+('x'.repeat(4096)));if(sent<4)return;clearInterval(output);fs.writeFileSync(${JSON.stringify(emitted)},'');const resume=setInterval(()=>{if(!fs.existsSync(${JSON.stringify(recover)}))return;clearInterval(resume);process.stdout.write('RECOVERED');},10)},50)},10)`;
  const opened = await owner.request({ type: 'terminal.open', terminal_id: 'capture-failure', generation: 1, operation_id: 'capture-failure-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
  await viewer.request({ type: 'terminal.attach', terminal_id: opened.terminal.id, generation: 1, attachment_id: 'capture-viewer', client_id: 'capture-client', intent: 'attach' });
  const originalPID = (await inspectTerminal(owner)).supervisor_pid;
  capture.attempts = 0;
  capture.failures = 100;
  await writeFile(trigger, 'go');
  await until(() => readFile(emitted).catch(() => null));
  const paused = await until(async () => { const value = await inspectTerminal(owner); return value.display_state === 'paused' && value; });
  assert.equal(paused.supervisor_pid, originalPID);
  assert.equal(paused.status, 'running');
  const delivered = viewer.messages.filter(message => message.type === 'terminal.output').map(message => Buffer.from(message.data, 'base64').toString()).join('');
  assert.match(delivered, /CAPTURED-OUTPUT/);
  assert.ok(capture.attempts >= 2, `expected repeated capture attempts, got ${capture.attempts}`);
  assert.equal((await owner.request({ type: 'runtime.diagnostics', after_sequence: 0 })).metrics.replay_bytes, 0);
  await until(() => viewer.messages.some(message => message.type === 'terminal.state' && message.terminal?.display_state === 'paused'));
  assert.equal(JSON.parse(await readFile(join(harness.stateDir, 'terminals', `${opened.terminal.id}.json`), 'utf8')).display_state, 'paused');
  assert.equal(failFirstPausedCommit, false);
  const pausedEpoch = (await inspectTerminal(viewer, opened.terminal.id)).controller_epoch;
  const pausedTakeover = await takeoverTerminal(viewer, opened.terminal.id, 'capture-viewer-takeover');
  assert.equal(pausedTakeover.control.grant, false);
  assert.equal((await inspectTerminal(viewer, opened.terminal.id)).controller_epoch, pausedEpoch);

  // Recovery belongs to the Tab owner, not to future PTY output. The process is
  // completely quiet here and waits for input while the runtime retries capture.
  capture.failures = 0;
  const recovered = await until(async () => { const value = await inspectTerminal(owner); return value.display_state === 'live' && value; });
  assert.equal(recovered.supervisor_pid, originalPID);
  await until(() => viewer.messages.filter(message => message.type === 'terminal.snapshot.begin').length >= 2);
  const replacement = viewer.messages.filter(message => message.type === 'terminal.snapshot.begin').at(-1);
  await until(() => viewer.messages.some(message => message.type === 'terminal.snapshot.ready' && message.snapshot_revision === replacement.snapshot_revision));
  const replacementEndIndex = viewer.messages.findIndex(message => message.type === 'terminal.snapshot.end' && message.snapshot_revision === replacement.snapshot_revision);
  const replacementReadyIndex = viewer.messages.findIndex(message => message.type === 'terminal.snapshot.ready' && message.snapshot_revision === replacement.snapshot_revision);
  assert.ok(replacementEndIndex >= 0 && replacementReadyIndex > replacementEndIndex, 'server readiness must follow the completed replacement transfer');
  await writeFile(recover, 'go');
  await until(() => viewer.messages.some(message => message.type === 'terminal.output' && Buffer.from(message.data, 'base64').includes('RECOVERED')));
  assert.ok((await renderTerminal(viewer.messages)).some(line => line.includes('RECOVERED')));
});

test('replacement captured while snapshot ready is blocked is delivered before transfer retirement', { timeout: 30_000 }, async t => {
  const readyBlocked = deferredTest();
  const releaseReady = deferredTest();
  let delayedReady = false;
  t.after(() => releaseReady.resolve());

  let captureFailing = false;
  const harness = await startHarness({
    parserReplayBytes: 1024,
    captureRetryDelays: [10, 20, 40],
    beforeSnapshotReady: async frame => {
      if (delayedReady || frame.clientID !== 'ready-boundary-client' || frame.revision !== 2) return;
      delayedReady = true;
      readyBlocked.resolve();
      await releaseReady.promise;
    },
    createTerminalEngine: options => {
      const engine = createTerminalEngine(options);
      return { ...engine, capture(captureOptions) {
        if (captureFailing) throw new Error('injected capture failure');
        return engine.capture(captureOptions);
      } };
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const viewer = await connect(harness);
  t.after(() => owner.close());
  t.after(() => viewer.close());

  const firstTrigger = join(harness.workspace, 'ready-boundary-first');
  const firstEmitted = join(harness.workspace, 'ready-boundary-first-emitted');
  const secondTrigger = join(harness.workspace, 'ready-boundary-second');
  const secondEmitted = join(harness.workspace, 'ready-boundary-second-emitted');
  const recoveryTrigger = join(harness.workspace, 'ready-boundary-recover');
  const code = `const fs=require('node:fs');const first=setInterval(()=>{if(!fs.existsSync(${JSON.stringify(firstTrigger)}))return;clearInterval(first);process.stdout.write('A'.repeat(4096));fs.writeFileSync(${JSON.stringify(firstEmitted)},'');const second=setInterval(()=>{if(!fs.existsSync(${JSON.stringify(secondTrigger)}))return;clearInterval(second);process.stdout.write('B'.repeat(4096)+'\\r\\x1b[2J\\x1b[HRECOVERED-SCREEN');fs.writeFileSync(${JSON.stringify(secondEmitted)},'');const recover=setInterval(()=>{if(!fs.existsSync(${JSON.stringify(recoveryTrigger)}))return;clearInterval(recover);process.stdout.write('!');},10)},10)},10)`;
  await owner.request({ type: 'terminal.open', terminal_id: 'ready-boundary', generation: 1, operation_id: 'ready-boundary-open', argv: [process.execPath, '-e', code], cols: 20, rows: 6 });
  await viewer.request({ type: 'terminal.attach', terminal_id: 'ready-boundary', generation: 1, attachment_id: 'ready-boundary-viewer', client_id: 'ready-boundary-client', intent: 'attach' });

  captureFailing = true;
  await writeFile(firstTrigger, 'go');
  await until(() => readFile(firstEmitted).catch(() => null));
  await until(async () => (await inspectTerminal(owner, 'ready-boundary')).display_state === 'paused');
  captureFailing = false;
  await readyBlocked.promise;

  captureFailing = true;
  await writeFile(secondTrigger, 'go');
  await until(() => readFile(secondEmitted).catch(() => null));
  await until(async () => (await inspectTerminal(owner, 'ready-boundary')).display_state === 'paused');
  captureFailing = false;
  await writeFile(recoveryTrigger, 'go');
  await until(async () => (await inspectTerminal(owner, 'ready-boundary')).display_state === 'live');

  releaseReady.resolve();
  await until(() => viewer.messages.some(message => message.type === 'terminal.snapshot.ready' && message.snapshot_revision === 3));
  const latest = viewer.messages.filter(message => message.type === 'terminal.snapshot.begin').at(-1);
  assert.equal(latest.snapshot_revision, 3);
  assert.ok((await renderLatestTerminal(viewer.messages)).some(line => line.includes('RECOVERED-SCREEN')));
});

test('failed resize checkpoint remains in replay for reconnect', { timeout: 20_000 }, async t => {
  const capture = { failures: 0 };
  const harness = await startHarness({
    createTerminalEngine: options => {
      const engine = createTerminalEngine(options);
      return { ...engine, capture(captureOptions) {
        if (capture.failures > 0) { capture.failures--; throw new Error('injected resize capture failure'); }
        return engine.capture(captureOptions);
      } };
    },
  });
  t.after(() => harness.close());
  const owner = await connect(harness); const viewer = await connect(harness); const reconnect = await connect(harness);
  t.after(() => owner.close()); t.after(() => viewer.close()); t.after(() => reconnect.close());
  await owner.request({ type: 'terminal.open', terminal_id: 'resize-capture', generation: 1, operation_id: 'resize-capture-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 20, rows: 6 });
  await viewer.request({ type: 'terminal.attach', terminal_id: 'resize-capture', generation: 1, attachment_id: 'resize-owner', client_id: 'resize-client', intent: 'attach' });
  const terminal = await inspectTerminal(owner);
  capture.failures = 1;
  await viewer.request({ type: 'terminal.resize', terminal_id: 'resize-capture', generation: 1, attachment_id: 'resize-owner', controller_epoch: terminal.controller_epoch, cols: 32, rows: 8 });
  await reconnect.request({ type: 'terminal.attach', terminal_id: 'resize-capture', generation: 1, attachment_id: 'resize-reconnect', client_id: 'resize-reconnect-client', intent: 'resume' });
  const begin = reconnect.messages.find(message => message.type === 'terminal.snapshot.begin');
  assert.equal(begin.cols, 20);
  assert.equal(begin.target_cols, 32);
  assert.ok(reconnect.messages.some(message => message.type === 'terminal.snapshot.resize' && message.cols === 32 && message.rows === 8));
});

test('newer manual takeover invalidates an older attach deferred by display recovery', { timeout: 30_000 }, async t => {
  const harness = await startHarness({ parserReplayBytes: 64 * 1024 });
  t.after(() => harness.close());
  const owner = await connect(harness);
  const stale = await connect(harness);
  const newerPending = await connect(harness);
  t.after(() => owner.close());
  t.after(() => stale.close());
  t.after(() => newerPending.close());
  const trigger = join(harness.workspace, 'controller-trigger');
  const release = join(harness.workspace, 'controller-release');
  const code = `const fs=require('node:fs');const timer=setInterval(()=>{if(fs.existsSync(${JSON.stringify(trigger)})){clearInterval(timer);process.stdout.write('\\x1b]0;'+'x'.repeat(80*1024));const finish=setInterval(()=>{if(fs.existsSync(${JSON.stringify(release)})){clearInterval(finish);process.stdout.write('\\x07DONE\\r\\n');setTimeout(()=>process.exit(0),500)}} ,10)}},10)`;
  await owner.request({ type: 'terminal.open', terminal_id: 'controller-order', generation: 1, operation_id: 'controller-order-open', argv: [process.execPath, '-e', code], cols: 80, rows: 24 });
  await owner.request({ type: 'terminal.attach', terminal_id: 'controller-order', generation: 1, attachment_id: 'owner-attachment', client_id: 'owner-client', intent: 'attach' });
  await writeFile(trigger, 'go');
  await until(async () => (await inspectTerminal(owner)).display_state === 'paused', 15_000);
  await stale.request({ type: 'terminal.attach', terminal_id: 'controller-order', generation: 1, attachment_id: 'stale-attachment', client_id: 'stale-client', intent: 'attach' });
  await newerPending.request({ type: 'terminal.attach', terminal_id: 'controller-order', generation: 1, attachment_id: 'newer-pending-attachment', client_id: 'newer-pending-client', intent: 'attach' });
  const pausedEpoch = (await inspectTerminal(owner, 'controller-order')).controller_epoch;
  const pausedTakeover = await takeoverTerminal(owner, 'controller-order', 'owner-paused-takeover');
  assert.equal(pausedTakeover.control.grant, false);
  assert.equal((await inspectTerminal(owner, 'controller-order')).controller_epoch, pausedEpoch);
  await writeFile(release, 'continue');
  await until(async () => {
    const current = (await inspectTerminal(owner));
    return current.display_state === 'live' && current;
  });
  const takeover = await takeoverTerminal(owner, 'controller-order', 'owner-attachment');
  assert.equal(takeover.terminal.controller_id, 'owner-attachment');
  const recovered = await inspectTerminal(owner);
  assert.equal(recovered.controller_id, 'owner-attachment');
  assert.equal(recovered.controller_epoch, takeover.terminal.controller_epoch);
  await until(async () => (await inspectTerminal(owner)).status === 'ended');
});

test('durable operation fingerprints and ended terminal opens remain idempotent', { timeout: 15_000 }, async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-idempotency-'));
	const stateDir = join(directory, 'state');
	const workspace = join(directory, 'workspace');
	await prepareWorkspace(directory, workspace);
  let agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  const first = await connect({ agent, stateDir });
  const request = { type: 'execution.start', execution_id: 'retained', spec_fingerprint: '2'.repeat(64), argv: ['/bin/true'], working_dir: workspace };
  await first.request(request);
  await until(async () => (await first.request({ type: 'execution.inspect', execution_id: 'retained' })).execution.status === 'succeeded');
  first.close();
  await agent.close();
  assert.equal(JSON.parse(await readFile(join(stateDir, 'executions', 'retained.json'), 'utf8')).spec_fingerprint, request.spec_fingerprint);
  agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  t.after(async () => { await agent.close(); await rm(directory, { recursive: true, force: true }); });
  const second = await connect({ agent, stateDir });
  t.after(() => second.close());
  assert.equal((await second.request(request)).execution.status, 'succeeded');
  const open = { type: 'terminal.open', terminal_id: 'ended-terminal', generation: 1, operation_id: 'ended-open', argv: ['/bin/true'], cols: 80, rows: 24 };
  await second.request(open);
  await until(async () => (await inspectTerminal(second)).status === 'ended');
  assert.equal((await second.request(open)).terminal.status, 'ended');
});

test('concurrent terminal retry cannot acknowledge before the acceptance fsync', { timeout: 10_000 }, async t => {
	const entered = deferredTest(); const release = deferredTest(); let first = true;
	const harness = await startHarness({ persistTerminal: async () => {
		if (first) { first = false; entered.resolve(); await release.promise; throw new Error('injected acceptance failure'); }
	} });
	t.after(() => harness.close());
	const original = await connect(harness); const retry = await connect(harness);
	t.after(() => original.close()); t.after(() => retry.close());
	const request = { type: 'terminal.open', terminal_id: 'acceptance-race', generation: 1, operation_id: 'acceptance-open', spec_fingerprint: 'a'.repeat(64), argv: ['/bin/bash', '-i'], cols: 80, rows: 24 };
	const firstResult = original.request(request).then(value => ({ value }), error => ({ error }));
	await entered.promise;
	const retryResult = retry.request(request).then(value => ({ value }), error => ({ error }));
	const early = await Promise.race([retryResult, new Promise(resolve => setTimeout(() => resolve({ pending: true }), 200))]);
	release.resolve();
	const [initial, duplicate] = await Promise.all([firstResult, retryResult]);
	assert.equal(early.pending, true);
	assert.equal(initial.error?.acceptance, 'rejected_before_acceptance');
	assert.equal(duplicate.error?.acceptance, 'rejected_before_acceptance');
	assert.deepEqual((await retry.request({ type: 'runtime.inspect' })).terminals, []);
});

test('targeted terminal inspection distinguishes absence from generation mismatch', async t => {
	const harness = await startHarness(); t.after(() => harness.close());
	const client = await connect(harness); t.after(() => client.close());
	await assert.rejects(client.request({ type: 'terminal.inspect', terminal_id: 'missing', generation: 1 }), error => error.code === 'terminal_not_found');
});

test('closing admission waits for an in-flight terminal acceptance boundary', async t => {
	const entered = deferredTest(); const release = deferredTest();
	const harness = await startHarness({ persistTerminal: async () => { entered.resolve(); await release.promise; throw new Error('injected terminal acceptance failure'); } });
	t.after(() => harness.close());
	const creator = await connect(harness); const manager = await connect(harness);
	t.after(() => creator.close()); t.after(() => manager.close());
	const creation = creator.request({ type: 'terminal.open', terminal_id: 'admission-race', generation: 1, operation_id: 'open-admission-race', spec_fingerprint: 'd'.repeat(64), argv: ['/bin/bash', '-i'], cols: 80, rows: 24 }).catch(error => error);
	await entered.promise;
	const closing = manager.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'close-admission-race' });
	const early = await Promise.race([closing, new Promise(resolve => setTimeout(() => resolve({ pending: true }), 200))]);
	assert.equal(early.pending, true);
	release.resolve();
	const startResult = await creation;
	assert.equal(startResult.acceptance, 'rejected_before_acceptance');
	const closed = await closing;
	assert.equal(closed.admission_open, false);
	assert.deepEqual(closed.terminals, []);
});

test('runtime inventory waits for execution acceptance and stays bounded by active resources', { timeout: 10_000 }, async t => {
	const entered = deferredTest(); const release = deferredTest();
	const harness = await startHarness({ persistExecution: async () => { entered.resolve(); await release.promise; throw new Error('injected execution acceptance failure'); } });
	t.after(() => harness.close());
	const creator = await connect(harness); const observer = await connect(harness);
	t.after(() => creator.close()); t.after(() => observer.close());
	const creation = creator.request({ type: 'execution.start', execution_id: 'acceptance-barrier', spec_fingerprint: 'b'.repeat(64), argv: ['/bin/true'], working_dir: harness.workspace }).catch(error => error);
	await entered.promise;
	const inspection = observer.request({ type: 'execution.list' });
	const early = await Promise.race([inspection, new Promise(resolve => setTimeout(() => resolve({ pending: true }), 200))]);
	assert.equal(early.pending, true);
	release.resolve(); await creation;
	assert.deepEqual((await inspection).executions, []);
});

test('closed terminal history is paged and cannot overflow runtime inspection', { timeout: 15_000 }, async t => {
	const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-tombstones-'));
	const stateDir = join(directory, 'state'); const workspace = join(directory, 'workspace');
	await prepareWorkspace(directory, workspace); await mkdir(join(stateDir, 'terminals'), { recursive: true });
	for (let index = 0; index < 600; index++) {
		const record = { id: `archived-${index}`, operation_id: `open-${index}`, generation: 1, spec_fingerprint: 'c'.repeat(64), status: 'ended', closed: true, cols: 80, rows: 24, vt_state: defaultVTState(), runtime_incarnation: 'previous', created_at: new Date(1_700_000_000_000 + index).toISOString(), controller_epoch: 0, earliest_cursor: 1, latest_cursor: 10, display_state: 'live', output_truncated: false };
		await writeFile(join(stateDir, 'terminals', `${record.id}.json`), JSON.stringify(record));
	}
	const agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), stateDir, workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
	t.after(async () => { await agent.close(); await rm(directory, { recursive: true, force: true }); });
	const client = await connect({ agent, stateDir }); t.after(() => client.close());
	const page = await client.request({ type: 'terminal.list', limit: 50 });
	assert.equal(page.terminals.length, 50); assert.ok(page.next_cursor);
	assert.deepEqual((await client.request({ type: 'runtime.inspect' })).terminals, []);
});

test('a granted receipt resumes the same browser reconnect reservation after a lost ready acknowledgement', { timeout: 15_000 }, async t => {
	let clock = Date.now();
	const reached = deferredTest(); const release = deferredTest(); let block = true;
	t.after(() => release.resolve());
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), controlNow: () => clock, beforeSnapshotReady: async ({ clientID }) => {
		if (block && clientID === 'reservation-browser') { block = false; reached.resolve(); await release.promise; }
	} });
	t.after(() => harness.close());
	const first = await connect(harness); const manager = await connect(harness);
	t.after(() => first.close()); t.after(() => manager.close());
	await first.request({ type: 'terminal.open', terminal_id: 'receipt-resume', generation: 1, operation_id: 'receipt-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	const prepare = { type: 'terminal.control.prepare', terminal_id: 'receipt-resume', generation: 1, operation_id: 'receipt-acquire', client_id: 'reservation-browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 };
	await first.request(prepare);
	const interrupted = first.request({ type: 'terminal.attach', terminal_id: 'receipt-resume', generation: 1, attachment_id: 'receipt-old', client_id: 'reservation-browser', intent: 'resume', control_operation_id: 'receipt-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }).catch(error => error);
	await reached.promise;
	assert.equal((await terminalRecord(harness, 'receipt-resume')).control_operations['receipt-acquire'].status, 'granted');
	// Lose the first ready acknowledgement near the end of its transfer
	// deadline. The resulting reservation remains valid after that historical
	// deadline has elapsed.
	clock += 50_000;
	first.close(); await interrupted;
	await until(async () => (await inspectTerminal(manager, 'receipt-resume')).controller_id === '');
	release.resolve();
	clock += 11_000;
	const retry = await connect(harness); t.after(() => retry.close());
	assert.equal((await retry.request(prepare)).status, 'granted');
	const durable = await terminalRecord(harness, 'receipt-resume');
	assert.ok(durable.control_operations['receipt-acquire'].transfer_expires_at_unix_ms < clock);
	assert.ok(durable.control.reservation.expires_at_unix_ms > clock);
	const attached = await retry.request({ type: 'terminal.attach', terminal_id: 'receipt-resume', generation: 1, attachment_id: 'receipt-new', client_id: 'reservation-browser', intent: 'resume', control_operation_id: 'receipt-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	assert.equal(attached.control.grant, true);
});

test('control persistence retry preserves receipts committed by later operations', { timeout: 15_000 }, async t => {
	let failReservation = false; const attempted = deferredTest();
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), persistTerminal: async (filename, value) => {
		if (failReservation && value.control?.reservation) { attempted.resolve(); throw new Error('injected reservation fsync failure'); }
		return atomicJSONForTest(filename, value);
	} });
	t.after(() => harness.close());
	const first = await connect(harness); const manager = await connect(harness);
	t.after(() => first.close()); t.after(() => manager.close());
	await first.request({ type: 'terminal.open', terminal_id: 'receipt-rebase', generation: 1, operation_id: 'rebase-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await first.request({ type: 'terminal.control.prepare', terminal_id: 'receipt-rebase', generation: 1, operation_id: 'rebase-acquire', client_id: 'rebase-browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	await first.request({ type: 'terminal.attach', terminal_id: 'receipt-rebase', generation: 1, attachment_id: 'rebase-attachment', client_id: 'rebase-browser', intent: 'resume', control_operation_id: 'rebase-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	failReservation = true; first.close(); await attempted.promise;
	await manager.request({ type: 'terminal.control.prepare', terminal_id: 'receipt-rebase', generation: 1, operation_id: 'later-observe', client_id: 'observer', desired_access: 'observe', expected_controller_epoch: 1 });
	failReservation = false;
	await until(async () => {
		const value = JSON.parse(await readFile(join(harness.stateDir, 'terminals', 'receipt-rebase.json'), 'utf8'));
		return value.control?.reservation && value.control_operations?.['later-observe'];
	});
});

test('prepared terminal control intent expires at its first durable deadline', { timeout: 10_000 }, async t => {
	let clock = Date.now();
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), controlNow: () => clock });
	t.after(() => harness.close());
	const client = await connect(harness); t.after(() => client.close());
	await client.request({ type: 'terminal.open', terminal_id: 'intent-expiry', generation: 1, operation_id: 'expiry-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await client.request({ type: 'terminal.control.prepare', terminal_id: 'intent-expiry', generation: 1, operation_id: 'expiry-control', client_id: 'expiry-browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	clock += 60_001;
	await assert.rejects(client.request({ type: 'terminal.attach', terminal_id: 'intent-expiry', generation: 1, attachment_id: 'expiry-attachment', client_id: 'expiry-browser', intent: 'resume', control_operation_id: 'expiry-control', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 }), error => error.code === 'control_intent_expired');
});

test('replacement attachment preserves the first durable transfer deadline', { timeout: 10_000 }, async t => {
	let clock = Date.now(); const firstReached = deferredTest(); const firstRelease = deferredTest(); const secondReached = deferredTest(); const secondRelease = deferredTest();
	t.after(() => { firstRelease.resolve(); secondRelease.resolve(); });
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), controlNow: () => clock, beforeSnapshotFrame: async ({ attachmentID, type }) => {
		if (type !== 'terminal.snapshot.end') return;
		if (attachmentID === 'deadline-first') { firstReached.resolve(); await firstRelease.promise; }
		if (attachmentID === 'deadline-replacement') { secondReached.resolve(); await secondRelease.promise; }
	} });
	t.after(() => harness.close());
	const owner = await connect(harness); const first = await connect(harness); const replacement = await connect(harness);
	t.after(() => owner.close()); t.after(() => first.close()); t.after(() => replacement.close());
	await owner.request({ type: 'terminal.open', terminal_id: 'transfer-deadline', generation: 1, operation_id: 'deadline-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await owner.request({ type: 'terminal.control.prepare', terminal_id: 'transfer-deadline', generation: 1, operation_id: 'owner-acquire', client_id: 'owner-browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	await owner.request({ type: 'terminal.attach', terminal_id: 'transfer-deadline', generation: 1, attachment_id: 'owner-attachment', client_id: 'owner-browser', intent: 'resume', control_operation_id: 'owner-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	const epoch = (await terminalRecord(harness, 'transfer-deadline')).controller_epoch;
	await first.request({ type: 'terminal.control.prepare', terminal_id: 'transfer-deadline', generation: 1, operation_id: 'bounded-takeover', client_id: 'new-browser', desired_access: 'takeover', expected_controller_epoch: epoch });
	const firstAttach = first.request({ type: 'terminal.attach', terminal_id: 'transfer-deadline', generation: 1, attachment_id: 'deadline-first', client_id: 'new-browser', intent: 'resume', control_operation_id: 'bounded-takeover', desired_access: 'takeover', expected_controller_epoch: epoch }).catch(error => error);
	await firstReached.promise; const original = (await terminalRecord(harness, 'transfer-deadline')).control.pending.expires_at_unix_ms;
	clock += 30_000;
	const secondAttach = replacement.request({ type: 'terminal.attach', terminal_id: 'transfer-deadline', generation: 1, attachment_id: 'deadline-replacement', client_id: 'new-browser', intent: 'resume', control_operation_id: 'bounded-takeover', desired_access: 'takeover', expected_controller_epoch: epoch }).catch(error => error);
	await secondReached.promise; assert.equal((await terminalRecord(harness, 'transfer-deadline')).control.pending.expires_at_unix_ms, original);
	clock += 31_000; secondRelease.resolve(); const result = await secondAttach;
	firstRelease.resolve(); await firstAttach;
	assert.notEqual(result.control?.grant, true);
});

test('unrelated control retry cannot resurrect compacted receipts', { timeout: 15_000 }, async t => {
	let fail = false; const attempted = deferredTest();
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs'), persistTerminal: async (filename, value) => {
		if (fail && value.control?.reservation) { attempted.resolve(); throw new Error('hold detach fsync'); }
		return atomicJSONForTest(filename, value);
	} });
	t.after(() => harness.close());
	const controller = await connect(harness); const manager = await connect(harness); t.after(() => controller.close()); t.after(() => manager.close());
	await controller.request({ type: 'terminal.open', terminal_id: 'receipt-compaction', generation: 1, operation_id: 'compaction-open', argv: ['/bin/sh', '-c', 'sleep 30'], cols: 80, rows: 24 });
	await controller.request({ type: 'terminal.control.prepare', terminal_id: 'receipt-compaction', generation: 1, operation_id: 'compaction-acquire', client_id: 'browser', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	await controller.request({ type: 'terminal.attach', terminal_id: 'receipt-compaction', generation: 1, attachment_id: 'compaction-attachment', client_id: 'browser', intent: 'resume', control_operation_id: 'compaction-acquire', desired_access: 'acquire_or_resume', expected_controller_epoch: 0 });
	await manager.request(controlPrepare('receipt-compaction', 'reissued-operation', 'old-observer', 1));
	for (let index = 0; index < 62; index++) await manager.request(controlPrepare('receipt-compaction', `old-${index}`, 'old-observer', 1));
	fail = true; controller.close(); await attempted.promise;
	for (let index = 0; index < 64; index++) await manager.request(controlPrepare('receipt-compaction', `new-${index}`, 'new-observer', 1));
	assert.equal(Object.keys((await terminalRecord(harness, 'receipt-compaction')).control_operations).length, 64);
	assert.equal((await terminalRecord(harness, 'receipt-compaction')).control_operations['reissued-operation'], undefined);
	await manager.request(controlPrepare('receipt-compaction', 'reissued-operation', 'new-observer', 1));
	fail = false;
	await until(async () => (await terminalRecord(harness, 'receipt-compaction')).control?.reservation);
	const final = await terminalRecord(harness, 'receipt-compaction');
	assert.equal(Object.keys(final.control_operations).length, 64);
	assert.equal(final.control_operations['old-0'], undefined);
	assert.equal(final.control_operations['reissued-operation'].client_id, 'new-observer');
});

function controlPrepare(terminalID, operationID, clientID, epoch) {
	return { type: 'terminal.control.prepare', terminal_id: terminalID, generation: 1, operation_id: operationID, client_id: clientID, desired_access: 'observe', expected_controller_epoch: epoch };
}

async function terminalRecord(harness, terminalID) {
	return JSON.parse(await readFile(join(harness.stateDir, 'terminals', `${terminalID}.json`), 'utf8'));
}

function deferredTest() {
	let resolve;
	const promise = new Promise(done => { resolve = done; });
	return { promise, resolve };
}

async function startHarness(options = {}) {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-runtime-agent-'));
  const stateDir = join(directory, 'state');
  const workspace = join(directory, 'workspace');
	await prepareWorkspace(directory, workspace);
	const logger = process.env.PANDBOX_TEST_DEBUG ? { warn: (...args) => console.error(...args) } : undefined;
	const agentOptions = { ...options };
	delete agentOptions.trustWorkspaceFiles;
	if (options.trustWorkspaceFiles) agentOptions.fileRoots = [workspace];
	const agent = await startAgent({ outputOwner: "owner", outputAllocationBytes: 64 * 1024 * 1024, skipCgroupProbe: true, processProfile: testProcessProfile(), claudeContextDirectory: join(directory, "c"), logger, ...agentOptions, stateDir, workspace, supervisorPath: options.supervisorPath ?? supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  return {
    directory, workspace, stateDir, agent,
    async close() {
      await agent.close({ terminate: true });
      // Supervisor exit and its final atomic rename can briefly overlap fixture
      // removal on a loaded CI host. This is test-directory cleanup only; wait
      // for that bounded teardown window instead of making the suite flaky.
      await rm(directory, { recursive: true, force: true, maxRetries: 5, retryDelay: 20 });
    },
  };
}

async function prepareWorkspace(directory, workspace) {
	await mkdir(workspace);
	if (process.getuid?.() !== 0) return;
	await chmod(directory, 0o711);
	await chmod(workspace, 0o777);
}

async function requireWritableTestCgroup(t) {
	const path = join('/sys/fs/cgroup', `pandbox-runtime-test-${process.pid}-${Date.now()}`);
	try {
		await mkdir(path);
		await rmdir(path);
		return true;
	} catch (error) {
		await rmdir(path).catch(() => {});
		t.skip(`writable private cgroup v2 hierarchy required: ${error.code ?? error.message}`);
		return false;
	}
}

function testProcessProfile() {
	return {
		version: 1, id: 'sandbox-user-v1', user: 'sandbox', uid: 1000,
		gid: 1000, groups: [], home: '/home/sandbox', shell: '/bin/bash',
		path: '/opt/pandbox/tools/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin', locale: 'C.UTF-8',
		environment: { CODEX_HOME: '/home/sandbox/.codex' },
	};
}

async function connect(harness) {
  const runtime = JSON.parse(await readFile(join(harness.stateDir, 'runtime.json'), 'utf8'));
  const socket = net.createConnection(harness.agent.socketPath);
  const pending = new Map();
  const messages = [];
  let nextID = 0;
	let managerGeneration = 0;
	let managerRevision = 0;
	let managerNotAfter = 0;
  let helloResolve;
  const hello = new Promise(resolveHello => { helloResolve = resolveHello; });
  socket.on('data', decodeFrames(message => {
    messages.push(message);
    if (message.type === 'agent_hello') return helloResolve(message);
    const reply = message.type === "channel.message" ? message.payload : message;
    if (!reply.request_id) return;
    const waiter = pending.get(reply.request_id);
    if (!waiter) return;
    pending.delete(reply.request_id);
    if (reply.type === 'error') {
      const error = new Error(reply.message); error.code = reply.code; error.retryable = reply.retryable === true; error.acceptance = reply.acceptance ?? ''; waiter.reject(error);
    } else waiter.resolve(reply);
  }, error => { for (const waiter of pending.values()) waiter.reject(error); pending.clear(); socket.destroy(); }));
  socket.on('close', () => {
    for (const waiter of pending.values()) waiter.reject(new Error('runtime socket closed'));
    pending.clear();
  });
  await new Promise((resolveConnect, reject) => { socket.once('connect', resolveConnect); socket.once('error', reject); });
  socket.write(encodeFrame({ type: 'bridge_hello', credential: runtime.credential }));
  const identity = await hello;
  return {
    messages,
    harness,
    takeoverClients: [],
    lastTerminalID: '',
    closed: new Promise(resolveClose => socket.once('close', resolveClose)),
    request(message) {
      if (message.type === 'terminal.attach' && message.client_id) this.browserID = message.client_id;
      if (message.terminal_id) this.lastTerminalID = message.terminal_id;
      const requestID = `request-${++nextID}`;
			const response = new Promise((resolveRequest, reject) => {
        pending.set(requestID, { resolve: resolveRequest, reject });
 if(message.type==="channel.message")message={...message,payload:{runtime_incarnation:identity.incarnation,...message.payload,request_id:requestID}};
				socket.write(encodeFrame({ runtime_incarnation: identity.incarnation, ...(managerGeneration ? { manager_generation: managerGeneration, manager_revision: managerRevision, manager_not_after_unix_ms: managerNotAfter } : {}), ...message, request_id: requestID }));
      });
			return response.then(value => {
				if (message.type === 'authority.claim') {
					managerGeneration = value.generation;
					managerRevision = value.revision;
					managerNotAfter = Date.parse(value.valid_until);
				}
				return value;
			});
    },
    notify(message) {
      socket.write(encodeFrame({ runtime_incarnation: identity.incarnation, ...(managerGeneration ? { manager_generation: managerGeneration, manager_revision: managerRevision, manager_not_after_unix_ms: managerNotAfter } : {}), ...message }));
    },
    requestAfter(message, delay) {
      const requestID = `request-${++nextID}`;
      const response = new Promise((resolveRequest, reject) => {
        pending.set(requestID, { resolve: resolveRequest, reject });
        const frame = encodeFrame({ runtime_incarnation: identity.incarnation, ...(managerGeneration ? { manager_generation: managerGeneration, manager_revision: managerRevision, manager_not_after_unix_ms: managerNotAfter } : {}), ...message, request_id: requestID });
        setTimeout(() => socket.write(frame), delay);
      });
      return response;
    },
    close() { for (const client of this.takeoverClients) client.close(); socket.destroy(); },
  };
}

async function takeoverTerminal(client, terminalID, attachmentID) {
  const current = await inspectTerminal(client, terminalID);
  const operationID = `takeover-${terminalID}-${current.controller_epoch}-${attachmentID}`;
  const clientID = client.browserID;
  await client.request({ type: 'terminal.control.prepare', terminal_id: terminalID, generation: 1, operation_id: operationID, client_id: clientID, desired_access: 'takeover', expected_controller_epoch: current.controller_epoch });
  const attachment = await connect(client.harness);
  client.takeoverClients.push(attachment);
  const response = await attachment.request({ type: 'terminal.attach', terminal_id: terminalID, generation: 1, attachment_id: attachmentID, client_id: clientID, intent: 'resume', control_operation_id: operationID, desired_access: 'takeover', expected_controller_epoch: current.controller_epoch });
  return { ...response, terminal: await inspectTerminal(attachment, terminalID) };
}

async function inspectTerminal(client, terminalID) {
	terminalID ||= client.lastTerminalID;
	if (!terminalID) {
		const response = await client.request({ type: 'runtime.inspect' });
		terminalID = response.terminals[0]?.id;
		if (!terminalID) return null;
	}
	client.lastTerminalID = terminalID;
	const response = await client.request({ type: 'terminal.inspect', terminal_id: terminalID });
	return response.terminal;
}

async function renderTerminal(messages) {
  const begin = messages.find(message => message.type === 'terminal.snapshot.begin');
  assert.equal(begin.snapshot_format, 'pandbox.xterm.snapshot.v3');
  assert.equal(begin.vt_profile, 'pandbox.vt.v1');
  assert.equal(begin.vt_state.background, '#030303');
  const terminal = new headless.Terminal({ cols: begin.cols, rows: begin.rows, allowProposedApi: true, scrollback: begin.scrollback ?? 10_000 });
  for (const message of messages) {
    if (message.type === 'terminal.snapshot.chunk') await new Promise(resolveWrite => terminal.write(Buffer.from(message.data, 'base64'), resolveWrite));
    if (message.type === 'terminal.snapshot.resize') terminal.resize(message.cols, message.rows);
    if (message.type === 'terminal.output' && message.cursor > begin.cursor) await new Promise(resolveWrite => terminal.write(Buffer.from(message.data, 'base64'), resolveWrite));
  }
  const lines = Array.from({ length: terminal.buffer.active.length }, (_, index) => terminal.buffer.active.getLine(index).translateToString(true));
  terminal.dispose();
  return lines;
}

async function renderLatestTerminal(messages) {
  let terminal;
  let snapshotCursor = -1;
  for (const message of messages) {
    if (message.type === 'terminal.snapshot.begin') {
      terminal?.dispose();
      terminal = new headless.Terminal({ cols: message.cols, rows: message.rows, allowProposedApi: true, scrollback: message.scrollback ?? 10_000 });
      snapshotCursor = message.cursor;
      continue;
    }
    if (!terminal) continue;
    if (message.type === 'terminal.snapshot.chunk') await new Promise(resolveWrite => terminal.write(Buffer.from(message.data, 'base64'), resolveWrite));
    if (message.type === 'terminal.snapshot.resize') terminal.resize(message.cols, message.rows);
    if (message.type === 'terminal.output' && message.cursor > snapshotCursor) await new Promise(resolveWrite => terminal.write(Buffer.from(message.data, 'base64'), resolveWrite));
    if (message.type === 'terminal.resize' && message.cursor > snapshotCursor) terminal.resize(message.cols, message.rows);
  }
  assert.ok(terminal, 'terminal snapshot was not received');
  const lines = Array.from({ length: terminal.buffer.active.length }, (_, index) => terminal.buffer.active.getLine(index).translateToString(true));
  terminal.dispose();
  return lines;
}

async function renderData(data) {
  const terminal = new headless.Terminal({ cols: 80, rows: 24, allowProposedApi: true, scrollback: 10_000 });
  await new Promise(resolveWrite => terminal.write(data, resolveWrite));
  const lines = Array.from({ length: terminal.buffer.active.length }, (_, index) => terminal.buffer.active.getLine(index).translateToString(true));
  terminal.dispose();
  return lines;
}

async function until(check, timeout = 5_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const result = await check();
    if (result) return result;
    await new Promise(resolveWait => setTimeout(resolveWait, 20));
  }
  throw new Error('condition did not become true before timeout');
}

async function within(promise, timeout, message) {
	let timer;
	try {
		return await Promise.race([
			promise,
			new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(message)), timeout); }),
		]);
	} finally {
		clearTimeout(timer);
	}
}

test('identified cancellation durably fences a late project dispatch', async t => {
 const harness=await startHarness({supervisorPath:join(packageRoot,'test','fake-supervisor.mjs')});t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 const id='project-canceled-before-dispatch',fingerprint='e'.repeat(64);
 await assert.rejects(client.request({type:'execution.cancel',execution_id:id}),error=>error.code==='execution_not_found');
 const canceled=await client.request({type:'execution.cancel',execution_id:id,spec_fingerprint:fingerprint});assert.equal(canceled.execution.status,'canceled');
 const persisted=JSON.parse(await readFile(join(harness.stateDir,'executions',`${id}.json`),'utf8'));assert.equal(persisted.reason,'canceled_before_dispatch');
 const late=await client.request({type:'execution.start',execution_id:id,spec_fingerprint:fingerprint,argv:['/bin/bash','-c','touch late-setup'],working_dir:harness.workspace});assert.equal(late.execution.status,'canceled');
 await assert.rejects(readFile(join(harness.workspace,'late-setup')),/ENOENT/);
 await assert.rejects(client.request({type:'execution.start',execution_id:id,spec_fingerprint:'f'.repeat(64),argv:['/bin/true']}),error=>error.code==='execution_conflict');
 const inspected=await client.request({type:'execution.inspect',execution_id:id});assert.equal(inspected.execution.status,'canceled');assert.equal(inspected.execution.latest_cursor,0);
});

test('output grants preserve operation receipts across restart and reject foreign or stale allocation', async t => {
  const harness = await startHarness({ outputAllocationBytes: 0 });
  t.after(async () => { await harness.agent.close({ terminate: true }); await harness.close(); });
  let client = await connect(harness);
  const request = { type: 'output.storage.allocate', owner_id: 'owner', operation_id: 'allocation-one', sequence: 1, allocated_bytes: 4 * 1024 * 1024 };
  await assert.rejects(client.request({ ...request, owner_id: 'foreign' }), /owner/i);
  const first = await client.request(request);
  assert.equal(first.storage.allocated_bytes, request.allocated_bytes);
  client.close();
  await harness.agent.close({ terminate: true });
  harness.agent = await startAgent({ skipCgroupProbe: true, processProfile: testProcessProfile(), outputOwner: 'owner', stateDir: harness.stateDir, workspace: harness.workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  client = await connect(harness); t.after(() => client.close());
  const replay = await client.request(request);
  assert.deepEqual(replay.storage, first.storage);
  await assert.rejects(client.request({ ...request, allocated_bytes: 8 * 1024 * 1024 }), /conflict/i);
  await client.request({ ...request, operation_id: 'allocation-two', sequence: 2, allocated_bytes: 8 * 1024 * 1024 });
  await assert.rejects(client.request(request), /stale/i);
  const current = await client.request({ type: 'output.storage.inspect', owner_id: 'owner' });
  assert.equal(current.storage.allocated_bytes, 8 * 1024 * 1024);
});

test('completed output checkpoint preserves result, gap and execution identity after eviction and restart', async t => {
  if (!await requireWritableTestCgroup(t)) return;
  const harness = await startHarness({ outputAllocationBytes: 4 << 20 });
  t.after(async () => { await harness.agent.close({ terminate: true }); await harness.close(); });
  let client = await connect(harness);
  const initialAllocation = await client.request({ type: 'output.storage.allocate', owner_id: 'owner', operation_id: 'reserve-output-history', sequence: 1, allocated_bytes: 4 << 20 });
  assert.equal(initialAllocation.storage.allocated_bytes, 4 << 20);
  const request = { type: 'execution.start', execution_id: 'retired-output', spec_fingerprint: 'a'.repeat(64), argv: ['/bin/sh', '-c', 'echo effect >> once; printf x'], working_dir: harness.workspace };
  await client.request(request);
  const completed = await until(async () => {
    const execution = (await client.request({ type: 'execution.inspect', execution_id: request.execution_id })).execution;
    return execution.status === 'succeeded' && execution.output_complete && execution;
  });
  const original = await client.request({ type: 'execution.subscribe', execution_id: request.execution_id, after_cursor: 0 });
  assert.deepEqual(original.output.chunks.map(chunk => Buffer.from(chunk.data, 'base64').toString()), ['x'], `completed execution has no durable output; execution=${JSON.stringify(completed)}; replay=${JSON.stringify(original.output)}`);
  const durable = JSON.parse(await readFile(join(harness.stateDir, 'executions', `${request.execution_id}.json`), 'utf8'));
  assert.deepEqual({ earliest_cursor: durable.earliest_cursor, latest_cursor: durable.latest_cursor, output_truncated: durable.output_truncated }, { earliest_cursor: 1, latest_cursor: 1, output_truncated: false });
  client.close();
  await harness.agent.close({ terminate: true });
  harness.agent = await startAgent({ skipCgroupProbe: true, processProfile: testProcessProfile(), outputOwner: 'owner', stateDir: harness.stateDir, workspace: harness.workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
  client = await connect(harness);
  const restored = await client.request({ type: 'execution.subscribe', execution_id: request.execution_id, after_cursor: 0 });
  const storage = await client.request({ type: 'output.storage.inspect', owner_id: 'owner' });
  const restoredCursor = await readFile(join(harness.stateDir, 'execution-output', request.execution_id, 'cursor.json'), 'utf8').catch(error => `unavailable:${error.code}`);
  assert.deepEqual(restored.output.chunks.map(chunk => Buffer.from(chunk.data, 'base64').toString()), ['x'], `restart before eviction preserves unread output; execution=${JSON.stringify(restored.execution)}; replay=${JSON.stringify(restored.output)}; storage=${JSON.stringify(storage.storage)}; cursor=${restoredCursor}`);
  const allocation = { type: 'output.storage.allocate', owner_id: 'owner', operation_id: 'retire-output', sequence: 2, allocated_bytes: 0, reclaim_execution_id: request.execution_id, reclaim_cursor: 1 };
  const released = await client.request(allocation);
  assert.equal(released.storage.retained_bytes, 0);
  for (let restart = 0; restart < 2; restart++) {
    if (restart) {
      client.close();
      await harness.agent.close({ terminate: true });
      harness.agent = await startAgent({ skipCgroupProbe: true, processProfile: testProcessProfile(), outputOwner: 'owner', stateDir: harness.stateDir, workspace: harness.workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
      client = await connect(harness);
    }
    const replay = await client.request(request);
    assert.equal(replay.execution.status, 'succeeded');
    assert.equal(replay.execution.exit_code, 0);
    assert.notEqual(replay.execution.output_unavailable, true);
    const page = (await client.request({ type: 'execution.subscribe', execution_id: request.execution_id, after_cursor: 0 })).output;
    assert.equal(page.earliest_cursor, 2); assert.equal(page.latest_cursor, 1);
    assert.equal(page.next_cursor, 1); assert.equal(page.gap, true); assert.equal(page.has_more, false);
    assert.deepEqual(page.chunks, []);
    assert.equal((await client.request(allocation)).storage.retained_bytes, 0);
    await assert.rejects(client.request({ ...request, spec_fingerprint: 'b'.repeat(64) }), error => error.code === 'execution_conflict');
    assert.equal(await readFile(join(harness.workspace, 'once'), 'utf8'), 'effect\n');
  }
  client.close();
});


test('restored terminal executions reclaim journals through the real allocation protocol', async t => {
  const harness = await startHarness({ outputAllocationBytes: 4 << 20 });
  t.after(async () => { await harness.agent.close({ terminate: true }); await harness.close(); });
  await harness.agent.close();
  const store = await ExecutionJournalStore.open(join(harness.stateDir, 'execution-output'), { limit: 4 << 20 });
  const journal = await store.create('restored-complete');
  await journal.append('stdout', Buffer.from('retained'));
  const execution = { id: journal.id, spec_fingerprint: 'c'.repeat(64), status: 'succeeded', output_complete: true, output_barrier: true, exit_code: 0, latest_cursor: 1, earliest_cursor: 1, output_scope: 'execution' };
  await atomicJSONForTest(join(harness.stateDir, 'executions', `${journal.id}.json`), execution);
  const restart = async () => {
    harness.agent = await startAgent({ skipCgroupProbe: true, processProfile: testProcessProfile(), outputOwner: 'owner', outputAllocationBytes: 4 << 20, stateDir: harness.stateDir, workspace: harness.workspace, supervisorPath, installationID: 'installation-test', sessionID: 'session-test', role: 'workspace' });
    return connect(harness);
  };
  let client = await restart();
  const allocation = { type: 'output.storage.allocate', owner_id: 'owner', operation_id: 'reclaim-restored', sequence: 1, allocated_bytes: 0, reclaim_execution_id: journal.id, reclaim_cursor: 1 };
  assert.equal((await client.request(allocation)).storage.retained_bytes, 0);
  assert.equal((await client.request({ type: 'runtime.diagnostics', after_sequence: 0 })).metrics.output_truncations_total, 1);
  client.close(); await harness.agent.close();
  client = await restart(); t.after(() => client.close());
  assert.equal((await client.request(allocation)).storage.retained_bytes, 0);
  const page = (await client.request({ type: 'execution.subscribe', execution_id: journal.id, after_cursor: 0 })).output;
  assert.equal(page.gap, true); assert.equal(page.next_cursor, 1); assert.equal(page.has_more, false);
  const replay = await client.request({ type: 'execution.start', execution_id: journal.id, spec_fingerprint: execution.spec_fingerprint, argv: ['/bin/false'], working_dir: harness.workspace });
  assert.equal(replay.execution.status, 'succeeded'); assert.equal(replay.execution.exit_code, 0);
  assert.notEqual(replay.execution.output_unavailable, true);
});

test('EAGAIN at the trusted supervisor spawn boundary completes explicitly and preserves control diagnostics', {timeout:15000}, async t => {
 const harness=await startHarness({spawnSupervisor:()=>{throw Object.assign(new Error('PRIVATE_CANARY'),{code:'EAGAIN',errno:-11,syscall:'spawn /private/PRIVATE_CANARY'});}});
 t.after(()=>harness.close());const client=await connect(harness);t.after(()=>client.close());
 await assert.rejects(client.request({type:'execution.start',execution_id:'injected-eagain',spec_fingerprint:'e'.repeat(64),argv:['/bin/true'],working_dir:harness.workspace}),e=>e.code==='execution_start_failed');
 const execution=(await client.request({type:'execution.inspect',execution_id:'injected-eagain'})).execution;
 assert.equal(execution.status,'failed');assert.equal(execution.reason,'spawn_failed');assert.equal(execution.output_complete,true);assert.equal(execution.resource_state,'drained');
 const diagnostics=await until(async()=>{const d=await client.request({type:'runtime.diagnostics',after_sequence:0});return d.audit.events.some(e=>e.action==='diagnostic_snapshot_part'&&e.resource_id==='injected-eagain')&&d;},10000);
 const event=diagnostics.audit.events.find(e=>e.action==='execution_ended'&&e.resource_id==='injected-eagain');
 assert.equal(event.diagnostic.error_code,'EAGAIN');assert.equal(event.diagnostic.errno,-11);assert.equal(event.diagnostic.syscall,'spawn');
 assert.ok(!JSON.stringify(diagnostics).includes('PRIVATE_CANARY'));
 assert.ok((await client.request({type:'runtime.inspect'})).executions);
});

test('sandbox metadata subscription completes its snapshot without an RPC reply', {timeout:10_000}, async t => {
 const harness=await startHarness();t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 client.notify({type:'sandbox.subscribe'});
 await until(async()=>client.messages.some(message=>message.type==='sandbox.snapshot.end'));
 assert.deepEqual(client.messages.filter(message=>message.type.startsWith('sandbox.snapshot.')).map(message=>message.type),['sandbox.snapshot.begin','sandbox.snapshot.end']);
 assert.ok((await client.request({type:'runtime.inspect'})).runtime);
});

test('Claude observer reaches idle through runtime and supervisor with the payload UID', { timeout: 35_000 }, async t => {
 if (!await requireWritableTestCgroup(t)) return;
 let writes = 0;
 const harness = await startHarness({persistTerminal: async (filename,value) => { writes++; await atomicJSONForTest(filename,value); }}); t.after(() => harness.close());
 const client = await connect(harness); t.after(() => client.close());
 const fixture = join(harness.workspace, 'claude-hook-fixture.mjs');
 const pidFile = join(harness.workspace, 'claude.pid');
 await writeFile(fixture, `import net from 'node:net';
import {readFile,writeFile} from 'node:fs/promises';
const stat=await readFile('/proc/'+process.pid+'/stat','utf8');
const identity=process.pid+':'+stat.slice(stat.lastIndexOf(')')+2).split(' ')[19];
await writeFile(${JSON.stringify(pidFile)},String(process.pid));
function hook(type){const socket=net.connect(process.env.PANDBOX_CLAUDE_OBSERVER_SOCKET);socket.on('connect',()=>socket.end(JSON.stringify({hook_event_name:type,session_id:'12345678-1234-1234-1234-123456789abc',model:'claude-sonnet',process_identity:identity,time:Date.now()})+'\\n'));}
hook('SessionStart');
process.on('SIGUSR1',()=>hook('UserPromptSubmit'));
setInterval(()=>{},1000);`);
 const opened = await client.request({type:'terminal.open',terminal_id:'claude-real',generation:1,operation_id:'claude-real-open',launch_kind:'claude',argv:['/bin/bash','-c','"$1" "$2"; exec /bin/bash','fixture',process.execPath,fixture],working_dir:harness.workspace});
 assert.notEqual(opened.terminal.status,'ended');
 const observed = await until(async()=>{ const terminal = await inspectTerminal(client,'claude-real'); return terminal.agent?.activity==='idle' ? terminal : null; },10000);
 assert.equal(observed.agent.model,'claude-sonnet');
 assert.equal(observed.agent.binding_state,'bound');
 assert.equal(observed.agent.observer_state,'available');
 assert.ok(observed.payload_pid>0);
 client.notify({type:'sandbox.subscribe'});
 await until(async()=>client.messages.some(message=>message.type==='sandbox.snapshot.end'));
 await client.request({type:'terminal.attach', terminal_id:'claude-real', generation:1, attachment_id:'claude-owner', client_id:'claude-client', intent:'attach'});
 await new Promise(resolve=>setTimeout(resolve,100));
 const baseline = writes;
 const publications = () => client.messages.filter(message=>message.type==='terminal.state').length;
 const published = publications();
 const quietFrom = client.messages.length;
 // Two of the observer's 1 s liveness checks, then the next 5 s sandbox
 // heartbeat: an idle observer must stay silent across both.
 await new Promise(resolve=>setTimeout(resolve,2100));
 await until(()=>client.messages.slice(quietFrom).some(message=>message.type==='sandbox.heartbeat'&&message.agents.includes('claude-real')),6000).catch(()=>assert.fail('quiet Claude must confirm liveness through sandbox metadata'));
 assert.equal(writes,baseline,'idle observer must not persist');
 assert.equal(publications(),published,'idle observer must not publish');
 const fresh = await inspectTerminal(client,'claude-real');
 assert.ok(Date.now()-Date.parse(fresh.agent.observed_at)<1000,'live snapshot stays fresh for UI');
 assert.equal(fresh.agent.revision,observed.agent.revision);
 const input = async data => {
   const terminal = await inspectTerminal(client,'claude-real');
   await client.request({type:'terminal.input',terminal_id:'claude-real',generation:1,attachment_id:'claude-owner',controller_epoch:terminal.controller_epoch,data:Buffer.from(data).toString('base64')});
   return (await inspectTerminal(client,'claude-real')).agent;
 };
 for (const data of ['\x1b[A','\x1b[200~pasted text\x1b[201~','\x1b[<0;10;20M']) {
   assert.equal((await input(data)).activity,'idle');
 }
 assert.equal((await input('\x1b')).status_reason_code,'interrupt_pending');
 const pid=Number(await readFile(pidFile,'utf8'));
 process.kill(pid,'SIGUSR1');
 await until(async()=>{const value=await inspectTerminal(client,'claude-real');return value.agent?.activity==='working';});
 process.kill(pid,'SIGKILL');
 const degraded=await until(async()=>{const value=await inspectTerminal(client,'claude-real');return value.agent?.status_reason_code==='agent_process_unavailable'&&value;});
 assert.equal(degraded.status,'running');
 assert.equal(degraded.agent.activity,'unknown');
 assert.equal(degraded.agent.observer_state,'degraded');
});

test('terminal early rejection and immediate exit stay ended through supervisor and repeated close', { timeout: 30_000 }, async t => {
 if (!await requireWritableTestCgroup(t)) return;
 const harness=await startHarness();t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 for(const kind of ['terminal','codex','claude']) {
  const id='early-'+kind;
  const opened=await client.request({type:'terminal.open',terminal_id:id,generation:1,operation_id:'open-'+id,launch_kind:kind,argv:['/bin/true'],working_dir:join(harness.workspace,'absent')});
  assert.equal(opened.terminal.status,'ended',JSON.stringify(opened.terminal));
  assert.equal(opened.terminal.end_reason,'start_failed');
  assert.equal(opened.terminal.payload_pid,0);
  for(let i=0;i<2;i++) {
   const closed=await client.request({type:'terminal.terminate',terminal_id:id,generation:1,operation_id:'close-'+id,close_after_end:true});
   assert.equal(closed.terminal.status,'ended');assert.equal(closed.terminal.end_reason,'start_failed');
  }
  const fast='fast-'+kind;
  await client.request({type:'terminal.open',terminal_id:fast,generation:1,operation_id:'open-'+fast,launch_kind:kind,argv:['/bin/true'],working_dir:harness.workspace});
  const finished = await until(async()=>{const value=await inspectTerminal(client,fast);return value.status==='ended'&&value;});
  assert.ok(finished.payload_pid>0,JSON.stringify(finished));
  assert.equal(finished.end_reason,'shell_exited');
  const closed=await client.request({type:'terminal.terminate',terminal_id:fast,generation:1,operation_id:'close-'+fast,close_after_end:true});
  assert.equal(closed.terminal.status,'ended');
 }
});

test('force close drains only the selected terminal and preserves sibling processes and files', {timeout:30_000}, async t=>{
 if(!await requireWritableTestCgroup(t))return;
 const harness=await startHarness();t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 const marker=join(harness.workspace,'keep.txt');await writeFile(marker,'keep');
 for(const id of ['force-target','force-sibling']){
  const result=await client.request({type:'terminal.open',terminal_id:id,generation:1,operation_id:'open-'+id,argv:['/bin/bash','-c','trap "" TERM; while :; do sleep 1; done'],working_dir:harness.workspace});
  assert.equal(result.terminal.status,'running');
 }
 await client.request({type:'terminal.terminate',terminal_id:'force-target',generation:1,operation_id:'close-force',close_after_end:true,force:true});
 const ended=await until(async()=>{const value=await inspectTerminal(client,'force-target');return value.status==='ended'&&value;},5000);
 assert.equal(ended.closed,true);
 for(let i=0;i<2;i++)assert.equal((await client.request({type:'terminal.terminate',terminal_id:'force-target',generation:1,operation_id:'close-force',close_after_end:true,force:true})).terminal.status,'ended');
 const sibling=await inspectTerminal(client,'force-sibling');assert.equal(sibling.status,'running');process.kill(sibling.payload_pid,0);
 assert.equal(await readFile(marker,'utf8'),'keep');
});

test('shared channel routes concurrent logical requests through real agent authority', {timeout:10_000}, async t=>{
 const harness=await startHarness();t.after(()=>harness.close());const client=await connect(harness);t.after(()=>client.close());
 const runtime=JSON.parse(await readFile(join(harness.stateDir,'runtime.json'),'utf8'));
 const claimed=await client.request({type:'authority.claim',generation:1,revision:1,not_after_unix_ms:Date.now()+60_000});assert.equal(claimed.generation,1);
 const request=channel_id=>client.request({type:'channel.message',channel_id,payload:{type:'runtime.inspect'}});
 const replies=await Promise.all([request('metadata'),request('execution'),request('relay')]);assert.equal(replies.length,3);for(const reply of replies)assert.equal(reply.runtime.incarnation,runtime.incarnation);
 await assert.rejects(client.request({type:'channel.message',channel_id:'execution',payload:{type:'execution.read',execution_id:'absent',after_cursor:0}}),error=>error.code==='execution_not_found');
 assert.equal((await request('relay')).runtime.incarnation,runtime.incarnation);
 const metrics=(await client.request({type:'runtime.diagnostics',after_sequence:0})).metrics;assert.equal(metrics.bridge_connections,1);assert.equal(metrics.logical_channels,3);assert.equal(metrics.logical_queue_items,0);

});

test('output capacity pressure requests growth before evicting retained history', { timeout: 15_000 }, async t => {
  let child;
  let pending = 0;
  const harness = await startHarness({
    outputAllocationBytes: JOURNAL_CHARGE + 2 * SEGMENT_CHARGE,
    spawnSupervisor: (_path, args, options) => {
      child = spawn(process.execPath, [join(packageRoot, 'test', 'fake-supervisor.mjs'), ...args], options);
      return child;
    },
    onExecutionOutputQueueState: (_id, state) => { pending = state.pendingItems; },
  });
  t.after(() => harness.close());
  const client = await connect(harness);
  t.after(() => client.close());
  const id = 'pressure-growth';
  await client.request({ type: 'execution.start', execution_id: id, spec_fingerprint: 'c'.repeat(64), argv: ['fixture-pressure'], working_dir: harness.workspace });
  await client.request({ type: 'execution.subscribe', execution_id: id, after_cursor: 0 });
  const data = Buffer.alloc(64 << 10, 'q');
  for (let i = 0; i < 4; i++) {
    child.stdout.emit('data', data);
    await until(async () => pending === 0);
  }
  child.stdout.emit('data', data);
  const pressure = await until(async () => client.messages.find(message => message.type === 'execution.state' && message.execution?.output_pending_bytes > 0));
  assert.equal(pressure.execution.output_pending_bytes, data.length);
  assert.equal(pressure.execution.output_truncated, false);
  await client.request({ type: 'output.storage.allocate', owner_id: 'owner', operation_id: 'pressure-growth-grant', sequence: 1, allocated_bytes: JOURNAL_CHARGE + 8 * SEGMENT_CHARGE });
  await until(async () => pending === 0);
  const replay = await client.request({ type: 'execution.read', execution_id: id, after_cursor: 0 });
  assert.equal(replay.output.gap, false);
  assert.equal(replay.execution.output_truncated, false);
  assert.equal(replay.output.chunks.reduce((n, chunk) => n + Buffer.from(chunk.data, 'base64').length, 0), 5 * data.length);
});

test('Claude window hints enter only trusted execution environment and malformed hints cannot block payloads', {timeout:30000}, async t => {
 const warnings=[];
 for(const logger of [undefined,{warn:(...args)=>warnings.push(args)}]) {
 const harness=await startHarness({supervisorPath:join(packageRoot,'test/fake-supervisor.mjs'),logger});
 t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 const valid={model:'main',window:1000000};
 for(const [i,hint] of [valid,undefined,{model:'main',window:-1},{model:'main',window:'1000000'},null].entries()) {
  const id='window-hint-'+i;
  await client.request({type:'execution.start',execution_id:id,spec_fingerprint:'a'.repeat(64),argv:['fixture-claude-window'],working_dir:harness.workspace,claude_window:hint});
  await until(async()=>(await client.request({type:'execution.inspect',execution_id:id})).execution.output_complete);
  const replay=await client.request({type:'execution.read',execution_id:id,after_cursor:0});
  assert.equal(replay.execution.status,'succeeded');
  const stdout=replay.output.chunks.filter(c=>c.stream==='stdout').map(c=>Buffer.from(c.data,'base64').toString()).join('');
  assert.equal(stdout,i===0 ? JSON.stringify(valid) : 'absent');
 }
 const diagnostics=await client.request({type:'runtime.diagnostics',after_sequence:0});
 const invalid=diagnostics.audit.events.filter(event=>event.action==='claude_context_unavailable'&&event.reason==='invalid_window_hint');
 assert.deepEqual(invalid.map(event=>event.resource_id).sort(),['window-hint-2','window-hint-3','window-hint-4']);
 await assert.rejects(client.request({type:'execution.start',execution_id:'untrusted-window',spec_fingerprint:'b'.repeat(64),argv:['fixture-claude-window'],working_dir:harness.workspace,environment:{PANDBOX_CLAUDE_CONTEXT_WINDOW:JSON.stringify(valid)}}),/environment is invalid/);
 }
 assert.equal(warnings.filter(([message])=>message==='Invalid Claude context window hint ignored').length,3);
});

test('Claude metadata shares durable execution replay and the completion boundary', {timeout:30000}, async t => {
 const harness=await startHarness({supervisorPath:join(packageRoot,"test/fake-supervisor.mjs")});t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 const context={model:'claude-fable-5[1m]',used:100000,window:1000000,threshold:400000,percentage_base:'threshold',limit:400000,percentage:25};
 const compact={type:'compact',occurrence_id:'12345678-1234-1234-1234-123456789abc',trigger:'auto',threshold:400000,before_tokens:410000};
 await client.request({type:'execution.start',execution_id:'claude-metadata',spec_fingerprint:'a'.repeat(64),argv:['fixture-claude-context',JSON.stringify([{type:'context',context},compact])],working_dir:harness.workspace});
 let execution;
 await until(async()=>{execution=(await client.request({type:'execution.inspect',execution_id:'claude-metadata'})).execution;return execution.output_complete;});
 assert.equal(execution.status,'succeeded');assert.deepEqual(execution.claude_context,context);
 const replay=await client.request({type:'execution.subscribe',execution_id:'claude-metadata',after_cursor:0});
 const events=replay.output.chunks.filter(event=>event.stream==='claude').map(event=>JSON.parse(Buffer.from(event.data,'base64')));
 assert.deepEqual(events,[{type:'context',context},compact]);
 assert.equal(replay.output.chunks.filter(event=>event.stream==='stdout').map(event=>Buffer.from(event.data,'base64').toString()).join(''),'native-output');
 assert.deepEqual(replay.execution.claude_context,context);
});

test('an unavailable Claude context channel cannot fail payload execution', {timeout:30000}, async t => {
 const harness=await startHarness({
  supervisorPath:join(packageRoot,'test/fake-supervisor.mjs'),
  openClaudeContextChannel:async()=>{throw Object.assign(new Error('fixture read-only directory'),{code:'EACCES'});},
 });t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 await client.request({type:'execution.start',execution_id:'context-unavailable',spec_fingerprint:'b'.repeat(64),argv:['fixture-claude-context','[]'],working_dir:harness.workspace});
 let execution;
 await until(async()=>{execution=(await client.request({type:'execution.inspect',execution_id:'context-unavailable'})).execution;return execution.output_complete;});
 assert.equal(execution.status,'succeeded');assert.equal(execution.claude_context,undefined);
 const replay=await client.request({type:'execution.subscribe',execution_id:'context-unavailable',after_cursor:0});
 assert.equal(replay.output.chunks.map(event=>Buffer.from(event.data,'base64').toString()).join(''),'native-output');
 const diagnostics=await client.request({type:'runtime.diagnostics',after_sequence:0});
 assert(diagnostics.audit.events.some(event=>event.action==='claude_context_unavailable'&&event.resource_id==='context-unavailable'));
});

test('Claude compact journal keeps the first occurrence and drops identical or conflicting repeats', {timeout:30000}, async t => {
 const harness=await startHarness({supervisorPath:join(packageRoot,'test/fake-supervisor.mjs')});t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 const first={type:'compact',occurrence_id:'12345678-1234-1234-1234-123456789abc',trigger:'auto',threshold:400000,before_tokens:410000};
 const second={...first,occurrence_id:'22345678-1234-1234-1234-123456789abc',trigger:'manual',threshold:null};
 const events=[first,first,{...first,trigger:'manual',before_tokens:900000},second,{...first,after_tokens:1}];
 await client.request({type:'execution.start',execution_id:'claude-dedup',spec_fingerprint:'c'.repeat(64),argv:['fixture-claude-context',JSON.stringify(events)],working_dir:harness.workspace});
 let execution;
 await until(async()=>{execution=(await client.request({type:'execution.inspect',execution_id:'claude-dedup'})).execution;return execution.output_complete;});
 assert.equal(execution.status,'succeeded');
 for(const type of ['execution.read','execution.subscribe']) {
  const replay=await client.request({type,execution_id:'claude-dedup',after_cursor:0});
  assert.deepEqual(replay.output.chunks.filter(c=>c.stream==='claude').map(c=>JSON.parse(Buffer.from(c.data,'base64'))),[first,second]);
  assert.equal(replay.output.chunks.filter(c=>c.stream==='stdout').map(c=>Buffer.from(c.data,'base64').toString()).join(''),'native-output');
  assert.equal(replay.execution.latest_cursor,3);
 }
});

test('Claude compact notices are bounded per execution while context still updates', {timeout:30000}, async t => {
 const warnings=[];
 const harness=await startHarness({supervisorPath:join(packageRoot,'test/fake-supervisor.mjs'),claudeCompactsPerExecution:2,logger:{warn:(...args)=>warnings.push(args)}});t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 const compacts=[1,2,3,4].map(i=>({type:'compact',occurrence_id:i+'2345678-1234-1234-1234-123456789abc',trigger:'manual',threshold:null}));
 const context={used:1000,window:null,threshold:400000,percentage_base:'threshold',limit:null,percentage:null};
 await client.request({type:'execution.start',execution_id:'claude-compact-limit',spec_fingerprint:'d'.repeat(64),argv:['fixture-claude-context',JSON.stringify([...compacts,{type:'context',context}])],working_dir:harness.workspace});
 let execution;
 await until(async()=>{execution=(await client.request({type:'execution.inspect',execution_id:'claude-compact-limit'})).execution;return execution.output_complete;});
 const replay=await client.request({type:'execution.read',execution_id:'claude-compact-limit',after_cursor:0});
 assert.deepEqual(replay.output.chunks.filter(c=>c.stream==='claude').map(c=>JSON.parse(Buffer.from(c.data,'base64'))),[compacts[0],compacts[1],{type:'context',context}]);
 assert.equal(warnings.filter(([message])=>message==='Claude compact notices limited').length,1);
});

async function guideHarness(t, environment = {}) {
 const root=await mkdtemp(join(tmpdir(),'pandbox-guide-'));
 // CI has a read-only home and no filesystem override capabilities. Map only
 // the helper's trusted root into this disposable, payload-writable fixture.
 if(process.getuid?.()===0)await chmod(root,0o777);
 const destinations=[join(root,'codex','AGENTS.md'),join(root,'claude','CLAUDE.md')];
 const payload = {uid:1000,gid:1000,encoding:'utf8'};
 const readInstructions = () => JSON.parse(execFileSync(process.execPath, ['-e', 'process.stdout.write(JSON.stringify(process.argv.slice(1).map(file=>require("node:fs").readFileSync(file,"utf8"))))', ...destinations], payload));
 const resetInstructions = () => execFileSync(process.execPath, ['-e', 'for(const file of process.argv.slice(1))require("node:fs").writeFileSync(file,"User sentinel\\n")', ...destinations], payload);
 t.after(async()=>{
  execFileSync(process.execPath, ['-e', 'for(const path of process.argv.slice(1))require("node:fs").rmSync(path,{recursive:true,force:true})', ...destinations.map(dirname)], payload);
  await rm(root,{recursive:true,force:true});
 });
 const profile=testProcessProfile();
 profile.environment={CODEX_HOME:join(profile.home,'codex'),CLAUDE_CONFIG_DIR:join(profile.home,'claude'),...environment};
 const harness=await startHarness({processProfile:profile,fileHelperPath,supervisorPath:join(packageRoot,'test/fake-supervisor.mjs'),environmentContextDir:join(root,'public'),spawnFileHelper:(path,args,options)=>{
  assert.equal(args[0],'agent-guide');
  const mapped=[...args],index=mapped.indexOf('-root');assert.equal(mapped[index+1],profile.home);mapped[index+1]=root;
  return spawn(path,mapped,options);
 }});
 t.after(()=>harness.close());
 const client=await connect(harness);t.after(()=>client.close());
 return {...harness,root,destinations,payload,readInstructions,resetInstructions,client};
}

test('project context accepts the browser from the frozen process profile', async t => {
 const unitBrowsers = `/opt/pandbox/environment/units/${'a'.repeat(64)}/browsers`;
 const {client, stateDir} = await guideHarness(t, {PLAYWRIGHT_BROWSERS_PATH:unitBrowsers});
 const context={version:1,revision:1,sandbox_id:'session-test',installation_id:'installation-test',workspace:'/workspace/repo',tools:[],services:[],preparation:{state:'succeeded'}};
 await client.request({type:'environment.context',context:{...context,browser_path:unitBrowsers}});
 const otherBrowsers = `/opt/pandbox/environment/units/${'b'.repeat(64)}/browsers`;
 await assert.rejects(client.request({type:'environment.context',context:{...context,revision:2,browser_path:otherBrowsers}}),
   {code:'environment_context_invalid'});
 const published = JSON.parse(await readFile(join(stateDir,'environment-context.json'),'utf8'));
 assert.equal(published.browser_path, unitBrowsers);
});

test('environment guides reach both agents on context delivery and every terminal/headless launch', {timeout:30000}, async t => {
 const {destinations,readInstructions,resetInstructions,client,...harness}=await guideHarness(t);
 const context={version:1,revision:1,sandbox_id:'session-test',installation_id:'installation-test',workspace:'/workspace/repo',tools:[],services:[],preparation:{state:'not_configured'}};
 await client.request({type:'environment.context',context});
 const verify=async()=>{
  const values=readInstructions();
  assert.equal(values[0],values[1]);assert.match(values[0],/\/run\/pandbox\/environment.md/);
  assert(values.every(value=>value.includes('User sentinel')&&value.split('pandbox-environment:start').length===2));
 };
 for(const value of readInstructions())assert.match(value,/pandbox-environment:start/);
 resetInstructions();
 for(const [index,kind] of ['terminal','codex','claude'].entries()) {
  await client.request({type:'terminal.open',terminal_id:'guide-'+kind,generation:1,operation_id:'open-guide-'+kind,launch_kind:kind,argv:['/bin/sh'],cols:80,rows:24});
  await verify();
  await client.request({type:'terminal.terminate',terminal_id:'guide-'+kind,generation:1});
  resetInstructions();
  await client.request({type:'execution.start',execution_id:'guide-exec-'+kind,spec_fingerprint:String(index+1).repeat(64),argv:[kind],working_dir:harness.workspace});
  await verify();
  await client.request({type:'execution.cancel',execution_id:'guide-exec-'+kind});
  resetInstructions();
 }
});

test('guide refresh restores a removed block in sandboxes with API connections without a failure audit', {timeout:30000}, async t => {
 const {readInstructions,resetInstructions,client,...harness}=await guideHarness(t);
 const connection={id:'api-'+'a'.repeat(32),name:'Notes',base_url:'https://api.example/rest',revision:1,documentation_base64:Buffer.from('# Docs\n').toString('base64')};
 await client.request({type:'environment.context',context:{version:1,revision:1,sandbox_id:'session-test',installation_id:'installation-test',workspace:'/workspace/repo',tools:[],services:[],preparation:{state:'not_configured'},api_connections:[connection]}});
 const delivered=readInstructions();
 assert.match(delivered[0],/API connections: see \/run\/pandbox\/environment.md/);
 resetInstructions();
 await client.request({type:'terminal.open',terminal_id:'guide-api',generation:1,operation_id:'open-guide-api',launch_kind:'terminal',argv:['/bin/sh'],cols:80,rows:24});
 // The refreshed block precedes the user's content exactly as delivered.
 assert.deepEqual(readInstructions(),delivered.map(value=>value+'User sentinel\n'));
 await client.request({type:'terminal.terminate',terminal_id:'guide-api',generation:1});
 resetInstructions();
 await client.request({type:'execution.start',execution_id:'guide-api-exec',spec_fingerprint:'d'.repeat(64),argv:['codex'],working_dir:harness.workspace});
 assert(readInstructions().every(value=>value.includes('API connections: see /run/pandbox/environment.md')));
 await client.request({type:'execution.cancel',execution_id:'guide-api-exec'});
 const failures=(await client.request({type:'runtime.diagnostics',after_sequence:0})).audit.events.filter(e=>e.action==='agent_environment_guide_failed');
 assert.deepEqual(failures,[]);
});

for(const fault of ['symlink','oversized'])test(`unsafe ${fault} Claude instructions cannot lock out launches or healthy guides`,{timeout:30000},async t=>{
 const {root,destinations,payload,readInstructions,resetInstructions,client,...harness}=await guideHarness(t);
 const userScript=(program,args=[])=>execFileSync(process.execPath,['-e',program,...args],payload);
 const context={version:1,revision:1,sandbox_id:'session-test',installation_id:'installation-test',workspace:'/workspace/repo',tools:[],services:[],preparation:{state:'not_configured'}};
 await client.request({type:'environment.context',context});
 const privateFile=join(root,'PRIVATE_CANARY');
 userScript('require("fs").writeFileSync(process.argv[1],"PRIVATE_CANARY")',[privateFile]);
 if(fault==='symlink')userScript('const fs=require("fs");fs.unlinkSync(process.argv[1]);fs.symlinkSync(process.argv[2],process.argv[1])',[destinations[1],privateFile]);
 else userScript('require("fs").writeFileSync(process.argv[1],"X".repeat(32769))',[destinations[1]]);
 await client.request({type:'environment.context',context:{...context,revision:2}});
 for(const [index,kind]of ['terminal','codex','claude'].entries()){
  userScript('require("fs").writeFileSync(process.argv[1],"User sentinel")',[destinations[0]]);
  await client.request({type:'terminal.open',terminal_id:'unsafe-'+kind,generation:1,operation_id:'open-unsafe-'+kind,launch_kind:kind,argv:['/bin/sh'],cols:80,rows:24});
  assert.match(readInstructions()[0],/pandbox-environment:start/);
  await client.request({type:'terminal.terminate',terminal_id:'unsafe-'+kind,generation:1});
  userScript('require("fs").writeFileSync(process.argv[1],"User sentinel")',[destinations[0]]);
  await client.request({type:'execution.start',execution_id:'unsafe-exec-'+kind,spec_fingerprint:String(index+1).repeat(64),argv:[kind],working_dir:harness.workspace});
  assert.match(readInstructions()[0],/pandbox-environment:start/);
  await client.request({type:'execution.cancel',execution_id:'unsafe-exec-'+kind});
 }
 assert.equal(userScript('process.stdout.write(require("fs").readFileSync(process.argv[1],"utf8"))',[privateFile]),'PRIVATE_CANARY');
 const events=(await client.request({type:'runtime.diagnostics',after_sequence:0})).audit.events.filter(e=>e.action==='agent_environment_guide_failed');
 assert(events.length>=7);assert(events.every(e=>e.resource_id==='claude'&&e.reason==='file_operation_failed'));
 assert(!JSON.stringify(events).includes(root));assert(!JSON.stringify(events).includes('PRIVATE_CANARY'));
 // The fixture remains private; remove its payload-owned file before root teardown.
 userScript('require("fs").unlinkSync(process.argv[1])',[privateFile]);
});

async function waitForMessage(client, predicate, timeout = 10_000) {
	const deadline = Date.now() + timeout;
	for (;;) {
		const found = client.messages.map(message => message.type === 'channel.message' ? message.payload : message).find(predicate);
		if (found) return found;
		if (Date.now() > deadline) throw new Error('expected runtime message did not arrive');
		await new Promise(resolveWait => setTimeout(resolveWait, 20));
	}
}

function liveOutput(client, executionID, stream) {
	return client.messages.filter(message => message.type === 'execution.output' && message.execution_id === executionID && message.stream === stream)
		.map(message => Buffer.from(message.data, 'base64').toString('utf8')).join('');
}

test('a live execution accepts stdin across turns and binds its pair channel to the process', { timeout: 30_000 }, async t => {
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const key = 'c'.repeat(32);
	const channelModule = pathToFileURL(resolve(packageRoot, 'src/peer-channel.mjs')).href;
	const payload = `import {createInterface} from 'node:readline';import {sendPeerMessage, listSandboxes, sendToSandbox, sendFileToChat, sendUserQuestion, peerSocketPath} from ${JSON.stringify(channelModule)};
const lines=createInterface({input:process.stdin});
const socket=peerSocketPath(${JSON.stringify(key)}, ${JSON.stringify(join(harness.directory, 'c'))});
for await (const line of lines){
  if(line==='peer'){const reply=await sendPeerMessage(peerSocketPath(${JSON.stringify(key)}, ${JSON.stringify(join(harness.directory, 'c'))}), ${JSON.stringify(key)}, 'review note');console.log('reply:'+JSON.stringify(reply));continue;}
  if(line==='list'){console.log('listed:'+JSON.stringify(await listSandboxes(socket, ${JSON.stringify(key)})));continue;}
  if(line==='outside'){console.log('outside:'+JSON.stringify(await sendToSandbox(socket, ${JSON.stringify(key)}, 'io', 'to another sandbox')));continue;}
  if(line==='file'){console.log('exported:'+JSON.stringify(await sendFileToChat(socket, ${JSON.stringify(key)}, 'repo/report.pdf')));continue;}
  if(line==='ask'){console.log('asked:'+JSON.stringify(await sendUserQuestion(socket, ${JSON.stringify(key)}, 'user.question.ask', {question: 'Which?', any: [1]})));continue;}
  if(line==='bye')break;
  console.log('turn:'+line);
}
process.exit(0);`;
	const id = 'live-execution';
	const start = { type: 'execution.start', execution_id: id, spec_fingerprint: '7'.repeat(64), argv: ['fixture-run-payload', process.execPath, '--input-type=module', '-e', payload], working_dir: harness.workspace, live_input: true, peer_channel: { key } };
	await assert.rejects(client.request({ ...start, execution_id: 'live-invalid', peer_channel: { key: 'short' } }), error => error.code === 'invalid_execution');
	await assert.rejects(client.request({ ...start, execution_id: 'live-invalid-input', live_input: 'yes' }), error => error.code === 'invalid_execution');
	const started = await client.request(start);
	assert.equal(started.execution.live_input, true);
	assert.equal(started.execution.peer_channel, true);
	assert.equal(started.execution.peer_key, undefined);
	await client.request({ type: 'execution.subscribe', execution_id: id, after_cursor: 0 });
	const input = text => client.request({ type: 'execution.input', execution_id: id, data: Buffer.from(text).toString('base64') });
	assert.deepEqual((await input('first\n')).accepted, true);
	await input('second\n');
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('turn:second'));
	assert.equal(liveOutput(client, id, 'stdout'), 'turn:first\nturn:second\n');
	// Input and output of a live process are its progress (no provider trace).
	const observed = (await client.request({ type: 'execution.inspect', execution_id: id })).execution.observation;
	assert.equal(observed?.observation_state, 'progressing');
	assert.ok(Date.parse(observed.last_progress_at) >= Date.parse(started.execution.created_at));
	await assert.rejects(client.request({ type: 'execution.input', execution_id: id, data: 'not base64!' }), error => error.code === 'invalid_input');

	// A stale generation key is refused by the channel itself, never forwarded.
	const { sendPeerMessage } = await import(channelModule);
	const { peerSocketPath } = await import(channelModule);
	const stale = await sendPeerMessage(peerSocketPath(key, join(harness.directory, 'c')), 'd'.repeat(32), 'spoof');
	assert.equal(stale.code, 'stale_process');

	await input('peer\n');
	const request = await waitForMessage(client, message => message.type === 'execution.output' && message.execution_id === id && message.stream === 'peer');
	const event = JSON.parse(Buffer.from(request.data, 'base64').toString('utf8'));
	assert.equal(event.type, 'peer.request');
	assert.equal(event.text, 'review note');
	assert.ok(Date.parse(event.deadline_at) > Date.now());
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: 'other', peer_request_id: event.peer_request_id, ok: true })).accepted, false);
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: id, peer_request_id: event.peer_request_id, ok: true, message_id: 'pm-1' })).accepted, true);
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: id, peer_request_id: event.peer_request_id, ok: true })).accepted, false, 'a request is answered once');
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('reply:'));
	assert.match(liveOutput(client, id, 'stdout'), /reply:\{"ok":true,"message_id":"pm-1"\}/);

	// The messenger's requests are journal events of their own
	// types, never peer.request, and a list answer comes back structured.
	assert.equal(harness.agent.identity.capabilities.includes('sandbox_messenger_v1'), true);
	const peerEvents = () => client.messages.filter(message => message.type === 'execution.output' && message.execution_id === id && message.stream === 'peer')
		.map(message => JSON.parse(Buffer.from(message.data, 'base64').toString('utf8')));
	await input('list\n');
	await waitForMessage(client, () => peerEvents().length === 2);
	const listRequest = peerEvents()[1];
	assert.deepEqual(Object.keys(listRequest).sort(), ['deadline_at', 'peer_request_id', 'type']);
	assert.equal(listRequest.type, 'sandbox.list');
	const sandboxes = [{ sandbox: 'io', agent: 'claude', cli_version: '2.1.325', model: 'claude-opus-5-5', repository: 'example/pandbox' }];
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: id, peer_request_id: listRequest.peer_request_id, ok: true, sandboxes })).accepted, true);
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('listed:'));
	assert.ok(liveOutput(client, id, 'stdout').includes('listed:' + JSON.stringify({ ok: true, sandboxes })));
	await input('outside\n');
	await waitForMessage(client, () => peerEvents().length === 3);
	const sendRequest = peerEvents()[2];
	assert.deepEqual([sendRequest.type, sendRequest.sandbox, sendRequest.text], ['sandbox.send', 'io', 'to another sandbox']);
	assert.notEqual(sendRequest.peer_request_id, listRequest.peer_request_id);
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: id, peer_request_id: sendRequest.peer_request_id, ok: false, code: 'unconfirmed', message: 'it may arrive' })).accepted, true);
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('outside:'));
	assert.ok(liveOutput(client, id, 'stdout').includes('outside:' + JSON.stringify({ ok: false, code: 'unconfirmed', message: 'it may arrive' })));
	assert.ok(harness.agent.identity.capabilities.includes('chat_file_export_v1'));
	await input('file\n');
	await waitForMessage(client, () => peerEvents().length === 4);
	const fileRequest = peerEvents()[3];
	assert.deepEqual(Object.keys(fileRequest).sort(), ['deadline_at', 'path', 'peer_request_id', 'type']);
	assert.equal(fileRequest.type, 'chat.file.request');
	assert.equal(fileRequest.path, 'repo/report.pdf');
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: 'other', peer_request_id: fileRequest.peer_request_id, ok: true })).accepted, false);
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: id, peer_request_id: fileRequest.peer_request_id, ok: true, message_id: 'export-1' })).accepted, true);
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('exported:'));
	assert.ok(liveOutput(client, id, 'stdout').includes('exported:' + JSON.stringify({ ok: true, message_id: 'export-1' })));
	assert.deepEqual(peerEvents().map(event => event.type), ['peer.request', 'sandbox.list', 'sandbox.send', 'chat.file.request']);
	assert.ok(harness.agent.identity.capabilities.includes('user_questions_v1'));
	assert.ok(harness.agent.identity.capabilities.includes('user_merge_requests_v1'));
	await input('ask\n');
	await waitForMessage(client, () => peerEvents().length === 5);
	const { peer_request_id: questionID, deadline_at: questionDeadline, ...question } = peerEvents()[4];
	assert.ok(Date.parse(questionDeadline) > Date.now());
	assert.deepEqual(question, { type: 'user.question.ask', arguments: { question: 'Which?', any: [1] } });
	assert.equal((await client.request({ type: 'execution.peer_reply', execution_id: id, peer_request_id: questionID, ok: true, message: 'Question #17 is open.' })).accepted, true);
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('asked:'));
	assert.ok(liveOutput(client, id, 'stdout').includes('asked:' + JSON.stringify({ ok: true, message: 'Question #17 is open.' })));

	await input('bye\n');
	await waitForMessage(client, message => message.type === 'execution.state' && message.execution?.id === id && message.execution.status === 'succeeded');
	await assert.rejects(input('late\n'), error => error.code === 'input_closed');
	const closed = await sendPeerMessage(peerSocketPath(key, join(harness.directory, 'c')), key, 'after exit');
	assert.equal(closed.code, 'peer_unavailable', 'the channel ends with its process generation');
});

test('sequenced live input is written at most once per sequence', { timeout: 30_000 }, async t => {
	const harness = await startHarness({ supervisorPath: join(packageRoot, 'test', 'fake-supervisor.mjs') });
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	const payload = `import {createInterface} from 'node:readline';
for await (const line of createInterface({input:process.stdin})){ if(line==='bye')break; console.log('turn:'+line); }
process.exit(0);`;
	const id = 'live-once';
	const started = await client.request({ type: 'execution.start', execution_id: id, spec_fingerprint: '6'.repeat(64), argv: ['fixture-run-payload', process.execPath, '--input-type=module', '-e', payload], working_dir: harness.workspace, live_input: true });
	await client.request({ type: 'execution.subscribe', execution_id: id, after_cursor: 0 });
	const once = (seq, text) => client.request({ type: 'execution.input_once', execution_id: id, input_seq: seq, data: Buffer.from(text).toString('base64') });
	const first = await once(1, 'a\n');
	assert.equal(first.state, 'attempted');
	assert.equal(first.written, true);
	assert.equal(first.execution_id, id);
	assert.equal(first.input_seq, 1);
	assert.equal(first.runtime_incarnation, started.execution.runtime_incarnation);
	const repeat = await once(1, 'a\n');
	assert.equal(repeat.state, 'attempted');
	assert.equal(repeat.written, undefined, 'a repeat writes nothing');
	assert.equal(repeat.replayed, true, 'a repeat says so');
	assert.equal(first.replayed, undefined);
	await assert.rejects(once(1, 'other\n'), error => error.code === 'input_conflict');
	assert.equal((await once(3, 'c\n')).written, true);
	assert.equal((await once(2, 'stale\n')).state, 'superseded');
	await waitForMessage(client, () => liveOutput(client, id, 'stdout').includes('turn:c'));
	// Closed lifecycle admission refuses a new sequence before it is resolved.
	await client.request({ type: 'authority.claim', generation: 1, revision: 1, not_after_unix_ms: Date.now() + 10_000 });
	await client.request({ type: 'runtime.close_admission', admission_revision: 1, operation_id: 'close-1' });
	await assert.rejects(once(4, 'closed\n'), error => error.code === 'admission_closed');
	await client.request({ type: 'runtime.open_admission', admission_revision: 2, operation_id: 'close-1' });
	await once(4, 'bye\n');
	await waitForMessage(client, message => message.type === 'execution.state' && message.execution?.id === id && message.execution.status === 'succeeded');
	assert.equal(liveOutput(client, id, 'stdout'), 'turn:a\nturn:c\n');
	// A new sequence on the closed input is refused, and stays refused.
	assert.deepEqual(await once(5, 'late\n').then(answer => [answer.state, answer.reason]), ['not_attempted', 'input_closed']);
	assert.deepEqual(await once(5, 'late\n').then(answer => [answer.state, answer.replayed]), ['not_attempted', true]);
	assert.equal((await once(4, 'bye\n')).state, 'superseded');
	await assert.rejects(client.request({ type: 'execution.input_once', execution_id: id, input_seq: 0, data: Buffer.from('x').toString('base64') }), error => error.code === 'invalid_input');
	await assert.rejects(client.request({ type: 'execution.input_once', execution_id: id, input_seq: 6, runtime_incarnation: 'stale', data: Buffer.from('x').toString('base64') }), error => error.code === 'stale_runtime');
});

test('ordinary executions do not accept live input', { timeout: 10_000 }, async t => {
	const harness = await startHarness();
	t.after(() => harness.close());
	const client = await connect(harness);
	t.after(() => client.close());
	await client.request({ type: 'execution.start', execution_id: 'ordinary', spec_fingerprint: '8'.repeat(64), argv: ['/bin/sh', '-c', 'sleep 1'], working_dir: harness.workspace });
	await assert.rejects(client.request({ type: 'execution.input', execution_id: 'ordinary', data: Buffer.from('x').toString('base64') }), error => error.code === 'input_unsupported');
});
