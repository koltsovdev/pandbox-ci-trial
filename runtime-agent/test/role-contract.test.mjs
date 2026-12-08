import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync, existsSync } from 'node:fs';
import { contractForRole, PROCESS_CONTRACT } from '../src/current-contract.mjs';

test('role contracts share process security and isolate auth from workspace stream tuning',()=>{
 const read=name=>{const packaged=new URL('../src/'+name,import.meta.url);return readFileSync(existsSync(packaged)?packaged:new URL('../../internal/runtime/'+name,import.meta.url));};
 const common=read('process-contract.json');
 const auth=read('auth-owner-contract.json');
 const workspace=JSON.parse(read('current-contract.json'));
 const expected=createHash('sha256').update(common).update(auth).digest('hex');
 assert.equal(contractForRole('login').digest,expected);
 workspace.stream.page_bytes++;
 assert.notEqual(createHash('sha256').update(common).update(JSON.stringify(workspace)).digest('hex'),expected);
 assert.equal(PROCESS_CONTRACT.uid,1000);
 assert.ok(contractForRole('login').definition.capabilities.includes('codex_auth_owner_bootstrap_v1'));
 assert.ok(!contractForRole('login').definition.capabilities.includes('execution_output_segments'));
 assert.ok(contractForRole('workspace').definition.capabilities.includes('execution_root_completion_barrier'));
});
