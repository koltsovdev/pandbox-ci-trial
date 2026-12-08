import assert from 'node:assert/strict';
import {EventEmitter} from 'node:events';
import test from 'node:test';
import {createControlHelperBudget} from '../src/bounded-control-helpers.mjs';
test('helper timeout retains its task lease until the real child closes',async()=>{
 const budget=createControlHelperBudget({limit:1});const child=new EventEmitter();
 const result=Promise.reject(new Error('request timeout'));result.child=child;
 await assert.rejects(budget.run(()=>result));assert.equal(budget.snapshot().active,1);
 assert.throws(()=>budget.acquire(),{code:'control_capacity'});
 child.emit('close');assert.equal(budget.snapshot().active,0);const release=budget.acquire();release();release();assert.equal(budget.snapshot().active,0);
});
test('helper spawning is serialized and queued work has bounded admission',async()=>{
 const budget=createControlHelperBudget({queueLimit:1});let done;let spawned=0;
 const running=budget.run(()=>{spawned++;return new Promise(resolve=>{done=resolve})});
 const queued=budget.run(()=>{spawned++;return Promise.resolve()});
 await assert.rejects(budget.run(()=>Promise.resolve()),{code:'control_capacity'});
 assert.equal(spawned,1);done();await Promise.all([running,queued]);assert.equal(spawned,2);assert.equal(budget.snapshot().active,0);
});
test('a stuck helper bounds both caller waits while retaining the real owner',async()=>{
 const budget=createControlHelperBudget({limit:1,requestBudgetMillis:20});const child=new EventEmitter();let finish;
 const operation=new Promise(resolve=>{finish=resolve});operation.child=child;
 const running=budget.run(()=>operation);let spawned=false;
 const queued=budget.run(()=>{spawned=true;return Promise.resolve()});
 await Promise.all([assert.rejects(running,{code:'control_timeout'}),assert.rejects(queued,{code:'control_timeout'})]);
 assert.equal(budget.snapshot().active,1);assert.equal(spawned,false);
 child.emit('close');finish();await new Promise(resolve=>setImmediate(resolve));
 assert.equal(budget.snapshot().active,0);assert.equal(spawned,false);
});
