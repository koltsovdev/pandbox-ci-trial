// Physical writers are shared storage; logical queues own distinct work.
export function transportMetrics(clients) {
  const all = [...clients];
  const physical = all.filter((client) => !client.logical);
  const logical = all.filter((client) => client.logical);
  return {
    bridge_connections: physical.filter((client) => client.authenticated)
      .length,
    physical_writer_queue_bytes: physical.reduce(
      (n, client) => n + (client.writer?.pendingBytes ?? 0),
      0,
    ),
    logical_channels: logical.length,
    logical_queue_bytes: logical.reduce(
      (n, client) => n + (client.queue?.pendingBytes ?? 0),
      0,
    ),
    logical_queue_items: logical.reduce(
      (n, client) => n + (client.queue?.pendingItems ?? 0),
      0,
    ),
  };
}
