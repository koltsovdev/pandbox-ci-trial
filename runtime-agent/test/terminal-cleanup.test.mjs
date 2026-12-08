import test from 'node:test';
import assert from 'node:assert/strict';
import * as fs from 'node:fs/promises';
import {join} from 'node:path';
import {tmpdir} from 'node:os';
import {cleanupTerminal,terminalGroup} from '../src/terminal-cleanup.mjs';

async function fixture(t) {
 const root=await fs.mkdtemp(join(tmpdir(),'terminal-cleanup-'));t.after(()=>fs.rm(root,{recursive:true,force:true}));
 const stateDir=join(root,'state'),cgroupRoot=join(root,'cgroup'),procRoot=join(root,'proc');
 await fs.mkdir(join(stateDir,'terminals'),{recursive:true});await fs.mkdir(join(stateDir,'supervisors'));await fs.mkdir(procRoot);await fs.mkdir(cgroupRoot);
 const request={contract:'contract',id:'failed-claude',generation:1,incarnation:'runtime',operation_id:'open',fingerprint:'a'.repeat(64)};
 const record={id:request.id,operation_id:'open',generation:1,runtime_incarnation:'runtime',spec_fingerprint:request.fingerprint,status:'stopping',closed:true,supervisor_pid:421,payload_pid:0};
 await fs.writeFile(join(stateDir,'runtime.json'),JSON.stringify({incarnation:'runtime',contract:'contract'}));
 const save=()=>fs.writeFile(join(stateDir,'terminals',request.id+'.json'),JSON.stringify(record));await save();
 const options={stateDir,cgroupRoot,procRoot,fs:{...fs,statfs:async()=>({type:0x63677270})},sleep:async()=>{}};
 return {root,stateDir,cgroupRoot,procRoot,request,record,save,options};
}

test('recovers an old failed launch with no supervisor receipt and no owned processes',async t=>{
 const f=await fixture(t);
 for(let i=0;i<2;i++)assert.deepEqual(await cleanupTerminal(f.request,f.options),{confirmed:true,reason:'owned_processes_absent'});
 assert.equal(JSON.parse(await fs.readFile(join(f.stateDir,'terminals',f.request.id+'.json'))).status,'stopping','probe must not rewrite a live old agent record');
});

test('missing receipt is not absence while a pre-acceptance supervisor is alive',async t=>{
 const f=await fixture(t);await fs.mkdir(join(f.procRoot,'421'));
 await fs.writeFile(join(f.procRoot,'421','cmdline'),'/opt/pandbox/runtime/bin/pandbox-supervisor\0--mode=terminal\0--resource-id=failed-claude\0');
 assert.equal((await cleanupTerminal(f.request,f.options)).confirmed,false);
});

test('force drains only the exact owned cgroup, preserving siblings and workspace files',async t=>{
 const f=await fixture(t),owned=join(f.cgroupRoot,terminalGroup(f.request.id)),sibling=join(f.cgroupRoot,terminalGroup('sibling'));
 for(const path of [owned,sibling]){await fs.mkdir(path,{recursive:true});await fs.writeFile(join(path,'cgroup.events'),'populated 1\n');await fs.writeFile(join(path,'cgroup.kill'),'');}
 await fs.writeFile(join(f.root,'user-file'),'keep');
 assert.equal((await cleanupTerminal(f.request,f.options)).reason,'processes_remaining');
 const writes=[];f.options.fs.writeFile=async(path,value)=>{writes.push(path);await fs.writeFile(path,value);await fs.writeFile(join(owned,'cgroup.events'),'populated 0\n');};
 assert.equal((await cleanupTerminal({...f.request,force:true},f.options)).confirmed,true);
 assert.deepEqual(writes,[join(owned,'cgroup.kill')]);
 assert.equal(await fs.readFile(join(sibling,'cgroup.events'),'utf8'),'populated 1\n');
 assert.equal(await fs.readFile(join(f.root,'user-file'),'utf8'),'keep');
});

test('force remains unconfirmed when kernel drain cannot be confirmed',async t=>{
 const f=await fixture(t),owned=join(f.cgroupRoot,terminalGroup(f.request.id));await fs.mkdir(owned,{recursive:true});await fs.writeFile(join(owned,'cgroup.events'),'populated 1\n');
 assert.deepEqual(await cleanupTerminal({...f.request,force:true},f.options),{confirmed:false,reason:'cleanup_not_confirmed'});
});

test('rejects changed identities and mismatched supervisor groups before signalling',async t=>{
 const f=await fixture(t);
 assert.equal((await cleanupTerminal({...f.request,incarnation:'other',force:true},f.options)).reason,'runtime_changed');
 assert.equal((await cleanupTerminal({...f.request,fingerprint:'b'.repeat(64),force:true},f.options)).reason,'terminal_changed');
 await fs.writeFile(join(f.stateDir,'supervisors',f.request.id+'.json'),JSON.stringify({resource_id:f.request.id,mode:'terminal',cgroup:'/'+terminalGroup('sibling')}));
 assert.equal((await cleanupTerminal({...f.request,force:true},f.options)).reason,'supervisor_changed');
});

test('force is fenced until ordered stop and never treats unavailable cgroups as empty',async t=>{
 const f=await fixture(t);f.record.status='running';await f.save();
 assert.equal((await cleanupTerminal({...f.request,force:true},f.options)).reason,'stop_not_accepted');
 f.record.status='stopping';await f.save();f.options.fs.statfs=async()=>({type:0});
 assert.equal((await cleanupTerminal(f.request,f.options)).reason,'cgroup_unavailable');
});
