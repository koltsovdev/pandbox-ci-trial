import { readdir } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { eventTime, historyReport, inspectNativeText, readTranscript } from './native_jsonl.mjs';

function claudeAdapter(id) {
  const rootRow = row => row.sessionId === id && !row.isSidechain;
  return {
    identity(row) {
      if (rootRow(row)) return { thread: 'claude:' + id };
    },
    event(row) {
      if (!rootRow(row) || row.isMeta || row.isCompactSummary || row.isSynthetic ||
          !['user', 'assistant'].includes(row.type) || row.message?.role !== row.type) return;
      const user = row.type === 'user', msg = row.message;
      const content = typeof msg.content === 'string' ? [{ type: 'text', text: msg.content }] : msg.content;
      if (!Array.isArray(content)) return;
      const text = content.filter(c => c?.type === 'text' && typeof c.text === 'string').map(c => c.text).join('\n');
      const time = eventTime(row.timestamp);
      const tool = content.some(c => ['tool_result', 'tool_use'].includes(c?.type));
      if (!text.trim()) {
        if (tool) return { kind: 'activity', id: row.uuid, time };
        return;
      }
      const completed = !user && !tool && ['end_turn', 'stop_sequence'].includes(msg.stop_reason);
      return { kind: user ? 'input' : completed ? 'complete' : 'message',
        role: user ? 'User' : 'Assistant', text, id: row.uuid, completionID: msg.id, time };
    },
  };
}

export function parseClaudeHistory(text, id) {
  return inspectNativeText(text, claudeAdapter(id));
}

export async function readClaudeHistories(home, input) {
  const report = historyReport();
  const threads = new Set(input.threads.filter(id => /^claude:[a-f0-9-]{32,40}$/i.test(id)));
  const root = join(home, '.claude/projects');
  async function read(path, thread) {
    const id = thread.slice(7);
    if (resolve(path) !== path || !path.startsWith(root + '/') || !path.endsWith('/' + id + '.jsonl')) {
      report.inspection[thread] = { matched: false, outcome: 'file_rejected' };
      return;
    }
    const {source, ...status} = await readTranscript(path, claudeAdapter(id), report.metrics, input.checkpoints?.[thread]);
    if (status.matched || !report.inspection[thread]) report.inspection[thread] = status;
    if (source) report.sources.push(source);
    if (source || status.matched) threads.delete(thread);
  }
  for (const thread of threads) {
    if (!input.paths?.[thread]) continue;
    await read(input.paths[thread], thread);
    threads.delete(thread);
  }
  if (!threads.size) return report;
  const dirs = await readdir(root, { withFileTypes: true }).catch(() => []);
  for (const dir of dirs.slice(0, 256)) {
    if (!dir.isDirectory() || !threads.size) continue;
    for (const thread of threads) await read(join(root, dir.name, thread.slice(7) + '.jsonl'), thread);
  }
  for (const thread of threads) report.inspection[thread] ??= {matched: false, outcome: 'not_found'};
  return report;
}

if (process.argv[1] === 'pandbox-recap') {
  const input = JSON.parse(Buffer.from(process.argv[2], 'base64').toString());
  console.log(JSON.stringify(await readClaudeHistories(process.env.HOME || '/home/sandbox', input)));
}
