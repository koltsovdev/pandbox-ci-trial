import test from "node:test";
import assert from "node:assert/strict";
import { claudeProcessIdentity } from "../src/claude-liveness.mjs";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import net from "node:net";
import { startClaudeObserverProcess } from "../src/claude-observer-process.mjs";
import { reduceClaudeEvent } from "../src/claude-observer.mjs";
const id = "a1234567-1234-4234-9234-123456789012";
const event = (type, extra = {}) => ({
  hook_event_name: type,
  session_id: id,
  ...extra,
});

test('Claude activity follows the exact process lifetime, not the hook worker', {timeout:10000}, async t => {
 const parent=await mkdtemp(join(tmpdir(),'clive-'));
 t.after(()=>rm(parent,{recursive:true,force:true}));
 const child=spawn(process.execPath,['-e','setInterval(()=>{},1000)']);
 const exited=once(child,'exit');t.after(()=>child.kill('SIGKILL'));
 const identity=await claudeProcessIdentity(child.pid);
 const socket=join(parent,'observer','hook.sock');let latest;const publications=[];const liveness=[];
 const close=await startClaudeObserverProcess({socket,uid:process.getuid(),gid:process.getgid(),home:parent,onSnapshot:value=>{latest=value;publications.push(value);},onLiveness:alive=>liveness.push(alive)});
 t.after(close);
 const hook=async(type,processIdentity=identity)=>new Promise((resolve,reject)=>{
  const client=net.connect(socket);client.once('error',reject);
  client.once('connect',()=>client.end(JSON.stringify({...event(type),process_identity:processIdentity,time:Date.now()})+'\n'));
  client.once('close',resolve);
 });
 const until=async(predicate)=>{const deadline=Date.now()+3000;while(!predicate()){if(Date.now()>deadline)assert.fail('observation timed out');await new Promise(resolve=>setTimeout(resolve,20));}};
 await hook('SessionStart');await until(()=>latest?.activity==='idle');
 await hook('UserPromptSubmit');await until(()=>latest?.activity==='working');
 const observed=latest;
 const count=publications.length;
 // The observer checks liveness every 1 s. Two checks are enough to see a
 // publication per check (the old behavior) without waiting for ten.
 await new Promise(resolve=>setTimeout(resolve,2100));
 assert.equal(latest,observed);
 assert.equal(publications.length,count);
 assert.deepEqual(liveness,[true]);
 child.kill('SIGKILL');await exited;
 await until(()=>latest.activity==='unknown');
 assert.equal(latest.observer_state,'degraded');
 assert.equal(latest.status_reason_code,'agent_process_unavailable');
 assert.equal(publications.length,count+1);
 assert.deepEqual(liveness,[true,false]);
 await new Promise(resolve=>setTimeout(resolve,2100));
 assert.equal(publications.length,count+1);
 // A live PID with a different starttime cannot revive the stale observation.
 await hook('UserPromptSubmit',`${process.pid}:0`);
 await new Promise(resolve=>setTimeout(resolve,50));
 assert.equal(latest.activity,'unknown');
});
test("Claude observer binds exact main conversation and does not treat Stop veto or interrupt as idle", () => {
  let state = reduceClaudeEvent(
    {},
    event("SessionStart", {
      model: "opus",
      effort: "high",
      transcript_path: "/home/sandbox/.claude/projects/repo/" + id + ".jsonl",
    }),
  );
  assert.equal(state.model, "opus");
  assert.equal(state.activity, "idle");
  state = reduceClaudeEvent(state, event("UserPromptSubmit"));
  assert.equal(state.activity, "working");
  assert.equal(
    reduceClaudeEvent(state, event("Stop", { agent_id: "child" })),
    state,
  );
  assert.equal(
    reduceClaudeEvent(state, {
      ...event("Stop"),
      session_id: "b1234567-1234-4234-9234-123456789012",
    }),
    state,
  );
  state = reduceClaudeEvent(
    state,
    event("Notification", { notification_type: "permission_prompt" }),
  );
  assert.equal(state.activity, "needs_input");
  state = reduceClaudeEvent(state, event("PostToolUse"));
  assert.equal(state.activity, "working");
  state = reduceClaudeEvent(state, event("Stop"));
  assert.equal(state.activity, "unknown");
  state = reduceClaudeEvent(
    state,
    event("Notification", { notification_type: "idle_prompt" }),
  );
  assert.equal(state.activity, "idle");
  assert.equal(
    reduceClaudeEvent(
      state,
      event("PostModelSwitch", {
        model: "sonnet",
        transcript_path: "/etc/passwd",
      }),
    ).transcript_path,
    state.transcript_path,
  );
});

test('Claude observer worker owns its socket and cleans it after hook delivery', async () => {
 const {startClaudeObserverProcess}=await import('../src/claude-observer-process.mjs');
 const {mkdtemp,rm,stat}=await import('node:fs/promises');
 const {tmpdir}=await import('node:os');const {join}=await import('node:path');const net=await import('node:net');
 const parent=await mkdtemp(join(tmpdir(),'claude-worker-'));
 const socket=join(parent,'observer','hook.sock');
 let resolveSnapshot;const snapshot=new Promise(resolve=>{resolveSnapshot=resolve;});
 let close;
 try {
  close=await startClaudeObserverProcess({socket,uid:process.getuid(),gid:process.getgid(),home:parent,onSnapshot:resolveSnapshot});
  assert.equal((await stat(socket)).uid,process.getuid());
  const identity=await claudeProcessIdentity(process.pid);
  await new Promise((resolve,reject)=>{const client=net.connect(socket);client.once('error',reject);client.once('connect',()=>client.end(JSON.stringify({...event('SessionStart'),time:Date.now(),process_identity:identity})+'\n'));client.once('close',resolve);});
  let timer;const observed=await Promise.race([snapshot,new Promise((_,reject)=>{timer=setTimeout(()=>reject(new Error('hook did not arrive')),2000);})]);clearTimeout(timer);
  assert.equal(observed.activity,'idle');
  await close();await assert.rejects(stat(socket),{code:'ENOENT'});
 } finally {await close?.();await rm(parent,{recursive:true,force:true});}
});
