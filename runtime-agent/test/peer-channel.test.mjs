import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, rm, stat } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, dirname } from 'node:path';
import { PassThrough } from 'node:stream';
import net from 'node:net';
import { boundedSandboxes, listSandboxes, openPeerChannel, peerSocketPath, sendFileToChat, sendPeerMessage, sendToSandbox, sendUserQuestion, PEER_MAX_REQUEST_BYTES, PEER_MAX_SANDBOXES } from '../src/peer-channel.mjs';
import { CHAT_FILE_TOOL, createPeerServer, inFlightRequests, LIST_TOOL, main, PEER_TOOL, questionTools, SANDBOX_TOOL, toolsOf } from '../src/pandbox-peer.mjs';

const key = 'a'.repeat(32);

async function channel(t, accept) {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-peer-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const path = peerSocketPath(key, directory);
  const close = await openPeerChannel(path, key, accept);
  t.after(() => close().catch(() => {}));
  return { path, close };
}

test('peer socket path is derived only from a valid generation key', () => {
  assert.equal(peerSocketPath(key, '/run/x'), `/run/x/peer-${key}/peer.sock`);
  assert.throws(() => peerSocketPath('../../etc', '/run/x'));
  assert.throws(() => peerSocketPath('', '/run/x'));
});

test('a pair channel forwards one request and returns V1 decision', async t => {
  const seen = [];
  const { path } = await channel(t, request => { seen.push(request); return { ok: true, message_id: 'msg-1', extra: 'dropped' }; });
  const reply = await sendPeerMessage(path, key, 'Review note: /compact @file $skill');
  assert.deepEqual(reply, { ok: true, message_id: 'msg-1' });
  assert.deepEqual(seen, [{ text: 'Review note: /compact @file $skill' }]);
});

test('a pair channel refuses a stale process key without forwarding', async t => {
  let forwarded = 0;
  const { path } = await channel(t, () => { forwarded++; return { ok: true }; });
  const reply = await sendPeerMessage(path, 'b'.repeat(32), 'hello');
  assert.equal(reply.ok, false);
  assert.equal(reply.code, 'stale_process');
  assert.equal(forwarded, 0);
});

test('a pair channel refuses oversized requests and reports a closed channel', async t => {
  const { path, close } = await channel(t, () => ({ ok: true }));
  const oversized = await sendPeerMessage(path, key, 'x'.repeat(PEER_MAX_REQUEST_BYTES + 10));
  assert.equal(oversized.code, 'message_too_large');
  await close();
  await assert.rejects(stat(dirname(path)));
  const closed = await sendPeerMessage(path, key, 'hello');
  assert.deepEqual([closed.ok, closed.code], [false, 'peer_unavailable']);
});

test('a V1 failure becomes an explicit refusal', async t => {
  const { path } = await channel(t, () => Promise.reject(new Error('boom')));
  const reply = await sendPeerMessage(path, key, 'hello');
  assert.deepEqual([reply.ok, reply.code], [false, 'peer_unavailable']);
});

test('pandbox-peer exposes exactly send_to_peer over MCP', async () => {
  const written = [];
  const calls = [];
  const handle = createPeerServer({ key, socket: '/s', write: value => written.push(value), send: async (socket, k, text) => { calls.push([socket, k, text]); return text === 'refuse' ? { ok: false, code: 'message_limit', message: 'limit reached' } : { ok: true, message_id: 'm-7' }; } });
  await handle({ jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-06-18', capabilities: {} } });
  await handle({ jsonrpc: '2.0', method: 'notifications/initialized' });
  await handle({ jsonrpc: '2.0', id: 2, method: 'tools/list' });
  await handle({ jsonrpc: '2.0', id: 3, method: 'tools/call', params: { name: 'send_to_peer', arguments: { text: 'hello' } } });
  await handle({ jsonrpc: '2.0', id: 4, method: 'tools/call', params: { name: 'send_to_peer', arguments: { text: 'refuse' } } });
  await handle({ jsonrpc: '2.0', id: 5, method: 'tools/call', params: { name: 'send_to_peer', arguments: { text: '  ' } } });
  await handle({ jsonrpc: '2.0', id: 6, method: 'tools/call', params: { name: 'other' } });
  await handle({ jsonrpc: '2.0', id: 7, method: 'resources/list' });
  assert.equal(written.length, 7, 'notifications get no answer');
  assert.equal(written[0].result.protocolVersion, '2025-06-18');
  assert.deepEqual(written[0].result.capabilities, { tools: {} });
  assert.deepEqual(written[1].result.tools, [PEER_TOOL]);
  assert.equal(written[2].result.isError, false);
  assert.match(written[2].result.content[0].text, /Accepted by V1 as message m-7/);
  assert.equal(written[3].result.isError, true);
  assert.match(written[3].result.content[0].text, /message_limit.*limit reached/);
  assert.equal(written[4].result.isError, true);
  assert.equal(written[5].error.code, -32602);
  assert.equal(written[6].error.code, -32601);
  assert.deepEqual(calls, [['/s', key, 'hello'], ['/s', key, 'refuse']]);
});

test('pandbox-peer without pair identity refuses instead of sending anonymously', async () => {
  const written = [];
  let sent = 0;
  const handle = createPeerServer({ key: '', socket: '', write: value => written.push(value), send: async () => { sent++; return { ok: true }; } });
  await handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'send_to_peer', arguments: { text: 'hello' } } });
  assert.equal(sent, 0);
  assert.equal(written[0].result.isError, true);
});

