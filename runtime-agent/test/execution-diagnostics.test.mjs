import assert from 'node:assert/strict';
import test from 'node:test';
import {startExecutionDiagnostics} from '../src/execution-diagnostics.mjs';
import {emitSnapshot} from '../src/resource-diagnostics.mjs';
import {createHash} from 'node:crypto';
import {mkdtemp,mkdir,writeFile,rm,stat} from 'node:fs/promises';
import {join} from 'node:path';
import {tmpdir} from 'node:os';

test('completed nested tool with pending outer callback warns without changing process ownership or deadline',async()=>{
 let now=Date.parse('2026-10-20T12:00:00Z');const deadline='2026-10-21T12:00:00Z';const events=[];
 const execution={id:'execution-1',status:'running',resource_state:'active',deadline_at:deadline,created_at:new Date(now).toISOString(),latest_cursor:270};
 const owner=startExecutionDiagnostics({executions:new Map([[execution.id,execution]]),stateDir:'/unavailable-fixture',now:()=>now,tickMillis:60000,staleMillis:300000,recordAudit:async(action,fields)=>events.push({action,...fields}),snapshot:async()=>({groups:[],processes:[],captured_at:new Date(now).toISOString()})});
 try {
 await owner.tick();now+=300001;await owner.tick();
 assert.equal(execution.status,'running');assert.equal(execution.deadline_at,deadline);assert.equal(execution.diagnostic_observation.observation_state,'no_recent_progress');
 assert.ok(events.some(e=>e.action==='diagnostic_incident'&&e.reason==='no_recent_progress'));
 const incidents=events.filter(e=>e.action==='diagnostic_incident').length;await owner.tick();assert.equal(events.filter(e=>e.action==='diagnostic_incident').length,incidents);
 execution.status='canceling';await owner.tick();assert.ok(events.some(e=>e.reason==='stop_requested'));
 }finally{await owner.close();}
});
test('large safe snapshots cross old field/event limits with complete checksummed multipart delivery',async()=>{
 const snapshot={processes:Array.from({length:500},(_,pid)=>({pid,state:'S',threads:10}))};const parts=[];
 const receipt=await emitSnapshot(snapshot,async(action,fields)=>parts.push({action,...fields}),{diagnosticID:'incident',executionID:'execution',reason:'stop_requested'});
 assert.ok(receipt.bytes>16384);assert.ok(parts.length>1);
 const raw=Buffer.concat(parts.sort((a,b)=>a.liveness.part_index-b.liveness.part_index).map(e=>Buffer.from(e.liveness.snapshot_data,'base64')));
 assert.deepEqual(JSON.parse(raw),snapshot);assert.equal(createHash('sha256').update(raw).digest('hex'),receipt.checksum);
 assert.ok(parts.every(e=>e.liveness.snapshot_data.length>512&&JSON.stringify(e).length<16384));
});

test('queued stop snapshot survives a fast durable drain and does not block its lifecycle owner',async()=>{
 const execution={id:'fast-stop',status:'running',created_at:new Date().toISOString()};const events=[];
 const owner=startExecutionDiagnostics({executions:new Map([[execution.id,execution]]),stateDir:'/unavailable-fixture',tickMillis:60000,
  snapshot:async()=>({groups:[],processes:[]}),recordAudit:async(action,fields)=>events.push({action,...fields})});
 try {
  owner.requestIncident(execution,'deadline_exceeded');execution.status='failed';execution.reason='deadline_exceeded';execution.resource_state='drained';
  await owner.tick();
  assert.ok(events.some(e=>e.action==='diagnostic_snapshot_part'&&e.resource_id===execution.id));
  assert.equal(execution.status,'failed');
 }finally{await owner.close();}
});

