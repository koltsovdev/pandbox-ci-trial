import periodicSnapshotBytes from './periodic-snapshot-limit.json' with { type: 'json' };
import { CURRENT_CONTRACT, contractForRole } from './current-contract.mjs';
import { readFile, opendir, readlink, statfs } from 'node:fs/promises';
import { join, basename } from 'node:path';
import { createHash, randomUUID } from 'node:crypto';

const numeric = text => Object.fromEntries(text.trim().split('\n').flatMap(line => {
  const [rawKey, value] = line.trim().split(/\s+/); const key = rawKey.replace(/:$/, '');
  return /^[a-zA-Z_]+$/.test(key) && Number.isFinite(Number(value)) ? [[key, Number(value)]] : [];
}));
function pressure(text) {
  return Object.fromEntries(text.trim().split('\n').flatMap(line => {
    const [kind, ...values] = line.split(/\s+/); if (!['some', 'full'].includes(kind)) return [];
    return [[kind, Object.fromEntries(values.flatMap(entry => {
      const [key, value] = entry.split('=');
      return ['avg10', 'avg60', 'avg300', 'total'].includes(key) && Number.isFinite(Number(value)) ? [[key, Number(value)]] : [];
    }))]];
  }));
}
async function safeRead(path, signal) {
  try { return { value: await readFile(path, { encoding: 'utf8', signal }) }; }
  catch (error) { return { unavailable: error.code ?? 'read_failed' }; }
}
async function entries(path, limit) {
  const result = [];
  try {
    const directory = await opendir(path, { bufferSize: 32 });
    for await (const entry of directory) {
      result.push(entry); if (result.length > limit) break;
    }
    return { entries: result.slice(0, limit), truncated: result.length > limit };
  } catch (error) { return { entries: result, unavailable: error.code ?? 'read_failed' }; }
}
const cpuMax = text => { const [quota, period] = text.trim().split(/\s+/);
  return { quota_usec: quota === 'max' ? 'max' : Number(quota), period_usec: Number(period) }; };
// io.stat: one line per device, `MAJ:MIN rbytes=.. wbytes=.. rios=..`.
const ioStat = text => Object.fromEntries(text.trim().split('\n').slice(0, 32).flatMap(line => {
  const [device, ...values] = line.trim().split(/\s+/); if (!/^\d+:\d+$/.test(device ?? '')) return [];
  return [[device, Object.fromEntries(values.flatMap(entry => { const [key, value] = entry.split('=');
    return /^[a-z]{1,16}$/.test(key) && Number.isFinite(Number(value)) ? [[key, Number(value)]] : []; }))]];
}));
const GROUP_FILES = ['pids.current', 'pids.max', 'pids.peak', 'pids.events', 'memory.current', 'memory.peak', 'memory.events',
  'memory.max', 'memory.high', 'memory.swap.current', 'cpu.stat', 'cpu.max', 'cpu.weight', 'cpu.pressure', 'memory.pressure', 'io.pressure', 'io.stat'];
const MEMINFO = { MemTotal: 'mem_total_bytes', MemAvailable: 'mem_available_bytes', SwapTotal: 'swap_total_bytes', SwapFree: 'swap_free_bytes' };
const VMSTAT = /^(?:pswpin|pswpout|pgscan_[a-z_]+|pgsteal_[a-z_]+|oom_kill)$/;
const FILESYSTEMS = { 0xef53: 'ext4', 0x58465342: 'xfs', 0x9123683e: 'btrfs', 0x794c7630: 'overlay', 0x01021994: 'tmpfs' };
const unescapeMount = value => value.replace(/\\([0-7]{3})/g, (_, octal) => String.fromCharCode(parseInt(octal, 8)));

