import { Journal } from './journal.mjs';
import {opendir,unlink} from 'node:fs/promises';
import {basename,dirname,join} from 'node:path';
// 112 MiB retained + append/compaction copies + 64 MiB raw trace tmpfs stay
// below the per-Sandbox 512 MiB metadata ceiling, independently of executions.
export const DIAGNOSTIC_RETAINED_BYTES = 112 * 1024 * 1024;
// Retention eviction names the source-time envelope it no longer covers.
// Retained critical events inside that envelope are still delivered; an
// evicted record without a readable time makes the interval unavailable.
export function uncoveredInterval(ranges){
 const times=ranges.map(range=>range.occurred_at);
 if(!times.length||times.some(time=>!Number.isFinite(time)))return {uncovered_interval:'unavailable'};
 return {uncovered_interval:'bounded',uncovered_from:new Date(times.reduce((a,b)=>Math.min(a,b))).toISOString(),
  uncovered_until:new Date(times.reduce((a,b)=>Math.max(a,b))).toISOString(),dropped_periodic_count:ranges.filter(range=>range.class==='periodic').length};
}
export class DiagnosticJournal extends Journal {
 constructor(...args){super(...args);this.dropped=[];}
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
   // Keep the source time of the evicted event, so the retention gap can name
   // the interval it no longer covers (null when the record is unreadable).
   let occurred=null;try{occurred=Date.parse(JSON.parse(Buffer.from(removed.data,'base64').toString()).occurred_at);}catch{}
   this.dropped ??=[];this.dropped.push({from:removed.cursor,through:removed.cursor,class:removed.stream,occurred_at:Number.isFinite(occurred)?occurred:null});this.truncated=true;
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