test('terminal-only workload is sampled and PID denial is detected at the observer cadence',async()=>{
 let now=100000,denials=0;const events=[];
 const owner=startExecutionDiagnostics({executions:new Map(),activeResources:()=>true,stateDir:'/unavailable-fixture',tickMillis:60000,
  now:()=>now,readDenials:async()=>denials,snapshot:async options=>({groups:[],processes:[],inventory_collected:options?.inventory}),
  recordAudit:async(action,fields)=>events.push({action,...fields})});
 try{await owner.tick();denials++;now+=1000;await owner.tick();assert.ok(events.some(e=>e.reason==='workload_pid_denial'));assert.ok(events.some(e=>e.reason==='periodic'));}
 finally{await owner.close();}
});

test('recovery replay of real trace bytes cannot renew semantic progress',async t=>{
 const now=Date.parse('2026-10-20T12:00:00Z'),previous=now-300001;
 const root=await mkdtemp(join(tmpdir(),'liveness-replay-'));t.after(()=>rm(root,{recursive:true,force:true}));await mkdir(join(root,'bundle'));
 await writeFile(join(root,'bundle','trace.jsonl'),JSON.stringify({schema_version:1,seq:1,wall_time_unix_ms:previous,thread_id:'recovered-thread',payload:{type:'tool_call_ended',tool_call_id:'nested-ended',status:'completed'}})+'\n');
 const execution={id:'recovered',status:'running',provider_trace_root:root,created_at:new Date(previous).toISOString(),diagnostic_observation:{last_progress_at:new Date(previous).toISOString()}};
 const events=[];const owner=startExecutionDiagnostics({executions:new Map([[execution.id,execution]]),now:()=>now,tickMillis:60000,stateDir:'/unavailable-fixture',snapshot:async()=>({groups:[],processes:[]}),recordAudit:async(action,fields)=>events.push({action,...fields})});
 try{await owner.tick();assert.equal(execution.diagnostic_observation.observation_state,'no_recent_progress');assert.ok(events.some(e=>e.reason==='no_recent_progress'));assert.equal(execution.status,'running');}
 finally{await owner.close();}
});

test('failed incident persistence remains pending after the execution drains', async () => {
 const execution = {id:'drained-before-export',status:'running',created_at:new Date().toISOString()};
 const events = [];
 let failSnapshot = true;
 let snapshots=0;
 const owner = startExecutionDiagnostics({
  executions:new Map([[execution.id,execution]]), stateDir:'/unavailable-fixture', tickMillis:60000,
  snapshot:async()=>({groups:[],processes:[],capture:++snapshots}),
  recordAudit:async(action, fields)=>{
   if(action==='diagnostic_snapshot_part'&&failSnapshot) throw Object.assign(new Error('disk full'),{code:'ENOSPC'});
   return events.push({action,...fields});
  },
 });
 try {
  owner.requestIncident(execution,'deadline_exceeded');
  execution.status='failed'; execution.resource_state='drained';
  await owner.tick();
  assert.equal(events.filter(e=>e.action==='diagnostic_snapshot_part').length,0);
  failSnapshot=false;
  await owner.tick();
  assert.ok(events.some(e=>e.action==='diagnostic_snapshot_part'&&e.reason==='deadline_exceeded'));
  assert.equal(snapshots,1,'retry must preserve the original OS evidence');
  assert.equal(execution.status,'failed');
 }finally{await owner.close();}
});

test('an unavailable audit journal cannot reject the diagnostics scheduler', async () => {
 const execution={id:'audit-outage',status:'running',created_at:new Date().toISOString()};
 const events=[];
 const unavailableReasons=[];
 let snapshots=0;
 let unavailable=true;
 const owner=startExecutionDiagnostics({
  executions:new Map([[execution.id,execution]]),stateDir:'/unavailable-fixture',tickMillis:60000,
  snapshot:async()=>({groups:[],processes:[],capture:++snapshots}),
  collectionFailed:reason=>unavailableReasons.push(reason),
  recordAudit:async(action,fields)=>{
   if(unavailable)throw Object.assign(new Error('disk full'),{code:'ENOSPC'});
   return events.push({action,...fields});
  },
 });
 try{
  owner.requestIncident(execution,'workload_pid_denial');
  await assert.doesNotReject(owner.tick());
  assert.deepEqual(unavailableReasons,['ENOSPC']);
  assert.equal(snapshots,1,'capture OS evidence before waiting for the journal to recover');
  execution.status='failed'; execution.resource_state='drained';
  unavailable=false;
  await owner.tick();
  assert.ok(events.some(e=>e.action==='diagnostic_snapshot_part'&&e.reason==='workload_pid_denial'));
  assert.equal(snapshots,1,'journal recovery must not replace the original snapshot');
  assert.equal(execution.status,'failed');
 }finally{await owner.close();}
});

