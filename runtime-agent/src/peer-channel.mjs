import net from 'node:net';
import { mkdir, chmod, rm } from 'node:fs/promises';
import { dirname, join } from 'node:path';

// Pair mode: one channel per live agent process. The key is chosen by the
// Manager for one process generation; the socket disappears with the process,
// so a message from an older process can never reach V1 under a newer key.
export const PEER_CHANNEL_DIRECTORY = '/run/pandbox-provider-traces';
export const PEER_KEY_PATTERN = /^[a-f0-9]{32}$/;
// Transport bound, deliberately above V1's configurable character limit so V1
// can refuse an oversized message with its own explicit reason.
export const PEER_MAX_REQUEST_BYTES = 96 * 1024;
const MAX_CONNECTIONS = 4;
// Rejected connections are closed at once; this bounds the descriptors a
// flood of connections can hold before that happens.
const MAX_SOCKETS = 32;
const RECEIVE_TIMEOUT_MS = 5_000;
// A connection never outlives V1's answer window; a client that does not
// read or close cannot hold a slot.
const CONNECTION_LIFETIME_MS = 40_000;
const activeKeys = new Set();

export function peerSocketPath(key, directory = PEER_CHANNEL_DIRECTORY) {
  if (!PEER_KEY_PATTERN.test(key ?? '')) throw new Error('peer channel key is invalid');
  return join(directory, `peer-${key}`, 'peer.sock');
}

// The messenger between sandboxes uses the same channel with
// request kinds of its own, never the pair's `send`: a Manager that does not
// know them cannot take one for a send_to_peer.
export const SANDBOX_LIST = 'sandbox.list';
export const SANDBOX_SEND = 'sandbox.send';
export const CHAT_FILE_REQUEST = 'chat.file.request';
// The question tools. V1 defines their fields and checks the arguments,
// so the channel carries them as they are.
export const USER_QUESTION_ASK = 'user.question.ask';
export const USER_QUESTION_CLOSE = 'user.question.close';
export const USER_MERGE_REQUEST = 'user.merge.request';
export const USER_REQUESTS = Object.freeze([USER_QUESTION_ASK, USER_QUESTION_CLOSE, USER_MERGE_REQUEST]);
const MAX_CHAT_FILE_PATH_BYTES = 4096;

export function validChatFilePath(value) {
  return typeof value === 'string' && Buffer.byteLength(value) <= MAX_CHAT_FILE_PATH_BYTES &&
    !/[\\\x00-\x1f\x7f-\x9f]/u.test(value) && !/^[a-z]:/iu.test(value) &&
    value.split('/').every(part => part !== '' && part !== '.' && part !== '..');
}

// A list reply is structured and bounded: at most this many sandboxes, each
// field cut like every reply string.
export const PEER_MAX_SANDBOXES = 100;
const SANDBOX_FIELDS = ['sandbox', 'agent', 'cli_version', 'model', 'repository', 'activity'];
const SANDBOX_FIELD_CHARS = 200;
const REPLY_CHARS = 8192;
const LIST_REPLY_CHARS = 256 * 1024;

// parseRequest returns what accept gets for a well-formed request: {text}
// for the pair's send (unchanged), {kind, ...} for a messenger request.
function parseRequest(request) {
  if (!request || typeof request !== 'object' || Array.isArray(request)) return null;
  const only = names => Object.keys(request).every(name => names.includes(name));
  if (request.type === 'send') return typeof request.text === 'string' && only(['type', 'key', 'text']) ? { text: request.text } : null;
  if (request.type === SANDBOX_LIST) return only(['type', 'key']) ? { kind: SANDBOX_LIST } : null;
  if (request.type === SANDBOX_SEND) {
    return typeof request.text === 'string' && typeof request.sandbox === 'string' && only(['type', 'key', 'sandbox', 'text'])
      ? { kind: SANDBOX_SEND, sandbox: request.sandbox, text: request.text } : null;
  }
  if (request.type === CHAT_FILE_REQUEST) {
    return validChatFilePath(request.path) && only(['type', 'key', 'path'])
      ? { kind: CHAT_FILE_REQUEST, path: request.path } : null;
  }
  if (USER_REQUESTS.includes(request.type)) {
    const args = request.arguments;
    return args && typeof args === 'object' && !Array.isArray(args) && only(['type', 'key', 'arguments'])
      ? { kind: request.type, arguments: args } : null;
  }
  return null;
}

