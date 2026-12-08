import {test} from 'node:test';
import assert from 'node:assert/strict';
import {mkdtemp, mkdir, writeFile, readFile, rm, symlink, open, appendFile, rename} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {parseHistory,readHistories} from './history.mjs';
import {readClaudeHistories} from './claude_history.mjs';
import {maxTranscriptReadBytes} from './native_jsonl.mjs';
const id='aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa';
const meta={type:'session_meta',payload:{id,source:'exec'}};
const event=(type,fields={})=>({type:'event_msg',timestamp:'2026-10-26T12:00:00Z',payload:{type,...fields}});
const lines=rows=>rows.map(JSON.stringify).join('\n')+'\n';
test('Codex 0.164 typed items provide visible history once; tool output leaves evidence alone',async()=>{
 const fixture=await readFile(new URL('./fixtures/codex-0164.jsonl',import.meta.url),'utf8');
 const value=parseHistory(fixture);
 assert.deepEqual(value.recent.map(m=>[m.role,m.text]),[['User','Fix login'],['Assistant','Login fixed; tests pass.']]);
 assert.equal(value.completed.length,1);assert.equal(value.state,'idle');
 const tool={type:'event_msg',timestamp:'2026-10-26T12:01:00Z',payload:{type:'item_completed',item:{type:'CommandExecution',id:'tool-2',aggregated_output:'PRIVATE_TOOL_OUTPUT'}}};
 const refreshed=parseHistory(fixture+lines([tool]));
 assert.deepEqual(refreshed,value);
});
test('active bound tool work advances the idle clock without adding prompt text', () => {
 const active=lines([meta,event('task_started',{turn_id:'active'}),event('user_message',{message:'Run the checks'})]);
 const tool=event('exec_command_end',{turn_id:'active',output:'PRIVATE_TOOL_OUTPUT'});
 tool.timestamp='2026-10-26T12:29:59Z';
 const value=parseHistory(active+lines([tool]));
 assert.equal(value.state,'busy');
 assert.equal(value.last_event,'2026-10-26T12:29:59.000Z');
 assert.deepEqual(value.recent.map(m=>m.text),['Run the checks']);
 assert.deepEqual(value.completed,[]);
});
test('only successful completed turns count; tools and reasoning never enter the prompt',()=>{
 const rows=[meta,event('user_message',{message:'Исправить вход'}),event('task_started'),event('exec_command_end',{output:'PRIVATE_TOOL_OUTPUT'}),event('agent_reasoning',{text:'PRIVATE_REASONING'}),event('agent_message',{message:'Исправлено, тесты не запускались'}),event('task_complete',{turn_id:'a'}),event('task_complete',{turn_id:'a'}),event('task_complete',{turn_id:'b',error:{message:'failed'}})];
 const value=parseHistory(lines(rows)+'{"partial":');
 assert.equal(value.completed.length,1);assert.equal(value.state,'unknown');
 assert.match(value.recent.at(-1).text,/тесты не запускались/);assert.doesNotMatch(JSON.stringify(value),/PRIVATE/);
 const active=parseHistory(lines([...rows,event('task_started'),event('user_message',{message:'Новая задача'})]));
 assert.equal(active.state,'busy');assert.notEqual(active.last_input,value.last_input);
 assert.equal(parseHistory(lines([{...meta,payload:{id,source:{subagent:'parent'}}},...rows.slice(1)])).identity,undefined);
});
test('history is bounded while retaining initial goal and latest correction',()=>{
 const rows=[meta,event('user_message',{message:'INITIAL GOAL '+ 'x'.repeat(12000)})];
 for(let i=0;i<20;i++)rows.push(event('agent_message',{message:'y'.repeat(12000)}));
 rows.push(event('user_message',{message:'LATEST CORRECTION'}),event('task_complete',{turn_id:'a'}));
 const value=parseHistory(lines(rows));
 assert.equal(value.recent.length,16);
 assert.ok(value.recent.every(m=>Buffer.byteLength(m.text)<=2048));
 assert.match(value.first.text,/INITIAL GOAL/);
 assert.equal(value.recent.at(-1).text,'LATEST CORRECTION');
});
test('read only an explicitly bound root thread and ignore symlinks',async()=>{
 const home=await mkdtemp(join(tmpdir(),'recap-history-'));
 try{
  const dir=join(home,'sessions','2026','10','26');await mkdir(dir,{recursive:true});
  const payload=lines([meta,event('user_message',{message:'Bound task'}),event('task_complete',{turn_id:'a'})]);
  await writeFile(join(dir,`rollout-${id}.jsonl`),payload);
  await symlink(join(dir,`rollout-${id}.jsonl`),join(dir,'link.jsonl'));
  assert.equal((await readHistories(home,{threads:[id]})).sources.length,1);
  assert.equal((await readHistories(home,{threads:['bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb']})).sources.length,0);
 }finally{await rm(home,{recursive:true,force:true})}
});
test('app-server history requires an exact thread binding and stays out of legacy discovery', async t => {
 const home = await mkdtemp(join(tmpdir(), 'recap-app-server-'));
 t.after(() => rm(home, {recursive: true, force: true}));
 const dir = join(home, 'sessions');
 await mkdir(dir);
 const appServerID = '01a204c5-00c7-7460-ae36-9a0772c7426d';
 const otherID = 'bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb';
 const rollout = await readFile(new URL('./fixtures/codex-0171-app-server.jsonl', import.meta.url), 'utf8');
 await writeFile(join(dir, `rollout-${appServerID}.jsonl`), rollout);
 await writeFile(join(dir, `rollout-${otherID}.jsonl`), rollout);
 assert.deepEqual((await readHistories(home, {threads: [otherID]})).sources, []);
 assert.deepEqual((await readHistories(home, {})).sources, []);
 const execRollout = lines([meta, event('user_message', {message: 'Legacy task'}), event('task_complete', {turn_id: 'a'})]);
 await writeFile(join(dir, `rollout-${id}.jsonl`), execRollout);
 assert.deepEqual((await readHistories(home, {threads: []})).sources.map(s => s.thread_id), [id]);
 assert.deepEqual((await readHistories(home, {threads: [appServerID]})).sources.map(s => [s.thread_id, s.native.completed.length]), [[appServerID, 1]]);
});

