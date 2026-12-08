import { mkdir, open, opendir, rename, rm, stat, truncate } from 'node:fs/promises';
import { join } from 'node:path';
import PQueue from 'p-queue';
import { atomicJSON, readJSON } from './durable-store.mjs';
import { CURRENT_CONTRACT } from './current-contract.mjs';

// Each unit reserves its data capacity plus metadata and directory headroom. Only the head,
// tail and one replay segment are resident; raising a grant allocates no arrays.
export const SEGMENT_BYTES = CURRENT_CONTRACT.storage.segment_bytes;
export const SEGMENT_CHARGE = CURRENT_CONTRACT.storage.segment_charge;
export const JOURNAL_CHARGE = CURRENT_CONTRACT.storage.journal_charge;
const MAX_RAW_CHUNK = CURRENT_CONTRACT.stream.raw_chunk_bytes;
const idPattern = /^[a-zA-Z0-9_-]{1,128}$/;

export class ExecutionJournalStore {
  constructor(directory, { limit = 0, clock = Date.now, hooks = {} } = {}) {
    Object.assign(this, { directory, limit, clock, hooks });
    this.journals = new Map();
    this.queue = new PQueue({ concurrency: 1 });
    this.bytes = 0;
    this.order = 0;
  }
  static async open(directory, options) {
    const store = new ExecutionJournalStore(directory, options);
    try {
      await mkdir(directory, { recursive: true, mode: 0o700 });
      for await (const entry of await opendir(directory)) {
        if (entry.isDirectory() && /^\.retired-[a-zA-Z0-9_-]{1,128}$/.test(entry.name)) {
          await rm(join(directory, entry.name), { recursive: true, force: true });
          await syncDirectory(directory);
          continue;
        }
        if (!entry.isDirectory() || !idPattern.test(entry.name)) continue;
        await store.load(entry.name);
      }
    } catch (error) {
      // Preserve the acknowledged grant and leave damaged files untouched.
      // Runtime lifecycle/control remains available without admitting new output.
      store.fail(error);
    }
    return store;
  }
  async load(id) {
    const directory = join(this.directory, id);
    let state;
    try { state = await readMetadata(join(directory, 'cursor.json')); }
    catch (error) {
      if (error.code !== 'ENOENT') throw error;
      // A failed initial cursor write cannot have published any output.
      for await (const entry of await opendir(directory)) if (!entry.name.endsWith('.tmp')) throw error;
      return;
    }
    if (!Number.isSafeInteger(state.latest) || state.latest < 0 || !Number.isSafeInteger(state.earliest) || state.earliest < 1 || state.earliest > state.latest + 1 || !Number.isSafeInteger(state.count) || state.count < 0) throw new Error('invalid_journal_cursor');
    if (state.count && (!validSegment(state.head) || !validSegment(state.tail) || state.head.first !== state.earliest || state.tail.last !== state.latest || state.tail.next !== 0)) throw new Error('invalid_journal_index');
    if (!state.count && (state.head || state.tail || state.earliest !== state.latest + 1)) throw new Error('invalid_empty_journal');
    const journal = new ExecutionJournal(this, id, state);
    if (journal.tail) {
      const filename = journal.dataPath(journal.tail.first);
      if ((await stat(filename)).size < journal.tail.bytes) throw new Error('journal_segment_incomplete');
      await truncate(filename, journal.tail.bytes);
      // Remove a tail link/append whose cursor checkpoint was never published.
      await atomicJSON(journal.indexPath(journal.tail.first), journal.tail);
      this.order = Math.max(this.order, journal.tail.order);
    }
    for await (const entry of await opendir(directory)) {
      const match = /^(\d+)\.(data|index)$/.exec(entry.name);
      if (entry.name.endsWith('.tmp') || (match && (Number(match[1]) < journal.earliest || Number(match[1]) > (journal.tail?.first ?? 0)))) await rm(join(directory, entry.name), { force: true });
    }
    await syncDirectory(directory);
    this.journals.set(id, journal);
    this.bytes += journal.bytes;
  }
  create(id) {
    return this.queue.add(async () => {
      this.assertHealthy();
      if (!idPattern.test(id)) throw new Error('invalid_execution_identity');
      if (this.journals.has(id)) return this.journals.get(id);
      if (await this.hooks.readCheckpoint?.(id) != null) throw new Error('execution_output_completed');
      await this.makeRoom(JOURNAL_CHARGE);
      const journal = new ExecutionJournal(this, id, { latest: 0, earliest: 1, head: null, tail: null, count: 0 });
      // Reserve before the first durable write: a failed acknowledgement may
      // still leave the cursor on disk. Only reopen can release that charge.
      this.bytes += JOURNAL_CHARGE;
      try {
        await journal.save(journal.state());
        await this.hooks.afterCreate?.();
      } catch (error) { throw this.fail(error); }
      this.journals.set(id, journal);
      return journal;
    });
  }
  seal(id, checkpoint, release) {
    return this.queue.add(async () => {
      const journal = this.journals.get(id);
      if (!journal) return;
      journal.checkpoint = checkpoint;
      journal.release = release;
      if (!journal.count && !this.failure) await journal.retire();
    });
  }
  minimum() {
    let bytes = 0;
    for (const journal of this.journals.values()) if (!journal.checkpoint) bytes += JOURNAL_CHARGE;
    return bytes;
  }
  assertHealthy() { if (this.failure) throw this.failure; }
  fail(error) {
    this.failure = Object.assign(new Error('execution output storage failed'), { code: error.code ?? 'output_storage_failed' });
    return this.failure;
  }
  oldest() {
    let found;
    for (const journal of this.journals.values()) {
      const segment = journal.head;
      if (segment && (!found || segment.order < found.segment.order)) found = { journal, segment };
    }
    return found;
  }
  async makeRoom(extra) {
    this.assertHealthy();
    while (this.bytes + extra > this.limit) {
      const victim = this.oldest();
      if (!victim) throw Object.assign(new Error('execution output allocation is exhausted'), { code: 'output_allocation_exhausted' });
      await victim.journal.evict();
    }
  }
  async reclaimOwned(executionID, cursor) {
    this.assertHealthy();
    if (!idPattern.test(executionID)) throw new Error('invalid_execution_identity');
    const journal = this.journals.get(executionID);
    if (journal?.head?.first === cursor) return journal.evict();
    if (journal && journal.earliest > cursor) return;
    if (!journal && (await this.hooks.readCheckpoint?.(executionID)) >= cursor) return;
    throw Object.assign(new Error('oldest output changed'), { code: 'output_retention_changed' });
  }
  reclaim(executionID, cursor) { return this.queue.add(() => this.reclaimOwned(executionID, cursor)); }
  async setLimitOwned(limit) {
    this.assertHealthy();
    if (!Number.isSafeInteger(limit) || limit < 0) throw new Error('invalid_output_allocation');
    while (this.bytes > limit) {
      const victim = this.oldest();
      if (!victim) throw new Error('output_metadata_allocation_required');
      await victim.journal.evict();
    }
    this.limit = limit;
    return this.usage();
  }
  setLimit(limit) { return this.queue.add(() => this.setLimitOwned(limit)); }
  allocate(candidate, repeat, persist) {
    // Creation, append, allocation intent and reclamation share one owner.
    // No new cursor can appear between floor validation and durable contraction.
    return this.queue.add(async () => {
      this.assertHealthy();
      if (candidate.allocated_bytes < this.minimum()) throw Object.assign(new Error('Output cursor metadata still occupies storage'), { code: 'output_metadata_allocation_required' });
      if (candidate.reclaim_execution_id && !repeat) {
        const oldest = this.oldest();
        if (oldest?.journal.id !== candidate.reclaim_execution_id || oldest?.segment.first !== candidate.reclaim_cursor) throw Object.assign(new Error('Oldest retained output changed'), { code: 'output_retention_changed' });
      }
      await persist();
      if (candidate.reclaim_execution_id) await this.reclaimOwned(candidate.reclaim_execution_id, candidate.reclaim_cursor);
      return this.setLimitOwned(candidate.allocated_bytes);
    });
  }
  usage() {
    const oldest = this.oldest();
    return { allocated_bytes: this.limit, retained_bytes: this.bytes, minimum_bytes: this.minimum(),
      oldest_order: oldest?.segment.order ?? 0, oldest_execution_id: oldest?.journal.id ?? '', oldest_cursor: oldest?.segment.first ?? 0 };
  }
  onIdle() { return this.queue.onIdle(); }
}

