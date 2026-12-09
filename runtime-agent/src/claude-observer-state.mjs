import { isAbsolute, resolve } from 'node:path';

export function reduceClaudeEvent(previous, event, home = '/home/sandbox') {
  if (event.agent_id || !/^[a-f0-9-]{32,40}$/i.test(event.session_id ?? '')) return previous;
  const start = event.hook_event_name === 'SessionStart';
  if (!start && previous.binding !== event.session_id) return previous;
  const next = { ...previous, kind: 'claude', binding: event.session_id,
    binding_state: 'bound', observer_state: 'available',
    revision: (previous.revision ?? 0) + 1, observed_at: new Date().toISOString() };
  if (start) resetSessionMetadata(next);
  applyMetadata(next, event, home);
  applyActivity(next, event);
  return next;
}

function resetSessionMetadata(next) {
  Object.assign(next, { status_reason_code: '', activity: 'idle', pending_input_count: 0,
    model: '', effort: '', model_state: 'unavailable', effort_state: 'unavailable', transcript_path: '' });
}

function applyMetadata(next, event, home) {
  if (typeof event.model === 'string' && event.model.length <= 128) {
    next.model = event.model;
    next.model_state = 'known';
  }
  if (typeof event.effort === 'string' && event.effort.length <= 64) {
    next.effort = event.effort;
    next.effort_state = 'known';
  }
  if (validTranscript(event, home)) next.transcript_path = event.transcript_path;
}

function validTranscript(event, home) {
  const path = event.transcript_path;
  return typeof path === 'string' && isAbsolute(path) && resolve(path) === path &&
    path.startsWith(home + '/.claude/projects/') && path.endsWith('/' + event.session_id + '.jsonl');
}

const workingEvents = new Set(['UserPromptSubmit', 'PostToolUse', 'PostToolUseFailure', 'ElicitationResult', 'PermissionDenied']);
const activities = {
  // Another Stop hook may continue the turn. Do not publish a false idle.
  Stop: { activity: 'unknown', pending_input_count: 0, status_reason_code: 'turn_completion_pending' },
  StopFailure: { activity: 'idle', pending_input_count: 0, status_reason_code: 'provider_error' },
  SessionEnd: { activity: 'unknown', observer_state: 'degraded', pending_input_count: 0 },
};
const notifications = {
  permission_prompt: { activity: 'needs_input', pending_input_count: 1 },
  elicitation_dialog: { activity: 'needs_input', pending_input_count: 1 },
  idle_prompt: { activity: 'idle', pending_input_count: 0 },
};

function applyActivity(next, event) {
  if (workingEvents.has(event.hook_event_name)) {
    Object.assign(next, { activity: 'working', pending_input_count: 0, status_reason_code: '' });
    return;
  }
  const change = event.hook_event_name === 'Notification' ? notifications[event.notification_type] : activities[event.hook_event_name];
  if (change) Object.assign(next, change);
  if (event.hook_event_name === 'StopFailure') next.auth_error = event.error === 'authentication_failed' ? 'authentication_failed' : '';
}