const claudeRow=(type,text,i,stop_reason)=>({type,sessionId:id,uuid:type+i,timestamp:'2026-10-26T12:00:00Z',
 message:{role:type,stop_reason,content:typeof text==='string'?[{type:'text',text}]:text}});
const codexTurn=i=>[event('task_started',{turn_id:'turn-'+i}),event('user_message',{message:'Request '+i}),
 event('agent_message',{message:'Reply '+i}),event('task_complete',{turn_id:'turn-'+i})];
const claudeTurn=i=>[claudeRow('user','Request '+i,i),claudeRow('assistant','Reply '+i,i,'end_turn')];

async function sparseTranscript(path, prefix, suffix) {
 const file=await open(path,'w');
 try {
  await file.write(prefix);
  const bytes=Buffer.from('\n'+suffix);
  await file.write(bytes,0,bytes.length,(100<<20)-bytes.length);
 } finally {await file.close();}
}

test('both native readers get proof from a bounded window on 100 MiB files',async t=>{
 const home=await mkdtemp(join(tmpdir(),'recap-large-'));
 t.after(()=>rm(home,{recursive:true,force:true}));
 const homes=[join(home,'.codex','sessions'),join(home,'.claude','projects','work')];
 await Promise.all(homes.map(path=>mkdir(path,{recursive:true})));
 const codex=join(homes[0],'rollout-'+id+'.jsonl'),claude=join(homes[1],id+'.jsonl');
 const lastTurns=Array.from({length:9},(_,i)=>i+2);
 await Promise.all([
  sparseTranscript(codex,lines([meta,...codexTurn(1)]),lines(lastTurns.flatMap(codexTurn))+'{"partial"'),
  sparseTranscript(claude,lines(claudeTurn(1)),lines(lastTurns.flatMap(claudeTurn))+'{"partial"')
 ]);
 for(const [report,thread] of [
  [await readHistories(join(home,'.codex'),{threads:[id]}),id],
  [await readClaudeHistories(home,{threads:['claude:'+id]}),'claude:'+id],
 ]){
  assert.equal(report.metrics.largest_file_bytes,100<<20);
  assert.ok(report.metrics.bytes_read<=maxTranscriptReadBytes);
  assert.equal(report.inspection[thread].outcome,'accepted');
  const window=report.sources[0].native;
  assert.equal(window.first.text,'Request 1');assert.equal(window.state,'idle');
  assert.equal(window.recent.length,16);assert.equal(window.recent.at(-1).text,'Reply 10');
  assert.equal(window.completed.length,9);
 }
});