for (const rejected of ['provider_tool_call_ended','provider_diagnostics_capability','provider_diagnostics_ready']) {
 test(`terminal provider trace survives the production null acknowledgment for ${rejected}`, async t => {
  const root=await mkdtemp(join(tmpdir(),'terminal-provider-ack-'));
  t.after(()=>rm(root,{recursive:true,force:true}));
  await mkdir(join(root,'bundle'));
  await writeFile(join(root,'bundle','trace.jsonl'),JSON.stringify({schema_version:1,seq:1,
   wall_time_unix_ms:Date.now(),payload:{type:'tool_call_ended',tool_call_id:'nested',status:'completed'}})+'\n');
  const execution={id:'terminal-trace',status:'succeeded',resource_state:'drained',provider_trace_root:root};
  const events=[];
  let reject=true;
  const owner=startExecutionDiagnostics({executions:new Map([[execution.id,execution]]),
   stateDir:'/unavailable-fixture',tickMillis:60000,readDenials:async()=>0,
   snapshot:async()=>({groups:[],processes:[]}),
   recordAudit:async(action,fields)=>{
    if(action===rejected&&reject)return null;
    return events.push({action,...fields});
   }});
  t.after(()=>owner.close());
  await owner.tick();
  assert.notEqual(execution.diagnostic_observation.trace_finalized,true);
  assert.ok((await stat(root)).isDirectory(),'unconfirmed evidence must retain its source');
  assert.ok(events.some(e=>e.action==='diagnostic_collection_failed'&&e.reason==='provider_trace_delivery_unconfirmed'));
  assert.ok(!events.some(e=>e.action==='diagnostic_incident_resolved'));
  assert.ok(!events.some(e=>e.action==='provider_diagnostics_unavailable'),'a sink failure is not a provider read failure');
  reject=false;
  await owner.tick();
  assert.equal(execution.diagnostic_observation.trace_finalized,true);
  for(const action of ['provider_tool_call_ended','provider_diagnostics_capability','provider_diagnostics_ready']) {
   assert.ok(events.some(e=>e.action===action),action+' must be durably accepted before retirement');
  }
  await assert.rejects(stat(root),{code:'ENOENT'});
 });
}

test('provider diagnostics unavailability is reported once per execution and reason with a suppressed-repeat count', async t => {
 let now=Date.parse('2026-11-04T00:00:00Z');
 const root=await mkdtemp(join(tmpdir(),'provider-unavailable-'));
 t.after(()=>rm(root,{recursive:true,force:true}));
 await mkdir(join(root,'bundle'));
 // A newer provider trace schema makes every record unsupported.
 const records=Array.from({length:300},(_,index)=>JSON.stringify({schema_version:2,seq:index+1,payload:{type:'inference_started'}}));
 await writeFile(join(root,'bundle','trace.jsonl'),records.join('\n')+'\n');
 const execution={id:'unsupported-schema',status:'running',provider_trace_root:root,created_at:new Date(now).toISOString()};
 let cleanupFailures=5;
 const events=[];
 const owner=startExecutionDiagnostics({executions:new Map([[execution.id,execution]]),now:()=>now,tickMillis:60000,
  stateDir:'/unavailable-fixture',snapshot:async()=>({groups:[],processes:[]}),recordAudit:async(action,fields)=>events.push({action,...fields}),
  cleanupTrace:async path=>{
   if(cleanupFailures-->0)throw Object.assign(new Error('trace busy'),{code:'EBUSY'});
   await rm(path,{recursive:true,force:true});
  }});
 t.after(()=>owner.close());
 for(let tick=0;tick<5;tick++){await owner.tick();now+=5000;}
 execution.status='succeeded';execution.reason='completed';
 for(let tick=0;tick<7;tick++)await owner.tick();
 assert.equal(execution.diagnostic_observation.trace_finalized,true);
 const reported=events.filter(e=>e.action==='provider_diagnostics_unavailable')
  .map(e=>[e.reason||`${e.liveness.phase}:${e.liveness.capability}`,e.outcome,e.liveness.dropped_count??0]);
 assert.deepEqual(reported,[
  ['trace_decode:unsupported_trace_schema','unavailable',0],
  ['trace_initialization_unconfirmed','unavailable',0],
  ['EBUSY','unavailable',0],
  ['trace_decode:unsupported_trace_schema','suppressed',299],
  ['EBUSY','suppressed',4],
 ]);
});

