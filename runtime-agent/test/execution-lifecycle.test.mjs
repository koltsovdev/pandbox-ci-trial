import assert from 'node:assert/strict';
import test from 'node:test';
import { confirmExecutionResourceDrain, createExecutionLifecycle, managerCancelReason } from '../src/execution-lifecycle.mjs';
import { createHash } from 'node:crypto';

const receipt = overrides => ({
  resource_id: 'turn', runtime_incarnation: 'runtime', status: 'retained',
  root_exited: true, exit_code: 0, reason: 'payload_exited',
  started_at: '2026-10-13T00:00:00Z', root_ended_at: '2026-10-13T00:00:01Z',
  ...overrides,
});
function harness(overrides = {}) {
  const execution = { id: 'turn', runtime_incarnation: 'runtime', status: 'running',
    process_mode: 'execution', resource_state: 'active', output_complete: false, latest_cursor: 0 };
  const publications = [], audits = [];
  let durable;
  const owner = createExecutionLifecycle({
    execution,
    persist: async candidate => { await overrides.persist?.(candidate); durable = { ...candidate }; },
    publish: () => publications.push({ ...execution }),
    seal: overrides.seal ?? (async () => {}),
    audit: async (status, reason) => audits.push({ status, reason }),
    scheduleBarrier: () => {},
    confirmResourceDrain: overrides.confirmResourceDrain,
  });
  return { owner, execution, publications, audits, durable: () => durable };
}

test('failed terminal fsync keeps admission active and retries the same root receipt', async () => {
  let reject = true;
  const h = harness({ persist: async candidate => {
    if (candidate.status === 'succeeded' && reject) throw new Error('disk unavailable');
  } });
  await assert.rejects(h.owner.applyState(receipt()), /disk unavailable/);
  assert.equal(h.execution.status, 'running');
  assert.equal(h.owner.rootObserved, false);
  assert.equal(h.publications.length, 0);
  reject = false;
  await h.owner.applyState(receipt());
  assert.equal(h.execution.status, 'succeeded');
  assert.equal(h.durable().finished_at, receipt().root_ended_at);
  assert.equal(h.execution.resource_state, 'retained');
  assert.equal(h.audits.length, 1);
});

test('failed supervisor root write is diagnostic evidence, never an acknowledged command outcome', async () => {
  const h = harness();
  await h.owner.applyNotification({ type: 'root_result_persist_failed', state: receipt(), error: 'state_write_failed' });
  assert.equal(h.execution.status, 'running');
  assert.equal(h.owner.rootObserved, false);
  assert.equal(h.publications.length, 0);
  await h.owner.applyNotification({ type: 'root_completed', state: receipt() });
  assert.equal(h.execution.status, 'succeeded');
});

test('failed output checkpoint stays incomplete until retry commits the finite cursor', async () => {
  let reject = true;
  const h = harness({ persist: async candidate => {
    if (candidate.output_complete && reject) throw new Error('checkpoint unavailable');
  } });
  h.execution.journal = { earliest: 1, latest: 12, truncated: false };
  await h.owner.applyState(receipt({ output_barrier: true }));
  await assert.rejects(h.owner.commitOutput(), /checkpoint unavailable/);
  assert.equal(h.execution.status, 'succeeded');
  assert.equal(h.execution.output_complete, false);
  assert.equal(h.owner.outputBarrierCommitted, false);
  reject = false;
  await h.owner.commitOutput();
  assert.equal(h.durable().latest_cursor, 12);
  assert.equal(h.execution.output_complete, true);
  assert.equal(h.execution.output_incomplete, false);
});

test('later group drain and overlapping stale observations preserve the root outcome and time', async () => {
  const h = harness();
  await h.owner.applyState(receipt({ exit_code: 37 }));
  await h.owner.applyState(receipt({ status: 'ended', ended_at: '2026-10-13T02:00:00Z' }));
  await h.owner.applyState(receipt());
  assert.equal(h.execution.status, 'failed');
  assert.equal(h.execution.exit_code, 37);
  assert.equal(h.execution.finished_at, receipt().root_ended_at);
  assert.equal(h.execution.resource_state, 'drained');
  assert.equal(h.audits.length, 1);
});

