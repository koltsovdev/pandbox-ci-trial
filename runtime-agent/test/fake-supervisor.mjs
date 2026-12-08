#!/usr/bin/env node
import net from 'node:net';
import { spawn } from 'node:child_process';
import { existsSync, writeSync } from 'node:fs';
import { atomicJSON } from '../src/durable-store.mjs';
import { sendClaudeContextEvent } from '../src/claude-context-channel.mjs';
import { encodeFrame } from '../src/framing.mjs';

const argument = name => process.argv.find(value => value.startsWith(`${name}=`))?.slice(name.length + 1) ?? '';
const state = argument('--state');
const resource = argument('--resource-id');
const mode = argument('--mode');
const socketPath = argument('--spec-socket');

let acceptedState;
const finish = async reason => {
	if (!acceptedState) return process.exit(0);
	const endedAt = new Date().toISOString();
	acceptedState = {
		...acceptedState, status: 'ended', root_exited: true,
		exit_code: acceptedState.root_exited ? acceptedState.exit_code : (reason === 'execution_cancelled' ? 143 : 0),
		reason: acceptedState.root_exited ? acceptedState.reason : reason,
		root_ended_at: acceptedState.root_ended_at ?? endedAt, output_barrier: true, output_ended_at: endedAt,
		output_incomplete: false, ended_at: endedAt,
	};
	await atomicJSON(state, acceptedState);
	if (mode !== 'terminal') {
		writeSync(3, encodeFrame({ type: 'root_completed', state: acceptedState }));
		writeSync(3, encodeFrame({ type: 'output_barrier', state: acceptedState }));
		writeSync(3, encodeFrame({ type: 'resource_drained', state: acceptedState }));
	}
	process.exit(0);
};
process.on('SIGTERM', () => { void finish('runtime_stopped'); });
process.on('SIGUSR1', () => { void finish('execution_cancelled'); });
const socket = net.createConnection(socketPath);
let bytes = Buffer.alloc(0);
let accepted = false;
socket.on('error', () => process.exit(2));
socket.on('data', chunk => {
	bytes = Buffer.concat([bytes, chunk]);
	if (accepted || bytes.length < 4 || bytes.length !== bytes.readUInt32BE(0) + 4) return;
	accepted = true;
	void (async () => {
		acceptedState = { status: 'running', resource_id: resource, runtime_incarnation: argument('--runtime-incarnation'), mode, supervisor_pid: process.pid, payload_pid: process.pid, started_at: new Date().toISOString() };
		const specification = JSON.parse(bytes.subarray(4));
		const fastRetained = specification.argv?.[0] === 'fixture-fast-retained-root';
		if (fastRetained) Object.assign(acceptedState, { status: 'retained', root_exited: true, exit_code: 0,
			reason: 'payload_exited', root_ended_at: acceptedState.started_at, output_barrier: true, output_incomplete: false });
		await atomicJSON(state, acceptedState);
		// The acknowledgement is the supervisor's acceptance boundary. Keep the
		// fake faithful to production: atomically publish durable observable state
		// before the agent is told that the process specification was accepted.
		// Under a busy test runner, acknowledging first could exhaust the agent's
		// state polling budget even though the fake eventually wrote a successful
		// result.
		socket.end('accepted\n');
    if (specification.argv?.[0] === 'fixture-run-payload') {
      // Like the production supervisor, hand this process's own stdio
      // (including a live-input stdin pipe) to the payload.
      const payload = spawn(specification.argv[1], specification.argv.slice(2), { stdio: 'inherit', cwd: specification.cwd });
      payload.once('exit', (code, signal) => {
        Object.assign(acceptedState, { root_exited: true, exit_code: code ?? 128, reason: signal ? 'payload_signaled' : 'payload_exited', root_ended_at: new Date().toISOString() });
        void finish('payload_exited');
      });
      return;
    }
    if (specification.argv?.[0] === 'fixture-claude-window') {
      const hint = specification.environment.find(entry => entry.startsWith('PANDBOX_CLAUDE_CONTEXT_WINDOW='));
      process.stdout.write(hint?.slice(hint.indexOf('=') + 1) ?? 'absent');
      await finish('payload_exited');
      return;
    }
    if (specification.argv?.[0] === 'fixture-claude-context') {
      const environment = Object.fromEntries(specification.environment.map(entry => {const index=entry.indexOf('=');return [entry.slice(0,index),entry.slice(index+1)];}));
      for (const event of JSON.parse(specification.argv[1])) await sendClaudeContextEvent(event, environment.PANDBOX_CLAUDE_CONTEXT_SOCKET);
      process.stdout.write('native-output');
      await finish('payload_exited');
      return;
    }
		if (fastRetained) {
			writeSync(3, encodeFrame({ type: 'root_completed', state: acceptedState }));
			writeSync(3, encodeFrame({ type: 'output_barrier', state: acceptedState }));
			process.stdout.end(); process.stderr.end();
			const drainPath = specification.argv[1];
			if (drainPath) {
				const drain = setInterval(() => {
					if (!existsSync(drainPath)) return;
					clearInterval(drain);
					void finish('payload_exited');
				}, 10);
			}
		}
		setInterval(() => {}, 1_000);
	})().catch(() => process.exit(3));
});
