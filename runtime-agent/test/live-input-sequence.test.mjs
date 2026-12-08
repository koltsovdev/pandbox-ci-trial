import assert from 'node:assert/strict';
import test from 'node:test';
import { newInputSequence, resolveInputSequence } from '../src/live-input-sequence.mjs';

test('a sequence refused for backpressure stays refused for a delayed copy', () => {
	const record = newInputSequence();
	assert.deepEqual(resolveInputSequence(record, 7, 'd7', 'input_backpressure'), { state: 'not_attempted', reason: 'input_backpressure' });
	// The payload reads again; a delayed copy of 7 arrives: still nothing written.
	assert.deepEqual(resolveInputSequence(record, 7, 'd7', ''), { state: 'not_attempted', reason: 'input_backpressure', replayed: true });
	// The same message under a new sequence is written once.
	assert.deepEqual(resolveInputSequence(record, 8, 'd7', ''), { state: 'attempted', reason: '', write: true });
	assert.deepEqual(resolveInputSequence(record, 8, 'd7', ''), { state: 'attempted', reason: '', replayed: true });
	assert.deepEqual(resolveInputSequence(record, 7, 'd7', ''), { state: 'superseded', reason: '' });
});

test('a lower sequence after a higher one is never written', () => {
	const record = newInputSequence();
	assert.equal(resolveInputSequence(record, 8, 'd8', '').write, true);
	assert.deepEqual(resolveInputSequence(record, 7, 'd7', ''), { state: 'superseded', reason: '' });
	assert.deepEqual(resolveInputSequence(record, 7, 'd7', 'input_closed'), { state: 'superseded', reason: '' });
});

test('an attempted sequence answers attempted again, also after stdin closed', () => {
	const record = newInputSequence();
	assert.equal(resolveInputSequence(record, 1, 'd1', '').write, true);
	assert.deepEqual(resolveInputSequence(record, 1, 'd1', 'input_closed'), { state: 'attempted', reason: '', replayed: true });
	assert.deepEqual(resolveInputSequence(record, 1, 'other', ''), { conflict: true });
	// Gaps are allowed; a new sequence on a closed input is refused and fenced.
	assert.deepEqual(resolveInputSequence(record, 5, 'd5', 'input_closed'), { state: 'not_attempted', reason: 'input_closed' });
	assert.deepEqual(resolveInputSequence(record, 5, 'd5', ''), { state: 'not_attempted', reason: 'input_closed', replayed: true });
});
