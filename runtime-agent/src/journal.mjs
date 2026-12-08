import { randomUUID } from 'node:crypto';
import { mkdir, open, readFile, rename, rm } from 'node:fs/promises';
import { dirname } from 'node:path';
import PQueue from 'p-queue';

const MAX_RAW_CHUNK = 128 * 1024;

export class Journal {
  constructor(filename, limitBytes, hooks = {}) {
    this.filename = filename;
    this.limitBytes = limitBytes;
    this.chunks = [];
    this.bytes = 0;
    this.latest = 0;
    this.earliest = 1;
    this.truncated = false;
    this.diskBytes = 0;
    this.queue = new PQueue({ concurrency: 1 });
    this.hooks = hooks;
  }

	static async open(filename, limitBytes) {
		const journal = new this(filename, limitBytes);
		const contents = await readFile(filename, 'utf8').catch(error => error.code === 'ENOENT' ? '' : Promise.reject(error));
		const lines = contents.split('\n');
		for (let index = 0; index < lines.length; index++) {
			const line = lines[index];
			if (!line) continue;
			let chunk;
			try { chunk = JSON.parse(line); }
			catch (error) {
				if (index === lines.length - 1 || (index === lines.length - 2 && lines.at(-1) === '')) break;
				throw error;
			}
			chunk.bytes = Buffer.byteLength(JSON.stringify({ cursor: chunk.cursor, stream: chunk.stream, data: chunk.data })) + 1;
			journal.chunks.push(chunk);
			journal.bytes += chunk.bytes;
			journal.latest = Math.max(journal.latest, chunk.cursor);
		}
		journal.diskBytes = Buffer.byteLength(contents);
		journal.evictRetained();
		journal.earliest = journal.chunks[0]?.cursor ?? (journal.latest + 1);
		return journal;
	}

  async append(stream, data) {
    return this.queue.add(() => this.appendOwned(stream, data));
  }

  async appendOwned(stream, data) {
    const events = [];
    const value = Buffer.from(data);
    for (let offset = 0; offset < value.length; offset += MAX_RAW_CHUNK) {
      const chunk = { cursor: ++this.latest, stream, data: value.subarray(offset, offset + MAX_RAW_CHUNK).toString('base64') };
      chunk.bytes = Buffer.byteLength(JSON.stringify({ cursor: chunk.cursor, stream: chunk.stream, data: chunk.data })) + 1;
      this.chunks.push(chunk);
      this.bytes += chunk.bytes;
      events.push({ cursor: chunk.cursor, stream, data: chunk.data });
    }
    this.evictRetained();
    await this.appendLinesOwned(events);
    return events;
  }

  range(after = 0, maxBytes = Number.MAX_SAFE_INTEGER, maxItems = Number.MAX_SAFE_INTEGER) {
    const gap = after < this.earliest - 1;
    const chunks = [];
    let bytes = 0;
    for (const { bytes: chunkBytes, ...chunk } of this.chunks) {
      if (chunk.cursor <= after) continue;
      if (chunks.length >= maxItems || (chunks.length > 0 && bytes + chunkBytes > maxBytes)) break;
      chunks.push(chunk);
      bytes += chunkBytes;
    }
    const nextCursor = chunks.at(-1)?.cursor ?? after;
    return {
      earliest_cursor: this.earliest,
      latest_cursor: this.latest,
      truncated: this.truncated,
      gap,
      chunks,
      next_cursor: nextCursor,
      has_more: nextCursor < this.latest,
    };
  }

  evictRetained() {
    while (this.bytes > this.limitBytes && this.chunks.length > 1) {
      const removed = this.chunks.shift();
      this.bytes -= removed.bytes;
      this.earliest = removed.cursor + 1;
      this.truncated = true;
    }
  }

  async dropOldest() {
    return this.queue.add(() => this.dropOldestOwned());
  }

  dropOldestOwned() {
    const removed = this.chunks.shift();
    if (!removed) return false;
    this.bytes -= removed.bytes;
    this.earliest = removed.cursor + 1;
    this.truncated = true;
    return true;
  }

  async appendLinesOwned(events) {
    await mkdir(dirname(this.filename), { recursive: true });
    const value = `${events.map(event => JSON.stringify(event)).join('\n')}\n`;
    const firstDurableEntry = this.diskBytes === 0;
    const file = await open(this.filename, 'a', 0o600);
    try {
      await file.writeFile(value);
      await file.sync();
    } finally {
      await file.close();
    }
    this.diskBytes += Buffer.byteLength(value);
    if (firstDurableEntry) await this.syncParent();
    if (this.diskBytes > this.limitBytes * 2) await this.compactOwned();
  }

  async compact() {
    return this.queue.add(() => this.compactOwned());
  }

  async compactOwned() {
    const temporary = `${this.filename}.${randomUUID()}.tmp`;
    const value = `${this.chunks.map(({ bytes, ...chunk }) => JSON.stringify(chunk)).join('\n')}\n`;
    try {
      const file = await open(temporary, 'wx', 0o600);
      try { await file.writeFile(value); await file.sync(); }
      finally { await file.close(); }
      await this.hooks.beforeCompactRename?.();
      await rename(temporary, this.filename);
    } catch (error) {
      await rm(temporary, { force: true }).catch(() => {});
      throw error;
    }
    this.diskBytes = Buffer.byteLength(value);
    await this.syncParent();
  }

  async syncParent() {
    const directory = await open(dirname(this.filename), 'r');
    try { await directory.sync(); } finally { await directory.close(); }
  }

  onIdle() { return this.queue.onIdle(); }
}
