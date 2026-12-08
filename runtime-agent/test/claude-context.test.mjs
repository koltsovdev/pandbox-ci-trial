import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, readFile, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawn } from 'node:child_process';
import { ClaudeContext, DEFAULT_CONTEXT_SETTINGS, contextSettings, contextWindowHint, headlessArguments } from '../src/claude-context.mjs';
import { configureTerminal } from '../src/claude-terminal-settings.mjs';
import { openClaudeContextChannel } from '../src/claude-context-channel.mjs';
const assistant = (input = 1000, model = 'main') => ({type:'assistant', message:{model, usage:{input_tokens:input, cache_creation_input_tokens:9000, cache_read_input_tokens:90000}}});
const init = (model = 'main') => ({type:'system', subtype:'init', model});
const result = (window = 1000000, model = 'main') => ({type:'result',usage:{input_tokens:9999999},modelUsage:{[model]:{contextWindow:window},subagent:{contextWindow:200000}}});
test('main request occupancy uses all input counters, never cumulative usage or subagents', () => {
 const parser = new ClaudeContext({...DEFAULT_CONTEXT_SETTINGS});
 parser.inspect(init());
 assert.equal(parser.inspect(assistant())[0].context.used,100000);
 assert.deepEqual(parser.inspect({...assistant(900000),parent_tool_use_id:'child'}),[]);
 assert.deepEqual(parser.inspect({...assistant(900000),agent_id:'child'}),[]);
 assert.deepEqual(parser.inspect(result())[0].context,{model:'main',used:100000,window:1000000,threshold:400000,percentage_base:'threshold',limit:400000,percentage:25});
 const next = new ClaudeContext({...DEFAULT_CONTEXT_SETTINGS}, {model:'main', window:1000000});
 next.inspect(init());
 assert.equal(next.inspect(assistant(101000))[0].context.percentage,50);
 next.inspect(result());
 assert.deepEqual(parser.inspect({type:'result',modelUsage:{subagent:{contextWindow:200000}}}),[]);
});
test('window base, disabled compact, smaller models and unknown evidence', () => {
 for (const settings of [{...DEFAULT_CONTEXT_SETTINGS,percentage_base:'window'},{...DEFAULT_CONTEXT_SETTINGS,auto_compact:false}]) {
  const parser = new ClaudeContext(settings); parser.inspect(assistant());
  const c = parser.inspect(result())[0].context;
  assert.equal(c.limit,1000000); assert.equal(c.percentage,10); assert.equal(c.percentage_base,'window');
  assert.equal(c.threshold,settings.auto_compact ? 400000 : null);
 }
 const small = new ClaudeContext({...DEFAULT_CONTEXT_SETTINGS});small.inspect(assistant());
 assert.equal(small.inspect(result(200000))[0].context.limit,200000);
 const missing = new ClaudeContext({...DEFAULT_CONTEXT_SETTINGS});
 const c=missing.inspect(assistant())[0].context;
 assert.equal(c.window,null);assert.equal(c.limit,null);
 assert.deepEqual(missing.inspect({type:'result',usage:{input_tokens:200000}}),[]);
});
test('compact causes and available before/after evidence are preserved', () => {
 const p = new ClaudeContext({...DEFAULT_CONTEXT_SETTINGS}, {model:'main', window:200000});
 p.inspect(init());p.inspect(assistant());
 const [auto] = p.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:190000}});
 assert.equal(auto.trigger,'auto');assert.equal(auto.threshold,200000);assert.equal(auto.before_tokens,190000);assert.equal(auto.after_tokens,undefined);
 const [manual] = p.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'manual',pre_tokens:180000,post_tokens:20000}});
 assert.equal(manual.threshold,null);assert.equal(manual.after_tokens,20000);assert.notEqual(manual.occurrence_id,auto.occurrence_id);
 p.inspect(assistant());p.inspect(result(200000));
});

