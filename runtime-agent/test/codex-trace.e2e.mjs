import assert from 'node:assert/strict';
import test from 'node:test';
import http from 'node:http';
import {execFile} from 'node:child_process';
import {promisify} from 'node:util';
import {mkdtemp,mkdir,writeFile,rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {ProviderTraceTail} from '../src/provider-trace.mjs';
const exec=promisify(execFile),codex=process.env.PANDBOX_CODEX_E2E_BINARY;
test('pinned Codex emits real Code Mode trace boundaries through the production privacy decoder',{skip:!codex,timeout:20000},async t=>{
 const version=(await exec(codex,['--version'])).stdout.trim();if(!version.includes('0.163.0')){t.skip('trace schema unsupported by historical fixture version');return;}
 const root=await mkdtemp(join(tmpdir(),'pandbox-real-trace-'));t.after(()=>rm(root,{recursive:true,force:true,maxRetries:20,retryDelay:100}));
 // Codex can leave a background plugin clone after its main process closes.
 // Own the fixture's process group, including failure/timeout paths, before
 // deleting its private home. Never target another test's provider processes.
 const runFixture=async(args,traceRoot)=>{
  const operation=exec(codex,args,{cwd:root,env:{PATH:process.env.PATH,CODEX_HOME:home,FIXTURE_API_KEY:'AUTH_SECRET_CANARY',CODEX_ROLLOUT_TRACE_ROOT:traceRoot},detached:true,timeout:12000,maxBuffer:1<<20});
  operation.child.stdin.end();
  try{return await operation;}finally{
   try{process.kill(-operation.child.pid,'SIGKILL');}catch(error){if(error.code!=='ESRCH')throw error;}
  }
 };
 const home=join(root,'home'),trace=join(root,'trace');await mkdir(home);await mkdir(trace);
 let requests=0;
 const server=http.createServer(async(request,response)=>{
  for await(const _chunk of request){}requests++;
  response.writeHead(200,{'content-type':'text/event-stream'});
  const item=requests===1?{type:'custom_tool_call',call_id:'outer-trace-fixture',name:'exec',input:'const r=await Promise.allSettled([tools.write_stdin({session_id:1164,chars:"",yield_time_ms:1000,max_output_tokens:1000}),tools.write_stdin({session_id:43621,chars:"",yield_time_ms:1000,max_output_tokens:1000})]);r.forEach((x,i)=>text({i,...x}));'}:{type:'message',id:'fixture-message',role:'assistant',content:[{type:'output_text',text:'fixture complete'}]};
  response.end(`event: response.created\ndata: ${JSON.stringify({type:'response.created',response:{id:'response-'+requests}})}\n\nevent: response.output_item.done\ndata: ${JSON.stringify({type:'response.output_item.done',item})}\n\nevent: response.completed\ndata: ${JSON.stringify({type:'response.completed',response:{id:'response-'+requests,usage:{input_tokens:0,output_tokens:0,total_tokens:0}}})}\n\n`);
 });
 await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));t.after(()=>new Promise(resolve=>server.close(resolve)));
 await writeFile(join(home,'config.toml'),`model="gpt-5.1-codex"\nmodel_provider="fixture"\napproval_policy="never"\nsandbox_mode="danger-full-access"\n[model_providers.fixture]\nname="local fixture"\nbase_url="http://127.0.0.1:${server.address().port}/v1"\nenv_key="FIXTURE_API_KEY"\nwire_api="responses"\n[features]\ncode_mode=true\ncode_mode_host=true\n`);
 const completed=await runFixture(['exec','--skip-git-repo-check','--json','Run the deterministic local fixture. PROMPT_SECRET_CANARY'],trace);
 const decoded=[];await new ProviderTraceTail().poll(trace,event=>decoded.push(event));
 for(const expected of ['provider_code_cell_started','provider_tool_call_started','provider_tool_call_ended','provider_code_cell_initial_response','provider_code_cell_ended','provider_inference_started','provider_inference_completed','provider_codex_turn_ended'])assert.ok(decoded.some(e=>e.event===expected),`actual provider omitted ${expected}; received ${decoded.map(e=>e.event).join(',')}`);
 assert.ok(decoded.some(e=>e.outer_call_id==='outer-trace-fixture'));
 const thread=completed.stdout.split('\n').filter(Boolean).map(line=>JSON.parse(line)).find(event=>event.type==='thread.started')?.thread_id;
 assert.ok(thread,'real provider omitted thread identity needed for resume');
 const resumedTrace=join(root,'resumed-trace');await mkdir(resumedTrace);
 await runFixture(['exec','resume','--skip-git-repo-check','--json',thread,'Continue the deterministic fixture. RESUMED_PROMPT_CANARY'],resumedTrace);
 const continuation=[];await new ProviderTraceTail().poll(resumedTrace,event=>continuation.push(event));
 assert.ok(continuation.some(event=>event.thread_id===thread&&event.event==='provider_codex_turn_started'),'resumed turn lost provider thread correlation');
 decoded.push(...continuation);
 const serialized=JSON.stringify(decoded);for(const secret of ['PROMPT_SECRET_CANARY','RESUMED_PROMPT_CANARY','AUTH_SECRET_CANARY','Promise.allSettled','session_id'])assert.ok(!serialized.includes(secret));
 console.log(`PANDBOX_RESUMED_TRACE_RECEIPT thread_id=${thread} resumed_events=${continuation.length} source=real_codex_local_responses_fixture`);
 console.log(`PANDBOX_PROVIDER_TRACE_RECEIPT version=0.163.0 outer_call_id=outer-trace-fixture events=${decoded.length} boundary=provider_boundary_unobservable source=real_codex_local_responses_fixture historical_rca=unproven`);
});