// Engine-host level, read from this container's existing /proc view. On Docker
// Desktop the host is the Docker VM, on Linux the machine itself. These are
// system-wide numbers: every Sandbox on one engine reports the same values,
// so they must never be summed across Sandboxes. The kernel does not define
// system-level CPU `full` pressure (it reads as zero since Linux 5.13, see
// Documentation/accounting/psi.rst); it is kept raw and not projected.
// The only engine identifier readable without Docker API access, new mounts
// or privileges is the kernel boot_id, which names one boot of the engine
// host kernel (one Docker VM start on a Mac), not the Docker daemon.
async function engineHost(proc, stateVolume, signal) {
  const read = name => safeRead(join(proc, name), signal);
  const [boot, cpu, memory, io, meminfo, vmstat, loadavg, stat, mountinfo] = await Promise.all(['sys/kernel/random/boot_id',
    'pressure/cpu', 'pressure/memory', 'pressure/io', 'meminfo', 'vmstat', 'loadavg', 'stat', 'self/mountinfo'].map(read));
  const host = { scope: 'engine_host', engine_host_boot_id: /^[0-9a-f-]{36}$/.test(boot.value?.trim() ?? '') ? boot.value.trim() : 'unavailable' };
  for (const [name, value] of Object.entries({ cpu, memory, io })) host[name + '.pressure'] = value.unavailable ? { unavailable: value.unavailable } : pressure(value.value);
  if (meminfo.unavailable) host.meminfo = { unavailable: meminfo.unavailable };
  else { const values = numeric(meminfo.value); host.meminfo = Object.fromEntries(Object.entries(MEMINFO).flatMap(([key, name]) => key in values ? [[name, values[key] * 1024]] : [])); }
  host.vmstat = vmstat.unavailable ? { unavailable: vmstat.unavailable } : Object.fromEntries(Object.entries(numeric(vmstat.value)).filter(([key]) => VMSTAT.test(key)));
  const load = loadavg.value?.trim().split(/\s+/).slice(0, 3).map(Number);
  host.loadavg = load?.length === 3 && load.every(Number.isFinite) ? { load1: load[0], load5: load[1], load15: load[2] } : { unavailable: loadavg.unavailable ?? 'malformed' };
  const cpus = stat.value?.split('\n').filter(line => /^cpu\d+\s/.test(line)).length;
  host.cpu_count = cpus > 0 ? cpus : { unavailable: stat.unavailable ?? 'malformed' };
  host.runtime_state_volume = await stateVolumeUsage(stateVolume, mountinfo, signal);
  return host;
}
// Free space is reported only for the existing runtime state volume, and only
// when it is its own mount: statfs of `/` or of a plain directory would
// describe the container root, not the engine's data disk.
async function stateVolumeUsage(path, mountinfo, signal) {
  if (mountinfo.unavailable) return { path, unavailable: mountinfo.unavailable };
  const mount = mountinfo.value.split('\n').map(line => line.split(' ')).find(fields => fields[4] && unescapeMount(fields[4]) === path);
  if (!mount) return { path, unavailable: 'not_a_mount' };
  const fstype = mount[mount.indexOf('-') + 1];
  try {
    const usage = await Promise.race([statfs(path), new Promise((_, reject) => {
      if (signal.aborted) reject(Object.assign(new Error('aborted'), { code: 'timeout' }));
      signal.addEventListener('abort', () => reject(Object.assign(new Error('aborted'), { code: 'timeout' })), { once: true });
    })]);
    return { path, filesystem: /^[a-z0-9_.]{1,32}$/.test(fstype ?? '') ? fstype : FILESYSTEMS[usage.type] ?? 'unavailable',
      available_bytes: usage.bavail * usage.bsize, total_bytes: usage.blocks * usage.bsize, available_inodes: usage.ffree, total_inodes: usage.files };
  } catch (error) { return { path, unavailable: error.code ?? 'statfs_failed' }; }
}

