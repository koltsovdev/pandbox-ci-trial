import { spawn } from 'node:child_process';
import { join } from 'node:path';
import { processProfileEnvironment } from './process-spec.mjs';

export const CODEX_AUTH_BOOTSTRAP_CAPABILITY = 'codex_auth_owner_bootstrap_v1';
const STORE_CONFIG = 'cli_auth_credentials_store="file"';

export function codexAuthContext(processProfile, generation, environment = process.env) {
	if (!processProfile || processProfile.home !== '/home/sandbox' || processProfile.uid !== 1000 || processProfile.gid !== 1000) throw new Error('unsupported Codex auth owner process profile');
	if (typeof generation !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(generation)) throw new Error('Codex auth owner generation is invalid');
	const privateHome = join(processProfile.home, '.codex-owner');
	const ownerEnvironment = {
		...environment,
		...processProfileEnvironment(processProfile),
		CODEX_HOME: privateHome,
	};
	const refreshURL = environment.PANDBOX_RUNTIME_CODEX_REFRESH_TOKEN_URL_OVERRIDE;
	if (refreshURL) ownerEnvironment.CODEX_REFRESH_TOKEN_URL_OVERRIDE = refreshURL;
	const noProxy = environment.PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY;
	if (noProxy) ownerEnvironment.NO_PROXY = ownerEnvironment.no_proxy = noProxy;
	return Object.freeze({
		version: 1,
		generation,
		privateHome,
		authFile: join(privateHome, 'auth.json'),
		sandboxHome: processProfile.home,
		uid: processProfile.uid,
		gid: processProfile.gid,
		environment: Object.freeze(ownerEnvironment),
	});
}

export function codexAuthArgv(argv) {
	if (!Array.isArray(argv) || argv.length === 0) throw new Error('Codex auth command is required');
	return ['-c', STORE_CONFIG, ...argv];
}

export async function prepareCodexAuthContext(context, options = {}) {
	const helper = options.helperPath ?? '/opt/pandbox/runtime/bin/pandbox-runtime-bridge';
	const timeout = options.timeout ?? 10_000;
	const spawnProcess = options.spawn ?? spawn;
	const child = spawnProcess(helper, ['prepare-auth-home', '--root', context.sandboxHome, '--name', '.codex-owner'], {
		stdio: ['ignore', 'ignore', 'pipe'],
	});
	let stderr = Buffer.alloc(0);
	child.stderr.on('data', chunk => { if (stderr.length < 16 * 1024) stderr = Buffer.concat([stderr, chunk]).subarray(0, 16 * 1024); });
	let timer;
	const abort = () => { if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL'); };
	options.signal?.addEventListener('abort', abort, { once: true });
	try {
		const outcome = await Promise.race([
			new Promise((resolve, reject) => {
				child.once('error', reject);
				child.once('exit', (code, signal) => resolve({ code, signal }));
			}),
			new Promise(resolve => { timer = setTimeout(() => { abort(); resolve({ timeout: true }); }, timeout); }),
		]);
		if (outcome.timeout) {
			if (child.exitCode === null && child.signalCode === null) await new Promise(resolve => child.once('exit', resolve));
			throw new Error('Codex auth owner bootstrap timed out');
		}
		if (outcome.code !== 0 || outcome.signal) throw new Error(`Codex auth owner bootstrap failed: ${stderr.toString('utf8').trim() || outcome.signal || outcome.code}`);
		return context;
	} finally {
		clearTimeout(timer);
		options.signal?.removeEventListener('abort', abort);
	}
}

export function publicCodexAuthContext(context) {
	return { version: context.version, generation: context.generation, private_home: context.privateHome, auth_file: context.authFile };
}
