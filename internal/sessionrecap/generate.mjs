// This helper runs inside a managed V1 execution, inheriting its Codex auth
// projection. The temporary conversation has no workspace or external tools.
import {mkdtemp, writeFile, readFile, rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {spawn} from 'node:child_process';
const input = JSON.parse(Buffer.from(process.argv[2], 'base64').toString());
const dir = await mkdtemp(join(tmpdir(), 'pandbox-recap-'));
try {
 const schema = join(dir, 'schema.json'), output = join(dir, 'summary.json');
 await writeFile(schema, JSON.stringify({type:'object',properties:{summary:{type:'string'}},required:['summary'],additionalProperties:false}));
 const args = ['exec','--json','--ephemeral','--skip-git-repo-check','--sandbox','read-only','-m','gpt-6-luna','-c','model_reasoning_effort="low"','--output-schema',schema,'--output-last-message',output,'-C',dir];
 for (const name of ['apps','code_mode','code_mode_only','context_management','current_time_reminder','deferred_executor','enable_fanout','goals','hooks','image_generation','memories','multi_agent','multi_agent_v2','plugins','request_permissions_tool','shell_snapshot','shell_tool','standalone_web_search','token_budget','tool_suggest','unified_exec','view_image']) args.push('-c',`features.${name}=false`);
 for (const setting of ['cloud.skills.enabled=false','skills.include_instructions=false','tools.experimental_request_user_input.enabled=false','tools.update_plan.enabled=false','web_search="disabled"','project_doc_max_bytes=0']) args.push('-c',setting);
 // An isolated config retains only the credential projection; it does not load
 // the working conversation's MCP servers, hooks or project instructions.
 args.push('--ignore-user-config','-');
 const prompt = recapPrompt(input);
 const child = spawn('codex',args,{cwd:dir,env:process.env,stdio:['pipe','pipe','ignore']});
 let events='', limited=false;
 child.stdout.setEncoding('utf8').on('data', chunk=>{
  if (limited) return;
  if (events.length+chunk.length > 128*1024) { limited=true; return; }
  events+=chunk;
 });
 const timer = setTimeout(()=>child.kill('SIGKILL'),60000);
 try {
  await new Promise((resolve,reject)=>{
   child.once('error',reject); child.once('close',code=>code===0?resolve():reject(new Error('recap generation failed')));
   child.stdin.on('error',()=>{}); child.stdin.end(prompt);
  });
 } finally { clearTimeout(timer); }
 const result=JSON.parse(await readFile(output,'utf8'));
 if (typeof result.summary !== 'string' || !result.summary.trim()) throw new Error('empty recap');
 let usage;
 for (const line of events.split('\n')) {
  try {
   const event=JSON.parse(line);
   if (event.type==='turn.completed') usage=recapUsage(event.usage);
  } catch {}
 }
 console.log(JSON.stringify({summary:result.summary,usage}));
} finally { await rm(dir,{recursive:true,force:true}); }