test('pandbox-peer stdio main serves newline-delimited JSON-RPC end to end', async t => {
  const { path } = await channel(t, ({ text }) => ({ ok: true, message_id: `id-${text.length}` }));
  const input = new PassThrough();
  const output = new PassThrough();
  const lines = [];
  output.on('data', chunk => lines.push(...chunk.toString().split('\n').filter(Boolean).map(line => JSON.parse(line))));
  const running = main({ PANDBOX_PEER_KEY: key, PANDBOX_PEER_SOCKET: path }, input, output);
  input.write('not json\n');
  input.write(JSON.stringify({ jsonrpc: '2.0', id: 9, method: 'tools/call', params: { name: 'send_to_peer', arguments: { text: 'four' } } }) + '\n');
  input.end();
  await running;
  assert.equal(lines[0].error.code, -32700);
  assert.match(lines[1].result.content[0].text, /id-4/);
});

test('pandbox-peer keeps only running requests and waits for them at end of input', async t => {
  let release;
  const held = new Promise(resolve => { release = resolve; });
  const { path } = await channel(t, ({ text }) => (text === 'held' ? held : Promise.resolve()).then(() => ({ ok: true, message_id: text })));
  const input = new PassThrough();
  const output = new PassThrough();
  const replies = [];
  const answered = id => new Promise(resolve => {
    const check = () => { if (replies.some(reply => reply.id === id)) { output.off('data', check); resolve(); } };
    output.on('data', check);
    check();
  });
  output.on('data', chunk => replies.push(...chunk.toString().split('\n').filter(Boolean).map(line => JSON.parse(line))));
  const requests = inFlightRequests();
  const running = main({ PANDBOX_PEER_KEY: key, PANDBOX_PEER_SOCKET: path }, input, output, requests);
  const call = (id, text) => input.write(JSON.stringify({ jsonrpc: '2.0', id, method: 'tools/call', params: { name: 'send_to_peer', arguments: { text } } }) + '\n');
  call(1, 'done');
  await answered(1);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.size, 0, 'a completed request is still retained');
  call(2, 'held');
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.size, 1);
  input.end();
  let finished = false;
  running.then(() => { finished = true; });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(finished, false, 'end of input did not wait for the running request');
  release();
  await running;
  assert.match(replies.find(reply => reply.id === 2).result.content[0].text, /held/);
});

test('excess connections that reset or never read cannot crash or exhaust the channel', async t => {
  const net = await import('node:net');
  let release;
  const held = new Promise(resolve => { release = resolve; });
  const { path } = await channel(t, () => held.then(() => ({ ok: true, message_id: 'late' })));
  const open = () => new Promise(resolve => { const socket = net.createConnection(path, () => resolve(socket)); socket.on('error', () => {}); });
  const busy = [];
  for (let i = 0; i < 4; i++) { const socket = await open(); socket.write(JSON.stringify({ type: 'send', key, text: 'hold' }) + '\n'); busy.push(socket); }
  // Over the limit: close at once without reading the refusal.
  for (let i = 0; i < 6; i++) (await open()).destroy();
  release();
  for (const socket of busy) socket.destroy();
  // Invalid requests whose clients never read or close must not keep slots.
  const silent = [];
  for (let i = 0; i < 4; i++) { const socket = await open(); socket.write('not json\n'); silent.push(socket); }
  t.after(() => silent.forEach(socket => socket.destroy()));
  await new Promise(resolve => setTimeout(resolve, 1_200));
  const reply = await sendPeerMessage(path, key, 'still works');
  assert.equal(reply.ok, true);
});

