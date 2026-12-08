package conversation

import "github.com/koltsovdev/pandbox/internal/execution"

// maxPeerOutcomes bounds the remembered decisions of one process generation.
// Every remembered outcome lies after the saved cursor (advanceCursor drops
// the others), so a replay can reach each one and none may be evicted: a
// request beyond the bound is refused instead (see peerRequest).
const maxPeerOutcomes = 64

// peerOutcome returns the decision already taken on a request, if any.
func (a *Participant) peerOutcome(requestID string) (execution.PeerDecision, bool) {
	for _, outcome := range a.PeerOutcomes {
		if outcome.RequestID == requestID {
			return outcome.Decision, true
		}
	}
	return execution.PeerDecision{}, false
}

// rememberPeer records a decision before its events are saved, so the save
// that publishes the decision also makes it durable.
func (a *Participant) rememberPeer(requestID string, sequence uint64, decision execution.PeerDecision) {
	a.PeerOutcomes = append(a.PeerOutcomes, PeerOutcome{RequestID: requestID, Sequence: sequence, Decision: decision})
}

// peerBacklogFull reports that the remembered decisions reached their bound:
// the cursor waits behind an unfinished stdout line and every decision is
// still reachable from it.
func (a *Participant) peerBacklogFull() bool { return len(a.PeerOutcomes) >= maxPeerOutcomes }

// advanceCursor moves the applied output cursor to a parser boundary and
// forgets the outcomes a replay from there can no longer reach.
func (a *Participant) advanceCursor(sequence uint64) {
	a.Cursor, a.CursorSkip = sequence, 0
	a.prunePeerOutcomes(sequence)
}

// advanceCursorWithin records that skip bytes of output event sequence are
// applied (whole lines) and everything before it.
func (a *Participant) advanceCursorWithin(sequence uint64, skip int) {
	a.Cursor, a.CursorSkip = sequence-1, skip
	a.prunePeerOutcomes(sequence - 1)
}

// prunePeerOutcomes forgets the decisions of requests the cursor passed.
func (a *Participant) prunePeerOutcomes(sequence uint64) {
	var kept []PeerOutcome // a fresh slice: snapshots share the old one
	for _, outcome := range a.PeerOutcomes {
		if outcome.Sequence > sequence {
			kept = append(kept, outcome)
		}
	}
	a.PeerOutcomes = kept
}
