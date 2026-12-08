import test from 'node:test';
import assert from 'node:assert/strict';
import {spawn} from 'node:child_process';
import {chmod,mkdtemp,readFile,rm,writeFile,mkdir} from 'node:fs/promises';
import {join} from 'node:path';
import {tmpdir} from 'node:os';
import {fileURLToPath} from 'node:url';
import {failureDiagnostic,sanitizeFailure} from '../src/failure-diagnostics.mjs';
import {startCodexObserverProcess} from '../src/codex-observer.mjs';
import {diagnosticMetadata} from '../src/diagnostic-metadata.mjs';

test('audit metadata is bounded before persistence and excludes protocol content',()=>{
 const value=diagnosticMetadata({model:'gpt-6-sol',effort:'low',binding:'thread-1',observer_state:'ready',revision:7,token:'TOKEN_SENTINEL',prompt:'PROMPT_SENTINEL',argv:['ARGV_SENTINEL']});
 assert.equal(value.model,'gpt-6-sol');assert.equal(value.revision,7);
 const rejected=diagnosticMetadata({model:'x'.repeat(1_000_000),effort:{message:'AUTH_CONTENT_SENTINEL'},revision:Infinity,binding:'user text\n'});
 assert.equal(rejected.model,'');assert.equal(rejected.effort,'');assert.equal(rejected.revision,0);assert.equal(rejected.binding,'');
 for(const secret of ['TOKEN_SENTINEL','PROMPT_SENTINEL','ARGV_SENTINEL','AUTH_CONTENT_SENTINEL'])assert.ok(!JSON.stringify([value,rejected]).includes(secret));
});

test('original filesystem error survives inaccessible stat, bounded metadata and redaction',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-diagnostic-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const denied=join(root,'private');await mkdir(denied,{mode:0o000});
 let original;try{await readFile(join(denied,'file'))}catch(error){original=error}
 assert.ok(original);const diagnostic=await failureDiagnostic(original,{stage:'setup',requestedUID:1000,requestedGID:1000});
 assert.equal(diagnostic.error_code,original.code);assert.equal(diagnostic.syscall,'open');assert.equal(diagnostic.path,join(denied,'file'));assert.ok(diagnostic.files.length<=4);assert.equal(diagnostic.mount_flags,'unknown');
 assert.equal(diagnostic.metadata_unavailable,true);assert.ok(diagnostic.files[0].stat_error);await chmod(denied,0o700);
 const forged=sanitizeFailure({...diagnostic,token:'TOKEN_SENTINEL',argv:['ARGV_SENTINEL'],message:'AUTH_CONTENT_SENTINEL',sandbox_id:'spoofed',path:'/home/user/private/prompt-secret'});
 assert.equal(forged.path,'redacted');assert.equal(forged.error_code,original.code);const raw=JSON.stringify(forged);for(const secret of ['TOKEN_SENTINEL','ARGV_SENTINEL','AUTH_CONTENT_SENTINEL','spoofed','prompt-secret'])assert.ok(!raw.includes(secret));
});

test('real observer setup EACCES is preserved through child IPC before cleanup',{timeout:8000},async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-diagnostic-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const parent=join(root,'denied');await mkdir(parent,{mode:0o000});
 const socketDirectory=join(parent,'observer');
 // CI runs as root; enter payload EUID 1000. Local execution already has UID
 // 1000. The fault is in a disposable owned directory, never native ACLs.
 const uid=process.geteuid()===0?1000:process.geteuid(),gid=process.getegid()===0?1000:process.getegid();
 await assert.rejects(startCodexObserverProcess({socketDirectory,proxyPath:join(socketDirectory,'proxy.sock'),upstreamPath:join(socketDirectory,'upstream.sock'),uid,gid,onSnapshot:()=>{}}),error=>{
  const d=error.diagnostic;assert.equal(d.error_code,'EACCES');assert.equal(d.syscall,'mkdir');assert.equal(d.stage,'setup');assert.equal(d.path,socketDirectory);assert.equal(d.euid,uid);assert.equal(d.requested_uid,uid);assert.ok(d.files.length<=4);return true;
 });
 await chmod(parent,0o700);
});