test('a second channel with a live key is refused without touching the first', async t => {
  const { path } = await channel(t, () => ({ ok: true, message_id: 'first' }));
  await assert.rejects(openPeerChannel(path, key, () => ({ ok: true })), { code: 'EADDRINUSE' });
  assert.deepEqual(await sendPeerMessage(path, key, 'hi'), { ok: true, message_id: 'first' });
});

// The messenger between sandboxes uses the same channel with
// request kinds of its own.

// raw sends one request line as a client that is not this release's.
function raw(path, request) {
  return new Promise((resolve, reject) => {
    const socket = net.createConnection(path);
    let response = '';
    socket.setEncoding('utf8');
    socket.on('connect', () => socket.write(JSON.stringify(request) + '\n'));
    socket.on('data', chunk => { response += chunk; });
    socket.on('close', () => { try { resolve(JSON.parse(response)); } catch (error) { reject(error); } });
    socket.on('error', reject);
  });
}

test('the channel forwards the messenger requests as kinds of their own', async t => {
  const seen = [];
  const sandboxes = [{ sandbox: 'studio', agent: 'claude', cli_version: '2.1.325', model: 'claude-opus-5-5', repository: 'example/project' }];
  const { path } = await channel(t, request => { seen.push(request); return request.kind === 'sandbox.list' ? { ok: true, sandboxes } : { ok: true, message_id: 'out-1' }; });
  assert.deepEqual(await listSandboxes(path, key), { ok: true, sandboxes });
  assert.deepEqual(await sendToSandbox(path, key, 'io', 'hello io'), { ok: true, message_id: 'out-1' });
  // A send_to_peer beside them is what it was: {text}, no kind.
  assert.deepEqual(await sendPeerMessage(path, key, 'hello partner'), { ok: true, message_id: 'out-1' });
  assert.deepEqual(seen, [{ kind: 'sandbox.list' }, { kind: 'sandbox.send', sandbox: 'io', text: 'hello io' }, { text: 'hello partner' }]);
});

test('a channel that closes after the request was written is unanswered, one that never opened is not', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-peer-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const path = join(directory, 'cut.sock');
  const got = [];
  const server = net.createServer(socket => { socket.setEncoding('utf8'); socket.on('data', chunk => { got.push(chunk); socket.destroy(); }); socket.on('error', () => {}); });
  await new Promise(resolve => server.listen(path, resolve));
  t.after(() => new Promise(resolve => server.close(resolve)));
  const cut = await sendToSandbox(path, key, 'io', 'hello io');
  assert.deepEqual(cut, { ok: false, code: 'peer_unavailable', message: 'The pair channel closed before V1 answered.', unanswered: true });
  assert.equal(got.length, 1, 'the request reached the other side');
  const silent = await sendToSandbox(path.replace('cut.sock', 'none.sock'), key, 'io', 'hello io');
  assert.deepEqual(silent, { ok: false, code: 'peer_unavailable', message: 'The pair channel of this agent process is closed.' });
  const late = await new Promise(resolve => {
    const quiet = net.createServer(socket => socket.on('error', () => {}));
    quiet.listen(join(directory, 'quiet.sock'), async () => { const reply = await listSandboxes(join(directory, 'quiet.sock'), key, 50); quiet.close(); resolve(reply); });
  });
  assert.equal(late.code, 'timeout');
});

test('the channel refuses malformed messenger requests without forwarding', async t => {
  let forwarded = 0;
  const { path } = await channel(t, () => { forwarded++; return { ok: true }; });
  for (const request of [
    { type: 'sandbox.send', key, text: 'no destination' },
    { type: 'sandbox.send', key, sandbox: 7, text: 'x' },
    { type: 'sandbox.send', key, sandbox: 'io', text: 'x', session_id: 'ses_1' },
    { type: 'sandbox.list', key, text: 'x' },
    { type: 'send', key, text: 'x', sandbox: 'io' }, // a send_to_peer never carries a destination
    { type: 'sandbox.unknown', key },
  ]) {
    const reply = await raw(path, request);
    assert.deepEqual([reply.ok, reply.code], [false, 'invalid_request'], JSON.stringify(request));
  }
  const stale = await sendToSandbox(path, 'b'.repeat(32), 'io', 'x');
  assert.equal(stale.code, 'stale_process');
  assert.equal(forwarded, 0);
});

