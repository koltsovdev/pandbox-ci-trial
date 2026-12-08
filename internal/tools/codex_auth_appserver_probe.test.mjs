import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { chmod, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const helper = join(dirname(fileURLToPath(import.meta.url)), 'codex_auth_appserver_probe.mjs');
const ownerHelper = join(dirname(fileURLToPath(import.meta.url)), 'codex_auth_owner_probe.mjs');

async function runFixture(turnStatus, output = 'projection-ok', unrelatedFirst = false, itemType = 'agentMessage') {
  const root = await mkdtemp(join(tmpdir(), 'pandbox-appserver-probe-test-'));
  const fixture = join(root, 'fixture.mjs');
  await writeFile(fixture, `#!/usr/bin/env node
import readline from 'node:readline';
for await (const line of readline.createInterface({input:process.stdin})) {
 const value=JSON.parse(line); if(value.id===undefined) continue;
 let result={};
 if(value.method==='thread/start') result={thread:{id:'expected-thread'}};
 if(value.method==='turn/start') result={turn:{id:'expected-turn'}};
 console.log(JSON.stringify({id:value.id,result}));
 if(value.method==='turn/start') {
  ${unrelatedFirst ? `console.log(JSON.stringify({method:'turn/completed',params:{threadId:'other-thread',turn:{id:'other-turn',status:'completed',items:[{type:'agentMessage',text:'projection-ok'}]}}}));` : ''}
  console.log(JSON.stringify({method:'item/completed',params:{threadId:'expected-thread',turnId:'expected-turn',item:{type:${JSON.stringify(itemType)},text:${JSON.stringify(output)}}}}));
  console.log(JSON.stringify({method:'turn/completed',params:{threadId:'expected-thread',turn:{id:'expected-turn',status:${JSON.stringify(turnStatus)},${turnStatus === 'failed' ? `error:{message:'failed'},` : ''}items:[]}}}));
 }
}`);
  await chmod(fixture, 0o755);
  const child = spawn(process.execPath, [helper, fixture, root], { stdio: ['ignore', 'pipe', 'pipe'] });
  const stdout = []; const stderr = [];
  child.stdout.on('data', value => stdout.push(value)); child.stderr.on('data', value => stderr.push(value));
  const code = await new Promise((resolve, reject) => { child.once('error', reject); child.once('close', resolve); });
  await rm(root, { recursive: true, force: true });
  return { code, stdout: Buffer.concat(stdout).toString(), stderr: Buffer.concat(stderr).toString() };
}

test('app-server capability requires the exact successful turn and expected assistant output', async () => {
  const success = await runFixture('completed', 'projection-ok', true);
  assert.equal(success.code, 0, success.stderr);
  assert.match(success.stdout, /"projection_ok":true/);

  for (const [status, output] of [['failed', 'projection-ok'], ['interrupted', 'projection-ok'], ['completed', '']]) {
    const result = await runFixture(status, output);
    assert.notEqual(result.code, 0, `${status}/${output} was accepted: ${result.stdout}`);
    assert.doesNotMatch(result.stdout, /"projection_ok":true/);
  }

  for (const itemType of ['userMessage', 'reasoning', 'toolOutput']) {
    const result = await runFixture('completed', 'projection-ok', false, itemType);
    assert.notEqual(result.code, 0, `${itemType} marker was accepted: ${result.stdout}`);
    assert.doesNotMatch(result.stdout, /"projection_ok":true/);
  }

  const wrongAssistant = await runFixture('completed', 'different-response', false, 'agentMessage');
  assert.notEqual(wrongAssistant.code, 0, `wrong assistant output was accepted: ${wrongAssistant.stdout}`);
});

test('owner incompatibility has a stable reason code', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-owner-probe-test-'));
  const fixture = join(directory, 'codex.mjs');
  await writeFile(fixture, `#!/usr/bin/env node
import readline from 'node:readline';
for await (const line of readline.createInterface({input:process.stdin})) {
  const value=JSON.parse(line);
  if(value.id!==undefined) console.log(JSON.stringify({id:value.id,result:{}}));
}
`);
  await chmod(fixture, 0o755);
  const child = spawn(process.execPath, [ownerHelper, fixture], { stdio: ['ignore', 'pipe', 'pipe'] });
  const stdout = [];
  const stderr = [];
  child.stdout.on('data', value => stdout.push(value));
  child.stderr.on('data', value => stderr.push(value));
  const code = await new Promise((resolve, reject) => { child.once('error', reject); child.once('close', resolve); });
  await rm(directory, { recursive: true, force: true });
  const output = Buffer.concat(stdout).toString().trim();
  assert.equal(code, 3, Buffer.concat(stderr).toString());
  const result = JSON.parse(output.split('\n').at(-1));
  assert.deepEqual({ result: result.result, reason: result.reason }, { result: 'incompatible', reason: 'owner_refresh_contract_mismatch' });
});