test('trusted preload captures actual early import failure without raw stderr',{timeout:4000},async()=>{
 const loader=new URL('../src/probe-failure-loader.mjs',import.meta.url);
 const child=spawn(process.execPath,['--import',loader.href,'--input-type=module','-e',"import '/opt/pandbox/runtime/missing-diagnostic-module.mjs'"],{env:{...process.env,PANDBOX_DIAGNOSTIC_ROLE:'observer'},stdio:['ignore','pipe','pipe']});
 const stdout=[],stderr=[];child.stdout.on('data',v=>stdout.push(v));child.stderr.on('data',v=>stderr.push(v));const code=await new Promise(resolve=>child.once('close',resolve));
 assert.equal(code,2);const result=JSON.parse(Buffer.concat(stdout));assert.equal(result.status,'probe_error');assert.equal(result.diagnostic.error_code,'ERR_MODULE_NOT_FOUND');assert.equal(result.diagnostic.stage,'module_import');assert.equal(result.diagnostic.path,'/opt/pandbox/runtime/missing-diagnostic-module.mjs');assert.equal(Buffer.concat(stderr).length,0);
});

test('trusted preload preserves real EACCES open during module import',{timeout:4000},async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-diagnostic-'));t.after(()=>rm(root,{recursive:true,force:true}));
 // The payload must reach the module: an unsearchable root-owned mkdtemp
 // directory makes Node's resolver report ERR_MODULE_NOT_FOUND instead.
 await chmod(root,0o755);
 const target=join(root,'denied-module.mjs');await writeFile(target,"export const secret='AUTH_CONTENT_SENTINEL';\n",{mode:0o000});
 const options={env:{...process.env,PANDBOX_DIAGNOSTIC_ROLE:'observer'},stdio:['ignore','pipe','pipe']};
 if(process.geteuid()===0){options.uid=1000;options.gid=1000}
 const child=spawn(process.execPath,['--import',new URL('../src/probe-failure-loader.mjs',import.meta.url).href,'--input-type=module','-e',`import ${JSON.stringify(target)}`],options);
 const stdout=[],stderr=[];child.stdout.on('data',v=>stdout.push(v));child.stderr.on('data',v=>stderr.push(v));const code=await new Promise(resolve=>child.once('close',resolve));
 assert.equal(code,2);const raw=Buffer.concat(stdout).toString(),result=JSON.parse(raw);assert.equal(result.diagnostic.error_code,'EACCES');assert.equal(result.diagnostic.syscall,'open');assert.equal(result.diagnostic.path,target);assert.equal(result.diagnostic.euid,process.geteuid()===0?1000:process.geteuid());assert.equal(Buffer.concat(stderr).length,0);assert.ok(!raw.includes('AUTH_CONTENT_SENTINEL'));
});


test('observer probe preserves actual nested script spawn EACCES',{timeout:15000},async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-diagnostic-'));t.after(()=>rm(root,{recursive:true,force:true}));
 // PATH selects a real, non-executable file. Neither spawn nor the observer
 // helper is mocked; execute the production entrypoint and its nested process.
 await writeFile(join(root,'script'),"#!/bin/sh\nprintf 'AUTH_CONTENT_SENTINEL'\n",{mode:0o000});
 const options={env:{...process.env,PATH:root,PANDBOX_CODEX_PROBE_LAUNCHER:'/bin/false'},stdio:['ignore','pipe','pipe']};
 const control=spawn('script',[],options);
 const original=await new Promise((resolve,reject)=>{control.once('error',resolve);control.once('spawn',()=>reject(new Error('denied executable ran')))});
 assert.equal(original.code,'EACCES');assert.equal(original.syscall,'spawn script');assert.equal(original.path,'script');
 const child=spawn(process.execPath,[fileURLToPath(new URL('../src/codex-artifact-observer-probe.mjs',import.meta.url)),join(root,'codex')],options);
 t.after(()=>{if(child.exitCode===null && child.signalCode===null)child.kill('SIGKILL')});
 const stdout=[],stderr=[];child.stdout.on('data',v=>stdout.push(v));child.stderr.on('data',v=>stderr.push(v));
 const code=await new Promise((resolve,reject)=>{child.once('error',reject);child.once('close',resolve)});
 assert.equal(code,2);const raw=Buffer.concat(stdout).toString(),result=JSON.parse(raw),d=result.diagnostic;
 assert.equal(result.status,'probe_error');assert.equal(result.reason_code,'observer_probe_unavailable');
 assert.equal(d.error_code,original.code);assert.equal(d.errno,original.errno);assert.equal(d.syscall,'spawn');assert.equal(d.path,original.path);assert.equal(d.euid,process.geteuid());assert.equal(d.egid,process.getegid());
 assert.equal(d.timed_out,false);assert.equal(d.files.length,0);assert.equal(Buffer.concat(stderr).length,0);assert.ok(!raw.includes('AUTH_CONTENT_SENTINEL'));
 t.diagnostic(`PANDBOX_NESTED_SPAWN_RECEIPT:${raw.trim()}`);
});
