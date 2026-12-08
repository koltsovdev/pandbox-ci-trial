import net from "node:net";
import { mkdir, chmod, chown, rm } from "node:fs/promises";
import { dirname } from "node:path";
import { claudeProcessAlive } from "./claude-liveness.mjs";

import { reduceClaudeEvent } from './claude-observer-state.mjs';
export { reduceClaudeEvent } from './claude-observer-state.mjs';

export async function startClaudeObserver({
  socket,
  uid = 1000,
  gid = 1000,
  home,
  onSnapshot,
  onLiveness = () => {},
}) {
  const directory = dirname(socket);
  await mkdir(directory, { mode: 0o700 });
  if (process.geteuid() !== uid || process.getegid() !== gid) await chown(directory, uid, gid);
  let snapshot = {
    kind: "claude",
    activity: "unknown",
    revision: 0,
    pending_input_count: 0,
    binding_state: "unbound",
    observer_state: "initializing",
  };
  let closed = false;
  let processIdentity = '';
  let processAlive = false;
  const setLiveness = alive => {
    if (processAlive === alive) return;
    processAlive = alive;
    onLiveness(alive);
  };
  const unavailable = () => {
    snapshot = {
      ...snapshot, activity: 'unknown', observer_state: 'degraded',
      pending_input_count: 0, status_reason_code: 'agent_process_unavailable',
      observed_at: new Date().toISOString(),
    };
  };
  let chain = Promise.resolve();
  const observeLiveness = async () => {
    if (closed || !snapshot.binding) return;
    const alive = await claudeProcessAlive(processIdentity);
    if (closed) return;
    const wasAlive = processAlive;
    setLiveness(alive);
    if (!wasAlive || alive) return;
    unavailable();
    snapshot.revision = (snapshot.revision ?? 0) + 1;
    await onSnapshot(snapshot);
  };
  const clients = new Set();
  const server = net.createServer((client) => {
    clients.add(client);
    client.on("error", () => {});
    client.on("close", () => clients.delete(client));
    client.setTimeout(1000, () => client.destroy());
    let data = "";
    client.on("data", (chunk) => {
      data += chunk;
      if (data.length > 16384) {
        client.destroy();
        return;
      }
      const newline = data.indexOf("\n");
      if (newline < 0) return;
      client.end();
      try {
        const event = JSON.parse(data.slice(0, newline));
        if (
          !Number.isFinite(event.time) ||
          Math.abs(Date.now() - event.time) > 5000
        )
          return;
        chain = chain
          .then(async () => {
            if (closed) return;
            const next = reduceClaudeEvent(snapshot, event, home);
            if (next !== snapshot) {
              snapshot = next;
              processIdentity = event.hook_event_name === 'SessionEnd' ? '' : event.process_identity ?? '';
              const alive = await claudeProcessAlive(processIdentity);
              setLiveness(alive);
              if (!alive) unavailable();
              await onSnapshot(snapshot);
            }
          })
          .catch(() => {});
      } catch {}
    });
  });
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(socket, resolve);
  });
  await chmod(socket, 0o600);
  if (process.geteuid() !== uid || process.getegid() !== gid) await chown(socket, uid, gid);
  const timer = setInterval(() => { chain = chain.then(observeLiveness).catch(() => {}); }, 1000);
  timer.unref();
  return async () => {
    closed = true;
    clearInterval(timer);
    await chain;
    for (const client of clients) client.destroy();
    await new Promise((resolve) => server.close(resolve));
    await rm(directory, { recursive: true, force: true });
  };
}
