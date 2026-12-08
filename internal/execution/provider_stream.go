package execution

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// The aggregate cursor is the concatenation of at most five immutable runtime
// journals. Replay stays in the runtime; the manager never retains transcripts.
func (s *Service) streamProvider(ctx context.Context, r Record, after uint64, emit func(StreamFrame) error) error {
	s.logger.InfoContext(ctx, "execution_stream_attached", "execution_id", r.ID, "runtime_incarnation", r.RuntimeIncarnation, "requested_cursor", after, "consumer_purpose", streamPurpose(ctx), "sandbox_id", r.SessionID, "request_id", diagnostics.RequestID(ctx), "attach_reason", map[bool]string{true: "from_start", false: "resume"}[after == 0])
	downstream := emit
	emit = func(frame StreamFrame) error {
		if gap := frame.Gap; gap != nil {
			s.logger.WarnContext(ctx, "execution_stream_gap", "execution_id", r.ID, "requested_cursor", gap.RequestedCursor, "missing_from", gap.MissingFrom, "missing_through", gap.MissingThrough, "latest_cursor", gap.LatestCursor)
		}
		return downstream(frame)
	}
	select {
	case s.readers <- struct{}{}:
		defer func() { <-s.readers }()
	default:
		return streamError("reader_capacity", r, true)
	}
	changed, detach := s.subscribeProviderChanges(r.ID)
	defer detach()
	high := r.LatestCursor
	for {
		current, err := s.repository.ExecutionByID(ctx, r.ID)
		if err != nil {
			return err
		}
		r = current
		sandbox, err := s.sessions.Get(ctx, r.OwnerID, r.SessionID)
		if err != nil {
			return err
		}
		if (r.Status.Terminal() || r.Status == StateRetryWaiting) && after > r.LatestCursor {
			return streamError("invalid_cursor", r, false)
		}
		state := recordStreamState(r)
		state.HighWater = high
		state.LatestCursor = max(state.LatestCursor, after)
		state.EarliestCursor = max(uint64(1), state.EarliestCursor)
		if err = emit(StreamFrame{Kind: "state", State: state}); err != nil {
			return err
		}
		if outputSourceLost(r, sandbox) {
			return s.unavailableStream(r, after, emit)
		}
		for i, a := range r.Provider.Attempts {
			if (i < len(r.Provider.Attempts)-1 || r.Status.Terminal() || r.Status == StateRetryWaiting) && after >= a.Offset+a.LatestCursor {
				continue
			}
			attemptState := *state
			index := i
			attemptState.OutputAttempt = &index
			if err = emit(StreamFrame{Kind: "state", State: &attemptState}); err != nil {
				return err
			}
			process := providerProcess(r)
			process.ID = a.ID
			localAfter := uint64(0)
			if after > a.Offset {
				localAfter = after - a.Offset
			}
			bridge := &finiteReplayBridge{runtime: s.runtime.(appRuntime.AgentRuntime), sandbox: sandbox.RuntimeIdentity()}
			err = readAgentStream(ctx, bridge, process, &localAfter, func(f StreamFrame) error {
				if f.Output != nil {
					out := *f.Output
					out.Sequence += a.Offset
					if err := emit(StreamFrame{Kind: "output", Output: &out}); err != nil {
						return err
					}
					after = out.Sequence
				}
				if f.Gap != nil {
					gap := *f.Gap
					gap.ID = r.ID
					gap.RequestedCursor += a.Offset
					gap.MissingFrom += a.Offset
					gap.MissingThrough += a.Offset
					gap.EarliestCursor += a.Offset
					gap.LatestCursor += a.Offset
					if err := emit(StreamFrame{Kind: "gap", Gap: &gap}); err != nil {
						return err
					}
					after = gap.MissingThrough
				}
				if f.Kind == "caught_up" {
					return errReplayCaughtUp
				}
				return nil
			})
			_ = bridge.Close()
			if err != nil && !errors.Is(err, errReplayCaughtUp) {
				if appRuntime.IsAgentError(err, "execution_not_found") && attemptAwaitsStart(r, i) {
					break // no process and no output yet; its start is a change
				}
				if appRuntime.IsAgentError(err, "execution_not_found") && r.Status.Terminal() {
					lost, saveErr := s.persistUnavailableOutput(ctx, r, "execution_not_found")
					if saveErr != nil {
						return saveErr
					}
					return s.unavailableStream(lost, after, emit)
				}
				return err
			}
		}
		state.LatestCursor = max(state.LatestCursor, after)
		if err = emit(StreamFrame{Kind: "caught_up", State: state}); err != nil {
			return err
		}
		if r.Status.Terminal() && r.OutputComplete {
			return emit(StreamFrame{Kind: "terminal", State: state})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// attemptAwaitsStart reports whether the runtime may not know an attempt yet:
// the record saves the current attempt as queued or dispatching before its
// start reaches the runtime.
func attemptAwaitsStart(r Record, attempt int) bool {
	return attempt == len(r.Provider.Attempts)-1 && (r.Status == StateQueued || r.Status == StateDispatching)
}
