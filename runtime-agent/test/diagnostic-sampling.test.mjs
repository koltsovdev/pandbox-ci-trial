import assert from 'node:assert/strict';
import test from 'node:test';
import {startExecutionDiagnostics} from '../src/execution-diagnostics.mjs';
import {emitSnapshot, PERIODIC_SNAPSHOT_BYTES} from '../src/resource-diagnostics.mjs';
import {createDiagnosticSampling} from '../src/diagnostic-sampling.mjs';

const psi='some avg10=54.00 avg60=20.00 avg300=5.00 total=1200';
const fixture=now=>({captured_at:new Date(now()).toISOString(),complete:true,processes:[],
 groups:[{group:'sandbox',fields:{'cpu.pressure':{some:{avg10:54,total:1200},full:{avg10:40,total:800}},'memory.current':3e9}}]});
// Reassembles every delivered snapshot; sampling metadata lives in the snapshot.
function snapshots(events){
 const parts=new Map();
 for(const event of events.filter(e=>e.action==='diagnostic_snapshot_part')){
  const list=parts.get(event.liveness.snapshot_id)??[];list[event.liveness.part_index]=event.liveness;parts.set(event.liveness.snapshot_id,list);
 }
 return [...parts.values()].map(list=>({...JSON.parse(Buffer.concat(list.map(p=>Buffer.from(p.snapshot_data,'base64')))),part0:list[0]}));
}
function sampler(){
 const clock={now:1_800_000_000_000,active:true},events=[];
 const owner=startExecutionDiagnostics({executions:new Map(),activeResources:()=>clock.active,stateDir:'/unavailable-fixture',tickMillis:3_600_000,
  now:()=>clock.now,readDenials:async()=>0,snapshot:async()=>fixture(()=>clock.now),recordAudit:async(action,fields)=>{events.push({action,...fields});return {};}});
 return {clock,events,owner,gaps:()=>events.filter(e=>e.action==='diagnostic_sampling_gap')};
}

test('a sampler tick gap emits one gap event with the uncovered interval and the pressure right after it',async()=>{
 const {clock,events,owner,gaps}=sampler();
 try{
  await owner.tick();
  clock.now+=30_000;await owner.tick();
  const resumedAt=clock.now+126_000;clock.now=resumedAt;await owner.tick();
  const [first,second,third]=snapshots(events);
  assert.equal(first.sampling.continuity,'first_sample');assert.equal(first.sampling.sample_interval_ms,'unavailable');
  assert.ok(first.part0.projection_unavailable.includes('sample_interval_ms')&&first.part0.projection_unavailable.includes('tick_lag_ms'));
  assert.equal(first.part0.projection.sample_interval_ms,undefined,'an unavailable interval is not 0');
  assert.equal(second.sampling.sample_interval_ms,30_000);assert.equal(second.sampling.tick_lag_ms,0);assert.equal(second.part0.projection.tick_lag_ms,0);
  assert.equal(third.sampling.sample_interval_ms,126_000);assert.equal(third.sampling.tick_lag_ms,96_000);assert.equal(third.sampling.skipped_ticks,0);
  assert.equal(third.part0.projection.sample_expected_interval_ms,30_000);assert.equal(typeof third.part0.projection.sample_duration_ms,'number');
  const [gap]=gaps();assert.equal(gaps().length,1);
  assert.equal(gap.reason,'sampling_gap');assert.equal(gap.liveness.uncovered_interval,'bounded');
  assert.equal(gap.liveness.uncovered_from,new Date(resumedAt-126_000).toISOString());assert.equal(gap.liveness.uncovered_until,new Date(resumedAt).toISOString());
  assert.equal(gap.liveness.projection.sandbox_cpu_pressure_some_avg10,54);assert.equal(gap.liveness.projection.tick_lag_ms,96_000);
  assert.ok(events.indexOf(gap)<events.findLastIndex(e=>e.action==='diagnostic_snapshot_part'));
  clock.now+=30_000;await owner.tick();assert.equal(gaps().length,1,'a gap is reported once');
 }finally{await owner.close();}
});

test('the first snapshot after idle is not a gap and a quiet runtime emits nothing',async()=>{
 const {clock,events,owner,gaps}=sampler();
 try{
  await owner.tick();clock.active=false;
  for(let i=0;i<40;i++){clock.now+=5_000;await owner.tick();}
  assert.equal(snapshots(events).length,1,'idle runtime sampled');
  clock.active=true;await owner.tick();
  assert.equal(gaps().length,0);
  const resumed=snapshots(events).at(-1);assert.equal(resumed.sampling.continuity,'resumed_after_idle');assert.equal(resumed.sampling.tick_lag_ms,'unavailable');
 }finally{await owner.close();}
});

