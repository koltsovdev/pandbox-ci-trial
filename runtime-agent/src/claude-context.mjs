import { randomUUID } from 'node:crypto';

// The managed context policy bounds, defined once for the runtime component.
export const THRESHOLD_BOUNDS = Object.freeze({min: 100000, max: 1000000});
export const PERCENTAGE_BASES = Object.freeze(['threshold', 'window']);
export const DEFAULT_CONTEXT_SETTINGS = Object.freeze({auto_compact: true, threshold: 400000, percentage_base: 'threshold'});
const validThreshold = value => Number.isSafeInteger(value) && value >= THRESHOLD_BOUNDS.min && value <= THRESHOLD_BOUNDS.max;
export function contextSettings(raw = process.env.PANDBOX_CLAUDE_CONTEXT_SETTINGS) {
  const value = raw ? JSON.parse(raw) : {...DEFAULT_CONTEXT_SETTINGS};
  if (typeof value.auto_compact !== 'boolean' || !validThreshold(value.threshold) || !PERCENTAGE_BASES.includes(value.percentage_base)) throw Error('Invalid Claude context settings');
  return value;
}
export function headlessArguments(args, settings) {
  // Insert before the prompt delimiter; V1 owns the managed headless threshold.
  const end = args.indexOf('--');
  const options = args.slice(0, end < 0 ? args.length : end);
  const prompt = end < 0 ? [] : args.slice(end);
  const managed = [];
  for (let i = 0; i < options.length; i++) {
    if (options[i] === '--autocompact') { i++; continue; }
    if (!options[i].startsWith('--autocompact=')) managed.push(options[i]);
  }
  if (settings.auto_compact) managed.push('--autocompact', String(settings.threshold));
  return [...managed, ...prompt];
}
const tokens = value => Number.isSafeInteger(value) && value >= 0;
// Match Manager's AgentAnnotation model bound, including UTF-8 byte length.
export const MAX_CLAUDE_MODEL_BYTES = 128;
export const validClaudeModel = value => typeof value === 'string' && value.trim().length > 0 && Buffer.byteLength(value, 'utf8') <= MAX_CLAUDE_MODEL_BYTES;

export function contextWindowHint(raw, warn = () => console.warn('Claude context window warning: invalid hint ignored.')) {
  if (raw === undefined) return null;
  let value = raw;
  if (typeof raw === 'string') {
    try { value = JSON.parse(raw); }
    catch { warn(); return null; }
  }
  if (!value || !validClaudeModel(value.model) || !tokens(value.window) || value.window === 0) {
    warn();
    return null;
  }
  return {model: value.model, window: value.window};
}

function mainModel(row) {
  if (row.type === 'system' && row.subtype === 'init') return row.model;
  if (row.type === 'assistant') return row.message?.model;
  if (row.type === 'stream_event' && row.event?.type === 'message_start') return row.event.message?.model;
}

const MAX_PENDING_COMPACTS = 256;
const REQUEST_INPUT_KEYS = ['input_tokens', 'cache_creation_input_tokens', 'cache_read_input_tokens'];
function mainMessage(row) {
  if (row.type === 'assistant') return row.message;
  if (row.type === 'stream_event' && row.event?.type === 'message_start') return row.event.message;
  return null;
}
function requestInputTokens(usage) {
  if (!usage || !tokens(usage.input_tokens)) return null;
  const values = REQUEST_INPUT_KEYS.map(key => usage[key] ?? 0);
  const sum = values.reduce((a, b) => a + b, 0);
  return values.every(tokens) && tokens(sum) ? sum : null;
}
function compactEvent(metadata) {
  if (!['auto', 'manual'].includes(metadata?.trigger)) return null;
  return {type: 'compact', occurrence_id: randomUUID(), trigger: metadata.trigger,
    ...(tokens(metadata.pre_tokens) ? {before_tokens: metadata.pre_tokens} : {}),
    ...(tokens(metadata.post_tokens) ? {after_tokens: metadata.post_tokens} : {})};
}

// Only per-request input usage belongs to context occupancy. Result usage is
// cumulative, and subagent requests must never overwrite the main conversation.
export class ClaudeContext {
  constructor(settings, hint) { this.settings = settings; this.hint = contextWindowHint(hint); this.used = null; this.window = null; this.model = ''; this.last = ''; this.pendingCompacts = []; }
  applyWindowHint(row) {
    const model = mainModel(row);
    if (typeof model !== 'string') return;
    this.model = model;
    this.window = this.hint?.model === model ? this.hint.window : null;
  }
  confirmWindow(window) {
    this.window = window;
    this.hint = {model: this.model, window};
  }
  // Steps run in this order: usage, window evidence, deferred compacts, new compact, context.
  inspect(row) {
    if (!row || row.parent_tool_use_id || row.agent_id) return [];
    this.applyWindowHint(row);
    this.observeUsage(row);
    this.observeResultWindow(row);
    const events = [...this.releaseCompacts(row.type === 'result'), ...this.observeCompact(row)];
    const context = this.contextEvent();
    return context ? [...events, context] : events;
  }
  observeUsage(row) {
    const used = requestInputTokens(mainMessage(row)?.usage);
    if (used !== null) this.used = used;
  }
  observeResultWindow(row) {
    if (row.type !== 'result') return;
    // Select the main request's model, never a subagent's arbitrary window.
    const window = row.modelUsage?.[this.model]?.contextWindow;
    if (tokens(window) && window > 0) this.confirmWindow(window);
  }
  observeCompact(row) {
    if (row.type !== 'system' || row.subtype !== 'compact_boundary') return [];
    const compact = compactEvent(row.compact_metadata);
    if (!compact) return [];
    this.used = null;
    const managed = compact.trigger === 'auto' && this.settings.auto_compact;
    if (!managed || this.window) return [{...compact, threshold: managed ? this.threshold() : null}];
    // Hold a managed auto compact until window evidence can cap its threshold.
    const evicted = this.pendingCompacts.length >= MAX_PENDING_COMPACTS ? [this.pendingCompacts.shift()] : [];
    this.pendingCompacts.push({...compact, threshold: null});
    return evicted;
  }
  contextEvent() {
    if (this.used === null) return null;
    const threshold = this.settings.auto_compact ? this.threshold() : null;
    const base = this.settings.auto_compact ? this.settings.percentage_base : 'window';
    const limit = this.window ? (base === 'threshold' ? threshold : this.window) : null;
    const context = {...(validClaudeModel(this.model) ? {model: this.model} : {}), used: this.used, window: this.window, threshold, percentage_base: base, limit,
      percentage: limit ? Math.floor(this.used * 100 / limit) : null};
    const key = JSON.stringify(context);
    if (key === this.last) return null;
    this.last = key;
    return {type: 'context', context};
  }
  releaseCompacts(atResult) {
    if (this.used !== null) for (const event of this.pendingCompacts) if (event.after_tokens === undefined) event.after_tokens = this.used;
    return this.window || atResult ? this.flushCompacts() : [];
  }
  flushCompacts() {
    return this.pendingCompacts.splice(0).map(event => ({...event, threshold: this.window ? this.threshold() : null}));
  }
  threshold() { return this.window ? Math.min(this.settings.threshold, this.window) : this.settings.threshold; }
}
