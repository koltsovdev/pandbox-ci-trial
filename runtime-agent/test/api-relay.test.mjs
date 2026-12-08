import test from 'node:test';
import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { createAPIRelay, API_DISPATCH_MARGIN_MS, AUTHORITY_CHECK_MS } from '../src/api-relay.mjs';
import { ClientWriter } from '../src/client-writer.mjs';
import { createMultiplexer } from '../src/multiplex.mjs';
import { frameByteLength } from '../src/framing.mjs';
const identity={session_id:'sandbox',incarnation:'runtime'};
function fixture(){
 let authorized=true;const frames=[];
 const relay=createAPIRelay({identity,authorized:()=>authorized});
 const client=()=>({logical:true,writer:{closed:false,limitBytes:2*1024*1024,pendingBytes:0,close(){this.closed=true},send:frame=>{frames.push(frame);return true;}}});
 const subscribe=(owner,generation)=>relay.handle(owner,{type:'api.subscribe',request_id:generation,sandbox_id:'sandbox',runtime_incarnation:'runtime',relay_generation:generation});
 const reply=(owner,request,body='ok')=>relay.handle(owner,{...request,type:'api.response',response:{status:200,body,headers:{}}});
 return {relay,client,subscribe,reply,frames,setAuthorized:value=>{authorized=value}};
}
test('relay waits are bounded, canceled and never replayed across generations',async t=>{
 const f=fixture();t.after(()=>f.relay.close());
 await assert.rejects(f.relay.request({}),error=>error.reason==='relay_unavailable'&&error.outcome==='not_dispatched');
 const first=f.client();f.subscribe(first,'first');
 // The byte budget is the HTTP endpoint's: no count here.
 const one=f.relay.request({body:'one'}),two=f.relay.request({body:'two'});
 assert.equal(f.relay.pending,2);
 const oldRequest=f.frames.find(frame=>frame.type==='api.request');
 f.relay.detach(first);
 await assert.rejects(one,error=>error.outcome==='outcome_unknown');await assert.rejects(two,error=>error.outcome==='outcome_unknown');
 assert.equal(f.relay.pending,0);
 const second=f.client();f.subscribe(second,'second');
 assert.equal(f.frames.filter(frame=>frame.type==='api.request').length,2,'reconnect must not replay');
 const current=f.relay.request({body:'fresh'});
 f.reply(first,oldRequest,'late');assert.equal(f.relay.pending,1);
 f.reply(second,f.frames.at(-1));assert.equal((await current).body,'ok');
 const abort=new AbortController();const canceled=f.relay.request({body:'cancel'},abort.signal);abort.abort();
 await assert.rejects(canceled,error=>error.outcome==='outcome_unknown');assert.equal(f.frames.at(-1).type,'api.cancel');assert.equal(f.relay.pending,0);
 f.setAuthorized(false);await assert.rejects(f.relay.request({}),error=>error.reason==='relay_unavailable');
});
test('relay rejects forged identity, duplicate owners and oversized serialized frames',async t=>{
 const f=fixture();t.after(()=>f.relay.close());const first=f.client();
 assert.throws(()=>f.relay.handle(first,{type:'api.subscribe',relay_generation:'x',sandbox_id:'neighbor',runtime_incarnation:'runtime'}));
 f.subscribe(first,'first');assert.throws(()=>f.subscribe(f.client(),'second'));
 await assert.rejects(f.relay.request({body:'x'.repeat(1024*1024)}),error=>error.reason==='request_too_large');
 assert.equal(f.relay.pending,0);
});