class ExecutionJournal {
  constructor(store, id, state) {
    this.store = store; this.id = id; this.directory = join(store.directory, id);
    Object.assign(this, state);
  }
  get truncated() { return this.earliest > 1; }
  get bytes() { return this.retired ? 0 : JOURNAL_CHARGE + this.count * SEGMENT_CHARGE; }
  get segmentCount() { return this.count; }
  dataPath(first) { return join(this.directory, `${first}.data`); }
  indexPath(first) { return join(this.directory, `${first}.index`); }
  state() { return { latest: this.latest, earliest: this.earliest, head: this.head, tail: this.tail, count: this.count }; }
  save(state) { return atomicJSON(join(this.directory, 'cursor.json'), state); }
  needsSegment(data) { return !this.tail || this.tail.bytes + Math.ceil(data.length / 3) * 4 + 128 > SEGMENT_BYTES; }
  append(stream, data) {
    return this.store.queue.add(async () => {
      this.store.assertHealthy();
      if (this.checkpoint || this.retired) throw new Error('execution_output_completed');
      try {
        const value = Buffer.from(data), events = [];
        for (let offset = 0; offset < value.length; offset += MAX_RAW_CHUNK) {
          const event = { cursor: this.latest + 1, stream, data: value.subarray(offset, offset + MAX_RAW_CHUNK).toString('base64') };
          const encoded = Buffer.from(JSON.stringify(event) + '\n');
          let segment = this.tail;
          const fresh = !segment || segment.bytes + encoded.length > SEGMENT_BYTES;
          if (fresh) {
            await this.store.makeRoom(SEGMENT_CHARGE);
            segment = { first: event.cursor, last: event.cursor - 1, bytes: 0, next: 0, order: Math.max(this.store.order + 1, this.store.clock()) };
            this.store.order = segment.order;
            // An uncertain append remains charged until reopen reconciles it.
            this.store.bytes += SEGMENT_CHARGE;
          }
          const file = await open(this.dataPath(segment.first), fresh ? 'w' : 'r+', 0o600);
          try {
            await this.store.hooks.beforeAppend?.();
            let offset = 0;
            while (offset < encoded.length) {
              const { bytesWritten } = await file.write(encoded, offset, encoded.length - offset, segment.bytes + offset);
              if (!bytesWritten) throw Object.assign(new Error("execution output write made no progress"), { code: "EIO" });
              offset += bytesWritten;
            }
            await file.sync();
          } finally { await file.close(); }
          const committed = { ...segment, bytes: segment.bytes + encoded.length, last: event.cursor };
          await atomicJSON(this.indexPath(segment.first), committed);
          let head = this.head;
          if (fresh && this.tail) {
            const linked = { ...this.tail, next: committed.first };
            await atomicJSON(this.indexPath(linked.first), linked);
            if (head.first === linked.first) head = linked;
          }
          if (!head || head.first === committed.first) head = committed;
          const state = { latest: event.cursor, earliest: head.first, head, tail: committed, count: this.count + (fresh ? 1 : 0) };
          await this.save(state);
          Object.assign(this, state);
          events.push(event);
        }
        return events;
      } catch (error) {
        // Capacity pressure is recoverable by a later grant. Only uncertain
        // physical writes poison storage and require disk reconciliation.
        if (error.code === 'output_allocation_exhausted') throw error;
        throw this.store.fail(error);
      }
    });
  }
  async next(segment) {
    if (!segment.next) return null;
    const next = segment.next === this.tail?.first ? this.tail : await readMetadata(this.indexPath(segment.next));
    if (!validSegment(next) || next.first !== segment.last + 1 || next.first !== segment.next) throw new Error('invalid_journal_index');
    return next;
  }
  async evict() {
    const removed = this.head;
    if (!removed) return;
    try {
      const head = await this.next(removed);
      const state = { latest: this.latest, earliest: head?.first ?? this.latest + 1, head, tail: head ? this.tail : null, count: this.count - 1 };
      // Publish the gap before unlink. Crash recovery removes obsolete files;
      // capture fails closed until that physical reconciliation is complete.
      await this.save(state); Object.assign(this, state);
      await this.store.hooks.beforeRemove?.();
      await rm(this.dataPath(removed.first), { force: true });
      await rm(this.indexPath(removed.first), { force: true });
      await syncDirectory(this.directory);
      this.store.bytes -= SEGMENT_CHARGE;
      if (!this.count && this.checkpoint) await this.retire();
    } catch (error) { throw this.store.fail(error); }
  }
  async retire() {
    if (this.retired || this.count || !this.checkpoint) return;
    try {
      // The existing terminal execution record owns identity, outcome and this
      // final gap checkpoint. Publish it before removing any cursor metadata.
      await this.checkpoint(this.latest);
      await this.store.hooks.afterCheckpoint?.();
      const retired = join(this.store.directory, `.retired-${this.id}`);
      await rename(this.directory, retired);
      await syncDirectory(this.store.directory);
      await this.store.hooks.afterRetireRename?.();
      await rm(retired, { recursive: true, force: true });
      await syncDirectory(this.store.directory);
      this.retired = true;
      this.store.journals.delete(this.id);
      this.store.bytes -= JOURNAL_CHARGE;
      this.release?.();
      delete this.checkpoint;
      delete this.release;
    } catch (error) { throw this.store.fail(error); }
  }
  range(after = 0, maxBytes = CURRENT_CONTRACT.stream.page_bytes, maxItems = CURRENT_CONTRACT.stream.page_items) {
    return this.store.queue.add(async () => {
      const chunks = []; let bytes = 0;
      outer: for (let segment = this.head; segment; segment = await this.next(segment)) {
        if (segment.last <= after) continue;
        const file = await open(this.dataPath(segment.first), 'r');
        const buffer = Buffer.alloc(segment.bytes);
        try {
          let offset = 0;
          while (offset < buffer.length) {
            const { bytesRead } = await file.read(buffer, offset, buffer.length - offset, offset);
            if (!bytesRead) throw new Error('journal_segment_incomplete');
            offset += bytesRead;
          }
        } finally { await file.close(); }
        let expected = segment.first;
        for (const line of buffer.toString('utf8').trimEnd().split('\n')) {
          const event = JSON.parse(line);
          if (event.cursor !== expected++) throw new Error('invalid_journal_cursor');
          if (event.cursor <= after) continue;
          const size = Buffer.byteLength(line) + 1;
          if (chunks.length >= maxItems || (chunks.length && bytes + size > maxBytes)) break outer;
          chunks.push(event); bytes += size;
        }
        if (expected - 1 !== segment.last) throw new Error('invalid_journal_index');
      }
      const next = chunks.at(-1)?.cursor ?? Math.max(after, this.earliest - 1);
      return { earliest_cursor: this.earliest, latest_cursor: this.latest, truncated: this.truncated,
        gap: after < this.earliest - 1, chunks, next_cursor: next, has_more: next < this.latest };
    });
  }
}
function validSegment(value) {
  return value && Number.isSafeInteger(value.first) && value.first > 0 && Number.isSafeInteger(value.last) && value.last >= value.first && Number.isSafeInteger(value.bytes) && value.bytes > 0 && value.bytes <= SEGMENT_BYTES && Number.isSafeInteger(value.next) && (value.next === 0 || value.next === value.last + 1) && Number.isSafeInteger(value.order);
}
async function readMetadata(filename) {
  if ((await stat(filename)).size > 1024) throw new Error('journal_metadata_too_large');
  return readJSON(filename);
}
async function syncDirectory(path) {
  const directory = await open(path, 'r');
  try { await directory.sync(); } finally { await directory.close(); }
}
