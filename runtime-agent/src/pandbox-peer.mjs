// pandbox-peer: the MCP stdio server that gives each pair agent one tool,
// send_to_peer(text). The primary of a sandbox with the messenger gets two
// more tools: list_sandboxes and send_to_sandbox. The question tools come
// from V1 with their descriptions and fields. It never talks to
// another agent directly: it hands the request to runtime-agent over this
// process generation's pair channel, and V1 decides, labels, limits and
// delivers. Which tools it shows is V1's choice (PANDBOX_PEER_TOOLS), and
// not the check: V1 checks the sending process and its role itself.
import { createInterface } from 'node:readline';
import { listSandboxes, peerSocketPath, sendFileToChat, sendPeerMessage, sendToSandbox, sendUserQuestion, USER_MERGE_REQUEST, USER_QUESTION_ASK, USER_QUESTION_CLOSE, validChatFilePath } from './peer-channel.mjs';

export const PEER_TOOL = Object.freeze({
  name: 'send_to_peer',
  description: 'Send a message to your pair partner (the other agent working on this task). ' +
    'Delivery is asynchronous: do not wait or poll for a reply, it arrives on its own as a labeled message. ' +
    'Returns whether V1 accepted the message, or the reason it was refused.',
  inputSchema: {
    type: 'object',
    properties: { text: { type: 'string', description: 'The full message for your partner.' } },
    required: ['text'],
    additionalProperties: false,
  },
});

export const LIST_TOOL = Object.freeze({
  name: 'list_sandboxes',
  description: 'List the other Pandbox sandboxes of the same owner whose agent you can write to now: the one-word name ' +
    '(the address for send_to_sandbox), the agent and its CLI version, the model, the repository, and what V1 last recorded the agent doing. ' +
    'It is a snapshot: a later send is checked again.',
  inputSchema: { type: 'object', properties: {}, additionalProperties: false },
});

export const SANDBOX_TOOL = Object.freeze({
  name: 'send_to_sandbox',
  description: 'Send a message to the agent of another Pandbox sandbox, addressed by its one-word name (see list_sandboxes). ' +
    'Success means V1 admitted the message into that agent\'s inbox; it is not a delivery and not an answer. ' +
    'Do not wait or poll for a reply: it arrives on its own as a labeled message.',
  inputSchema: {
    type: 'object',
    properties: {
      sandbox: { type: 'string', description: 'The one-word name of the destination sandbox.' },
      text: { type: 'string', description: 'The full message for the other agent.' },
    },
    required: ['sandbox', 'text'],
    additionalProperties: false,
  },
});

export const CHAT_FILE_TOOL = Object.freeze({
  name: 'send_file_to_chat',
  description: 'Give the user a workspace file. It appears in the web conversation and is queued as an attachment for the connected chat, if there is one. ' +
    'Use this when the user asks you to send or show a file. Send an HTML page as one file with its styles, scripts, images, fonts and data inside, loading nothing from the internet. ' +
    'An accepted request does not confirm delivery to the chat.',
  inputSchema: {
    type: 'object',
    properties: { path: { type: 'string', description: 'A file path relative to /workspace, for example repo/report.pdf.' } },
    required: ['path'],
    additionalProperties: false,
  },
});

const QUESTION_REQUESTS = new Map([['ask_user', USER_QUESTION_ASK], ['close_question', USER_QUESTION_CLOSE], ['request_merge', USER_MERGE_REQUEST]]);

// PANDBOX_QUESTION_TOOLS holds the question tools as V1 defines them, so
// their fields can change without a new sandbox image. Anything unreadable
// gives no question tools and leaves the others as they are.
export function questionTools(environment) {
  let tools;
  try { tools = JSON.parse(environment.PANDBOX_QUESTION_TOOLS ?? '[]'); } catch { return []; }
  const valid = tool => QUESTION_REQUESTS.has(tool?.name) && typeof tool.description === 'string' && tool.inputSchema?.type === 'object';
  return Array.isArray(tools) && tools.every(valid) ? tools : [];
}

// PANDBOX_PEER_TOOLS names the tool groups V1 gave this process: `peer`
// (send_to_peer), `sandboxes` (the messenger's two), and `chat_files`. Absent means a pair
// process as before the messenger: send_to_peer only.
export function toolsOf(environment) {
  const groups = (environment.PANDBOX_PEER_TOOLS ?? 'peer').split(',').map(group => group.trim());
  return [...(groups.includes('peer') ? [PEER_TOOL] : []), ...(groups.includes('sandboxes') ? [LIST_TOOL, SANDBOX_TOOL] : []),
    ...(groups.includes('chat_files') ? [CHAT_FILE_TOOL] : []), ...questionTools(environment)];
}