export async function resourceSnapshot({ proc = '/proc', cgroup = '/sys/fs/cgroup',
  signal = AbortSignal.timeout(2000), inventory = true, role = 'workspace', stateVolume = '/var/lib/pandbox-runtime' } = {}) {
  const captured_at = new Date().toISOString();
  const groups = [], directories = ['', 'control', 'workloads'];
  for (const parent of ['', 'workloads']) {
    for (const entry of (await entries(join(cgroup, parent), 128)).entries) {
      if (entry.isDirectory() && /^pandbox-[a-z0-9-]+$/.test(entry.name)) directories.push(join(parent, entry.name));
    }
  }
  for (const directory of directories) {
    const fields = {};
    for (const name of GROUP_FILES) {
      const read = await safeRead(join(cgroup, directory, name), signal);
      fields[name] = read.unavailable ? { unavailable: read.unavailable }
        : /^\d+$/.test(read.value.trim()) ? Number(read.value.trim())
        : read.value.trim() === 'max' ? 'max' : name.endsWith('.pressure') ? pressure(read.value)
        : name === 'cpu.max' ? cpuMax(read.value) : name === 'io.stat' ? ioStat(read.value) : numeric(read.value);
    }
    groups.push({ group: directory || 'sandbox', fields });
  }
  const engine_host = await engineHost(proc, stateVolume, signal);
  const processes = [], inventoryResult = inventory ? await entries(proc, 1024) : { entries: [] };
  for (const entry of inventoryResult.entries.filter(entry => /^\d+$/.test(entry.name))) {
    if (signal.aborted) break;
    const pid = entry.name;
    const [stat, status, io, membership, limits, exe] = await Promise.all([
      safeRead(join(proc, pid, 'stat'), signal), safeRead(join(proc, pid, 'status'), signal),
      safeRead(join(proc, pid, 'io'), signal), safeRead(join(proc, pid, 'cgroup'), signal),
      safeRead(join(proc, pid, 'limits'), signal), readlink(join(proc, pid, 'exe')).catch(() => null),
    ]);
    if (!stat.value) continue;
    const parts = stat.value.slice(stat.value.lastIndexOf(')') + 2).trim().split(/\s+/);
    const fields = {};
    for (const line of status.value?.split('\n') ?? []) {
      const match = line.match(/^(Threads|VmRSS|FDSize|voluntary_ctxt_switches|nonvoluntary_ctxt_switches):\s+(\d+)/);
      if (match) fields[match[1]] = Number(match[2]);
    }
    const descriptors = await entries(join(proc, pid, 'fd'), 256);
    const fds = { observed: descriptors.entries.length, truncated: descriptors.truncated,
      unavailable: descriptors.unavailable, references: [] };
    for (const fd of descriptors.entries) {
      const link = await readlink(join(proc, pid, 'fd', fd.name)).catch(() => null);
      const peer = link?.match(/^(pipe|socket):\[(\d+)\]$/);
      // Never expose file names, socket addresses, or descriptor contents.
      fds.references.push({ fd: Number(fd.name), kind: peer?.[1] ?? (link === null ? 'unavailable' : 'other'), inode: peer ? peer[2] : undefined });
    }
    const threads = [], tasks = await entries(join(proc, pid, 'task'), 256);
    for (const tid of tasks.entries.filter(entry => /^\d+$/.test(entry.name))) {
      const [thread, wchan] = await Promise.all([
        safeRead(join(proc, pid, 'task', tid.name, 'stat'), signal),
        safeRead(join(proc, pid, 'task', tid.name, 'wchan'), signal),
      ]);
      const state = thread.value?.slice(thread.value.lastIndexOf(')') + 2).split(' ')[0];
      threads.push({ tid: Number(tid.name), state: /^[A-Z]$/.test(state ?? '') ? state : 'unavailable',
        wchan: /^[a-zA-Z0-9_]{1,128}$/.test(wchan.value?.trim() ?? '') ? wchan.value.trim() : 'unavailable' });
    }
    const group = membership.value?.trim().replace(/^0::/, '');
    const processLimits = {};
    for (const line of limits.value?.split('\n') ?? []) {
      const match = line.match(/^Max (processes|open files)\s+(\d+|unlimited)\s+(\d+|unlimited)/);
      if (match) processLimits[match[1].replace(' ', '_')] = { soft: match[2], hard: match[3] };
    }
    processes.push({ pid: Number(pid), start_ticks: Number(parts[19]), ppid: Number(parts[1]), state: parts[0],
      cpu_user_ticks: Number(parts[11]), cpu_system_ticks: Number(parts[12]),
      group: /^\/(?:control|pandbox-[a-z0-9-]+|workloads(?:\/pandbox-[a-z0-9-]+)?)?$/.test(group ?? '') ? group : 'unavailable',
      executable: exe && /^(?:\/usr\/bin\/|\/bin\/|\/opt\/pandbox\/runtime\/bin\/)/.test(exe) && /^(node|bash|sh|sleep|git|codex|pandbox-[a-z-]+)$/.test(basename(exe)) ? basename(exe) : 'unavailable',
      ...fields, io: io.value ? numeric(io.value) : { unavailable: io.unavailable },
      limits: limits.value ? processLimits : { unavailable: limits.unavailable }, fds, threads,
      thread_inventory_unavailable: tasks.unavailable, thread_inventory_truncated: tasks.truncated,
    });
  }
  const startTicksByPID = new Map(processes.map(process => [process.pid, process.start_ticks]));
  for (const process of processes) process.parent_start_ticks = startTicksByPID.get(process.ppid) ?? 'unavailable';
  return { captured_at, runtime_contract: contractForRole(role).digest, pid_policy: CURRENT_CONTRACT.pid_policy, groups, engine_host, processes, inventory_collected: inventory, inventory_unavailable: inventoryResult.unavailable,
    inventory_truncated: inventoryResult.truncated, ancestor_visibility: 'namespace_root_only',
    stack_capability: 'unavailable_no_privileged_hook', complete: !signal.aborted };
}