test('authority expiry closes the logical owner so a renewed lease can reconnect',async t=>{
 t.mock.timers.enable({apis:['setInterval']});
 const f=fixture();t.after(()=>f.relay.close());const first=f.client();f.subscribe(first,'expired');
 const operation=f.relay.request({body:'accepted'});const lost=assert.rejects(operation,error=>error.outcome==='outcome_unknown');
 f.setAuthorized(false);t.mock.timers.tick(AUTHORITY_CHECK_MS);await lost;
 assert.equal(first.writer.closed,true,'Manager owner must observe EOF and recover');
 f.setAuthorized(true);const next=f.client();f.subscribe(next,'renewed');
 const fresh=f.relay.request({body:'new'});f.reply(next,f.frames.at(-1));assert.equal((await fresh).body,'ok');
});
test('relay overload preserves the shared physical writer and neighboring output',async t=>{
 const f=fixture();t.after(()=>f.relay.close());
 const socket=new EventEmitter();socket.destroyed=false;socket.write=()=>true;
 socket.destroy=()=>{socket.destroyed=true;socket.emit('close')};
 const writer=new ClientWriter(socket,4096);const client={logical:true,writer};f.subscribe(client,'budget');await writer.onIdle();
 assert.equal(writer.send({type:'terminal.output',data:'x'.repeat(3000)}),true);
 await assert.rejects(f.relay.request({body:'x'.repeat(1800)}),error=>error.reason==='relay_overloaded'&&error.outcome==='not_dispatched');
 assert.equal(f.relay.pending,0);assert.equal(socket.destroyed,false);assert.equal(writer.closed,false);
 await writer.onIdle();assert.equal(writer.pendingBytes,0);
 const response=f.relay.request({body:'fresh'},undefined,'fresh');
 f.reply(client,{request_id:'fresh',relay_generation:'budget',sandbox_id:'sandbox',runtime_incarnation:'runtime'});
 assert.equal((await response).body,'ok');assert.equal(socket.destroyed,false);
});
test('a refused write is not dispatched and cancellation never overflows the writer',async t=>{
 const f=fixture();t.after(()=>f.relay.close());const client=f.client();f.subscribe(client,'refused');
 client.writer.send=()=>false;
 await assert.rejects(f.relay.request({}),error=>error.reason==='relay_unavailable'&&error.outcome==='not_dispatched');
 assert.equal(f.relay.pending,0);
 let writes=0;client.writer.send=()=>{writes++;return true;};f.subscribe(client,'cancel');writes=0;
 const abort=new AbortController();const response=f.relay.request({},abort.signal);
 client.writer.pendingBytes=client.writer.limitBytes;abort.abort();
 await assert.rejects(response,error=>error.outcome==='outcome_unknown');assert.equal(writes,1);assert.equal(f.relay.pending,0);
});
test('relay expiry uses the socket deadline and preserves the timeout reason',async t=>{
 const f=fixture();t.after(()=>f.relay.close());const client=f.client();f.subscribe(client,'deadline');
 t.mock.timers.enable({apis:['setTimeout','Date']});
 const request=f.relay.request({},undefined,'timeout',Date.now()+API_DISPATCH_MARGIN_MS+500);
 const rejected=assert.rejects(request,error=>error.reason==='request_timeout'&&error.outcome==='outcome_unknown');
 t.mock.timers.tick(API_DISPATCH_MARGIN_MS+499);assert.equal(f.relay.pending,1);
 t.mock.timers.tick(1);await rejected;assert.equal(f.relay.pending,0);assert.equal(f.frames.at(-1).type,'api.cancel');
});
test('a request without time to reach the Manager is not dispatched',async t=>{
 const f=fixture();t.after(()=>f.relay.close());const client=f.client();f.subscribe(client,'margin');
 t.mock.timers.enable({apis:['setTimeout','Date']});
 await assert.rejects(f.relay.request({},undefined,'late',Date.now()+API_DISPATCH_MARGIN_MS-1),error=>error.reason==='request_timeout'&&error.outcome==='not_dispatched');
 assert.equal(f.frames.filter(frame=>frame.type==='api.request').length,0);assert.equal(f.relay.pending,0);
 const neighbor=f.relay.request({},undefined,'neighbor',Date.now()+API_DISPATCH_MARGIN_MS);
 f.reply(client,f.frames.at(-1));assert.equal((await neighbor).body,'ok');
});
test('Manager rejections keep their reason and are never dispatched',async t=>{
 const f=fixture();t.after(()=>f.relay.close());const client=f.client();f.subscribe(client,'rejected');
 for(const [reason,expected] of [['request_timeout','request_timeout'],['relay_overloaded','relay_overloaded'],['forged_reason','relay_overloaded']]){
  const operation=f.relay.request({});const frame=f.frames.at(-1);
  f.relay.handle(client,{...frame,type:'api.rejected',request:undefined,reason,outcome:'outcome_unknown'});
  await assert.rejects(operation,error=>error.reason===expected&&error.outcome==='not_dispatched');assert.equal(f.relay.pending,0);
 }
});

// The shared writer's reader is slow (nothing drains).
// The relay fills half of the writer at most, its frames counted with their
// channel wrapping; control and observation keep the other half, and the
// shared socket is never destroyed.
test('a slow transport reader leaves control and observation half the writer',async t=>{
 const f=fixture();t.after(()=>f.relay.close());
 const socket=new EventEmitter();socket.destroyed=false;socket.write=()=>false;
 socket.destroy=()=>{socket.destroyed=true;socket.emit('close')};
 const physical=new ClientWriter(socket,64*1024);const parent={writer:physical};
 let relayClient;
 const mux=createMultiplexer({maxBytes:1<<20,maxItems:64,createClient:writer=>(relayClient={writer}),
  dispatch:(client,message)=>f.relay.handle(client,message),detach:()=>{}});
 mux.handle(parent,{type:'channel.message',channel_id:'relay',payload:{type:'api.subscribe',request_id:'ready',sandbox_id:'sandbox',runtime_incarnation:'runtime',relay_generation:'slow'}});
 await relayClient.queue.onIdle();
 const message={type:'api.request',request:{body:'x'.repeat(100)}};
 assert.ok(relayClient.writer.frameBytes(message)>frameByteLength(message),'the wrapping is counted');
 const requests=[];let refused;
 for(let i=0;i<64&&!refused;i++){
  const operation=f.relay.request({body:'x'.repeat(4000)});operation.catch(()=>{});
  await Promise.race([operation.catch(error=>{refused=error;}),new Promise(resolve=>setImmediate(resolve))]);
  if(!refused)requests.push(operation);
 }
 assert.equal(refused?.reason,'relay_overloaded');assert.equal(refused?.outcome,'not_dispatched');
 assert.ok(physical.pendingBytes<=physical.limitBytes/2,`relay holds ${physical.pendingBytes} of ${physical.limitBytes}`);
 assert.ok(requests.length>=5);
 assert.equal(physical.send({type:'terminal.output',data:'x'.repeat(20*1024)}),true,'observation still fits');
 assert.equal(physical.send({type:'authority.heartbeat'}),true,'control still fits');
 assert.equal(socket.destroyed,false);assert.equal(physical.closed,false);
});
test('the room check counts a frame with its channel wrapping',async t=>{
 const f=fixture();t.after(()=>f.relay.close());const client=f.client();
 client.writer.limitBytes=8192;client.writer.frameBytes=message=>frameByteLength(message)+1000;
 f.subscribe(client,'wrapped');
 // About 3.3 KB as a payload, past half of the writer once wrapped.
 await assert.rejects(f.relay.request({body:'x'.repeat(3000)}),error=>error.reason==='relay_overloaded'&&error.outcome==='not_dispatched');
 assert.equal(f.frames.filter(frame=>frame.type==='api.request').length,0);
});