test('ticks refused by a busy collection are counted on the sample they delayed',async()=>{
 const clock={now:1_800_000_000_000},events=[];let release,calls=0;
 const owner=startExecutionDiagnostics({executions:new Map(),activeResources:()=>true,stateDir:'/unavailable-fixture',tickMillis:3_600_000,now:()=>clock.now,readDenials:async()=>0,
  snapshot:async()=>{if(++calls===2)await new Promise(resolve=>{release=resolve;});return fixture(()=>clock.now);},recordAudit:async(action,fields)=>{events.push({action,...fields});return {};}});
 try{
  await owner.tick();clock.now+=30_000;
  const stuck=owner.tick();await new Promise(resolve=>setImmediate(resolve));
  for(let i=0;i<120;i++){clock.now+=1_000;await owner.tick();}
  release();await stuck;clock.now+=1_000;await owner.tick();
  const last=snapshots(events).at(-1);
  assert.equal(last.sampling.skipped_ticks,120);assert.equal(last.sampling.sample_interval_ms,121_000);
  assert.equal(events.filter(e=>e.action==='diagnostic_sampling_gap').length,1);
 }finally{await owner.close();}
});

test('an intentional cadence change is not a gap, while a gap at the intense cadence is',async()=>{
 const clock={now:1_800_000_000_000},events=[];
 const sampling=createDiagnosticSampling({now:()=>clock.now,readDenials:async()=>0,role:'workspace',snapshot:async()=>fixture(()=>clock.now),
  recordAudit:async(action,fields)=>{events.push({action,...fields});return {};}});
 const step=async ms=>{clock.now+=ms;await sampling.sample([],true,async()=>{});};
 const gaps=()=>events.filter(e=>e.action==='diagnostic_sampling_gap').length;
 await step(0);await step(4_000);assert.equal(snapshots(events).length,1,'baseline cadence is 30 s');
 sampling.intensify();await step(1_000);await step(5_000);
 assert.equal(snapshots(events).at(-1).sampling.sample_expected_interval_ms,5_000);
 for(let i=0;i<12;i++)await step(5_000);
 await step(30_000);
 assert.equal(snapshots(events).at(-1).sampling.sample_expected_interval_ms,30_000,'intense window ended');await step(30_000);
 assert.equal(gaps(),0,'30 s to 5 s and back are intentional');
 assert.equal(snapshots(events).at(-1).sampling.tick_lag_ms,0);
 sampling.intensify();await step(5_000);await step(5_000);await step(21_000);
 assert.equal(gaps(),1,'21 s at the 5 s cadence exceeds three periods of lag');
});


test('a large periodic inventory fits one part and retains the indexed projection',async()=>{
 const sample=fixture(()=>1_800_000_000_000);
 sample.processes=Array.from({length:256},(_,pid)=>({pid,threads:Array(128).fill({state:'S',wchan:'futex_wait'})}));
 const events=[];
 const emit=async(action,fields)=>events.push({action,...fields});
 const result=await emitSnapshot(sample,emit);
 assert.equal(result.part_count,1);
 assert.ok(result.bytes<=PERIODIC_SNAPSHOT_BYTES);
 const [periodic]=snapshots(events);
 assert.equal(periodic.inventory_truncated,true);
 assert.equal(periodic.part0.projection.sandbox_memory_current_bytes,3e9);
 events.length=0;
 const incident=await emitSnapshot(sample,emit,{reason:'workload_pid_denial'});
 assert.ok(incident.part_count>1);
 assert.equal(snapshots(events)[0].processes.length,256);
});

test('the sampled sandbox oom_kill count is kept for the keepalive, an unreadable one is not',async()=>{
 const clock={now:1_800_000_000_000};let events={oom_kill:2};
 const sampling=createDiagnosticSampling({now:()=>clock.now,readDenials:async()=>0,role:'workspace',recordAudit:async()=>({}),
  snapshot:async()=>{const sample=fixture(()=>clock.now);sample.groups[0].fields['memory.events']=events;return sample;}});
 assert.equal(sampling.oomKills(),undefined,'nothing before the first sample');
 await sampling.sample([],true,async()=>{});assert.equal(sampling.oomKills(),2);
 events={unavailable:'ENOENT'};clock.now+=30_000;await sampling.sample([],true,async()=>{});
 assert.equal(sampling.oomKills(),undefined,'an unreadable count is not the previous one');
});
