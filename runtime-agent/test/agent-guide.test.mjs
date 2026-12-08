import {test} from 'node:test';
import assert from 'node:assert/strict';
import {writeAgentGuides, instructionDirectory} from '../src/agent-guide.mjs';

const agents = {
 codex: {instructions:{variable:'CODEX_HOME',directory:'.codex',files:['AGENTS.override.md','AGENTS.md']}},
 claude: {instructions:{variable:'CLAUDE_CONFIG_DIR',directory:'.claude',files:['CLAUDE.md']}},
 future: {instructions:{variable:'FUTURE_HOME',directory:'.future',files:['FIRST','SECOND','LAST']}},
};
test('all instruction destinations are resolved and written through the same bounded helper',async()=>{
 const calls=[];
 const helper=(operation,args,limit)=>{
  const call={operation,args,limit,data:'',ended:false};calls.push(call);
  return {write:async data=>{call.data+=data},child:{stdin:{end:()=>{call.ended=true}}},completed:Promise.resolve(),abort:async()=>{}};
 };
 await writeAgentGuides(agents,{home:'/home/sandbox',environment:{CODEX_HOME:'/home/sandbox/custom/codex',CLAUDE_CONFIG_DIR:'/home/sandbox/custom/claude'}},'Same guide',{startFileHelper:helper});
 assert.deepEqual(calls.map(c=>c.args),[
  ['agent-guide','-root','/home/sandbox','-name','custom/codex','-files','AGENTS.override.md,AGENTS.md'],
  ['agent-guide','-root','/home/sandbox','-name','custom/claude','-files','CLAUDE.md'],
  ['agent-guide','-root','/home/sandbox','-name','.future','-files','FIRST,SECOND,LAST'],
 ]);
 assert(calls.every(c=>c.operation==='guide'&&c.limit===1&&c.data==='Same guide'&&c.ended));
 assert.equal(instructionDirectory(agents.claude.instructions,{}),'/home/sandbox/.claude');
});
test('guide targets cannot escape the process home and only failure codes are reported',async()=>{
 for(const directory of ['/home','/home/other','/home/sandbox','/tmp/unsafe']) {
  const failures=[];
  await writeAgentGuides({one:agents.codex},{home:'/home/sandbox',environment:{CODEX_HOME:directory}},'Guide',{
   startFileHelper:()=>{throw Error('helper must not run')},reportFailure:(kind,code)=>failures.push({kind,code}),
  });
  assert.deepEqual(failures,[{kind:'one',code:'agent_context_path_invalid'}]);
 }
});
test('an unsafe first entry cannot skip later agents, even when its audit fails',async()=>{
 const attempted=[],failures=[];
 await writeAgentGuides(agents,{home:'/home/sandbox',environment:{}},'Guide',{
  startFileHelper:(_operation,args)=>{
   attempted.push(args[4]);
   if(attempted.length===1)throw Object.assign(Error('PRIVATE_CONTENT'),{code:'EACCES'});
   return {write:async()=>{},child:{stdin:{end:()=>{}}},completed:Promise.resolve(),abort:async()=>{}};
  },
  reportFailure:(kind,code)=>{failures.push({kind,code});throw Error('PRIVATE_AUDIT_CONTENT')},
 });
 assert.deepEqual(attempted,['.codex','.claude','.future']);
 assert.deepEqual(failures,[{kind:'codex',code:'EACCES'}]);
 assert(!JSON.stringify(failures).includes('PRIVATE'));
});
