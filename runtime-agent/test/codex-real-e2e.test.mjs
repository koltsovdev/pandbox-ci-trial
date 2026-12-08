import assert from 'node:assert/strict';
import { spawn,execFile } from 'node:child_process';
import {promisify} from 'node:util';
import * as zlib from 'node:zlib';
import {renderEnvironmentContext} from '../src/environment-context.mjs';
const exec=promisify(execFile);
import http from 'node:http';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import headless from '@xterm/headless';
import { startCodexObserverProcess } from '../src/codex-observer.mjs';

const codexBinary = process.env.PANDBOX_CODEX_E2E_BINARY;
const codexLauncher = process.env.PANDBOX_CODEX_E2E_LAUNCHER
	?? resolve(dirname(fileURLToPath(import.meta.url)), '../../images/sandbox-base/pandbox-codex-launch');
async function killLinuxProcessTree(pid) {
	const children = (await readFile(`/proc/${pid}/task/${pid}/children`, 'utf8').catch(() => '')).trim().split(/\s+/).filter(Boolean).map(Number);
	for (const child of children) await killLinuxProcessTree(child);
	try { process.kill(pid, 'SIGKILL'); } catch { /* process already exited */ }
}

test('pinned Codex TUI publishes idle, working and human-input states through the managed proxy', { skip: !codexBinary, timeout: 30_000 }, async () => {
	const root = await mkdtemp(join(tmpdir(), 'pandbox-codex-e2e-'));
	const home = join(root, 'codex-home');
	const socketDirectory = join(root, 'observer');
	const proxyPath = join(socketDirectory, 'proxy.sock');
	const upstreamPath = join(socketDirectory, 'upstream.sock');
	const serverPIDPath = join(root, 'app-server.pid');
	await mkdir(home, { recursive: true });
	let completeResponse;
	const responseGate = new Promise(resolveGate => { completeResponse = resolveGate; });
	const workspace=join(root,'project');await mkdir(workspace);
 await exec('git',['init','-q'],{cwd:workspace});
 await writeFile(join(workspace,'AGENTS.md'),'Repository instruction sentinel: pandbox-project-instruction-sentinel.\n');
 const {guide}=renderEnvironmentContext({version:1,revision:1,sandbox_id:'context-test',installation_id:'test',workspace:'/workspace/repo',tools:[{command:'node',version:'22'}],services:[{id:'mongo',connection_variable:'MONGO_URL',endpoint:'mongo:27017',state:'ready',observed_at:new Date().toISOString()}],preparation:{state:'succeeded',last_confirmed_at:new Date().toISOString()}});
 await writeFile(join(home,'AGENTS.md'),guide+'\nGlobal user instruction sentinel.\n');
 const modelInputs=[];
 let providerRequests = 0;
	const provider = http.createServer(async (request, response) => {
		const chunks=[];for await (const chunk of request) chunks.push(chunk);const body=Buffer.concat(chunks);const encoding=request.headers['content-encoding'];modelInputs.push((encoding==='gzip'?zlib.gunzipSync(body):encoding==='zstd'?zlib.zstdDecompressSync(body):body).toString());
		providerRequests++;
		response.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
		const responseID = `fixture-response-${providerRequests}`;
		response.write(`event: response.created\ndata: {"type":"response.created","response":{"id":"${responseID}"}}\n\n`);
		if (providerRequests === 1) await responseGate;
		const item = providerRequests === 1
			? '{"type":"function_call","call_id":"fixture-call","name":"request_user_input","arguments":"{\\"questions\\":[{\\"id\\":\\"confirm_path\\",\\"header\\":\\"Confirm\\",\\"question\\":\\"Proceed with the plan?\\",\\"options\\":[{\\"label\\":\\"Yes (Recommended)\\",\\"description\\":\\"Continue the current plan.\\"},{\\"label\\":\\"No\\",\\"description\\":\\"Stop and revisit the approach.\\"}]}]}"}'
			: '{"type":"message","role":"assistant","id":"fixture-message","content":[{"type":"output_text","text":"done"}]}';
		response.end([
			'event: response.output_item.done',
			`data: {"type":"response.output_item.done","item":${item}}`,
			'',
			'event: response.completed',
			`data: {"type":"response.completed","response":{"id":"${responseID}","usage":{"input_tokens":0,"input_tokens_details":null,"output_tokens":0,"output_tokens_details":null,"total_tokens":0}}}`,
			'', '',
		].join('\n'));
	});
	await new Promise((resolveListen, reject) => { provider.once('error', reject); provider.listen(0, '127.0.0.1', resolveListen); });
	const providerAddress = provider.address();
	assert.ok(providerAddress && typeof providerAddress !== 'string');
	await writeFile(join(home, 'config.toml'), [
		'model = "gpt-5.1-codex"',
		'model_reasoning_effort = "low"',
		'model_provider = "fixture"',
		'approval_policy = "on-request"',
		'sandbox_mode = "workspace-write"',
		'[model_providers.fixture]',
		'name = "Deterministic local fixture"',
		`base_url = "http://127.0.0.1:${providerAddress.port}/v1"`,
		'env_key = "OPENAI_API_KEY"',
		'wire_api = "responses"',
		'[features]',
		'default_mode_request_user_input = true',
	].join('\n'));
	const snapshots = [];
	const protocolMethods = [];
	let visibleTerminalText = '';
	const terminalListeners = new Set();
	const waitForTerminal = predicate => new Promise((resolveReady, reject) => {
		const inspect = () => {
			if (!predicate(visibleTerminalText)) return;
			clearTimeout(deadline);
			terminalListeners.delete(inspect);
			resolveReady();
		};
		const deadline = setTimeout(() => {
			terminalListeners.delete(inspect);
			reject(new Error(`Codex input did not render; screen=${JSON.stringify(visibleTerminalText)}`));
		}, 10_000);
		terminalListeners.add(inspect);
		inspect();
	});
	let resolveInputPrompt;
	const inputPromptRendered = new Promise(resolvePrompt => { resolveInputPrompt = resolvePrompt; });
	const waitForSnapshot = predicate => new Promise((resolveReady, reject) => {
		const deadline = setTimeout(() => reject(new Error(`timed out waiting for Codex snapshot; trust_accepted=${acceptedWorkspaceTrust}; received ${JSON.stringify(snapshots)}; methods=${JSON.stringify(protocolMethods)}; screen=${JSON.stringify(visibleTerminalText)}; terminal=${Buffer.concat(output ?? []).toString().slice(-4000)}`)), 10_000);
		const inspect = snapshot => {
			if (!predicate(snapshot)) return;
			clearTimeout(deadline);
			listeners.delete(inspect);
			resolveReady(snapshot);
		};
		const listeners = snapshotListeners;
		listeners.add(inspect);
		for (const snapshot of snapshots) inspect(snapshot);
	});
	const snapshotListeners = new Set();
	const closeObserver = await startCodexObserverProcess({
		socketDirectory, proxyPath, upstreamPath, uid: process.getuid(), gid: process.getgid(),
		onSnapshot: snapshot => { snapshots.push(snapshot); for (const listener of [...snapshotListeners]) listener(snapshot); },
		onProtocolMessage: (direction, value) => {
			if (direction === 'server' && value.method) protocolMethods.push({ direction, method: value.method, id: value.id, threadId: value.params?.threadId });
			if (direction === 'client' && ['thread/start', 'thread/resume', 'thread/fork'].includes(value.method)) protocolMethods.push({ direction, method: value.method, id: value.id, threadSource: value.params?.threadSource });
			if (direction === 'server' && value.result?.thread) protocolMethods.push({ direction, response: value.id, thread: value.result.thread.id, source: value.result.thread.source });
		},
	});
	const child = spawn('script', ['-qfec', `stty rows 32 cols 120; sh ${codexLauncher}`, '/dev/null'], {
		detached: true,
		cwd: workspace,
		env: {
			...process.env, CODEX_HOME: home, OPENAI_API_KEY: 'fixture-key', TERM: 'xterm-256color',
			PATH: `${dirname(codexBinary)}:${process.env.PATH}`,
			PANDBOX_CODEX_OBSERVER_PROXY: proxyPath,
			PANDBOX_CODEX_OBSERVER_UPSTREAM: upstreamPath,
			PANDBOX_CODEX_OBSERVER_PID_FILE: serverPIDPath,
		},
		stdio: ['pipe', 'pipe', 'pipe'],
	});
	const output = [];
	const terminal = new headless.Terminal({ cols: 120, rows: 32, allowProposedApi: true, scrollback: 100 });
	let acceptedWorkspaceTrust = false;
	let resolveWorkspaceTrust;
	const workspaceTrustAccepted = new Promise(resolveTrust => { resolveWorkspaceTrust = resolveTrust; });
	child.stderr.on('data', data => output.push(data));
	const exited = new Promise((_, reject) => child.once('close', code => reject(new Error(`Codex TUI exited before publishing metadata (${code}): ${Buffer.concat(output).toString().trim()}`))));
	child.stdout.on('data', data => {
		output.push(data);
		const text = data.toString();
		if (text.includes('\x1b[6n')) child.stdin.write('\x1b[1;1R');
		if (text.includes('\x1b]10;?')) child.stdin.write('\x1b]10;rgb:ffff/ffff/ffff\x1b\\');
		if (text.includes('\x1b]11;?')) child.stdin.write('\x1b]11;rgb:0000/0000/0000\x1b\\');
		if (text.includes('\x1b[c')) child.stdin.write('\x1b[?1;2c');
		terminal.write(data, () => {
			const buffer = terminal.buffer.active;
			visibleTerminalText = Array.from({ length: buffer.length }, (_, row) => buffer.getLine(row)?.translateToString(true) ?? '').join('\n');
			for (const inspect of terminalListeners) inspect();
			if (visibleTerminalText.includes('Proceed with the plan?') &&
				visibleTerminalText.includes('Yes (Recommended)') &&
				visibleTerminalText.includes('enter to submit answer')) resolveInputPrompt();
			const legacyTrustPrompt = visibleTerminalText.includes('No, quit') && visibleTerminalText.includes('Press enter to continue');
			const currentTrustPrompt = visibleTerminalText.includes('Trust this folder?') && visibleTerminalText.includes('Trust and continue');
			if (!acceptedWorkspaceTrust && (legacyTrustPrompt || currentTrustPrompt)) {
				acceptedWorkspaceTrust = true;
				resolveWorkspaceTrust();
				setTimeout(() => child.stdin.write('\r'), 100);
			}
		});
	});
	try {
		let trustDeadline;
		try {
			await Promise.race([
				workspaceTrustAccepted,
				exited,
				new Promise((_, reject) => { trustDeadline = setTimeout(() => reject(new Error(`timed out waiting for explicit workspace trust prompt; screen=${JSON.stringify(visibleTerminalText)}`)), 10_000); }),
			]);
		} finally {
			clearTimeout(trustDeadline);
		}
		const snapshot = await Promise.race([waitForSnapshot(value => value.binding && value.model && value.effort && value.activity === 'idle'), exited]);
		assert.equal(acceptedWorkspaceTrust, true);
		assert.equal(snapshot.model, 'gpt-5.1-codex');
		assert.equal(snapshot.effort, 'low');
		// Thread initialization can precede the input render. Explicit paste
		// avoids the TUI's burst heuristic treating the following Enter as a
		// pasted newline when a busy event loop handles both writes together.
		await Promise.race([waitForTerminal(text => /^\s*› /m.test(text) && text.includes('gpt-5.1-codex low')), exited]);
		child.stdin.write('\x1b[200~reply briefly\x1b[201~');
		await Promise.race([waitForTerminal(text => /› reply briefly\s*$/m.test(text)), exited]);
		child.stdin.write('\r');
		await Promise.race([waitForSnapshot(value => value.activity === 'working'), exited]);
		completeResponse();
		const inputSnapshot = await Promise.race([waitForSnapshot(value => value.activity === 'needs_input' && value.pending_input_count === 1), exited]);
		// The protocol event precedes the TUI's input-mode render under contention.
		// Submit once the actual question and keyboard instructions are visible.
		let promptDeadline;
		try {
			await Promise.race([inputPromptRendered, exited, new Promise((_, reject) => {
				promptDeadline = setTimeout(() => reject(new Error(`request-input dialog did not render; screen=${JSON.stringify(visibleTerminalText)}`)), 10_000);
			})]);
		} finally { clearTimeout(promptDeadline); }
		child.stdin.write('\r');
		const resumed = await Promise.race([waitForSnapshot(value => value.activity === 'working' && value.pending_input_count === 0 && value.revision > inputSnapshot.revision), exited]);
		const completed = await Promise.race([waitForSnapshot(value => value.activity === 'idle' && value.revision > resumed.revision), exited]);
		assert.equal(completed.binding, snapshot.binding);
		assert.ok(providerRequests >= 1);
  const assertContext=input=>{assert.ok(input.includes('/run/pandbox/environment.md'),'model did not receive environment pointer');assert.ok(input.includes('MONGO_URL'),'model did not receive configured service guidance');assert.ok(input.includes('pandbox-project-instruction-sentinel'),'repository AGENTS instructions were lost');assert.ok(input.includes('Global user instruction sentinel'),'global user instructions were lost');};
  assertContext(modelInputs[0]);
  const before=modelInputs.length;
  const plain=exec(codexBinary,['exec','--skip-git-repo-check','pandbox-plain-context-request: reply briefly'],{cwd:workspace,env:{...process.env,CODEX_HOME:home,OPENAI_API_KEY:'fixture-key'},timeout:10000,maxBuffer:32768});
  plain.child.stdin.end();await plain;
  const plainInput = modelInputs.slice(before).find(input => input.includes('pandbox-plain-context-request'));
  assert.ok(plainInput, 'plain Codex request did not reach the provider');assertContext(plainInput);
  assert.equal(await readFile(join(workspace,'AGENTS.md'),'utf8'),'Repository instruction sentinel: pandbox-project-instruction-sentinel.\n');
  console.log('PANDBOX_AGENT_CONTEXT_RECEIPT observer_model_input=confirmed plain_model_input=confirmed repository_instructions=preserved global_user_instructions=preserved');
	} finally {
		completeResponse();
		if (child.exitCode === null && child.signalCode === null) {
			try { process.kill(-child.pid, 'SIGTERM'); } catch { child.kill('SIGTERM'); }
			await new Promise(resolveClose => child.once('close', resolveClose));
		}
		// The launcher can leave a plugin clone in the process group after the
		// terminal closes. Stop it before deleting the test's CODEX_HOME.
		try { process.kill(-child.pid, 'SIGKILL'); } catch { /* process group already exited */ }
		const serverPID = Number.parseInt(await readFile(serverPIDPath, 'utf8').catch(() => ''), 10);
		if (Number.isSafeInteger(serverPID)) await killLinuxProcessTree(serverPID);
		await closeObserver();
		terminal.dispose();
		await new Promise(resolveClose => provider.close(resolveClose));
		await rm(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
	}
});
