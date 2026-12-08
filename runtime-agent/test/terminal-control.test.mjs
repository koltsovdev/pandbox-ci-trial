import test from 'node:test';
import assert from 'node:assert/strict';
import {
	beginTerminalControl, completeTerminalControl, detachTerminalControl,
	expireTerminalControl, initializeTerminalControl, terminalControlDeadline,
	terminalControlView,
} from '../src/terminal-control.mjs';

const policy = { reconnectGraceMs: 60, transferTimeoutMs: 60 };
const request = (overrides = {}) => ({ operation_id: 'operation-a', attachment_id: 'attachment-a', client_id: 'client-a', desired_access: 'acquire_or_resume', expected_controller_epoch: 0, ...overrides });
const fresh = () => initializeTerminalControl({ controller_id: '', controller_epoch: 0 }, 0, policy);

test('control policy distinguishes observe, free acquire, resume, and held competitors', () => {
	let terminal = fresh();
	assert.equal(beginTerminalControl(terminal, request({ desired_access: 'observe' }), 0, policy).outcome, 'observe');
	let result = beginTerminalControl(terminal, request(), 0, policy);
	assert.equal(terminalControlView(result.terminal, { clientID: 'client-b' }, 0).state, 'acquiring');
	assert.equal(beginTerminalControl(result.terminal, request({ operation_id: 'operation-b', attachment_id: 'attachment-b', client_id: 'client-b' }), 0, policy).outcome, 'busy');
	result = completeTerminalControl(result.terminal, request(), 1); terminal = result.terminal;
	assert.equal(terminalControlView(terminal, { clientID: 'client-a', attachmentID: 'attachment-a' }, 1).grant, true);
	assert.equal(beginTerminalControl(terminal, request({ operation_id: 'operation-b', attachment_id: 'attachment-b', client_id: 'client-b', expected_controller_epoch: 1 }), 2, policy).outcome, 'busy');
	terminal = detachTerminalControl(terminal, 'attachment-a', 3, policy);
	assert.equal(terminalControlView(terminal, { clientID: 'client-a' }, 3).state, 'reconnecting');
	assert.equal(beginTerminalControl(terminal, request({ operation_id: 'resume', attachment_id: 'attachment-new', expected_controller_epoch: 2 }), 4, policy).outcome, 'pending');
});

test('reservation and pending deadlines are bounded and do not revive stale work', () => {
	let terminal = beginTerminalControl(fresh(), request(), 0, policy).terminal;
	terminal = completeTerminalControl(terminal, request(), 1).terminal;
	terminal = detachTerminalControl(terminal, 'attachment-a', 10, policy);
	assert.equal(terminalControlDeadline(terminal), 70);
	const resume = request({ operation_id: 'resume', attachment_id: 'attachment-resume', expected_controller_epoch: 2 });
	terminal = beginTerminalControl(terminal, resume, 69, policy).terminal;
	assert.equal(terminalControlDeadline(terminal), 70);
	terminal = expireTerminalControl(terminal, 70);
	assert.equal(terminalControlView(terminal, { clientID: 'client-a' }, 70).state, 'acquiring');
	terminal = expireTerminalControl(terminal, 129);
	assert.equal(terminalControlView(terminal, {}, 129).state, 'free');
	assert.equal(completeTerminalControl(terminal, resume, 130).outcome, 'stale');
});

test('late detach and completion cannot revoke a replacement or takeover', () => {
	let terminal = beginTerminalControl(fresh(), request(), 0, policy).terminal;
	terminal = completeTerminalControl(terminal, request(), 1).terminal;
	const takeover = request({ operation_id: 'takeover', attachment_id: 'attachment-b', client_id: 'client-b', desired_access: 'takeover', expected_controller_epoch: 1 });
	terminal = beginTerminalControl(terminal, takeover, 2, policy).terminal;
	terminal = completeTerminalControl(terminal, takeover, 3).terminal;
	terminal = detachTerminalControl(terminal, 'attachment-a', 4, policy);
	assert.equal(terminalControlView(terminal, { clientID: 'client-b', attachmentID: 'attachment-b' }, 4).grant, true);
	assert.equal(completeTerminalControl(terminal, request(), 5).outcome, 'stale');
});

test('explicit takeover supersedes an older pending transfer but preserves epoch fencing', () => {
	let terminal = beginTerminalControl(fresh(), request(), 0, policy).terminal;
	const takeover = request({ operation_id: 'takeover', attachment_id: 'attachment-b', client_id: 'client-b', desired_access: 'takeover' });
	const begun = beginTerminalControl(terminal, takeover, 1, policy);
	assert.equal(begun.outcome, 'pending');
	terminal = completeTerminalControl(begun.terminal, takeover, 2).terminal;
	assert.equal(completeTerminalControl(terminal, request(), 3).outcome, 'stale');
	assert.equal(terminalControlView(terminal, { clientID: 'client-b', attachmentID: 'attachment-b' }, 3).grant, true);
	assert.equal(beginTerminalControl(terminal, { ...takeover, operation_id: 'stale', expected_controller_epoch: 0 }, 4, policy).outcome, 'conflict');
});

test('same client attachments serialize and only the prepared identity completes', () => {
	let terminal = fresh(); const first = request(); const second = request({ operation_id: 'operation-b', attachment_id: 'attachment-b' });
	terminal = beginTerminalControl(terminal, first, 0, policy).terminal;
	assert.equal(beginTerminalControl(terminal, second, 1, policy).outcome, 'busy');
	assert.equal(completeTerminalControl(terminal, second, 2).outcome, 'stale');
	assert.equal(completeTerminalControl(terminal, first, 2).outcome, 'granted');
});

test('legacy controller fields migrate to a finite reservation', () => {
	const terminal = initializeTerminalControl({ controller_id: '', controller_client_id: 'old-browser', controller_epoch: 7 }, 100, policy);
	assert.equal(terminalControlView(terminal, { clientID: 'new-browser' }, 100).state, 'reconnecting');
	const expired = expireTerminalControl(terminal, 160);
	assert.equal(terminalControlView(expired, { clientID: 'new-browser' }, 160).state, 'free');
});

test('an exact pending takeover retry preserves its first deadline', () => {
	const initial = initializeTerminalControl({ controller_id: 'old-attachment', controller_client_id: 'old-browser', controller_epoch: 4 }, 1_000);
	const takeover = { operation_id: 'takeover', attachment_id: 'new-attachment', client_id: 'new-browser', desired_access: 'takeover', expected_controller_epoch: 4 };
	const first = beginTerminalControl(initial, takeover, 1_000).terminal;
	const retry = beginTerminalControl(first, takeover, 31_000).terminal;
	assert.equal(retry.control.pending.expires_at_unix_ms, first.control.pending.expires_at_unix_ms);
});

test('a read projection never fabricates an uncommitted expiry', () => {
	const terminal = initializeTerminalControl({ controller_epoch: 2 }, 1_000);
	terminal.control.reservation = { client_id: 'browser-a', lost_at_unix_ms: 1_000, expires_at_unix_ms: 2_000 };
	const before = structuredClone(terminal.control);
	const view = terminalControlView(terminal, { clientID: 'browser-b' }, 3_000);
	assert.equal(view.state, 'reconnecting');
	assert.deepEqual(terminal.control, before);
});
