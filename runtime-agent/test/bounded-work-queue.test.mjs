import test from 'node:test';
import assert from 'node:assert/strict';
import { BoundedWorkQueue } from '../src/bounded-work-queue.mjs';

test('bounded work queue pauses at its byte limit and resumes below the low watermark', async () => {
  const transitions = [];
  let release;
  const blocked = new Promise(resolve => { release = resolve; });
  const queue = new BoundedWorkQueue({
    highBytes: 10,
    lowBytes: 4,
    highItems: 10,
    pause: () => transitions.push('pause'),
    resume: () => transitions.push('resume'),
  });

  const first = queue.add(6, () => blocked);
  const second = queue.add(4, async () => {});
  assert.equal(first.accepting, true);
  assert.equal(second.accepting, false);
  assert.equal(queue.pendingBytes, 10);
  assert.deepEqual(transitions, ['pause']);

  release();
  await Promise.all([first.promise, second.promise]);
  assert.equal(queue.pendingBytes, 0);
  assert.equal(queue.pendingItems, 0);
  assert.deepEqual(transitions, ['pause', 'resume']);
});

test('bounded work queue also bounds many small retained closures', async () => {
  let release;
  const blocked = new Promise(resolve => { release = resolve; });
  const queue = new BoundedWorkQueue({ highBytes: 1024, highItems: 2 });
  queue.add(1, () => blocked);
  const second = queue.add(1, async () => {});
  assert.equal(second.accepting, false);
  release();
  await queue.onIdle();
});

test('bounded queue reports retained bytes without letting observer failures break flow control', async () => {
  const states = [];
  const observed = [];
  const queue = new BoundedWorkQueue({
    highBytes: 4,
    onState: state => { states.push(state); if (states.length === 1) throw new Error('observer failed'); },
    onError: error => observed.push(error.message),
  });
  await queue.add(4, async () => {}).promise;
  assert.equal(states[0].pendingBytes, 4);
  assert.equal(states.at(-1).pendingBytes, 0);
  assert.deepEqual(observed, ['observer failed']);
});

test('barrier completes after already accepted work while later work remains busy', async () => {
  let releaseFirst;
  let releaseLater;
  const firstBlocked = new Promise(resolve => { releaseFirst = resolve; });
  const laterBlocked = new Promise(resolve => { releaseLater = resolve; });
  const queue = new BoundedWorkQueue({ highBytes: 1024 });
  queue.add(1, () => firstBlocked);
  const barrier = queue.barrier();
  queue.add(1, () => laterBlocked);
  releaseFirst();
  await barrier;
  assert.equal(queue.pendingItems, 1);
  releaseLater();
  await queue.onIdle();
});
