package execution

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const streamPageBytes = 1 << 20
const streamPageItems = 8192
const streamLivenessInterval = 30 * time.Second

// StreamState separates source observation from output application. HighWater
// is fixed for this attachment; it is never an output acknowledgement.
type StreamState struct {
	ClaudeContext      *ClaudeContext `json:"claude_context,omitempty"`
	OutputAttempt      *int           `json:"output_attempt,omitempty"`
	Provider           *ProviderState `json:"provider,omitempty"`
	Reason             string         `json:"reason,omitempty"`
	ID                 string         `json:"id"`
	RuntimeIncarnation string         `json:"runtime_incarnation"`
	Status             State          `json:"status"`
	EarliestCursor     uint64         `json:"earliest_cursor"`
	LatestCursor       uint64         `json:"latest_cursor"`
	HighWater          uint64         `json:"high_water"`
	OutputTruncated    bool           `json:"output_truncated"`
	OutputComplete     bool           `json:"output_complete"`
	OutputIncomplete   bool           `json:"output_incomplete,omitempty"`
	OutputUnavailable  bool           `json:"output_unavailable,omitempty"`
	OutputFailure      string         `json:"output_failure,omitempty"`
	OutputPendingBytes int64          `json:"output_pending_bytes,omitempty"`
	ResourceState      string         `json:"resource_state,omitempty"`
	ExitCode           *int           `json:"exit_code,omitempty"`
	ExitSignal         string         `json:"exit_signal,omitempty"`
	StartedAt          *time.Time     `json:"started_at,omitempty"`
	FinishedAt         *time.Time     `json:"finished_at,omitempty"`
	StartRejectionCode string         `json:"-"` // as on the record
}

// RuntimeCapacityRejected reports the end of an execution the runtime
// rejected before acceptance because it was full (Record).
func (s StreamState) RuntimeCapacityRejected() bool {
	return runtimeCapacityRejected(s.Status, s.Reason, s.StartRejectionCode)
}

type StreamGap struct {
	ID                 string `json:"id"`
	RuntimeIncarnation string `json:"runtime_incarnation"`
	RequestedCursor    uint64 `json:"requested_cursor"`
	MissingFrom        uint64 `json:"missing_from"`
	MissingThrough     uint64 `json:"missing_through"`
	EarliestCursor     uint64 `json:"earliest_cursor"`
	LatestCursor       uint64 `json:"latest_cursor"`
	Reason             string `json:"reason"`
}
type StreamKeepalive struct {
	ID                 string `json:"id"`
	RuntimeIncarnation string `json:"runtime_incarnation"`
	// SandboxOOMKills is the sandbox's kernel oom_kill count as the runtime
	// last sampled it, or nil. Internal: never part of the public stream.
	SandboxOOMKills *uint64 `json:"-"`
}

type StreamFrame struct {
	Keepalive *StreamKeepalive
	Kind      string
	remote    *agentExecution
	State     *StreamState
	Output    *Event
	Gap       *StreamGap
}
type StreamError struct {
	Code               string `json:"code"`
	Retryable          bool   `json:"retryable"`
	ID                 string `json:"id"`
	RuntimeIncarnation string `json:"runtime_incarnation,omitempty"`
}

func (e *StreamError) Error() string { return e.Code }
func streamError(code string, record Record, retryable bool) error {
	return &StreamError{Code: code, ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, Retryable: retryable}
}

