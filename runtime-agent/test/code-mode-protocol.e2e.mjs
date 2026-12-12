import assert from 'node:assert/strict';
import {spawn,execFileSync} from 'node:child_process';
import {readdir,realpath} from 'node:fs/promises';
import {dirname,join} from 'node:path';
import test from 'node:test';
const codex=process.env.PANDBOX_CODEX_E2E_BINARY;
async function findHost(root,depth=0){if(depth>10)return null;for(const e of await readdir(root,{withFileTypes:true}).catch(()=>[])){if(e.name==='codex-code-mode-host'&&e.isFile())return join(root,e.name);if(e.isDirectory()&&e.name!=='.git'){const found=await findHost(join(root,e.name),depth+1);if(found)return found;}}return null;}
function protocol(child){
 let bytes=Buffer.alloc(0);const messages=[];const waiters=new Set();
 const receive=chunk=>{bytes=Buffer.concat([bytes,chunk]);while(bytes.length>=4&&bytes.length>=bytes.readUInt32LE(0)+4){const length=bytes.readUInt32LE(0);assert.ok(length<1<<20);messages.push(JSON.parse(bytes.subarray(4,length+4)));bytes=bytes.subarray(length+4);for(const inspect of [...waiters])inspect();}};
 child.stdout.on('data',receive);
 const send=value=>{const payload=Buffer.from(JSON.stringify(value));const header=Buffer.alloc(4);header.writeUInt32LE(payload.length);child.stdin.write(Buffer.concat([header,payload]));};
 const wait=predicate=>new Promise((resolve,reject)=>{const timer=setTimeout(()=>{waiters.delete(inspect);reject(new Error('bounded Code Mode protocol wait expired'));},3000);const inspect=()=>{const at=messages.findIndex(predicate);if(at<0)return;clearTimeout(timer);waiters.delete(inspect);resolve(messages.splice(at,1)[0]);};waiters.add(inspect);inspect();});
 return{send,wait};
}

test('real pinned Code Mode allSettled: success, rejected, reversed and withheld replies', {skip:!codex,timeout:20000},async t=>{
 const version=execFileSync(codex,['--version'],{encoding:'utf8'}).trim();
 if(!/0\.163\.0/.test(version)){t.skip('rollout/host instrumentation requires pinned Codex 0.163.0; old fixture capability unavailable');return;}
 const host=process.env.PANDBOX_CODE_MODE_HOST??await findHost(dirname(dirname(dirname(dirname(await realpath(codex))))));
 assert.ok(host,'pinned Code Mode host artifact is missing');
 for(const scenario of ['success','rejected','reversed','withheld'])await t.test(scenario,async()=>{
  const child=spawn(host,[],{stdio:['pipe','pipe','pipe'],env:{PATH:process.env.PATH}});child.stderr.resume();
  const exited=new Promise(resolve=>child.once('close',resolve));const p=protocol(child);
  try{
   p.send({type:'connection/hello',supportedVersions:[1],requiredCapabilities:[],optionalCapabilities:['yield-observation','session-cell-execution-resource-limits']});
   const ready=await p.wait(x=>x.type==='connection/ready');assert.equal(ready.selectedVersion,1);
   p.send({type:'operation/request',id:1,request:{method:'session/open',sessionId:'fixture'}});
   assert.equal((await p.wait(x=>x.type==='operation/response'&&x.id===1)).result.status,'ok');
   p.send({type:'operation/request',id:2,request:{method:'session/execute',sessionId:'fixture',request:{tool_call_id:'outer-fixture',enabled_tools:[{name:'write_stdin',tool_name:{name:'write_stdin',namespace:null},description:'Fixture callback',kind:'function',input_schema:{type:'object'},output_schema:null}],source:'const r = await Promise.allSettled([tools.write_stdin({session_id:1164,chars:"",yield_time_ms:1000,max_output_tokens:1000}),tools.write_stdin({session_id:43621,chars:"",yield_time_ms:1000,max_output_tokens:1000})]);r.forEach((x,i)=>text({i,...x}));',yield_time_ms:100,max_output_tokens:1000}}});
   const started=await p.wait(x=>x.type==='operation/response'&&x.id===2);const cell=started.result.value.cellId;
   const callbacks=[await p.wait(x=>x.type==='delegate/request'),await p.wait(x=>x.type==='delegate/request')];
   assert.equal(callbacks.length,2);
   const ordered=scenario==='reversed'?[...callbacks].reverse():callbacks;
   const reply=(call,rejected=false)=>p.send({type:'delegate/response',id:call.id,result:rejected?{status:'error',message:'fixture tool failure'}:{status:'ok',value:{type:'tool/result',result:{exit_code:0}}}});
   reply(ordered[0],scenario==='rejected');if(scenario!=='withheld')reply(ordered[1]);
   const initial=await p.wait(x=>x.type==='execute/initialResponse'&&x.id===2);assert.equal(initial.result.status,'ok');
   if(scenario==='withheld'){
    assert.ok(initial.result.value.Yielded,'withheld callback must yield, not complete');
    reply(ordered[1]);
   }
   if(initial.result.value.Yielded){
    p.send({type:'operation/request',id:3,request:{method:'session/wait',sessionId:'fixture',request:{cell_id:cell,yield_time_ms:1000}}});
    const completed=await p.wait(x=>x.type==='operation/response'&&x.id===3);
    assert.equal(completed.result.status,'ok');
    assert.ok(completed.result.value.outcome?.LiveCell?.Result,`${scenario} callbacks did not complete real JavaScript cell after yielding`);
   }else{
    assert.ok(initial.result.value.Result,'settled callbacks did not complete real JavaScript cell');
   }
   console.log(`PANDBOX_CODE_MODE_RECEIPT version=0.163.0 transport=framed_stdio scenario=${scenario} outer_call_id=outer-fixture cell_id=${cell} callbacks=2 historical_rca=unproven`);
  }finally{child.kill('SIGKILL');await exited;}
 });
});