// Indexable projection: a fixed allowlist of flat numeric fields with units,
// derived from the full snapshot so Graylog can search pressure and memory by
// sandbox_id without decoding snapshot_data. The Manager validates the same
// names (observability.projectionFields). A metric that could not be read is
// never written as 0: its numeric field is omitted and its name is listed in
// `projection_unavailable`, so `_exists_:sandbox_memory_current_bytes`
// separates "unavailable" from a real zero. PSI `total` is cumulative usec.
const value = (object, ...path) => { const result = path.reduce((node, key) => node?.[key], object);
  return typeof result === 'number' && Number.isFinite(result) && result >= 0 ? result : undefined; };
const pressureFields = (prefix, fields, kinds, windows) => kinds.flatMap(kind => windows.map(window =>
  [`${prefix}_${kind}_${window === 'total' ? 'total_usec' : window}`, value(fields, kind, window)]));
export function snapshotProjection(snapshot) {
  const entries = [];
  for (const prefix of ['sandbox', 'control', 'workloads']) {
    const fields = snapshot.groups?.find(entry => entry.group === prefix)?.fields;
    for (const resource of ['cpu', 'memory', 'io']) entries.push(...pressureFields(`${prefix}_${resource}_pressure`, fields?.[resource + '.pressure'], ['some', 'full'], ['avg10', 'total']));
    entries.push([`${prefix}_memory_current_bytes`, value(fields, 'memory.current')], [`${prefix}_pids_current`, value(fields, 'pids.current')],
      [`${prefix}_cpu_usage_usec`, value(fields, 'cpu.stat', 'usage_usec')], [`${prefix}_cpu_throttled_usec`, value(fields, 'cpu.stat', 'throttled_usec')]);
  }
  const host = snapshot.engine_host, volume = host?.runtime_state_volume;
  entries.push(...pressureFields('engine_host_cpu_pressure', host?.['cpu.pressure'], ['some'], ['avg10', 'avg60', 'total']),
    ...pressureFields('engine_host_memory_pressure', host?.['memory.pressure'], ['some', 'full'], ['avg10', 'avg60', 'total']),
    ...pressureFields('engine_host_io_pressure', host?.['io.pressure'], ['some', 'full'], ['avg10', 'avg60', 'total']),
    ['engine_host_memory_total_bytes', value(host, 'meminfo', 'mem_total_bytes')], ['engine_host_memory_available_bytes', value(host, 'meminfo', 'mem_available_bytes')],
    ['engine_host_swap_total_bytes', value(host, 'meminfo', 'swap_total_bytes')], ['engine_host_swap_free_bytes', value(host, 'meminfo', 'swap_free_bytes')],
    ['engine_host_swap_in_pages_total', value(host, 'vmstat', 'pswpin')], ['engine_host_swap_out_pages_total', value(host, 'vmstat', 'pswpout')],
    // kswapd/direct are disjoint; pgscan_anon/file re-split the same pages.
    ['engine_host_pgscan_kswapd_pages_total', value(host, 'vmstat', 'pgscan_kswapd')], ['engine_host_pgscan_direct_pages_total', value(host, 'vmstat', 'pgscan_direct')],
    ['engine_host_pgsteal_kswapd_pages_total', value(host, 'vmstat', 'pgsteal_kswapd')], ['engine_host_pgsteal_direct_pages_total', value(host, 'vmstat', 'pgsteal_direct')],
    ['engine_host_oom_kill_total', value(host, 'vmstat', 'oom_kill')], ['engine_host_cpu_count', value(host, 'cpu_count')],
    ['engine_host_load1', value(host, 'loadavg', 'load1')], ['engine_host_load5', value(host, 'loadavg', 'load5')], ['engine_host_load15', value(host, 'loadavg', 'load15')],
    ['runtime_state_volume_available_bytes', value(volume, 'available_bytes')], ['runtime_state_volume_total_bytes', value(volume, 'total_bytes')],
    ['runtime_state_volume_available_inodes', value(volume, 'available_inodes')], ['runtime_state_volume_total_inodes', value(volume, 'total_inodes')]);
  const sampling = snapshot.sampling;
  for (const name of ['sample_interval_ms', 'sample_expected_interval_ms', 'tick_lag_ms', 'sample_duration_ms', 'skipped_ticks', 'tick_busy_ms', 'previous_emit_duration_ms']) entries.push([name, value(sampling, name)]);
  entries.push(['sample_complete', typeof snapshot.complete === 'boolean' ? Number(snapshot.complete) : undefined]);
  return { projection: Object.fromEntries(entries.filter(([, number]) => number !== undefined)),
    projection_unavailable: entries.filter(([, number]) => number === undefined).map(([name]) => name),
    engine_scope: host ? host.scope : undefined, engine_host_boot_id: host ? host.engine_host_boot_id : undefined,
    runtime_state_volume_filesystem: volume ? volume.filesystem ?? 'unavailable' : undefined };
}