// accept(request) resolves to {ok, message_id?, code?, message?, sandboxes?}.
// A connection carries exactly one request and one newline-terminated JSON
// reply.
export async function openPeerChannel(path, key, accept) {
  const requestLimit = PEER_MAX_REQUEST_BYTES;
  // One live channel per key: a second start with the same key must neither
  // share nor delete the first channel.
  if (activeKeys.has(key)) throw Object.assign(new Error('peer channel key is already in use'), { code: 'EADDRINUSE' });
  activeKeys.add(key);
  try {
    // Nothing else owns this key, so an existing directory is stale.
    await rm(dirname(path), { recursive: true, force: true });
    await mkdir(dirname(path), { recursive: true, mode: 0o755 });
  } catch (error) { activeKeys.delete(key); throw error; }
  const connections = new Set();
  const server = net.createServer(socket => {
    socket.on('error', () => {});
    const lifetime = setTimeout(() => socket.destroy(), CONNECTION_LIFETIME_MS);
    lifetime.unref();
    socket.on('close', () => { clearTimeout(lifetime); connections.delete(socket); });
    if (connections.size >= MAX_CONNECTIONS) { respond(socket, { ok: false, code: 'peer_busy', message: 'Too many concurrent send_to_peer calls; retry after the current call returns.' }); return; }
    connections.add(socket);
    const receive = setTimeout(() => socket.destroy(), RECEIVE_TIMEOUT_MS);
    let pending = Buffer.alloc(0);
    socket.on('data', chunk => {
      pending = Buffer.concat([pending, chunk]);
      const end = pending.indexOf(0x0a);
      if (end < 0 && pending.length <= requestLimit) return;
      clearTimeout(receive);
      socket.pause();
      socket.removeAllListeners('data');
      if (end < 0 || end > requestLimit) {
        respond(socket, { ok: false, code: 'message_too_large', message: 'The message exceeds the pair transport limit.' });
        return;
      }
      let request;
      try { request = JSON.parse(pending.subarray(0, end).toString('utf8')); } catch { request = null; }
      const parsed = parseRequest(request);
      if (!parsed) {
        respond(socket, { ok: false, code: 'invalid_request', message: 'The send_to_peer request is malformed.' });
        return;
      }
      // No substitution: an unknown or stale key is a refusal, never an
      // anonymous delivery.
      if (request.key !== key) {
        respond(socket, { ok: false, code: 'stale_process', message: 'This agent process is no longer the current pair process.' });
        return;
      }
      Promise.resolve()
        .then(() => accept(parsed))
        .then(result => respond(socket, result), () => respond(socket, { ok: false, code: 'peer_unavailable', message: 'V1 could not accept the message.' }));
    });
  });
  server.maxConnections = MAX_SOCKETS;
  try {
    await new Promise((resolve, reject) => { server.once('error', reject); server.listen(path, resolve); });
    // The payload user owns the MCP server process; the random per-generation
    // directory is the capability, not file permissions.
    await chmod(path, 0o666);
  } catch (error) {
    for (const socket of connections) socket.destroy();
    if (server.listening) await new Promise(resolve => server.close(resolve));
    await rm(dirname(path), { recursive: true, force: true }).catch(() => {});
    activeKeys.delete(key);
    throw error;
  }
  server.unref();
  return async () => {
    for (const socket of connections) socket.destroy();
    await new Promise(resolve => server.close(resolve));
    await rm(dirname(path), { recursive: true, force: true });
    activeKeys.delete(key);
  };
}

