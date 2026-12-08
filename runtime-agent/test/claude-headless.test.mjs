import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtemp,writeFile,readFile,rm,readdir} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {spawn} from 'node:child_process';
import {fileURLToPath} from 'node:url';
import {isClaudeAuthFailure} from '../src/claude-auth-observation.mjs';

test('headless auth observation preserves native output/exit and never stores content',async()=>{
 const home=await mkdtemp(join(tmpdir(),'claude-auth-test-'));
 try {
  const output=JSON.stringify({type:'system',subtype:'api_retry',error:'authentication_failed',prompt:'private-content'})+'\n';
  await writeFile(join(home,'claude'),'#!/usr/bin/env node\nprocess.stdout.write('+JSON.stringify(output)+');process.exitCode=1;\n',{mode:0o700});
  const script=fileURLToPath(new URL('../src/claude-headless.mjs',import.meta.url));
  const child=spawn(process.execPath,[script,'-p'],{env:{...process.env,HOME:home,PATH:home+':'+process.env.PATH,PANDBOX_CLAUDE_AUTH_REVISION:'7'},stdio:['ignore','pipe','pipe']});
  let stdout='';child.stdout.on('data',c=>stdout+=c);
  const code=await new Promise((resolve,reject)=>{child.on('error',reject);child.on('close',resolve);});
  assert.equal(code,1);assert.equal(stdout,output);
  const text=await readFile(join(home,'.pandbox/claude-auth-failure-7.json'),'utf8');
  assert.equal(JSON.parse(text).revision,7);assert.doesNotMatch(text,/private-content|prompt|token/);
  assert.deepEqual(await readdir(join(home,'.pandbox')),['claude-auth-failure-7.json']);
 } finally {await rm(home,{recursive:true,force:true});}
});
test('quota, transport and nested-agent errors are not account rejection',()=>{
 for(const row of [{type:'result',is_error:true,api_error_status:429},{type:'system',error:'overloaded'},{type:'assistant',error:'authentication_failed',parent_tool_use_id:'nested'}])assert.equal(isClaudeAuthFailure(row),false);
 assert.equal(isClaudeAuthFailure({type:'result',is_error:true,api_error_status:401}),true);
});

test('manual connection check classifies one real CLI response and exposes only its outcome', async () => {
 const home=await mkdtemp(join(tmpdir(),'claude-check-boundary-'));
 try {
  const source=await readFile(new URL('../src/claude-connection-check.mjs',import.meta.url),'utf8');
  const helper=join(home,'check.mjs'),cli=join(home,'claude-launch'),marker=join(home,'calls');
  const authModule=new URL('../src/claude-auth-observation.mjs',import.meta.url).href;
  await writeFile(helper,source.replace("'/opt/pandbox/runtime/claude-auth-observation.mjs'",JSON.stringify(authModule)).replace("'/opt/pandbox/runtime/bin/pandbox-claude-launch'",JSON.stringify(cli)));
  const cases=[
   [{type:'result',is_error:false,result:'private reply'},0,'success'],
   [{type:'result',is_error:true,api_error_status:401,result:'private auth error'},1,'authentication_failed'],
   [{type:'system',error:'authentication_failed'},1,'authentication_failed'],
   [{type:'result',is_error:true,api_error_status:429},1,'rate_limited'],
   [{type:'system',error:'connection_error'},1,'network_error'],
   [{type:'result',is_error:true,api_error_status:503},1,'provider_error'],
   [{type:'result',result:'private'},0,'invalid_response'],
   [{type:'result',is_error:false,result:'private'},79,'token_replaced'],
  ];
  for(const [row,exitCode,outcome] of cases) {
   await writeFile(cli,`#!/usr/bin/env node
const fs=require('fs');fs.appendFileSync(${JSON.stringify(marker)},'1');
if(process.env.CLAUDE_CONNECTION_CHECK_REVISION!=='7')process.exit(100);
process.stdin.resume();process.stdin.on('end',()=>{process.stdout.write(${JSON.stringify(JSON.stringify(row))});process.exitCode=${exitCode};});`,{mode:0o700});
   const child=spawn(process.execPath,[helper,'7'],{stdio:['ignore','pipe','pipe']});
   let output='',stderr='';child.stdout.on('data',c=>output+=c);child.stderr.on('data',c=>stderr+=c);
   const code=await new Promise((resolve,reject)=>{child.once('error',reject);child.once('close',resolve)});
   assert.equal(code,0,stderr);assert.deepEqual(JSON.parse(output),{outcome});assert.equal(stderr,'');
  }
  assert.equal((await readFile(marker,'utf8')).length,cases.length);
 } finally { await rm(home,{recursive:true,force:true}); }
});