test('fresh headless turns use matching hints before result and replace them with provider evidence', () => {
 let hint;
 for (const window of [1000000, 200000, 1000000]) {
  const parser = new ClaudeContext(DEFAULT_CONTEXT_SETTINGS, hint);
  assert.deepEqual(parser.inspect(init()), []);
  const first = parser.inspect(assistant())[0].context;
  assert.equal(first.window, hint?.window ?? null);
  assert.equal(first.percentage, hint ? Math.floor(100000 * 100 / Math.min(hint.window,400000)) : null);
  assert.equal(parser.inspect(assistant(101000))[0].context.used,200000);
  const boundary = parser.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:368080}});
  if (hint) {
   assert.equal(boundary.length,1);
   assert.equal(boundary[0].threshold,Math.min(hint.window,400000));
   assert.equal(boundary[0].after_tokens,undefined);
  } else assert.deepEqual(boundary,[]);
  parser.inspect(assistant());
  const completed = parser.inspect(result(window));
  assert.equal(completed.at(-1).context.window,window);
  assert.equal(completed.filter(e=>e.type==='compact').length,hint ? 0 : 1);
  hint = {model:'main',window};
 }
});

test('hints follow only main-conversation model evidence and survive cancellation before result', () => {
 const hint = {model:'main', window:1000000};
 const parser = new ClaudeContext(DEFAULT_CONTEXT_SETTINGS, hint);
 parser.inspect(init('other'));
 assert.equal(parser.inspect({...assistant(),message:{...assistant().message,model:'other'}})[0].context.limit,null);
 assert.deepEqual(parser.inspect({...init(),parent_tool_use_id:'child'}),[]);
 assert.equal(parser.window,null);
 const [matching] = parser.inspect({type:'stream_event',event:{type:'message_start',message:assistant().message}});
 assert.equal(matching.context.percentage,25);
 assert.deepEqual(parser.flushCompacts(),[]);
 assert.equal(parser.window,1000000);
 // A conflicting assistant model must invalidate even an init-matched hint.
 assert.equal(parser.inspect({...assistant(),message:{...assistant().message,model:'other'}})[0].context.window,null);
});

test('invalid window hints are diagnostic only', () => {
 for (const raw of ['{',null,[],{}, {model:'',window:1000000}, {model:'x'.repeat(129),window:1000000}, {model:'é'.repeat(65),window:1000000}, {model:'main',window:0}, {model:'main',window:-1}, {model:'main',window:1.5}, {model:'main',window:Infinity}, {model:'main',window:Number.MAX_SAFE_INTEGER+1}]) {
  const warnings=[];
  assert.equal(contextWindowHint(raw,()=>warnings.push(true)),null);
  assert.equal(warnings.length,1);
 }
 assert.deepEqual(contextWindowHint(JSON.stringify({model:'main',window:1000000})),{model:'main',window:1000000});
 assert.equal(contextWindowHint({model:'x'.repeat(128),window:1000000}).model.length,128);
});

test('rolling selections reuse the confirmed provider model without accepting a model change', () => {
 const model='claude-fable-5[1m]';
 const first=new ClaudeContext(DEFAULT_CONTEXT_SETTINGS);
 first.inspect(init('fable'));first.inspect(assistant(1000,model));
 const confirmed=first.inspect(result(1000000,model)).at(-1).context;
 assert.equal(confirmed.model,model);
 const next=new ClaudeContext(DEFAULT_CONTEXT_SETTINGS,{model:confirmed.model,window:confirmed.window});
 next.inspect(init('fable'));
 const context=next.inspect(assistant(1000,model))[0].context;
 assert.equal(context.percentage,25);assert.equal(context.model,model);
 const [compact]=next.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:368080}});
 assert.equal(compact.threshold,400000);assert.equal(compact.after_tokens,undefined);
 assert.equal(next.inspect(assistant(1000,'claude-opus-5-5'))[0].context.window,null);
});

