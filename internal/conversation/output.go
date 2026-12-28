package conversation

import (
	"bytes"
	"encoding/base64"
	"encoding/json"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

const (
	// lineLimit bounds one stdout line, unfinished or finished (size.go);
	// stderrLimit the kept stderr.
	lineLimit   = sourceLineLimit
	stderrLimit = 4096
	// failureTextLimit bounds a provider failure or warning in an event.
	failureTextLimit = 2000
)

// output applies one chunk of a process's output. Its rows are applied in
// memory first and saved once, with the cursor past them; only then do the
// process actions they led to run (effect), so a chunk whose save failed
// left nothing outside the runner.
//
// stalled: a row waits for a subagent link the store did not answer for;
// the rows before it are applied, and the output is read again after
// resume, the cursor.
func (r *runner) output(role Role, generation int, executionID string, event execution.Event, admission *peerAdmission) (stalled bool, resume uint64) {
	data, err := base64.StdEncoding.DecodeString(event.Data)
	if err != nil {
		return false, 0
	}
	a, live, ok := r.currentReader(role, generation, executionID)
	if ok && role == Primary && event.Stream == "peer" && r.messengerNeedsSync {
		if _, request := r.readSandboxRequest(data); request {
			// Repair before applying the frame. That keeps the repair's
			// confirmation separate from this frame's cursor and binding.
			_ = r.repairMessenger()
			a, live, ok = r.currentReader(role, generation, executionID)
		}
	}
	// A process being stopped is still read to its end (its
	// last turn and confirmations are part of the conversation); its effects
	// wait for nothing and run never (effect), and a request to the partner
	// is refused as the conversation's (peerRefusal).
	if !ok || r.conv.Status.Terminal() {
		if event.Stream == "peer" {
			r.refuseStalePeer(role, executionID, data)
		}
		return false, 0
	}
	skipped := 0
	if live.skipSeq != 0 && event.Sequence >= live.skipSeq {
		if event.Sequence == live.skipSeq && event.Stream == "stdout" {
			skipped = min(live.skip, len(data))
			data = data[skipped:]
		}
		live.skipSeq, live.skip = 0, 0
	}
	// One save stores the cursor that covers the chunk, with what it changed.
	// Its rows are bounded from the document as it stands now, unsaved
	// changes included.
	if event.Stream == "stdout" {
		// A chunk may start both participants' next generations, each
		// with its start record.
		r.chunkBase, r.chunkGrowth = r.candidateSize(), 2*startRecordLimit
	}
	r.batch(func() { r.apply(role, generation, a, live, event, data, skipped, admission) })
	if live.stalled {
		live.stalled = false
		return true, a.Cursor
	}
	return false, 0
}

// apply reduces one output chunk into the conversation state; skipped is
// how many leading bytes of a stdout chunk were applied before a restart.
func (r *runner) apply(role Role, generation int, a *Participant, live *liveAgent, event execution.Event, data []byte, skipped int, admission *peerAdmission) {
	switch event.Stream {
	case "stdout":
		// Whole lines end at the chunk's last newline; a restart resumes
		// after it, inside the chunk.
		lines := bytes.LastIndexByte(data, '\n') + 1
		live.chunkPrefix, live.chunkSkip = len(live.line), skipped
		live.line, live.lineThrough = append(live.line, data...), event.Sequence
		if !r.observeLines(role, generation, event.Sequence) {
			return
		}
		switch {
		case len(live.line) > lineLimit:
			// A runaway line cannot hold memory; its content is lost, visibly.
			if a.Spec.Kind == agents.Codex && !live.lineStartUnknown {
				// The crossing frame can already contain the rest of the
				// envelope, including a late ID or a conflicting member.
				r.failOversizedCodexReply(role, live, live.line, false)
			}
			r.outputGap(role, generation, execution.StreamGap{MissingFrom: a.Cursor + 1, MissingThrough: event.Sequence, Reason: "line_too_long"})
		case len(live.line) == 0:
			a.advanceCursor(event.Sequence)
		case lines > 0:
			a.advanceCursorWithin(event.Sequence, skipped+lines)
		}
	case "claude":
		if a.Spec.Kind == agents.Claude && event.Sequence > a.MetaCursor {
			a.MetaCursor = event.Sequence
			for _, o := range parseClaudeMetadata(data) {
				if o, ok := normalized(o); ok {
					r.observe(role, o)
				}
			}
		}
		if len(live.line) == 0 {
			a.advanceCursor(event.Sequence)
		}
	case "stderr":
		live.stderr = append(live.stderr, data...)
		if len(live.stderr) > stderrLimit {
			live.stderr = live.stderr[len(live.stderr)-stderrLimit:]
			live.stderrCut = true
		}
	case "peer":
		// Each reads only its own request types and ignores the others.
		switch {
		case admission != nil && admission.file != nil:
			r.admitChatFile(role, generation, event.Sequence, a, admission.file)
		case admission != nil:
			r.questionRequest(role, event.Sequence, admission.question)
		default:
			r.peerRequest(role, event.Sequence, data)
			r.sandboxRequest(role, event.Sequence, data)
		}
		// A request inside a partial stdout line leaves the cursor before that
		// line; its saved outcome answers the replay.
		if _, _, still := r.current(role, generation); still && len(live.line) == 0 {
			a.advanceCursor(event.Sequence)
		}
	}
}

// eventsEstimate bounds the stored size of the events normalized
// observations produce, with what a reduction inherits from the state (a
// completed tool repeats its stored input; a turn start may first close the
// open turn with its stored message IDs). Bounded fields count by their
// bounds, the fields stored whole by their exact BSON size (fullBytes), so
// this is an upper bound, not a guess.
func eventsEstimate(kind string, observations []observation) int {
	const (
		event    = 2 << 10 // envelope, bounded IDs, keys, times and figures
		messages = turnMessagesLimit * (idLimit + 16)
		author   = 2*nameLimit + 64 // confirmed model, effort and BSON field names
		// A delivery or an RPC answer can end a start or a delivery: it may
		// drop every message waiting for a participant (at most
		// inboxMessages; both participants' bound it twice) and tell the
		// partner, with the few status events of the end.
		fanOut = (2*inboxMessages + 8) * event
	)
	authorBytes := 0
	if kind == agents.Codex {
		authorBytes = author
	}
	size := 0
	for _, o := range observations {
		size += fullBytes(o)
		switch o.kind {
		case obsLimits: // publishes nothing
		case obsTool:
			size += event + authorBytes + toolInputLimit + nameLimit // a completion's recovered input
		case obsText, obsReasoning, obsPlan, obsCompact:
			size += event + authorBytes
		case obsTurnStarted:
			size += 2*(event+messages) + authorBytes // can close an earlier turn
		case obsTurnCompleted:
			size += 2*(event+messages) + failureTextLimit + authorBytes
		case obsBackground:
			size += 2 * event
		case obsWarning, obsServerRequest:
			size += 2 * (event + failureTextLimit)
		case obsRPC, obsDelivered:
			size += fanOut
		default:
			size += event
		}
	}
	return size
}

// malformedRow reports a stdout line that starts a JSON object but is not
// valid JSON: a protocol row V1 could not read, not an ordinary line.
func malformedRow(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	return len(trimmed) > 0 && trimmed[0] == '{' && !json.Valid(trimmed)
}

// unfinishedLine marks the output a process left in an unfinished last
// line when it ended: never applied, so lost, visibly,
// in the save of that end.
func (r *runner) unfinishedLine(role Role, live *liveAgent) {
	if len(live.line) == 0 {
		return
	}
	a := r.conv.Participant(role)
	live.line = nil
	if a.State == AgentWorking {
		a.TurnGap = true
	}
	a.usageLost()
	r.emit(EventAgentOutputGap, role, map[string]any{"from_cursor": a.Cursor + 1, "through_cursor": live.lineThrough, "reason": "unfinished_line"})
}

// outputGap marks output of the current process that V1 could not read (the
// runtime no longer holds it). The unfinished line it cut is lost with it;
// what follows is read normally.
func (r *runner) outputGap(role Role, generation int, gap execution.StreamGap) {
	a, live, ok := r.current(role, generation)
	if !ok || r.conv.Status.Terminal() || gap.MissingThrough <= a.Cursor {
		return // a gap the cursor is past is published already
	}
	live.line = nil
	live.lineStartUnknown = true
	a.advanceCursor(gap.MissingThrough)
	if a.State == AgentWorking {
		a.TurnGap = true
	}
	r.observationLost(role)
	reason := gap.Reason
	if reason == "" {
		reason = "output_unavailable"
	}
	r.emit(EventAgentOutputGap, role, map[string]any{"from_cursor": gap.MissingFrom, "through_cursor": gap.MissingThrough, "reason": reason})
}

// resolveRow finds the subagent links a row's observations need.
func (r *runner) resolveRow(role Role, observations []observation) error {
	for index := range observations {
		if err := r.resolveSubagent(role, &observations[index]); err != nil {
			return err
		}
	}
	return nil
}

// stall keeps the cursor at the start of the row at offset start of the
// lines being applied: within the chunk of sequence, or where it is when
// the row began in an earlier chunk. The rest is read again after it.
func (r *runner) stall(a *Participant, live *liveAgent, sequence uint64, start int) {
	if start >= live.chunkPrefix {
		a.advanceCursorWithin(sequence, live.chunkSkip+start-live.chunkPrefix)
	}
	live.line = nil
	live.skipSeq, live.skip = a.Cursor+1, a.CursorSkip
	live.stalled = true
}

// refuseStalePeer answers a request of an older process generation (or of a
// stopping pair): it never sends.
func (r *runner) refuseStalePeer(role Role, executionID string, data []byte) {
	var request peerRequestEvent
	if json.Unmarshal(data, &request) == nil && request.PeerRequestID != "" && request.DeadlineAt.After(r.service.now()) {
		r.replyPeer(role, executionID, request.PeerRequestID, execution.PeerDecision{Code: "stale_process", Message: "This agent process is no longer the current pair process."})
	}
}

// observeLines applies every complete stdout line of the current process;
// sequence is the output event that completed them. Each completed row is
// the conversation's activity, except an answer to a request of V1's
// (Codex JSON-RPC): what a process does shows in its notifications, and
// the answers to V1's own inspections of its background terminals
// (terminals.go) must not keep it from being idle, also an answer to an
// earlier Manager's. A row is judged once whole, whatever chunks carried
// it. It reports false when an observation ended that process or the pair.
func (r *runner) observeLines(role Role, generation int, sequence uint64) bool {
	a, live, _ := r.current(role, generation)
	// lose marks a stdout row that was not applied: its events would not fit
	// the conversation document (row_too_large), or it is a damaged JSON
	// object (malformed_row). The rows around it are applied. Each lost row
	// is lost observation (a turn may have started or ended unseen between
	// two of them); one gap event per chunk names them all.
	gapped := false
	lose := func(reason string) {
		if a.State == AgentWorking {
			a.TurnGap = true
		}
		r.observationLost(role)
		if !gapped {
			r.emit(EventAgentOutputGap, role, map[string]any{"from_cursor": a.Cursor + 1, "through_cursor": sequence, "reason": reason})
			gapped = true
		}
	}
	consumed := 0 // bytes of live.line before the current row
	for {
		end := bytes.IndexByte(live.line, '\n')
		if end < 0 {
			return true
		}
		line := live.line[:end]
		live.line = live.line[end+1:]
		knownStart := !live.lineStartUnknown
		live.lineStartUnknown = false
		start := consumed
		consumed += end + 1
		if len(line) > lineLimit {
			// Only a pending Codex handshake can use the reply envelope.
			lose("line_too_long")
			if a.Spec.Kind == agents.Codex && knownStart {
				r.failOversizedCodexReply(role, live, line, true)
			}
			continue
		}
		parse := parseCodex
		if a.Spec.Kind == agents.Claude {
			parse = parseClaude
		}
		observations := parse(line)
		if !knownStart && live.handshake != nil && len(observations) == 1 && observations[0].answer() {
			id, ok := rpcID(observations[0].rpc.ID)
			if ok && live.rpc[id].handshake() {
				continue // an unaligned suffix cannot answer the handshake
			}
		}
		if len(observations) != 1 || !observations[0].answer() {
			r.touch()
		}
		if len(observations) == 0 {
			if malformedRow(line) {
				// A damaged protocol row: what it said is
				// lost, visibly. A line that is no JSON object (a warning)
				// or valid JSON V1 does not read is ignored.
				lose("malformed_row")
			}
			continue // nothing to apply, nothing to bound
		}
		fits := true
		for index := range observations {
			var ok bool
			observations[index], ok = normalized(observations[index])
			fits = fits && ok
		}
		if fits && r.resolveRow(role, observations) != nil {
			// The row waits: the cursor stays at its start, and the rest of
			// the chunk is read again (a store failure is no foreign row).
			r.stall(a, live, sequence, start)
			return false
		}
		bytes := eventsEstimate(a.Spec.Kind, observations) + stateGrowth(observations)
		if !fits || !r.rowFits(bytes) {
			// A protocol field beyond its bound, or events and changes of this
			// row that could not be stored with the state and the stop reserve
			// (a document holds 16 MiB): the row is not applied, visibly. One
			// gap per chunk, and the reader stops at the outbox bound, so gaps
			// stay bounded too.
			lose("row_too_large")
			continue
		}
		r.chunkGrowth += bytes
		for _, o := range observations {
			r.observe(role, o)
			if _, _, still := r.current(role, generation); !still || r.conv.Status.Terminal() {
				return false
			}
		}
	}
}
