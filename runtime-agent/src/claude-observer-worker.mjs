import { startClaudeObserver } from './claude-observer.mjs';

let close;
process.once('message', async options => {
  try {
    if (process.geteuid() === 0) {
      process.setgroups([]);
      process.setegid(options.gid);
      process.seteuid(options.uid);
    }
    if (process.geteuid() !== options.uid || process.getegid() !== options.gid) {
      throw new Error('observer identity mismatch');
    }
    close = await startClaudeObserver({
      ...options,
      onSnapshot: value => { if (process.connected) process.send({ type: 'snapshot', value }, () => {}); },
      onLiveness: value => { if (process.connected) process.send({ type: 'liveness', value }, () => {}); },
    });
    process.send({ type: 'ready' }, () => {});
  } catch (error) {
    if (process.connected) {
      process.send({
        type: 'startup_error',
        code: /^[A-Z0-9_]+$/.test(error.code ?? '') ? error.code : 'observer_start_failed',
      }, () => process.exit(1));
    } else process.exit(1);
  }
});

let closing = false;
async function stop() {
  if (closing) return;
  closing = true;
  await close?.();
  process.exit(0);
}
process.on('message', message => { if (message?.type === 'close') void stop(); });
process.on('disconnect', () => void stop());
process.on('SIGTERM', () => void stop());
