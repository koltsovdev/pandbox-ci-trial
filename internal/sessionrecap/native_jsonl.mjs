import { constants } from 'node:fs';
import { lstat, open, realpath } from 'node:fs/promises';
import { dirname } from 'node:path';
import { createHash } from 'node:crypto';

const KiB = 1024;
const headLimit = 512 * KiB;
const tailLimit = 1536 * KiB;
export const maxTranscriptReadBytes = headLimit + tailLimit;
const maxRecent = 16;
const maxMessageBytes = 2048;

export function historyReport() {
  return { sources: [], inspection: {}, metrics: { largest_file_bytes: 0, bytes_read: 0 } };
}

function mark(value, offset) {
  if (typeof value === 'string' && value) {
    return 'id:' + createHash('sha256').update(value).digest('hex').slice(0, 32);
  }
  return 'byte:' + offset;
}

export function eventTime(value) {
  const millis = Date.parse(value);
  return Number.isFinite(millis) ? new Date(millis).toISOString() : '';
}

// A nonzero range starts with a possible record fragment. Reading the byte
// before the intended range preserves a complete row at an exact boundary.
function* records(buffer, offset) {
  let start = offset === 0 ? 0 : buffer.indexOf(10) + 1;
  if (offset && !start) return;
  for (let end; (end = buffer.indexOf(10, start)) !== -1; start = end + 1) {
    try {
      const row = JSON.parse(buffer.toString('utf8', start, end));
      if (row && typeof row === 'object') yield [row, offset + start];
    } catch {}
  }
}

function boundedText(value) {
  const text = value.trim();
  const bytes = Buffer.from(text.slice(0, maxMessageBytes + 1));
  if (bytes.length <= maxMessageBytes) return bytes.toString('utf8');
  let end = maxMessageBytes;
  while ((bytes[end] & 0xc0) === 0x80) end--;
  return bytes.toString('utf8', 0, end).trimEnd();
}

function headEvidence(rows, adapter) {
  let identity, first;
  for (const [row, offset] of rows) {
    identity ??= adapter.identity(row);
    if (identity?.rejected) return { rejected: true };
    const e = adapter.event(row);
    if (!first && e?.role === 'User' && e.text.trim()) first = message(e, offset);
    if (identity && first) break;
  }
  return { identity, first };
}

function message(e, offset) {
  return { role: e.role, text: boundedText(e.text), time: e.time, marker: mark(e.id, offset) };
}

function matchesTurn(active, event) {
  return active && (!event.turn || !active.turn || active.turn === event.turn);
}

function tailEvidence(rows, adapter) {
  const recent = [], completed = [], seen = new Set(), closed = new Set();
  let active, lastInput = '', boundary = '', lastEvent = '', lastMessage;
  let state = 'unknown', startSeen = false, endSeen = false;
  for (const [row, offset] of rows) {
    const e = adapter.event(row);
    if (!e) continue;
    if (e.kind === 'activity') {
      if (e.time && matchesTurn(active, e)) lastEvent = e.time;
      continue;
    }
    const visible = e.role && e.text.trim();
    if (e.kind === 'input' && !visible) continue;
    const marker = mark(e.id, offset);
    const semantic = !e.id && e.time ? mark(e.kind + ':' + e.time + ':' + (visible ? boundedText(e.text) : ''), offset) : marker;
    const key = e.kind + ':' + marker;
    if (seen.has(key)) continue;
    seen.add(key);
    if (visible) {
      const current = message(e, offset);
      const alias = lastMessage && e.legacy !== lastMessage.legacy &&
        (!e.turn || !lastMessage.turn || e.turn === lastMessage.turn) && current.role === lastMessage.role &&
        current.text === lastMessage.text;
      if (!alias) {
        recent.push(current);
        if (recent.length > maxRecent) recent.shift();
        lastMessage = { ...current, legacy: e.legacy, turn: e.turn };
        if (e.role === 'User') lastInput = semantic;
      } else {
        continue;
      }
    }
    if (e.kind === 'start' || e.kind === 'input') {
      if (e.kind === 'start' || !active || (e.turn && active.turn && e.turn !== active.turn)) {
        active = { turn: e.turn };
      }
      state = 'busy';
      startSeen = true;
      endSeen = false;
      boundary = e.kind + ':' + semantic;
    }
    if (e.kind === 'complete' || e.kind === 'abort') {
      const completion = e.completionID ? mark(e.completionID, offset) : marker;
      if (!closed.has(completion)) {
        closed.add(completion);
        const matched = matchesTurn(active, e);
        state = matched ? 'idle' : 'unknown';
        startSeen = Boolean(matched);
        endSeen = true;
        boundary = e.kind + ':' + (e.completionID ? completion : semantic);
        if (matched && e.kind === 'complete') completed.push(completion);
        active = undefined;
      }
    }
    if (e.time && (visible || ['start', 'complete', 'abort'].includes(e.kind))) lastEvent = e.time;
  }
  return { recent, completed, state, start_seen: startSeen, end_seen: endSeen,
    last_input: lastInput, boundary, last_event: lastEvent };
}