test('cancellation requires confirmed group drain and a natural result stays immutable', async () => {
  const h = harness();
  await h.owner.applyState(receipt({ reason: 'execution_cancelled', exit_code: 143, status: 'stopping' }));
  assert.equal(h.execution.status, 'canceling');
  assert.equal(h.execution.finished_at, undefined);
  await h.owner.applyState(receipt({ reason: 'execution_cancelled', exit_code: 143, status: 'ended', ended_at: receipt().root_ended_at }));
  assert.equal(h.execution.status, 'canceled');
  assert.equal(h.execution.reason, 'user_requested');
  const natural = harness();
  await natural.owner.applyState(receipt());
  await natural.owner.applyState(receipt({ reason: 'execution_cancelled', exit_code: 143, status: 'ended' }));
  assert.equal(natural.execution.status, 'succeeded');
  assert.equal(natural.execution.exit_code, 0);
});

test('initializer cannot become ready while required descendants remain active', async () => {
  const h = harness();
  h.execution.process_mode = 'initializer';
  await h.owner.applyState(receipt());
  assert.equal(h.execution.status, 'running');
  await h.owner.applyState(receipt({ status: 'ended', ended_at: receipt().root_ended_at }));
  assert.equal(h.execution.status, 'succeeded');
});

test('supervisor exit recovers an available output receipt and preserves unknown resource ownership', async () => {
  const h = harness();
  await h.owner.childExited(receipt({ output_barrier: true }));
  assert.equal(h.execution.status, 'succeeded');
  assert.equal(h.execution.output_complete, true);
  assert.equal(h.execution.output_incomplete, false);
  assert.equal(h.execution.resource_owner_lost, true);
  assert.equal(h.execution.resource_state, 'unknown');
});

test('missing output receipt reports incomplete delivery without inventing a root result', async () => {
  const h = harness();
  await h.owner.childExited(null);
  assert.equal(h.execution.status, 'lost');
  assert.equal(h.execution.exit_code, undefined);
  assert.equal(h.execution.output_incomplete, true);
  assert.equal(h.execution.output_failure, 'output_barrier_missing');
});

test('confirmed kernel cleanup does not invent an uncommitted root outcome', async () => {
  const h = harness({ confirmResourceDrain: async () => true });
  h.execution.process_mode = 'initializer';
  h.execution.resource_owner_lost = true;
  await h.owner.childExited(receipt({ root_exited: false, status: 'running', exit_code: undefined }));
  assert.equal(h.execution.status, 'lost');
  assert.equal(h.execution.exit_code, undefined);
  assert.equal(h.execution.resource_state, 'drained');
  assert.equal(h.execution.resource_owner_lost, undefined);
  assert.equal(h.durable().resource_state, 'drained');
  assert.equal(h.publications.at(-1).resource_owner_lost, false);
});

test('kernel drain observation fences identity, hierarchy and unknown reads', async () => {
  const execution = { id: 'turn', runtime_incarnation: 'runtime', process_mode: 'initializer' };
  const digest = createHash('sha256').update('initializer\0turn').digest('hex').slice(0, 32);
  const state = receipt({ mode: 'initializer', cgroup: '/workloads/pandbox-initializer-'+digest });
  const observe = {
    statfs: async () => ({ type: 0x63677270 }),
    readFile: async path => path.endsWith('cgroup.events') ? 'populated 0\nfrozen 0\n' : '',
  };
  assert.equal(await confirmExecutionResourceDrain(execution, state, observe), true);
  assert.equal(await confirmExecutionResourceDrain(execution, { ...state, runtime_incarnation: 'other' }, observe), false);
  assert.equal(await confirmExecutionResourceDrain(execution, { ...state, cgroup: '/neighbor' }, observe), false);
  assert.equal(await confirmExecutionResourceDrain(execution, { ...state, cgroup: '/pandbox-initializer-'+digest }, observe), false);
  assert.equal(await confirmExecutionResourceDrain(execution, state, { ...observe, statfs: async () => ({ type: 0 }) }), false);
  const unavailable = code => ({ ...observe, readFile: async path => {
    if (path.endsWith('cgroup.events')) throw Object.assign(new Error('unavailable'), { code });
    return '';
  } });
  assert.equal(await confirmExecutionResourceDrain(execution, state, unavailable('ENOENT')), true);
  assert.equal(await confirmExecutionResourceDrain(execution, state, unavailable('EACCES')), false);
  assert.equal(await confirmExecutionResourceDrain(execution, state, { ...observe, readFile: async () => { throw Object.assign(new Error('hierarchy missing'), { code: 'ENOENT' }); } }), false);
});

test('other runtime incarnation cannot supply completion or cleanup evidence', async () => {
  const h = harness();
  await h.owner.applyState(receipt({ runtime_incarnation: 'stale', status: 'ended', output_barrier: true }));
  assert.equal(h.execution.status, 'running');
  assert.equal(h.execution.resource_state, 'active');
  assert.equal(h.publications.length, 0);
});

