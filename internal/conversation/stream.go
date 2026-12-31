package conversation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// A transient stream failure is retried after streamRetryMin, doubling up
// to streamRetryMax.
const (
	streamRetryMin = 250 * time.Millisecond
	streamRetryMax = 5 * time.Second
)

// Only file exports and questions need preparation before the runner
// applies the event. All file I/O stays on the stream reader.
type peerAdmission struct {
	file     *chatFileAdmission
	question *questionRequestEvent
}

func (r *runner) preparePeer(ctx context.Context, role Role, generation int, executionID string, event execution.Event) (*peerAdmission, bool) {
	if event.Stream != "peer" {
		return nil, true
	}
	data, err := base64.StdEncoding.DecodeString(event.Data)
	if err != nil {
		return nil, true
	}
	if file := decodeChatFileRequest(data); file != nil {
		return &peerAdmission{file: file}, r.prepareChatFile(ctx, role, generation, executionID, event, file)
	}
	var q questionRequestEvent
	if json.Unmarshal(data, &q) != nil || q.PeerRequestID == "" {
		return nil, true
	}
	switch q.Type {
	case questionAskRequest:
		var reason string
		q.form, reason = readQuestionForm(q.Arguments)
		if reason != "" {
			q.refusal = invalidQuestion(reason)
		} else if len(q.form.sources) > 0 {
			prep := questionImagePreparation{
				role: role, generation: generation, executionID: executionID, sequence: event.Sequence, request: &q,
			}
			if !r.prepareQuestionImages(ctx, prep) {
				return nil, false
			}
		}
	case questionCloseRequest, mergeRequestRequest:
	default:
		return nil, true
	}
	return &peerAdmission{question: &q}, true
}