// One reply line, then the connection is gone even if the client never
// reads or closes.
function respond(socket, result) {
  if (socket.destroyed) return;
  socket.end(reply(result), () => socket.destroy());
  setTimeout(() => socket.destroy(), 1_000).unref();
}

function reply(result) {
  const safe = { ok: result?.ok === true };
  for (const name of ['message_id', 'code', 'message']) if (typeof result?.[name] === 'string') safe[name] = result[name].slice(0, 2000);
  if (Array.isArray(result?.sandboxes)) safe.sandboxes = boundedSandboxes(result.sandboxes);
  return JSON.stringify(safe) + '\n';
}

// boundedSandboxes keeps the known string fields of at most
// PEER_MAX_SANDBOXES entries; anything else V1 sent is dropped.
export function boundedSandboxes(list) {
  const kept = [];
  for (const entry of list) {
    if (kept.length >= PEER_MAX_SANDBOXES) break;
    if (!entry || typeof entry !== 'object' || typeof entry.sandbox !== 'string' || entry.sandbox === '') continue;
    const safe = {};
    for (const name of SANDBOX_FIELDS) {
      const value = typeof entry[name] === 'string' ? entry[name].slice(0, SANDBOX_FIELD_CHARS) : '';
      if (name !== 'activity' || value !== '') safe[name] = value;
    }
    kept.push(safe);
  }
  return kept;
}

// Client side, used by the pandbox-peer MCP server inside the sandbox.
export function sendPeerMessage(path, key, text, timeoutMs = 45_000) {
  return callPeerChannel(path, { type: 'send', key, text }, timeoutMs);
}

// listSandboxes and sendToSandbox are the messenger's two requests.
export function listSandboxes(path, key, timeoutMs = 45_000) {
  return callPeerChannel(path, { type: SANDBOX_LIST, key }, timeoutMs, LIST_REPLY_CHARS);
}

export function sendToSandbox(path, key, sandbox, text, timeoutMs = 45_000) {
  return callPeerChannel(path, { type: SANDBOX_SEND, key, sandbox, text }, timeoutMs);
}

export function sendFileToChat(socket, key, path, timeoutMs = 45_000) {
  return callPeerChannel(socket, { type: CHAT_FILE_REQUEST, key, path }, timeoutMs);
}

export function sendUserQuestion(path, key, type, args, timeoutMs = 45_000) {
  return callPeerChannel(path, { type, key, arguments: args }, timeoutMs);
}

function callPeerChannel(path, request, timeoutMs, replyChars = REPLY_CHARS) {
  return new Promise(resolve => {
    const socket = net.createConnection(path);
    let response = '';
    let settled = false;
    // unanswered: the request was written and no answer came; V1 may still
    // act on it (the messenger reports that as unconfirmed, not refused).
    let written = false;
    const closed = message => finish({ ok: false, code: 'peer_unavailable', message, ...(written ? { unanswered: true } : {}) });
    const finish = result => { if (settled) return; settled = true; clearTimeout(timer); socket.destroy(); resolve(result); };
    const timer = setTimeout(() => finish({ ok: false, code: 'timeout', message: 'V1 did not answer in time; the message status is unknown.' }), timeoutMs);
    socket.setEncoding('utf8');
    socket.on('connect', () => { socket.write(JSON.stringify(request) + '\n'); written = true; });
    socket.on('data', chunk => {
      response += chunk;
      const end = response.indexOf('\n');
      if (end < 0) { if (response.length > replyChars) finish({ ok: false, code: 'invalid_reply', message: 'V1 returned an invalid reply.' }); return; }
      try { finish(JSON.parse(response.slice(0, end))); } catch { finish({ ok: false, code: 'invalid_reply', message: 'V1 returned an invalid reply.' }); }
    });
    socket.on('error', () => closed('The pair channel of this agent process is closed.'));
    socket.on('close', () => closed('The pair channel closed before V1 answered.'));
  });
}
