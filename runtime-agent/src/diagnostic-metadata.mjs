// The audit journal carries identifiers, never arbitrary protocol values.
// Sanitizing before persistence also bounds retention and reconnect frames.
export function diagnosticMetadata(value) {
  if (!value || typeof value !== 'object') return undefined;
  const result = {};
  for (const key of ['activity', 'observer_state', 'binding_state', 'model_state', 'effort_state', 'status_reason_code', 'model', 'effort', 'binding']) {
    const item = value[key];
    result[key] = typeof item === 'string' && item.length <= 128 && /^[A-Za-z0-9_.:@/-]+$/.test(item) ? item : '';
  }
  result.pending_input_count = Number.isSafeInteger(value.pending_input_count) && value.pending_input_count >= 0 ? value.pending_input_count : 0;
  result.revision = Number.isSafeInteger(value.revision) && value.revision >= 0 ? value.revision : 0;
  return result;
}
