import assert from 'node:assert/strict';
import test from 'node:test';
import { mkdtemp, mkdir, writeFile, appendFile, rename, symlink, rm } from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {ProviderTraceTail,ProviderTraceDeliveryError,decodeProviderRecord} from '../src/provider-trace.mjs';
const row=(seq,type,extra={})=>({schema_version:1,seq,wall_time_unix_ms:Date.now(),thread_id:'thread-1',codex_turn_id:'turn-1',payload:{type,...extra}});
test('trace decoding exports only real allowlisted boundaries and nested identities',()=>{
 const decoded=decodeProviderRecord(row(3,'tool_call_started',{tool_call_id:'nested-1',model_visible_call_id:'outer-1',requester:{type:'code_cell',runtime_cell_id:'cell-1'},source_js:'SOURCE_CANARY',invocation_payload:{path:'TOKEN_CANARY'},error:'SECRET_CANARY',summary:{command:'PROMPT_CANARY'}}));
 assert.equal(decoded.cell_id,'cell-1');assert.equal(decoded.nested_call_id,'nested-1');assert.equal(decoded.boundary,'provider_boundary_unobservable');assert.equal(decoded.authority,'provider_reported');
 assert.equal(decodeProviderRecord(row(4,'root_completed')),null);
 const wire=JSON.stringify(decoded);for(const value of ['SOURCE_CANARY','TOKEN_CANARY','SECRET_CANARY','PROMPT_CANARY'])assert.ok(!wire.includes(value));
 assert.equal(decodeProviderRecord({...row(3,'code_cell_ended'),schema_version:2}),null);
 const child=decodeProviderRecord(row(5,'agent_result_observed',{edge_id:'edge-1',child_thread_id:'child-thread',child_codex_turn_id:'child-turn',parent_thread_id:'parent-thread',message:'REASONING_CANARY',carried_payload:{path:'SOURCE_CANARY'}}));
 assert.equal(child.child_thread_id,'child-thread');assert.equal(child.child_turn_id,'child-turn');assert.equal(child.parent_thread_id,'parent-thread');assert.equal(child.edge_id,'edge-1');assert.ok(!JSON.stringify(child).includes('CANARY'));
});
test('partial records, malformed lines, rotation and symlinks preserve offsets and explicit gaps',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-trace-'));t.after(()=>rm(root,{recursive:true,force:true}));await mkdir(join(root,'bundle'));
 const path=join(root,'bundle','trace.jsonl');const first=JSON.stringify(row(1,'code_cell_started',{runtime_cell_id:'cell',model_visible_call_id:'outer'}));
 await writeFile(path,first.slice(0,20));const events=[];const tail=new ProviderTraceTail();const emit=event=>events.push(event);
 await tail.poll(root,emit);assert.equal(events.length,0);
 await appendFile(path,first.slice(20)+'\ninvalid\n'+JSON.stringify(row(3,'code_cell_initial_response',{status:'yielded',runtime_cell_id:'cell'}))+'\n');
 await tail.poll(root,emit);assert.equal(events[0].event,'provider_code_cell_started');assert.ok(events.some(e=>e.event==='provider_trace_invalid'));assert.ok(events.some(e=>e.event==='provider_trace_gap'));assert.equal(events.at(-1).outcome,'yielded');
 const count=events.length;await tail.poll(root,emit);assert.equal(events.length,count,'replayed bytes counted as progress');
 await rename(path,path+'.old');await writeFile(path,JSON.stringify(row(1,'code_cell_ended',{runtime_cell_id:'cell',status:'completed'}))+'\n');await tail.poll(root,emit);
 assert.ok(events.slice(count).some(e=>e.event==='provider_trace_gap'));assert.equal(events.at(-1).outcome,'completed');
 await rm(path);await symlink(path+'.old',path);await tail.poll(root,emit);assert.equal(events.at(-1).event,'provider_diagnostics_unavailable');
 await symlink(join(root,'bundle'),join(root,'unsafe'));await tail.poll(root,emit);
 const links=events.filter(e=>e.capability==='ELOOP');assert.ok(links.length>=1);
});

test('a trace burst consumes a finite record budget and resumes exact bytes without invented progress',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-trace-budget-'));t.after(()=>rm(root,{recursive:true,force:true}));await mkdir(join(root,'bundle'));
 await writeFile(join(root,'bundle','trace.jsonl'),Array.from({length:6},(_,index)=>JSON.stringify(row(index+1,'tool_call_ended',{tool_call_id:'nested-'+index,status:'completed'}))).join('\n')+'\n');
 const events=[],tail=new ProviderTraceTail();
 for(let turn=0;turn<3;turn++){
  const before=events.length;await tail.poll(root,event=>events.push(event),{maxRecords:2});
  assert.equal(events.length-before,2);
 }
 assert.deepEqual(events.map(event=>event.source_sequence),[1,2,3,4,5,6]);
 await tail.poll(root,event=>events.push(event));assert.equal(events.length,6);
 await appendFile(join(root,'bundle','trace.jsonl'),'{"unfinished":');await tail.poll(root,event=>events.push(event));
 await tail.finalize(event=>events.push(event));assert.equal(events.at(-1).phase,'terminal_unread_bytes');assert.ok(events.at(-1).unread_bytes>0);
});

test('a failed handoff retries only unaccepted bytes and preserves the source error distinction',async t=>{
 const root=await mkdtemp(join(tmpdir(),'provider-handoff-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await mkdir(join(root,'bundle'));
 const records=[JSON.stringify(row(1,'tool_call_started')),JSON.stringify(row(2,'tool_call_ended')),
  JSON.stringify({...row(3,'code_cell_ended'),schema_version:2}),'invalid'];
 const path=join(root,'bundle','trace.jsonl');
 await writeFile(path,records.join('\n')+'\n');
 const tail=new ProviderTraceTail(),events=[];
 let rejected='provider_tool_call_ended';
 const emit=event=>{
  if(event.event===rejected)throw Object.assign(new Error('sink unavailable'),{code:'ENOSPC'});
  events.push(event);
 };
 for(const action of ['provider_tool_call_ended','provider_diagnostics_unavailable','provider_trace_invalid']) {
  rejected=action;
  await assert.rejects(tail.poll(root,emit),error=>error instanceof ProviderTraceDeliveryError&&error.cause.code==='ENOSPC');
 }
 rejected='';await tail.poll(root,emit);await tail.poll(root,emit);
 assert.deepEqual(events.map(e=>e.event),['provider_tool_call_started','provider_tool_call_ended','provider_diagnostics_unavailable','provider_trace_invalid']);
 assert.equal(tail.sources.get(path).offset,Buffer.byteLength(records.join('\n')+'\n'));
 assert.ok(!events.some(e=>e.event==='provider_trace_gap'),'retry must not invent a source-sequence gap');
});
