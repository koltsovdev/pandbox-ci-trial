import { randomUUID } from 'node:crypto';
import { frameByteLength, MAX_FRAME_BYTES } from './framing.mjs';

// The relay's byte budget, the same on both sides
// (internal/runtime/api_relay.go; a Go test checks they are equal). Each
// admitted request holds its request frame's bytes and a response quota, the
// largest physical response frame (MAX_FRAME_BYTES and its length prefix):
// about 23 small requests or 14 with a 512 KiB body at once. It counts frames,
// not memory use, and never puts that many bytes on the shared transport.
export const API_RELAY_BUDGET_BYTES = 25165824;
export const API_RESPONSE_QUOTA_BYTES = 1048580;
export const API_DEADLINE_MS = 30_000;
// A request with less time left would likely reach the Manager already expired.
export const API_DISPATCH_MARGIN_MS = 1_000;
export const AUTHORITY_CHECK_MS = 250;
// Room for the enclosing logical-channel metadata and framing.
export const FRAME_HEADROOM_BYTES = 2048;
// Manager rejections that this Sandbox reports by name; others are overload.
const MANAGER_REJECTIONS = new Set(['relay_overloaded', 'request_timeout']);
const failure = (reason, outcome) => Object.assign(new Error(reason), { reason, outcome });
const rejection = message => failure(MANAGER_REJECTIONS.has(message.reason) ? message.reason : 'relay_overloaded', 'not_dispatched');
// The relay uses half of the shared writer: the other half stays for control
// and observation, so a burst of relay frames never fills the queue whose
// overflow destroys the shared socket. The frame is counted as it goes on the
// wire, with its logical-channel wrapping.
const writerHasRoom = (client, message) =>
  (client.writer.frameBytes?.(message) ?? frameByteLength(message)) <= Math.floor(client.writer.limitBytes / 2) - client.writer.pendingBytes;
const sendBounded = (client, message) => writerHasRoom(client, message) && client.writer.send(message);

// Only correlation, bounded waits and cancellation live here. Payload HTTP and
// credential handling belong to the socket endpoint and Manager respectively.
export function createAPIRelay({ identity, authorized }) {
  let active = null, sequence = 0;
  const pending = new Map();
  const envelope = (type, id, extra = {}) => ({ type, request_id: id,
    sandbox_id: identity.session_id, runtime_incarnation: identity.incarnation,
    relay_generation: active?.generation, ...extra });
  const detach = client => {
    if (!active || (client && active.client !== client)) return;
    active = null;
    for (const operation of pending.values()) operation.reject(failure('outcome_unknown', 'outcome_unknown'));
    pending.clear();
  };
  const handle = (client, message) => {
    if (message.type === 'api.subscribe') {
      if (!client.logical || !authorized() || message.runtime_incarnation !== identity.incarnation ||
          message.sandbox_id !== identity.session_id || !/^[A-Za-z0-9_.:-]{1,128}$/.test(message.relay_generation))
        throw failure('invalid_relay_identity', 'not_dispatched');
      if (active && active.client !== client && !active.client.writer.closed)
        throw failure('relay_already_connected', 'not_dispatched');
      detach();
      active = { client, generation: message.relay_generation };
      sequence = 0;
      if (!sendBounded(client, envelope('api.ready', message.request_id))) detach(client);
      return;
    }
    if (!active || active.client !== client || message.relay_generation !== active.generation ||
        message.runtime_incarnation !== identity.incarnation || message.sandbox_id !== identity.session_id) return;
    if (message.type !== 'api.response' && message.type !== 'api.rejected') throw failure('invalid_relay_message', 'not_dispatched');
    const operation = pending.get(message.request_id);
    if (!operation) return;
    pending.delete(message.request_id);
    if (message.type === 'api.rejected') operation.reject(rejection(message)); else operation.resolve(message.response);
  };
  const request = async (payload, signal, requestID=randomUUID(), deadline=Date.now()+API_DEADLINE_MS) => {
    if (!active || active.client.writer.closed || !authorized()) throw failure('relay_unavailable', 'not_dispatched');
    if (signal?.aborted) throw failure('request_canceled', 'not_dispatched');
    if (deadline - Date.now() < API_DISPATCH_MARGIN_MS) throw failure('request_timeout', 'not_dispatched');
    const id = requestID, owner = active;
    const message = envelope('api.request', id, { request: payload, sequence: ++sequence, deadline_unix_ms: deadline });
    if (frameByteLength(message) > MAX_FRAME_BYTES - FRAME_HEADROOM_BYTES) throw failure('request_too_large', 'not_dispatched');
    if (!writerHasRoom(owner.client, message)) throw failure('relay_overloaded', 'not_dispatched');
    let timer, cancel;
    try {
      return await new Promise((resolve, reject) => {
        pending.set(id, { resolve, reject });
        const cancelWithReason = reason => {
          if (!pending.delete(id)) return;
          if (active === owner) sendBounded(owner.client, envelope('api.cancel', id));
          reject(failure(reason, 'outcome_unknown'));
        };
        cancel = () => cancelWithReason('outcome_unknown');
        signal?.addEventListener('abort', cancel, { once: true });
        timer = setTimeout(() => cancelWithReason('request_timeout'), Math.max(0, deadline-Date.now()));
        if (!sendBounded(owner.client, message)) {
          pending.delete(id);
          reject(failure('relay_unavailable', 'not_dispatched'));
          detach(owner.client);
        }
      });
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener('abort', cancel);
      pending.delete(id);
    }
  };
  const authorityTimer = setInterval(() => {
    if (active && (!authorized() || active.client.writer.closed)) {
      const client=active.client;
      detach(client);
      // Notify the Manager's lifecycle owner too, so a renewed lease can open
      // a fresh generation instead of retaining a detached logical reader.
      client.writer.close();
    }
  }, AUTHORITY_CHECK_MS);
  authorityTimer.unref();
  return { request, handle, detach, get pending() { return pending.size; },
    close() { clearInterval(authorityTimer); detach(); } };
}
