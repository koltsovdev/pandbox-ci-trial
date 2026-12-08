import { spawn } from 'node:child_process';
import readline from 'node:readline';

const [binary, workspace] = process.argv.slice(2);
const child = spawn(binary, ['app-server', '--listen', 'stdio://'], { cwd: workspace, env: process.env, stdio: ['pipe', 'pipe', 'inherit'] });
const pending = new Map();
const completedItems = [];
const completions = [];
const listeners = new Set();
let nextID = 0;
let protocolError;

const threadIDOf = value => String(value?.threadId ?? value?.thread_id ?? '');
const turnIDOf = value => String(value?.turn?.id ?? value?.turnId ?? value?.turn_id ?? '');
const agentTextOf = item => item?.type === 'agentMessage' && typeof item.text === 'string' ? item.text : '';
const notify = value => {
  if (value.method === 'item/completed') completedItems.push(value.params);
  if (value.method === 'turn/completed') completions.push(value.params);
  for (const listener of [...listeners]) listener(value);
};
readline.createInterface({ input: child.stdout }).on('line', line => {
  if (!line.trim()) return;
  let value;
  try { value = JSON.parse(line); } catch (error) { protocolError = error; return; }
  if (value.id !== undefined && pending.has(value.id)) {
    const waiter = pending.get(value.id);
    pending.delete(value.id);
    if (value.error) waiter.reject(new Error(JSON.stringify(value.error)));
    else waiter.resolve(value.result);
  }
  if (value.method) notify(value);
});
const request = (method, params) => new Promise((resolve, reject) => {
  const id = ++nextID;
  pending.set(id, { resolve, reject });
  child.stdin.write(`${JSON.stringify({ id, method, params })}\n`);
});
const waitFor = predicate => new Promise((resolve, reject) => {
  const timer = setTimeout(() => { listeners.delete(inspect); reject(new Error('app-server completion deadline exceeded')); }, 30_000);
  const inspect = value => {
    if (!predicate(value)) return;
    clearTimeout(timer);
    listeners.delete(inspect);
    resolve(value);
  };
  listeners.add(inspect);
  for (const params of completions) inspect({ method: 'turn/completed', params });
});
try {
  await request('initialize', { clientInfo: { name: 'pandbox-artifact-probe', version: '2' }, capabilities: { experimentalApi: true } });
  child.stdin.write(`${JSON.stringify({ method: 'initialized' })}\n`);
  await request('account/read', { refreshToken: false });
  const started = await request('thread/start', { cwd: workspace, model: 'gpt-6-sol', modelProvider: 'probe', ephemeral: true, approvalPolicy: 'never', sandbox: 'read-only' });
  const threadID = String(started?.thread?.id ?? '');
  if (!threadID) throw new Error('app-server did not return a thread identity');
  const turnStarted = await request('turn/start', { threadId: threadID, input: [{ type: 'text', text: 'Reply with exactly projection-ok.' }] });
  const turnID = String(turnStarted?.turn?.id ?? '');
  if (!turnID) throw new Error('app-server did not return a turn identity');
  const event = await waitFor(value => value.method === 'turn/completed' && threadIDOf(value.params) === threadID && turnIDOf(value.params) === turnID);
  const turn = event.params?.turn;
  if (protocolError) throw new Error(`malformed app-server output: ${protocolError.message}`);
  if (turn?.status !== 'completed' || turn?.error) throw new Error(`app-server turn did not complete successfully: ${turn?.status ?? 'missing'}`);
  const related = completedItems.filter(value => threadIDOf(value) === threadID && turnIDOf(value) === turnID).map(value => value.item);
  const assistantMessages = [...related, ...(Array.isArray(turn?.items) ? turn.items : [])].map(agentTextOf).filter(Boolean);
  if (!assistantMessages.some(text => text.trim() === 'projection-ok')) throw new Error('app-server response did not contain the expected assistant output');
  console.log(JSON.stringify({ mode: 'app-server', projection_ok: true, thread_id: threadID, turn_id: turnID, assistant_output: 'projection-ok' }));
} finally {
  child.stdin.end();
  const exited = new Promise(resolve => child.once('exit', resolve));
  const timer = setTimeout(() => child.kill('SIGKILL'), 1000);
  await exited;
  clearTimeout(timer);
}