// sandboxLines renders the bounded list V1 answered, one sandbox per line.
function sandboxLines(sandboxes) {
  if (sandboxes.length === 0) return 'No other sandbox can be written to now.';
  const lines = sandboxes.map(entry => {
    const version = entry.cli_version ? ` ${entry.cli_version}` : '';
    const activity = entry.activity ? ` — ${entry.activity}` : '';
    return `- ${entry.sandbox}: agent ${entry.agent}${version}, model ${entry.model || 'unknown'}, repository ${entry.repository || 'none'}${activity}`;
  });
  return `Sandboxes you can write to now (${sandboxes.length}):\n${lines.join('\n')}`;
}

const SUPPORTED_PROTOCOLS = ['2025-06-18', '2025-03-26', '2024-11-05'];

export function createPeerServer({ key, socket, send = sendPeerMessage, list = listSandboxes, sendSandbox = sendToSandbox, sendFile = sendFileToChat, sendQuestion = sendUserQuestion, tools = [PEER_TOOL], write }) {
  const result = (id, value) => write({ jsonrpc: '2.0', id, result: value });
  const failure = (id, code, message) => write({ jsonrpc: '2.0', id, error: { code, message } });
  const text = (value, isError = false) => ({ content: [{ type: 'text', text: value }], isError });
  const refused = (name, reply) => text(`${name} refused (${reply?.code ?? 'unknown'}): ${reply?.message ?? 'no reason given'}`, true);
  // unanswered: a request that was sent and got no answer of V1 (the
  // runtime's timeout, a reply that cannot be read, a channel that closed
  // after the request was written). It is not a refusal: V1 may still act
  // on it until the request's deadline.
  const unanswered = reply => reply?.code === 'timeout' || reply?.code === 'invalid_reply' || reply?.unanswered === true;
  return async function handle(message) {
    if (!message || typeof message !== 'object' || message.jsonrpc !== '2.0') return;
    const { id, method, params } = message;
    if (id === undefined || id === null) return; // notifications need no answer
    if (method === 'initialize') {
      const requested = params?.protocolVersion;
      return result(id, {
        protocolVersion: SUPPORTED_PROTOCOLS.includes(requested) ? requested : SUPPORTED_PROTOCOLS[0],
        capabilities: { tools: {} },
        serverInfo: { name: 'pandbox-peer', version: '1' },
      });
    }
    if (method === 'ping') return result(id, {});
    if (method === 'tools/list') return result(id, { tools });
    if (method === 'tools/call') {
      if (!tools.some(tool => tool.name === params?.name)) return failure(id, -32602, `Unknown tool: ${params?.name}`);
      if (params.name === LIST_TOOL.name) {
        if (!key || !socket) return result(id, text('list_sandboxes refused: this agent has no Pandbox channel.', true));
        const reply = await list(socket, key);
        if (reply?.ok && Array.isArray(reply.sandboxes)) return result(id, text(sandboxLines(reply.sandboxes)));
        if (unanswered(reply)) return result(id, text(`list_sandboxes got no answer (${reply.code}): the sandboxes could not be read now. Call it again.`, true));
        return result(id, refused(LIST_TOOL.name, reply));
      }
      if (params.name === SANDBOX_TOOL.name) {
        const { sandbox, text: message } = params?.arguments ?? {};
        if (typeof sandbox !== 'string' || sandbox.trim() === '') return result(id, text('send_to_sandbox refused: sandbox must be the one-word name of a sandbox.', true));
        if (typeof message !== 'string' || message.trim() === '') return result(id, text('send_to_sandbox refused: text must be a non-empty string.', true));
        if (!key || !socket) return result(id, text('send_to_sandbox refused: this agent has no Pandbox channel.', true));
        const reply = await sendSandbox(socket, key, sandbox.trim(), message);
        if (reply?.ok) return result(id, text(`Admitted by V1 into the inbox of sandbox ${sandbox.trim()}${reply.message_id ? ` as message ${reply.message_id}` : ''}. This is not a delivery and not an answer: do not wait or poll, a reply arrives on its own.`));
        if (reply?.code === 'unconfirmed') return result(id, text(`send_to_sandbox is unconfirmed: ${reply.message ?? 'V1 could not confirm the admission.'}`, true));
        if (unanswered(reply)) return result(id, text(`send_to_sandbox is unconfirmed (${reply.code}): V1 did not answer, so the message may have been admitted into the inbox of sandbox ${sandbox.trim()} or not. Do not send it again unless a duplicate is acceptable.`, true));
        return result(id, refused(SANDBOX_TOOL.name, reply));
      }
      if (params.name === CHAT_FILE_TOOL.name) {
        const args = params.arguments;
        if (!args || typeof args !== 'object' || Array.isArray(args) || Object.keys(args).length !== 1 || !validChatFilePath(args.path)) {
          return result(id, text('send_file_to_chat refused: supply only a file path relative to /workspace.', true));
        }
        if (!key || !socket) return result(id, text('send_file_to_chat refused: this agent has no Pandbox channel.', true));
        const reply = await sendFile(socket, key, args.path);
        if (reply?.ok) return result(id, text(`Accepted by V1 for delivery${reply.message_id ? ` as export ${reply.message_id}` : ''}.${reply.message ? ` ${reply.message}` : ''}`));
        if (unanswered(reply) || reply?.code === 'unconfirmed') {
          return result(id, text('send_file_to_chat is unconfirmed. Do not send the file again unless a duplicate is acceptable.', true));
        }
        return result(id, refused(CHAT_FILE_TOOL.name, reply));
      }
      if (QUESTION_REQUESTS.has(params.name)) {
        const args = params.arguments ?? {};
        if (typeof args !== 'object' || Array.isArray(args)) return result(id, text(`${params.name} refused: the arguments must be an object.`, true));
        if (!key || !socket) return result(id, text(`${params.name} refused: this agent has no Pandbox channel.`, true));
        const reply = await sendQuestion(socket, key, QUESTION_REQUESTS.get(params.name), args);
        if (reply?.ok) return result(id, text(reply.message ?? 'Accepted by V1.'));
        if (unanswered(reply)) return result(id, text(`${params.name} is unconfirmed (${reply.code}): V1 did not answer, so the request may have been applied. Do not repeat it unless a duplicate is acceptable.`, true));
        return result(id, refused(params.name, reply));
      }
      const body = params?.arguments?.text;
      if (typeof body !== 'string' || body.trim() === '') return result(id, text('send_to_peer refused: text must be a non-empty string.', true));
      if (!key || !socket) return result(id, text('send_to_peer refused: this agent is not running in a Pandbox pair.', true));
      const reply = await send(socket, key, body);
      if (reply?.ok) return result(id, text(`Accepted by V1${reply.message_id ? ` as message ${reply.message_id}` : ''}. Do not wait for a reply; it will arrive on its own.`));
      return result(id, text(`send_to_peer refused (${reply?.code ?? 'unknown'}): ${reply?.message ?? 'no reason given'}`, true));
    }
    return failure(id, -32601, `Method not found: ${method}`);
  };
}

