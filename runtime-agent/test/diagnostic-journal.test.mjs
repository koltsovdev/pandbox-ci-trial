import assert from 'node:assert/strict';
import test from 'node:test';
import {mkdtemp,rm,writeFile,readdir} from 'node:fs/promises';
import {spawn} from 'node:child_process';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {DiagnosticJournal,uncoveredInterval} from '../src/diagnostic-journal.mjs';
test('diagnostic journal survives restart and sheds periodic evidence before critical boundaries',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-audit-'));t.after(()=>rm(root,{recursive:true,force:true}));const path=join(root,'audit');
 const journal=await DiagnosticJournal.load(path,800);
 const append=async(stream,n)=>journal.append(stream,Buffer.from(JSON.stringify({sequence:n,action:stream,padding:'x'.repeat(160)})));
 await append('critical',1);await append('periodic',2);await append('critical',3);
 assert.ok(journal.events().some(e=>e.sequence===1));assert.ok(!journal.events().some(e=>e.sequence===2));assert.ok(journal.dropped.some(r=>r.from===2&&r.class==='periodic'));
 const cold=await DiagnosticJournal.load(path,800);assert.deepEqual(cold.events(),journal.events(),'restart changed priority retention before compaction');
 await journal.compact();const restarted=await DiagnosticJournal.load(path,800);
 assert.deepEqual(restarted.events(),journal.events());assert.equal(restarted.latest,3);
 await restarted.append('critical',Buffer.from(JSON.stringify({sequence:4,action:'stop'})));assert.equal(restarted.latest,4);
});

test('an ambiguous disk append repairs the same staged event before publishing a newer page',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-audit-failure-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const path=join(root,'audit'),blocked=join(root,'blocked');await writeFile(blocked,'not a directory');
 const journal=await DiagnosticJournal.load(path,1<<20);journal.filename=join(blocked,'audit');
 await assert.rejects(journal.append('critical',Buffer.from(JSON.stringify({sequence:1,action:'stop_requested'}))));
 assert.equal(journal.latest,1);assert.deepEqual(journal.page(0,0).events,[],'uncommitted cursor must not expose the staged event');
 journal.filename=path;
 await journal.append('critical',Buffer.from(JSON.stringify({sequence:2,action:'root_completed'})));
 const restarted=await DiagnosticJournal.load(path,1<<20);
 assert.deepEqual(restarted.events().map(e=>e.action),['stop_requested','root_completed']);
 const first=restarted.page(0,2,1);assert.equal(first.hasMore,true);assert.equal(first.events[0].sequence,1);
 const second=restarted.page(1,2,1);assert.equal(second.hasMore,false);assert.equal(second.events[0].sequence,2);
});

test('actual writer death leaves one scoped compaction orphan which recovery removes without losing the journal',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-audit-crash-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const path=join(root,'audit'),unrelated=join(root,'audit-unrelated.tmp');await writeFile(unrelated,'preserve');
 const program=`import {DiagnosticJournal} from ${JSON.stringify(new URL('../src/diagnostic-journal.mjs',import.meta.url).href)};
 const journal=await DiagnosticJournal.load(${JSON.stringify(path)},1048576);
 await journal.append('critical',Buffer.from(JSON.stringify({sequence:1,action:'root_completed'})));
 journal.hooks.beforeCompactRename=async()=>{process.stdout.write('staged\\n');setInterval(()=>{},1000);await new Promise(()=>{});};await journal.compact();`;
 const child=spawn(process.execPath,['--input-type=module','-e',program],{stdio:['ignore','pipe','pipe']});child.stderr.resume();
 const closed=new Promise(resolve=>child.once('close',resolve));t.after(()=>child.kill('SIGKILL'));
 let timer;
 try{await Promise.race([new Promise(resolve=>child.stdout.once('data',resolve)),new Promise((_,reject)=>{timer=setTimeout(()=>reject(new Error('writer never reached compaction boundary')),5000)})]);}
 finally{clearTimeout(timer);child.kill('SIGKILL');await closed;}
 assert.ok((await readdir(root)).some(name=>name.startsWith('audit.')&&name.endsWith('.tmp')),'fixture did not leave a real crash artifact');
 const recovered=await DiagnosticJournal.load(path,1048576);
 assert.deepEqual(recovered.events().map(event=>event.action),['root_completed']);
 assert.deepEqual((await readdir(root)).sort(),['audit','audit-unrelated.tmp']);
});

test('retention eviction keeps the source interval it no longer covers',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-audit-evict-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const journal=await DiagnosticJournal.load(join(root,'audit'),900);
 const append=(stream,n,at)=>journal.append(stream,Buffer.from(JSON.stringify({sequence:n,action:stream,occurred_at:at,padding:'x'.repeat(160)})));
 await append('periodic',1,'2026-11-05T00:30:50.000Z');await append('critical',2,'2026-11-05T00:30:52.000Z');
 await append('periodic',3,'2026-11-05T00:30:55.900Z');await append('critical',4,'2026-11-05T00:32:41.500Z');
 const ranges=journal.dropped.splice(0);assert.ok(ranges.length>=2&&ranges.every(r=>r.class==='periodic'));
 assert.deepEqual(uncoveredInterval(ranges),{uncovered_interval:'bounded',uncovered_from:'2026-11-05T00:30:50.000Z',uncovered_until:'2026-11-05T00:30:55.900Z',dropped_periodic_count:2});
 assert.ok(journal.events().some(e=>e.sequence===2),'critical evidence inside the envelope stays retained');
 assert.deepEqual(uncoveredInterval([{from:5,through:5,class:'critical',occurred_at:null}]),{uncovered_interval:'unavailable'},'an unreadable evicted record makes the interval explicitly unavailable');
});
