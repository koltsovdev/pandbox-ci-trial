import http from 'node:http';
import { randomUUID } from 'node:crypto';
import { chmod, lstat, mkdir, rm } from 'node:fs/promises';
import { dirname } from 'node:path';
import { API_DEADLINE_MS, API_RELAY_BUDGET_BYTES, API_RESPONSE_QUOTA_BYTES, FRAME_HEADROOM_BYTES } from './api-relay.mjs';

export const API_MAX_BODY = 512 * 1024;
export const API_MAX_HEADERS = 16 * 1024;
export const API_SOCKET = '/run/pandbox/api.sock';
const API_ERROR_WRITE_GRACE_MS = 1_000;
// Room for the requests the relay budget admits at once, and for refusals.
const API_HEADERS_TIMEOUT_MS = 5_000, API_CONNECTION_CHECK_MS = 1_000, API_MAX_SOCKET_CONNECTIONS = 32;
const base64Bytes = bytes => Math.ceil(bytes / 3) * 4;
// The body a request declares (HTTP/1.1, RFC 9112 section 6.3): its
// Content-Length; none without Content-Length and Transfer-Encoding; a
// chunked body reserves the largest body up front.
const declaredBodyBytes = headers =>
  headers['transfer-encoding'] !== undefined ? API_MAX_BODY : Number(headers['content-length'] ?? 0);
// The relay budget one request holds: its request frame, counted
// before its body is read (headers, target, the base64 of its declared body
// and the envelope's headroom), and the response quota.
export const apiRequestCharge = ({ headers, target, bodyBytes }) =>
  Buffer.byteLength(JSON.stringify(headers)) + Buffer.byteLength(JSON.stringify(target)) + base64Bytes(bodyBytes) +
  FRAME_HEADROOM_BYTES + API_RESPONSE_QUOTA_BYTES;