export function inspectNativeText(text, adapter) {
  const buffer = Buffer.from(text);
  return { ...headEvidence(records(buffer, 0), adapter), ...tailEvidence(records(buffer, 0), adapter) };
}

async function readRange(file, end, start, metrics) {
  const buffer = Buffer.alloc(end - start);
  let read = 0;
  while (read < buffer.length) {
    const {bytesRead} = await file.read(buffer, read, buffer.length - read, start + read);
    if (!bytesRead) return null;
    read += bytesRead;
    metrics.bytes_read += bytesRead;
  }
  return buffer;
}

async function evidence(file, size, adapter, metrics, checkpoints) {
  let head = Buffer.alloc(0), prefix;
  for (let budget = 32 * KiB; ; budget *= 2) {
    const end = Math.min(size, budget);
    const added = await readRange(file, end, head.length, metrics);
    if (!added) return { outcome: 'short_read' };
    head = Buffer.concat([head, added]);
    prefix = headEvidence(records(head, 0), adapter);
    if (prefix.rejected) return { outcome: 'file_rejected' };
    if (prefix.identity && prefix.first || end === size || budget === headLimit) break;
  }
  if (!prefix.identity || !prefix.first) return { outcome: head.length === size ? 'no_visible_history' : 'insufficient_window' };

  let suffix = Buffer.alloc(0), start = size, window;
  for (const bytes of [128 * KiB, 256 * KiB, 512 * KiB, 1024 * KiB, tailLimit]) {
    const contentStart = Math.max(0, size - (bytes - 1));
    const next = Math.max(0, contentStart - 1);
    const cached = head.subarray(next, Math.min(head.length, start));
    const uncached = await readRange(file, Math.max(head.length, start), Math.max(head.length, next), metrics);
    if (!uncached) return { outcome: 'short_read' };
    suffix = Buffer.concat([cached, uncached, suffix]);
    start = next;
    window = tailEvidence(records(suffix, start), adapter);
    if (start === 0 || (window.state !== 'unknown' && window.recent.length === maxRecent &&
        checkpoints.every(marker => window.completed.includes(marker)))) break;
  }
  if (window.state === 'unknown' || !window.last_event || !window.recent.length) return { outcome: 'insufficient_window' };
  return { outcome: 'accepted', source: {
    thread_id: prefix.identity.thread,
    source: prefix.identity.source,
    native: { first: prefix.first, ...window },
  }};
}

export async function readTranscript(path, adapter, metrics, checkpoints = []) {
  let file, matched = false;
  try {
    if (await realpath(dirname(path)) !== dirname(path)) return { matched, outcome: 'file_rejected' };
    file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    if (process.platform === 'linux' && await realpath('/proc/self/fd/' + file.fd) !== path) {
      return { matched, outcome: 'file_rejected' };
    }
    const stat = await file.stat();
    if (!stat.isFile() || !Number.isSafeInteger(stat.size)) return { matched, outcome: 'file_rejected' };
    matched = true;
    metrics.largest_file_bytes = Math.max(metrics.largest_file_bytes, stat.size);
    const result = await evidence(file, stat.size, adapter, metrics, checkpoints);
    const after = await lstat(path);
    if (after.ino !== stat.ino || after.dev !== stat.dev || after.size < stat.size ||
        (after.size === stat.size && after.mtimeMs !== stat.mtimeMs)) return { matched, outcome: 'source_changed' };
    return { matched, ...result };
  } catch (err) {
    const outcome = { ENOENT: 'not_found', EACCES: 'permission_denied', EPERM: 'permission_denied',
      ELOOP: 'file_rejected' }[err.code] ?? 'read_failed';
    return { matched, outcome };
  } finally {
    await file?.close();
  }
}
