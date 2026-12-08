import { readdir } from 'node:fs/promises';
import { join } from 'node:path';
import { eventTime, historyReport, inspectNativeText, readTranscript } from './native_jsonl.mjs';

const threadID = /^[a-f0-9-]{32,40}$/i;

function codexAdapter(bound) {
  return {
    identity(row) {
      if (row.type !== 'session_meta') return;
      const meta = row.payload;
      if (!threadID.test(meta?.id ?? '') || (bound.length && !bound.includes(meta.id))) return { rejected: true };
      if (meta.source === 'exec' || (bound.length && ['cli', 'vscode'].includes(meta.source))) {
        return { thread: meta.id, source: meta.source };
      }
      return { rejected: true };
    },
    event(row) {
      if (row.type !== 'event_msg' || !row.payload) return;
      const e = row.payload;
      if (bound.length && e.thread_id && !bound.includes(e.thread_id)) return;
      const turn = e.turn_id, time = eventTime(row.timestamp);
      if (e.type === 'task_started') return { kind: 'start', id: turn, turn, time };
      if (e.type === 'task_complete' || e.type === 'turn_aborted') {
        return { kind: e.type === 'task_complete' && !e.error ? 'complete' : 'abort', id: turn, turn, time };
      }
      if (['user_message', 'agent_message'].includes(e.type) && typeof e.message === 'string') {
        const user = e.type === 'user_message';
        return {kind: user ? 'input' : 'message', role: user ? 'User' : 'Assistant',
          text: e.message, turn, time, legacy: true};
      }
      if (['exec_command_begin', 'exec_command_end', 'mcp_tool_call_begin', 'mcp_tool_call_end',
          'patch_apply_begin', 'patch_apply_end'].includes(e.type) ||
          (['item_started', 'item_completed'].includes(e.type) &&
            ['CommandExecution', 'FileChange', 'McpToolCall', 'DynamicToolCall'].includes(e.item?.type))) {
        return {kind: 'activity', turn, time};
      }
      const item = e.type === 'item_completed' ? e.item : null;
      if (!item || !['UserMessage', 'AgentMessage'].includes(item.type) || !Array.isArray(item.content)) return;
      const text = item.content.filter(c => typeof c?.text === 'string' && ['text', 'input_text', 'output_text'].includes(String(c.type).toLowerCase())).map(c => c.text).join('\n');
      const user = item.type === 'UserMessage';
      return {kind: user ? 'input' : 'message', role: user ? 'User' : 'Assistant',
        text, id: item.id, turn, time, legacy: false};
    },
  };
}

export function parseHistory(text, bound = []) {
  return inspectNativeText(text, codexAdapter(bound));
}

export async function readHistories(home, input) {
  const report = historyReport();
  const threads = (input.threads ?? []).filter(id => threadID.test(id));
  if (input.threads?.length && !threads.length) return report;
  for (const id of threads) report.inspection[id] = { matched: false, outcome: 'not_found' };
  const files = [];
  let walked = 0;
  async function walk(dir, depth) {
    if (depth > 4 || files.length >= 2048 || walked > 16384) return;
    for (const entry of await readdir(dir, { withFileTypes: true }).catch(() => [])) {
      if (++walked > 16384 || files.length >= 2048) break;
      const path = join(dir, entry.name);
      if (entry.isDirectory()) await walk(path, depth + 1);
      else if (entry.isFile() && entry.name.endsWith('.jsonl')) {
        const id = threads.find(id => entry.name.endsWith(id + '.jsonl'));
        if (id || !threads.length) files.push({ path, id });
      }
    }
  }
  await walk(join(home, 'sessions'), 0);
  // Reverse lexical rollout paths start with the newest dates.
  const seen = new Set();
  for (const { path, id } of files.sort((a, b) => b.path.localeCompare(a.path)).slice(0, 128)) {
    if (seen.has(id)) continue;
    const {source, ...status} = await readTranscript(path, codexAdapter(id ? [id] : []), report.metrics, input.checkpoints?.[id]);
    if (id) report.inspection[id] = status;
    if (id && status.matched && status.outcome !== 'file_rejected') seen.add(id);
    if (!source) continue;
    report.sources.push(source);
    if (!id) break;
  }
  return report;
}

if (process.argv[1] === 'pandbox-recap') {
  const input = JSON.parse(Buffer.from(process.argv[2], 'base64').toString());
  console.log(JSON.stringify(await readHistories(process.env.CODEX_HOME || '/home/sandbox/.codex', input)));
}