test('a list reply is structured and bounded', async t => {
  const many = Array.from({ length: PEER_MAX_SANDBOXES + 5 }, (_, index) => ({ sandbox: `s${index}`, agent: 'codex', cli_version: '0.166.0', model: 'm'.repeat(500), repository: 'r', secret: 'dropped' }));
  const { path } = await channel(t, () => ({ ok: true, sandboxes: [...many, null, { agent: 'no name' }] }));
  const reply = await listSandboxes(path, key);
  assert.equal(reply.ok, true);
  assert.equal(reply.sandboxes.length, PEER_MAX_SANDBOXES);
  assert.deepEqual(Object.keys(reply.sandboxes[0]), ['sandbox', 'agent', 'cli_version', 'model', 'repository']);
  assert.equal(reply.sandboxes[0].model.length, 200);
  assert.deepEqual(boundedSandboxes([{ sandbox: 'io' }]), [{ sandbox: 'io', agent: '', cli_version: '', model: '', repository: '' }]);
  assert.deepEqual(boundedSandboxes([{ sandbox: 'io', activity: '' }]), boundedSandboxes([{ sandbox: 'io' }]));
});

test('list activity and all maximum-width entries reach the tool over the real socket', async t => {
  const long = 'x'.repeat(200);
  const sandboxes = Array.from({ length: PEER_MAX_SANDBOXES }, (_, index) => ({
    sandbox: String(index).padEnd(200, 's'), agent: long, cli_version: long, model: long, repository: long, activity: long + 'trimmed',
  }));
  const { path } = await channel(t, () => ({ ok: true, sandboxes }));
  const reply = await listSandboxes(path, key);
  assert.equal(reply.ok, true);
  assert.equal(reply.sandboxes.length, PEER_MAX_SANDBOXES);
  assert.ok(reply.sandboxes.every(entry => Object.values(entry).length === 6 && Object.values(entry).every(field => field.length === 200)));

  const written = [];
  const handle = createPeerServer({ key, socket: path, tools: [LIST_TOOL], write: value => written.push(value) });
  await handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'list_sandboxes', arguments: {} } });
  assert.equal(written[0].result.isError, false);
  const [heading, ...lines] = written[0].result.content[0].text.split('\n');
  assert.equal(heading, `Sandboxes you can write to now (${PEER_MAX_SANDBOXES}):`);
  assert.deepEqual(lines, sandboxes.map(entry => `- ${entry.sandbox}: agent ${long} ${long}, model ${long}, repository ${long} — ${long}`));
});

test('an older list reader keeps its five fields and line from a populated reply', async t => {
  // The populated ReplyPeer case is also pinned in the Go execution test.
  const sandboxes = JSON.parse('[{"activity":"Turn running.","agent":"claude","cli_version":"2.1.325","model":"opus","repository":"group/project","sandbox":"studio"}]');
  const legacyFields = ['sandbox', 'agent', 'cli_version', 'model', 'repository'];
  const { path } = await channel(t, () => ({ ok: true, sandboxes }));
  const written = [];
  const handle = createPeerServer({
    key, socket: path, tools: [LIST_TOOL], write: value => written.push(value),
    list: async (socket, key) => {
      const reply = await listSandboxes(socket, key);
      assert.equal(reply.sandboxes[0].activity, 'Turn running.');
      // The previous runtime only admitted these five strings.
      reply.sandboxes = reply.sandboxes.map(entry => Object.fromEntries(legacyFields.map(field => [field, entry[field]])));
      assert.deepEqual(reply.sandboxes, [{sandbox: 'studio', agent: 'claude', cli_version: '2.1.325', model: 'opus', repository: 'group/project'}]);
      return reply;
    },
  });
  await handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'list_sandboxes', arguments: {} } });
  assert.equal(written[0].result.content[0].text, 'Sandboxes you can write to now (1):\n- studio: agent claude 2.1.325, model opus, repository group/project');
});

