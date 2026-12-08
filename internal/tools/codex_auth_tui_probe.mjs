// Shared by production artifact verification and the standalone CI matrix.
import fs from 'node:fs';
import { createRequire } from 'node:module';
const require=createRequire(import.meta.url);
const deps=process.env.PANDBOX_RUNTIME_AGENT_NODE_MODULES;
if(!deps) throw new Error('PANDBOX_RUNTIME_AGENT_NODE_MODULES is required');
const pty=require(`${deps}/node-pty`); const {Terminal}=require(`${deps}/@xterm/headless`);
const [binary,workspace]=process.argv.slice(2); const terminal=new Terminal({cols:120,rows:40,scrollback:2000,allowProposedApi:true});
const child=pty.spawn(binary,['--no-alt-screen','--sandbox','read-only','-C',workspace],{name:'xterm-256color',cols:120,rows:40,cwd:workspace,env:{...process.env,TERM:'xterm-256color'}});
terminal.onData(data=>child.write(data)); for(const id of [10,11]) terminal.parser.registerOscHandler(id,data=>{if(data==='?'){child.write(`\x1b]${id};rgb:0303/0303/0303\x1b\\`);return true}return false});
const prompt='Write a short greeting.';
let migrationHandled=false,typed=false,typeAttempts=0,submitAttempts=0,composerSubmits=0,success=false,lastScreen='',finished=false,nextInputAt=Date.now()+750;
const timeout=setTimeout(()=>{if(!finished){fs.writeFileSync(`${workspace}/tui-timeout-screen.txt`,lastScreen);child.kill('SIGTERM')}},35000);
// Input may become available after the last startup redraw. Drive the bounded
// interaction from the latest rendered screen instead of requiring another
// output event to re-arm a timer. Bracketed paste submits the prompt as one
// input operation rather than a burst of individual synthetic key events.
const inputTimer=setInterval(()=>{
  if(finished||success||Date.now()<nextInputAt)return;
  if(!migrationHandled&&lastScreen.includes('Try new model')&&lastScreen.includes('Use existing model')){
    migrationHandled=true;child.write('\x1b[B\r');nextInputAt=Date.now()+750;return;
  }
  if(lastScreen.includes(prompt))typed=true;
  if(typed&&lastScreen.includes(prompt)&&composerSubmits<5){
    submitAttempts++;composerSubmits++;child.write('\r');nextInputAt=Date.now()+750;
  }else if(lastScreen.includes('Ask Codex to do anything')&&typeAttempts<5){
    // A startup redraw can discard pasted input after it was briefly visible.
    // Re-arm only for the currently empty composer, within the same attempt
    // and deadline budget; stale rendered input is not proof of submission.
    typed=false;
    // A discarded composer is a new input delivery. Keep its Enter budget
    // separate from the diagnostic total; the five paste and 35 s limits
    // still bound the entire probe, including repeated startup redraws.
    composerSubmits=0;
    typeAttempts++;child.write(`\x15\x1b[200~${prompt}\x1b[201~`);nextInputAt=Date.now()+750;
  }
},100);
child.onData(data=>terminal.write(data,()=>{const buffer=terminal.buffer.active;const start=buffer.baseY??Math.max(0,buffer.length-40);lastScreen=Array.from({length:buffer.length-start},(_,i)=>buffer.getLine(start+i)?.translateToString(true)??'').join('\n');if(submitAttempts>0&&!success&&lastScreen.includes('projection-ok')){success=true;child.kill('SIGTERM')}}));
child.onExit(({exitCode})=>{finished=true;clearTimeout(timeout);clearInterval(inputTimer);terminal.dispose();console.log(JSON.stringify({mode:'tui',exitCode,projection_ok:success,...(!success?{type_attempts:typeAttempts,submit_attempts:submitAttempts,screen_tail:lastScreen.slice(-2000)}:{})}));process.exit(success?0:1)});