test('tool-only tails outside turn evidence and enormous trailing fragments stay insufficient',async t=>{
 const home=await mkdtemp(join(tmpdir(),'recap-incomplete-'));
 t.after(()=>rm(home,{recursive:true,force:true}));
 const codexHome=join(home,'.codex'),codexDir=join(codexHome,'sessions'),claudeDir=join(home,'.claude','projects','work');
 await Promise.all([mkdir(codexDir,{recursive:true}),mkdir(claudeDir,{recursive:true})]);
 const codex=join(codexDir,'rollout-'+id+'.jsonl'),claude=join(claudeDir,id+'.jsonl');
 const claudeID='claude:'+id;
 await sparseTranscript(codex,lines([meta,...codexTurn(1),event('task_started',{turn_id:'active'})]),
  lines([event('item_completed',{item:{type:'CommandExecution',aggregated_output:'discard'}})]));
 await sparseTranscript(claude,lines([...claudeTurn(1),claudeRow('user','Active request',2)]),
  lines([claudeRow('assistant',[{type:'tool_use',name:'Read'}],2,null),claudeRow('user',[{type:'tool_result',content:'discard'}],3)]));
 for(const [report,thread] of [
  [await readHistories(codexHome,{threads:[id]}),id],
  [await readClaudeHistories(home,{threads:[claudeID]}),claudeID],
 ]){
  assert.deepEqual(report.sources,[]);assert.equal(report.inspection[thread].outcome,'insufficient_window');
  assert.ok(report.metrics.bytes_read<=maxTranscriptReadBytes);
 }
 const file=await open(codex,'r+');
 try {
  await file.truncate(0);await file.write(lines([meta,...codexTurn(1)])+'{"unclosed":"');
  await file.truncate(100<<20);
 } finally {await file.close();}
 const report=await readHistories(codexHome,{threads:[id]});
 assert.equal(report.inspection[id].outcome,'insufficient_window');
 assert.equal(report.metrics.bytes_read,maxTranscriptReadBytes-(512-32)*1024);
});

test('append, duplicate boundary, truncate and replacement produce the current proof',async t=>{
 const home=await mkdtemp(join(tmpdir(),'recap-replaced-'));
 t.after(()=>rm(home,{recursive:true,force:true}));
 const dir=join(home,'sessions');
 await mkdir(dir);
 const path=join(dir,'rollout-'+id+'.jsonl');
 const native=async()=> (await readHistories(home,{threads:[id]})).sources[0]?.native;
 await writeFile(path,lines([meta,...codexTurn(1)]));
 const initial=await native();
 await appendFile(path,lines([codexTurn(1).at(-1)])+'{"not yet terminated"');
 assert.deepEqual(await native(),initial);
 await writeFile(path,lines([meta,...codexTurn(1),...codexTurn(2)]));
 const appended=await native();
 assert.deepEqual(appended.completed.slice(0,1),initial.completed);
 assert.equal(appended.completed.length,2);assert.notEqual(appended.boundary,initial.boundary);
 await writeFile(path,lines([meta,...codexTurn(1)]));
 assert.deepEqual(await native(),initial);
 await writeFile(path+'.replacement',lines([meta,...codexTurn(3)]));
 await rename(path+'.replacement',path);
 const replaced=await native();
 assert.equal(replaced.first.text,'Request 3');assert.notEqual(replaced.boundary,initial.boundary);
});
