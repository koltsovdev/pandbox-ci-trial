import assert from 'node:assert/strict';
import test from 'node:test';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { contractForRole } from '../src/current-contract.mjs';
import { resourceSnapshot, emitSnapshot } from '../src/resource-diagnostics.mjs';

test('process inventory resolves observed parents and leaves missing parents unavailable', async t => {
  const root = await mkdtemp(join(tmpdir(), 'pandbox-process-parent-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const proc = join(root, 'proc');
  for (const [pid, parent, start] of [[10, 0, 0], [11, 10, 200], [12, 999, 300]]) {
    const stat = Array(20).fill('0');
    stat[0] = 'S';
    stat[1] = String(parent);
    stat[19] = String(start);
    const dir = join(proc, String(pid));
    await mkdir(dir, { recursive: true });
    await writeFile(join(dir, 'stat'), `${pid} (fixture) ${stat.join(' ')}\n`);
  }
  const snapshot = await resourceSnapshot({ proc, cgroup: join(root, 'cgroup') });
  const byPID = new Map(snapshot.processes.map(process => [process.pid, process]));
  assert.equal(byPID.get(11).parent_start_ticks, 0);
  assert.equal(byPID.get(12).parent_start_ticks, 'unavailable');
});

test('PID snapshots and multipart export distinguish max, finite, zero and unavailable without payload data', async t => {
 const root=await mkdtemp(join(tmpdir(),'pandbox-pid-policy-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await mkdir(join(root,'control'));await mkdir(join(root,'workloads'));
 await writeFile(join(root,'pids.max'),'max');await writeFile(join(root,'workloads','pids.max'),'128');
 await writeFile(join(root,'workloads','pids.current'),'0');await writeFile(join(root,'secret-env'),'PRIVATE_CANARY');
 const snapshot=await resourceSnapshot({cgroup:root,proc:join(root,'absent-proc'),inventory:false});
 assert.equal(snapshot.groups[0].fields['pids.max'],'max');
 assert.deepEqual(snapshot.groups.find(g=>g.group==='control').fields['pids.max'],{unavailable:'ENOENT'});
 assert.equal(snapshot.groups.find(g=>g.group==='workloads').fields['pids.max'],128);
 assert.equal(snapshot.groups.find(g=>g.group==='workloads').fields['pids.current'],0);
 assert.equal(snapshot.pid_policy,'shared');
 assert.equal(snapshot.ancestor_visibility,'namespace_root_only');
 const parts=[];await emitSnapshot(snapshot,async(action,fields)=>parts.push(fields),{executionID:'execution',diagnosticID:'incident'});
 const raw=Buffer.concat(parts.map(p=>Buffer.from(p.liveness.snapshot_data,'base64'))).toString();
 assert.deepEqual(JSON.parse(raw),JSON.parse(JSON.stringify(snapshot)));assert.ok(!raw.includes('PRIVATE_CANARY'));
});

for (const role of ['workspace', 'login']) {
 test(`resource snapshot uses the authenticated ${role} contract in multipart delivery`, async () => {
  const snapshot = await resourceSnapshot({ proc: '/missing-proc', cgroup: '/missing-cgroup', inventory: false, role });
  assert.equal(snapshot.runtime_contract, contractForRole(role).digest);
  const parts = [];
  await emitSnapshot(snapshot, async (_action, fields) => parts.push(fields));
  const delivered = JSON.parse(Buffer.concat(parts.map(p => Buffer.from(p.liveness.snapshot_data, 'base64'))));
  assert.equal(delivered.runtime_contract, contractForRole(role).digest);
 });
}

test('snapshot projection puts flat fields with units on part 0 only and reports a missing metric as unavailable, not 0', async t => {
 const root=await mkdtemp(join(tmpdir(),'pandbox-projection-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const cgroup=join(root,'cgroup'),proc=join(root,'proc'),volume=join(root,'state');
 for(const dir of [join(cgroup,'control'),join(cgroup,'workloads'),join(proc,'pressure'),join(proc,'self'),join(proc,'sys','kernel','random'),volume])await mkdir(dir,{recursive:true});
 const psi='some avg10=54.00 avg60=20.00 avg300=5.00 total=1200\nfull avg10=40.00 avg60=10.00 avg300=2.00 total=800\n';
 await writeFile(join(cgroup,'cpu.pressure'),psi);await writeFile(join(cgroup,'memory.current'),'2000000000');
 await writeFile(join(cgroup,'cpu.stat'),'usage_usec 500\nthrottled_usec 0\n');await writeFile(join(cgroup,'cpu.max'),'max 100000');
 await writeFile(join(cgroup,'io.stat'),'254:0 rbytes=10 wbytes=20 rios=1 wios=2\n');await writeFile(join(cgroup,'memory.high'),'max');
 await writeFile(join(cgroup,'control','cpu.pressure'),psi);await writeFile(join(cgroup,'workloads','pids.current'),'0');
 for(const kind of ['cpu','memory','io'])await writeFile(join(proc,'pressure',kind),psi);
 await writeFile(join(proc,'meminfo'),'MemTotal:       8000 kB\nMemAvailable:   1000 kB\nSwapTotal:      0 kB\nSwapFree:       0 kB\n');
 await writeFile(join(proc,'vmstat'),'pswpin 1\npswpout 2\npgscan_kswapd 3\npgscan_direct 4\npgsteal_kswapd 5\npgsteal_direct 6\noom_kill 0\nnr_free_pages 9\n');
 await writeFile(join(proc,'loadavg'),'4.50 3.00 2.00 3/200 999\n');await writeFile(join(proc,'stat'),'cpu  1 2 3\ncpu0 1 2 3\ncpu1 1 2 3\nintr 5\n');
 await writeFile(join(proc,'sys','kernel','random','boot_id'),'0aba1d77-a4e1-48c6-bf3b-c6fccb68f239\n');
 await writeFile(join(proc,'self','mountinfo'),'1 0 0:1 / / rw - overlay overlay rw\n');
 for(let index=0;index<5;index++){
  const group=join(cgroup,'workloads',`pandbox-execution-${index}`);
  await mkdir(group);
  await writeFile(join(group,'pids.current'),'4');
 }
 const snapshot=await resourceSnapshot({cgroup,proc,stateVolume:volume,inventory:false});
 const sandbox=snapshot.groups.find(g=>g.group==='sandbox').fields;
 assert.deepEqual(sandbox['cpu.max'],{quota_usec:'max',period_usec:100000});assert.equal(sandbox['memory.high'],'max');
 assert.deepEqual(sandbox['io.stat'],{'254:0':{rbytes:10,wbytes:20,rios:1,wios:2}});
 assert.equal(snapshot.engine_host.scope,'engine_host');assert.equal(snapshot.engine_host.cpu_count,2);
 assert.deepEqual(snapshot.engine_host.vmstat,{pswpin:1,pswpout:2,pgscan_kswapd:3,pgscan_direct:4,pgsteal_kswapd:5,pgsteal_direct:6,oom_kill:0});
 assert.deepEqual(snapshot.engine_host.runtime_state_volume,{path:volume,unavailable:'not_a_mount'},'statfs of a plain directory must not pose as engine free space');
 const periodic=[];
 await emitSnapshot({
  ...snapshot, inventory_collected:true, processes:Array.from({length:512},(_,pid)=>({pid,state:'S',group:'/workloads/pandbox-execution-0'})),
  disappeared_processes:[{pid:1,start_ticks:12}],
 },async(_action,fields)=>periodic.push(fields));
 assert.equal(periodic.length,1);
 const periodicRaw=Buffer.from(periodic[0].liveness.snapshot_data,'base64');
 assert.ok(periodicRaw.length>6000,'periodic baseline exceeds the incident chunk size');
 const delivered=JSON.parse(periodicRaw);
 assert.deepEqual(delivered.groups,snapshot.groups);
 assert.deepEqual(delivered.engine_host,snapshot.engine_host);
 assert.equal(delivered.inventory_truncated,true);
 assert.equal(delivered.processes,undefined);
 assert.equal(delivered.disappeared_processes,undefined);
 const padded={...snapshot,padding:'x'.repeat(9000)},parts=[];
 await emitSnapshot(padded,async(_action,fields)=>parts.push(fields),{reason:'workload_pid_denial'});
 assert.ok(parts.length>1);assert.ok(parts.slice(1).every(p=>p.liveness.projection===undefined&&p.liveness.projection_unavailable===undefined));
 assert.ok(parts.every(p=>p.liveness.captured_at===snapshot.captured_at));
 const {projection,projection_unavailable,engine_scope,engine_host_boot_id,runtime_state_volume_filesystem}=parts[0].liveness;
 assert.equal(engine_scope,'engine_host');assert.equal(engine_host_boot_id,'0aba1d77-a4e1-48c6-bf3b-c6fccb68f239');assert.equal(runtime_state_volume_filesystem,'unavailable');
 for(const [key,want] of Object.entries({sandbox_cpu_pressure_some_avg10:54,sandbox_cpu_pressure_full_total_usec:800,control_cpu_pressure_full_avg10:40,
  sandbox_memory_current_bytes:2000000000,sandbox_cpu_usage_usec:500,sandbox_cpu_throttled_usec:0,workloads_pids_current:0,
  engine_host_memory_pressure_some_avg60:20,engine_host_memory_total_bytes:8192000,engine_host_memory_available_bytes:1024000,engine_host_swap_free_bytes:0,
  engine_host_pgscan_direct_pages_total:4,engine_host_oom_kill_total:0,engine_host_cpu_count:2,engine_host_load1:4.5,sample_complete:1}))assert.equal(projection[key],want,key);
 assert.ok(Object.entries(projection).every(([k,v])=>/^[a-z0-9_]+$/.test(k)&&typeof v==='number'&&Number.isFinite(v)));
 for(const missing of ['control_memory_current_bytes','workloads_cpu_pressure_some_avg10','runtime_state_volume_available_bytes','sample_interval_ms']){
  assert.equal(projection[missing],undefined,missing);assert.ok(projection_unavailable.includes(missing),missing);
 }
 assert.ok(!('engine_host_cpu_pressure_full_avg10' in projection)&&!projection_unavailable.includes('engine_host_cpu_pressure_full_avg10'),'system-level cpu full is not projected');
});

test('runtime state volume usage comes from its own mount with the filesystem label', async t => {
 const root=await mkdtemp(join(tmpdir(),'pandbox-volume-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await mkdir(join(root,'proc','self'),{recursive:true});
 await writeFile(join(root,'proc','self','mountinfo'),`1 0 0:1 / / rw - overlay overlay rw\n2 1 254:1 /volumes/x ${root.replace(/ /g,'\\040')} rw,relatime - ext4 /dev/vda1 rw\n`);
 const snapshot=await resourceSnapshot({cgroup:join(root,'absent'),proc:join(root,'proc'),stateVolume:root,inventory:false});
 const volume=snapshot.engine_host.runtime_state_volume;
 assert.equal(volume.filesystem,'ext4');assert.ok(volume.available_bytes>0&&volume.total_bytes>=volume.available_bytes&&volume.total_inodes>=volume.available_inodes);
 const parts=[];await emitSnapshot(snapshot,async(_action,fields)=>parts.push(fields));
 assert.equal(parts[0].liveness.runtime_state_volume_filesystem,'ext4');assert.equal(parts[0].liveness.projection.runtime_state_volume_available_bytes,volume.available_bytes);
 assert.equal(parts[0].liveness.engine_host_boot_id,'unavailable');assert.ok(parts[0].liveness.projection_unavailable.includes('engine_host_memory_available_bytes'));
});