function liveDiagnostics(){
 const clock={now:Date.parse('2026-11-03T07:10:53Z')};const events=[];
 const execution={id:'pair-process',status:'running',resource_state:'active',live_input:true,created_at:new Date(clock.now).toISOString(),latest_cursor:0};
 const owner=startExecutionDiagnostics({executions:new Map([[execution.id,execution]]),stateDir:'/unavailable-fixture',now:()=>clock.now,tickMillis:60000,staleMillis:300000,recordAudit:async(action,fields)=>events.push({action,...fields}),snapshot:async()=>({groups:[],processes:[],captured_at:new Date(clock.now).toISOString()})});
 const stalls=()=>events.filter(e=>e.action==='diagnostic_incident'&&e.reason==='no_recent_progress').length;
 return {clock,execution,owner,stalls};
}

test('a working pair process makes progress through its input and output, without a provider trace',async()=>{
 const {clock,execution,owner,stalls}=liveDiagnostics();
 try{
 await owner.tick();
 for(let minute=0;minute<7;minute++){owner.observeLiveActivity(execution,minute===0?'input':'output');clock.now+=60_000;await owner.tick();}
 assert.equal(stalls(),0);assert.equal(execution.diagnostic_observation.observation_state,'progressing');
 assert.equal(execution.diagnostic_observation.last_progress_at,new Date(clock.now-60_000).toISOString());
 }finally{await owner.close();}
});

const row=value=>Buffer.from(JSON.stringify(value)+'\n');
const claudeTurn=row({type:'user',message:{role:'user',content:'review this'}});
const claudeResult=row({type:'result',subtype:'success',result:'done'});

test('a pair process waiting for its next message is idle, while unanswered input still stalls',async()=>{
 const {clock,execution,owner,stalls}=liveDiagnostics();
 try{
 // A Claude turn ends with its result row, here split across two chunks.
 owner.observeLiveActivity(execution,'input',claudeTurn);owner.observeLiveActivity(execution,'output',row({type:'assistant'}));
 owner.observeLiveActivity(execution,'output',claudeResult.subarray(0,9));owner.observeLiveActivity(execution,'output',claudeResult.subarray(9));
 clock.now+=60*60_000;await owner.tick();
 assert.equal(stalls(),0,'an idle Claude pair process was reported as stalled');
 // A Codex handshake request is answered by its response; no turn runs.
 owner.observeLiveActivity(execution,'input',row({id:1,method:'initialize'}));owner.observeLiveActivity(execution,'output',row({id:1,result:{}}));
 clock.now+=60*60_000;await owner.tick();
 assert.equal(stalls(),0,'an idle Codex pair process was reported as stalled');
 owner.observeLiveActivity(execution,'input',row({id:2,method:'turn/start'}));
 for(const value of [{id:2,result:{}},{method:'turn/started'},{method:'turn/completed'}])owner.observeLiveActivity(execution,'output',row(value));
 clock.now+=60*60_000;await owner.tick();
 assert.equal(stalls(),0,'a completed Codex turn was reported as stalled');
 clock.now+=60*60_000;await owner.tick();
 assert.equal(stalls(),0,'an idle pair process was reported as stalled');
 owner.observeLiveActivity(execution,'input');clock.now+=300_001;await owner.tick();
 assert.equal(stalls(),1);assert.equal(execution.diagnostic_observation.observation_state,'no_recent_progress');
 }finally{await owner.close();}
});

