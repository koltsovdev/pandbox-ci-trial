import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, readdir, stat, appendFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { ExecutionJournalStore, SEGMENT_CHARGE, JOURNAL_CHARGE } from '../src/execution-journal.mjs';

async function fixture(t, units = 4) {
 const dir = await mkdtemp(join(tmpdir(), 'execution-journal-'));
 t.after(() => rm(dir, { recursive: true, force: true }));
 const limit = units * SEGMENT_CHARGE + 2 * JOURNAL_CHARGE;
 return { dir, limit, store: await ExecutionJournalStore.open(dir, { limit }) };
}

test('size-only history and oldest retained segment across executions', async t => {
 const { store } = await fixture(t, 3);
 let now = 1000; store.clock = () => now;
 const a = await store.create('a'), b = await store.create('b');
 const payload = Buffer.alloc(128 * 1024, 7);
 await a.append('stdout', payload);
 now += 30 * 86400 * 1000;
 assert.equal((await a.range()).chunks.length, 1, 'age cannot evict data');
 await b.append('stdout', payload);
 await a.append('stdout', payload);
 await b.append('stdout', payload);
 assert.equal((await a.range()).earliest_cursor, 2);
 assert.equal((await b.range()).earliest_cursor, 1);
 const gap = await a.range(0);
 assert.equal(gap.gap, true);
 assert.equal(Buffer.from(gap.chunks[0].data, 'base64').compare(payload), 0);
 assert.equal((await a.range(1)).gap, false);
 assert.ok(store.bytes <= store.limit);
});

test('rollover and restart preserve cursors without transcript memory', async t => {
 const { store, dir, limit } = await fixture(t, 2);
 const a = await store.create('a');
 for (let i=0;i<80;i++) await a.append('stdout', Buffer.alloc(128*1024, i));
 assert.equal(a.latest, 80);
 assert.ok(a.segmentCount <= 2);
 assert.equal(a.chunks, undefined);
 const restored = await ExecutionJournalStore.open(dir, { limit });
 const page = await restored.journals.get('a').range(0);
 assert.equal(page.latest_cursor,80);assert.equal(page.gap,true);assert.equal(page.chunks.at(-1).cursor,80);
 let physical = 0;
 for (const name of await readdir(join(dir,'a'))) physical += (await stat(join(dir,'a',name))).size;
 assert.ok(physical <= limit, `${physical} exceeds ${limit}`);
});

test('torn append is truncated and reclaimed output cannot reappear', async t => {
 const { store, dir, limit } = await fixture(t, 2);
 const a = await store.create('a');
 await a.append('stdout',Buffer.from('first'));
 await appendFile(join(dir,'a','1.data'),'torn tail');
 const restored = await ExecutionJournalStore.open(dir,{limit});
 assert.equal((await restored.journals.get('a').range()).chunks.length,1);
 restored.hooks.beforeRemove = () => { throw new Error('crash after loss checkpoint'); };
 await assert.rejects(restored.setLimit(JOURNAL_CHARGE));
 const recovered = await ExecutionJournalStore.open(dir,{limit});
 const page=await recovered.journals.get('a').range(0);
 assert.equal(page.latest_cursor,1);assert.equal(page.earliest_cursor,2);assert.equal(page.gap,true);assert.equal(page.chunks.length,0);
});

test('concurrent writers share allocation and quota changes use the same bound', async t => {
 const { store } = await fixture(t, 2);
 const a=await store.create('a'),b=await store.create('b');
 await Promise.all(Array.from({length:20},(_,i)=>(i%2?a:b).append('stdout',Buffer.alloc(128*1024,i))));
 assert.ok(store.bytes<=store.limit);
 await store.setLimit(2*JOURNAL_CHARGE+SEGMENT_CHARGE);
 assert.ok(store.bytes<=store.limit);
 await store.setLimit(2*JOURNAL_CHARGE+10*SEGMENT_CHARGE);
 assert.ok(store.bytes<store.limit,'increasing quota must not preallocate payload');
});