// The server lives as long as its agent, so it keeps only requests that are
// still running and waits for those at end of input.
export function inFlightRequests() {
  const running = new Set();
  return {
    add(request) {
      const settled = request.catch(() => {}).finally(() => running.delete(settled));
      running.add(settled);
    },
    get size() { return running.size; },
    drain: () => Promise.all(running),
  };
}

export async function main(environment = process.env, input = process.stdin, output = process.stdout, requests = inFlightRequests()) {
  const key = environment.PANDBOX_PEER_KEY ?? '';
  let socket = environment.PANDBOX_PEER_SOCKET ?? '';
  if (!socket && key) { try { socket = peerSocketPath(key); } catch { socket = ''; } }
  const handle = createPeerServer({ key, socket, tools: toolsOf(environment), write: value => output.write(JSON.stringify(value) + '\n') });
  const lines = createInterface({ input, crlfDelay: Infinity });
  for await (const line of lines) {
    if (!line.trim()) continue;
    let message;
    try { message = JSON.parse(line); } catch { output.write(JSON.stringify({ jsonrpc: '2.0', id: null, error: { code: -32700, message: 'Parse error' } }) + '\n'); continue; }
    requests.add(handle(message));
  }
  await requests.drain();
}

if (import.meta.url === `file://${process.argv[1]}`) {
  main().catch(() => { process.exitCode = 1; });
}