for (const streamed of [false, true]) test(`deferred compact is released on ${streamed ? 'message_start' : 'assistant'} hint confirmation`, () => {
 const model='claude-fable-5[1m]';
 const parser=new ClaudeContext(DEFAULT_CONTEXT_SETTINGS,{model,window:1000000});
 parser.inspect(init('fable'));
 assert.deepEqual(parser.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:368080}}),[]);
 const row=assistant(1000,model);
 const events=parser.inspect(streamed ? {type:'stream_event',event:{type:'message_start',message:row.message}} : row);
 const compacts=events.filter(event=>event.type==='compact');
 assert.equal(compacts.length,1);
 assert.equal(compacts[0].threshold,400000);
 assert.equal(compacts[0].after_tokens,100000);
 assert.equal(events.find(event=>event.type==='context').context.percentage,25);
 assert.equal(parser.inspect(result(1000000,model)).filter(event=>event.type==='compact').length,0);
});

for (const hint of [undefined,{model:'another-model',window:200000}]) test(`unknown window defers compact until result with ${hint ? 'mismatched' : 'absent'} hint`, () => {
 const model='claude-fable-5[1m]';
 const parser=new ClaudeContext(DEFAULT_CONTEXT_SETTINGS,hint);
 parser.inspect(init('fable'));
 assert.deepEqual(parser.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:368080}}),[]);
 const events=parser.inspect(assistant(1000,model));
 assert.equal(events.filter(event=>event.type==='compact').length,0);
 assert.equal(events[0].context.window,null);
 const compacts=parser.inspect(result(1000000,model)).filter(event=>event.type==='compact');
 assert.equal(compacts.length,1);
 assert.equal(compacts[0].threshold,400000);
 assert.equal(compacts[0].after_tokens,100000);
});

test('confirmed hint bounds the deferred threshold and preserves explicit post tokens', () => {
 const model='claude-fable-5[1m]';
 const parser=new ClaudeContext(DEFAULT_CONTEXT_SETTINGS,{model,window:200000});
 parser.inspect(init('fable'));
 parser.inspect({type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:180000,post_tokens:15000}});
 const [compact]=parser.inspect(assistant(1000,model));
 assert.equal(compact.threshold,200000);
 assert.equal(compact.after_tokens,15000);
 assert.equal(parser.inspect(result(1000000,model)).filter(event=>event.type==='compact').length,0);
});
test('managed argv keeps prompts intact and terminal settings preserve other preferences', async t => {
 assert.deepEqual(headlessArguments(['-p','--','--autocompact'],DEFAULT_CONTEXT_SETTINGS),['-p','--autocompact','400000','--','--autocompact']);
 assert.deepEqual(headlessArguments(['-p','--autocompact','500000','--autocompact=600000'],{...DEFAULT_CONTEXT_SETTINGS,auto_compact:false}),['-p']);
 const home=await mkdtemp(join(tmpdir(),'claude-settings-'));t.after(()=>rm(home,{recursive:true,force:true}));
 await configureTerminal(DEFAULT_CONTEXT_SETTINGS,{HOME:home});
 const path=join(home,'.claude/settings.json');let saved=JSON.parse(await readFile(path,'utf8'));
 assert.equal(saved.autoCompactWindow,400000);
 saved.hooks={Stop:[]};await writeFile(path,JSON.stringify(saved));
 await configureTerminal({...DEFAULT_CONTEXT_SETTINGS,auto_compact:false},{HOME:home});
 assert.deepEqual(JSON.parse(await readFile(path,'utf8')),{hooks:{Stop:[]}});
 for(const value of [{...DEFAULT_CONTEXT_SETTINGS,threshold:99999},{...DEFAULT_CONTEXT_SETTINGS,threshold:1000001},{...DEFAULT_CONTEXT_SETTINGS,percentage_base:'guess'}])assert.throws(()=>contextSettings(JSON.stringify(value)));
});
test('headless channel delivers metadata even when a review launcher consumes stdout', async t => {
 const home=await mkdtemp(join(tmpdir(),'claude-v1-'));t.after(()=>rm(home,{recursive:true,force:true}));
 const path=join(home,'channel/events.sock'), events=[];
 const close=await openClaudeContextChannel(path,async event=>events.push(event));t.after(close);
 const rows=[init(),assistant(),{type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:410000}},assistant(),result()];
 await writeFile(join(home,'claude'),`#!/usr/bin/env node\nconst fs=require('fs');if('PANDBOX_CLAUDE_CONTEXT_SOCKET' in process.env || 'PANDBOX_CLAUDE_CONTEXT_WINDOW' in process.env)process.exit(92);fs.writeFileSync(process.env.HOME+'/argv',JSON.stringify(process.argv.slice(2)));process.stdout.write(${JSON.stringify(rows.map(r=>JSON.stringify(r)).join('\n')+'\n')});`,{mode:0o700});
 const child=spawn(process.execPath,[new URL('../src/claude-headless.mjs',import.meta.url).pathname,'-p','--','hello'],{env:{...process.env,HOME:home,PATH:home+':'+process.env.PATH,PANDBOX_CLAUDE_CONTEXT_SOCKET:path},stdio:['ignore','pipe','pipe']});
 let stdout='',stderr='';child.stdout.on('data',chunk=>stdout+=chunk);child.stderr.on('data',chunk=>stderr+=chunk);
 const code=await new Promise(resolve=>child.once('close',resolve));assert.equal(code,0,stderr);
 assert.equal(stdout,rows.map(r=>JSON.stringify(r)).join('\n')+'\n');
 assert.deepEqual(JSON.parse(await readFile(join(home,'argv'),'utf8')),['-p','--autocompact','400000','--','hello']);
 assert.equal(events.filter(e=>e.type==='compact').length,1);
 assert.equal(events.at(-1).context.percentage,25);
 assert.doesNotMatch(JSON.stringify(events),/message|usage|hello/);
});

