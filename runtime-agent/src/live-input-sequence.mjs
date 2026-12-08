// Sequenced live input (execution.input_once): each sequence of one live
// execution is resolved once, in request order, against a constant-size
// record of the highest sequence resolved so far.
//
// - A new, higher sequence is not_attempted when stdin takes no input now
//   (refusal), else attempted: the caller writes it, and a write that began
//   may have reached the payload even when it then fails.
// - The highest sequence answers its stored result again (replayed: this
//   request writes nothing), also after stdin closed or drained since: a
//   refused sequence stays refused, so a delayed copy of it is never
//   written; a different payload is a conflict.
// - A lower sequence is superseded and never written.

export function newInputSequence() {
  return { seq: 0, digest: '', result: '', reason: '' };
}

// resolveInputSequence decides one request and updates record. It returns
// {state, reason} with write: true when the caller must write now, or
// {conflict: true}.
export function resolveInputSequence(record, seq, digest, refusal) {
  if (seq < record.seq) return { state: 'superseded', reason: '' };
  if (seq === record.seq) {
    if (digest !== record.digest) return { conflict: true };
    return { state: record.result, reason: record.reason, replayed: true };
  }
  if (refusal) {
    Object.assign(record, { seq, digest, result: 'not_attempted', reason: refusal });
    return { state: 'not_attempted', reason: refusal };
  }
  Object.assign(record, { seq, digest, result: 'attempted', reason: '' });
  return { state: 'attempted', reason: '', write: true };
}