// Stream observes the same runtime journal whether a local lifecycle monitor
// exists or not. The callback is synchronous: an uncertain/failed write ends
// this attachment without consuming another chunk or mutating the execution.
func (s *Service) Stream(ctx context.Context, ownerID, id string, after uint64, emit func(StreamFrame) error) error {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if record.Provider != nil {
		return s.streamProvider(ctx, record, after, emit)
	}
	s.logger.InfoContext(ctx, "execution_stream_attached", "execution_id", id, "runtime_incarnation", record.RuntimeIncarnation, "requested_cursor", after, "consumer_purpose", streamPurpose(ctx), "sandbox_id", record.SessionID, "request_id", diagnostics.RequestID(ctx), "attach_reason", map[bool]string{true: "from_start", false: "resume"}[after == 0])
	downstream := emit
	emit = func(frame StreamFrame) error {
		if frame.Gap != nil {
			s.logger.WarnContext(ctx, "execution_stream_gap", "execution_id", id, "requested_cursor", frame.Gap.RequestedCursor, "missing_from", frame.Gap.MissingFrom, "missing_through", frame.Gap.MissingThrough, "latest_cursor", frame.Gap.LatestCursor)
		}
		return downstream(frame)
	}
	select {
	case s.readers <- struct{}{}:
		defer func() { <-s.readers }()
	default:
		return streamError("reader_capacity", record, true)
	}
	if outputNeverStarted(record) {
		return s.unavailableStream(record, after, emit)
	}
	sandbox, err := s.sessions.Get(ctx, ownerID, record.SessionID)
	if err != nil {
		if errors.Is(err, session.ErrNotFound) && record.Status.Terminal() {
			record, err = s.persistUnavailableOutput(ctx, record, "output_source_lost")
			if err != nil {
				return err
			}
			return s.unavailableStream(record, after, emit)
		}
		return streamError("source_unavailable", record, true)
	}
	if outputSourceLost(record, sandbox) {
		if record.Status.Terminal() {
			record, persistErr := s.persistUnavailableOutput(ctx, record, "output_source_lost")
			if persistErr != nil {
				return persistErr
			}
			return s.unavailableStream(record, after, emit)
		}
		return streamError("runtime_identity_changed", record, false)
	}
	if record.RuntimeIncarnation == "" {
		record.RuntimeIncarnation = sandbox.RuntimeIncarnation
	}
	runtime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return streamError("source_unavailable", record, true)
	}
	hub := s.fanout(id)
	if record.Status.Terminal() && record.OutputComplete {
		hub = nil
	}
	if hub != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		select {
		case <-hub.ready:
		case <-waitCtx.Done():
			cancel()
			return streamError("source_unavailable", record, true)
		}
		cancel()
	}
	openCtx := ctx
	if hub != nil {
		openCtx = appRuntime.ControlContext(ctx)
	}
	bridge, err := runtime.OpenAgent(openCtx, sandbox.RuntimeIdentity())
	if err != nil {
		return streamError("source_unavailable", record, true)
	}
	defer bridge.Close()
	if hub != nil {
		return streamFanout(ctx, hub.attachment(record, after), newFiniteReplayBridge(bridge, runtime, sandbox.RuntimeIdentity()), emit)
	}
	var reader appRuntime.AgentBridge = bridge
	if record.Status.Terminal() && record.OutputComplete {
		reader = newFiniteReplayBridge(bridge, runtime, sandbox.RuntimeIdentity())
		defer reader.Close()
	}
	err = readAgentStream(ctx, reader, record, &after, emit)
	if appRuntime.IsAgentError(err, "execution_not_found") && record.Status.Terminal() {
		record, persistErr := s.persistUnavailableOutput(ctx, record, "execution_not_found")
		if persistErr != nil {
			return persistErr
		}
		return s.unavailableStream(record, after, emit)
	}
	return err
}

// recordStreamState is the stream state a durable record alone describes.
func recordStreamState(r Record) *StreamState {
	return &StreamState{ClaudeContext: r.ClaudeContext, Provider: r.Provider, Reason: r.Reason, ID: r.ID, RuntimeIncarnation: r.RuntimeIncarnation, Status: r.Status, EarliestCursor: r.EarliestCursor, LatestCursor: r.LatestCursor, HighWater: r.LatestCursor, OutputTruncated: r.OutputTruncated, OutputComplete: r.OutputComplete, OutputIncomplete: r.OutputIncomplete, OutputUnavailable: r.OutputUnavailable, OutputFailure: r.OutputFailure, OutputPendingBytes: r.OutputPendingBytes, ResourceState: r.ResourceState, ExitCode: r.ExitCode, ExitSignal: r.ExitSignal, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, StartRejectionCode: r.StartRejectionCode}
}

func (s *Service) unavailableStream(record Record, after uint64, emit func(StreamFrame) error) error {
	if !record.Status.Terminal() {
		return streamError("source_unavailable", record, true)
	}
	state := recordStreamState(record)
	if err := emit(StreamFrame{Kind: "state", State: state}); err != nil {
		return err
	}
	if after < record.LatestCursor {
		gap := &StreamGap{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, RequestedCursor: after, MissingFrom: after + 1, MissingThrough: record.LatestCursor, EarliestCursor: record.LatestCursor + 1, LatestCursor: record.LatestCursor, Reason: "output_unavailable"}
		if err := emit(StreamFrame{Kind: "gap", Gap: gap}); err != nil {
			return err
		}
	}
	return emit(StreamFrame{Kind: "terminal", State: state})
}