test('headless wrapper publishes hinted compacts before result and tolerates malformed hints', {timeout:10000}, async t => {
 const model='claude-fable-5[1m]';
 for (const hint of [JSON.stringify({model,window:1000000}),'{']) {
  const home=await mkdtemp(join(tmpdir(),'claude-live-'));t.after(()=>rm(home,{recursive:true,force:true}));
  const path=join(home,'events.sock'), events=[];
  let release;
  const ready=new Promise(resolve=>{release=resolve;});
  const valid=hint!=='{';
  const close=await openClaudeContextChannel(path,async event=>{
   events.push(event);
   if(valid ? event.type==='compact' : event.type==='context') release();
  });t.after(close);
  const before=[init('fable'),{type:'system',subtype:'compact_boundary',compact_metadata:{trigger:'auto',pre_tokens:368080}},assistant(1000,model)];
  const after=[result(1000000,model)];
  await writeFile(join(home,'claude'),`#!/usr/bin/env node
if('PANDBOX_CLAUDE_CONTEXT_WINDOW' in process.env || 'PANDBOX_CLAUDE_CONTEXT_SOCKET' in process.env)process.exit(92);
process.stdout.write(${JSON.stringify(before.map(r=>JSON.stringify(r)).join('\n')+'\n')});
process.stdin.once('data',()=>{process.stdout.write(${JSON.stringify(after.map(r=>JSON.stringify(r)).join('\n')+'\n')});process.stdin.destroy();});
`,{mode:0o700});
  const child=spawn(process.execPath,[new URL('../src/claude-headless.mjs',import.meta.url).pathname,'-p','hello'],{env:{...process.env,HOME:home,PATH:home+':'+process.env.PATH,PANDBOX_CLAUDE_CONTEXT_SOCKET:path,PANDBOX_CLAUDE_CONTEXT_WINDOW:hint},stdio:['pipe','pipe','pipe']});
  t.after(()=>child.kill());
  let stdout='',stderr='';child.stdout.on('data',chunk=>stdout+=chunk);child.stderr.on('data',chunk=>stderr+=chunk);
  const exited=new Promise(resolve=>child.once('close',resolve));
  await ready;
  if(!valid) assert.equal(events[0].context.percentage,null);
  assert.doesNotMatch(stdout,/"type":"result"/);
  if(valid) {
   const compact=events.find(event=>event.type==='compact');
   assert.equal(compact.threshold,400000);
   assert.equal(compact.after_tokens,100000);
  }
  child.stdin.end('finish');
  assert.equal(await exited,0,stderr);
  assert.equal(events.filter(e=>e.type==='compact').length,1);
  if(!valid) assert.match(stderr,/invalid hint ignored/);
 }
});
