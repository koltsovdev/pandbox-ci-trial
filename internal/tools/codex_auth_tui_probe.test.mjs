import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawn } from 'node:child_process';
import { observeProbeProcess } from './codex_auth_probe_result.mjs';

async function fixture(t, acceptsInput, discardFirstInput=false, discardedSubmits=1) {
  const directory=await mkdtemp(join(tmpdir(),'pandbox-tui-input-'));
  t.after(()=>rm(directory,{recursive:true,force:true}));
  await mkdir(join(directory,'node-pty'));
  await mkdir(join(directory,'@xterm/headless'),{recursive:true});
  // Only complete bracketed paste is accepted; ordinary typing produces no
  // further redraw. A successful result still requires rendered assistant output.
  await writeFile(join(directory,'node-pty/index.js'), `
exports.spawn=()=>{
  let output,exit,typed=false,pastes=0,submits=0;
  return {
    onData(fn){output=fn;setTimeout(()=>output('Ask Codex to do anything'),10)},
    onExit(fn){exit=fn;${acceptsInput?'':'setTimeout(()=>exit({exitCode:0}),20)'}},
    write(value){if(value==='\\x15\\x1b[200~Write a short greeting.\\x1b[201~'){typed=true;pastes++;output('Write a short greeting.')}else if(typed&&value==='\\r'){if(${discardFirstInput}&&pastes===1){if(++submits>=${discardedSubmits}){typed=false;output('Ask Codex to do anything')}}else{output('projection-ok')}}},
    kill(){setTimeout(()=>exit({exitCode:0}),0)},
  };
};`);
  await writeFile(join(directory,'@xterm/headless/index.js'), `
exports.Terminal=class {
  lines=[];parser={registerOscHandler(){}};
  buffer={active:{length:0,baseY:0,getLine:i=>({translateToString:()=>this.lines[i]})}};
  onData(){};write(text,done){this.lines.push(text);this.buffer.active.length=this.lines.length;this.buffer.active.baseY=this.lines.length-1;done()};dispose(){};
};`);
  const child=spawn(process.execPath,[new URL('./codex_auth_tui_probe.mjs',import.meta.url).pathname,'fixture',directory],{
    env:{...process.env,PANDBOX_RUNTIME_AGENT_NODE_MODULES:directory},stdio:['ignore','pipe','pipe'],
  });
  return observeProbeProcess(child,{timeoutMS:discardedSubmits>1?15000:5000});
}

test('TUI probe delivers a complete prompt with no extra startup redraw',async t=>{
  const result=await fixture(t,true);
  assert.equal(result.timedOut,false);
  assert.equal(result.exitCode,0,result.stderr.toString());
  assert.equal(JSON.parse(result.stdout).projection_ok,true);
});

test('TUI exit without a verified assistant reply is rejected',async t=>{
  const result=await fixture(t,false);
  assert.equal(result.timedOut,false);
  assert.equal(result.exitCode,1);
  assert.equal(JSON.parse(result.stdout).projection_ok,false);
});

test('TUI probe re-arms input discarded by a startup redraw despite stale scrollback',async t=>{
  const result=await fixture(t,true,true);
  assert.equal(result.timedOut,false);
  assert.equal(result.exitCode,0,result.stderr.toString());
  assert.equal(JSON.parse(result.stdout).projection_ok,true);
});


test('a late startup redraw gets a fresh bounded Enter budget after exhausting the discarded composer',async t=>{
  const result=await fixture(t,true,true,5);
  assert.equal(result.timedOut,false);
  assert.equal(result.exitCode,0,result.stderr.toString());
  assert.equal(JSON.parse(result.stdout).projection_ok,true);
});
