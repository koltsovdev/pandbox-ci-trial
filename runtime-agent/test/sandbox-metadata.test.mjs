import { test } from 'node:test';
import assert from 'node:assert/strict';
import { agentObservationCurrent, createSandboxMetadata } from '../src/sandbox-metadata.mjs';

test('Claude freshness requires both its observer and process, including confirmed unknown activity', () => {
  const claude = { terminal: { agent: { kind: 'claude', activity: 'idle' } }, agentObserverHealthy: true, agentProcessAlive: true };
  assert.equal(agentObservationCurrent(claude), true);
  assert.equal(agentObservationCurrent({ ...claude, agentProcessAlive: false }), false);
  assert.equal(agentObservationCurrent({ ...claude, agentObserverHealthy: false }), false);
  assert.equal(agentObservationCurrent({ ...claude, terminal: { agent: { kind: 'claude', activity: 'unknown' } } }), true);
  assert.equal(agentObservationCurrent({ ...claude, agentProcessAlive: false, terminal: { agent: { kind: 'codex', activity: 'unknown' } } }), false);
});

test('metadata subscription has an ordered snapshot, semantic deltas and compact observer confirmations', () => {
  let tick;
  const sent=[];
  let healthy=['one'];
  const terminal={id:'one',generation:1,status:'running',argv:['PRIVATE_COMMAND'],environment:['SECRET=x'],output:'PRIVATE_OUTPUT',agent:{kind:'codex',activity:'idle',revision:1,observed_at:'before'}};
  const hub=createSandboxMetadata({incarnation:'runtime',inventory:()=>[terminal],healthyAgents:()=>healthy,send:(client,value)=>sent.push({client,...value}),schedule:fn=>{tick=fn;return {unref(){}}}});
  hub.subscribe('manager');
  assert.deepEqual(sent.map(frame=>frame.type),['sandbox.snapshot.begin','sandbox.terminal','sandbox.snapshot.end']);
  assert.equal(JSON.stringify(sent).includes('PRIVATE'),false);
  assert.equal(JSON.stringify(sent).includes('SECRET'),false);
  hub.publish({...terminal,agent:{...terminal.agent,revision:2,observed_at:'later'}});
  assert.equal(sent.length,3);
  hub.publish({...terminal,agent:{...terminal.agent,activity:'working',revision:3}});
  assert.equal(sent.at(-1).terminal.agent.activity,'working');
  tick();assert.deepEqual(sent.at(-1).agents,['one']);
  healthy=[];tick();assert.deepEqual(sent.at(-1).agents,[]);
  hub.detach('manager');const count=sent.length;tick();assert.equal(sent.length,count);
  hub.close();
});

test('the delayed cleanup result publishes without another lifecycle change or PTY attachment', () => {
  const frames=[];
  const terminal={id:'stopping',generation:1,status:'stopping',closed:true,end_reason:'termination_unconfirmed',stop_requested_at:'2026-10-29T00:00:00Z'};
  const hub=createSandboxMetadata({incarnation:'runtime',inventory:()=>[terminal],healthyAgents:()=>[],send:(_client,value)=>frames.push(value),schedule:()=>({unref(){}})});
  hub.subscribe('manager');
  hub.publish({...terminal,cleanup_status:'unconfirmed',cleanup_reason:'cgroup_populated'});
  assert.equal(frames.length,4,'cleanup metadata must produce a semantic delta');
  assert.equal(frames.at(-1).terminal.cleanup_status,'unconfirmed');
  assert.equal(frames.at(-1).terminal.cleanup_reason,'cgroup_populated');
  hub.close();
});