// A failure is { status, reason, outcome = 'not_dispatched', hint }. The
// optional hint names a header at most, never a value.
const fail = (response, { status, reason, outcome = 'not_dispatched', hint }) => {
  if (response.destroyed || response.writableEnded) return;
  response.writeHead(status, { 'Content-Type': 'text/plain; charset=utf-8',
    'X-Pandbox-Error': reason, 'X-Pandbox-Outcome': outcome });
  response.end(hint ? `${reason}\n${hint}\n` : `${reason}\n`);
};
// deadlineMs exists only so a test can cross the real parser boundary in
// seconds; production always uses API_DEADLINE_MS.
export async function startAPIHTTP({ relay, socketPath = API_SOCKET, gid, deadlineMs = API_DEADLINE_MS }) {
  const parent = dirname(socketPath);
  await mkdir(parent, { recursive: true, mode: 0o755 });
  const directory = await lstat(parent);
  if (!directory.isDirectory() || directory.isSymbolicLink() || directory.uid !== process.getuid() || (directory.mode & 0o022))
    throw new Error('api_socket_directory_invalid');
  const previous = await lstat(socketPath).catch(error => { if (error.code !== 'ENOENT') throw error; });
  if (previous) {
    if (!previous.isSocket()) throw new Error('api_socket_path_invalid');
    await rm(socketPath);
  }
  // Bytes the admitted requests hold. A charge is released only once its
  // handler ended and its response was sent or abandoned (the response
  // closed): a slow HTTP client keeps the buffered response charged, and a
  // closed socket first cancels the work, which then ends.
  let charged = 0;
  // The handler owns the body/relay deadline; Node's separate request timeout
  // would emit a bare parser error before our outcome response on slow uploads.
  const server = http.createServer({ maxHeaderSize: API_MAX_HEADERS, requestTimeout: 0,
    headersTimeout: API_HEADERS_TIMEOUT_MS, connectionsCheckingInterval: API_CONNECTION_CHECK_MS }, async (request, response) => {
    const requestID=randomUUID();
    response.setHeader("X-Pandbox-Request-Id",requestID);
    response.shouldKeepAlive = false;
    let charge = 0, handlerDone = false, responseClosed = false;
    const release = () => { if (handlerDone && responseClosed) { charged -= charge; charge = 0; } };
    response.once('close', () => { responseClosed = true; release(); });
    let dispatched=false;
    const abort = new AbortController();
    const deadline = Date.now()+deadlineMs;
    let writeTimer;
    const clearTimers = () => { clearTimeout(timer); clearTimeout(writeTimer); };
    const timer = setTimeout(() => {
      if (response.writableFinished) return;
      if (response.headersSent) { abort.abort(); response.destroy(); return; }
      // Flush the bounded error before closing; abort rejection runs later.
      fail(response, { status: 503, reason: 'request_timeout', outcome: dispatched ? 'outcome_unknown' : 'not_dispatched' });
      abort.abort();
      response.once('finish', () => request.destroy());
      writeTimer = setTimeout(() => response.destroy(), API_ERROR_WRITE_GRACE_MS);
      writeTimer.unref();
    }, deadlineMs);
    response.once('finish',clearTimers);
    request.once('aborted', () => abort.abort());
    response.once('close', () => { clearTimers(); if (!response.writableFinished) abort.abort(); });
    try {
      const id = request.headers.host;
      if (!/^api-[a-f0-9]{32}$/.test(id ?? '') || !request.url.startsWith('/') || request.url.startsWith('//')) {
        fail(response, { status: 400, reason: 'invalid_request' }); request.resume(); return;
      }
      const headers = {};
      for (let i = 0; i < request.rawHeaders.length; i += 2) {
        const name = request.rawHeaders[i].toLowerCase();
        (headers[name] ??= []).push(request.rawHeaders[i + 1]);
      }
      if (JSON.stringify(headers).length > API_MAX_HEADERS) {
        fail(response, { status: 400, reason: 'invalid_headers', hint: 'The request headers are too large for the relay; send fewer or shorter headers.' }); request.resume(); return;
      }
      if ((headers.authorization?.length ?? 0) > 1) {
        fail(response, { status: 400, reason: 'invalid_headers', hint: 'Rejected header: Authorization.' }); request.resume(); return;
      }
      const bodyBytes = declaredBodyBytes(request.headers);
      if (bodyBytes > API_MAX_BODY) { fail(response, { status: 413, reason: 'request_too_large' }); request.resume(); return; }
      const cost = apiRequestCharge({ headers, target: request.url, bodyBytes });
      if (charged + cost > API_RELAY_BUDGET_BYTES) { fail(response, { status: 503, reason: 'relay_overloaded' }); request.resume(); return; }
      charged += cost; charge = cost;
      const chunks = []; let bytes = 0;
      for await (const chunk of request) {
        bytes += chunk.length;
        if (bytes > API_MAX_BODY) { fail(response, { status: 413, reason: 'request_too_large' }); return; }
        chunks.push(chunk);
      }
      dispatched=true;
      const result = await relay.request({ api_connection_id: id, method: request.method,
        target: request.url, headers, body: Buffer.concat(chunks).toString('base64') }, abort.signal,requestID,deadline);
      if (!result || !Number.isInteger(result.status) || result.status < 200 || result.status > 599 ||
          typeof result.body !== 'string' || Buffer.byteLength(result.body, 'base64') > API_MAX_BODY ||
          !result.headers || Buffer.byteLength(JSON.stringify(result.headers)) > API_MAX_HEADERS) {
        fail(response, { status: 502, reason: 'invalid_relay_response', outcome: 'outcome_unknown' }); return;
      }
      // The Manager owns sanitization; this reserved metadata is set by Pandbox.
      const outgoing = { ...result.headers };
      if (result.reason) outgoing['X-Pandbox-Error'] = result.reason;
      outgoing['X-Pandbox-Outcome'] = result.outcome ?? 'upstream_response';
      outgoing['Content-Length'] = String(Buffer.byteLength(result.body, 'base64'));
      response.writeHead(result.status, outgoing);
      response.end(Buffer.from(result.body, 'base64'));
    } catch (error) {
      const known = ['relay_unavailable', 'relay_overloaded', 'request_too_large', 'request_canceled', 'request_timeout', 'outcome_unknown'].includes(error.reason);
      fail(response, { status: 503, reason: known ? error.reason : dispatched ? 'outcome_unknown' : 'request_canceled',
        outcome: known ? error.outcome : dispatched ? 'outcome_unknown' : 'not_dispatched' });
    } finally { if(response.writableFinished || response.destroyed)clearTimers(); handlerDone = true; release(); }
  });
  server.maxConnections = API_MAX_SOCKET_CONNECTIONS;
  server.on('connect', (_request, socket) => socket.end('HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n'));
  server.on('upgrade', (_request, socket) => socket.end('HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n'));
  server.on('clientError', (_error, socket) => socket.end('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n'));
  // Binding under the payload group needs only the runtime's existing SETGID
  // capability. No CHOWN capability or writable payload directory is required.
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    const previousGID=process.getegid();
    try { if(previousGID!==gid)process.setegid(gid); server.listen(socketPath,resolve); }
    finally { if(process.getegid()!==previousGID)process.setegid(previousGID); }
  });
  if ((await lstat(socketPath)).gid !== gid) throw new Error('api_socket_group_invalid');
  await chmod(socketPath, 0o660);
  return { socketPath, get chargedBytes() { return charged; }, async close() { server.closeAllConnections(); await new Promise(resolve => server.close(resolve)); await rm(socketPath, { force: true }); } };
}
