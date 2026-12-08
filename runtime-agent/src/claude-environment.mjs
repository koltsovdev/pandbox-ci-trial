import {contextWindowHint} from './claude-context.mjs';

export function trustedClaudeEnvironment(message, socket, {logger, recordAudit}) {
  if (!socket) return {};
  const environment = {PANDBOX_CLAUDE_CONTEXT_SOCKET: socket};
  const hint = contextWindowHint(message.claude_window, () => {
    logger?.warn?.('Invalid Claude context window hint ignored', {execution_id: message.execution_id});
    void recordAudit('claude_context_unavailable', {resource_type: 'execution', resource_id: message.execution_id,
      reason: 'invalid_window_hint', outcome: 'unavailable'}).catch(() => {});
  });
  if (hint) environment.PANDBOX_CLAUDE_CONTEXT_WINDOW = JSON.stringify(hint);
  return environment;
}