// A turn that started and printed something, then hangs, is stalled: its
// output renews the clock but does not end the turn.
for(const [agent,input,outputs] of [
 ['Claude',claudeTurn,[{type:'system',subtype:'init'},{type:'assistant',message:{content:[{type:'text',text:'Looking'}]}}]],
 ['Codex',row({id:3,method:'turn/start'}),[{id:3,result:{}},{method:'turn/started'},{method:'item/agentMessage/delta',params:{delta:'Looking'}}]],
])test(`a started ${agent} turn with partial output that then stalls raises no_recent_progress`,async()=>{
 const {clock,execution,owner,stalls}=liveDiagnostics();
 try{
 owner.observeLiveActivity(execution,'input',input);
 for(const value of outputs)owner.observeLiveActivity(execution,'output',row(value));
 owner.observeLiveActivity(execution,'output',Buffer.from('{"type":"context"}'),'claude');
 clock.now+=300_000;await owner.tick();
 assert.equal(stalls(),0,'stalled before the progress bound');
 clock.now+=1;await owner.tick();
 assert.equal(stalls(),1);assert.equal(execution.diagnostic_observation.observation_state,'no_recent_progress');
 }finally{await owner.close();}
});

// One boundary normalization with per-operation start times.
function ordinaryDiagnostics(fields={}){
 const clock={now:Date.parse('2026-11-05T00:23:56Z')};const events=[];
 const execution={id:'claude-turn',status:'running',resource_state:'active',created_at:new Date(clock.now).toISOString(),latest_cursor:0,...fields};
 const executions=new Map([[execution.id,execution]]);
 const start=()=>startExecutionDiagnostics({executions,stateDir:'/unavailable-fixture',now:()=>clock.now,tickMillis:60000,staleMillis:300000,recordAudit:async(action,fields)=>events.push({action,...fields}),snapshot:async()=>({groups:[],processes:[],captured_at:new Date(clock.now).toISOString()})});
 const stalls=()=>events.filter(e=>e.action==='diagnostic_incident'&&e.reason==='no_recent_progress').length;
 return {clock,execution,executions,owner:start(),start,stalls};
}
const toolUse=(...ids)=>row({type:'assistant',message:{content:ids.map(id=>({type:'tool_use',id,name:'Bash',input:{command:'go build ./...'}}))}});
const toolResult=id=>row({type:'user',message:{content:[{type:'tool_result',tool_use_id:id,content:'ok'}]}});

test('a long Claude tool is a running command with a fixed start, not a stall',async()=>{
 const {clock,execution,owner,stalls}=ordinaryDiagnostics();
 try{
  owner.observeLiveActivity(execution,'output',row({type:'system',subtype:'init'}));
  const started=new Date(clock.now).toISOString();
  owner.observeLiveActivity(execution,'output',toolUse('toolu_build'));
  for(let minute=0;minute<12;minute++){clock.now+=60_000;await owner.tick();}
  assert.equal(stalls(),0);
  const observation=execution.diagnostic_observation;
  assert.equal(observation.pending_boundary,'provider_tool_pending');
  assert.equal(observation.pending_since,started);
  assert.deepEqual(observation.pending_operations,[{boundary:'provider_tool_pending',started_at:started}]);
  assert.equal(observation.observation_state,'progressing');
  assert.ok(!JSON.stringify(observation).includes('toolu_build')&&!JSON.stringify(observation).includes('go build'),'identities and inputs stay internal');
  owner.observeLiveActivity(execution,'output',toolResult('toolu_build'));
  assert.equal(observation.pending_boundary,'provider_boundary_unobservable');
  assert.equal(observation.pending_since,undefined);assert.equal(observation.pending_operations,undefined);
  clock.now+=300_001;await owner.tick();
  assert.equal(stalls(),1,'no observable boundary and no events still stalls');
  assert.equal(observation.observation_state,'no_recent_progress');
 }finally{await owner.close();}
});