// A pending replay reply is authoritative for its range. Live frames arriving
// before it are discarded, not staged or acknowledged; subsequent pages reread
// them from the journal. This keeps staging constant and handles overlap and
// retention movement without a second payload history.
func readAgentStream(ctx context.Context, bridge appRuntime.AgentBridge, record Record, after *uint64, emit func(StreamFrame) error) error {
	var high uint64
	initial, caught := true, false
	var observation *agentSubscriptionMessage
	var err error
	for {
		var reply agentSubscriptionMessage
		if observation != nil {
			reply = *observation
			observation = nil
		} else {
			if _, replay := bridge.(*finiteReplayBridge); !replay {
				diagnostics.CountTraffic("runtime_bridge_stats", "execution_subscribe_requests", 1)
			}
			requestID := appRuntime.NewRequestID("execution-stream")
			requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := bridge.Send(requestCtx, map[string]any{"type": "execution.subscribe", "request_id": requestID, "runtime_incarnation": record.RuntimeIncarnation, "execution_id": record.ID, "after_cursor": *after})
			if err != nil {
				cancel()
				return err
			}
			for {
				if err = bridge.Receive(requestCtx, &reply); err != nil {
					cancel()
					return err
				}
				if reply.RequestID == requestID {
					break
				}
			}
			cancel()
		}
		if reply.Type == "error" {
			if reply.Code == "stale_manager" {
				// Fencing rejected this read only. The journal and cursor are intact;
				// the consumer retries on a new bridge under the current authority.
				return streamError(reply.Code, record, true)
			}
			if !reply.Retryable && reply.Code != "execution_not_found" {
				return streamError(reply.Code, record, false)
			}
			return &appRuntime.AgentError{Code: reply.Code, Retryable: reply.Retryable, Acceptance: reply.Acceptance}
		}
		remote, rng := reply.Execution, reply.Output
		if remote.ID != record.ID || remote.RuntimeIncarnation != record.RuntimeIncarnation {
			return streamError("runtime_identity_changed", record, false)
		}
		if !remote.Status.Terminal() && remote.Status != StateRunning && remote.Status != StateCanceling && remote.Status != StateQueued && remote.Status != StateDispatching {
			return streamError("invalid_state", record, false)
		}
		earliest, latest := rng.EarliestCursor, rng.LatestCursor
		if earliest == 0 || earliest > latest+1 || *after > latest {
			return streamError("invalid_cursor", record, false)
		}
		if len(rng.Chunks) > streamPageItems {
			return streamError("invalid_range", record, false)
		}
		pageBytes := 0
		for _, chunk := range rng.Chunks {
			pageBytes += len(chunk.Data) + 128
		}
		if pageBytes > streamPageBytes {
			return streamError("invalid_range", record, false)
		}
		if initial {
			high = latest
			initial = false
		}
		state := &StreamState{ClaudeContext: remote.ClaudeContext, ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, Status: remote.Status, EarliestCursor: earliest, LatestCursor: latest, HighWater: high, OutputTruncated: rng.Truncated, OutputComplete: remote.OutputComplete, OutputIncomplete: remote.OutputIncomplete, OutputUnavailable: remote.OutputUnavailable, OutputFailure: remote.OutputFailure, OutputPendingBytes: remote.OutputPendingBytes, ResourceState: remote.ResourceState, ExitCode: remote.ExitCode, ExitSignal: remote.ExitSignal, StartedAt: remote.StartedAt, FinishedAt: remote.FinishedAt}
		if remote.Status == StateCanceled && remote.Reason == "canceled_before_dispatch" && remote.StartedAt == nil && record.StartedAt == nil {
			state.Reason = remote.Reason
		}
		if err := emit(StreamFrame{Kind: "state", State: state, remote: &remote}); err != nil {
			return err
		}
		if *after < earliest-1 {
			caught = false
			gap := &StreamGap{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, RequestedCursor: *after, MissingFrom: *after + 1, MissingThrough: earliest - 1, EarliestCursor: earliest, LatestCursor: latest, Reason: "retention_evicted"}
			if err := emit(StreamFrame{Kind: "gap", Gap: gap}); err != nil {
				return err
			}
			*after = earliest - 1
		}
		rangeAfter := *after
		for _, chunk := range rng.Chunks {
			if chunk.Cursor <= *after {
				continue
			}
			if chunk.Cursor != *after+1 || chunk.Cursor > latest {
				return streamError("noncontiguous_output", record, true)
			}
			if err := emitAgentChunk(record, chunk, emit); err != nil {
				return err
			}
			*after = chunk.Cursor
			if !caught && *after >= high {
				if err := emit(StreamFrame{Kind: "caught_up", State: state}); err != nil {
					return err
				}
				caught = true
			}
		}
		if !caught && *after >= high {
			if err := emit(StreamFrame{Kind: "caught_up", State: state}); err != nil {
				return err
			}
			caught = true
		}
		if *after < latest {
			// Capture failure does not make retained pages unavailable. Read every
			// nonempty page before treating an empty final range as a missing tail.
			if len(rng.Chunks) == 0 && !rng.HasMore && remote.OutputUnavailable && remote.OutputComplete {
				gap := &StreamGap{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, RequestedCursor: *after, MissingFrom: *after + 1, MissingThrough: latest, EarliestCursor: latest + 1, LatestCursor: latest, Reason: "output_unavailable"}
				if err := emit(StreamFrame{Kind: "gap", Gap: gap}); err != nil {
					return err
				}
				*after = latest
				if remote.Status.Terminal() {
					return emit(StreamFrame{Kind: "terminal", State: state, remote: &remote})
				}
				return streamError("output_history_unavailable", record, false)
			}
			if *after == rangeAfter {
				return streamError("invalid_range", record, true)
			}
			continue
		}
		if remote.Status.Terminal() && remote.OutputComplete {
			return emit(StreamFrame{Kind: "terminal", State: state, remote: &remote})
		}
		if remote.OutputUnavailable && remote.OutputComplete {
			return streamError("output_history_unavailable", record, false)
		}
		observation, err = waitAgentStream(ctx, bridge, record, after, emit)
		if err != nil {
			return err
		}
	}
}