test('pandbox-peer shows the tools V1 gave the process', () => {
  assert.deepEqual(toolsOf({}), [PEER_TOOL], 'a pair process as before the messenger');
  assert.deepEqual(toolsOf({ PANDBOX_PEER_TOOLS: 'peer,sandboxes' }), [PEER_TOOL, LIST_TOOL, SANDBOX_TOOL]);
  assert.deepEqual(toolsOf({ PANDBOX_PEER_TOOLS: 'sandboxes' }), [LIST_TOOL, SANDBOX_TOOL]);
  assert.deepEqual(toolsOf({ PANDBOX_PEER_TOOLS: 'unknown' }), []);
  assert.match(LIST_TOOL.description, /what V1 last recorded the agent doing/);
  assert.doesNotMatch(SANDBOX_TOOL.description, /authority/);
});

test('pandbox-peer lists and sends to sandboxes over MCP', async () => {
  const written = [];
  const calls = [];
  const handle = createPeerServer({
    key, socket: '/s', tools: toolsOf({ PANDBOX_PEER_TOOLS: 'sandboxes' }), write: value => written.push(value),
    send: async () => { calls.push(['peer']); return { ok: true }; },
    list: async (socket, k) => { calls.push(['list', socket, k]); return calls.filter(call => call[0] === 'list').length === 1
      ? { ok: true, sandboxes: [{ sandbox: 'studio', agent: 'claude', cli_version: '2.1.325', model: 'claude-opus-5-5', repository: 'example/project' }, { sandbox: 'forge', agent: 'codex', cli_version: '', model: '', repository: '' }] }
      : calls.filter(call => call[0] === 'list').length === 2 ? { ok: false, code: 'store_unavailable', message: 'try again later' }
      : { ok: false, code: 'timeout', message: 'V1 did not answer in time; the message status is unknown, do not resend it.' }; },
    sendSandbox: async (socket, k, sandbox, text) => {
      calls.push(['send', socket, k, sandbox, text]);
      if (text === 'refuse') return { ok: false, code: 'unknown_sandbox', message: 'no such sandbox' };
      if (text === 'lost') return { ok: false, code: 'unconfirmed', message: 'it may arrive' };
      if (text === 'late') return { ok: false, code: 'timeout', message: 'V1 did not answer in time; the message status is unknown, do not resend it.' };
      if (text === 'cut') return { ok: false, code: 'peer_unavailable', message: 'The pair channel closed before V1 answered.', unanswered: true };
      if (text === 'garbled') return { ok: false, code: 'invalid_reply', message: 'V1 returned an invalid reply.' };
      if (text === 'ended') return { ok: false, code: 'peer_unavailable', message: 'The agent process has ended.' };
      return { ok: true, message_id: 'out-9' };
    },
  });
  const call = (id, name, args) => handle({ jsonrpc: '2.0', id, method: 'tools/call', params: { name, arguments: args } });
  await handle({ jsonrpc: '2.0', id: 1, method: 'tools/list' });
  await call(2, 'list_sandboxes', {});
  await call(3, 'list_sandboxes', {});
  await call(4, 'send_to_sandbox', { sandbox: ' io ', text: 'hello' });
  await call(5, 'send_to_sandbox', { sandbox: 'io', text: 'refuse' });
  await call(6, 'send_to_sandbox', { sandbox: 'io', text: 'lost' });
  await call(7, 'send_to_sandbox', { sandbox: '', text: 'x' });
  await call(8, 'send_to_sandbox', { sandbox: 'io', text: ' ' });
  await call(9, 'send_to_peer', { text: 'no partner here' });
  await call(10, 'list_sandboxes', {});
  for (const [index, body] of ['late', 'cut', 'garbled', 'ended'].entries()) await call(11 + index, 'send_to_sandbox', { sandbox: 'io', text: body });
  assert.deepEqual(written[0].result.tools, [LIST_TOOL, SANDBOX_TOOL]);
  assert.equal(written[1].result.isError, false);
  assert.equal(written[1].result.content[0].text, 'Sandboxes you can write to now (2):\n- studio: agent claude 2.1.325, model claude-opus-5-5, repository example/project\n- forge: agent codex, model unknown, repository none');
  assert.equal(written[2].result.isError, true, 'a list that could not be read is never an empty list');
  assert.match(written[2].result.content[0].text, /list_sandboxes refused \(store_unavailable\): try again later/);
  assert.equal(written[3].result.isError, false);
  assert.match(written[3].result.content[0].text, /Admitted by V1 into the inbox of sandbox io as message out-9\. This is not a delivery/);
  assert.match(written[4].result.content[0].text, /send_to_sandbox refused \(unknown_sandbox\): no such sandbox/);
  assert.equal(written[5].result.isError, true);
  assert.equal(written[5].result.content[0].text, 'send_to_sandbox is unconfirmed: it may arrive');
  assert.doesNotMatch(written[5].result.content[0].text, /refused/, 'an unconfirmed send is never reported as refused');
  assert.equal(written[6].result.isError, true);
  assert.equal(written[7].result.isError, true);
  assert.equal(written[8].error.code, -32602, 'a tool V1 did not give is unknown');
  // A request without an answer of V1 is never a refusal: the message may
  // have been admitted, the list may be read again.
  assert.equal(written[9].result.isError, true);
  assert.equal(written[9].result.content[0].text, 'list_sandboxes got no answer (timeout): the sandboxes could not be read now. Call it again.');
  for (const [index, code] of ['timeout', 'peer_unavailable', 'invalid_reply'].entries()) {
    const answer = written[10 + index].result;
    assert.equal(answer.isError, true);
    assert.equal(answer.content[0].text, `send_to_sandbox is unconfirmed (${code}): V1 did not answer, so the message may have been admitted into the inbox of sandbox io or not. Do not send it again unless a duplicate is acceptable.`);
    assert.doesNotMatch(answer.content[0].text, /refused/);
  }
  // The runtime's own "it was not sent" stays a refusal.
  assert.equal(written[13].result.content[0].text, 'send_to_sandbox refused (peer_unavailable): The agent process has ended.');
  assert.deepEqual(calls, [['list', '/s', key], ['list', '/s', key], ['send', '/s', key, 'io', 'hello'], ['send', '/s', key, 'io', 'refuse'], ['send', '/s', key, 'io', 'lost'],
    ['list', '/s', key], ['send', '/s', key, 'io', 'late'], ['send', '/s', key, 'io', 'cut'], ['send', '/s', key, 'io', 'garbled'], ['send', '/s', key, 'io', 'ended']]);
});

