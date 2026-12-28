import {writeAgentGuides, guideFailureCode} from './agent-guide.mjs';
import { openClaudeContextChannel } from './claude-context-channel.mjs';
import { CHAT_FILE_REQUEST, openPeerChannel, PEER_KEY_PATTERN, peerSocketPath, SANDBOX_LIST, SANDBOX_SEND, USER_REQUESTS } from './peer-channel.mjs';
const LIVE_INPUT_MAX_BYTES = 256 * 1024;
const LIVE_INPUT_TIMEOUT_MS = 10_000;
const PEER_REPLY_TIMEOUT_MS = 30_000;
// Optional (not in the required contract): this agent's pair channel and MCP
// server carry the messenger between sandboxes.
const SANDBOX_MESSENGER_CAPABILITY = 'sandbox_messenger_v1';
const CHAT_FILE_EXPORT_CAPABILITY = 'chat_file_export_v1';
const USER_QUESTIONS_CAPABILITY = 'user_questions_v1';
const USER_MERGE_REQUESTS_CAPABILITY = 'user_merge_requests_v1';
import { trustedClaudeEnvironment } from './claude-environment.mjs';
import { transportMetrics } from './transport-metrics.mjs';
import { createAPIRelay } from './api-relay.mjs';
import { startAPIHTTP } from './api-http.mjs';
import { createMultiplexer, MAX_LOGICAL_CHANNELS } from './multiplex.mjs';
import { agentObservationCurrent, createSandboxMetadata } from './sandbox-metadata.mjs';
import {materializeEnvironmentContext,renderEnvironmentGuide} from './environment-context.mjs';
import {DOWNLOAD_CACHE, PRIVATE_BROWSER_PATH} from './project-preparation.mjs';
import {processProfileEnvironment} from './process-spec.mjs';
import {failureDiagnostic,sanitizeFailure} from './failure-diagnostics.mjs';
import { createHash, randomBytes, randomUUID, timingSafeEqual } from 'node:crypto';
import { execFile, execFileSync, spawn } from 'node:child_process';
import { once } from 'node:events';
import { chmod, lstat, mkdir, rmdir, readFile, readlink, readdir, rm } from 'node:fs/promises';
import net from 'node:net';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { promisify } from 'node:util';
import pty from 'node-pty';
import PQueue from 'p-queue';
import headless from '@xterm/headless';
import { SerializeAddon } from '@xterm/addon-serialize';
import { decodeFrames, frameByteLength, MAX_FRAME_BYTES } from './framing.mjs';
import { buildProcessSpec, createProcessSpecTransfer, loadProcessProfile, publicProcessProfile } from './process-spec.mjs';
import { activateToolLaunch, ToolMountRejected } from './tool-launch.mjs';
import { ClientWriter } from './client-writer.mjs';
import { atomicJSON, readJSON } from './durable-store.mjs';
import { cleanupTerminal } from './terminal-cleanup.mjs';
import { newInputSequence, resolveInputSequence } from './live-input-sequence.mjs';
import { CURRENT_CONTRACT, contractForRole } from './current-contract.mjs';
import { Journal } from './journal.mjs';
import { ExecutionJournalStore, SEGMENT_CHARGE } from './execution-journal.mjs';
import { confirmExecutionResourceDrain, createExecutionLifecycle, managerCancelReason } from './execution-lifecycle.mjs';
import { BoundedWorkQueue } from './bounded-work-queue.mjs';
import { createTerminalEngine, defaultVTState, VT_PROFILE, XTERM_PATCH_VERSION } from './terminal-engine.mjs';
import { startClaudeObserverProcess } from './claude-observer-process.mjs';
import { startCodexObserverProcess } from './codex-observer.mjs';
import { createControlHelperBudget } from './bounded-control-helpers.mjs';
import { DiagnosticJournal } from './diagnostic-journal.mjs';
import { startExecutionDiagnostics } from './execution-diagnostics.mjs';
import { diagnosticMetadata } from './diagnostic-metadata.mjs';
import { startCodexAuthOwner } from './codex-auth-owner.mjs';
import { CODEX_AUTH_BOOTSTRAP_CAPABILITY, codexAuthContext, prepareCodexAuthContext, publicCodexAuthContext } from './codex-auth-context.mjs';
import {
	TERMINAL_CONTROL_POLICY,
	beginTerminalControl,
	completeTerminalControl,
	detachTerminalControl,
	expireTerminalControl,
	initializeTerminalControl,
	normalizeTerminalControl,
	terminalControlDeadline,
	terminalControlView,
} from './terminal-control.mjs';

const PROTOCOL = 'pandbox.runtime.v1';

const SNAPSHOT_FORMAT = 'pandbox.xterm.snapshot.v3';
const DEFAULT_SCROLLBACK = 10_000;
const DEFAULT_CLIENT_QUEUE = 2 * 1024 * 1024;
const PROJECT_SNAPSHOT_BYTES = 4 * 1024 * 1024;
const PROJECT_SNAPSHOTS_TOTAL_BYTES = 64 * 1024 * 1024;
const DEFAULT_WORK_QUEUE_BYTES = 2 * 1024 * 1024;
const DEFAULT_WORK_QUEUE_ITEMS = 64;
const DEFAULT_LIVE_BACKLOG_BYTES = 2 * 1024 * 1024;
const SNAPSHOT_CHUNK = 256 * 1024;
const SNAPSHOT_CHECKPOINT_BYTES = 256 * 1024;
const DEFAULT_PARSER_REPLAY_BYTES = 4 * 1024 * 1024;
// Each compact occurrence becomes a user-visible notice; the context socket
// cannot authenticate its publisher, so bound the notices per execution.
const MAX_CLAUDE_COMPACTS_PER_EXECUTION = 128;
const CAPTURE_RETRY_DELAYS = [100, 250, 500, 1_000, 2_000];
const DEFAULT_MAX_TERMINALS = 8;
const DEFAULT_MAX_EXECUTIONS = 100;
const MAX_FILE_BYTES = 10 * 1024 * 1024;
const FILE_CHUNK_BYTES = 256 * 1024;
const AUDIT_PENDING_LIMIT = 2048;
const ACCEPTED = 'accepted';
const REJECTED_BEFORE_ACCEPTANCE = 'rejected_before_acceptance';
// Runtime implements adapter contracts, not a list of upstream releases.
// The manager may select this binding only from evidence attached to the
// immutable artifact; runtime then checks that it implements that contract.
const CODEX_OBSERVER_ADAPTERS = Object.freeze({
  'codex-app-server-v1': Object.freeze({ protocol: 'codex-app-server-v1', observer: 'proxy-v1' }),
});
const AGENTS = Object.freeze({
  codex: { instructions: {variable: 'CODEX_HOME', directory: '.codex', files: ['AGENTS.override.md', 'AGENTS.md']}, label: 'Codex', startObserver: startCodexObserverProcess },
  claude: { instructions: {variable: 'CLAUDE_CONFIG_DIR', directory: '.claude', files: ['CLAUDE.md']}, label: 'Claude', startObserver: startClaudeObserverProcess },
});
const execFileAsync = promisify(execFile);
const validID = value => typeof value === 'string' && /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(value);
const validSize = (value, maximum) => Number.isInteger(value) && value >= 2 && value <= maximum;

function parseManagedUserEnvironment(raw) {
  const value = typeof raw === 'string' ? JSON.parse(raw) : raw;
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('managed user environment is invalid');
  const allowed = new Set(['MONGO_URL', 'DATABASE_URL', 'REDIS_URL']);
  for (const [name, entry] of Object.entries(value)) {
    if (!allowed.has(name) || typeof entry !== 'string' || entry.length > 4096 || entry.includes('\0')) throw new Error('managed user environment is invalid');
  }
  return Object.freeze({ ...value });
}