// A live subscription owns future output. Gaps trigger a journal range read;
// a missing keepalive fails the transport and triggers recovery.
func waitAgentStream(ctx context.Context, bridge appRuntime.AgentBridge, record Record, after *uint64, emit func(StreamFrame) error) (*agentSubscriptionMessage, error) {
	deadline := time.Now().Add(streamLivenessInterval)
	for {
		receiveCtx, cancel := context.WithDeadline(ctx, deadline)
		var live agentSubscriptionMessage
		err := bridge.Receive(receiveCtx, &live)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		switch live.Type {
		case "execution.keepalive":
			if live.ExecutionID != record.ID || live.RuntimeIncarnation != record.RuntimeIncarnation {
				return nil, streamError("runtime_identity_changed", record, false)
			}
			if err := emit(StreamFrame{Kind: "keepalive", Keepalive: &StreamKeepalive{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, SandboxOOMKills: live.SandboxOOMKills}}); err != nil {
				return nil, err
			}
		case "execution.state":
			if live.Execution.ID != record.ID || live.Execution.RuntimeIncarnation != record.RuntimeIncarnation {
				return nil, streamError("runtime_identity_changed", record, false)
			}
			if live.Execution.EarliestCursor == 0 || live.Execution.LatestCursor != *after {
				return nil, nil
			}
			live.Output = agentOutputRange{EarliestCursor: live.Execution.EarliestCursor, LatestCursor: live.Execution.LatestCursor, Truncated: live.Execution.OutputTruncated}
			return &live, nil
		case "execution.output":
			if live.ExecutionID != record.ID {
				return nil, streamError("runtime_identity_changed", record, false)
			}
			if live.Cursor <= *after {
				continue
			}
			if live.Cursor != *after+1 {
				return nil, nil
			}
			if err := emitAgentChunk(record, agentOutputChunk{Cursor: live.Cursor, Stream: live.Stream, Data: live.Data}, emit); err != nil {
				return nil, err
			}
			*after = live.Cursor
		default:
			continue
		}
		deadline = time.Now().Add(streamLivenessInterval)
	}
}

func emitAgentChunk(record Record, chunk agentOutputChunk, emit func(StreamFrame) error) error {
	if len(chunk.Data) > base64.StdEncoding.EncodedLen(128<<10) || (chunk.Stream != "stdout" && chunk.Stream != "stderr" && chunk.Stream != "claude" && chunk.Stream != "peer") {
		return streamError("invalid_output", record, false)
	}
	if _, err := base64.StdEncoding.DecodeString(chunk.Data); err != nil {
		return fmt.Errorf("%w: invalid base64", streamError("invalid_output", record, false))
	}
	return emit(StreamFrame{Kind: "output", Output: &Event{Sequence: chunk.Cursor, Stream: chunk.Stream, Data: chunk.Data, Encoding: "base64"}})
}