const SNAPSHOT_PART_BYTES = 6000;
export const PERIODIC_SNAPSHOT_BYTES = periodicSnapshotBytes;

function periodicPayload(snapshot) {
  const full = Buffer.from(JSON.stringify(snapshot));
  if (full.length <= PERIODIC_SNAPSHOT_BYTES) return full;
  const { processes, disappeared_processes, ...sample } = snapshot;
  const withoutInventory = Buffer.from(JSON.stringify({ ...sample, inventory_truncated: true }));
  if (withoutInventory.length <= PERIODIC_SNAPSHOT_BYTES) return withoutInventory;
  // The indexed projection still comes from the original sample.
  const { captured_at, sampling, complete, inventory_collected } = sample;
  const summary = Buffer.from(JSON.stringify({
    captured_at, sampling, complete, inventory_collected,
    inventory_truncated: true, detail_truncated: true,
  }));
  return summary.length <= PERIODIC_SNAPSHOT_BYTES ? summary : Buffer.from('{"detail_truncated":true}');
}

export async function emitSnapshot(snapshot, emit, { diagnosticID, executionID, reason = 'periodic' } = {}) {
  const raw = reason === 'periodic' ? periodicPayload(snapshot) : Buffer.from(JSON.stringify(snapshot));
  const checksum = createHash('sha256').update(raw).digest('hex');
  // Only part 0 carries the projection; later parts keep today's size.
  const projection = snapshotProjection(snapshot);
  const partBytes = reason === 'periodic' ? PERIODIC_SNAPSHOT_BYTES : SNAPSHOT_PART_BYTES;
  const snapshotID = randomUUID(), count = Math.ceil(raw.length / partBytes);
  for (let index = 0; index < count; index++) await emit('diagnostic_snapshot_part', {
    resource_type: executionID ? 'execution' : 'runtime', resource_id: executionID, reason,
    liveness: { authority: 'trusted_runtime', diagnostic_id: diagnosticID, snapshot_id: snapshotID,
      part_index: index, part_count: count, checksum, captured_at: snapshot.captured_at, ...(index === 0 ? projection : {}),
      snapshot_data: raw.subarray(index * partBytes, (index + 1) * partBytes).toString('base64') },
  });
  return { snapshot_id: snapshotID, part_count: count, checksum, bytes: raw.length };
}
