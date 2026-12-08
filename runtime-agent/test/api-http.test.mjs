import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import net from 'node:net';
import { once } from 'node:events';
import { mkdtemp, rm, stat, mkdir, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { execFile } from 'node:child_process';
import { startAPIHTTP, API_MAX_BODY, apiRequestCharge } from '../src/api-http.mjs';
import { createAPIRelay, API_DEADLINE_MS, API_RELAY_BUDGET_BYTES, API_RESPONSE_QUOTA_BYTES } from '../src/api-relay.mjs';
const run=promisify(execFile), id='api-'+'1'.repeat(32);
function request(socketPath,body='',headers={}){
 return new Promise((resolve,reject)=>{const req=http.request({socketPath,path:'/search?page=2',method:'POST',headers:{host:id,...headers}},res=>{const chunks=[];res.on('data',chunk=>chunks.push(chunk));res.on('end',()=>resolve({status:res.statusCode,headers:res.headers,body:Buffer.concat(chunks).toString()}));});req.on('error',reject);req.end(body);});
}
test('ordinary curl reaches bounded Unix HTTP with write-only placeholder headers',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-http-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const socketPath=join(root,'api.sock');const observed=[];
 const server=await startAPIHTTP({socketPath,gid:process.getgid(),relay:{async request(payload,_signal,requestID){observed.push({...payload,requestID});return {status:429,headers:{'Content-Type':['text/plain']},body:Buffer.from('limited').toString('base64'),outcome:'upstream_response'};}}});t.after(()=>server.close());
 const result=await run('curl',['--silent','--show-error','--unix-socket',socketPath,'-u','{{TOKEN}}:token',`http://${id}/search?page=2`]);
 assert.equal(result.stdout,'limited');assert.equal(observed[0].headers.authorization[0],'Basic '+Buffer.from('{{TOKEN}}:token').toString('base64'));
 const response=await request(socketPath,'body',{'Authorization':'Bearer {{TOKEN}}'});
 assert.equal(response.status,429);assert.equal(response.headers['x-pandbox-request-id'],observed[1].requestID);
 assert.equal(Buffer.from(observed[1].body,'base64').toString(),'body');assert.equal((await stat(socketPath)).mode&0o777,0o660);
 const large=await request(socketPath,'x'.repeat(API_MAX_BODY+1));assert.equal(large.status,413);assert.equal(observed.length,2);
 const forged=await request(socketPath,'',{host:'http://evil'});assert.equal(forged.status,400);
});
test('socket parent cannot be replaced by payload',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-http-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const outside=join(root,'outside');await mkdir(outside);await symlink(outside,join(root,'unsafe'));
 await assert.rejects(startAPIHTTP({socketPath:join(root,'unsafe','api.sock'),gid:process.getgid(),relay:{}}),/directory_invalid/);
});
const get=(socketPath,headers={})=>new Promise((resolve,reject)=>{const req=http.request({socketPath,path:'/status',method:'GET',agent:false,headers:{host:id,...headers}},res=>{const chunks=[];res.on('data',chunk=>chunks.push(chunk));res.on('end',()=>resolve({status:res.statusCode,headers:res.headers,body:Buffer.concat(chunks).toString()}));});req.on('error',reject);req.end();});
const settled=async(condition,what)=>{for(let i=0;i<2000&&!condition();i++)await new Promise(resolve=>setTimeout(resolve,1));assert.ok(condition(),what);};
// A relay whose requests wait until released; it records what it was given.
function heldRelay(){
 const held=[];
 return {held,relay:{request(payload,signal){return new Promise(resolve=>held.push({payload,signal,resolve}));}},
  release(body=''){for(const entry of held.splice(0))entry.resolve({status:200,headers:{},body:Buffer.from(body).toString('base64')});}};
}
// The byte budget admits about 20 small
// requests at once; when it is spent, a request with a valid body is refused
// before it is read or dispatched, and the charges are released.
test('about 20 small requests run at once and the next one is refused before dispatch',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-budget-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const h=heldRelay();const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay:h.relay});t.after(()=>server.close());
 const first=get(server.socketPath);await settled(()=>h.held.length===1,'first held');
 // An ordinary GET has no Content-Length: no body, and no body reserve.
 const charge=server.chargedBytes;
 assert.equal(charge,apiRequestCharge({headers:{host:[id],connection:['close']},target:'/status',bodyBytes:0}));
 const fit=Math.floor(API_RELAY_BUDGET_BYTES/charge);assert.ok(fit>=20,`${fit} small requests fit`);
 const rest=Array.from({length:fit-1},()=>get(server.socketPath));
 await settled(()=>h.held.length===fit,`${fit} held`);
 const refused=await request(server.socketPath,'x'.repeat(1000));
 assert.equal(refused.status,503);assert.equal(refused.headers['x-pandbox-error'],'relay_overloaded');assert.equal(refused.headers['x-pandbox-outcome'],'not_dispatched');
 assert.equal(h.held.length,fit,'the refused request was not dispatched');assert.equal(server.chargedBytes,fit*charge);
 h.release('ok');
 for(const result of await Promise.all([first,...rest]))assert.equal(result.status,200);
 await settled(()=>server.chargedBytes===0,'charges released');
});
// Scenarios 1 and 3 by the published numbers (environment.md): with a
// declared 512 KiB body only 14 requests fit, so the base64 of the body is
// charged; without it 23 would. The next one is refused before dispatch.
test('14 requests with a 512 KiB body run at once and the next one is refused',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-large-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const h=heldRelay();const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay:h.relay});t.after(()=>server.close());
 const body=Buffer.alloc(API_MAX_BODY,'b'),large=()=>request(server.socketPath,body,{'Content-Length':String(body.length)});
 const admitted=Array.from({length:14},large);
 await settled(()=>h.held.length===14,'14 held');
 const refused=await large();
 assert.equal(refused.status,503);assert.equal(refused.headers['x-pandbox-error'],'relay_overloaded');assert.equal(refused.headers['x-pandbox-outcome'],'not_dispatched');
 assert.equal(h.held.length,14,'the refused request was not dispatched');
 assert.equal(Buffer.from(h.held[0].payload.body,'base64').length,API_MAX_BODY);
 h.release('ok');
 for(const result of await Promise.all(admitted))assert.equal(result.status,200);
 await settled(()=>server.chargedBytes===0,'charges released');
});
// Scenario 3: a chunked body has no declared size: it reserves the largest
// body up front, and is answered.
test('a chunked request is charged at the body maximum and answered',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-chunked-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const h=heldRelay();const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay:h.relay});t.after(()=>server.close());
 const response=new Promise((resolve,reject)=>{
  const req=http.request({socketPath:server.socketPath,path:'/upload',method:'POST',agent:false,headers:{host:id,'Transfer-Encoding':'chunked'}},res=>{const chunks=[];res.on('data',chunk=>chunks.push(chunk));res.on('end',()=>resolve({status:res.statusCode,body:Buffer.concat(chunks).toString()}));});
  req.on('error',reject);req.write('first ');req.end('second');
 });
 await settled(()=>h.held.length===1,'held');
 assert.equal(server.chargedBytes,apiRequestCharge({headers:{host:[id],'transfer-encoding':['chunked'],connection:['close']},target:'/upload',bodyBytes:API_MAX_BODY}));
 // Independently of apiRequestCharge: at least the base64 of the largest body and the response quota.
 assert.ok(server.chargedBytes>=Math.ceil(API_MAX_BODY/3)*4+API_RESPONSE_QUOTA_BYTES,`${server.chargedBytes} covers the reserved body`);
 assert.equal(Buffer.from(h.held[0].payload.body,'base64').toString(),'first second');
 h.release('stored');assert.deepEqual(await response,{status:200,body:'stored'});
 await settled(()=>server.chargedBytes===0,'released');
});
// Scenario 7 and the release order (coordinator): a response buffered for a
// slow HTTP client stays charged after the handler returned; a socket closed
// first cancels the work, and the charge is kept until the handler ended.
test('a charge is released only once the handler ended and the response closed',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-release-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let returned=0;const large=Buffer.alloc(API_MAX_BODY,'x').toString('base64');
 let barrier,canceled;
 const relay={async request(payload,signal){
  if(payload.target==='/large'){returned++;return {status:200,headers:{},body:large};}
  signal.addEventListener('abort',()=>{canceled=true;},{once:true});
  await new Promise(resolve=>{barrier=resolve;});return {status:200,headers:{},body:''};
 }};
 const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay});t.after(()=>server.close());
 const slow=net.createConnection(server.socketPath);t.after(()=>slow.destroy());await once(slow,'connect');
 slow.pause();slow.write(`GET /large HTTP/1.1\r\nHost: ${id}\r\n\r\n`);
 await settled(()=>returned===1,'handler answered');
 for(let i=0;i<20;i++)await new Promise(resolve=>setImmediate(resolve));
 assert.ok(server.chargedBytes>0,'the buffered response keeps its charge after the handler returned');
 let read=0;slow.on('data',chunk=>{read+=chunk.length;});slow.resume();await once(slow,'end');
 assert.ok(read>API_MAX_BODY);await settled(()=>server.chargedBytes===0,'released once the response closed');
 const closing=net.createConnection(server.socketPath);await once(closing,'connect');closing.on('error',()=>{});
 closing.write(`GET /held HTTP/1.1\r\nHost: ${id}\r\n\r\n`);
 await settled(()=>barrier!==undefined,'dispatched');const charge=server.chargedBytes;
 closing.destroy();await settled(()=>canceled===true,'the closed socket cancels the work');
 for(let i=0;i<20;i++)await new Promise(resolve=>setImmediate(resolve));
 assert.equal(server.chargedBytes,charge,'kept until the handler ended');
 barrier();await settled(()=>server.chargedBytes===0,'released once the handler ended');
});
// HTTP/1.1 (RFC 9112 section 6.3): a declared body over the maximum is
// refused before it is read or charged.
test('a declared body over the maximum is refused before it is read',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-declared-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let relayed=0;const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay:{async request(){relayed++;return {status:200,headers:{},body:''};}}});t.after(()=>server.close());
 const socket=net.createConnection(server.socketPath);t.after(()=>socket.destroy());await once(socket,'connect');
 const chunks=[];socket.on('data',chunk=>chunks.push(chunk));socket.on('error',()=>{});
 socket.write(`POST /upload HTTP/1.1\r\nHost: ${id}\r\nContent-Length: ${API_MAX_BODY+1}\r\n\r\n`);
 await settled(()=>Buffer.concat(chunks).toString().includes('\r\n\r\n'),'answered');
 assert.match(Buffer.concat(chunks).toString(),/HTTP\/1.1 413[\s\S]*X-Pandbox-Error: request_too_large/i);
 assert.equal(relayed,0);assert.equal(server.chargedBytes,0);
});
test('deadline flushes an outcome response and cancels the real relay wait',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-timeout-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let admitted;const incoming=new Promise(resolve=>{admitted=resolve});const frames=[];
 const relay=createAPIRelay({identity:{session_id:'sandbox',incarnation:'runtime'},authorized:()=>true});t.after(()=>relay.close());
 const client={logical:true,writer:{limitBytes:2*1024*1024,pendingBytes:0,closed:false,send(frame){frames.push(frame);if(frame.type==='api.request')admitted(frame);return true;}}};
 relay.handle(client,{type:'api.subscribe',request_id:'ready',sandbox_id:'sandbox',runtime_incarnation:'runtime',relay_generation:'deadline'});
 const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay});t.after(()=>server.close());
 t.mock.timers.enable({apis:['setTimeout','Date']});
 const response=request(server.socketPath,'POST effect');const frame=await incoming;
 assert.ok(frame.deadline_unix_ms<=Date.now()+API_DEADLINE_MS);
 t.mock.timers.tick(API_DEADLINE_MS);
 const result=await response;
 assert.equal(result.status,503);assert.equal(result.headers['x-pandbox-error'],'request_timeout');
 assert.equal(result.headers['x-pandbox-outcome'],'outcome_unknown');assert.ok(result.headers['x-pandbox-request-id']);
 assert.equal(frames.at(-1).type,'api.cancel');assert.equal(relay.pending,0);
});
test('deadline before an incomplete upload reports not dispatched and releases admission',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-upload-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let calls=0;const relay={async request(){calls++;return {status:200,headers:{},body:''}}};
 let scheduled;const timerReady=new Promise(resolve=>{scheduled=resolve});
 const createServer=http.createServer;
 t.mock.method(http,'createServer',(options,handler)=>{
  const server=createServer(options,handler);server.on('request',()=>scheduled());return server;
 });
 const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay});t.after(()=>server.close());
 t.mock.timers.enable({apis:['setTimeout','Date']});
 const response=new Promise((resolve,reject)=>{
  const req=http.request({socketPath:server.socketPath,path:'/status',method:'POST',headers:{host:id,'Content-Length':100}},res=>{res.resume();res.on('end',()=>resolve(res));});
  req.on('error',reject);req.write('partial');
 });
 await timerReady;t.mock.timers.tick(API_DEADLINE_MS);
 const result=await response;assert.equal(result.statusCode,503);assert.equal(result.headers['x-pandbox-outcome'],'not_dispatched');assert.equal(calls,0);
 t.mock.restoreAll();t.mock.timers.reset();
 assert.equal((await request(server.socketPath)).status,200);assert.equal(calls,1);
});
test('real slow headers and incomplete upload retain the API timeout outcome', {timeout:20_000},async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-parser-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let calls=0;const relay={async request(){calls++;return {status:200,headers:{},body:''}}};
 // Production keeps Node's own request timeout off, so it can never answer a
 // slow upload before the handler's 30 s deadline. Pin that here; the real
 // exchange below then uses a 5 s handler deadline, which still ends after
 // Node's 5 s headers deadline and several of its 1 s connection checks.
 let parser;const createServer=http.createServer;
 t.mock.method(http,'createServer',(options,handler)=>(parser=createServer(options,handler)));
 const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay,deadlineMs:5_000});t.after(()=>server.close());
 t.mock.restoreAll();
 assert.equal(parser.requestTimeout,0);
 const socket=net.createConnection(server.socketPath);t.after(()=>socket.destroy());const chunks=[];
 socket.on('data',chunk=>chunks.push(chunk));socket.on('error',()=>{});await once(socket,'connect');
 socket.write(`POST /status HTTP/1.1\r\nHost: ${id}\r\n`);
 // Real time separates Node's parser deadline from the handler's deadline.
 await new Promise(resolve=>setTimeout(resolve,2_000));
 socket.write('Content-Length: 100\r\n\r\npartial');await once(socket,'close');
 const result=Buffer.concat(chunks).toString();
 assert.match(result,/HTTP\/1.1 503/);assert.match(result,/X-Pandbox-Error: request_timeout/i);
 assert.match(result,/X-Pandbox-Outcome: not_dispatched/i);assert.equal(calls,0);
 assert.equal((await request(server.socketPath)).status,200);assert.equal(calls,1);
});
function realRelay(t){
 const frames=[],waiters=[];
 const relay=createAPIRelay({identity:{session_id:'sandbox',incarnation:'runtime'},authorized:()=>true});t.after(()=>relay.close());
 const client={logical:true,writer:{limitBytes:2*1024*1024,pendingBytes:0,closed:false,send(frame){frames.push(frame);for(const waiter of waiters.splice(0))if(!waiter())waiters.push(waiter);return true;}}};
 relay.handle(client,{type:'api.subscribe',request_id:'ready',sandbox_id:'sandbox',runtime_incarnation:'runtime',relay_generation:'http'});
 // Resolves with the next unclaimed frame of this type, now or when it is sent.
 const frame=type=>new Promise(resolve=>{
  const take=()=>{const found=frames.find(item=>item.type===type&&!item.seen);if(found){found.seen=true;resolve(found);}return !!found;};
  if(!take())waiters.push(take);
 });
 return {relay,client,frames,frame};
}
async function serve(t,relay){
 const root=await mkdtemp(join(tmpdir(),'api-relay-http-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay});t.after(()=>server.close());return server;
}
test('a client that disconnects after dispatch cancels its relay request',async t=>{
 const r=realRelay(t);const server=await serve(t,r.relay);
 const req=http.request({socketPath:server.socketPath,path:'/mutate',method:'POST',headers:{host:id}});req.on('error',()=>{});req.end('effect');
 const sent=await r.frame('api.request');const canceled=r.frame('api.cancel');
 req.destroy();
 assert.equal((await canceled).request_id,sent.request_id);assert.equal(r.relay.pending,0);
});
test('Manager rejections reach the caller as not dispatched with their reason',async t=>{
 const r=realRelay(t);const server=await serve(t,r.relay);
 for(const reason of ['relay_overloaded','request_timeout']){
  const response=request(server.socketPath,'body');const sent=await r.frame('api.request');
  r.relay.handle(r.client,{...sent,type:'api.rejected',request:undefined,reason,outcome:'not_dispatched'});
  const result=await response;
  assert.equal(result.status,503);assert.equal(result.headers['x-pandbox-error'],reason);assert.equal(result.headers['x-pandbox-outcome'],'not_dispatched');
 }
});
test('a malformed Manager response is reported as invalid_relay_response with unknown outcome',async t=>{
 const r=realRelay(t);const server=await serve(t,r.relay);
 for(const response of [{status:99,headers:{},body:''},{status:200,headers:{},body:7},{status:200,body:''},null]){
  const pendingResult=request(server.socketPath,'body');const sent=await r.frame('api.request');
  r.relay.handle(r.client,{...sent,type:'api.response',request:undefined,response});
  const result=await pendingResult;
  assert.equal(result.status,502);assert.equal(result.headers['x-pandbox-error'],'invalid_relay_response');assert.equal(result.headers['x-pandbox-outcome'],'outcome_unknown');
 }
});
test('a locally rejected header set names its cause without echoing values',async t=>{
 const root=await mkdtemp(join(tmpdir(),'api-http-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let relayed=0;const server=await startAPIHTTP({socketPath:join(root,'api.sock'),gid:process.getgid(),relay:{async request(){relayed++;return {status:200,headers:{},body:''};}}});t.after(()=>server.close());
 const duplicate=await request(server.socketPath,'',{Authorization:['Bearer {{TOKEN}}','Bearer value-canary']});
 assert.equal(duplicate.status,400);assert.equal(duplicate.headers['x-pandbox-error'],'invalid_headers');assert.equal(duplicate.body,'invalid_headers\nRejected header: Authorization.\n');
 const oversized=await request(server.socketPath,'',{'X-Quoted':'"'.repeat(9000)});
 assert.equal(oversized.status,400);assert.equal(oversized.body,'invalid_headers\nThe request headers are too large for the relay; send fewer or shorter headers.\n');
 assert.equal(relayed,0);
});