// read follows one process generation's durable output and posts it in
// order. Transient stream failures resume from the last posted cursor.
func (r *runner) read(ctx context.Context, role Role, generation int, executionID string, after uint64) {
	delay, terminalFailures := streamRetryMin, 0
	// release ends the hold of this reader's output that waited for the
	// outbox (heldOutput counts it), once: in the runner command that
	// applies the next read to the journal's end, so the idle check after
	// that command sees it ended, or when the reader returns.
	var release func()
	// oomKills is the last sandbox oom_kill count this reader saw: only a
	// rise between two readings is a kill, never the first or a reset.
	var oomKills *uint64
	defer func() {
		if release != nil {
			release()
		}
	}()
	for ctx.Err() == nil {
		ended := false
		err := r.service.executions.Stream(ctx, r.conv.OwnerID, executionID, after, func(frame execution.StreamFrame) error {
			switch {
			case frame.Output != nil:
				waited, ok := r.waitHeadroom(ctx)
				switch {
				case waited && release != nil:
					r.heldOutput.Add(-1) // counted once per reader
				case waited:
					release = sync.OnceFunc(func() { r.heldOutput.Add(-1) })
				}
				if !ok {
					return context.Canceled
				}
				event := *frame.Output
				after = event.Sequence
				admission, ok := r.preparePeer(ctx, role, generation, executionID, event)
				if !ok {
					return context.Canceled
				}
				// Applied before the next frame is read, so the outbox bound
				// holds to one chunk.
				var stalled bool
				var resume uint64
				if !r.postWait(ctx, func() { stalled, resume = r.output(role, generation, executionID, event, admission) }) {
					return context.Canceled
				}
				if stalled {
					// A row waits for a store answer: read again from the
					// cursor after the retry delay.
					after = resume
					return errStalled
				}
				if waited {
					// What waited behind it is known once the journal is read
					// to its end again: from here, quietly.
					return errReread
				}
			case frame.Keepalive != nil:
				var killed bool
				if killed, oomKills = oomKilled(oomKills, frame.Keepalive.SandboxOOMKills); killed {
					r.post(ctx, func() {
						r.withReader(role, generation, executionID, func() { r.memoryKilled(role) })
					})
				}
			case frame.Gap != nil:
				// Applied before the next frame, like output: a reconnect then
				// reads after the gap, never the lost range again.
				gap := *frame.Gap
				if !r.postWait(ctx, func() {
					r.withReader(role, generation, executionID, func() { r.outputGap(role, generation, gap) })
				}) {
					return context.Canceled
				}
				after = max(after, gap.MissingThrough)
			case frame.State != nil && frame.Kind == "caught_up" && !frame.State.Status.Terminal():
				// Attached only once the backlog is read: the state frame that
				// opens a stream comes before the output V1 missed.
				incarnation := frame.State.RuntimeIncarnation
				if release != nil {
					// The hold ends with the command that applies this state.
					end := release
					if !r.postWait(ctx, func() {
						end()
						r.withReader(role, generation, executionID, func() { r.streamState(role, generation, StreamAttached, incarnation) })
					}) {
						return context.Canceled
					}
					release = nil
				} else {
					r.post(ctx, func() {
						r.withReader(role, generation, executionID, func() { r.streamState(role, generation, StreamAttached, incarnation) })
					})
				}
			case frame.Kind == "terminal" && frame.State != nil && frame.State.Status.Terminal() && frame.State.OutputComplete:
				// Only the terminal frame ends the process: the state frame
				// that opens a stream of a finished execution comes before
				// its retained output.
				state := *frame.State
				ended = true
				r.post(ctx, func() {
					r.withReader(role, generation, executionID, func() { r.processEnded(role, generation, state) })
				})
				return errStreamDone
			}
			delay = streamRetryMin
			return nil
		})
		if ended || ctx.Err() != nil {
			return
		}
		if errors.Is(err, errReread) {
			continue
		}
		var streamErr *execution.StreamError
		if fatal := errors.As(err, &streamErr) && !streamErr.Retryable; fatal || errors.Is(err, execution.ErrNotFound) {
			// A failure to read is not the process's end: the
			// execution itself is looked up, and only its genuine absence
			// or, after retries, an explicit give-up ends the generation.
			code := "execution_not_found"
			if fatal {
				code = streamErr.Code
			}
			lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
			record, lookupErr := r.service.executions.Lookup(lookupCtx, r.conv.OwnerID, executionID)
			cancel()
			gone := errors.Is(lookupErr, execution.ErrNotFound)
			noProcess := lookupErr == nil && confirmedNonStart(record.Status, record.Reason, record.StartedAt) != ""
			if lookupErr == nil && record.Status.Terminal() {
				terminalFailures++
			}
			giveUp := terminalFailures >= readerTerminalRetries
			r.post(ctx, func() { r.readerFailed(role, generation, executionID, code, record, lookupErr, giveUp) })
			if gone || noProcess || giveUp {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, streamRetryMax)
			continue
		}
		r.post(ctx, func() {
			r.withReader(role, generation, executionID, func() { r.streamState(role, generation, StreamReconnecting, "") })
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, streamRetryMax)
	}
}

// currentReader checks ownership when a reader's queued command runs. A
// conclusive refusal can end the reader while the same generation waits.
func (r *runner) currentReader(role Role, generation int, executionID string) (*Participant, *liveAgent, bool) {
	a, live, current := r.current(role, generation)
	return a, live, current && executionID != "" && a.ExecutionID == executionID && !a.ProcessEnded
}

// oomKilled reports whether the sandbox oom_kill count rose since the
// previous reading, and the reading to keep. A missing reading keeps the
// previous one; the first reading and a lower one (a new runtime) only set it.
func oomKilled(previous, next *uint64) (bool, *uint64) {
	if next == nil {
		return false, previous
	}
	reading := *next
	return previous != nil && reading > *previous, &reading
}

func (r *runner) withReader(role Role, generation int, executionID string, apply func()) {
	if _, _, current := r.currentReader(role, generation, executionID); current {
		apply()
	}
}

var errStreamDone = errors.New("pair stream done")

// errStalled ends a stream whose output waits for the store.
var errStalled = errors.New("conversation output waits for the store")

// errReread ends a stream to read the journal again from the cursor.
var errReread = errors.New("conversation stream read again")

// readerTerminalRetries is how often V1 tries again to read an ended
// execution's output that failed to read before it gives up on the rest.
const readerTerminalRetries = 3

// readerFailed applies one failure to read a process's output with what a
// lookup of the execution says. Absent: the generation ended. Unknown (the
// store did not answer): nothing changes, ownership stays. Running: V1
// cannot follow a process it owns, so it saves the intent to retire and
// restart it and cancels it; the reader keeps trying, and the process's
// own end finishes it. A confirmed end before dispatch settles immediately.
// For other terminal records, after readerTerminalRetries the rest of the
// output is given up explicitly.
func (r *runner) readerFailed(role Role, generation int, executionID, code string, record execution.Record, lookupErr error, giveUp bool) {
	a, _, ok := r.currentReader(role, generation, executionID)
	if !ok {
		return
	}
	if lookupErr == nil && confirmedNonStart(record.Status, record.Reason, record.StartedAt) != "" {
		r.processEnded(role, generation, terminalRecordState(record))
		return
	}
	status := func(reason string) {
		r.record(EventAgentStatus, role, map[string]any{"state": string(a.State), "reason": reason, "code": code, "generation": generation, "execution_id": executionID})
	}
	r.batch(func() {
		// V1 is not attached to the journal, whatever the lookup says.
		r.streamState(role, generation, StreamReconnecting, "")
		switch {
		case errors.Is(lookupErr, execution.ErrNotFound):
			status("execution_not_found")
			r.processEnded(role, generation, execution.StreamState{Status: execution.StateLost, Reason: "execution_not_found"})
		case lookupErr != nil:
			r.service.logger.Warn("conversation execution lookup failed; keeping the process", "conversation_id", r.conv.ID, "role", role, "error", lookupErr)
		case record.Status.Terminal():
			if giveUp {
				// Given up, not read to its end: the rest of its output is
				// abandoned, and that is what the status says.
				status("output_incomplete")
				state := terminalRecordState(record)
				state.Reason = "output_incomplete"
				r.processEnded(role, generation, state)
			}
		case a.Ending == nil:
			status("output_unreadable")
			a.Ending = &Ending{Generation: generation, ExecutionID: executionID, Action: endRestart, Reason: "output_unreadable", At: r.now()}
			r.liveOf(role).endCanceled = false
			r.dirty = true
			r.cancelEnding(role)
		default:
			// The intended end (idle, stop, unavailable) stands; its cancel is
			// retried.
			r.cancelEnding(role)
		}
	})
}

// streamState records V1's connection to the runtime journal of the current
// process. A change after the first attach is published (agent.stream), so a
// client tells a reconnect of the same execution and runtime from a new one.
func (r *runner) streamState(role Role, generation int, state, incarnation string) {
	a, live, ok := r.current(role, generation)
	if !ok || r.closing() {
		return
	}
	live.caughtUp = state == StreamAttached
	if !live.caughtUp {
		r.workMayStart(role) // what runs meanwhile is unknown
	} else {
		r.dispatchOperations(role) // a cancel waits for the backlog to be read
	}
	previous := a.Stream
	if previous != nil && previous.State == state && (incarnation == "" || previous.RuntimeIncarnation == incarnation) {
		return
	}
	if incarnation == "" && previous != nil {
		incarnation = previous.RuntimeIncarnation
	}
	a.Stream = &StreamHealth{RuntimeIncarnation: incarnation, State: state, Since: r.now()}
	// The first attach of a process is published too: it names the runtime.
	// Whether it is a reconnect is the client's call.
	data := map[string]any{"state": state}
	if incarnation != "" {
		data["runtime_incarnation"] = incarnation
	}
	r.emit(EventAgentStream, role, data)
}