export async function startAgent(options = {}) {
  const stateDir = resolve(options.stateDir ?? process.env.PANDBOX_RUNTIME_STATE_DIR ?? '/var/lib/pandbox-runtime');
  const socketPath = resolve(options.socketPath ?? process.env.PANDBOX_RUNTIME_SOCKET ?? join(stateDir, 'agent.sock'));
  const workspace = resolve(options.workspace ?? process.env.PANDBOX_RUNTIME_WORKSPACE ?? '/workspace/repo');
  const supervisorPath = resolve(options.supervisorPath ?? process.env.PANDBOX_SUPERVISOR ?? '/opt/pandbox/runtime/bin/pandbox-supervisor');
  const baseProcessProfile = resolve(options.processProfilePath ?? process.env.PANDBOX_PROCESS_PROFILE ?? '/opt/pandbox/runtime/process-profile.json');
  const processProfilePath = await activateToolLaunch(process.env.PANDBOX_TOOL_LAUNCH, baseProcessProfile);
  const cgroupProbePath = resolve(options.cgroupProbePath ?? process.env.PANDBOX_CGROUP_PROBE ?? '/opt/pandbox/runtime/bin/pandbox-cgroup-probe');
	const fileHelperPath = resolve(options.fileHelperPath ?? process.env.PANDBOX_FILE_HELPER ?? '/opt/pandbox/runtime/bin/pandbox-runtime-bridge');
	const processProfile = await loadProcessProfile(processProfilePath, options.processProfile);
	const userEnvironment = parseManagedUserEnvironment(options.userEnvironment ?? process.env.PANDBOX_RUNTIME_USER_ENV_JSON ?? '{}');
	const codexAuthProjection = options.codexAuthProjection ?? process.env.PANDBOX_RUNTIME_CODEX_AUTH_PROJECTION ?? '';
	if (codexAuthProjection) await bindCodexProjection(processProfile, codexAuthProjection);
	const codexAuthOwnerRequested = options.codexAuthOwner ?? process.env.PANDBOX_RUNTIME_CODEX_AUTH_OWNER === '1';
	const codexAuthGeneration = options.codexAuthGeneration ?? process.env.PANDBOX_RUNTIME_CODEX_AUTH_GENERATION;
	let preparedCodexAuthContext = null;
	if (codexAuthOwnerRequested) {
		if ((options.role ?? process.env.PANDBOX_ROLE ?? 'workspace') !== 'login' || !codexAuthProjection) throw new Error('Codex auth owner requires login role and projection');
		const context = codexAuthContext(processProfile, codexAuthGeneration, options.codexAuthEnvironment ?? process.env);
		preparedCodexAuthContext = await prepareCodexAuthContext(context, {
			helperPath: fileHelperPath,
			timeout: options.codexAuthBootstrapTimeout ?? 10_000,
			signal: options.signal,
		});
	}
	let browserPath = '';
 const contextState = await readJSON(join(stateDir,'environment-context.json')).catch(error=>{if(error.code==='ENOENT')return null;throw error;});
 browserPath = contextState?.browser_path ?? '';
 const effectiveUserEnvironment = () => ({...userEnvironment,...(browserPath?{PLAYWRIGHT_BROWSERS_PATH:browserPath}:{})});
 if(process.env.PANDBOX_RUNTIME_NPM_CACHE==='1') {
  const cache = await lstat(DOWNLOAD_CACHE);
  if(!cache.isDirectory()||cache.isSymbolicLink())throw new Error('npm download cache mount is invalid');
  if(cache.uid!==processProfile.uid||cache.gid!==processProfile.gid||(cache.mode&0o077)!==0)throw new Error('npm download cache ownership is invalid');
 }
 const trustedFileRoots = options.fileRoots ?? ['/workspace', processProfile.home];
	const trustedSupervisorEnvironment = {
		PATH: '/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin',
		LANG: 'C.UTF-8', LC_ALL: 'C.UTF-8', GOMAXPROCS: '1',
	};
	const limits = {
		maxExecutions: options.maxExecutions ?? positiveEnvironment('PANDBOX_RUNTIME_MAX_EXECUTIONS', DEFAULT_MAX_EXECUTIONS, 1024),
		maxResourceOwners: options.maxResourceOwners ?? positiveEnvironment('PANDBOX_RUNTIME_MAX_RESOURCE_OWNERS', 16, 16),
		maxTerminals: options.maxTerminals ?? positiveEnvironment('PANDBOX_RUNTIME_MAX_TERMINALS', DEFAULT_MAX_TERMINALS, 1024),
		scrollback: options.scrollback ?? positiveEnvironment('PANDBOX_RUNTIME_SCROLLBACK_LINES', DEFAULT_SCROLLBACK, 1_000_000),
		clientQueueBytes: options.clientQueueBytes ?? positiveEnvironment('PANDBOX_RUNTIME_CLIENT_QUEUE_BYTES', DEFAULT_CLIENT_QUEUE, 1 << 30),
		journalBytes: PROJECT_SNAPSHOT_BYTES,
		totalJournalBytes: PROJECT_SNAPSHOTS_TOTAL_BYTES,
		workQueueBytes: options.workQueueBytes ?? positiveEnvironment('PANDBOX_RUNTIME_WORK_QUEUE_BYTES', DEFAULT_WORK_QUEUE_BYTES, 1 << 30),
		workQueueItems: options.workQueueItems ?? positiveEnvironment('PANDBOX_RUNTIME_WORK_QUEUE_ITEMS', DEFAULT_WORK_QUEUE_ITEMS, 1_000_000),
		liveBacklogBytes: options.liveBacklogBytes ?? positiveEnvironment('PANDBOX_RUNTIME_LIVE_BACKLOG_BYTES', DEFAULT_LIVE_BACKLOG_BYTES, 1 << 30),
		parserReplayBytes: options.parserReplayBytes ?? positiveEnvironment('PANDBOX_RUNTIME_PARSER_REPLAY_BYTES', DEFAULT_PARSER_REPLAY_BYTES, 1 << 30),
		claudeCompactsPerExecution: options.claudeCompactsPerExecution ?? MAX_CLAUDE_COMPACTS_PER_EXECUTION,
	};
	const supervisorAcceptanceTimeout = options.supervisorAcceptanceTimeout ?? 10_000;
	const captureRetryDelays = options.captureRetryDelays ?? CAPTURE_RETRY_DELAYS;
	const controlPolicy = { ...TERMINAL_CONTROL_POLICY, ...(options.controlPolicy ?? {}) };
	// Epoch-shaped for durable diagnostics, monotonic for every deadline and
	// comparison within this runtime incarnation.
	const controlNow = options.controlNow ?? (() => performance.timeOrigin + performance.now());
	const terminalEngineFactory = options.createTerminalEngine ?? createTerminalEngine;
	if (!Number.isInteger(supervisorAcceptanceTimeout) || supervisorAcceptanceTimeout <= 0) throw new Error('supervisor acceptance timeout must be a positive integer');
	if (!Array.isArray(captureRetryDelays) || captureRetryDelays.length === 0 || captureRetryDelays.some(delay => !Number.isInteger(delay) || delay <= 0)) throw new Error('capture retry delays must be positive integers');
  let cgroupCapability = null;
  if (!options.skipCgroupProbe) {
    try {
      cgroupCapability = JSON.parse(execFileSync(cgroupProbePath, [], { encoding: 'utf8', timeout: 10_000 }));
    } catch (error) {
      throw new Error(`sandbox cgroup v2 delegation is unavailable: ${error.stderr?.toString().trim() || error.message}`);
    }
  }
  if (cgroupCapability && cgroupCapability.container_init_reaping !== true) throw new Error('sandbox container init does not provide verified orphan reaping');
  const identity = {
    protocol: PROTOCOL, runtime_pid:process.pid,
    contract: contractForRole(options.role ?? process.env.PANDBOX_ROLE ?? 'workspace').digest,
    installation_id: options.installationID ?? process.env.PANDBOX_INSTALLATION_ID ?? '',
    session_id: options.sessionID ?? process.env.PANDBOX_SESSION_ID ?? '',
    role: options.role ?? process.env.PANDBOX_ROLE ?? 'workspace',
    incarnation: randomUUID(),
    capabilities: [...CURRENT_CONTRACT.capabilities, ...(cgroupCapability ? ['cgroup_v2', 'cgroup_kill', 'atomic_cgroup_launch', 'container_init_reaping_v1'] : []), ...(codexAuthProjection ? ['codex_auth_projection_v1'] : []), ...(preparedCodexAuthContext ? [CODEX_AUTH_BOOTSTRAP_CAPABILITY] : []), SANDBOX_MESSENGER_CAPABILITY, CHAT_FILE_EXPORT_CAPABILITY, USER_QUESTIONS_CAPABILITY, USER_MERGE_REQUESTS_CAPABILITY],
    vt_profile: VT_PROFILE,
    process_profile: publicProcessProfile(processProfile),
	...(preparedCodexAuthContext ? { codex_auth_owner: publicCodexAuthContext(preparedCodexAuthContext) } : {}),
    ...(cgroupCapability ? { cgroup: cgroupCapability } : {}),
  };
  if (!validID(identity.installation_id) || !validID(identity.session_id) || !['workspace', 'login'].includes(identity.role)) throw new Error('complete runtime identity is required');
  await mkdir(stateDir, { recursive: true, mode: 0o700 });
  await mkdir(workspace, { recursive: true });
  await Promise.all([
    mkdir(join(stateDir, 'terminals'), { recursive: true, mode: 0o700 }),
    mkdir(join(stateDir, 'executions'), { recursive: true, mode: 0o700 }),
    mkdir(join(stateDir, 'journals'), { recursive: true, mode: 0o700 }),
    mkdir(join(stateDir, 'supervisors'), { recursive: true, mode: 0o700 }),
  ]);
  await rm(socketPath, { force: true });
  const credential = randomBytes(32).toString('hex');
  await atomicJSON(join(stateDir, 'runtime.json'), { ...identity, credential });
	const codexAuthOwner = preparedCodexAuthContext
		? await startCodexAuthOwner({
			authFile: preparedCodexAuthContext.authFile,
			projectionFile: codexAuthProjection,
			generation: preparedCodexAuthContext.generation,
            instance: identity.incarnation,
			environment: preparedCodexAuthContext.environment,
			sandboxHome: preparedCodexAuthContext.sandboxHome,
			projectionUID: processProfile.uid,
			projectionGID: processProfile.gid,
			logger: options.logger,
		})
		: null;

	const diagnosticJournal = await DiagnosticJournal.load(join(stateDir,'diagnostic-audit.jsonl'));
 let auditState = { latest_sequence: diagnosticJournal.latest };
	const auditQueue = new PQueue({ concurrency: 1 });
	let auditOpen = true;
	let auditPendingDrops = 0;
	const metricTotals = {
		reconnects_total: 0, takeovers_total: 0, snapshots_total: 0,
		snapshot_bytes_total: 0, snapshot_duration_milliseconds_total: 0,
		replay_gaps_total: 0, output_truncations_total: 0, resynchronizations_total: 0,
		audit_events_dropped_total: 0,
		audit_append_failures_total: 0,
	};
	const flushRetentionGap = async () => {
		const flushed = await diagnosticJournal.flushRetentionGap(performance.now(), (loss, sequence) => ({
			action: 'diagnostic_delivery_gap', runtime_incarnation: identity.incarnation, resource_type: 'runtime',
			resource_id: identity.incarnation, reason: 'local_capacity', outcome: 'dropped',
			occurred_at: new Date().toISOString(), sequence,
			liveness: { authority: 'trusted_runtime', phase: 'retention', ...loss },
		}));
		if (flushed) auditState = { latest_sequence: diagnosticJournal.latest };
	};
	const recordAudit = (action, fields = {}) => {
		if (!auditOpen) return Promise.resolve(null);
		if (auditQueue.size + auditQueue.pending >= AUDIT_PENDING_LIMIT) {
			metricTotals.audit_events_dropped_total++;
			auditPendingDrops++;
			options.logger?.warn?.('runtime audit queue full', { action });
			return Promise.resolve(null);
		}
		let stagedSequence = 0;
		return auditQueue.add(async () => {
		if (auditPendingDrops) {
			const count = auditPendingDrops;
			const gap = { action:'diagnostic_delivery_gap',runtime_incarnation:identity.incarnation,resource_type:'runtime',resource_id:identity.incarnation,
				reason:'producer_capacity',outcome:'dropped',occurred_at:new Date().toISOString(),sequence:diagnosticJournal.latest+1,
				liveness:{authority:'trusted_runtime',phase:'audit_queue_or_append',dropped_count:count} };
			await diagnosticJournal.append('critical',Buffer.from(JSON.stringify(gap)));
			auditPendingDrops -= count;
		}
		const event = {
			action, attempt:Number.isSafeInteger(fields.attempt)&&fields.attempt>=0?fields.attempt:0, runtime_incarnation:identity.incarnation, liveness:{elapsed_ms:Math.round(performance.now()),...fields.liveness}, diagnostic:sanitizeFailure(fields.diagnostic), metadata:diagnosticMetadata(fields.metadata), resource_type: fields.resource_type ?? 'runtime',
			resource_id: fields.resource_id ?? identity.incarnation,
			operation_id: fields.operation_id ?? '', actor_id: fields.actor_id ?? '',
			attachment_id: fields.attachment_id ?? '', reason: fields.reason ?? '',
			outcome: fields.outcome ?? 'succeeded', occurred_at: fields.occurred_at ?? new Date().toISOString(),
			sequence: diagnosticJournal.latest+1,
		};
		stagedSequence = event.sequence;
		await diagnosticJournal.append(fields.reason==='periodic'?'periodic':'critical',Buffer.from(JSON.stringify(event)));
        auditState = {latest_sequence:diagnosticJournal.latest};
		await flushRetentionGap();
		return event;
		}).catch(error => {
			metricTotals.audit_append_failures_total++;
			if (!stagedSequence || diagnosticJournal.latest < stagedSequence) {
				metricTotals.audit_events_dropped_total++;
				auditPendingDrops++;
			}
			options.logger?.warn?.('persist runtime audit event', { action, error });
			return null;
		});
	};

  const previousTerminals = await loadPreviousTerminals(stateDir);
	const terminalOwners = new Map();
	// A terminal ID has one serial owner from the first open attempt onward.
	// Publishing a pending owner in terminalOwners must never create a second
	// queue that can acknowledge a retry before the acceptance fsync completes.
	const terminalQueues = new Map();
	const terminalQueue = id => {
		let queue = terminalQueues.get(id);
		if (!queue) { queue = new PQueue({ concurrency: 1 }); terminalQueues.set(id, queue); }
		return queue;
	};
  let closePromise = null;
	let managerGeneration = 0;
	let managerRevision = 0;
	let managerNotAfter = 0;
	let managerMonotonicDeadline = 0;
	const authorityExpired = () => performance.now() >= managerMonotonicDeadline;
	const staleManager = reason => Object.assign(protocolError('stale_manager', 'manager authority is stale or expired'), {
		reason,
		liveness: { authority: 'trusted_runtime', manager_generation: managerGeneration, manager_revision: managerRevision, remaining_ms: Math.round(managerMonotonicDeadline - performance.now()) },
	});
	const acceptAuthority = message => {
		if (!Number.isSafeInteger(message.generation) || message.generation < 1 ||
			!Number.isSafeInteger(message.revision) || message.revision < 1 ||
			!Number.isSafeInteger(message.not_after_unix_ms)) {
			throw protocolError('invalid_authority', 'manager authority is invalid');
		}
		const remaining = message.not_after_unix_ms - Date.now();
		if (remaining <= 0) throw staleManager('stamp_expired');
		if (remaining > 60_000) throw staleManager('lease_out_of_bound');
		if (message.generation < managerGeneration) throw staleManager('older_generation');
		// Generation is the ownership fence. Revision only orders renewals of the
		// same lease: an older or repeated revision stays valid while that lease is
		// live, but never extends it.
		if (message.generation === managerGeneration && message.revision <= managerRevision) {
			if (authorityExpired()) throw staleManager('lease_expired');
			return false;
		}
		managerGeneration = message.generation;
		managerRevision = message.revision;
		managerNotAfter = message.not_after_unix_ms;
		managerMonotonicDeadline = performance.now() + remaining;
		return true;
	};
	const validFileTarget = (root, name) => trustedFileRoots.includes(root) && typeof name === 'string' && name.length > 0 && name.length <= 4096 && !name.startsWith('/') && name.split('/').every(part => part !== '' && part !== '.' && part !== '..');
	const controlHelpers=createControlHelperBudget();
 const runControlExec=(...args)=>controlHelpers.run(()=>execFileAsync(...args));
 const spawnFileHelper = options.spawnFileHelper ?? spawn;
	const startFileHelper = (operation, args, outputLimit, readErrorCodes = false) => {
		const releaseHelper=controlHelpers.acquire();
 const abortController = new AbortController();
 let child;
 try{child = spawnFileHelper(fileHelperPath, args, { cwd: stateDir, env: trustedSupervisorEnvironment, stdio: ['pipe', 'pipe', 'pipe'], signal: abortController.signal, killSignal: 'SIGKILL' });}catch(error){releaseHelper();throw error;}
		const helperTimer=setTimeout(()=>abortController.abort(),10000);helperTimer.unref();child.once('close',()=>{releaseHelper();clearTimeout(helperTimer);});
 const stdout = [];
 const stderr = [];
		let stdoutBytes = 0;
		let stderrBytes = 0;
		child.stdout.on('data', chunk => {
			stdoutBytes += chunk.length;
			if (stdoutBytes > outputLimit) child.kill('SIGKILL');
			else stdout.push(chunk);
		});
		child.stderr.on('data', chunk => {
			stderrBytes += chunk.length;
			if (stderrBytes <= 64 * 1024) stderr.push(chunk);
		});
		let processError = null;
		child.once('error', error => { processError = error; });
		const closed = new Promise(resolveClose => {
			child.once('close', (code, signal) => resolveClose({ code, signal }));
		});
		const completed = closed.then(({ code }) => {
			if (processError) throw processError;
			if (stdoutBytes > outputLimit) throw protocolError('file_too_large', 'sandbox file exceeded its declared bound');
			if (code !== 0) {
				if (operation === 'read') {
					if (code === 2) throw protocolError('file_not_found', 'sandbox file is missing');
					if (readErrorCodes && code === 3) throw protocolError('file_changed', 'sandbox file is no longer a readable regular file within its root');
					if (readErrorCodes && code === 4) throw protocolError('file_too_large', 'sandbox file exceeds the size limit');
					throw protocolError('file_operation_failed', 'sandbox file could not be read');
				}
				throw protocolError('file_operation_failed', Buffer.concat(stderr).toString().trim() || 'sandbox file operation failed');
			}
			return Buffer.concat(stdout);
		});
		// Always observe completion immediately. The same promise remains the
		// source of the operation result for commit/read and disconnect cleanup.
		void completed.catch(() => {});
		return {
			child,
			completed,
			async write(chunk) {
				if (child.stdin.destroyed || child.stdin.writableEnded) {
					try { await completed; } catch (error) { throw error; }
					throw protocolError('file_operation_failed', 'sandbox file helper closed its input');
				}
				let accepted;
				try { accepted = child.stdin.write(chunk); }
				catch {
					try { await completed; } catch (error) { throw error; }
					throw protocolError('file_operation_failed', 'sandbox file helper rejected input');
				}
				if (accepted) return;
				const drainAbort = new AbortController();
				try {
					await Promise.race([
						once(child.stdin, 'drain', { signal: drainAbort.signal }),
						completed.then(() => { throw protocolError('file_operation_failed', 'sandbox file helper exited before accepting input'); }),
					]);
				} catch (error) {
					if (error?.code !== 'EPIPE' && error?.code !== 'ERR_STREAM_DESTROYED') throw error;
					try { await completed; } catch (completionError) { throw completionError; }
					throw protocolError('file_operation_failed', 'sandbox file helper rejected input');
				} finally {
					drainAbort.abort();
				}
			},
			async abort() {
				child.stdin.destroy();
				child.stdout.destroy();
				child.stderr.destroy();
				if (child.exitCode === null && child.signalCode === null) {
					abortController.abort();
				}
				await closed;
			},
		};
	};
 const writeEnvironmentGuide = guide => writeAgentGuides(AGENTS, processProfile, guide, {
  startFileHelper,
  reportFailure: (kind, code) => recordAudit('agent_environment_guide_failed', {resource_type:'agent',resource_id:kind,reason:code,outcome:'unavailable'}),
 });
 const refreshEnvironmentGuide = () => environmentContextQueue.add(async () => {
  try {
   const current=await readJSON(join(stateDir,'environment-context.json')).catch(error=>{if(error.code==='ENOENT')return null;throw error;});
   if(current)await writeEnvironmentGuide(renderEnvironmentGuide(current.json));
  } catch(error) {
   await recordAudit('agent_environment_guide_failed', {reason:guideFailureCode(error),outcome:'unavailable'});
  }
 });
 const inspectProject = async spec => {
  try {
   const {stdout}=await runControlExec('/usr/local/bin/node',[new URL('./project-preparation.mjs',import.meta.url).pathname,'inspect',JSON.stringify(spec)],{cwd:workspace,uid:processProfile.uid,gid:processProfile.gid,env:{...processProfileEnvironment(processProfile),...effectiveUserEnvironment()},timeout:5000,maxBuffer:16384});
   return JSON.parse(stdout).project_preparation;
  } catch(error) {
   const codes=String(error.stderr??'').match(/"project_preparation_error":"([A-Za-z_]+)"/);
   throw protocolError(codes?.[1]??'setup_inspection_failed','Project inputs could not be verified');
  }
 };

	const abortClientFileOperation = async client => {
			const operation = client.fileWrite ?? client.fileRead;
			delete client.fileWrite;
			delete client.fileRead;
			if (operation?.abort) await operation.abort();
	};
	const admissionFile = join(stateDir, 'admission.json');
	const persistAdmission = options.persistAdmission ?? atomicJSON;
	const savedAdmission = await readJSON(admissionFile).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
	let admission = savedAdmission && Number.isSafeInteger(savedAdmission.revision)
		? savedAdmission
		: { open: true, revision: 0, operation_id: '' };
	let admissionOpen = admission.open;
  const allocationFile = join(stateDir, 'output-allocation.json');
  const outputOwner = options.outputOwner ?? process.env.PANDBOX_RUNTIME_OUTPUT_OWNER ?? '';
  let outputAllocation = await readJSON(allocationFile).catch(error => error.code === 'ENOENT' ? { owner_id: outputOwner, operation_id: '', sequence: 0, allocated_bytes: options.outputAllocationBytes ?? 0 } : Promise.reject(error));
  if (outputAllocation.owner_id !== outputOwner) throw new Error('output_storage_owner_mismatch');
  const outputStore = await ExecutionJournalStore.open(join(stateDir, 'execution-output'), { limit: outputAllocation.allocated_bytes, hooks: {
    ...options.outputStorageHooks,
    readCheckpoint: async id => {
      const execution = await readJSON(join(stateDir, 'executions', `${id}.json`)).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
      return Number.isSafeInteger(execution?.output_checkpoint) ? execution.output_checkpoint : null;
    },
  } });
  const executions = await loadPreviousExecutions(stateDir, limits.journalBytes, outputStore, () => metricTotals.output_truncations_total++);
 const executionDiagnostics=startExecutionDiagnostics({executions,recordAudit,stateDir,role:identity.role,
 collectionFailed: reason => options.logger?.warn?.('execution diagnostics journal unavailable', { code: reason }),
 activeResources:()=>[...terminalOwners.values()].some(owner=>owner.terminal?.status!=='ended'),cleanupTrace:async root=>{
 const helper=startFileHelper('trace-cleanup',['provider-trace-cleanup','-root',root],1);
 let timer;
 try{await Promise.race([helper.completed,new Promise((_,reject)=>{timer=setTimeout(()=>reject(protocolError('trace_cleanup_timeout','Provider trace cleanup was not confirmed')),3000);})]);await rmdir(root);}
 finally{clearTimeout(timer);void helper.abort().catch(()=>{});}
 },...options.executionDiagnostics});
  // Reapply a persisted contraction before accepting work after a crash.
  try {
    if (outputAllocation.reclaim_execution_id) await outputStore.reclaim(outputAllocation.reclaim_execution_id, outputAllocation.reclaim_cursor);
    await outputStore.setLimit(outputAllocation.allocated_bytes);
  } catch (error) { outputStore.fail(error); }
  const outputCapacityWaiters = new Set();
  async function prepareOutputCapacity(execution, data) {
    if (execution.output_scope === 'operation' || outputStore.failure || !execution.journal.needsSegment(data) || outputStore.bytes + SEGMENT_CHARGE <= outputStore.limit) return;
    // Wait outside both the journal and execution queues. The bounded capture
    // queue backpressures the child while independent inspection/control runs.
    // A reclaimed, empty grant can be replenished without failing capture.
    const deadline = Date.now() + 10_000;
    do {
      for (const client of clients) if (client.executionSubscriptions?.has(execution.id)) send(client, { type: 'execution.state', execution: { ...publicExecution(execution), output_pending_bytes: data.length } });
      await new Promise(resolve => {
        let timer;
        const done = () => { clearTimeout(timer); outputCapacityWaiters.delete(done); resolve(); };
        outputCapacityWaiters.add(done);
        timer = setTimeout(done, 2000);
      });
      if (outputStore.bytes + SEGMENT_CHARGE <= outputStore.limit || outputStore.oldest() || execution.status !== 'running') return;
    } while (Date.now() < deadline);
    throw protocolError('output_allocation_unavailable', 'Execution output allocation could not be replenished');
  }
	for (const terminal of previousTerminals) {
		if (terminal?.end_reason === 'runtime_lost' && terminal.detected_at) {
			await recordAudit('terminal_ended', { resource_type: 'terminal', resource_id: terminal.id, operation_id: terminal.operation_id, reason: 'runtime_lost', outcome: 'lost' });
		}
	}
	for (const execution of executions.values()) {
		if (execution.reason === 'runtime_lost' && execution.detected_at) await recordAudit('execution_ended', { resource_type: 'execution', resource_id: execution.id, reason: 'runtime_lost', outcome: 'lost' });
	}
  const clients = new Set();
	const fileCleanups = new Set();
	const trackFileCleanup = client => {
		if (client.fileCleanup) return client.fileCleanup;
		const cleanup = abortClientFileOperation(client);
		client.fileCleanup = cleanup;
		fileCleanups.add(cleanup);
		void cleanup.finally(() => fileCleanups.delete(cleanup));
		return cleanup;
	};
	  const newTerminalOwner = (terminal, reservedID = terminal?.id, committed = Boolean(terminal)) => {
		if (terminal) terminal = initializeTerminalControl(terminal, controlNow(), controlPolicy);
		const owner = {
			terminal, process: null, engine: null, snapshot: null,
			snapshotCursor: 0, replay: [], replayBytes: 0,
			stopTimer: null, captureRetryTimer: null, captureRetryPending: false,
			captureRetryAttempt: 0, captureRetryRevision: 0,
			pausePublicationPending: false, captureRecoveryPending: false,
			controlTimer: null, controlRetryTimer: null, controlRetryCandidate: null, controlRetryAttempt: 0,
			sequence: terminal?.latest_cursor ?? 0,
			queue: new PQueue({ concurrency: 1 }), lifecycleQueue: reservedID ? terminalQueue(reservedID) : new PQueue({ concurrency: 1 }),
			accepted: committed, outputFlow: null, agentObserverClose: null, agentObserverHealthy: false, agentLookupAbort: null,
		};
		owner.outputFlow = new BoundedWorkQueue({
			highBytes: limits.workQueueBytes,
			highItems: limits.workQueueItems,
			pause: () => owner.process?.pause(),
			resume: () => owner.process?.resume(),
			onError: error => options.logger?.warn?.('terminal output operation failed', { terminal_id: owner.terminal?.id, error }),
			onState: options.onTerminalOutputQueueState,
		});
		if (terminal?.id) terminalOwners.set(terminal.id, owner);
		return owner;
	};
	for (const terminal of previousTerminals) newTerminalOwner(terminal);
  const journalBudgetQueue = new PQueue({ concurrency: 1 });
  const executionStateQueue = new PQueue({ concurrency: 1 });
  // Manager authority and admission publication share one owner. In
  // particular, a delayed write from an older bridge must finish before a
  // newer authority claim or admission revision can be acknowledged.
  const admissionQueue = new PQueue({ concurrency: 1 });
	let acceptingTerminalStarts = admissionOpen;
	let pendingTerminalStarts = 0;
	let terminalStartWaiters = [];
	const admittedTerminalMessages = new WeakSet();
	const waitForTerminalStarts = () => pendingTerminalStarts === 0 ? Promise.resolve() : new Promise(resolve => terminalStartWaiters.push(resolve));
	const runAdmittedTerminalStart = async (message, operation) => {
		if (!acceptingTerminalStarts) throw protocolError('admission_closed', 'sandbox lifecycle admission is closed');
		pendingTerminalStarts++;
		admittedTerminalMessages.add(message);
		try {
			return await operation();
		} finally {
			pendingTerminalStarts--;
			if (pendingTerminalStarts === 0) {
				const waiters = terminalStartWaiters;
				terminalStartWaiters = [];
				for (const resolve of waiters) resolve();
			}
		}
	};
  const environmentContextQueue = new PQueue({concurrency:1});
  const executionQueues = new Map();
  const executionOutputFlows = new Map();
	const executionLifecycleOwners = new Map();
	// Live executions: stdin writers and pending pair-channel requests. Input has
	// its own queue so a payload that is slow to read stdin cannot stall the
	// output journal of the same execution.
	const liveInputs = new Map();
	const liveInputQueues = new Map();
	// The sequenced input of each live execution this agent process spawned:
	// the highest sequence it resolved, its digest and result. Constant
	// memory; an execution loaded after an agent restart has none.
	const liveInputSequences = new WeakMap();
	const peerRequests = new Map();
	const liveInputQueue = id => {
		let queue = liveInputQueues.get(id);
		if (!queue) { queue = new PQueue({ concurrency: 1 }); liveInputQueues.set(id, queue); }
		return queue;
	};
  const executionQueue = id => {
    let queue = executionQueues.get(id);
    if (!queue) { queue = new PQueue({ concurrency: 1 }); executionQueues.set(id, queue); }
    return queue;
  };
	const retireExecutionQueue = id => {
		if (executionLifecycleOwners.has(id)) return;
		const queue = executionQueues.get(id);
		if (!queue) return;
		void queue.onIdle().then(() => {
			if (executionQueues.get(id) === queue && queue.pending === 0 && queue.size === 0 && !executionLifecycleOwners.has(id)) {
				executionQueues.delete(id);
			}
		});
	};
	const releaseClosedTerminal = owner => {
		if (!owner.terminal?.closed || owner.process || owner.terminal.status !== 'ended') return;
    clearTimeout(owner.stopTimer);
    owner.stopTimer = null;
		cancelTerminalCaptureRetry(owner);
		if (owner.controlTimer) clearTimeout(owner.controlTimer);
		if (owner.controlRetryTimer) clearTimeout(owner.controlRetryTimer);
		owner.controlTimer = null;
		owner.controlRetryTimer = null;
		owner.controlRetryCandidate = null;
		owner.controlRetryAttempt = 0;
		owner.engine?.dispose();
		owner.engine = null;
		owner.snapshot = null;
		owner.replay = [];
		owner.replayBytes = 0;
	};
	const recoverTerminalStop = async (owner, force = false) => {
    if (owner.terminal.status === 'ended') return;
    const result = await (options.cleanupTerminal ?? cleanupTerminal)({
      contract: identity.contract, id: owner.terminal.id,
      operation_id: owner.terminal.operation_id, generation: owner.terminal.generation,
      incarnation: identity.incarnation, fingerprint: owner.terminal.spec_fingerprint, force,
    }, { stateDir, supervisorPath });
    owner.terminal.cleanup_status = result.confirmed ? 'confirmed' : 'unconfirmed';
    owner.terminal.cleanup_reason = result.reason;
    if (result.confirmed) {
      owner.process = null;
      owner.terminal.status = 'ended';
      owner.terminal.end_reason = 'user_terminated';
      owner.terminal.detected_at = new Date().toISOString();
      await owner.agentObserverClose?.();
      owner.agentObserverClose = null;
    } else {
      owner.terminal.end_reason = 'termination_unconfirmed';
    }
    await persistTerminal(owner);
    await recordAudit('terminal_cleanup_result', {
      resource_type: 'terminal', resource_id: owner.terminal.id,
      operation_id: owner.terminal.operation_id, reason: result.reason,
      outcome: result.confirmed ? 'confirmed' : 'unconfirmed', attempt: owner.terminal.termination_attempts,
    });
    publishTerminalState(owner);
    releaseClosedTerminal(owner);
  };
  const appendTerminalReplay = (owner, operation) => {
		if (owner.terminal.display_state === 'paused') return;
		owner.replay.push(operation);
		owner.replayBytes += operation.type === 'data' ? operation.data.length : 16;
	};
	const pauseTerminalDisplay = (owner, reason) => {
		const entered = owner.terminal.display_state !== 'paused';
		const changed = entered || owner.terminal.display_reason !== reason;
		if (entered) metricTotals.replay_gaps_total++;
		owner.replay = [];
		owner.replayBytes = 0;
		owner.terminal.display_state = 'paused';
		owner.terminal.display_reason = reason;
		owner.terminal.display_cursor = owner.snapshotCursor;
		if (changed) owner.pausePublicationPending = true;
		if (reason === 'snapshot_capture_failed') owner.captureRecoveryPending = true;
		for (const client of clients) {
			if (client.terminalAttached && client.terminalID === owner.terminal.id) client.displayPaused = true;
		}
		return changed;
	};
	const checkpointTerminal = owner => {
		if (!owner.engine?.isParserGround()) return { status: 'deferred', recovered: false };
		try {
			// Publish the checkpoint only after capture completed. Until then the
			// previous immutable snapshot and every accepted replay operation stay
			// authoritative.
			const snapshot = owner.engine.capture({ scrollback: limits.scrollback });
			const recovered = owner.terminal.display_state === 'paused';
			owner.snapshot = snapshot;
			owner.snapshotCursor = owner.sequence;
			owner.replay = [];
			owner.replayBytes = 0;
			owner.terminal.display_state = 'live';
			owner.terminal.display_reason = '';
			owner.terminal.display_cursor = owner.sequence;
			return { status: 'captured', recovered };
		} catch (error) {
			options.logger?.warn?.('terminal snapshot capture failed', { terminal_id: owner.terminal.id, error });
			return { status: 'failed', recovered: false };
		}
	};
	const enforceTerminalReplayBudget = (owner, checkpoint) => {
		if (owner.terminal.display_state === 'paused' && checkpoint.status === 'failed') {
			return pauseTerminalDisplay(owner, 'snapshot_capture_failed');
		}
		if (owner.terminal.display_state !== 'paused' && owner.replayBytes > limits.parserReplayBytes) {
			return pauseTerminalDisplay(owner, checkpoint.status === 'failed' ? 'snapshot_capture_failed' : 'parser_boundary_unavailable');
		}
		return false;
	};
	function cancelTerminalCaptureRetry(owner) {
		owner.captureRetryRevision++;
		if (owner.captureRetryTimer) clearTimeout(owner.captureRetryTimer);
		owner.captureRetryTimer = null;
		owner.captureRetryPending = false;
		owner.captureRetryAttempt = 0;
		owner.pausePublicationPending = false;
		owner.captureRecoveryPending = false;
	}
	function scheduleTerminalCaptureRetry(owner) {
		if (closePromise || owner.captureRetryPending || owner.terminal?.display_state !== 'paused' || (!owner.pausePublicationPending && !owner.captureRecoveryPending) || !owner.engine || !['starting', 'running'].includes(owner.terminal.status) || terminalOwners.get(owner.terminal.id) !== owner) return;
		owner.captureRetryPending = true;
		const revision = ++owner.captureRetryRevision;
		const delay = captureRetryDelays[Math.min(owner.captureRetryAttempt++, captureRetryDelays.length - 1)];
		owner.captureRetryTimer = setTimeout(() => {
			owner.captureRetryTimer = null;
			void owner.queue.add(async () => {
				if (closePromise || owner.captureRetryRevision !== revision || owner.terminal?.display_state !== 'paused' || (!owner.pausePublicationPending && !owner.captureRecoveryPending) || !owner.engine || !['starting', 'running'].includes(owner.terminal.status) || terminalOwners.get(owner.terminal.id) !== owner) return;
				if (owner.pausePublicationPending) {
					await persistTerminal(owner);
					owner.pausePublicationPending = false;
					publishTerminalState(owner);
				}
				if (!owner.captureRecoveryPending) return;
				const checkpoint = checkpointTerminal(owner);
				await finalizeTerminalCheckpoint(owner, checkpoint);
			}).catch(error => options.logger?.warn?.('terminal snapshot retry failed', { terminal_id: owner.terminal?.id, error })).finally(() => {
				if (owner.captureRetryRevision !== revision) return;
				owner.captureRetryPending = false;
				if (owner.terminal?.display_state === 'paused' && (owner.pausePublicationPending || owner.captureRecoveryPending)) scheduleTerminalCaptureRetry(owner);
			});
		}, delay);
		owner.captureRetryTimer.unref?.();
	}
	async function finalizeTerminalCheckpoint(owner, checkpoint) {
		enforceTerminalReplayBudget(owner, checkpoint);
		try {
			await persistTerminal(owner);
		} catch (error) {
			// A recovered display is not published until its projection commits.
			// Keep attachments fail-closed and retry from the new immutable
			// checkpoint if the local durable write was temporarily unavailable.
			if (checkpoint.recovered) {
				pauseTerminalDisplay(owner, 'snapshot_capture_failed');
			}
			if (owner.terminal.display_state === 'paused' && (owner.pausePublicationPending || owner.captureRecoveryPending)) scheduleTerminalCaptureRetry(owner);
			throw error;
		}
		if (owner.pausePublicationPending && owner.terminal.display_state === 'paused') {
			owner.pausePublicationPending = false;
			publishTerminalState(owner);
		}
		if (checkpoint.status === 'captured') cancelTerminalCaptureRetry(owner);
		if (checkpoint.recovered) {
			metricTotals.resynchronizations_total++;
			await resyncPausedClients(owner);
		} else if (owner.terminal.display_state === 'paused' && (owner.pausePublicationPending || owner.captureRecoveryPending)) {
			scheduleTerminalCaptureRetry(owner);
		}
	}
  const enqueue = (queue, operation) => { void queue.add(operation).catch(error => options.logger?.warn?.('runtime background operation failed', { error })); };
	const persistExecutionRecord = options.persistExecution ?? persistExecution;
  const persistExecutionState = execution => {
    const snapshot = durableExecution(execution);
    return executionStateQueue.add(() => persistExecutionRecord(stateDir, snapshot));
  };
  const route = (message, operation) => {
    if (message.type === 'authority.claim' || message.type === 'authority.heartbeat' ||
        message.type === 'runtime.close_admission' || message.type === 'runtime.open_admission' || message.type === 'output.storage.allocate') {
      return admissionQueue.add(operation);
    }
	if (message.type?.startsWith('terminal.')) {
		if (message.type === 'terminal.list') {
			const pending = [...terminalOwners.values()].filter(owner => !owner.accepted);
			return Promise.all(pending.map(owner => owner.lifecycleQueue.add(() => {}))).then(operation);
		}
		const owner = terminalOwners.get(message.terminal_id);
		if (owner) {
			const queue = !owner.accepted || message.type === 'terminal.open' ? owner.lifecycleQueue : owner.queue;
			const queued = () => queue.add(operation, { priority: message.type === 'terminal.terminate' ? 10 : 0 });
			if (message.type === 'terminal.control.prepare' || message.type === 'terminal.attach') return admissionQueue.add(queued);
			return message.type === 'terminal.open' && !owner.accepted ? runAdmittedTerminalStart(message, queued) : queued();
		}
		if (message.type === 'terminal.open') return runAdmittedTerminalStart(message, () => terminalQueue(message.terminal_id).add(operation));
		// Unknown terminate and a delayed open for the same terminal ID must
		// share the same lifecycle owner. The terminate may publish a durable
		// tombstone which the old open then observes instead of spawning.
		if (message.type === 'terminal.terminate') return terminalQueue(message.terminal_id).add(operation, { priority: 10 });
		return operation();
	}
    if ((message.type === 'execution.input' || message.type === 'execution.input_once') && message.execution_id) return liveInputQueue(message.execution_id).add(operation);
    if (message.type === 'execution.peer_reply') return operation();
    if (message.type?.startsWith('execution.') && message.execution_id) {
      return executionQueue(message.execution_id).add(operation, { priority: message.type === 'execution.cancel' ? 10 : 0 })
        .finally(() => retireExecutionQueue(message.execution_id));
    }
		// Capture finite barriers for work already accepted at inspection time.
		// Output accepted later does not extend the barrier, so a noisy terminal
		// cannot starve inventory while the snapshot stays internally ordered.
		if (message.type === 'runtime.inspect' || message.type === 'execution.list' || message.type === 'sandbox.subscribe') {
			return Promise.all([...terminalOwners.values()].map(owner => owner.outputFlow.barrier()).concat([...executionOutputFlows.values()].map(flow => flow.barrier())))
				.then(() => Promise.all([...terminalOwners.values()].flatMap(owner => [owner.lifecycleQueue.add(() => {}), owner.queue.add(() => {})]).concat([...executionQueues.values()].map(queue => queue.add(() => {})))))
				.then(operation);
		}
    return operation();
  };
  const send = (client, message) => client.writer.send(message);
  const broadcast = (owner, message) => {
    for (const client of clients) if (client.terminalAttached && client.terminalID === owner.terminal.id) sendTerminalEvent(client, message);
  };
  const publicTerminal = (owner, client = null) => {
    if (!owner?.terminal) return null;
	const { pending_controller_id, pending_controller_intent_epoch, controller_client_id, control_operations, control, ...value } = owner.terminal;
    const liveObservation = agentObservationCurrent(owner);
    const agent = liveObservation ? { ...value.agent, observed_at: new Date().toISOString() } : value.agent;
    return {
		...value,
		...(agent ? { agent } : {}),
		controller_id: owner.terminal.controller_id ?? '',
		controller_epoch: owner.terminal.controller_epoch ?? 0,
		...(client ? { control: terminalControlView(owner.terminal, { clientID: client.clientID, attachmentID: client.attachmentID }, controlNow()) } : {}),
	};
  };
	const exactTerminal = message => {
		const owner = terminalOwners.get(message.terminal_id);
		if (!owner?.terminal) throw protocolError('terminal_not_found', 'terminal was not found');
		if (message.generation !== undefined && owner.terminal.generation !== message.generation) throw protocolError('terminal_mismatch', 'terminal generation does not match');
		return owner;
	};
	const exactController = (client, message, owner = exactTerminal(message)) => {
		exactAttachment(client, message);
		if (owner.terminal.controller_id !== client.attachmentID || owner.terminal.controller_epoch !== message.controller_epoch) throw protocolError('stale_controller', 'terminal controller epoch is stale');
		return owner;
	};
	const persistTerminalRecord = options.persistTerminal ?? atomicJSON;
  const persistTerminal = owner => persistTerminalRecord(join(stateDir, 'terminals', `${owner.terminal.id}.json`), owner.terminal);
	const persistTerminalCandidate = async (owner, candidate) => {
		const filename = join(stateDir, 'terminals', `${candidate.id}.json`);
		// Visibility after a failed directory fsync is not proof of durability.
		// Publish only after the storage operation confirms every boundary; an
		// exact retry can commit the same candidate after storage recovers.
		await persistTerminalRecord(filename, candidate);
		owner.terminal = candidate;
	};
  const sandboxMetadata = createSandboxMetadata({
    incarnation: identity.incarnation,
    inventory: () =>
      [...terminalOwners.values()]
        .filter(
          (owner) =>
            owner.accepted &&
            !owner.terminal.closed &&
            owner.terminal.status !== "ended",
        )
        .map((owner) => publicTerminal(owner)),
    healthyAgents: () =>
      [...terminalOwners.values()]
        .filter(
          (owner) =>
            agentObservationCurrent(owner) && owner.terminal.status !== "ended",
        )
        .map((owner) => owner.terminal.id),
    send,
  });
  const publishTerminalState = owner => {
    sandboxMetadata.publish(publicTerminal(owner));
	for (const client of clients) {
		if (!client.terminalAttached || client.terminalID !== owner.terminal.id) continue;
		sendTerminalEvent(client, { type: 'terminal.state', terminal: publicTerminal(owner, client), control: terminalControlView(owner.terminal, { clientID: client.clientID, attachmentID: client.attachmentID }, controlNow()) });
	}
  };
	const clearControlTimer = owner => {
		if (owner.controlTimer) clearTimeout(owner.controlTimer);
		owner.controlTimer = null;
	};
	const scheduleControlTimer = owner => {
		clearControlTimer(owner);
		if (!owner.terminal || owner.terminal.closed) return;
		const deadline = terminalControlDeadline(owner.terminal);
		if (!deadline) return;
		owner.controlTimer = setTimeout(() => {
			owner.controlTimer = null;
			enqueue(owner.queue, async () => {
				if (!owner.terminal) return;
				let candidate = normalizeTerminalControl(owner.terminal, controlNow());
				candidate = expireTerminalControl(candidate, controlNow());
				if (candidate !== owner.terminal) {
					await commitControlCandidate(owner, candidate);
					publishTerminalState(owner);
				}
				scheduleControlTimer(owner);
			});
		}, Math.max(0, deadline - controlNow()));
		owner.controlTimer.unref?.();
	};
	const sameReceipt = (left, right) => JSON.stringify(left) === JSON.stringify(right);
	const receiptDelta = (base, candidate) => {
		const before = base.control_operations ?? {};
		const after = candidate.control_operations ?? {};
		const delta = [];
		for (const operationID of new Set([...Object.keys(before), ...Object.keys(after)])) {
			const beforePresent = Object.hasOwn(before, operationID);
			const afterPresent = Object.hasOwn(after, operationID);
			if (beforePresent === afterPresent && sameReceipt(before[operationID], after[operationID])) continue;
			delta.push({ operationID, beforePresent, before: before[operationID], afterPresent, after: after[operationID] });
		}
		return delta;
	};
	const applyReceiptDelta = (current, delta) => {
		const operations = { ...(current ?? {}) };
		let conflict = false;
		for (const change of delta) {
			const present = Object.hasOwn(operations, change.operationID);
			if (present !== change.beforePresent || !sameReceipt(operations[change.operationID], change.before)) {
				conflict = true;
				continue;
			}
			if (change.afterPresent) operations[change.operationID] = change.after;
			else delete operations[change.operationID];
		}
		return { operations, conflict };
	};
	const scheduleControlRetry = (owner, candidate, grantDeadline = 0, retry = null) => {
		owner.controlRetryCandidate = retry ?? {
			baseRevision: owner.terminal.control.revision,
			candidate,
			grantDeadline,
			receipts: receiptDelta(owner.terminal, candidate),
		};
		if (owner.controlRetryTimer) return;
		const delays = [100, 250, 500, 1_000, 2_000];
		const delay = delays[Math.min(owner.controlRetryAttempt, delays.length - 1)];
		owner.controlRetryAttempt++;
		owner.controlRetryTimer = setTimeout(() => {
			owner.controlRetryTimer = null;
			enqueue(owner.queue, async () => {
				const pending = owner.controlRetryCandidate;
				if (!pending || !owner.terminal || owner.terminal.control.revision !== pending.baseRevision) {
					owner.controlRetryCandidate = null;
					owner.controlRetryAttempt = 0;
					return;
				}
				try {
					if (pending.grantDeadline && controlNow() >= pending.grantDeadline) {
						const expired = expireTerminalControl(owner.terminal, controlNow());
						if (expired !== owner.terminal) await persistTerminalCandidate(owner, expired);
						owner.controlRetryCandidate = null;
						owner.controlRetryAttempt = 0;
						publishTerminalState(owner);
						scheduleControlTimer(owner);
						return;
					}
					// Output/lifecycle persistence may advance while the durable control
					// write is being retried. Rebase only the owned control projection and
					// its receipt onto the latest terminal record so retry cannot roll back
					// cursor, status, geometry, or other independently owned fields.
					const receipts = applyReceiptDelta(owner.terminal.control_operations, pending.receipts);
					if (receipts.conflict) {
						owner.controlRetryCandidate = null;
						owner.controlRetryAttempt = 0;
						scheduleControlTimer(owner);
						return;
					}
					let candidate = initializeTerminalControl({
						...owner.terminal,
						control: pending.candidate.control,
						// A retry owns its control transition and any receipts it changed,
						// but not the complete receipt collection. Preparations committed
						// while the fsync was failing must survive the retry.
						control_operations: receipts.operations,
					}, controlNow(), controlPolicy);
					candidate = normalizeTerminalControl(candidate, controlNow());
					candidate = expireTerminalControl(candidate, controlNow());
					await persistTerminalCandidate(owner, candidate);
					owner.controlRetryCandidate = null;
					owner.controlRetryAttempt = 0;
					publishTerminalState(owner);
					scheduleControlTimer(owner);
				} catch {
					scheduleControlRetry(owner, pending.candidate, pending.grantDeadline, pending);
				}
			});
		}, delay);
		owner.controlRetryTimer.unref?.();
	};
	const commitControlCandidate = async (owner, candidate, grantDeadline = 0) => {
		try {
			await persistTerminalCandidate(owner, candidate);
			owner.controlRetryCandidate = null;
			owner.controlRetryAttempt = 0;
			if (owner.controlRetryTimer) clearTimeout(owner.controlRetryTimer);
			owner.controlRetryTimer = null;
			scheduleControlTimer(owner);
		} catch (error) {
			scheduleControlRetry(owner, candidate, grantDeadline);
			throw error;
		}
	};
	for (const owner of terminalOwners.values()) scheduleControlTimer(owner);

  async function enforceTotalJournalBudget() {
    for (const execution of executions.values()) {
      if (execution.output_scope === 'operation' || !execution.journal) continue;
      if (!execution.output_truncated && execution.journal.truncated) metricTotals.output_truncations_total++;
      execution.output_truncated = execution.journal.truncated;
    }
    const limit = limits.totalJournalBytes;
    const compact = new Set();
    const ordered = [...executions.values()].filter(execution => execution.output_scope === 'operation').sort((left, right) => String(left.created_at).localeCompare(String(right.created_at)));
    let retained = ordered.reduce((total, execution) => total + (execution.journal?.bytes ?? 0), 0);
    while (retained > limit) {
      const victim = ordered.find(execution => execution.journal?.chunks.length);
      if (!victim) break;
      const before = victim.journal.bytes;
		const wasTruncated = victim.output_truncated;
      await victim.journal.dropOldest();
      retained -= before - victim.journal.bytes;
      Object.assign(victim, {
        earliest_cursor: victim.journal.earliest,
        latest_cursor: victim.journal.latest,
        output_truncated: true,
      });
		if (!wasTruncated) metricTotals.output_truncations_total++;
      compact.add(victim);
    }
    for (const execution of compact) {
      await execution.journal.compact();
      await persistExecutionState(execution);
    }
  }

  await journalBudgetQueue.add(enforceTotalJournalBudget);

  async function openTerminal(message) {
    if (!validID(message.terminal_id) || !validID(message.operation_id) || !Number.isInteger(message.generation) || message.generation < 1) throw rejectedOperation(protocolError('invalid_terminal', 'terminal identity is invalid'));
    const existing = terminalOwners.get(message.terminal_id);
    if (existing) {
		if (existing.acceptanceError) throw rejectedOperation(existing.acceptanceError);
		if (existing.terminal.generation === message.generation && existing.terminal.operation_id === message.operation_id && existing.terminal.spec_fingerprint === message.spec_fingerprint) return publicTerminal(existing);
		throw rejectedOperation(protocolError('terminal_conflict', 'terminal identity has a different specification'));
	}
    const active = [...terminalOwners.values()].filter(owner => ['starting', 'running', 'stopping'].includes(owner.terminal.status)).length;
    if (active >= limits.maxTerminals) throw rejectedOperation(protocolError('terminal_capacity_exhausted', 'runtime terminal capacity is exhausted'));
    const resourceOwners=[...terminalOwners.values()].filter(owner=>owner.terminal.status!=='ended').length + [...executions.values()].filter(value=>value.process||value.resource_owner_lost||['active','retained','stopping','unknown'].includes(value.resource_state)).length;
 if(resourceOwners>=limits.maxResourceOwners)throw rejectedOperation(protocolError('resource_capacity_exhausted','Sandbox process-owner capacity is exhausted'));

    if (message.generation !== 1) throw rejectedOperation(protocolError('terminal_generation_conflict', 'new terminal resources must start at generation one'));
    const cols = validSize(message.cols, 500) ? message.cols : 100;
    const rows = validSize(message.rows, 200) ? message.rows : 30;
    let ownedChild = null;
	    const owner = newTerminalOwner(null, message.terminal_id);
    owner.engine = terminalEngineFactory({
      Terminal: headless.Terminal, SerializeAddon, cols, rows, scrollback: limits.scrollback,
      writePTY(data) { if (ownedChild && owner.process === ownedChild) ownedChild.write(data); },
    });
    owner.snapshot = owner.engine.capture();
 const supervisorState = join(stateDir, 'supervisors', `${message.terminal_id}.json`);
    const shell = Array.isArray(message.argv) && message.argv.length > 0 ? message.argv : ['/bin/bash', '--noprofile', '--norc', '-i'];
	const launchKind = Object.hasOwn(AGENTS, message.launch_kind) ? message.launch_kind : 'terminal';
	const launchEnvironment = { ...(message.environment ?? {}) };
	const trustedLaunchEnvironment = {};
    const claudeSocket = launchKind === 'claude'
      ? `/tmp/.pandbox-claude-${randomBytes(12).toString('hex')}/hook.sock` : '';
    if (claudeSocket) trustedLaunchEnvironment.PANDBOX_CLAUDE_OBSERVER_SOCKET = claudeSocket;
	const candidateCodexAdapter = launchKind === 'codex' ? CODEX_OBSERVER_ADAPTERS[message.agent_adapter] : undefined;
	const codexAdapter = candidateCodexAdapter &&
		(!message.agent_adapter || message.agent_adapter === candidateCodexAdapter.protocol) &&
		(!message.metadata_provider || message.metadata_provider === candidateCodexAdapter.observer)
		? candidateCodexAdapter : undefined;
	const supportedCodex = Boolean(codexAdapter);
	let codexSocketDirectory = '';
	if (supportedCodex) {
		const socketNonce = randomBytes(12).toString('hex');
		// Keep the full Unix socket path below Linux's 108-byte sockaddr_un limit,
		// regardless of the accepted terminal ID length.
		codexSocketDirectory = `/tmp/.pandbox-codex-${socketNonce}`;
		Object.assign(trustedLaunchEnvironment, {
			PANDBOX_CODEX_OBSERVER_PROXY: join(codexSocketDirectory, 'proxy.sock'),
			PANDBOX_CODEX_OBSERVER_UPSTREAM: join(codexSocketDirectory, 'upstream.sock'),
		});
	}
    let processSpec;
	try {
		processSpec = buildProcessSpec(processProfile, {
			mode: 'terminal', resourceID: message.terminal_id,
			operationFingerprint: message.spec_fingerprint ?? createHash('sha256').update(`${message.operation_id}\0${message.generation}`).digest('hex'),
			argv: shell, cwd: message.working_dir || workspace, environment: launchEnvironment,
			defaultEnvironment: effectiveUserEnvironment(),
			trustedEnvironment: trustedLaunchEnvironment,
		});
	} catch (error) {
		owner.engine.dispose();
		throw rejectedOperation(error);
	}
    owner.terminal = {
      id: message.terminal_id, operation_id: message.operation_id, generation: message.generation,
	  spec_fingerprint: message.spec_fingerprint,
      runtime_incarnation: identity.incarnation, supervisor_pid: 0, payload_pid: 0,
      status: 'starting', controller_id: '', controller_epoch: 0,
      controller_intent_epoch: 0,
      display_state: 'live', display_reason: '', display_cursor: 0,
      earliest_cursor: 1, latest_cursor: 0, output_truncated: false,
      cols, rows, process_profile_id: processSpec.profile_id, process_profile_digest: processSpec.profile_digest,
      process_spec_digest: processSpec.digest, created_at: new Date().toISOString(), started_at: null,
	  launch_kind: launchKind,
      ...(launchKind === 'claude' ? { agent: {
        kind: 'claude', activity: 'unknown', revision: 0, pending_input_count: 0,
        binding_state: 'unbound', observer_state: 'initializing',
      } } : {}),
	  ...(launchKind === 'codex' ? { agent: { kind: 'codex', activity: 'unknown', revision: 0, pending_input_count: 0, binding_state: 'unbound', observer_state: supportedCodex ? 'initializing' : 'unverified', model_state: 'pending', effort_state: 'pending', repository_state: 'pending', status_reason: supportedCodex ? 'Waiting for Codex session' : 'Additional Codex activity metadata was not verified for this artifact', status_reason_code: supportedCodex ? 'observer_initializing' : 'observer_unverified', observed_at: null } } : {}),
      vt_profile: VT_PROFILE, vt_state: defaultVTState(),
	};
	owner.terminal = initializeTerminalControl(owner.terminal, controlNow(), controlPolicy);
	terminalOwners.set(owner.terminal.id, owner);
    // The immutable acceptance record must exist before the shell can perform
    // any side effect. A failed fsync therefore means the payload never ran.
    try {
      await refreshEnvironmentGuide();
      await persistTerminal(owner);
    } catch (error) {
	  // Keep the rejected reservation until requests already queued behind this
	  // acceptance attempt observe the same outcome. Otherwise a concurrent
	  // exact retry could start a new process after the first fsync failed.
	  owner.acceptanceError = error;
	  owner.engine.dispose();
	  void owner.lifecycleQueue.onIdle().then(() => {
		if (terminalOwners.get(owner.terminal.id) === owner && owner.acceptanceError) terminalOwners.delete(owner.terminal.id);
	  });
      throw rejectedOperation(error);
    }
	if(launchKind==='codex') await recordAudit(supportedCodex?'codex_observer_selected':'codex_observer_unavailable',{resource_type:'terminal',resource_id:owner.terminal.id,operation_id:owner.terminal.operation_id,reason:supportedCodex?'frozen_evidence_verified':'observer_unverified',outcome:supportedCodex?'selected':'unavailable'});
	if (supportedCodex) {
		try {
			owner.agentLookupAbort = new AbortController();
			const closeObserver = await AGENTS[launchKind].startObserver({
				socketDirectory: codexSocketDirectory,
				proxyPath: trustedLaunchEnvironment.PANDBOX_CODEX_OBSERVER_PROXY,
				upstreamPath: trustedLaunchEnvironment.PANDBOX_CODEX_OBSERVER_UPSTREAM,
				uid: processProfile.uid, gid: processProfile.gid,
				logger: options.logger,
				onHealth: healthy => { const changed=owner.agentObserverHealthy!==healthy; owner.agentObserverHealthy=healthy; if(changed) void recordAudit(healthy?'codex_observer_reconnected':'codex_observer_disconnected',{resource_type:'terminal',resource_id:owner.terminal.id,reason:healthy?'upstream_connected':'upstream_disconnected',outcome:healthy?'ready':'unavailable'}); },
				onDiagnostic: diagnostic => {void recordAudit('codex_observer_failed',{resource_type:'terminal',resource_id:owner.terminal.id,reason:'observer_error',outcome:'failed',diagnostic});},
				onSnapshot: snapshot => enqueue(owner.queue, async () => {
					if (!owner.terminal || owner.terminal.status === 'ended') return;
					if (snapshot.cwd && owner.agentRepositoryCwd !== snapshot.cwd) {
						owner.agentRepository = undefined;
						const lookup = await repositoryLabel(snapshot.cwd, { uid: processProfile.uid, gid: processProfile.gid, home: processProfile.home, signal: owner.agentLookupAbort.signal, execute:runControlExec });
						if (lookup.status !== 'error') owner.agentRepositoryCwd = snapshot.cwd;
						if (lookup.status === 'found') owner.agentRepository = lookup.label;
					}
					const repository = owner.agentRepository ?? '';
					const fields=['activity','pending_input_count','observer_state','binding_state','model_state','effort_state','status_reason_code','model','effort','binding'];
					if(fields.some(key=>snapshot[key]!==owner.terminal.agent?.[key])) await recordAudit('codex_metadata_changed',{resource_type:'terminal',resource_id:owner.terminal.id,outcome:'observed',metadata:Object.fromEntries([...fields,'revision'].map(key=>[key,snapshot[key]]))});
					owner.agentProcessAlive = snapshot.activity !== "unknown";
 owner.terminal.agent = { ...snapshot, ...(repository ? { repository, repository_state: 'known' } : { repository_state: snapshot.repository_state ?? 'pending' }) };
					await persistTerminal(owner);
					publishTerminalState(owner);
				}),
			});
			await recordAudit('codex_observer_started',{resource_type:'terminal',resource_id:owner.terminal.id,operation_id:owner.terminal.operation_id,outcome:'ready'});
			owner.agentObserverClose = async () => {
				owner.agentLookupAbort?.abort();
				owner.agentLookupAbort = null;
				await closeObserver();
			};
		} catch (error) {
			const diagnostic=await failureDiagnostic(error,{stage:'observer_start',path:codexSocketDirectory,requestedUID:processProfile.uid,requestedGID:processProfile.gid});
			await recordAudit('codex_observer_failed',{resource_type:'terminal',resource_id:owner.terminal.id,operation_id:owner.terminal.operation_id,reason:'observer_start_failed',outcome:'failed',diagnostic});
			owner.engine.dispose();
			owner.terminal = { ...owner.terminal, status: 'ended', end_reason: 'start_failed', start_failure_stage: 'observer', ended_at: new Date().toISOString() };
			owner.accepted = true;
			try {
				await persistTerminal(owner);
				await recordAudit('terminal_ended', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: owner.terminal.operation_id, reason: 'start_failed', outcome: 'failed' });
			} catch (persistError) {
				throw acceptedOperation(persistError);
			}
			return publicTerminal(owner);
		}
	}
    if (claudeSocket) {
      try {
        owner.agentObserverClose = await AGENTS[launchKind].startObserver({
          socket: claudeSocket, uid: processProfile.uid, gid: processProfile.gid, home: processProfile.home,
          onHealth: healthy => { owner.agentObserverHealthy = healthy; },
          onLiveness: alive => { owner.agentProcessAlive = alive; },
          onSnapshot: snapshot => enqueue(owner.queue, async () => {
            if (owner.terminal.status === 'ended') return;
            owner.terminal.agent = snapshot;
            owner.agentObserverHealthy = true;
            await persistTerminal(owner);
            publishTerminalState(owner);
          }),
        });
      } catch (error) {
        await owner.queue.add(async () => {
          owner.terminal = {
            ...owner.terminal, status: 'ended', end_reason: 'start_failed',
            start_failure_stage: 'observer', ended_at: new Date().toISOString(),
          };
          owner.accepted = true;
          await persistTerminal(owner);
          await recordAudit('terminal_start_failed', {
            resource_type: 'terminal', resource_id: owner.terminal.id,
            operation_id: owner.terminal.operation_id, reason: 'observer', outcome: 'failed',
            diagnostic: await failureDiagnostic(error, { stage: 'observer' }),
          });
        }).catch(error => { throw acceptedOperation(error); });
        return publicTerminal(owner);
      }
    }
    let child;
    let transfer;
    let rejectedEnvironment = '';
    let startupOutput = '';
    let exitResult = null;
    let resolveExit;
    const exited = new Promise(resolve => { resolveExit = resolve; });
    let starting = true;
    const exitIdentity = { exitCode: null, signalCode: null };
    try {
      transfer = await createProcessSpecTransfer(stateDir, processSpec);
      child = pty.spawn(supervisorPath, ['--mode=terminal', `--resource-id=${message.terminal_id}`, `--runtime-incarnation=${identity.incarnation}`, `--state=${supervisorState}`, `--spec-socket=${transfer.socketPath}`], {
        name: 'xterm-256color', cols, rows, cwd: stateDir,
        env: trustedSupervisorEnvironment,
      });
    } catch (error) {
		await transfer?.cleanup();
		await owner.agentObserverClose?.();
		owner.agentObserverClose = null;
	  owner.terminal = { ...owner.terminal, status: 'ended', end_reason: 'start_failed', start_failure_stage: 'process_spec', ended_at: new Date().toISOString() };
		owner.accepted = true;
		try {
			await persistTerminal(owner);
			await recordAudit('terminal_ended', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: owner.terminal.operation_id, reason: 'start_failed', outcome: 'failed' });
		} catch (persistError) {
			throw acceptedOperation(persistError);
		}
		options.logger?.warn?.('terminal startup failed before a process was created', { terminal_id: owner.terminal.id, error });
		return publicTerminal(owner);
    }
    owner.process = child;
    ownedChild = child;
	owner.terminal.supervisor_pid = child.pid;
    child.onData(data => {
      if (starting && startupOutput.length < 1024) {
        startupOutput = (startupOutput + data).slice(0,1024);
        rejectedEnvironment = startupOutput.match(/process specification reserved environment is not allowed: (PANDBOX_[A-Z0-9_]{1,100})/)?.[1] ?? rejectedEnvironment;
      }
	  owner.outputFlow.add(Buffer.byteLength(data), () => owner.queue.add(async () => {
        if (owner.process !== child) return;
        const output = Buffer.from(data);
		appendTerminalReplay(owner, { type: 'data', data: output });
		await new Promise(resolveWrite => owner.engine.writeOutput(Buffer.from(data), resolveWrite));
		owner.terminal.vt_state = owner.engine.state();
		await options.beforeTerminalCursorCommit?.({ terminalID: owner.terminal.id, generation: owner.terminal.generation, data: output, nextCursor: owner.sequence + 1 });
		owner.sequence++;
		owner.terminal.latest_cursor = owner.sequence;
		const liveClients = [...clients].filter(client => client.terminalAttached && client.terminalID === owner.terminal.id && !client.displayPaused);

		for (const client of liveClients) sendTerminalEvent(client, { type: 'terminal.output', terminal_id: owner.terminal.id, generation: owner.terminal.generation, cursor: owner.sequence, data: output.toString('base64') });
		let checkpoint = { status: 'deferred', recovered: false };
		if (owner.terminal.display_state === 'paused' || owner.replayBytes >= SNAPSHOT_CHECKPOINT_BYTES || owner.replayBytes > limits.parserReplayBytes) checkpoint = checkpointTerminal(owner);
		await finalizeTerminalCheckpoint(owner, checkpoint);
      }));
    });
    const finishExit = async () => {
      if (owner.process !== child || owner.terminal.status === 'ended') return;
      cancelTerminalCaptureRetry(owner);
      owner.process = null;
      await owner.agentObserverClose?.();
      owner.agentObserverClose = null;
      if (owner.terminal.agent) owner.terminal.agent = { ...owner.terminal.agent, activity: 'unknown', observer_state: 'degraded', pending_input_count: 0, revision: owner.terminal.agent.revision + 1, status_reason: `${AGENTS[launchKind].label} exited`, status_reason_code: 'process_exited', observed_at: new Date().toISOString() };
      const supervisor = await readJSON(supervisorState).catch(() => null);
      owner.terminal = { ...owner.terminal, status: supervisor?.status === 'stopping' ? 'stopping' : 'ended', exit_code: supervisor?.exit_code ?? exitResult?.exitCode, signal: exitResult?.signal, end_reason: supervisor?.reason === 'termination_unconfirmed' ? 'termination_unconfirmed' : (owner.terminal.end_reason === 'termination_unconfirmed' ? 'user_terminated' : (owner.terminal.end_reason ?? 'shell_exited')), ended_at: supervisor?.status === 'stopping' ? null : new Date().toISOString() };
      await persistTerminal(owner);
      if (owner.terminal.status === 'ended') await recordAudit('terminal_ended', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: owner.terminal.operation_id, reason: owner.terminal.end_reason, outcome: 'confirmed' });
      publishTerminalState(owner);
      releaseClosedTerminal(owner);
    };
    child.onExit(result => {
      exitResult = result;
      exitIdentity.exitCode = result.exitCode;
      exitIdentity.signalCode = result.signal || null;
      resolveExit(result);
      if (!starting) owner.outputFlow.add(0, () => owner.queue.add(finishExit));
    });
    // All callbacks are registered synchronously after spawn and before this
    // second fsync, so prompt output and fast exits cannot be lost.
    let accepted;
    try {
      [accepted] = await Promise.all([awaitSupervisorAcceptance(supervisorState, supervisorAcceptanceTimeout, exitIdentity), transfer.delivered]);
      if (!accepted.payload_pid) throw new Error('supervisor rejected the payload');
    } catch (error) {
      if (!exitResult) child.kill('SIGTERM');
      let timer;
      const stopped = await Promise.race([
        exited.then(() => true),
        new Promise(resolve => { timer = setTimeout(() => resolve(false), 5_000); timer.unref(); }),
      ]);
      clearTimeout(timer);
      await transfer.cleanup();
      await owner.outputFlow.barrier();
      await owner.queue.add(async () => {
        starting = false;
        await owner.agentObserverClose?.();
        owner.agentObserverClose = null;
        if (owner.terminal.status !== 'ended') {
          owner.terminal = stopped
            ? { ...owner.terminal, status: 'ended', end_reason: 'start_failed', start_failure_stage: rejectedEnvironment ? 'process_spec' : 'acceptance', exit_code: exitResult?.exitCode, ended_at: new Date().toISOString() }
            : { ...owner.terminal, status: 'stopping', end_reason: 'termination_unconfirmed', start_failure_stage: 'acceptance', ended_at: null };
        }
        if (stopped) owner.process = null;
        else if (exitResult) await finishExit();
        owner.accepted = true;
        await persistTerminal(owner);
        await recordAudit('terminal_start_failed', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: owner.terminal.operation_id, reason: owner.terminal.start_failure_stage, outcome: 'failed', diagnostic: { stage: owner.terminal.start_failure_stage, environment_name: rejectedEnvironment, exit_code: exitResult?.exitCode, payload_started: false } });
        publishTerminalState(owner);
      }).catch(error => { throw acceptedOperation(error); });
      return publicTerminal(owner);
    }
    await owner.queue.add(async () => {
      owner.terminal.payload_pid = accepted.payload_pid ?? owner.terminal.payload_pid;
      if (accepted.status === 'running' && owner.terminal.status === 'starting') {
        owner.terminal.status = 'running';
        owner.terminal.started_at = accepted.started_at ?? new Date().toISOString();
      }
      owner.accepted = true;
      await persistTerminal(owner);
    }).catch(error => { starting = false; if (exitResult) owner.outputFlow.add(0, () => owner.queue.add(finishExit)); throw acceptedOperation(error); });
    starting = false;
    if (exitResult) owner.outputFlow.add(0, () => owner.queue.add(finishExit));
    await owner.outputFlow.barrier();
	await recordAudit('terminal_started', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: owner.terminal.operation_id, outcome: 'accepted' });
    publishTerminalState(owner);
    return publicTerminal(owner);
  }

  async function attachTerminal(client, message) {
    const owner = exactTerminal(message);
    const desired = message.desired_access;
    const controlIntent = desired !== undefined;
    let controlReceipt = null;
    if (!validID(message.attachment_id) || !validID(message.client_id) || !['attach', 'resume', 'observe'].includes(message.intent) ||
      (controlIntent && (!validID(message.control_operation_id) || !['observe', 'acquire_or_resume', 'takeover'].includes(desired)))) throw protocolError('invalid_attachment', 'attachment identity is invalid');
	if (controlIntent) {
	  controlReceipt = owner.terminal.control_operations?.[message.control_operation_id];
	  if (!controlReceipt || controlReceipt.client_id !== message.client_id || controlReceipt.desired_access !== desired || controlReceipt.expected_controller_epoch !== (message.expected_controller_epoch ?? 0)) throw protocolError('control_intent_not_found', 'Terminal control intent was not durably prepared.');
	  if (controlReceipt.status === 'prepared' && !Number.isFinite(controlReceipt.transfer_started_at_unix_ms) && Number.isFinite(controlReceipt.expires_at_unix_ms) && controlReceipt.expires_at_unix_ms <= controlNow()) throw protocolError('control_intent_expired', 'Terminal control intent expired before it was attached.');
    }
    if (desired === 'takeover' && controlReceipt?.status !== 'granted' && (!Number.isInteger(message.expected_controller_epoch) || message.expected_controller_epoch !== owner.terminal.controller_epoch)) throw protocolError('stale_controller', 'Terminal controller changed before takeover.');
    if (client.snapshotActive) throw protocolError('snapshot_in_progress', 'A terminal snapshot is already in progress; retry after it completes.', true);
    const previousAttachment = { terminalAttached: client.terminalAttached, attachmentID: client.attachmentID, clientID: client.clientID, terminalID: client.terminalID, terminalGeneration: client.terminalGeneration, displayPaused: client.displayPaused, controllerIntentEpoch: client.controllerIntentEpoch, controlOperationID: client.controlOperationID, controlTransitionOperationID: client.controlTransitionOperationID, controlPending: client.controlPending, managerGeneration: client.managerGeneration, managerRevision: client.managerRevision };
    client.terminalAttached = true;
    client.attachmentID = message.attachment_id;
    client.clientID = message.client_id;
    client.terminalID = owner.terminal.id;
    client.terminalGeneration = owner.terminal.generation;
    client.displayPaused = owner.terminal.display_state === 'paused';
    client.controllerIntentEpoch = 0;
    client.controlOperationID = controlIntent ? message.control_operation_id : '';
	client.controlTransitionOperationID = controlIntent ? message.control_operation_id : `legacy-${message.attachment_id}`;
	client.managerGeneration = message.manager_generation ?? managerGeneration;
	client.managerRevision = message.manager_revision ?? managerRevision;
	let effectiveAccess = controlIntent ? desired : message.intent === 'observe' ? 'observe' : message.intent === 'attach' ? 'takeover' : 'acquire_or_resume';
	if (controlReceipt?.status === 'granted') {
		const ownGrant = owner.terminal.control?.owner?.client_id === message.client_id ||
			owner.terminal.control?.reservation?.client_id === message.client_id;
		effectiveAccess = ownGrant ? 'acquire_or_resume' : 'observe';
	}
	const transition = beginTerminalControl(owner.terminal, {
		operation_id: client.controlTransitionOperationID,
		attachment_id: message.attachment_id,
		client_id: message.client_id,
		desired_access: effectiveAccess,
		expected_controller_epoch: effectiveAccess === 'takeover' ? (message.expected_controller_epoch ?? owner.terminal.controller_epoch) : owner.terminal.controller_epoch,
		// These timestamps bound the first, not-yet-completed transfer. Once the
		// grant is durable, its receipt is historical: a reconnect is governed by
		// the live owner/reservation and receives a fresh bounded snapshot
		// transfer. Reusing the old deadline here would expire a valid reconnect
		// reservation when the original ACK was lost.
		transfer_started_at_unix_ms: controlReceipt?.status === 'prepared' ? controlReceipt.transfer_started_at_unix_ms : undefined,
		transfer_expires_at_unix_ms: controlReceipt?.status === 'prepared' ? controlReceipt.transfer_expires_at_unix_ms : undefined,
	}, controlNow(), controlPolicy);
	if (transition.outcome === 'conflict') throw protocolError('stale_controller', 'Terminal controller changed before takeover.');
	if (transition.outcome === 'expired') throw protocolError('control_intent_expired', 'Terminal control transfer expired before the display became ready.');
	let candidate = transition.terminal;
	if (controlReceipt?.status === 'prepared' && transition.outcome === 'pending') {
		const pending = candidate.control.pending;
		candidate = { ...candidate, control_operations: {
			...(candidate.control_operations ?? {}),
			[message.control_operation_id]: {
				...controlReceipt,
				transfer_started_at_unix_ms: controlReceipt.transfer_started_at_unix_ms ?? pending.started_at_unix_ms,
				transfer_expires_at_unix_ms: controlReceipt.transfer_expires_at_unix_ms ?? pending.expires_at_unix_ms,
			},
		} };
	}
	client.controlPending = transition.outcome === 'pending';
    try {
	  if (candidate !== owner.terminal) await commitControlCandidate(owner, candidate);
    } catch (error) {
      Object.assign(client, previousAttachment);
      client.syncing = false;
      throw error;
    }
    const transfer = beginTerminalSnapshot(owner, client);
    publishTerminalState(owner);
    return { transfer };
  }

  function captureTerminalSnapshot(owner, client) {
    const paused = client.displayPaused;
    const snapshot = owner.snapshot ?? { data: '', cols: owner.terminal.cols, rows: owner.terminal.rows, vt_state: owner.terminal.vt_state ?? defaultVTState() };
    // Checkpoint and replay buffers are immutable after publication, so all
    // viewers share them instead of allocating one full history per attach.
    const replay = paused ? [] : owner.replay.map(operation => ({ ...operation }));
    const cursor = paused ? owner.snapshotCursor : owner.sequence;
    const replayBytes = replay.reduce((total, operation) => total + (operation.data?.length ?? 0), 0);
    return {
      terminalID: owner.terminal.id,
      cursor,
      snapshot: Buffer.isBuffer(snapshot.data) ? snapshot.data : Buffer.from(snapshot.data),
      replay,
      begin: { type: 'terminal.snapshot.begin', snapshot_format: SNAPSHOT_FORMAT, xterm_version: XTERM_PATCH_VERSION, vt_profile: VT_PROFILE, vt_defaults: defaultVTState(), vt_state: snapshot.vt_state, terminal: publicTerminal(owner, client), control: terminalControlView(owner.terminal, { clientID: client.clientID, attachmentID: client.attachmentID }, controlNow()), cursor, cols: snapshot.cols, rows: snapshot.rows, target_cols: owner.terminal.cols, target_rows: owner.terminal.rows, scrollback: limits.scrollback, bytes: Buffer.byteLength(snapshot.data) + replayBytes },
    };
  }

  function beginTerminalSnapshot(owner, client, { replace = false } = {}) {
    if (client.snapshotActive) {
      if (!replace) return Promise.reject(protocolError('snapshot_in_progress', 'A terminal snapshot is already in progress; retry after it completes.', true));
      // A replacement can arrive while the previous ready frame is still
      // subject to transport backpressure. Re-enter syncing before capturing
      // it so output following the capture is held for the replacement.
      client.syncing = true;
      client.snapshotRevision++;
      client.pendingSnapshotPlan = { ...captureTerminalSnapshot(owner, client), revision: client.snapshotRevision };
      client.liveBacklog = [];
      client.liveBacklogBytes = 0;
      return client.snapshotTransfer;
    }
    client.snapshotActive = true;
    client.syncing = true;
    client.snapshotRevision++;
    client.pendingSnapshotPlan = null;
    client.liveBacklog = [];
    client.liveBacklogBytes = 0;
    const initialPlan = { ...captureTerminalSnapshot(owner, client), revision: client.snapshotRevision };
    client.snapshotTransfer = pumpTerminalSnapshots(owner, client, initialPlan);
    const transfer = client.snapshotTransfer;
    void client.snapshotTransfer.catch(error => {
      client.writer.close();
      options.logger?.warn?.('terminal snapshot transfer failed', { error });
    }).finally(() => {
      if (client.snapshotTransfer !== transfer) return;
      client.syncing = false;
      client.snapshotActive = false;
      client.pendingSnapshotPlan = null;
      client.liveBacklog = [];
      client.liveBacklogBytes = 0;
      client.snapshotTransfer = null;
    });
    return client.snapshotTransfer;
  }

  async function pumpTerminalSnapshots(owner, client, initialPlan) {
    let plan = initialPlan;
    while (true) {
		const snapshotStarted = performance.now();
      const sent = await sendSnapshotPlan(client, plan);
		if (sent) {
			metricTotals.snapshots_total++;
			metricTotals.snapshot_bytes_total += plan.begin.bytes;
			metricTotals.snapshot_duration_milliseconds_total += Math.max(0, Math.round(performance.now() - snapshotStarted));
		}
      if (!sent && client.writer.closed) throw new Error('terminal snapshot client disconnected');
      if (sent) await options.afterSnapshotPlan?.({ clientID: client.clientID, attachmentID: client.attachmentID, revision: plan.revision, cursor: plan.cursor });
      while (true) {
		let next = await owner.queue.add(() => finishTerminalSnapshotStep(owner, client, plan.revision));
        if (next.kind === 'snapshot') {
          plan = next.plan;
          break;
        }
        if (next.kind === 'backlog') {
          const delivered = await sendSnapshotBacklog(client, plan.revision, next.messages);
          if (!delivered && client.writer.closed) throw new Error('terminal snapshot client disconnected');
          continue;
        }
		if (next.kind === 'ready') {
			await options.beforeSnapshotReady?.({ clientID: client.clientID, attachmentID: client.attachmentID, revision: plan.revision });
			await client.writer.sendAndWait(next.message);
			const completion = await owner.queue.add(() => completeTerminalSnapshotStep(owner, client, plan.revision));
			if (completion.kind === 'snapshot') {
				plan = completion.plan;
				break;
			}
			return;
		}
		if (next.kind === 'commit') {
			// The final durable grant and manager authority use the same queue.
			// Re-enter the Tab owner only for the short commit boundary; snapshot
			// network backpressure never occupies either queue.
			next = await admissionQueue.add(() => owner.queue.add(() => commitTerminalSnapshotStep(owner, client, plan.revision)));
			if (next.kind === 'backlog') {
				const delivered = await sendSnapshotBacklog(client, plan.revision, next.messages);
				if (!delivered && client.writer.closed) throw new Error('terminal snapshot client disconnected');
				continue;
			}
			if (next.kind === 'snapshot') {
				plan = next.plan;
				break;
			}
			if (next.kind !== 'ready') throw new Error('terminal snapshot commit returned an invalid state');
			await options.beforeSnapshotReady?.({ clientID: client.clientID, attachmentID: client.attachmentID, revision: plan.revision });
			await client.writer.sendAndWait(next.message);
			const completion = await owner.queue.add(() => completeTerminalSnapshotStep(owner, client, plan.revision));
			if (completion.kind === 'snapshot') { plan = completion.plan; break; }
			return;
		}
      }
    }
  }

	async function commitTerminalSnapshotStep(owner, client, revision) {
		const pending = await finishTerminalSnapshotStep(owner, client, revision);
		if (pending.kind !== 'commit') return pending;
		client.syncing = false;
		await commitControllerReady(owner, client);
		return { kind: 'ready', message: {
			type: 'terminal.snapshot.ready', terminal_id: owner.terminal.id,
			snapshot_revision: revision, controller: owner.terminal.controller_id === client.attachmentID,
			controller_epoch: owner.terminal.controller_epoch, display_state: owner.terminal.display_state,
			control: terminalControlView(owner.terminal, { clientID: client.clientID, attachmentID: client.attachmentID }, controlNow()),
		} };
	}

  function completeTerminalSnapshotStep(owner, client, revision) {
    if (!clients.has(client) || client.writer.closed) throw new Error('terminal snapshot client disconnected');
    if (!owner.terminal || client.terminalID !== owner.terminal.id || client.terminalGeneration !== owner.terminal.generation) throw new Error('terminal changed during snapshot transfer');
    if (revision !== client.snapshotRevision) {
      const plan = client.pendingSnapshotPlan;
      if (!plan || plan.revision !== client.snapshotRevision) throw new Error('terminal snapshot replacement is unavailable');
      client.pendingSnapshotPlan = null;
      return { kind: 'snapshot', plan };
    }

    // Retirement and replacement acceptance share the Tab owner. Once this
    // transition commits, a later recovery starts a distinct transfer; the
    // old transfer's finally handler therefore cannot discard its work.
    client.syncing = false;
    client.snapshotActive = false;
    client.pendingSnapshotPlan = null;
    client.liveBacklog = [];
    client.liveBacklogBytes = 0;
    client.snapshotTransfer = null;
    return { kind: 'complete' };
  }

  async function finishTerminalSnapshotStep(owner, client, revision) {
    if (!clients.has(client) || client.writer.closed) throw new Error('terminal snapshot client disconnected');
    if (!owner.terminal || client.terminalID !== owner.terminal.id || client.terminalGeneration !== owner.terminal.generation) throw new Error('terminal changed during snapshot transfer');
    if (revision !== client.snapshotRevision) {
      const plan = client.pendingSnapshotPlan;
      if (!plan || plan.revision !== client.snapshotRevision) throw new Error('terminal snapshot replacement is unavailable');
      client.pendingSnapshotPlan = null;
      return { kind: 'snapshot', plan };
    }
    if (client.liveBacklog.length) {
      const messages = client.liveBacklog;
      client.liveBacklog = [];
      client.liveBacklogBytes = 0;
      return { kind: 'backlog', messages };
    }
    // This decision shares the terminal owner with output parsing, cursor
    // advancement and replacement capture. No recovery can be lost between
    // the final revision check and the durable controller transition.
	return { kind: 'commit' };
  }

  async function sendSnapshotPlan(client, plan) {
    const current = () => client.snapshotRevision === plan.revision && !client.writer.closed;
    if (!current()) return false;
    if (!await sendSnapshotMessage(client, plan, { ...plan.begin, snapshot_revision: plan.revision })) return false;
    for (let offset = 0; offset < plan.snapshot.length; offset += SNAPSHOT_CHUNK) {
      if (!current()) return false;
      if (!await sendSnapshotMessage(client, plan, { type: 'terminal.snapshot.chunk', terminal_id: plan.terminalID, cursor: plan.cursor, data: plan.snapshot.subarray(offset, offset + SNAPSHOT_CHUNK).toString('base64') })) return false;
    }
    for (const operation of plan.replay) {
      if (!current()) return false;
      if (operation.type === 'resize') {
        if (!await sendSnapshotMessage(client, plan, { type: 'terminal.snapshot.resize', terminal_id: plan.terminalID, cursor: plan.cursor, cols: operation.cols, rows: operation.rows })) return false;
      }
      else for (let offset = 0; offset < operation.data.length; offset += SNAPSHOT_CHUNK) {
        if (!current()) return false;
        if (!await sendSnapshotMessage(client, plan, { type: 'terminal.snapshot.chunk', terminal_id: plan.terminalID, cursor: plan.cursor, data: operation.data.subarray(offset, offset + SNAPSHOT_CHUNK).toString('base64'), replay: true })) return false;
      }
    }
    if (!current()) return false;
    if (!await sendSnapshotMessage(client, plan, { type: 'terminal.snapshot.end', terminal_id: plan.terminalID, cursor: plan.cursor, snapshot_revision: plan.revision })) return false;
    return current();
  }

  async function sendSnapshotMessage(client, plan, message) {
    await options.beforeSnapshotFrame?.({ clientID: client.clientID, attachmentID: client.attachmentID, type: message.type, cursor: message.cursor });
    if (client.snapshotRevision !== plan.revision || client.writer.closed) return false;
    await client.writer.sendAndWait(message);
    return client.snapshotRevision === plan.revision && !client.writer.closed;
  }

  async function sendSnapshotBacklog(client, revision, messages) {
    for (const message of messages) {
      if (client.snapshotRevision !== revision || client.writer.closed) return false;
      await client.writer.sendAndWait(message);
    }
    return client.snapshotRevision === revision && !client.writer.closed;
  }

  async function commitControllerReady(owner, client) {
    if (!owner.terminal || !clients.has(client) || client.writer.closed || client.displayPaused) return;
    if (client.terminalID !== owner.terminal.id || client.terminalGeneration !== owner.terminal.generation) return;
	// Revision advances when the same manager renews its lease. Generation is
	// the ownership fence; a pending grant prepared by that generation remains
	// valid under a newer, still-live revision of the same lease.
	if ((client.managerGeneration ?? 0) !== managerGeneration || (client.managerRevision ?? 0) > managerRevision || (managerGeneration > 0 && authorityExpired())) return;
	if (!client.controlPending) return;
	const completion = completeTerminalControl(owner.terminal, {
		operation_id: client.controlTransitionOperationID,
		attachment_id: client.attachmentID,
		client_id: client.clientID,
	}, controlNow());
	if (completion.outcome !== 'granted') return;
	let candidate = completion.terminal;
	const receipt = client.controlOperationID && owner.terminal.control_operations?.[client.controlOperationID];
	if (receipt) candidate = { ...candidate, control_operations: { ...owner.terminal.control_operations, [client.controlOperationID]: { ...receipt, status: 'granted', controller_epoch: candidate.controller_epoch, completed_at: new Date().toISOString() } } };
	await commitControlCandidate(owner, candidate, owner.terminal.control.pending?.expires_at_unix_ms ?? 0);
	client.controlPending = false;
    publishTerminalState(owner);
	metricTotals.takeovers_total++;
	await recordAudit('control_transferred', { resource_type: 'terminal', resource_id: owner.terminal.id, actor_id: client.clientID, attachment_id: client.attachmentID, outcome: 'accepted' });
  }

  function sendTerminalEvent(client, message) {
    if (!client.syncing) return send(client, message);
    const bytes = Buffer.byteLength(JSON.stringify(message));
    if (client.liveBacklogBytes + bytes > limits.liveBacklogBytes) {
      client.writer.close();
      return false;
    }
    client.liveBacklog.push(message);
    client.liveBacklogBytes += bytes;
    return true;
  }

  async function resyncPausedClients(owner) {
    for (const client of clients) {
      if (!client.terminalAttached || client.terminalID !== owner.terminal.id || !client.displayPaused) continue;
      client.displayPaused = false;
	  beginTerminalSnapshot(owner, client, { replace: true });
    }
	publishTerminalState(owner);
  }

  // Pair channel request: append it to the execution's own journal (ordered
  // with its output, replayable after a Manager reconnect) and wait for V1's
  // explicit decision. Requests past their deadline are ignored by V1. A
  // send_to_peer is `peer.request`. Messenger, chat file and question requests use
  // their own types so older Managers can ignore them safely.
  async function publishPeerRequest(execution, { kind, sandbox, text, path, arguments: args }, append) {
    if (execution.output_complete) return { ok: false, code: 'peer_unavailable', message: 'The agent process has ended.' };
    // Without a journal V1 can never see the request.
    if (execution.output_unavailable) return { ok: false, code: 'peer_unavailable', message: 'The agent output journal is unavailable.' };
    const requestID = randomUUID();
    const deadline = new Date(Date.now() + PEER_REPLY_TIMEOUT_MS).toISOString();
    const envelope = { peer_request_id: requestID, deadline_at: deadline };
    const request = { type: kind ?? 'peer.request', ...envelope };
    if (kind === CHAT_FILE_REQUEST) request.path = path;
    else if (kind === SANDBOX_SEND) Object.assign(request, { sandbox, text });
    else if (USER_REQUESTS.includes(kind)) request.arguments = args;
    else if (kind === undefined) request.text = text;
    const event = Buffer.from(JSON.stringify(request));
    if (event.length > 120 * 1024) return { ok: false, code: 'message_too_large', message: 'The message exceeds the pair transport limit.' };
    const reply = new Promise(resolveReply => {
      const timer = setTimeout(() => finish({ ok: false, code: 'timeout', message: 'V1 did not answer in time; the message status is unknown, do not resend it.' }), PEER_REPLY_TIMEOUT_MS);
      timer.unref?.();
      const finish = result => { if (!peerRequests.has(requestID)) return; clearTimeout(timer); peerRequests.delete(requestID); resolveReply(result); };
      peerRequests.set(requestID, { executionID: execution.id, finish });
    });
    try {
      await append(event).promise;
    } catch {
      peerRequests.get(requestID)?.finish({ ok: false, code: 'peer_unavailable', message: 'The message could not be recorded.' });
    }
    return reply;
  }

  function resolvePeerRequest(message) {
    const pending = peerRequests.get(message.peer_request_id);
    if (!pending || pending.executionID !== message.execution_id || typeof message.ok !== 'boolean') return false;
    pending.finish({ ok: message.ok, message_id: message.message_id, code: message.code, message: message.message, ...(Array.isArray(message.sandboxes) ? { sandboxes: message.sandboxes } : {}) });
    return true;
  }

  // liveInputTarget validates a live input request: its execution and data.
  function liveInputTarget(message) {
    const execution = executions.get(message.execution_id);
    if (!execution) throw protocolError('execution_not_found', 'execution was not found');
    if (!execution.live_input) throw protocolError('input_unsupported', 'execution does not accept live input');
    if (message.runtime_incarnation !== identity.incarnation) throw protocolError('stale_incarnation', 'runtime incarnation changed');
    const data = typeof message.data === 'string' ? Buffer.from(message.data, 'base64') : null;
    if (!data || data.length === 0 || data.length > LIVE_INPUT_MAX_BYTES || data.toString('base64') !== message.data) throw protocolError('invalid_input', 'live input is invalid');
    return { execution, data };
  }

  // liveInputRefusal is why stdin takes no input now ('' when it does).
  function liveInputRefusal(execution, stdin) {
    if (!stdin || stdin.destroyed || stdin.writableEnded || ['succeeded', 'failed', 'canceled', 'lost', 'canceling'].includes(execution.status)) return 'input_closed';
    // Refused up front instead of buffering input the payload is not reading.
    if (stdin.writableNeedDrain) return 'input_backpressure';
    return '';
  }

  // writeStdin writes data once. After it began, a failure may still have
  // delivered bytes: closing the input only prevents later flushes.
  function writeStdin(stdin, data) {
    return new Promise((resolveWrite, rejectWrite) => {
      const timer = setTimeout(() => { stdin.destroy(); rejectWrite(protocolError('input_closed', 'live execution did not read its input in time; input closed')); }, LIVE_INPUT_TIMEOUT_MS);
      timer.unref?.();
      stdin.write(data, error => { clearTimeout(timer); error ? rejectWrite(protocolError('input_closed', 'live execution input is closed')) : resolveWrite(); });
    });
  }

  async function writeLiveInput(message) {
    const { execution, data } = liveInputTarget(message);
    const stdin = liveInputs.get(execution.id);
    const refusal = liveInputRefusal(execution, stdin);
    if (refusal === 'input_closed') throw protocolError('input_closed', 'live execution input is closed');
    if (refusal) throw protocolError('input_backpressure', 'live execution is not reading its input');
    await writeStdin(stdin, data);
    executionDiagnostics.observeLiveActivity(execution, 'input', data);
    return { accepted: true, bytes: data.length };
  }

  // writeLiveInputOnce writes sequenced live input at most once
  // (live-input-sequence.mjs). The answer names the execution, sequence and
  // incarnation it is about.
  async function writeLiveInputOnce(message) {
    const { execution, data } = liveInputTarget(message);
    const seq = message.input_seq;
    if (!Number.isSafeInteger(seq) || seq < 1) throw protocolError('invalid_input', 'live input sequence is invalid');
    const record = liveInputSequences.get(execution);
    if (!record) throw protocolError('input_unknown', 'this runtime does not know the live input of the execution');
    const stdin = liveInputs.get(execution.id);
    const decision = resolveInputSequence(record, seq, createHash('sha256').update(data).digest('hex'), liveInputRefusal(execution, stdin));
    if (decision.conflict) throw protocolError('input_conflict', 'live input sequence was resolved with other data');
    const answer = (state, reason) => ({ state, ...(reason ? { reason } : {}), execution_id: execution.id, input_seq: seq, runtime_incarnation: identity.incarnation });
    if (!decision.write) return { ...answer(decision.state, decision.reason), ...(decision.replayed ? { replayed: true } : {}) };
    try {
      await writeStdin(stdin, data);
    } catch (error) {
      return answer('attempted', error.code ?? 'input_closed');
    }
    executionDiagnostics.observeLiveActivity(execution, 'input', data);
    return { ...answer('attempted', ''), written: true, bytes: data.length };
  }

  async function startExecution(message) {
    if (!validID(message.execution_id) || !/^[a-f0-9]{64}$/.test(message.spec_fingerprint ?? '') || !Array.isArray(message.argv) || message.argv.length === 0) throw rejectedOperation(protocolError('invalid_execution', 'execution specification is invalid'));
		if (message.timeout_seconds !== undefined && (!Number.isInteger(message.timeout_seconds) || message.timeout_seconds < 1 || message.timeout_seconds > 86_400)) throw rejectedOperation(protocolError('invalid_timeout', 'execution timeout is invalid'));
    if (message.deadline_at !== undefined && (!Number.isFinite(Date.parse(message.deadline_at)) || message.timeout_seconds !== undefined)) throw rejectedOperation(protocolError('invalid_deadline', 'execution deadline is invalid'));
    if (message.accepted_at !== undefined && (!Number.isFinite(Date.parse(message.accepted_at)) || message.deadline_at === undefined || Date.parse(message.deadline_at) <= Date.parse(message.accepted_at))) throw rejectedOperation(protocolError('invalid_deadline', 'execution acceptance is invalid'));
    const existing = executions.get(message.execution_id);
    if (existing) {
      if (existing.spec_fingerprint !== message.spec_fingerprint) throw rejectedOperation(protocolError('execution_conflict', 'execution identity has a different specification'));
      return publicExecution(existing);
    }
	const retainedOwners = [...terminalOwners.values()].filter(owner=>owner.terminal.status!=='ended').length + [...executions.values()].filter(value => value.process || value.resource_owner_lost || ['active', 'retained', 'stopping', 'unknown'].includes(value.resource_state)).length;
	if (retainedOwners >= limits.maxResourceOwners) throw rejectedOperation(protocolError('resource_capacity_exhausted', 'Sandbox process-owner capacity is exhausted'));
    const running = [...executions.values()].filter(value => ['dispatching', 'running', 'canceling'].includes(value.status)).length;
    if (running >= limits.maxExecutions) throw rejectedOperation(protocolError('capacity_exhausted', 'runtime execution capacity is exhausted'));
    const acceptedAt = message.accepted_at ?? new Date().toISOString();
    const deadlineAt = message.deadline_at ?? (message.timeout_seconds === undefined ? undefined : new Date(Date.parse(acceptedAt) + message.timeout_seconds * 1000).toISOString());
    const processMode = message.process_mode === 'initializer' ? 'initializer' : 'execution';
    if ((message.live_input !== undefined && (message.live_input !== true || processMode !== 'execution' || message.timeout_seconds !== undefined)) ||
        (message.peer_channel !== undefined && (processMode !== 'execution' || message.live_input !== true || !PEER_KEY_PATTERN.test(message.peer_channel?.key ?? '') || Object.keys(message.peer_channel).length !== 1))) {
      throw rejectedOperation(protocolError('invalid_execution', 'live execution specification is invalid'));
    }
    const liveInput = message.live_input === true;
    const peerKey = message.peer_channel?.key ?? '';
    let processSpec;
 const claudeContextSocket = processMode === 'execution' ? join(options.claudeContextDirectory ?? '/run/pandbox-provider-traces', 'context-' + randomBytes(12).toString('hex'), 'events.sock') : '';
 let closeClaudeContext;
 const trustedContextEnvironment = trustedClaudeEnvironment(message, claudeContextSocket, {logger: options.logger, recordAudit});
 let traceRoot;
 let payloadEnvironment={...(message.environment??{})};
 if(payloadEnvironment.CODEX_ROLLOUT_TRACE_ROOT==='pandbox-managed'){
  traceRoot=join(options.providerTraceDir??'/run/pandbox-provider-traces',identity.incarnation+'-'+message.execution_id);
  payloadEnvironment.CODEX_ROLLOUT_TRACE_ROOT=traceRoot;
 }
 try {
 processSpec = buildProcessSpec(processProfile, {
 mode: processMode, resourceID: message.execution_id, operationFingerprint: message.spec_fingerprint,
			argv: message.argv, cwd: message.working_dir || workspace, environment: payloadEnvironment,
			defaultEnvironment: effectiveUserEnvironment(),
 trustedEnvironment: trustedContextEnvironment,
		});
	} catch (error) {
		throw rejectedOperation(error);
	}
    const execution = {
      id: message.execution_id, spec_fingerprint: message.spec_fingerprint, argv: message.argv,
      working_dir: message.working_dir || workspace, runtime_incarnation: identity.incarnation,
      process_profile_id: processSpec.profile_id, process_profile_digest: processSpec.profile_digest,
      process_spec_digest: processSpec.digest, process_mode: processMode,
      output_scope: processMode === 'initializer' || message.output_scope === 'operation' ? 'operation' : 'execution',
      status: 'dispatching', supervisor_pid: 0, payload_pid: 0, earliest_cursor: 1,
      latest_cursor: 0, output_truncated: false, output_complete: false,
	  resource_state: 'active', created_at: new Date().toISOString(),
      accepted_at: acceptedAt, deadline_at: deadlineAt, policy_revision: message.policy_revision ?? '', provider_trace_root:traceRoot,
      ...(liveInput ? { live_input: true } : {}), ...(peerKey ? { peer_channel: true } : {}),
    };
    // Publish the owner synchronously with the capacity check. Guide refresh,
    // trace setup and fsync may yield to starts on other bridges.
    executions.set(execution.id, execution);
	try {
    await refreshEnvironmentGuide();
		if (traceRoot) {
			await mkdir(traceRoot, { recursive: true, mode: 0o1777 });
			await chmod(traceRoot, 0o1777);
		}
		await persistExecutionState(execution);
	} catch (error) {
		executions.delete(execution.id);
		throw rejectedOperation(error);
	}
    if (deadlineAt && Date.parse(deadlineAt) <= Date.now()) {
      Object.assign(execution, { status:'failed', reason:'deadline_exceeded', finished_at:new Date().toISOString(), output_complete:true, resource_state:'drained' });
      await persistExecutionState(execution);
      await recordAudit('execution_ended', { resource_type:'execution', resource_id:execution.id, reason:'deadline_exceeded', outcome:'failed' });
      return publicExecution(execution);
    }
    const supervisorState = join(stateDir, 'supervisors', `${execution.id}.json`);
    let transfer;
    let args;
    let publishClaudeContext;
	try {
		transfer = await createProcessSpecTransfer(stateDir, processSpec);
		args = [...(deadlineAt ? [`--deadline-at=${deadlineAt}`, `--accepted-at=${acceptedAt}`] : []), `--mode=${processMode}`, `--resource-id=${execution.id}`, `--runtime-incarnation=${identity.incarnation}`, `--state=${supervisorState}`, `--spec-socket=${transfer.socketPath}`];
		execution.journal = execution.output_scope === 'operation' ? new Journal(
			join(stateDir, 'journals', `${execution.id}.jsonl`),
			limits.journalBytes,
			options.journalHooks?.(execution.id) ?? {},
		) : await outputStore.create(execution.id);
	} catch (error) {
		await transfer?.cleanup();
		execution.status = 'failed'; execution.reason = 'transport_setup_failed';
		execution.failure = 'execution startup transport could not be prepared'; execution.finished_at = new Date().toISOString();
		execution.resource_state = 'drained'; execution.output_complete = true; execution.output_incomplete = true;
		execution.output_unavailable = true; execution.output_failure = error.code ?? 'transport_setup_failed';
		try {
			await persistExecutionState(execution);
			await recordAudit('execution_ended', { resource_type: 'execution', resource_id: execution.id, reason: execution.reason, outcome: 'failed' });
		} catch (persistError) {
			throw acceptedOperation(persistError);
		}
		options.logger?.warn?.('execution startup transport failed', { execution_id: execution.id, error });
		throw acceptedOperation(protocolError('execution_start_failed', 'Execution startup transport could not be prepared.'));
	}
    // Telemetry cannot become a prerequisite for running an ordinary payload.
    // Use the protected runtime tmpfs, independent of workload /tmp and home.
    if (claudeContextSocket) {
      try {
        closeClaudeContext = await (options.openClaudeContextChannel ?? openClaudeContextChannel)(claudeContextSocket, async event => {
          if (!publishClaudeContext) throw Error('execution not ready');
          await publishClaudeContext(event);
        });
      } catch (error) {
        options.logger?.warn?.('Claude context channel unavailable', {execution_id: execution.id, code: error.code ?? 'channel_setup_failed'});
        void recordAudit('claude_context_unavailable', {resource_type: 'execution', resource_id: execution.id, reason: 'channel_setup_failed', outcome: 'unavailable'}).catch(() => {});
      }
    }
    let closePeerChannel;
    let publishPeer;
    if (peerKey) {
      try {
        closePeerChannel = await (options.openPeerChannel ?? openPeerChannel)(peerSocketPath(peerKey, options.peerChannelDirectory ?? options.claudeContextDirectory ?? undefined), peerKey, request => {
          if (!publishPeer) return { ok: false, code: 'peer_unavailable', message: 'The agent process is not ready for send_to_peer yet.' };
          return publishPeer(request);
        });
      } catch (error) {
        // send_to_peer then fails visibly with peer_unavailable; the agent
        // itself still runs and can work alone.
        options.logger?.warn?.('pair channel unavailable', { execution_id: execution.id, code: error.code ?? 'channel_setup_failed' });
        void recordAudit('peer_channel_unavailable', { resource_type: 'execution', resource_id: execution.id, reason: 'channel_setup_failed', outcome: 'unavailable' }).catch(() => {});
      }
    }
    let child;
    try {
      child = (options.spawnSupervisor ?? spawn)(supervisorPath, args, { cwd: stateDir, env: trustedSupervisorEnvironment, stdio: [liveInput ? 'pipe' : 'ignore', 'pipe', 'pipe', 'pipe'] });
    } catch (error) {
      await transfer.cleanup();
      await closeClaudeContext?.();
      await closePeerChannel?.().catch(() => {});
      execution.status = 'failed'; execution.reason = 'spawn_failed';
      execution.failure = 'execution process could not be started'; execution.finished_at = new Date().toISOString();
		execution.resource_state = 'drained'; execution.output_complete = true; execution.output_incomplete = false;
		try {
			await persistExecutionState(execution);
			await sealExecutionOutput(outputStore, execution, persistExecutionState, () => metricTotals.output_truncations_total++);
			await recordAudit('execution_ended', { resource_type: 'execution', resource_id: execution.id, reason: 'spawn_failed', outcome: 'failed', diagnostic: await failureDiagnostic(error, { stage: 'supervisor_start', path: supervisorPath }) });
			executionDiagnostics.requestIncident(execution, 'spawn_failed');
		} catch (persistError) {
			throw acceptedOperation(persistError);
      }
      options.logger?.warn?.('execution spawn failed', { execution_id: execution.id, error });
		throw acceptedOperation(protocolError('execution_start_failed', 'Execution process could not be started.'));
    }
    execution.process = child;
    execution.supervisor_pid = child.pid;
    if (liveInput && child.stdin) {
      // A payload that exits closes the pipe; writes then fail per call.
      child.stdin.on('error', error => options.logger?.warn?.('live execution input closed', { execution_id: execution.id, code: error.code ?? 'input_closed' }));
      liveInputs.set(execution.id, child.stdin);
      liveInputSequences.set(execution, newInputSequence());
    }
    const startupFailed = new Promise(resolveFailure => child.once('error', error => resolveFailure({ error })));
    const outputFlow = new BoundedWorkQueue({
      highBytes: limits.workQueueBytes,
      highItems: limits.workQueueItems,
      pause: () => { child.stdout?.pause(); child.stderr?.pause(); },
      resume: () => { child.stdout?.resume(); child.stderr?.resume(); },
      onError: error => {
        if (execution.output_unavailable) return;
        execution.output_unavailable = true;
        execution.output_failure = error.code ?? 'output_storage_failed';
        void persistExecutionState(execution).catch(() => {});
        options.logger?.warn?.('execution output storage failed', { execution_id: execution.id, code: execution.output_failure });
      },
      onState: state => options.onExecutionOutputQueueState?.(execution.id, state),
    });
    executionOutputFlows.set(execution.id, outputFlow);
    const output = stream => data => outputFlow.add(data.length, async () => { if (execution.output_unavailable) return; await prepareOutputCapacity(execution, data); return executionQueue(execution.id).add(async () => {
		const wasTruncated = execution.output_truncated;
      const events = await journalBudgetQueue.add(async () => {
        const appended = await execution.journal.append(stream, data);
        if (stream === 'claude') {
          const event = JSON.parse(data);
          if (event.type === 'context') execution.claude_context = event.context;
        }
        await enforceTotalJournalBudget();
        return appended;
      });
      Object.assign(execution, { earliest_cursor: execution.journal.earliest, latest_cursor: execution.journal.latest, output_truncated: execution.journal.truncated });
      executionDiagnostics.observeLiveActivity(execution, 'output', data, stream);
		if (!wasTruncated && execution.output_truncated) metricTotals.output_truncations_total++;
      for (const event of events) for (const client of clients) if (client.executionSubscriptions?.has(execution.id)) send(client, { type: 'execution.output', execution_id: execution.id, ...event });
		try {
			await persistExecutionState(execution);
		} catch (persistError) {
			throw acceptedOperation(persistError);
		}
    }); });
    const claudeCompactOccurrences = new Set();
    let claudeCompactsLimited = false;
    publishClaudeContext = event => {
      if (execution.output_complete) return Promise.reject(Error('execution output is sealed'));
      // Reserve before enqueueing: simultaneous repeats must not reach the
      // durable journal, even when they carry different content.
      if (event.type === 'compact') {
        if (claudeCompactOccurrences.has(event.occurrence_id)) return Promise.resolve();
        if (claudeCompactOccurrences.size >= limits.claudeCompactsPerExecution) {
          if (!claudeCompactsLimited) options.logger?.warn?.('Claude compact notices limited', {execution_id: execution.id, limit: limits.claudeCompactsPerExecution});
          claudeCompactsLimited = true;
          return Promise.resolve();
        }
        claudeCompactOccurrences.add(event.occurrence_id);
      }
      return output('claude')(Buffer.from(JSON.stringify(event))).promise;
    };
    if (closePeerChannel) publishPeer = request => publishPeerRequest(execution, request, output('peer'));
    child.stdout?.on('data', output('stdout'));
    child.stderr?.on('data', output('stderr'));
	const publishExecutionState = () => {
		for (const client of clients) if (client.executionSubscriptions?.has(execution.id)) send(client, { type: 'execution.state', execution: publicExecution(execution) });
	};
	const lifecycle = createExecutionLifecycle({
    execution, persist: persistExecutionState, publish: publishExecutionState,
 boundary:(action,state)=>recordAudit(action,{resource_type:'execution',resource_id:execution.id,reason:state.reason??'',liveness:{authority:'trusted_supervisor',deadline_at:execution.deadline_at,phase:action,source_offset:execution.latest_cursor}}),
    seal: () => sealExecutionOutput(outputStore, execution, persistExecutionState, () => metricTotals.output_truncations_total++),
    audit: (status, reason) => recordAudit('execution_ended', { resource_type: 'execution', resource_id: execution.id, reason, outcome: status }),
    logger: options.logger, scheduleBarrier: () => scheduleOutputBarrierCommit(),
    incident: reason => executionDiagnostics.requestIncident(execution, reason),
    confirmResourceDrain: state => confirmExecutionResourceDrain(execution, state),
  });
  lifecycle.supervisorStatePath = supervisorState;
  executionLifecycleOwners.set(execution.id, lifecycle);
  const scheduleOutputBarrierCommit = () => {
    if (lifecycle.childClosed || lifecycle.outputBarrierCommitted || lifecycle.outputBarrierScheduled || !lifecycle.outputState || lifecycle.streamEnds.size < 2) return;
    lifecycle.outputBarrierScheduled = true;
    const commit = outputFlow.barrier().then(() => executionQueue(execution.id).add(() => lifecycle.commitOutput()));
    void commit.then(() => executionOutputFlows.delete(execution.id)).catch(error => {
      options.logger?.warn?.('execution output barrier commit failed', { execution_id: execution.id, code: error.code ?? 'output_barrier_commit_failed' });
      lifecycle.barrierRetryTimer = setTimeout(() => {
        lifecycle.barrierRetryTimer = null;
        scheduleOutputBarrierCommit();
      }, 100);
      lifecycle.barrierRetryTimer.unref?.();
    }).finally(() => { lifecycle.outputBarrierScheduled = false; });
  };
  lifecycle.observe = async () => {
    try {
      const supervisor = await readJSON(supervisorState).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
      if (supervisor) await executionQueue(execution.id).add(() => lifecycle.applyState(supervisor));
    } finally {
      if (!lifecycle.resourceDrained && !lifecycle.childClosed && !lifecycle.pollTimer) {
        lifecycle.pollTimer = setTimeout(() => {
          lifecycle.pollTimer = null;
          void lifecycle.observe().catch(error => options.logger?.warn?.('execution supervisor recovery read failed', { execution_id: execution.id, code: error.code ?? 'state_read_failed' }));
        }, 250);
        lifecycle.pollTimer.unref?.();
      }
    }
  };
	const onOutputEnd = stream => {
		lifecycle.streamEnds.add(stream);
		scheduleOutputBarrierCommit();
	};
	child.stdout?.once('end', () => onOutputEnd('stdout'));
	child.stderr?.once('end', () => onOutputEnd('stderr'));
	const controlDecoder = decodeFrames(frame => {
		if (frame?.state?.resource_id === execution.id) {
			// Lifecycle receipts are ordered by the owner; diagnostic failure
			// frames cannot stand in for a committed root result.
			void executionQueue(execution.id).add(() => lifecycle.applyNotification(frame)).catch(error => options.logger?.warn?.('execution supervisor notification recovery failed', { execution_id: execution.id, code: error.code ?? 'state_write_failed' }));
		}
		return true;
	}, error => options.logger?.warn?.('execution supervisor control frame rejected', { execution_id: execution.id, error }));
	child.stdio?.[3]?.on('data', controlDecoder);
	child.stdio?.[3]?.on('error', error => options.logger?.warn?.('execution supervisor control channel failed', { execution_id: execution.id, error }));
    const finishSpawnFailure = async error => {
      if (lifecycle.finalized || execution.finished_at) return;
      if (lifecycle.pollTimer) clearTimeout(lifecycle.pollTimer);
      const candidate = { ...execution, status: 'failed', reason: 'spawn_failed',
        failure: 'execution process could not be started', finished_at: new Date().toISOString(),
        resource_state: 'drained', output_complete: true, output_incomplete: false };
      try { await persistExecutionState(candidate); }
      catch (persistError) { throw acceptedOperation(persistError); }
      Object.assign(execution, candidate);
      delete execution.process;
      lifecycle.finalized = true;
      lifecycle.resourceDrained = true;
		executionLifecycleOwners.delete(execution.id);
		if (execution.journal) await sealExecutionOutput(outputStore, execution, persistExecutionState, () => metricTotals.output_truncations_total++);
		executionOutputFlows.delete(execution.id);
		await recordAudit('execution_ended', { resource_type: 'execution', resource_id: execution.id, reason: 'spawn_failed', outcome: 'failed', diagnostic: await failureDiagnostic(error, { stage: 'supervisor_start', path: supervisorPath }) });
      executionDiagnostics.requestIncident(execution, 'spawn_failed');
      for (const client of clients) if (client.executionSubscriptions?.has(execution.id)) send(client, { type: 'execution.state', execution: publicExecution(execution) });
      options.logger?.warn?.('execution spawn failed', { execution_id: execution.id, error });
		retireExecutionQueue(execution.id);
    };
    const stopFailedStartup = async error => {
      if (child.exitCode === null && child.signalCode === null) {
        const closed = new Promise(resolve => child.once('close', resolve));
        child.kill('SIGTERM');
        const stopped = await Promise.race([
          closed.then(() => true),
          new Promise(resolve => {
            const timer = setTimeout(() => resolve(false), 5_000);
            timer.unref();
          }),
        ]);
        if (!stopped) {
          execution.status = 'canceling';
          execution.reason = 'termination_unconfirmed';
          execution.failure = 'execution startup failed and supervisor termination is not yet confirmed';
			try {
				await persistExecutionState(execution);
			} catch (persistError) {
				throw acceptedOperation(persistError);
			}
          options.logger?.warn?.('execution startup cleanup remains unconfirmed', { execution_id: execution.id, error });
          return;
        }
      }
      await finishSpawnFailure(error);
    };
    child.once('error', error => enqueue(executionQueue(execution.id), () => finishSpawnFailure(error)));
	const finishClosedOwner = async () => {
    if (lifecycle.finalized) return;
    try {
      if (lifecycle.startupError) {
        await finishSpawnFailure(lifecycle.startupError);
        return;
      }
      const supervisor = await readJSON(supervisorState).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
      await lifecycle.childExited(supervisor);
      delete execution.process;
      executionLifecycleOwners.delete(execution.id);
      executionOutputFlows.delete(execution.id);
      retireExecutionQueue(execution.id);
    } catch (error) {
      options.logger?.warn?.('execution final projection failed', { execution_id: execution.id, code: error.code ?? 'state_write_failed' });
      lifecycle.finalizeRetryTimer = setTimeout(() => {
        lifecycle.finalizeRetryTimer = null;
        void executionQueue(execution.id).add(finishClosedOwner);
      }, 100);
      lifecycle.finalizeRetryTimer.unref?.();
    }
  };
  child.once('close', () => {
    publishPeer = () => ({ ok: false, code: 'peer_unavailable', message: 'The agent process has ended.' });
    void closeClaudeContext?.();
    void closePeerChannel?.().catch(() => {});
    liveInputs.delete(execution.id);
    liveInputQueues.delete(execution.id);
    for (const [requestID, pending] of peerRequests) if (pending.executionID === execution.id) pending.finish({ ok: false, code: 'peer_unavailable', message: 'The agent process ended before V1 answered.' });
    clearTimeout(lifecycle.pollTimer);
    clearTimeout(lifecycle.barrierRetryTimer);
    lifecycle.pollTimer = null;
    lifecycle.childClosed = true;
    lifecycle.streamEnds.add('stdout'); lifecycle.streamEnds.add('stderr');
    if (!child.pid) {
      void executionQueue(execution.id).add(() => finishSpawnFailure(new Error('supervisor could not be started')));
      return;
    }
    void outputFlow.barrier().then(() => executionQueue(execution.id).add(finishClosedOwner));
  });
	void lifecycle.observe().catch(error => options.logger?.warn?.('execution supervisor observation failed', { execution_id: execution.id, error }));

	try {
		await persistExecutionState(execution);
	} catch (error) {
		// The process and all of its callbacks are already owned. Continue to
		// the supervisor acceptance boundary; the final projection below is
		// authoritative and a failure there is reported as accepted work.
		options.logger?.warn?.('persist execution supervisor identity', { execution_id: execution.id, error });
	}
    const startup = await Promise.race([
      Promise.all([awaitSupervisorAcceptance(supervisorState, supervisorAcceptanceTimeout, child), transfer.delivered])
        .then(([accepted]) => ({ accepted }), error => ({ error })),
      startupFailed,
    ]);
	if (startup.error) {
		lifecycle.startupError = startup.error;
		await transfer.cleanup();
		// startExecution already owns executionQueue(execution.id). Waiting for
		// that same queue here deadlocks. Commit the terminal failure in the
		// current owner; the queued error callback becomes an idempotent no-op.
		await stopFailedStartup(startup.error);
		// The accepted execution record now contains the authoritative terminal
		// startup outcome. Return that projection so an expected pre-payload
		// failure (for example an invalid working directory) does not masquerade
		// as an ambiguous transport error to the manager. Errors after a live
		// supervisor has accepted the payload still take the accepted-error path
		// below and retain ownership, reservation and monitoring.
		return publicExecution(execution);
	}
    const accepted = startup.accepted;
    if (accepted && !execution.finished_at) {
      execution.payload_pid = accepted.payload_pid ?? execution.payload_pid;
      if (execution.status === 'dispatching') {
        execution.status = 'running';
        execution.started_at = accepted.started_at ?? new Date().toISOString();
      }
		try {
			await persistExecutionState(execution);
		} catch (error) {
			throw acceptedOperation(error);
		}
    }
	await recordAudit('execution_started', { resource_type: 'execution', resource_id: execution.id, outcome: 'accepted',liveness:{authority:'trusted_runtime',accepted_at:execution.accepted_at,deadline_at:execution.deadline_at,policy_revision:execution.policy_revision} });
    return publicExecution(execution);
  }

	function runtimeMetrics() {
    const transport = transportMetrics(clients);
		const activeJobs = [...executions.values()].filter(value => !['succeeded', 'failed', 'canceled', 'lost'].includes(value.status)).length;
		const activeAttachments = [...clients].filter(client => client.authenticated && client.terminalAttached).length;
		const queueBytes = [...terminalOwners.values()].reduce((total, owner) => total + owner.outputFlow.pendingBytes, 0) + [...clients].reduce((total, client) => total + (client.queue?.pendingBytes ?? 0) + (client.logical ? 0 : (client.writer?.pendingBytes ?? 0)) + client.liveBacklogBytes, 0) + [...executionOutputFlows.values()].reduce((total, flow) => total + flow.pendingBytes, 0);
		const queueItems = auditQueue.size + auditQueue.pending + [...terminalOwners.values()].reduce((total, owner) => total + owner.outputFlow.pendingItems, 0) + [...clients].reduce((total, client) => total + (client.queue?.pendingItems ?? 0) + client.liveBacklog.length, 0) + [...executionOutputFlows.values()].reduce((total, flow) => total + flow.pendingItems, 0);
		const journalBytes = [...executions.values()].reduce((total, execution) => total + (execution.journal?.bytes ?? 0), 0);
		const unconfirmed = [...terminalOwners.values()].filter(owner => owner.terminal.end_reason === 'termination_unconfirmed').length + [...executions.values()].filter(execution => execution.reason === 'termination_unconfirmed').length;
		return {
			active_terminals: [...terminalOwners.values()].filter(owner => owner.terminal.status !== 'ended').length,
			active_jobs: activeJobs, active_attachments: activeAttachments,
			controllers: [...terminalOwners.values()].filter(owner => owner.terminal.controller_id).length,
			snapshot_transfers: [...clients].filter(client => client.snapshotActive).length,
			replay_bytes: [...terminalOwners.values()].reduce((total, owner) => total + owner.replayBytes, 0), journal_bytes: journalBytes,
			queue_bytes: queueBytes, queue_items: queueItems,
			supervisor_processes: [...terminalOwners.values()].filter(owner => owner.process).length + [...executions.values()].filter(execution => execution.process).length,
			owned_execution_supervisors: [...executions.values()].filter(execution => execution.process).length,
			retained_resource_owners: [...executions.values()].filter(execution => ['retained', 'stopping', 'unknown'].includes(execution.resource_state) || execution.resource_owner_lost).length,
			...transport,
			unconfirmed_terminations: unconfirmed,
			...metricTotals,
		};
	}
	async function pidMetrics() {
		try {
			const membership = (await readFile('/proc/self/cgroup', 'utf8')).trim().split('\n').find(line => line.startsWith('0::'));
			if (!membership) return {};
			const relative = membership.slice(3).replace(/^\/+/, '');
			const root = '/sys/fs/cgroup';
			const [currentRaw, maxRaw, eventsRaw] = await Promise.all([
				readFile(join(root, 'pids.current'), 'utf8'), readFile(join(root, 'pids.max'), 'utf8'), readFile(join(root, 'pids.events'), 'utf8'),
			]);
			const current = Number.parseInt(currentRaw.trim(), 10);
			const maximum = maxRaw.trim() === 'max' ? null : Number.parseInt(maxRaw.trim(), 10);
			const maxEvents = Number.parseInt(eventsRaw.split('\n').find(line => line.startsWith('max '))?.split(/\s+/)[1] ?? '', 10);
			if (!Number.isSafeInteger(current) || (maximum !== null && !Number.isSafeInteger(maximum)) || !Number.isSafeInteger(maxEvents)) return {};
			const optional={};for(const [group,files] of [['control',['pids.current','pids.peak']],['workloads',['pids.current','pids.max','pids.events']]])for(const file of files){const raw=await readFile(join(root,group,file),'utf8').catch(()=>null);if(raw!==null){const value=Number.parseInt(file==='pids.events'?raw.split('\n').find(x=>x.startsWith('max '))?.split(/\s+/)[1]:raw,10);if(Number.isSafeInteger(value))optional[group+'_'+file.replace('.','_')]=value;}}
 return { pids_current: current, ...(maximum === null ? {} : { pids_max: maximum }), pids_events_max: maxEvents,...optional };
		} catch {
			return {};
		}
	}

	function activeFileWrites() {
		return [...clients].filter(client => client.authenticated && client.fileWrite).length;
	}
	const activeTerminalInventory = () => [...terminalOwners.values()]
		.filter(owner => owner.terminal.status !== 'ended')
		.map(owner => ({ id: owner.terminal.id, generation: owner.terminal.generation, status: owner.terminal.status }));
	const activeExecutionInventory = () => [...executions.values()]
		.filter(execution => !['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status))
		.map(execution => ({ id: execution.id, status: execution.status }));

  async function handle(client, message) {
    if (message.type === 'runtime.inspect') {
		return sendReply(client, message, { runtime: identity, admission, terminals: activeTerminalInventory(), terminal_limit: limits.maxTerminals, executions: activeExecutionInventory(), active_file_writes: activeFileWrites() });
    }
    if (message.runtime_incarnation !== identity.incarnation) throw protocolError('stale_runtime', 'runtime incarnation does not match');
		// Targeted inspection is read-only and requires the private bridge
		// credential plus an exact runtime incarnation, but not the mutable
		// manager lease. This lets recovery and diagnostics observe durable work
		// while authority is intentionally unavailable between manager instances.
		if (message.type === "sandbox.subscribe") {
      sandboxMetadata.subscribe(client);
      return;
    }
		if (message.type === 'terminal.inspect') {
			const owner = exactTerminal(message);
			return sendReply(client, message, { terminal: publicTerminal(owner) });
		}
		if (message.type === 'execution.inspect') {
			const execution = executions.get(message.execution_id); if (!execution) throw protocolError('execution_not_found', 'execution was not found');
			return sendReply(client, message, { execution: publicExecution(execution) });
		}
		if (message.type === 'authority.claim') {
			const previousGeneration = managerGeneration;
			const previousRevision = managerRevision;
			acceptAuthority(message);
			if (message.generation > previousGeneration) for (const existing of clients) if (existing !== client && existing.authenticated) existing.writer.close();
			if (message.generation > previousGeneration || message.revision > previousRevision) {
				await recordAudit(message.generation > previousGeneration ? 'manager_claimed' : 'manager_authority_renewed', { resource_type: 'manager', resource_id: String(message.generation), operation_id: message.request_id, outcome: 'accepted' });
			}
			return sendReply(client, message, { generation: managerGeneration, revision: managerRevision, valid_until: new Date(managerNotAfter).toISOString() });
		}
		if (message.type === 'authority.heartbeat') {
			acceptAuthority(message);
			return;
		}
		if (managerGeneration > 0) {
			acceptAuthority({ generation: message.manager_generation, revision: message.manager_revision, not_after_unix_ms: message.manager_not_after_unix_ms });
		}
  if (message.type === 'channel.message' || message.type === 'channel.close') return multiplex.handle(client,message);
  if (message.type.startsWith('api.')) return apiRelay.handle(client,message);
  if (message.type === 'output.storage.inspect' || message.type === 'output.storage.allocate') {
    if (!outputOwner || message.owner_id !== outputOwner) throw protocolError('output_storage_owner_mismatch', 'Output storage owner does not match');
    if (message.type === 'output.storage.allocate') {
      if (!validID(message.operation_id) || !Number.isSafeInteger(message.sequence) || message.sequence < 1 || !Number.isSafeInteger(message.allocated_bytes) || message.allocated_bytes < 0) throw protocolError('invalid_output_allocation', 'Output allocation is invalid');
      if (message.sequence < outputAllocation.sequence || (message.sequence === outputAllocation.sequence && message.operation_id !== outputAllocation.operation_id)) throw protocolError('stale_output_allocation', 'Output allocation is stale');
      const repeat = message.operation_id === outputAllocation.operation_id;
      if (repeat && (message.allocated_bytes !== outputAllocation.allocated_bytes || message.sequence !== outputAllocation.sequence || (message.reclaim_execution_id ?? '') !== (outputAllocation.reclaim_execution_id ?? '') || (message.reclaim_cursor ?? 0) !== (outputAllocation.reclaim_cursor ?? 0))) throw protocolError('output_allocation_conflict', 'Output allocation identity conflicts');
      const candidate = { owner_id: outputOwner, operation_id: message.operation_id, sequence: message.sequence, allocated_bytes: message.allocated_bytes, reclaim_execution_id: message.reclaim_execution_id, reclaim_cursor: message.reclaim_cursor };
      await outputStore.allocate(candidate, repeat, async () => {
        await atomicJSON(allocationFile, candidate);
        outputAllocation = candidate;
      });
      for (const done of outputCapacityWaiters) done();
      await recordAudit('output_allocation_applied', { operation_id: candidate.operation_id, resource_type: 'output_storage', outcome: 'confirmed' });
    }
    return sendReply(client, message, { storage: { ...outputStore.usage(), owner_id: outputOwner, operation_id: outputAllocation.operation_id, failure: outputStore.failure?.code ?? '' } });
  }
  if(message.type==='project.cache.maintain') {
   if(!admissionOpen || identity.role!=='workspace' || process.env.PANDBOX_RUNTIME_NPM_CACHE!=='1')throw protocolError('admission_closed','Workspace cache maintenance is unavailable');
   const {stdout}=await runControlExec('/usr/local/bin/node',[new URL('./project-preparation.mjs',import.meta.url).pathname,'maintain'],{uid:processProfile.uid,gid:processProfile.gid,env:processProfileEnvironment(processProfile),timeout:6000,maxBuffer:4096});
   return sendReply(client,message,JSON.parse(stdout));
  }
  if (message.type === 'project.inspect') {
   if(identity.role!=='workspace')throw protocolError('invalid_role','Project preparation requires a workspace');
   return sendReply(client,message,{inputs:await inspectProject(message.spec)});
  }
  if (message.type === 'environment.context') {
   if(!admissionOpen || identity.role!=='workspace')throw protocolError('admission_closed','Workspace admission is closed');
   const selected=message.context?.browser_path??'';
   // Project preparation reuses the browser from its frozen process profile,
   // or installs the project's revision in its private workspace directory.
   if(selected && selected!==processProfile.environment.PLAYWRIGHT_BROWSERS_PATH &&
      selected!==PRIVATE_BROWSER_PATH && selected!=='/opt/pandbox/environment/browsers') {
    throw protocolError('environment_context_invalid','Browser path is invalid');
   }
   const result=await environmentContextQueue.add(()=>materializeEnvironmentContext(message.context,{identity,stateDir,publicDir:options.environmentContextDir??'/run/pandbox',writeGuide:writeEnvironmentGuide}));
   browserPath=selected;
   await recordAudit('environment_context_materialized',{revision:result.revision,outcome:'confirmed'});
   return sendReply(client,message,result);
  }
  if (message.type === 'project.result') {
   const execution=executions.get(message.execution_id);
   if(!execution || execution.spec_fingerprint!==message.fingerprint)throw protocolError('execution_not_found','Project preparation execution is unavailable');
   if(['running','dispatching','canceling'].includes(execution.status))throw protocolError('execution_pending','Project preparation is still running');
   const snapshot=await execution.journal?.range(0);
   const chunks=snapshot?.chunks??[];
   const output=chunks.slice(-32).map(chunk=>Buffer.from(chunk.data,'base64').toString()).join('').slice(-32768);
   const matches=[...output.matchAll(/\{"project_preparation":(\{[^\n]+\})\}/g)];
   const failure=[...output.matchAll(/"project_preparation_error":"([A-Za-z_]+)"/g)].at(-1)?.[1];
   let result={};if(execution.status==='succeeded' && matches.length)result=JSON.parse(matches.at(-1)[1]);
   return sendReply(client,message,{browser_path:result.browser_path??'',inputs:result.inputs,final_inputs:result.final_inputs,cache_scope:result.cache_scope,cache_maintenance:result.cache_maintenance,reason_code:failure??(execution.status==='succeeded'?'':'setup_command_failed')});
  }

		if (message.type === 'terminal.control.prepare') {
			const owner = exactTerminal(message);
			if (!validID(message.operation_id) || !validID(message.client_id) || !['observe', 'acquire_or_resume', 'takeover'].includes(message.desired_access) || !Number.isInteger(message.expected_controller_epoch) || message.expected_controller_epoch < 0) throw protocolError('invalid_control_intent', 'Terminal control intent is invalid');
			const operations = owner.terminal.control_operations ?? {};
			const existing = operations[message.operation_id];
			if (existing && (existing.client_id !== message.client_id || existing.desired_access !== message.desired_access || existing.expected_controller_epoch !== message.expected_controller_epoch)) throw protocolError('operation_conflict', 'Control operation ID was already used for a different intent');
			if (!existing) {
				if (message.desired_access === 'takeover' && message.expected_controller_epoch !== owner.terminal.controller_epoch) throw protocolError('stale_controller', 'Terminal controller changed before takeover.');
				const candidateOperations = { ...operations, [message.operation_id]: { client_id: message.client_id, desired_access: message.desired_access, expected_controller_epoch: message.expected_controller_epoch, status: 'prepared', created_at: new Date().toISOString(), expires_at_unix_ms: controlNow() + controlPolicy.transferTimeoutMs } };
				const entries = Object.entries(candidateOperations).sort((left, right) => String(left[1].created_at).localeCompare(String(right[1].created_at)));
				for (const [operationID] of entries.slice(0, Math.max(0, entries.length - 64))) delete candidateOperations[operationID];
				const candidate = { ...owner.terminal, control_operations: candidateOperations };
				await persistTerminalCandidate(owner, candidate);
			}
			const receipt = owner.terminal.control_operations[message.operation_id];
			return sendReply(client, message, { operation_id: message.operation_id, status: receipt.status, controller_epoch: receipt.controller_epoch ?? owner.terminal.controller_epoch });
		}
		if (message.type === 'runtime.close_admission' || message.type === 'runtime.open_admission') {
			if (!Number.isSafeInteger(message.admission_revision) || message.admission_revision < 1 || !validID(message.operation_id)) throw protocolError('invalid_admission', 'ordered admission identity is required');
			const open = message.type === 'runtime.open_admission';
			if (message.admission_revision < admission.revision || (message.admission_revision === admission.revision && (message.operation_id !== admission.operation_id || open !== admission.open))) throw protocolError('stale_admission', 'admission command is stale');
			if (message.admission_revision > admission.revision) {
				// Publication is the commit point. Keep both the in-memory gate and
				// its revision unchanged until the durable write succeeds so an
				// exact retry can never acknowledge a transition that did not happen.
				const candidate = { open, revision: message.admission_revision, operation_id: message.operation_id };
				if (!open) {
					acceptingTerminalStarts = false;
					await waitForTerminalStarts();
				}
				try {
					await persistAdmission(admissionFile, candidate);
				} catch (error) {
					acceptingTerminalStarts = admission.open;
					throw error;
				}
				admission = candidate;
				admissionOpen = candidate.open;
				acceptingTerminalStarts = candidate.open;
			}
			return sendReply(client,message,{admission_open:admissionOpen,admission_revision:admission.revision,operation_id:admission.operation_id,terminals:activeTerminalInventory(),executions:activeExecutionInventory(),active_file_writes:activeFileWrites()});
		}
		// Admission gates creation of new work, not lookup of an operation that
		// already crossed its durable acceptance boundary. Resolve exact retries
		// before consulting the mutable gate so recovery can always rediscover the
		// authoritative resource without starting a second process.
		const acceptedTerminal = terminalOwners.get(message.terminal_id);
		if (message.type === 'terminal.open' && acceptedTerminal && acceptedTerminal.terminal.generation === message.generation &&
			acceptedTerminal.terminal.operation_id === message.operation_id && acceptedTerminal.terminal.spec_fingerprint === message.spec_fingerprint) {
			return sendReply(client, message, { terminal: await openTerminal(message) });
		}
		if (message.type === 'execution.start' && executions.has(message.execution_id)) {
			return sendReply(client, message, { execution: await startExecution(message) });
		}
		// Admission orders the start of a mutation. A file transfer accepted
		// before the gate must be allowed to finish so close inspection can see
		// it drain; otherwise the gate itself would strand an active helper.
		if (!admissionOpen && ['terminal.open','terminal.input','terminal.resize','terminal.focus','file.write.begin','execution.input','execution.input_once'].includes(message.type) && !(message.type === 'terminal.open' && admittedTerminalMessages.has(message))) {
			const error = protocolError('admission_closed','sandbox lifecycle admission is closed');
			throw error;
		}
		if (!admissionOpen && message.type === 'execution.start' && message.admission_operation_id !== admission.operation_id) throw protocolError('admission_closed','sandbox lifecycle admission is closed');
		if (message.type === 'runtime.diagnostics') {
			if (!Number.isSafeInteger(message.after_sequence) || message.after_sequence < 0) throw protocolError('invalid_cursor', 'diagnostic audit cursor is invalid');
			await auditQueue.add(async () => {
				try { await flushRetentionGap(); }
				catch (error) {
					metricTotals.audit_append_failures_total++;
					options.logger?.warn?.('persist diagnostic retention gap', { error });
				}
			});
			const earliest = diagnosticJournal.earliest;
			const through = message.through_sequence === undefined ? auditState.latest_sequence : message.through_sequence;
			if (!Number.isSafeInteger(through) || through < message.after_sequence || through > auditState.latest_sequence) throw protocolError('invalid_cursor', 'diagnostic audit traversal bound is invalid');
			const page = diagnosticJournal.page(message.after_sequence, through);
			const candidates = page.events;
			const metrics = { ...runtimeMetrics(), ...await pidMetrics() };
			const availableBytes = Math.min(MAX_FRAME_BYTES, client.writer.limitBytes - client.writer.pendingBytes);
			// Size the frame the transport writes: a logical channel wraps the
			// reply in channel.message, a physical connection writes it as is.
			const replyFrameBytes = response => client.writer.frameBytes?.(response) ?? frameByteLength(response);
			let lower = 0;
			let upper = candidates.length;
			while (lower < upper) {
				const count = Math.ceil((lower + upper) / 2);
				const next = candidates[count - 1].sequence;
				const response = diagnosticsReply(message, earliest, auditState.latest_sequence, through, next, next < through, candidates.slice(0, count), metrics);
				if (replyFrameBytes(response) <= availableBytes) lower = count;
				else upper = count - 1;
			}
			const events = candidates.slice(0, lower);
			let nextSequence = events.at(-1)?.sequence ?? message.after_sequence;
			if (events.length === 0 && candidates.length > 0) throw protocolError('diagnostics_page_too_small', 'runtime diagnostics page cannot fit the client queue');
			const hasMore = lower < candidates.length || page.hasMore;
			if (!hasMore && nextSequence < through) nextSequence = through;
			const value = { audit: { earliest_sequence: earliest, latest_sequence: auditState.latest_sequence, through_sequence: through, next_sequence: nextSequence, has_more: hasMore, events }, metrics };
			if (replyFrameBytes(diagnosticsReply(message, earliest, auditState.latest_sequence, through, nextSequence, hasMore, events, metrics)) > availableBytes) throw protocolError('diagnostics_page_too_small', 'runtime diagnostics response cannot fit the client queue');
			return sendReply(client, message, value);
		}
		if (message.type === 'file.write.begin') {
			if (!validFileTarget(message.root, message.name) || !Number.isSafeInteger(message.size) || message.size < 0 || message.size > MAX_FILE_BYTES || !Number.isInteger(message.mode) || message.mode < 0 || message.mode > 0o777) throw protocolError('invalid_file', 'sandbox file request is invalid');
			if (client.fileWrite || client.fileRead) throw protocolError('file_operation_active', 'a sandbox file operation is already active');
			const helper = startFileHelper('write', ['file-write', '-root', message.root, '-name', message.name, '-mode', message.mode.toString(8).padStart(4, '0')], 1);
			client.fileWrite = { ...helper, size: message.size, received: 0 };
			return sendReply(client, message, { ready: true });
		}
		if (message.type === 'file.write.chunk') {
			const transfer = client.fileWrite;
			if (!transfer || typeof message.data !== 'string') throw protocolError('file_operation_missing', 'sandbox file write is not active');
			const chunk = Buffer.from(message.data, 'base64');
			if (chunk.length > FILE_CHUNK_BYTES || transfer.received + chunk.length > transfer.size) throw protocolError('invalid_file_chunk', 'sandbox file chunk is invalid');
			transfer.received += chunk.length;
			try {
				await transfer.write(chunk);
			} catch (error) {
				if (client.fileWrite === transfer) delete client.fileWrite;
				await transfer.abort().catch(() => {});
				throw error;
			}
			return sendReply(client, message, { received: transfer.received });
		}
		if (message.type === 'file.write.commit') {
			const transfer = client.fileWrite;
			if (!transfer || transfer.received !== transfer.size) throw protocolError('incomplete_file', 'sandbox file write is incomplete');
			transfer.child.stdin.end();
			try {
				await transfer.completed;
			} finally {
				if (client.fileWrite === transfer) delete client.fileWrite;
			}
			return sendReply(client, message, { written: transfer.received });
		}
		if (message.type === 'file.read.begin') {
			if (!validFileTarget(message.root, message.name) || !Number.isSafeInteger(message.limit) || message.limit < 1 || message.limit > MAX_FILE_BYTES) throw protocolError('invalid_file', 'sandbox file request is invalid');
			if (client.fileWrite || client.fileRead) throw protocolError('file_operation_active', 'a sandbox file operation is already active');
			const helper = startFileHelper('read', ['file-read', '-root', message.root, '-name', message.name, '-limit', String(message.limit)],
				message.limit, message.read_error_codes === true);
			client.fileRead = helper;
			helper.child.stdin.end();
			try {
				const data = await helper.completed;
				if (client.fileRead !== helper) throw protocolError('file_operation_canceled', 'sandbox file read was canceled');
				client.fileRead = { ...helper, data };
			} catch (error) {
				if (client.fileRead === helper) delete client.fileRead;
				throw error;
			}
			const data = client.fileRead.data;
			return sendReply(client, message, { size: data.length });
		}
		if (message.type === 'file.read.page') {
			const transfer = client.fileRead;
			if (!transfer || !Number.isSafeInteger(message.offset) || message.offset < 0 || message.offset > transfer.data.length) throw protocolError('file_operation_missing', 'sandbox file read is not active');
			const end = Math.min(transfer.data.length, message.offset + FILE_CHUNK_BYTES);
			const data = transfer.data.subarray(message.offset, end);
			const complete = end === transfer.data.length;
			if (complete) delete client.fileRead;
			return sendReply(client, message, { offset: message.offset, next_offset: end, complete, data: data.toString('base64') });
		}
		if (message.type === 'codex.auth.status') {
			if (!codexAuthOwner) throw protocolError('unsupported_operation', 'Codex auth owner is unavailable');
			return sendReply(client, message, { status: await codexAuthOwner.status() });
		}
		if (message.type === 'codex.auth.check') {
			if (!codexAuthOwner) throw protocolError('unsupported_operation', 'Codex auth owner is unavailable');
			await codexAuthOwner.checkNow();
			return sendReply(client, message, { status: await codexAuthOwner.status() });
		}
		if (message.type === 'codex.auth.revoke') {
			if (!codexAuthOwner) throw protocolError('unsupported_operation', 'Codex auth owner is unavailable');
			await codexAuthOwner.revoke();
			return sendReply(client, message, { revoked: true });
		}
    if (message.type === 'terminal.list') {
	  // The route barrier is deliberately finite: Tabs created after it must not
	  // starve this read. Build the page synchronously from committed owners so
	  // a newer pending fsync cannot leak into the result or its cursor.
	  const terminals = [...terminalOwners.values()].filter(owner => owner.accepted).map(publicTerminal).sort((left, right) => String(left.created_at).localeCompare(String(right.created_at)) || left.id.localeCompare(right.id));
	  const pageLimit = Number.isSafeInteger(message.limit) && message.limit > 0 && message.limit <= 100 ? message.limit : 50;
	  let offset = 0;
	  if (message.cursor) {
		const index = terminals.findIndex(terminal => terminal.id === message.cursor);
		if (index < 0) throw protocolError('invalid_cursor', 'terminal list cursor is invalid');
		offset = index + 1;
	  }
	  const page = terminals.slice(offset, offset + pageLimit);
	  const nextCursor = offset + page.length < terminals.length ? page.at(-1)?.id ?? '' : '';
	  return sendReply(client, message, { terminals: page, terminal_limit: limits.maxTerminals, next_cursor: nextCursor });
	}
    if (message.type === 'terminal.open') return sendReply(client, message, { terminal: await openTerminal(message) });
    if (message.type === 'terminal.attach') {
	  if (exactTerminal(message).terminal.closed) throw protocolError('terminal_closed', 'terminal is closed');
      const { transfer } = await attachTerminal(client, message);
		void transfer.then(async () => {
			if (message.intent === 'resume') metricTotals.reconnects_total++;
			await recordAudit(message.intent === 'resume' ? 'terminal_reconnected' : 'terminal_attached', { resource_type: 'terminal', resource_id: message.terminal_id, actor_id: message.client_id, attachment_id: message.attachment_id, outcome: 'ready' });
			const owner = terminalOwners.get(message.terminal_id);
			sendReply(client, message, {
				attached: true,
				...(owner ? { control: terminalControlView(owner.terminal, { clientID: client.clientID, attachmentID: client.attachmentID }, controlNow()) } : {}),
			});
		}).catch(() => {});
      return;
    }
    if (message.type === 'terminal.input' || message.type === 'terminal.resize' || message.type === 'terminal.focus') {
	  const owner = exactController(client, message);
      if (client.displayPaused || client.syncing) throw protocolError('display_paused', 'Terminal display is temporarily read-only.');
	  if (owner.terminal.status !== 'running') throw protocolError('terminal_not_running', 'terminal is not running');
      if (message.type === 'terminal.input') {
        if (typeof message.data !== 'string' || Buffer.byteLength(message.data, 'base64') > 64 * 1024) throw protocolError('invalid_input', 'terminal input is invalid');
        const input = Buffer.from(message.data, 'base64');
        const interrupt = input.length === 1 && (input[0] === 3 || input[0] === 27);
        if (owner.terminal.launch_kind === 'claude' && interrupt && owner.terminal.agent) {
          owner.terminal.agent = {
            ...owner.terminal.agent, activity: 'unknown', pending_input_count: 0,
            status_reason_code: 'interrupt_pending', observed_at: new Date().toISOString(),
          };
          publishTerminalState(owner);
        }
        owner.engine.writeUser(input);
      } else if (message.type === 'terminal.resize') {
        if (!validSize(message.cols, 500) || !validSize(message.rows, 200)) throw protocolError('invalid_size', 'terminal size is invalid');
		owner.terminal.cols = message.cols; owner.terminal.rows = message.rows; owner.engine.resize(message.cols, message.rows); owner.process.resize(message.cols, message.rows);
		appendTerminalReplay(owner, { type: 'resize', cols: message.cols, rows: message.rows });
		owner.sequence++;
		owner.terminal.latest_cursor = owner.sequence; broadcast(owner, { type: 'terminal.resize', terminal_id: owner.terminal.id, generation: owner.terminal.generation, cursor: owner.sequence, cols: message.cols, rows: message.rows });
		const checkpoint = checkpointTerminal(owner);
		await finalizeTerminalCheckpoint(owner, checkpoint);
      } else {
        if (typeof message.focused !== 'boolean') throw protocolError('invalid_focus', 'terminal focus state is invalid');
		owner.engine.setFocus(message.focused);
		owner.terminal.vt_state = owner.engine.state();
		const checkpoint = checkpointTerminal(owner);
		await finalizeTerminalCheckpoint(owner, checkpoint);
      }
	  if (message.type === 'terminal.input') await persistTerminal(owner);
      return sendReply(client, message, { accepted: true });
    }
    if (message.type === 'terminal.terminate') {
      if (message.force !== undefined && typeof message.force !== 'boolean') throw protocolError('invalid_terminal','terminal force close flag is invalid');
	  if (message.close_after_end !== undefined && typeof message.close_after_end !== 'boolean') throw protocolError('invalid_terminal', 'terminal close intent is invalid');
	  let owner = terminalOwners.get(message.terminal_id);
	  if (!owner && message.close_after_end) {
		if (!validID(message.terminal_id) || !validID(message.open_operation_id) || !validID(message.operation_id) ||
			!Number.isInteger(message.generation) || message.generation !== 1 ||
			typeof message.spec_fingerprint !== 'string' || !/^[a-f0-9]{64}$/.test(message.spec_fingerprint)) {
			throw protocolError('invalid_terminal', 'terminal close fence identity is invalid');
		}
		const now = new Date().toISOString();
		owner = newTerminalOwner(initializeTerminalControl({
			id: message.terminal_id, operation_id: message.open_operation_id, generation: message.generation,
			spec_fingerprint: message.spec_fingerprint, runtime_incarnation: identity.incarnation,
			supervisor_pid: 0, payload_pid: 0, status: 'ended', closed: true,
			controller_id: '', controller_epoch: 0, controller_intent_epoch: 0,
			display_state: 'live', display_reason: '', display_cursor: 0,
			earliest_cursor: 1, latest_cursor: 0, output_truncated: false,
			cols: validSize(message.cols, 500) ? message.cols : 100,
			rows: validSize(message.rows, 200) ? message.rows : 30,
			process_profile_id: message.process_profile_id ?? '', process_profile_digest: message.process_profile_digest ?? '',
			process_spec_digest: message.process_spec_digest ?? '', created_at: now, started_at: null,
			ended_at: now, end_reason: 'user_terminated', vt_profile: VT_PROFILE, vt_state: defaultVTState(),
		}, controlNow(), controlPolicy), message.terminal_id, false);
		terminalOwners.set(message.terminal_id, owner);
		try {
			await persistTerminal(owner);
			owner.accepted = true;
		} catch (error) {
			if (terminalOwners.get(message.terminal_id) === owner) terminalOwners.delete(message.terminal_id);
			throw error;
		}
		await recordAudit('terminal_close_fenced', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: message.operation_id, reason: 'user_terminated', outcome: 'accepted' });
		return sendReply(client, message, { terminal: publicTerminal(owner) });
	  }
	  if (!owner) throw protocolError('terminal_not_found', 'terminal was not found');
	  if (owner.terminal.generation !== message.generation) throw protocolError('terminal_mismatch', 'terminal generation does not match');
	  if (message.close_after_end) owner.terminal.closed = true;
	  if (owner.terminal.status === 'ended') {
		await persistTerminal(owner);
		releaseClosedTerminal(owner);
		return sendReply(client, message, { terminal: publicTerminal(owner) });
	  }
	  cancelTerminalCaptureRetry(owner);
	  owner.terminal.status = 'stopping';
      owner.terminal.end_reason = 'user_terminated';
      owner.terminal.stop_requested_at ??= new Date().toISOString();
      owner.terminal.termination_attempts = (owner.terminal.termination_attempts ?? 0) + 1;
      await persistTerminal(owner);
      publishTerminalState(owner);
		await recordAudit('terminal_termination_requested', { resource_type: 'terminal', resource_id: owner.terminal.id, operation_id: message.operation_id, reason: message.force ? 'force_close' : 'user_terminated', outcome: 'accepted', attempt:owner.terminal.termination_attempts });
	  owner.process?.kill('SIGTERM');
      if (!owner.process || message.force) await recoverTerminalStop(owner,message.force===true);
      if (owner.terminal.status !== 'ended' && !owner.stopTimer) {
        owner.stopTimer = setTimeout(() => {
          owner.stopTimer = null;
          enqueue(owner.queue, () => recoverTerminalStop(owner));
        }, Math.max(0, 10_000 - (Date.now() - Date.parse(owner.terminal.stop_requested_at))));
        owner.stopTimer.unref();
      }
	  return sendReply(client, message, { terminal: publicTerminal(owner) });
    }
    if (message.type === 'execution.start') return sendReply(client, message, { execution: await startExecution(message) });
    if (message.type === 'execution.list') return sendReply(client, message, { executions: [...executions.values()].map(publicExecution) });
    if (message.type === 'execution.input') return sendReply(client, message, await writeLiveInput(message));
    if (message.type === 'execution.input_once') return sendReply(client, message, await writeLiveInputOnce(message));
    if (message.type === 'execution.peer_reply') return sendReply(client, message, { accepted: resolvePeerRequest(message) });
    if (message.type === 'execution.subscribe' || message.type === 'execution.read') {
      const execution = executions.get(message.execution_id); if (!execution) throw protocolError('execution_not_found', 'execution was not found');
      if (message.type === 'execution.subscribe') { client.executionSubscriptions ??= new Set(); client.executionSubscriptions.add(execution.id); }
      const output = await execution.journal?.range(message.after_cursor ?? 0, 512 * 1024, 2048) ?? { earliest_cursor: execution.earliest_cursor, latest_cursor: execution.latest_cursor, truncated: execution.output_truncated, gap: (message.after_cursor ?? 0) < execution.earliest_cursor - 1, chunks: [], has_more: false, next_cursor: Math.max(message.after_cursor ?? 0, execution.earliest_cursor - 1) };
      return sendReply(client, message, { execution: publicExecution(execution), output });
    }
    if (message.type === 'execution.cancel') {
      let execution = executions.get(message.execution_id);
      if (!execution) {
        if (!validID(message.execution_id) || !/^[a-f0-9]{64}$/.test(message.spec_fingerprint ?? '')) throw protocolError('execution_not_found', 'execution was not found');
        // Fence a delayed identified dispatch through the same durable execution record.
        const now=new Date().toISOString();
        execution={id:message.execution_id,spec_fingerprint:message.spec_fingerprint,runtime_incarnation:identity.incarnation,status:'canceled',reason:'canceled_before_dispatch',supervisor_pid:0,payload_pid:0,earliest_cursor:1,latest_cursor:0,output_truncated:false,output_complete:true,output_incomplete:false,resource_state:'drained',created_at:now,finished_at:now};
        await persistExecutionState(execution);executions.set(execution.id,execution);
        await recordAudit('execution_ended',{resource_type:'execution',resource_id:execution.id,reason:'canceled_before_dispatch',outcome:'confirmed'});
      }
      if (message.spec_fingerprint && execution.spec_fingerprint!==message.spec_fingerprint)throw protocolError('execution_conflict','execution identity has a different specification');
	  const lifecycle = executionLifecycleOwners.get(execution.id);
	  if (lifecycle) {
		const supervisor = await readJSON(lifecycle.supervisorStatePath).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
		if (supervisor) await lifecycle.applyState(supervisor);
	  }
      if (['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status)) {
        // A finished root may leave its process group running (retained). Only
        // an explicit release (V1 conversations) asks its supervisor to stop it;
        // a plain cancel of a finished execution changes nothing.
        if (message.release_resources === true && execution.process && ['retained', 'stopping', 'unknown'].includes(execution.resource_state)) {
          execution.process.kill('SIGUSR1');
          await recordAudit('execution_release_requested', { resource_type: 'execution', resource_id: execution.id,
            operation_id: message.operation_id || 'release-' + execution.id, reason: 'resources_retained', outcome: 'accepted' });
        }
        return sendReply(client, message, { execution: publicExecution(execution) });
      }
      if (!execution.cancel_requested_at) {
        const candidate = { ...execution, status: 'canceling',
          cancel_reason: execution.cancel_reason || execution.pending_terminal_reason || managerCancelReason(message.reason),
          cancel_requested_at: new Date().toISOString() };
        await persistExecutionState(candidate);
        Object.assign(execution, candidate);
      }
      execution.process?.kill('SIGUSR1');
      executionDiagnostics.requestIncident(execution, 'stop_requested');
      await recordAudit('execution_cancel_requested', { resource_type: 'execution', resource_id: execution.id,
        operation_id: message.operation_id || 'cancel-' + execution.id,
        reason: execution.cancel_reason || execution.pending_terminal_reason || 'user_requested', outcome: 'accepted' });
      return sendReply(client, message, { execution: publicExecution(execution) });
    }
    throw protocolError('unsupported_operation', 'runtime operation is not supported');
  }

  function makeClient(socket,writer) {
    return {
      socket,
      writer,
      authenticated: false,
      terminalAttached: false,
      displayPaused: false,
      executionSubscriptions: new Set(),
      syncing: false,
      snapshotActive: false,
      snapshotRevision: 0,
      pendingSnapshotPlan: null,
      snapshotTransfer: null,
      liveBacklog: [],
      liveBacklogBytes: 0,
	  managerGeneration: 0,
	  managerRevision: 0,
    };
  }
  function detachClient(client) {
		const detached = client.terminalAttached ? { resourceID: client.terminalID, actorID: client.clientID, attachmentID: client.attachmentID } : null;
	      clients.delete(client);
		sandboxMetadata.detach(client);
 apiRelay.detach(client);
		trackFileCleanup(client);
		if (detached) void recordAudit('terminal_detached', { resource_type: 'terminal', resource_id: detached.resourceID, actor_id: detached.actorID, attachment_id: detached.attachmentID, reason: 'transport_closed', outcome: 'detached' }).catch(() => {});
	  const owner = terminalOwners.get(client.terminalID);
	      if (!owner?.terminal || !client.attachmentID || (owner.terminal.control?.pending?.attachment_id !== client.attachmentID && owner.terminal.control?.owner?.attachment_id !== client.attachmentID)) return;
	      enqueue(owner.queue, async () => {
	        if (!owner.terminal) return;
		const wasController = owner.terminal.control?.owner?.attachment_id === client.attachmentID;
		let candidate = detachTerminalControl(owner.terminal, client.attachmentID, controlNow(), controlPolicy);
		if (candidate === owner.terminal) return;
	        if (wasController) {
	          owner.engine?.setFocus(false);
	          candidate = { ...candidate, vt_state: owner.engine?.state() ?? candidate.vt_state };
	        }
		await commitControlCandidate(owner, candidate);
		publishTerminalState(owner);
      });

  }
  const apiRelay=createAPIRelay({identity,authorized:()=>identity.role==='workspace' && admissionOpen && (managerGeneration===0 || !authorityExpired())});
  const apiHTTP=identity.role==='workspace' ? await startAPIHTTP({relay:apiRelay,socketPath:options.apiSocketPath??join(options.environmentContextDir??(options.stateDir?stateDir:'/run/pandbox'),'api.sock'),gid:processProfile.gid}) : null;
  const multiplex=createMultiplexer({maxChannels:MAX_LOGICAL_CHANNELS,maxBytes:limits.workQueueBytes,maxItems:limits.workQueueItems,createClient:writer=>{const client=makeClient(null,writer);clients.add(client);return client},dispatch:(client,message)=>route(message,()=>handle(client,message)),detach:detachClient,onError:(message,error)=>options.logger?.warn?.('runtime channel operation failed',{type:message.type,error})});
  const server = net.createServer(socket => {
    let decoder;
    const client = makeClient(socket,new ClientWriter(socket, limits.clientQueueBytes, error => options.logger?.warn?.('runtime client writer failed', {error})));
    client.queue = new BoundedWorkQueue({
	      highBytes: options.inboundQueueBytes ?? limits.workQueueBytes,
	      highItems: options.inboundQueueItems ?? limits.workQueueItems,
      pause: () => socket.pause(),
      // decoder.resume() can synchronously fill the work queue again. Only
      // resume the socket when that reentrant drain still has admission.
      resume: () => { if (decoder.resume()) socket.resume(); },
      onError: error => options.logger?.warn?.('runtime inbound operation failed', { error }),
      onState: options.onInboundQueueState,
    });
    clients.add(client);
    socket.on('error', () => {});
    socket.on('close',()=>{multiplex.closeParent(client);detachClient(client)});
    decoder = decodeFrames((message, frameBytes) => {
      const queued = client.queue.add(frameBytes, async () => {
        try {
          if (!client.authenticated) {
            if (message.type !== 'bridge_hello' || !secureEqual(message.credential, credential)) throw protocolError('unauthorized_bridge', 'runtime bridge authentication failed');
            client.authenticated = true;
            return send(client, { type: 'agent_hello', ...identity });
          }
          await route(message, () => handle(client, message));
        } catch (error) {
          options.logger?.warn?.('runtime operation failed', { type: message.type, error });
			if (error.code === 'stale_manager') void recordAudit('manager_rejected', {
				resource_type: 'manager', resource_id: String((message.type.startsWith('authority.') ? message.generation : message.manager_generation) ?? ''), operation_id: message.request_id,
				reason: error.reason ?? 'stale_authority', outcome: 'rejected',
				liveness: { ...error.liveness, requested_generation: message.type.startsWith('authority.') ? message.generation : message.manager_generation, requested_revision: message.type.startsWith('authority.') ? message.revision : message.manager_revision },
			}).catch(() => {});
			send(client, { type: 'error', request_id: message.request_id, code: error.code ?? 'runtime_error', message: error.safeMessage ?? 'Runtime operation failed.', ...(error.retryable ? { retryable: true } : {}), ...(error.acceptance ? { acceptance: error.acceptance } : {}) });
          if (!client.authenticated) socket.destroy();
        }
      });
      return queued.accepting;
    }, () => socket.destroy());
    socket.on('data', decoder);
  });
  const executionKeepalive = setInterval(() => {
    // The last sampled sandbox oom_kill count rides along when known; the
    // Manager tells a working agent when it rises.
    const kills = executionDiagnostics.sandboxOOMKills?.();
    for (const client of clients) for (const id of client.executionSubscriptions ?? []) {
      send(client, {type:'execution.keepalive',execution_id:id,runtime_incarnation:identity.incarnation,...(Number.isSafeInteger(kills) ? {sandbox_oom_kills:kills} : {})});
    }
  }, 10000);
  executionKeepalive.unref?.();
  await new Promise((resolveListen, reject) => { server.once('error', reject); server.listen(socketPath, resolveListen); });
  await chmod(socketPath, 0o600);

  return {
    identity,
    socketPath,
	    async close({ terminate = true } = {}) {
	      if (closePromise) return closePromise;
	      closePromise = (async () => {
		sandboxMetadata.close();
 apiRelay.close();await apiHTTP?.close();
 clearInterval(executionKeepalive);
	        await executionDiagnostics.close();
 const closingClients = [...clients];
	        for (const owner of terminalOwners.values()) {
			cancelTerminalCaptureRetry(owner);
			if (owner.controlTimer) clearTimeout(owner.controlTimer);
			if (owner.controlRetryTimer) clearTimeout(owner.controlRetryTimer);
			owner.controlTimer = null;
			owner.controlRetryTimer = null;
			owner.controlRetryCandidate = null;
			owner.controlRetryAttempt = 0;
		}
	        for (const client of closingClients) client.writer.close();
	        await Promise.all(closingClients.map(trackFileCleanup));
	        await Promise.all([...fileCleanups]);
      await new Promise(resolveClose => server.close(resolveClose));
      if (terminate) {
		for (const owner of terminalOwners.values()) owner.process?.kill('SIGTERM');
	        for (const execution of executions.values()) execution.process?.kill('SIGTERM');
	        const deadline = Date.now() + 5_000;
		while ([...terminalOwners.values()].some(owner => owner.process) || [...executions.values()].some(execution => execution.process)) {
          if (Date.now() >= deadline) throw new Error('runtime processes did not stop before agent shutdown');
          await new Promise(resolveWait => setTimeout(resolveWait, 10));
        }
      }
      if (terminate && [...executions.values()].some(execution => execution.resource_owner_lost)) {
        throw new Error('runtime resource cleanup is unconfirmed for a previous owner');
      }
      await Promise.all([
        admissionQueue.onIdle(),
		...([...terminalOwners.values()].flatMap(owner => [owner.lifecycleQueue.onIdle(), owner.queue.onIdle(), owner.outputFlow.onIdle()])),
        journalBudgetQueue.onIdle(),
        executionStateQueue.onIdle(),
        ...[...executionQueues.values()].map(queue => queue.onIdle()),
        ...[...executionOutputFlows.values()].map(flow => flow.onIdle()),
        ...closingClients.map(client => client.queue.onIdle()),
        ...closingClients.map(client => client.snapshotTransfer?.catch(() => {})).filter(Boolean),
	        ...closingClients.map(client => client.writer.onIdle()),
	        ...closingClients.map(client => client.fileCleanup).filter(Boolean),
      ]);
			auditOpen = false;
			await auditQueue.onIdle();
			await codexAuthOwner?.close();
		for (const owner of terminalOwners.values()) {
			await owner.agentObserverClose?.();
			owner.engine?.dispose();
		}
	        await rm(socketPath, { force: true });
	      })();
	      return closePromise;
	    },
  };
}

export async function bindCodexProjection(profile, projection) {
	const directory = join(profile.home, '.codex');
	const target = join(directory, 'auth.json');
	// The trusted agent deliberately runs as capability-minimized root and must
	// not gain DAC_OVERRIDE merely to mutate payload-owned configuration. Make
	// the filesystem transition as the same UID/GID that consumes auth.json.
	const childOptions = {
		uid: profile.uid,
		gid: profile.gid,
		env: { PATH: '/usr/bin:/bin', HOME: profile.home, LANG: 'C.UTF-8', LC_ALL: 'C.UTF-8' },
	};
	await execFileAsync('/bin/mkdir', ['-p', '--', directory], childOptions);
	const metadata = await lstat(target).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
	if (metadata?.isSymbolicLink() && await readlink(target) === projection) return;
	await execFileAsync('/bin/ln', ['-sfn', '--', projection, target], childOptions);
	const installed = await lstat(target);
	if (!installed.isSymbolicLink() || await readlink(target) !== projection) throw new Error('Codex auth projection link was not installed');
}

function positiveEnvironment(name, fallback, maximum) {
	const raw = process.env[name];
	if (raw === undefined || raw === '') return fallback;
	if (!/^[1-9][0-9]*$/.test(raw)) throw new Error(`${name} must be a positive integer`);
	const value = Number(raw);
	if (!Number.isSafeInteger(value) || value > maximum) throw new Error(`${name} exceeds its supported limit`);
	return value;
}

function exactAttachment(client, message) {
  if (!client.terminalAttached || client.attachmentID !== message.attachment_id) throw protocolError('attachment_mismatch', 'attachment identity does not match this bridge');
}

function sendReply(client, request, value) {
  const response = { type: `${request.type}.result`, request_id: request.request_id, ...value };
  if (!request.request_id) throw protocolError('missing_request_id', 'request ID is required');
  sendReplyToBoundedClient(client, response);
}

function diagnosticsReply(request, earliest, latest, through, next, hasMore, events, metrics) {
	return {
		type: `${request.type}.result`, request_id: request.request_id,
		audit: {
			earliest_sequence: earliest, latest_sequence: latest,
			through_sequence: through, next_sequence: next, has_more: hasMore, events,
		},
		metrics,
	};
}

function sendReplyToBoundedClient(client, response) {
  client.writer.send(response);
}

function protocolError(code, safeMessage, retryable = false) {
  const error = new Error(safeMessage); error.code = code; error.safeMessage = safeMessage; error.retryable = retryable; return error;
}

function acceptedOperation(error) {
	error.acceptance = ACCEPTED;
	error.retryable = true;
	return error;
}

function rejectedOperation(error) {
	error.acceptance = REJECTED_BEFORE_ACCEPTANCE;
	return error;
}

function secureEqual(value, expected) {
  if (typeof value !== 'string') return false;
  const first = Buffer.from(value); const second = Buffer.from(expected);
  return first.length === second.length && timingSafeEqual(first, second);
}

export function repositoryLabelFromRemote(remote) {
	if (typeof remote !== 'string' || !remote.trim()) return '';
	let pathname = '';
	const value = remote.trim();
	if (/^[A-Za-z][A-Za-z0-9+.-]*:\/\//.test(value)) {
		try { pathname = new URL(value).pathname; } catch { return ''; }
	} else {
		const match = value.match(/^(?:[^@/:\s]+@)?[^/:\s]+:(.+)$/);
		if (!match) return '';
		pathname = match[1];
	}
	let parts;
	try { parts = pathname.split('/').filter(Boolean).map(part => decodeURIComponent(part)); } catch { return ''; }
	if (parts.length < 2 || parts.some(part => part === '.' || part === '..' || /[/\\\x00-\x1f]/.test(part))) return '';
	parts[parts.length - 1] = parts.at(-1).replace(/\.git$/i, '');
	return parts.every(Boolean) ? parts.join('/') : '';
}

export async function repositoryLabel(cwd, { uid, gid, home, signal, execute=execFileAsync } = {}) {
	if (typeof cwd !== 'string' || !cwd.startsWith('/')) return { status: 'error' };
	try {
		const { stdout } = await execute('/usr/bin/git', ['-C', cwd, 'config', '--local', '--get', 'remote.origin.url'], {
			encoding: 'utf8', timeout: 2_000, maxBuffer: 16 * 1024, signal, uid, gid,
			env: { PATH: '/usr/bin:/bin', HOME: home || '/home/sandbox', LANG: 'C.UTF-8', GIT_CONFIG_NOSYSTEM: '1' },
		});
		const remote = stdout.trim();
		const label = repositoryLabelFromRemote(remote);
		return label ? { status: 'found', label } : { status: 'none' };
	} catch (error) {
		if (error?.code === 1) return { status: 'none' };
		return { status: 'error' };
	}
}

function publicExecution(execution) {
  const { process, journal, spec_fingerprint, output_checkpoint, pending_terminal_status, pending_terminal_reason, provider_trace_root, diagnostic_boundaries, ...result } = execution;
  result.observation=result.diagnostic_observation;delete result.diagnostic_observation;
 if (journal?.store?.failure) { result.output_unavailable = true; result.output_failure = journal.store.failure.code; }
  if (journal) Object.assign(result, { earliest_cursor: journal.earliest, latest_cursor: journal.latest, output_truncated: journal.truncated });
  return result;
}

async function persistExecution(stateDir, execution) {
  await atomicJSON(join(stateDir, 'executions', `${execution.id}.json`), durableExecution(execution));
}

function durableExecution(execution) {
  const { process, journal, ...result } = execution;
  return result;
}

async function loadPreviousTerminals(stateDir) {
  const directory = join(stateDir, 'terminals');
  const records = [];
  for (const name of await readdir(directory).catch(error => error.code === 'ENOENT' ? [] : Promise.reject(error))) {
	if (!name.endsWith('.json')) continue;
	const filename = join(directory, name);
	const record = await readJSON(filename);
	if (!validPersistedTerminal(record)) throw new Error(`invalid terminal state: ${name}`);
	records.push({ record, filename });
  }
  const result = [];
  for (const { record, filename } of records) {
	if (!['starting', 'running', 'stopping'].includes(record.status)) {
	  result.push(record);
	  continue;
	}
	const ended = { ...record, status: 'ended', end_reason: 'runtime_lost', ended_at: null, detected_at: new Date().toISOString() };
	await atomicJSON(filename, ended);
	result.push(ended);
  }
  return result;
}

function validPersistedTerminal(record) {
	return record && validID(record.id) && validID(record.operation_id) &&
		Number.isSafeInteger(record.generation) && record.generation === 1 &&
		typeof record.spec_fingerprint === 'string' && /^[a-f0-9]{64}$/.test(record.spec_fingerprint) &&
		['starting', 'running', 'stopping', 'ended'].includes(record.status) &&
		validSize(record.cols, 500) && validSize(record.rows, 200);
}

async function sealExecutionOutput(store, execution, persist, onTruncated) {
  if (execution.output_scope === 'operation' || !['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status)) return;
  try { await store.seal(execution.id, async latest => {
    if (latest > 0 && !execution.output_truncated) onTruncated();
    execution.output_checkpoint = latest;
    execution.latest_cursor = latest;
    // Sealing closes the journal to new writes; it does not discard retained
    // segments. Keep their replay window in the durable execution record until
    // normal quota eviction advances the journal's earliest cursor.
    if (execution.journal) {
      execution.earliest_cursor = execution.journal.earliest;
      execution.latest_cursor = execution.journal.latest;
      execution.output_truncated = execution.journal.truncated;
    } else {
      execution.earliest_cursor = latest + 1;
      execution.output_truncated = latest > 0;
    }
    await persist(execution);
  }, () => { delete execution.journal; }); } catch (error) {
    // A failed physical retirement keeps its charge and fails capture closed.
    // It must not hide the already durable terminal lifecycle outcome.
    if (!store.failure) throw error;
  }
}

async function loadPreviousExecutions(stateDir, journalBytes, outputStore, onTruncated) {
	const directory = join(stateDir, 'executions');
	const result = new Map();
	for (const name of await readdir(directory).catch(error => error.code === 'ENOENT' ? [] : Promise.reject(error))) {
		if (!name.endsWith('.json')) continue;
		const execution = await readJSON(join(directory, name));
		const supervisor = await readJSON(join(stateDir, 'supervisors', `${execution.id}.json`)).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
		const matchingOwner = supervisor?.resource_id === execution.id && supervisor.runtime_incarnation === execution.runtime_incarnation;
		const operationReason = supervisor?.operation_reason || supervisor?.reason;
		if (['dispatching', 'running', 'canceling'].includes(execution.status)) {
			const rootReceipt = matchingOwner && supervisor.root_exited === true && Number.isInteger(supervisor.exit_code) && typeof supervisor.root_ended_at === 'string';
			const drained = matchingOwner && supervisor.status === 'ended';
			if (rootReceipt) {
				execution.exit_code = supervisor.exit_code;
				execution.signal = supervisor.exit_signal || null;
				execution.root_ended_at = supervisor.root_ended_at;
			}
			execution.resource_state = drained ? 'drained' : 'unknown';
			if (!drained && (supervisor?.supervisor_pid > 0 || supervisor?.cgroup)) execution.resource_owner_lost = true;
			if (rootReceipt && execution.process_mode !== 'initializer' && supervisor.reason === 'payload_exited') {
				execution.status = supervisor.exit_code === 0 ? 'succeeded' : 'failed';
				execution.exit_code = supervisor.exit_code;
				execution.signal = supervisor.exit_signal || null;
				execution.reason = supervisor.reason;
				execution.root_ended_at = supervisor.root_ended_at;
				execution.finished_at = supervisor.root_ended_at;
			} else if (rootReceipt && drained && ['execution_cancelled','deadline_exceeded'].includes(operationReason)) {
				execution.status = operationReason === 'deadline_exceeded' || execution.cancel_reason === 'deadline_exceeded' ? 'failed' : 'canceled';
				execution.reason = operationReason === 'deadline_exceeded' ? 'deadline_exceeded' : execution.cancel_reason || 'user_requested';
				execution.exit_code = supervisor.exit_code;
				execution.signal = supervisor.exit_signal || null;
				execution.root_ended_at = supervisor.root_ended_at;
				execution.finished_at = supervisor.ended_at ?? supervisor.root_ended_at;
			} else if (rootReceipt && execution.process_mode === 'initializer' && drained && operationReason === 'payload_exited') {
				execution.status = supervisor.exit_code === 0 ? 'succeeded' : 'failed';
				execution.exit_code = supervisor.exit_code;
				execution.reason = supervisor.reason;
				execution.root_ended_at = supervisor.root_ended_at;
				execution.finished_at = supervisor.ended_at ?? supervisor.root_ended_at;
			} else {
				execution.status = 'lost';
				execution.reason = 'runtime_lost';
				execution.finished_at = null;
				execution.detected_at = new Date().toISOString();
			}
			if (['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status)) {
				if (supervisor?.output_barrier === true && execution.output_complete !== false) {
					execution.output_barrier = true;
					execution.output_complete = true;
				} else {
					execution.output_barrier = Boolean(supervisor?.output_barrier);
					execution.output_complete = true;
					execution.output_incomplete = true;
					execution.output_unavailable = true;
					execution.output_failure = 'runtime_restart_before_output_checkpoint';
				}
			}
			await persistExecution(stateDir, execution);
		} else if (['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status)) {
			let changed = false;
			if (!execution.output_complete) {
				execution.output_complete = true;
				execution.output_incomplete = true;
				execution.output_unavailable = true;
				execution.output_failure ??= 'runtime_restart_before_output_checkpoint';
				changed = true;
			}
			if (execution.resource_state !== 'drained') {
				if (matchingOwner && supervisor.status === 'ended') {
					execution.resource_state = 'drained';
					execution.resource_ended_at = supervisor.ended_at ?? execution.resource_ended_at;
					delete execution.resource_owner_lost;
					changed = true;
				} else if (['active', 'retained', 'stopping', 'unknown'].includes(execution.resource_state) || supervisor?.supervisor_pid > 0 || supervisor?.cgroup) {
					// The new runtime incarnation cannot adopt old numeric PIDs. Preserve
					// the owner as unknown until container cleanup provides a new fence.
					execution.resource_state = 'unknown';
					execution.resource_owner_lost = true;
					changed = true;
				}
			}
			if (changed) await persistExecution(stateDir, execution);
		}
		if (['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status)) {
			if (!Object.hasOwn(execution, 'output_complete')) execution.output_complete = true;
			if (!execution.resource_state) execution.resource_state = 'drained';
		}
    if (execution.output_scope === 'operation') {
      execution.journal = await Journal.open(join(stateDir, 'journals', `${execution.id}.jsonl`), journalBytes);
      execution.journal.latest = Math.max(execution.journal.latest, execution.latest_cursor ?? 0);
      if (execution.journal.chunks.length === 0) execution.journal.earliest = execution.journal.latest + 1;
    } else {
      execution.journal = outputStore.journals.get(execution.id);
      if (!execution.journal && Number.isSafeInteger(execution.output_checkpoint)) {
        execution.latest_cursor = execution.output_checkpoint;
        execution.earliest_cursor = execution.output_checkpoint + 1;
        execution.output_truncated = execution.output_checkpoint > 0;
      } else if (outputStore.failure || (!execution.journal && (execution.latest_cursor ?? 0) > 0)) {
        execution.output_unavailable = true;
        execution.output_failure = outputStore.failure?.code ?? 'output_history_unavailable';
      }
    }
    if (execution.journal) {
      execution.earliest_cursor = execution.journal.earliest;
      execution.latest_cursor = execution.journal.latest;
    }
		if (execution.output_complete && !outputStore.failure) await sealExecutionOutput(outputStore, execution, value => persistExecution(stateDir, value), onTruncated);
		result.set(execution.id, execution);
	}
	return result;
}

async function awaitSupervisorAcceptance(filename, timeout = 5_000, supervisorProcess = null) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const state = await readJSON(filename).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
    if (state && ['running', 'retained', 'stopping', 'ended', 'unknown'].includes(state.status)) return state;
    if (supervisorProcess && (supervisorProcess.exitCode !== null || supervisorProcess.signalCode !== null)) {
      // A fast payload may publish its terminal state immediately before the
      // supervisor exits. Read once more so that a valid durable acceptance
      // wins over process-exit notification; otherwise fail without waiting
      // for the full startup timeout.
      const finalState = await readJSON(filename).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error));
      if (finalState && ['running', 'stopping', 'ended'].includes(finalState.status)) return finalState;
      throw new Error('supervisor exited before durable payload acceptance');
    }
    await new Promise(resolveWait => setTimeout(resolveWait, 10));
  }
  throw new Error('supervisor did not publish durable payload acceptance');
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const agent = await startAgent().catch(error => {
    if (!(error instanceof ToolMountRejected)) throw error;
    console.error(error.message);
    process.exit(error.exitCode);
  });
  const shutdown = async () => { await agent.close({ terminate: true }); process.exit(0); };
  process.once('SIGINT', shutdown); process.once('SIGTERM', shutdown);
}
