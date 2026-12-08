import test from 'node:test';
import assert from 'node:assert/strict';
import net from 'node:net';
import http from 'node:http';
import { once } from 'node:events';
import { mkdtemp, mkdir, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { startAgent } from '../src/agent.mjs';
import { encodeFrame, decodeFrames } from '../src/framing.mjs';

const id='api-'+'1'.repeat(32);
async function manager(agent,stateDir){
 const runtime=JSON.parse(await readFile(join(stateDir,'runtime.json'),'utf8'));
 const socket=net.createConnection(agent.socketPath);await once(socket,'connect');
 const frames=[],waiters=[];
 const decoder=decodeFrames(frame=>{frames.push(frame);for(const waiter of [...waiters]){if(waiter.match(frame)){waiters.splice(waiters.indexOf(waiter),1);clearTimeout(waiter.timer);waiter.resolve(frame)}}},error=>socket.destroy(error));
 socket.on('data',decoder);socket.on('error',()=>{});
 const wait=match=>new Promise((resolve,reject)=>{const waiter={match,resolve,timer:setTimeout(()=>reject(new Error('runtime reply timeout')),3000)};waiters.push(waiter)});
 const hello=wait(frame=>frame.type==='agent_hello');socket.write(encodeFrame({type:'bridge_hello',credential:runtime.credential}));await hello;
 const send=message=>socket.write(encodeFrame({...message,runtime_incarnation:agent.identity.incarnation}));
 const logical=(channel,payload)=>send({type:'channel.message',channel_id:channel,payload:{...payload,runtime_incarnation:agent.identity.incarnation}});
 return {socket,frames,wait,send,logical,close(){for(const waiter of waiters)clearTimeout(waiter.timer);socket.destroy()}};
}
function curl(socketPath){
 return new Promise((resolve,reject)=>{const request=http.request({socketPath,path:'/search?page=2',method:'POST',headers:{host:id,Authorization:'Bearer {{TOKEN}}'}},response=>{const chunks=[];response.on('data',chunk=>chunks.push(chunk));response.on('end',()=>resolve({status:response.statusCode,headers:response.headers,body:Buffer.concat(chunks).toString()}));});request.on('error',reject);request.end('query');});
}
test('real runtime logical relay isolates concurrent requests and reports unknown POST on Manager loss', {timeout:15_000},async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-api-e2e-'));const stateDir=join(root,'state'),workspace=join(root,'workspace');await mkdir(workspace);
 const processProfile={version:1,id:'sandbox-user-v1',user:'sandbox',uid:1000,gid:1000,groups:[],home:'/home/sandbox',shell:'/bin/bash',path:'/opt/pandbox/tools/bin:/usr/local/bin:/usr/bin:/bin',locale:'C.UTF-8',environment:{CODEX_HOME:'/home/sandbox/.codex'}};
 const agent=await startAgent({stateDir,workspace,processProfile,skipCgroupProbe:true,installationID:'installation',sessionID:'sandbox',role:'workspace',outputOwner:'owner'});
 t.after(async()=>{await agent.close();await rm(root,{recursive:true,force:true})});
 const socketPath=join(stateDir,'api.sock');
 const unavailable=await curl(socketPath);assert.equal(unavailable.headers['x-pandbox-error'],'relay_unavailable');assert.equal(unavailable.headers['x-pandbox-outcome'],'not_dispatched');
 const first=await manager(agent,stateDir);t.after(()=>first.close());
 const subscribed=first.wait(frame=>frame.payload?.type==='api.ready');
 first.logical('relay',{type:'api.subscribe',request_id:'sub',sandbox_id:'sandbox',relay_generation:'generation-one'});await subscribed;
 const incoming=[];
 const getRequest=()=>first.wait(frame=>frame.payload?.type==='api.request').then(frame=>{incoming.push(frame.payload);return frame.payload});
 let waiting=getRequest();const one=curl(socketPath);const a=await waiting;
 waiting=getRequest();const two=curl(socketPath);const b=await waiting;
 assert.notEqual(a.request_id,b.request_id);assert.equal(a.request.headers.authorization[0],'Bearer {{TOKEN}}');
 // The byte budget also admits a third concurrent request.
 waiting=getRequest();const three=curl(socketPath);const third=await waiting;
 first.logical('relay',{...third,type:'api.response',response:{status:200,headers:{},body:Buffer.from('third').toString('base64'),outcome:'upstream_response'}});
 assert.equal((await three).body,'third');
 const inspect=first.wait(frame=>frame.payload?.request_id==='inspect');first.logical('control',{type:'runtime.inspect',request_id:'inspect'});assert.equal((await inspect).payload.runtime.session_id,'sandbox');
 // Complete one request, then simulate loss after the other POST was accepted.
 first.logical('relay',{...a,type:'api.response',response:{status:401,headers:{},body:Buffer.from('unauthorized').toString('base64'),outcome:'upstream_response'}});
 assert.equal((await one).status,401);first.close();const lost=await two;
 assert.equal(lost.headers['x-pandbox-outcome'],'outcome_unknown');assert.equal(incoming.length,3);
 const second=await manager(agent,stateDir);t.after(()=>second.close());
 const ready=second.wait(frame=>frame.payload?.type==='api.ready');second.logical('new-relay',{type:'api.subscribe',request_id:'sub2',sandbox_id:'sandbox',relay_generation:'generation-two'});await ready;
 // Frames are ordered: a replay sent on subscribe would precede this reply.
 const barrier=second.wait(frame=>frame.payload?.request_id==='barrier');second.logical('control',{type:'runtime.inspect',request_id:'barrier'});await barrier;
 assert.equal(second.frames.filter(frame=>frame.payload?.type==='api.request').length,0,'reconnected runtime replayed POST');
 const current=second.wait(frame=>frame.payload?.type==='api.request');const fresh=curl(socketPath);const c=(await current).payload;
 second.logical('new-relay',{...b,type:'api.response',response:{status:200,headers:{},body:Buffer.from('late').toString('base64')}});
 second.logical('new-relay',{...c,type:'api.response',response:{status:200,headers:{},body:Buffer.from('new').toString('base64'),outcome:'upstream_response'}});
 assert.equal((await fresh).body,'new');
});