test('initializer cancellation after root success waits for drain and cannot project Ready', async () => {
  const h = harness();
  h.execution.process_mode = 'initializer';
  h.execution.cancel_reason = 'deadline_exceeded';
  await h.owner.applyState(receipt());
  assert.equal(h.execution.status, 'running');
  await h.owner.applyState(receipt({ status: 'stopping', operation_reason: 'execution_cancelled' }));
  assert.equal(h.execution.status, 'canceling');
  assert.equal(h.execution.exit_code, 0);
  const groupEnded = '2026-10-13T00:00:05Z';
  await h.owner.applyState(receipt({ status: 'ended', ended_at: groupEnded, operation_reason: 'execution_cancelled' }));
  assert.equal(h.execution.status, 'failed');
  assert.equal(h.execution.reason, 'deadline_exceeded');
  assert.equal(h.execution.exit_code, 0);
  assert.equal(h.execution.root_ended_at, receipt().root_ended_at);
  assert.equal(h.execution.finished_at, groupEnded);
});

test('supervisor deadline and unconfirmed stop are observations until real root and drain receipts', async () => {
 const execution={id:'execution',runtime_incarnation:'incarnation',status:'running',resource_state:'active'};
 const lifecycle=createExecutionLifecycle({execution,persist:async()=>{},publish:()=>{},seal:async()=>{},audit:async()=>{},scheduleBarrier:()=>{}});
 const base={resource_id:execution.id,runtime_incarnation:execution.runtime_incarnation,status:'stopping',operation_reason:'deadline_exceeded',cleanup_reason:'termination_unconfirmed',stop_requested_at:new Date().toISOString()};
 await lifecycle.applyState(base);
 assert.equal(execution.status,'canceling');assert.equal(execution.diagnostic_observation.observation_state,'termination_unconfirmed');assert.equal(execution.finished_at,undefined);
 await lifecycle.applyState({...base,root_exited:true,reason:'deadline_exceeded',root_ended_at:new Date().toISOString(),exit_code:137});
 assert.equal(execution.status,'canceling');
 await lifecycle.applyState({...base,status:'ended',root_exited:true,reason:'deadline_exceeded',root_ended_at:new Date().toISOString(),ended_at:new Date().toISOString(),exit_code:137});
 assert.equal(execution.status,'failed');assert.equal(execution.reason,'deadline_exceeded');assert.equal(execution.resource_state,'drained');
 await lifecycle.applyState({...base,status:'retained',root_exited:true,reason:'payload_exited',exit_code:0});
 assert.equal(execution.status,'failed','late success overwrote the trusted stop result');
});

test('first committed receipt after deadline keeps root result separate from the failed logical execution',async()=>{
 const h=harness();
 await h.owner.applyState(receipt({status:'stopping',operation_reason:'deadline_exceeded',stop_requested_at:'2026-10-13T00:00:02Z'}));
 assert.equal(h.execution.status,'canceling');assert.equal(h.execution.exit_code,0);
 await h.owner.applyState(receipt({status:'ended',operation_reason:'deadline_exceeded',ended_at:'2026-10-13T00:00:03Z'}));
 assert.equal(h.execution.status,'failed');assert.equal(h.execution.reason,'deadline_exceeded');assert.equal(h.execution.exit_code,0);
});

test('a canceled execution ends with the cause the manager gave', async () => {
  for (const [cause, expected] of [['pair_idle', 'pair_idle'], ['user_requested', 'user_requested'], [undefined, 'user_requested']]) {
    const h = harness();
    if (cause) h.execution.cancel_reason = cause;
    h.execution.cancel_requested_at = '2026-10-13T00:00:00Z';
    await h.owner.applyState(receipt({ status: 'stopping', operation_reason: 'execution_cancelled', exit_code: 143 }));
    await h.owner.applyState(receipt({ status: 'ended', ended_at: '2026-10-13T00:00:02Z', operation_reason: 'execution_cancelled', exit_code: 143 }));
    assert.equal(h.execution.status, 'canceled');
    assert.equal(h.execution.reason, expected);
  }
  assert.equal(managerCancelReason('pair_idle'), 'pair_idle');
  assert.equal(managerCancelReason('deadline_exceeded'), 'user_requested', 'only manager causes are accepted');
  assert.equal(managerCancelReason(undefined), 'user_requested');
});
