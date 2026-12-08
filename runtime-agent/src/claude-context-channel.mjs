import net from 'node:net';
import { mkdir, chmod, rm } from 'node:fs/promises';
import { dirname } from 'node:path';
import { PERCENTAGE_BASES, validClaudeModel } from './claude-context.mjs';

// Display evidence from the workload, never authorization or process control.
// One event per connection, bounded by size, count and a receive deadline.
export async function openClaudeContextChannel(path, accept) {
  await mkdir(dirname(path), {recursive: true, mode: 0o755});
  const connections = new Set();
  const server = net.createServer(socket => {
    if (connections.size >= 4) { socket.destroy(); return; }
    connections.add(socket);
    socket.on('close', () => connections.delete(socket));
    socket.on('error', () => {});
    socket.setTimeout(2000, () => socket.destroy());
    let pending = '';
    socket.setEncoding('utf8');
    socket.on('data', chunk => {
      pending += chunk;
      if (pending.length > 8192) { socket.destroy(); return; }
      const end = pending.indexOf('\n');
      if (end < 0) return;
      socket.pause();
      let event;
      try { event = JSON.parse(pending.slice(0, end)); } catch { socket.destroy(); return; }
      if (!validClaudeContextEvent(event)) { socket.destroy(); return; }
      Promise.resolve(accept(event)).then(() => socket.end('ok\n'), () => socket.destroy());
    });
  });
  try {
    await new Promise((resolve, reject) => { server.once('error', reject); server.listen(path, resolve); });
    await chmod(path, 0o666);
  } catch (error) {
    for (const socket of connections) socket.destroy();
    if (server.listening) await new Promise(resolve => server.close(resolve));
    await rm(dirname(path), {recursive: true, force: true}).catch(() => {});
    throw error;
  }
  server.unref();
  return async () => {
    for (const socket of connections) socket.destroy();
    await new Promise(resolve => server.close(resolve));
    await rm(dirname(path), {recursive: true, force: true});
  };
}
const count = value => Number.isSafeInteger(value) && value >= 0;
export function validClaudeContextEvent(event) {
  if (!event || typeof event !== 'object') return false;
  if (event.type === 'context') {
    const c = event.context;
    return c && Object.keys(event).every(key => ['type', 'context'].includes(key)) &&
      Object.keys(c).every(key => ['model','used','window','threshold','percentage_base','limit','percentage'].includes(key)) &&
      (c.model === undefined || validClaudeModel(c.model)) &&
      count(c.used) && (c.window === null || count(c.window) && c.window > 0) &&
      (c.threshold === null || count(c.threshold) && c.threshold > 0) &&
      PERCENTAGE_BASES.includes(c.percentage_base) &&
      (c.limit === null || count(c.limit) && c.limit > 0) && (c.percentage === null || count(c.percentage));
  }
  return event.type === 'compact' && Object.keys(event).every(key => ['type','occurrence_id','trigger','before_tokens','after_tokens','threshold'].includes(key)) &&
    /^[a-f0-9-]{36}$/.test(event.occurrence_id) && ['auto','manual'].includes(event.trigger) &&
    (event.before_tokens === undefined || count(event.before_tokens)) && (event.after_tokens === undefined || count(event.after_tokens)) &&
    (event.threshold === null || count(event.threshold) && event.threshold > 0);
}
export function sendClaudeContextEvent(event, path = process.env.PANDBOX_CLAUDE_CONTEXT_SOCKET) {
  if (!path) return Promise.resolve();
  return new Promise(resolve => {
    const socket = net.createConnection(path);
    const timer = setTimeout(() => socket.destroy(), 2000);
    socket.on('connect', () => socket.write(JSON.stringify(event) + '\n'));
    socket.on('data', () => socket.destroy());
    socket.on('error', () => {});
    socket.on('close', () => { clearTimeout(timer); resolve(); });
  });
}
