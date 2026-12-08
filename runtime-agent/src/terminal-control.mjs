export const TERMINAL_CONTROL_POLICY = Object.freeze({
	reconnectGraceMs: 60_000,
	transferTimeoutMs: 60_000,
});

const copy = value => value ? { ...value } : null;

export function initializeTerminalControl(terminal, now = Date.now(), policy = TERMINAL_CONTROL_POLICY) {
	if (terminal.control && Number.isSafeInteger(terminal.control.revision)) return syncLegacy(terminal, terminal.control);
	const epoch = Number.isSafeInteger(terminal.controller_epoch) ? terminal.controller_epoch : 0;
	let owner = null;
	let reservation = null;
	if (terminal.controller_id && terminal.controller_client_id) {
		owner = { attachment_id: terminal.controller_id, client_id: terminal.controller_client_id };
	} else if (terminal.controller_client_id) {
		reservation = {
			client_id: terminal.controller_client_id,
			lost_at_unix_ms: now,
			expires_at_unix_ms: now + policy.reconnectGraceMs,
		};
	}
	return syncLegacy(terminal, { revision: 0, epoch, owner, reservation, pending: null });
}

export function normalizeTerminalControl(terminal, now = Date.now()) {
	const control = terminal.control;
	if (!control?.reservation || control.reservation.expires_at_unix_ms > now) return terminal;
	return withControl(terminal, {
		...control,
		revision: control.revision + 1,
		reservation: null,
	});
}

export function beginTerminalControl(terminal, request, now = Date.now(), policy = TERMINAL_CONTROL_POLICY) {
	terminal = normalizeTerminalControl(terminal, now);
	const control = terminal.control;
	if (request.desired_access === 'observe') return { terminal, outcome: 'observe' };
	if (control.pending) {
		const exact = control.pending.operation_id === request.operation_id &&
			control.pending.attachment_id === request.attachment_id &&
			control.pending.client_id === request.client_id;
		if (exact) return { terminal, outcome: 'pending', reason: 'control_transfer_pending' };
		if (request.desired_access !== 'takeover') return { terminal, outcome: 'busy', reason: 'control_transfer_pending' };
	}
	if (request.desired_access === 'takeover') {
		if (request.expected_controller_epoch !== control.epoch) return { terminal, outcome: 'conflict', reason: 'stale_controller' };
	} else {
		const heldByOther = control.owner && control.owner.client_id !== request.client_id;
		const reservedForOther = control.reservation && control.reservation.client_id !== request.client_id;
		if (heldByOther || reservedForOther) return { terminal, outcome: 'busy', reason: heldByOther ? 'controller_held' : 'controller_reconnecting' };
	}
	if (Number.isFinite(request.transfer_expires_at_unix_ms) && request.transfer_expires_at_unix_ms <= now) {
		return { terminal, outcome: 'expired', reason: 'control_transfer_expired' };
	}
	const pending = {
		operation_id: request.operation_id,
		attachment_id: request.attachment_id,
		client_id: request.client_id,
		desired_access: request.desired_access,
		expected_controller_epoch: request.expected_controller_epoch,
		started_at_unix_ms: Number.isFinite(request.transfer_started_at_unix_ms) ? request.transfer_started_at_unix_ms : now,
		expires_at_unix_ms: Number.isFinite(request.transfer_expires_at_unix_ms) ? request.transfer_expires_at_unix_ms : now + policy.transferTimeoutMs,
	};
	return {
		terminal: withControl(terminal, { ...control, revision: control.revision + 1, pending }),
		outcome: 'pending',
	};
}

export function completeTerminalControl(terminal, request, now = Date.now()) {
	terminal = normalizeTerminalControl(terminal, now);
	const control = terminal.control;
	const pending = control.pending;
	if (!pending || pending.expires_at_unix_ms <= now || pending.operation_id !== request.operation_id ||
		pending.attachment_id !== request.attachment_id || pending.client_id !== request.client_id) {
		return { terminal, outcome: 'stale' };
	}
	const next = {
		...control,
		revision: control.revision + 1,
		epoch: control.epoch + 1,
		owner: { attachment_id: request.attachment_id, client_id: request.client_id },
		reservation: null,
		pending: null,
	};
	return { terminal: withControl(terminal, next), outcome: 'granted' };
}

export function detachTerminalControl(terminal, attachmentID, now = Date.now(), policy = TERMINAL_CONTROL_POLICY) {
	terminal = normalizeTerminalControl(terminal, now);
	const control = terminal.control;
	let changed = false;
	let owner = copy(control.owner);
	let reservation = copy(control.reservation);
	let pending = copy(control.pending);
	let epoch = control.epoch;
	if (pending?.attachment_id === attachmentID) {
		pending = null;
		changed = true;
	}
	if (owner?.attachment_id === attachmentID) {
		reservation = {
			client_id: owner.client_id,
			lost_at_unix_ms: now,
			expires_at_unix_ms: now + policy.reconnectGraceMs,
		};
		owner = null;
		epoch++;
		changed = true;
	}
	if (!changed) return terminal;
	return withControl(terminal, { ...control, revision: control.revision + 1, epoch, owner, reservation, pending });
}

export function expireTerminalControl(terminal, now = Date.now()) {
	terminal = normalizeTerminalControl(terminal, now);
	const control = terminal.control;
	if (!control.pending || control.pending.expires_at_unix_ms > now) return terminal;
	return withControl(terminal, { ...control, revision: control.revision + 1, pending: null });
}

export function terminalControlDeadline(terminal) {
	const values = [terminal.control?.reservation?.expires_at_unix_ms, terminal.control?.pending?.expires_at_unix_ms]
		.filter(Number.isFinite);
	return values.length ? Math.min(...values) : 0;
}

export function terminalControlView(terminal, client = {}, now = Date.now()) {
	const control = terminal.control;
	const state = control.owner ? 'held' : control.reservation ? 'reconnecting' : control.pending ? 'acquiring' : 'free';
	const relation = control.owner
		? (control.owner.client_id === client.clientID ? 'self' : 'other')
		: control.reservation
			? (control.reservation.client_id === client.clientID ? 'self' : 'other')
			: 'none';
	const pending = control.pending ? {
		outcome: control.pending.client_id === client.clientID ? 'pending' : 'busy',
		reason: 'control_transfer_pending',
	} : undefined;
	return {
		state,
		owner_relation: relation,
		control_revision: control.revision,
		controller_epoch: control.epoch,
		...(pending ? { pending } : {}),
		...(control.reservation ? { reconnect_expires_in_ms: Math.max(0, control.reservation.expires_at_unix_ms - now) } : {}),
		grant: Boolean(control.owner && control.owner.attachment_id === client.attachmentID && control.owner.client_id === client.clientID),
	};
}

function withControl(terminal, control) {
	return syncLegacy({ ...terminal }, control);
}

function syncLegacy(terminal, control) {
	terminal.control = control;
	terminal.controller_id = control.owner?.attachment_id ?? '';
	terminal.controller_client_id = control.owner?.client_id ?? control.reservation?.client_id ?? '';
	terminal.controller_epoch = control.epoch;
	delete terminal.pending_controller_id;
	delete terminal.pending_controller_intent_epoch;
	return terminal;
}
