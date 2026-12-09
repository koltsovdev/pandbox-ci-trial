// Codex 0.163.0 rollout-trace schema v1, pinned source 83086188ae0614bd882818ff1aa23f3194962012.
// Raw records contain source/prompts/results. Only the allowlist below crosses
// the runtime audit boundary. Provider reports never authorize process actions.
import { constants } from 'node:fs';
import { open, opendir } from 'node:fs/promises';
import { join } from 'node:path';

const types = new Set(['rollout_started','rollout_ended','thread_started','thread_ended','codex_turn_started','codex_turn_ended','inference_started','inference_completed','inference_failed','inference_cancelled','tool_call_started','tool_call_runtime_started','tool_call_runtime_ended','tool_call_ended','code_cell_started','code_cell_initial_response','code_cell_ended','agent_result_observed']);
const statuses = new Set(['running','completed','failed','cancelled','canceled','yielded','terminated','succeeded','interrupted']);
const id = value => typeof value === 'string' && /^[A-Za-z0-9][A-Za-z0-9_.:@/-]{0,255}$/.test(value) ? value : undefined;

// A failed handoff leaves ownership with the raw source. It is not evidence
// that the provider trace is unreadable or unsupported.
export class ProviderTraceDeliveryError extends Error {
 constructor(cause){super('Provider evidence was not durably accepted',{cause});this.code='provider_trace_delivery_unconfirmed';}
}
export function decodeProviderRecord(record) {
 if (record?.schema_version !== 1 || !Number.isSafeInteger(record.seq) || record.seq < 1 || !types.has(record.payload?.type)) return null;
 const p=record.payload;
 return {
  event:'provider_'+p.type, source_sequence:record.seq,
  occurred_at:Number.isFinite(record.wall_time_unix_ms) ? new Date(record.wall_time_unix_ms).toISOString() : undefined,
  authority:'provider_reported', thread_id:id(record.thread_id ?? p.thread_id), turn_id:id(record.codex_turn_id ?? p.codex_turn_id),
  cell_id:id(p.runtime_cell_id ?? p.requester?.runtime_cell_id), outer_call_id:id(p.model_visible_call_id),
  request_id:id(p.inference_call_id??p.upstream_request_id), nested_call_id:id(p.tool_call_id), parent_thread_id:id(p.parent_thread_id),
  child_thread_id:id(p.child_thread_id), child_turn_id:id(p.child_codex_turn_id), edge_id:id(p.edge_id), rollout_id:id(record.rollout_id),
  phase:p.type, outcome:statuses.has(p.status) ? p.status : p.type.endsWith('_failed')?'failed':p.type.endsWith('_cancelled')?'canceled':'observed',
  boundary:'provider_boundary_unobservable', transport:'not_reported_by_rollout_trace',
 };
}

