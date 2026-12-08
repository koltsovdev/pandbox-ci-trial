function processDelta(process, previous, now) {
  return {
    interval_ms: now - previous.at,
    cpu_user_ticks: process.cpu_user_ticks - previous.value.cpu_user_ticks,
    cpu_system_ticks: process.cpu_system_ticks - previous.value.cpu_system_ticks,
    io: Object.fromEntries(Object.entries(process.io ?? {}).filter(([, value]) => Number.isFinite(value)).flatMap(([name, value]) =>
      Number.isFinite(previous.value.io?.[name]) ? [[name, Math.max(0, value - previous.value.io[name])]] : [])),
  };
}

export function projectProcessInventory(sample, previousProcesses, now) {
  const next = new Map();
  for (const process of sample.processes ?? []) {
    const key = process.pid + ':' + process.start_ticks;
    const previous = previousProcesses.get(key);
    if (previous) process.delta = processDelta(process, previous, now);
    process.inventory_change = previous ? 'existing' : 'appeared';
    next.set(key, { at: now, value: process });
  }
  sample.disappeared_processes = [...previousProcesses].filter(([key]) => !next.has(key)).map(([, entry]) => ({ pid: entry.value.pid, start_ticks: entry.value.start_ticks }));
  return next;
}
