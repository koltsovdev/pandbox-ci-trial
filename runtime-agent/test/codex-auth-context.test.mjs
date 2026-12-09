import test from 'node:test';
import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import { codexAuthArgv, codexAuthContext, prepareCodexAuthContext, publicCodexAuthContext } from '../src/codex-auth-context.mjs';

const profile = { home: '/home/sandbox', user: 'sandbox', uid: 1000, gid: 1000, shell: '/bin/bash', path: '/opt/pandbox/tools/bin:/usr/bin:/bin', locale: 'C.UTF-8', environment: { TMPDIR: '/workspace/.pandbox-tmp' } };

test('Codex auth context has one private layout and explicit file credential store', () => {
	const context = codexAuthContext(profile, 'generation-1', { PATH: '/usr/bin' });
	assert.equal(context.privateHome, '/home/sandbox/.codex-owner');
	assert.equal(context.authFile, '/home/sandbox/.codex-owner/auth.json');
	assert.equal(context.environment.CODEX_HOME, context.privateHome);
	assert.equal(context.environment.PATH, profile.path);
	assert.equal(context.environment.TMPDIR, profile.environment.TMPDIR);
	assert.deepEqual(codexAuthArgv(['login', '--device-auth']), ['-c', 'cli_auth_credentials_store="file"', 'login', '--device-auth']);
	assert.deepEqual(publicCodexAuthContext(context), { version: 1, generation: 'generation-1', private_home: context.privateHome, auth_file: context.authFile });
});

test('auth bootstrap waits for helper and fails closed on timeout', async () => {
	const children = [];
	const spawn = () => {
		const child = new EventEmitter();
		child.stderr = new PassThrough();
		child.exitCode = null;
		child.signalCode = null;
		child.kill = signal => { child.signalCode = signal; queueMicrotask(() => child.emit('exit', null, signal)); };
		children.push(child);
		return child;
	};
	const context = codexAuthContext(profile, 'generation-1');
	await assert.rejects(prepareCodexAuthContext(context, { spawn, timeout: 10 }), /timed out/);
	assert.equal(children[0].signalCode, 'SIGKILL');
});

test('auth bootstrap cancellation kills and waits for its helper', async () => {
	let exited = false;
	const spawn = () => {
		const child = new EventEmitter();
		child.stderr = new PassThrough();
		child.exitCode = null;
		child.signalCode = null;
		child.kill = signal => {
			child.signalCode = signal;
			queueMicrotask(() => { exited = true; child.emit('exit', null, signal); });
		};
		return child;
	};
	const controller = new AbortController();
	const context = codexAuthContext(profile, 'generation-1');
	const preparing = prepareCodexAuthContext(context, { spawn, timeout: 1_000, signal: controller.signal });
	controller.abort();
	await assert.rejects(preparing, /bootstrap failed/);
	assert.equal(exited, true);
});

test('startImmediately cannot bypass auth bootstrap', async () => {
	let calls = 0;
	const spawn = () => {
		calls++;
		const child = new EventEmitter();
		child.stderr = new PassThrough();
		child.exitCode = null;
		child.signalCode = null;
		child.kill = () => {};
		queueMicrotask(() => { child.exitCode = 0; child.emit('exit', 0, null); });
		return child;
	};
	const context = codexAuthContext(profile, 'generation-1');
	assert.equal(await prepareCodexAuthContext(context, { spawn, timeout: 100 }), context);
	assert.equal(calls, 1);
});