test('a Claude turn longer than the progress bound with events is not reported as stalled',async()=>{
 const {clock,execution,owner,stalls}=ordinaryDiagnostics();
 try{
  await owner.tick();
  for(let minute=0;minute<8;minute++){owner.observeLiveActivity(execution,'output',row({type:'assistant',message:{content:[{type:'text',text:'Working'}]}}));clock.now+=60_000;await owner.tick();}
  assert.equal(stalls(),0);assert.equal(execution.diagnostic_observation.observation_state,'progressing');
  assert.equal(execution.diagnostic_observation.last_progress_at,new Date(clock.now-60_000).toISOString());
  // Plain output of an ordinary execution and Claude context events are not Claude progress rows.
  owner.observeLiveActivity(execution,'output',Buffer.from('plain build output\n'));owner.observeLiveActivity(execution,'output',Buffer.from('{"type":"context"}'),'claude');
  clock.now+=300_000;await owner.tick();assert.equal(stalls(),1);
 }finally{await owner.close();}
});

test('parallel Claude tools keep their own start times; a replayed start and a result do the right thing',async()=>{
 const {clock,execution,owner}=ordinaryDiagnostics();
 try{
  const first=new Date(clock.now).toISOString();
  owner.observeLiveActivity(execution,'output',toolUse('toolu_a'));
  clock.now+=30_000;const second=new Date(clock.now).toISOString();
  owner.observeLiveActivity(execution,'output',toolUse('toolu_b'));
  const observation=execution.diagnostic_observation;
  assert.equal(observation.pending_since,first,'a parallel start does not reset the pending one');
  clock.now+=30_000;owner.observeLiveActivity(execution,'output',toolUse('toolu_a','toolu_b'));
  assert.equal(observation.pending_since,first,'a repeated start does not change its time');
  assert.deepEqual(observation.pending_operations.map(op=>op.started_at),[first,second]);
  owner.observeLiveActivity(execution,'output',toolResult('toolu_a'));
  assert.equal(observation.pending_boundary,'provider_tool_pending');
  assert.equal(observation.pending_since,second,'finishing one keeps the other and its start');
  owner.observeLiveActivity(execution,'output',toolResult('toolu_unknown'));assert.equal(observation.pending_since,second);
  owner.observeLiveActivity(execution,'output',row({type:'result',subtype:'success'}));
  assert.equal(observation.pending_boundary,'provider_boundary_unobservable');assert.equal(observation.pending_since,undefined);
 }finally{await owner.close();}
});

test('pending start times survive the persisted execution record and a runtime restart',async()=>{
 const fixture=ordinaryDiagnostics();
 const started=new Date(fixture.clock.now).toISOString();
 fixture.owner.observeLiveActivity(fixture.execution,'output',toolUse('toolu_long'));
 await fixture.owner.close();
 const restored=JSON.parse(JSON.stringify(fixture.execution));fixture.executions.set(restored.id,restored);
 const owner=fixture.start();
 try{
  fixture.clock.now+=10*60_000;
  owner.observeLiveActivity(restored,'output',toolUse('toolu_long'));await owner.tick();
  assert.equal(restored.diagnostic_observation.pending_since,started);assert.equal(fixture.stalls(),0);
  owner.observeLiveActivity(restored,'output',toolResult('toolu_long'));assert.equal(restored.diagnostic_observation.pending_since,undefined);
 }finally{await owner.close();}
});