test('a pair process cannot call the messenger tools it was not given', async () => {
  const written = [];
  let sent = 0;
  const handle = createPeerServer({ key, socket: '/s', write: value => written.push(value), sendSandbox: async () => { sent++; return { ok: true }; }, list: async () => { sent++; return { ok: true, sandboxes: [] }; } });
  await handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'send_to_sandbox', arguments: { sandbox: 'io', text: 'x' } } });
  await handle({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'list_sandboxes', arguments: {} } });
  assert.deepEqual(written.map(reply => reply.error?.code), [-32602, -32602]);
  assert.equal(sent, 0);
});


test('the independent chat_files MCP group sends only a path through the authenticated channel', async t => {
  const seen = [];
  const { path } = await channel(t, request => {
    seen.push(request);
    return { ok: true, message_id: 'export-1', ...(request.path === 'repo/web.png' ? { message: 'Web only.' } : {}) };
  });
  const tools = toolsOf({ PANDBOX_PEER_TOOLS: 'chat_files' });
  assert.deepEqual(tools, [CHAT_FILE_TOOL]);
  assert.match(CHAT_FILE_TOOL.description, /HTML page as one file .* nothing from the internet\./);
  assert.deepEqual(CHAT_FILE_TOOL.inputSchema.required, ['path']);
  assert.equal(CHAT_FILE_TOOL.inputSchema.additionalProperties, false);
  const replies = [];
  const handle = createPeerServer({ key, socket: path, tools, write: value => replies.push(value) });
  const call = args => handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: CHAT_FILE_TOOL.name, arguments: args } });
  await call({ path: 'repo/test results.txt' });
  assert.deepEqual(seen, [{ kind: 'chat.file.request', path: 'repo/test results.txt' }]);
  assert.equal(replies.pop().result.content[0].text, 'Accepted by V1 for delivery as export export-1.');
  await call({ path: 'repo/web.png' });
  assert.equal(replies.pop().result.content[0].text, 'Accepted by V1 for delivery as export export-1. Web only.');
  for (const args of [{ path: 'repo/file', session_id: 'other' }, { path: '../file' }, { path: 'repo//file' }, { path: '/workspace/file' }, { path: 9 }]) {
    await call(args);
    assert.equal(replies.pop().result.isError, true);
  }
  const rejected = await raw(path, { key, type: 'chat.file.request', path: 'repo/file', channel_id: 'other' });
  assert.equal(rejected.code, 'invalid_request');
  assert.equal((await sendFileToChat(path, 'b'.repeat(32), 'repo/file')).code, 'stale_process');
  assert.equal(seen.length, 2);
});

