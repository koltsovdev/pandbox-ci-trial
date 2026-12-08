// Pending execution boundaries, one normalization for every provider source
// (Codex provider trace, Claude stream-json, Codex app-server items). Each
// pending operation keeps its own start time: a repeated or replayed start of
// an operation already pending keeps the original time, completing one
// operation leaves the others and their times untouched. The entries live on
// the execution record, so they persist and survive a runtime restart with it.
const MAX_PENDING_PER_BOUNDARY = 256;
const MAX_REPORTED_OPERATIONS = 16;
// Reporting priority: a nested tool inside a code cell is the narrower wait.
export const BOUNDARIES = ['provider_tool_pending', 'provider_model_request_pending', 'provider_outer_cell_pending'];
export const UNOBSERVABLE = 'provider_boundary_unobservable';

const entries = execution => execution.diagnostic_boundaries ??= [];

export function startBoundary(execution, boundary, id, startedAt) {
  const pending = entries(execution);
  if (!id || pending.some(entry => entry.boundary === boundary && entry.id === id)) return;
  if (pending.filter(entry => entry.boundary === boundary).length >= MAX_PENDING_PER_BOUNDARY) return;
  pending.push({ boundary, id, started_at: startedAt });
  project(execution);
}

export function endBoundary(execution, boundary, id) {
  const pending = entries(execution);
  const index = pending.findIndex(entry => entry.boundary === boundary && entry.id === id);
  if (index < 0) return;
  pending.splice(index, 1);
  project(execution);
}

export function clearBoundary(execution, boundary) {
  execution.diagnostic_boundaries = entries(execution).filter(entry => entry.boundary !== boundary);
  project(execution);
}

export const toolPending = execution => (execution.diagnostic_boundaries ?? []).some(entry => entry.boundary === BOUNDARIES[0]);

// project publishes the narrowest pending boundary, the start of its oldest
// operation and a bounded list of pending operations. Identities stay
// internal; only boundary kinds and start times are published.
function project(execution) {
  const observation = execution.diagnostic_observation;
  const pending = [...entries(execution)].sort((a, b) => Date.parse(a.started_at) - Date.parse(b.started_at));
  const boundary = BOUNDARIES.find(kind => pending.some(entry => entry.boundary === kind));
  observation.pending_boundary = boundary ?? UNOBSERVABLE;
  const since = pending.find(entry => entry.boundary === boundary)?.started_at;
  if (since) observation.pending_since = since; else delete observation.pending_since;
  if (pending.length) observation.pending_operations = pending.slice(0, MAX_REPORTED_OPERATIONS).map(({ boundary, started_at }) => ({ boundary, started_at }));
  else delete observation.pending_operations;
}

// Claude stream-json rows carry no timestamps; the receipt time is the start.
// Model request boundaries are not reported by Claude and are not guessed.
const CLAUDE_ROWS = new Set(['system', 'assistant', 'user', 'result', 'stream_event']);
const blocks = row => Array.isArray(row?.message?.content) ? row.message.content : [];
export function observeClaudeRow(execution, row, at) {
  if (!row || typeof row !== 'object' || !CLAUDE_ROWS.has(row.type)) return false;
  if (row.type === 'assistant') for (const block of blocks(row)) if (block?.type === 'tool_use') startBoundary(execution, BOUNDARIES[0], block.id, at);
  if (row.type === 'user') for (const block of blocks(row)) if (block?.type === 'tool_result') endBoundary(execution, BOUNDARIES[0], block.tool_use_id);
  if (row.type === 'result') clearBoundary(execution, BOUNDARIES[0]);
  return true;
}

// A live Codex app-server process reports tool-like items; a completed turn
// ends every tool it started.
const CODEX_TOOL_ITEMS = new Set(['commandExecution', 'mcpToolCall', 'dynamicToolCall', 'fileChange', 'webSearch']);
export function observeCodexAppServerRow(execution, row, at) {
  const item = row?.params?.item;
  if (row?.method === 'turn/completed') clearBoundary(execution, BOUNDARIES[0]);
  if (!CODEX_TOOL_ITEMS.has(item?.type)) return;
  if (row.method === 'item/started') startBoundary(execution, BOUNDARIES[0], item.id, at);
  if (row.method === 'item/completed') endBoundary(execution, BOUNDARIES[0], item.id);
}