test('a live Codex app-server tool item is a running command; a completed turn ends it',async()=>{
 const {clock,execution,owner,stalls}=liveDiagnostics();
 try{
  owner.observeLiveActivity(execution,'input',row({id:3,method:'turn/start'}));
  const started=new Date(clock.now).toISOString();
  for(const value of [{id:3,result:{}},{method:'turn/started'},{method:'item/started',params:{item:{type:'commandExecution',id:'call_build',command:'go build ./...'}}},{method:'item/started',params:{item:{type:'reasoning',id:'r1'}}}])owner.observeLiveActivity(execution,'output',row(value));
  clock.now+=10*60_000;await owner.tick();
  assert.equal(stalls(),0);assert.equal(execution.diagnostic_observation.pending_since,started);
  owner.observeLiveActivity(execution,'output',row({method:'item/completed',params:{item:{type:'commandExecution',id:'call_build'}}}));
  assert.equal(execution.diagnostic_observation.pending_since,undefined);
  owner.observeLiveActivity(execution,'output',row({method:'item/started',params:{item:{type:'mcpToolCall',id:'call_mcp'}}}));
  owner.observeLiveActivity(execution,'output',row({method:'turn/completed',params:{turn:{status:'completed'}}}));
  assert.equal(execution.diagnostic_observation.pending_boundary,'provider_boundary_unobservable');
 }finally{await owner.close();}
});

async function codexTrace(t,payloads){
 const root=await mkdtemp(join(tmpdir(),'boundary-trace-'));t.after(()=>rm(root,{recursive:true,force:true}));await mkdir(join(root,'bundle'));
 await writeFile(join(root,'bundle','trace.jsonl'),payloads.map(([at,payload],index)=>JSON.stringify({schema_version:1,seq:index+1,wall_time_unix_ms:at,thread_id:'thread',payload})+'\n').join(''));
 return root;
}

test('a long Codex tool from the provider trace is a running command with its provider start time',async t=>{
 const fixture=ordinaryDiagnostics();await fixture.owner.close();
 const started=fixture.clock.now;
 const root=await codexTrace(t,[[started,{type:'inference_started',inference_call_id:'inference-1'}],[started+1000,{type:'inference_completed',inference_call_id:'inference-1',status:'completed'}],[started+2000,{type:'tool_call_started',tool_call_id:'call-1'}]]);
 fixture.execution.provider_trace_root=root;
 const owner=fixture.start();
 try{
  for(let minute=0;minute<10;minute++){fixture.clock.now+=60_000;await owner.tick();}
  assert.equal(fixture.stalls(),0);
  assert.equal(fixture.execution.diagnostic_observation.pending_boundary,'provider_tool_pending');
  assert.equal(fixture.execution.diagnostic_observation.pending_since,new Date(started+2000).toISOString());
 }finally{await owner.close();}
 // A replay of the same trace after a restart keeps the start time.
 const restored=JSON.parse(JSON.stringify(fixture.execution));fixture.executions.set(restored.id,restored);
 const again=fixture.start();
 try{await again.tick();assert.equal(restored.diagnostic_observation.pending_since,new Date(started+2000).toISOString());assert.equal(fixture.stalls(),0);}
 finally{await again.close();}
});

test('a long Codex model request is waiting for the model and still reports no events',async t=>{
 const fixture=ordinaryDiagnostics();await fixture.owner.close();
 const started=fixture.clock.now;
 fixture.execution.provider_trace_root=await codexTrace(t,[[started,{type:'inference_started',inference_call_id:'inference-1'}]]);
 const owner=fixture.start();
 try{
  await owner.tick();
  assert.equal(fixture.execution.diagnostic_observation.pending_boundary,'provider_model_request_pending');
  assert.equal(fixture.execution.diagnostic_observation.pending_since,new Date(started).toISOString());
  fixture.clock.now+=300_001;await owner.tick();
  assert.equal(fixture.stalls(),1);
  assert.equal(fixture.execution.diagnostic_observation.pending_boundary,'provider_model_request_pending');
  assert.equal(fixture.execution.diagnostic_observation.pending_since,new Date(started).toISOString());
 }finally{await owner.close();}
});