const QUESTION_TOOLS = [
  { name: 'ask_user', description: 'Ask.', inputSchema: { type: 'object', properties: { any: { type: 'string' } }, required: ['any'] } },
  { name: 'close_question', description: 'Close.', inputSchema: { type: 'object' } },
  { name: 'request_merge', description: 'Merge.', inputSchema: { type: 'object' } },
];

test('the question tools are shown exactly as V1 defines them', () => {
  const environment = { PANDBOX_PEER_TOOLS: '', PANDBOX_QUESTION_TOOLS: JSON.stringify(QUESTION_TOOLS) };
  assert.deepEqual(toolsOf(environment), QUESTION_TOOLS);
  assert.deepEqual(toolsOf({ ...environment, PANDBOX_PEER_TOOLS: 'chat_files' }), [CHAT_FILE_TOOL, ...QUESTION_TOOLS]);
  for (const broken of [undefined, '', '{', 'null', '{}', '[null]', '[{"name":"ask_user"}]', '[{"name":"send_to_peer","description":"x","inputSchema":{"type":"object"}}]']) {
    assert.deepEqual(questionTools({ PANDBOX_QUESTION_TOOLS: broken }), [], `${broken}`);
    assert.deepEqual(toolsOf({ PANDBOX_PEER_TOOLS: 'chat_files', PANDBOX_QUESTION_TOOLS: broken }), [CHAT_FILE_TOOL], `${broken}`);
  }
});

test('the question tools pass their arguments to V1 without reading them', async t => {
  const seen = [];
  let answer = { ok: true, message: 'Question #17 is open.' };
  const { path } = await channel(t, request => { seen.push(request); return answer; });
  const replies = [];
  const handle = createPeerServer({ key, socket: path, tools: QUESTION_TOOLS, write: value => replies.push(value) });
  const call = async (name, args) => {
    await handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name, arguments: args } });
    return replies.pop().result;
  };
  const args = { question: 'Which?', unknown: [1, { deep: null }] };
  assert.deepEqual(await call('ask_user', args), { content: [{ type: 'text', text: 'Question #17 is open.' }], isError: false });
  answer = { ok: false, code: 'invalid_question', message: 'question is required.' };
  assert.deepEqual(await call('ask_user', undefined), { content: [{ type: 'text', text: 'ask_user refused (invalid_question): question is required.' }], isError: true });
  answer = { ok: true, message: 'Question #17 is closed.' };
  assert.equal((await call('close_question', { id: 17 })).isError, false);
  assert.equal((await call('request_merge', { url: 'link' })).isError, false);
  assert.deepEqual(seen, [{ kind: 'user.question.ask', arguments: args }, { kind: 'user.question.ask', arguments: {} }, { kind: 'user.question.close', arguments: { id: 17 } },
    { kind: 'user.merge.request', arguments: { url: 'link' } }]);
  assert.equal((await call('ask_user', ['x'])).isError, true);
  assert.equal((await sendUserQuestion(path, 'b'.repeat(32), 'user.question.ask', {})).code, 'stale_process');
  for (const request of [{ type: 'user.question.ask' }, { type: 'user.question.ask', arguments: [] }, { type: 'user.question.ask', arguments: {}, text: 'x' }]) {
    assert.equal((await raw(path, { key, ...request })).code, 'invalid_request');
  }
  assert.equal(seen.length, 4);
});

test('an unanswered question call does not invite a duplicate', async () => {
  const replies = [];
  const handle = createPeerServer({ key, socket: '/s', tools: QUESTION_TOOLS, write: value => replies.push(value), sendQuestion: async () => ({ ok: false, code: 'timeout' }) });
  await handle({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'ask_user', arguments: {} } });
  assert.match(replies[0].result.content[0].text, /unconfirmed \(timeout\).*Do not repeat it/);
  assert.equal(replies[0].result.isError, true);
});
