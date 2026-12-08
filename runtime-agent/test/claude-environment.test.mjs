import test from 'node:test';
import assert from 'node:assert/strict';
import {trustedClaudeEnvironment} from '../src/claude-environment.mjs';

const socket = '/run/pandbox-provider-traces/context/events.sock';
const valid = {model: 'main', window: 1000000};
const cases = [
  ['valid', valid, false], ['absent', undefined, false], ['null', null, true],
  ['negative', {...valid, window: -1}, true], ['noninteger', {...valid, window: 1.5}, true],
  ['UTF-8 model over 128 bytes', {...valid, model: 'é'.repeat(65)}, true],
];

for (const [name, hint, invalid] of cases) for (const withLogger of [false, true]) {
  test(`trusted Claude environment: ${name}, logger ${withLogger}`, () => {
    const warnings = [], audit = [];
    const logger = withLogger ? {warn: (...args) => warnings.push(args)} : undefined;
    const recordAudit = (...args) => { audit.push(args); return new Promise(() => {}); };
    const environment = trustedClaudeEnvironment({execution_id: 'turn', claude_window: hint}, socket, {logger, recordAudit});
    assert.deepEqual(environment, {PANDBOX_CLAUDE_CONTEXT_SOCKET: socket,
      ...(hint === valid ? {PANDBOX_CLAUDE_CONTEXT_WINDOW: JSON.stringify(valid)} : {})});
    assert.deepEqual(warnings, invalid && withLogger ? [['Invalid Claude context window hint ignored', {execution_id: 'turn'}]] : []);
    assert.deepEqual(audit, invalid ? [['claude_context_unavailable', {resource_type: 'execution', resource_id: 'turn',
      reason: 'invalid_window_hint', outcome: 'unavailable'}]] : []);
  });
}

test('trusted Claude environment ignores initializer hints and contains audit rejection', async () => {
  const recordAudit = () => Promise.reject(Error('audit unavailable'));
  assert.deepEqual(trustedClaudeEnvironment({claude_window: valid}, '', {recordAudit}), {});
  assert.deepEqual(trustedClaudeEnvironment({claude_window: null}, socket, {recordAudit}), {PANDBOX_CLAUDE_CONTEXT_SOCKET: socket});
  await new Promise(resolve => setImmediate(resolve));
});
