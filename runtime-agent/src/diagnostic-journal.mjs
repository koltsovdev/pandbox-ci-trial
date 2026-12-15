import { Journal } from './journal.mjs';
import {opendir,unlink} from 'node:fs/promises';
import {basename,dirname,join} from 'node:path';
// 112 MiB retained + append/compaction copies + 64 MiB raw trace tmpfs stay
// below the per-Sandbox 512 MiB metadata ceiling, independently of executions.
export const DIAGNOSTIC_RETAINED_BYTES = 112 * 1024 * 1024;
export const RETENTION_GAP_INTERVAL_MS = 60_000;

class RetentionLoss {
 constructor() {
  this.count = 0; this.periodic = 0;
  this.first = Infinity; this.last = 0;
  this.earliest = Infinity; this.latest = -Infinity;
  this.timed = true; this.sequenced = true;
 }
 add(cursor, stream, event) {
  if (event?.action !== 'diagnostic_delivery_gap') {
   const occurred = Date.parse(event?.occurred_at);
   this.include(cursor, cursor, occurred, occurred, 1, Number(stream === 'periodic'));
   return;
  }
  if (event.reason !== 'local_capacity' && event.reason !== 'producer_capacity') return;
  const loss = event.liveness ?? {};
  const count = loss.dropped_count || 1;
  const periodic = loss.dropped_periodic_count || 0;
  if (count === periodic) return;
  // Carry forward the original critical loss if its notice aged out. Count
  // the lost records once in the new notice, rather than counting the notice.
  const bounded = loss.uncovered_interval !== 'unavailable';
  this.include(loss.source_sequence, loss.source_offset,
   bounded ? Date.parse(loss.uncovered_from) : NaN, bounded ? Date.parse(loss.uncovered_until) : NaN, count, periodic);
 }
 include(first, last, earliest, latest, count, periodic) {
  this.count += count;
  this.periodic += periodic;
  if (Number.isSafeInteger(first) && first > 0 && Number.isSafeInteger(last) && last >= first) {
   this.first = Math.min(this.first, first); this.last = Math.max(this.last, last);
  } else this.sequenced = false;
  if (Number.isFinite(earliest) && Number.isFinite(latest) && latest >= earliest) {
   this.earliest = Math.min(this.earliest, earliest); this.latest = Math.max(this.latest, latest);
  } else this.timed = false;
 }
 summary() {
  const interval = this.timed
   ? { uncovered_interval: 'bounded', uncovered_from: new Date(this.earliest).toISOString(), uncovered_until: new Date(this.latest).toISOString() }
   : { uncovered_interval: 'unavailable' };
  const range = this.sequenced ? { source_sequence: this.first, source_offset: this.last } : {};
  return { dropped_count: this.count, dropped_periodic_count: this.periodic, ...range, ...interval };
 }
}

export class DiagnosticJournal extends Journal {
 constructor(...args) {
  super(...args);
  this.retentionLoss = new RetentionLoss();
  this.nextRetentionGap = 0;
 }
 async flushRetentionGap(now, makeEvent) {
  if (!this.retentionLoss.count || now < this.nextRetentionGap) return false;
  const event = makeEvent(this.retentionLoss.summary(), this.latest + 1);
  // appendOwned preserves a staged event on ambiguous IO failure. Rotate
  // only once it has a sequence, so any loss incurred by this append carries
  // forward to the next interval.
  const previous = this.retentionLoss;
  this.retentionLoss = new RetentionLoss();
  try {
   await this.append('critical', Buffer.from(JSON.stringify(event)));
  } finally {
   if (this.latest >= event.sequence) this.nextRetentionGap = now + RETENTION_GAP_INTERVAL_MS;
   else this.retentionLoss = previous;
  }
  return true;
 }
 async appendOwned(stream,data){
  // A failed fsync/append has an ambiguous tail. Preserve that exact in-memory
  // event/sequence, repair through the existing atomic compaction owner before
  // admitting another append, and publish no newer cursor until it succeeds.
  if(this.failure){await this.compactOwned();this.failure=null;}
  try{return await super.appendOwned(stream,data);}
  catch(error){this.failure=error;throw error;}
 }
 evictRetained(){
  while(this.bytes>this.limitBytes && this.chunks.length>1){
   let index=this.chunks.findIndex(x=>x.stream==='periodic');if(index<0)index=0;
   const [removed]=this.chunks.splice(index,1);this.bytes-=removed.bytes;
   let event;
   try { event = JSON.parse(Buffer.from(removed.data, 'base64')); } catch {}
   this.retentionLoss.add(removed.cursor, removed.stream, event);
   this.truncated = true;
  }
  this.earliest=this.chunks[0]?.cursor ?? this.latest+1;
 }
 static async load(path,limit=DIAGNOSTIC_RETAINED_BYTES){
  // Only this journal's UUID compaction files can be abandoned by process
  // death. Reconcile them at bootstrap, before its single writer is active.
  const prefix=basename(path)+'.';
  let directory;
  try{directory=await opendir(dirname(path));}catch(error){if(error.code!=='ENOENT')throw error;}
  if(directory)for await(const entry of directory){
   if(entry.name.startsWith(prefix)&&/^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}\.tmp$/.test(entry.name.slice(prefix.length))) await unlink(join(dirname(path),entry.name));
  }
  return super.open(path,limit);
 }
 events(){return this.chunks.map(chunk=>JSON.parse(Buffer.from(chunk.data,'base64').toString()));}
 page(after,through,limit=256){
  let lower=0,upper=this.chunks.length;
  while(lower<upper){const middle=Math.floor((lower+upper)/2);if(this.chunks[middle].cursor<=after)lower=middle+1;else upper=middle;}
  const events=[];let index=lower;
  while(index<this.chunks.length&&events.length<limit&&this.chunks[index].cursor<=through){
   events.push(JSON.parse(Buffer.from(this.chunks[index++].data,'base64').toString()));
  }
  return {events,hasMore:index<this.chunks.length&&this.chunks[index].cursor<=through};
 }
}