test('retained disk growth keeps only head/tail index state and one bounded page', async t => {
 const {store,dir,limit}=await fixture(t,128);
 const journal=await store.create('many');
 for(let i=0;i<80;i++) await journal.append('stdout',Buffer.alloc(128*1024,i));
 assert.equal(journal.segmentCount,80);
 assert.ok(Buffer.byteLength(JSON.stringify(journal.state()))<1024);
 const recovered=await ExecutionJournalStore.open(dir,{limit});
 const page=await recovered.journals.get('many').range(0,512*1024,1);
 assert.equal(page.chunks.length,1);assert.equal(page.has_more,true);
 assert.equal(Buffer.from(page.chunks[0].data,'base64').length,128*1024);
 assert.ok(Buffer.byteLength(JSON.stringify(recovered.journals.get('many').state()))<1024);
});

test('physical write failure is finite, preserves committed bytes, and reopens safely', async t => {
 const {store,dir,limit}=await fixture(t,4);
 const journal=await store.create('capture');
 await journal.append('stdout',Buffer.from('committed'));
 let attempts=0;
 store.hooks.beforeAppend=()=>{attempts++;throw Object.assign(new Error('disk full'),{code:'ENOSPC'})};
 await assert.rejects(journal.append('stdout',Buffer.from('uncommitted')),error=>error.code==='ENOSPC');
 await assert.rejects(journal.append('stdout',Buffer.from('must not retry disk')),error=>error.code==='ENOSPC');
 assert.equal(attempts,1);assert.equal(journal.latest,1);
 const recovered=await ExecutionJournalStore.open(dir,{limit});
 const restored=recovered.journals.get('capture');
 assert.equal(Buffer.from((await restored.range()).chunks[0].data,'base64').toString(),'committed');
 const events=await restored.append('stdout',Buffer.from('after recovery'));
 assert.equal(events[0].cursor,2);
});

test('allocation intent serializes against new journals and replay reclaims only once', async t => {
 const { store, dir } = await fixture(t, 4);
 const journal = await store.create('accepted');
 for (let n=0;n<3;n++) await journal.append('stdout', Buffer.alloc(128<<10, n));
 const victim = store.oldest();
 const allocation = { allocated_bytes: store.limit, reclaim_execution_id: victim.journal.id, reclaim_cursor: victim.segment.first };
 let commits=0;
 await store.allocate(allocation, false, async()=>{ commits++; });
 const earliest=journal.earliest;
 const restored=await ExecutionJournalStore.open(dir,{limit:store.limit});
 await restored.allocate(allocation,true,async()=>{ commits++; });
 assert.equal(restored.journals.get('accepted').earliest,earliest);
 assert.equal(commits,2);
 let release, entered;
 const enteredPromise=new Promise(resolve=>{entered=resolve;});
 const held=new Promise(resolve=>{release=resolve;});
 const reduction=restored.allocate({allocated_bytes:JOURNAL_CHARGE},false,async()=>{entered();await held;});
 await enteredPromise;
 let created=false;
 const creation=restored.create('concurrent').then(()=>{created=true;},error=>{assert.equal(error.code,'output_allocation_exhausted');});
 await Promise.resolve(); assert.equal(created,false); release();
 await reduction; await creation;
 assert.equal(restored.journals.size,1);
 assert.equal(restored.bytes,JOURNAL_CHARGE);
});

test('damaged startup fails capture closed without erasing files or inventing a grant', async t => {
 const { store, dir, limit } = await fixture(t);
 const journal = await store.create('damaged'); await journal.append('stdout', Buffer.from('committed'));
 await appendFile(join(dir,'damaged','cursor.json'), 'invalid');
 const recovered = await ExecutionJournalStore.open(dir,{limit});
 assert.ok(recovered.failure);
 assert.equal(recovered.limit,limit);
 await assert.rejects(recovered.create('new'));
 assert.ok((await stat(join(dir,'damaged','1.data'))).size>0);
});

test('lost first-cursor acknowledgement remains charged until physical recovery', async t => {
 const { store, dir, limit } = await fixture(t);
 store.hooks.afterCreate=()=>{ throw Object.assign(new Error('lost cursor acknowledgement'),{code:'EIO'}); };
 await assert.rejects(store.create('uncertain'));
 assert.equal(store.bytes,JOURNAL_CHARGE);
 await assert.rejects(store.create('another'));
 const recovered=await ExecutionJournalStore.open(dir,{limit});
 assert.equal(recovered.bytes,JOURNAL_CHARGE);
 const replay=await recovered.create('uncertain');
 assert.equal(replay.latest,0);
 assert.equal(recovered.bytes,JOURNAL_CHARGE);
});