// One bounded tail per source. Offsets refer to complete source bytes, retained
// partial records are re-read. Rotation/truncation is explicit evidence loss.
export class ProviderTraceTail {
 constructor(){this.sources=new Map();}
 async read(path, emit, sourceKey=path, budget={remaining:128}) {
  const file=await open(path,constants.O_RDONLY|constants.O_NOFOLLOW|constants.O_NONBLOCK);
  try {
   const info=await file.stat(); if (!info.isFile()) throw Object.assign(new Error('nonregular provider trace'),{code:'unsafe_trace_file'});
   const identity=`${info.dev}:${info.ino}`;
   let cursor=this.sources.get(sourceKey) ?? { identity, offset:0, sequence:0 };
   if (identity!==cursor.identity || info.size<cursor.offset) {
    await emit({event:'provider_trace_gap',authority:'provider_reported',phase:'trace_rotation',outcome:'detected',source_offset:cursor.offset});
    cursor={identity,offset:0,sequence:0};
   }
   cursor.size=info.size;
   this.sources.set(sourceKey,cursor);
   if (info.size===cursor.offset){this.sources.set(sourceKey,cursor);return;}
   const buffer=Buffer.alloc(Math.min(256<<10,info.size-cursor.offset));
   const {bytesRead}=await file.read(buffer,0,buffer.length,cursor.offset);
   let start=0;
   const baseOffset=cursor.offset;
   for(let end=buffer.indexOf(10);end>=0&&budget.remaining>0;end=buffer.indexOf(10,start)) {
    budget.remaining--;
    const offset=baseOffset+end+1;
    let decoded,record,invalid=false;
    try {
     record=JSON.parse(buffer.subarray(start,end).toString('utf8'));
     decoded=decodeProviderRecord(record);
    }
    catch { invalid=true; }
    if(invalid) await emit({event:'provider_trace_invalid',authority:'provider_reported',phase:'trace_decode',outcome:'unavailable',source_offset:offset});
    else if(record?.schema_version!==1) await emit({event:'provider_diagnostics_unavailable',authority:'provider_reported',phase:'trace_decode',outcome:'unavailable',capability:'unsupported_trace_schema',source_offset:offset});
    if(decoded) {
     if(cursor.sequence && decoded.source_sequence!==cursor.sequence+1) await emit({event:'provider_trace_gap',authority:'provider_reported',phase:'source_sequence',outcome:'detected',source_offset:offset});
     await emit({...decoded,source_offset:offset});cursor.sequence=decoded.source_sequence;
    }
    start=end+1;
    cursor.offset=offset;
   }
   if(start===0 && budget.remaining>0 && bytesRead===256<<10) {
    // Skip an oversized raw record only with a recorded gap; never export it.
    await emit({event:'provider_trace_gap',authority:'provider_reported',phase:'oversized_record',outcome:'detected',source_offset:cursor.offset+bytesRead});start=bytesRead;
   }
   cursor.offset=baseOffset+start;
  }finally{await file.close();}
 }
 async finalize(emit) {
  for (const cursor of this.sources.values()) {
   if (cursor.size > cursor.offset) {
    await emit({event:'provider_trace_gap',authority:'provider_reported',phase:'terminal_unread_bytes',outcome:'detected',source_offset:cursor.offset,unread_bytes:cursor.size-cursor.offset});
    cursor.offset=cursor.size;
   }
  }
 }
 async poll(root,emit,{maxRecords=128}={}){
  const deliver=async event=>{
   try{return await emit(event);}catch(cause){throw new ProviderTraceDeliveryError(cause);}
  };
  const budget={remaining:maxRecords};
  const rootHandle=await open(root,constants.O_RDONLY|constants.O_DIRECTORY|constants.O_NOFOLLOW);
  try {
   const rootRef='/proc/self/fd/'+rootHandle.fd;
   const entries=[];
   const listing=await opendir(rootRef,{bufferSize:32});
   for await(const entry of listing){entries.push(entry);if(entries.length>64)break;}
   if(entries.length>64)await deliver({event:'provider_trace_gap',authority:'provider_reported',phase:'bundle_limit',outcome:'detected'});
   for(const bundle of entries.slice(0,64)){
    if(budget.remaining===0)break;
    if(!bundle.isDirectory()||bundle.isSymbolicLink())continue;
    let directory;
    try {
     directory=await open(join(rootRef,bundle.name),constants.O_RDONLY|constants.O_DIRECTORY|constants.O_NOFOLLOW);
     await this.read('/proc/self/fd/'+directory.fd+'/trace.jsonl',deliver,join(root,bundle.name,'trace.jsonl'),budget);
    }catch(error){
     if(error instanceof ProviderTraceDeliveryError)throw error;
     if(error.code!=='ENOENT')await deliver({event:'provider_diagnostics_unavailable',authority:'provider_reported',phase:'trace_read',outcome:'unavailable',capability:id(error.code)??'trace_read_failed'});
    }
    finally{await directory?.close();}
   }
   return {limited:budget.remaining===0||entries.length>64};
  }finally{await rootHandle.close();}
 }
}
