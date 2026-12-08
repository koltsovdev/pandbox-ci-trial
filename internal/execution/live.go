package execution

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// PairLauncher marks the long-lived agent processes of a V1 pair session.
const PairLauncher = "pair"

// MaxLiveInputBytes bounds one stdin write of a live execution.
const MaxLiveInputBytes = 256 << 10

var peerKeyPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

var (
	ErrInputClosed      = errors.New("live execution input is closed")
	ErrInputUnsupported = errors.New("execution does not accept live input")
	// ErrInputNotDelivered marks an Input error after which the bytes
	// certainly did not reach the process: the request failed before it was
	// sent, or the runtime explicitly refused it before writing. Any other
	// Input error is ambiguous: the runtime may have written the bytes and
	// lost its reply, or its write may have begun before the input closed.
	ErrInputNotDelivered = errors.New("live input was not delivered")
	// ErrInputNotAttempted marks a sequenced input (InputOnce) the runtime
	// of the execution never wrote and never will under that sequence. It
	// wraps ErrInputClosed or ErrInputBackpressure.
	ErrInputNotAttempted = errors.New("live input was not attempted")
	ErrInputBackpressure = errors.New("live execution is not reading its input")
	// ErrInputOnceUnsupported: the runtime has no sequenced input.
	ErrInputOnceUnsupported = errors.New("runtime does not support sequenced live input")
)

// notDelivered marks err as a certain non-delivery; errors.Is still matches
// the original error.
func notDelivered(err error) error { return fmt.Errorf("%w: %w", ErrInputNotDelivered, err) }

type liveAgentReply struct {
	appRuntime.AgentMessage
	Accepted bool `json:"accepted"`
}

func (r *liveAgentReply) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

// Input writes bytes to the stdin of a running live execution. It is a generic
// "turn from V1 into a live session" primitive, not specific to pair mode.
func (s *Service) Input(ctx context.Context, ownerID, id string, data []byte) error {
	if len(data) == 0 || len(data) > MaxLiveInputBytes {
		return notDelivered(ErrInvalidInput)
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return notDelivered(err)
	}
	if !record.LiveInput {
		return notDelivered(ErrInputUnsupported)
	}
	if record.Status.Terminal() || record.Status == StateCanceling {
		return notDelivered(ErrInputClosed)
	}
	agentRuntime, sandbox, err := s.recordRuntime(ctx, ownerID, record)
	if err != nil {
		return notDelivered(err)
	}
	var reply liveAgentReply
	err = appRuntime.CallAgent(ctx, agentRuntime, sandbox.RuntimeIdentity(), map[string]any{
		"type": "execution.input", "request_id": appRuntime.NewRequestID("execution-input"),
		"execution_id": record.ID, "data": base64.StdEncoding.EncodeToString(data),
		"runtime_incarnation": sandbox.RuntimeIncarnation,
	}, &reply)
	var agentErr *appRuntime.AgentError
	if errors.As(err, &agentErr) && agentErr.Code == "execution_not_found" {
		return notDelivered(ErrInputClosed)
	}
	if errors.As(err, &agentErr) && agentErr.Code == "input_closed" {
		// Closed before the write, or while it was being written: the
		// runtime does not say which (InputOnce does).
		return fmt.Errorf("%w: %w", ErrInputClosed, err)
	}
	if errors.As(err, &agentErr) && agentErr.Code == "input_backpressure" {
		return notDelivered(err) // the runtime refused it before writing stdin
	}
	if errors.Is(err, appRuntime.ErrAgentRequestNotSent) {
		return notDelivered(err) // the bridge did not open; nothing was sent
	}
	if err == nil && !reply.Accepted {
		return notDelivered(ErrInputClosed)
	}
	return err // nil, or ambiguous: sent, reply lost
}

// inputOnceRefusals are the runtime agent's refusals of execution.input_once
// that come before it resolves the sequence (and so before any write).
var inputOnceRefusals = map[string]bool{
	"execution_not_found": true, "input_unsupported": true, "stale_incarnation": true, "stale_runtime": true,
	"invalid_input": true, "input_unknown": true, "input_conflict": true, "admission_closed": true,
}

type liveInputOnceReply struct {
	appRuntime.AgentMessage
	State              *string `json:"state"`
	Reason             string  `json:"reason"`
	Written            bool    `json:"written"`
	Replayed           bool    `json:"replayed"`
	ExecutionID        *string `json:"execution_id"`
	InputSeq           *int64  `json:"input_seq"`
	RuntimeIncarnation *string `json:"runtime_incarnation"`
}

func (r *liveInputOnceReply) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

// InputOnce writes bytes to the stdin of a running live execution at most
// once per sequence seq (execution.input_once), so a write whose answer was
// lost can be repeated. (true, nil): this call wrote all of it. (false,
// nil): an earlier call's write of seq began (replayed): this call wrote
// nothing. ErrInputNotAttempted: the runtime that runs the process never
// wrote seq and never will. Any other error marked ErrInputNotDelivered
// means only that this call wrote nothing; it says nothing about an
// earlier call with the same seq. Other errors are ambiguous, also a write
// this call began that then failed.
func (s *Service) InputOnce(ctx context.Context, ownerID, id string, seq int64, data []byte) (bool, error) {
	if seq < 1 || len(data) == 0 || len(data) > MaxLiveInputBytes {
		return false, notDelivered(ErrInvalidInput)
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return false, notDelivered(err)
	}
	if !record.LiveInput {
		return false, notDelivered(ErrInputUnsupported)
	}
	if record.Status.Terminal() || record.Status == StateCanceling {
		return false, notDelivered(ErrInputClosed)
	}
	agentRuntime, sandbox, err := s.recordRuntime(ctx, ownerID, record)
	if err != nil {
		return false, notDelivered(err)
	}
	var reply liveInputOnceReply
	err = appRuntime.CallAgent(ctx, agentRuntime, sandbox.RuntimeIdentity(), map[string]any{
		"type": "execution.input_once", "request_id": appRuntime.NewRequestID("execution-input"),
		"execution_id": record.ID, "input_seq": seq, "data": base64.StdEncoding.EncodeToString(data),
		"runtime_incarnation": sandbox.RuntimeIncarnation,
	}, &reply)
	var agentErr *appRuntime.AgentError
	switch {
	case errors.As(err, &agentErr) && agentErr.Code == "unsupported_operation":
		return false, notDelivered(ErrInputOnceUnsupported)
	case errors.As(err, &agentErr) && inputOnceRefusals[agentErr.Code], errors.Is(err, appRuntime.ErrAgentRequestNotSent):
		return false, notDelivered(err) // refused before any write, or not sent: this call wrote nothing
	case err != nil:
		return false, err // another error may come after the write began
	}
	if reply.State == nil || reply.ExecutionID == nil || *reply.ExecutionID != record.ID || reply.InputSeq == nil || *reply.InputSeq != seq ||
		reply.RuntimeIncarnation == nil || *reply.RuntimeIncarnation != sandbox.RuntimeIncarnation {
		return false, errors.New("live input answer does not name its request")
	}
	switch {
	case *reply.State == "attempted" && reply.Written:
		return true, nil
	case *reply.State == "attempted" && reply.Replayed:
		return false, nil // an earlier call resolved it
	case *reply.State == "attempted":
		// This call's write began and failed: it may have reached the process.
		return false, fmt.Errorf("live input write began and failed: %q", reply.Reason)
	case *reply.State == "not_attempted" && reply.Reason == "input_closed":
		return false, notDelivered(fmt.Errorf("%w: %w", ErrInputNotAttempted, ErrInputClosed))
	case *reply.State == "not_attempted" && reply.Reason == "input_backpressure":
		return false, notDelivered(fmt.Errorf("%w: %w", ErrInputNotAttempted, ErrInputBackpressure))
	}
	return false, fmt.Errorf("live input answer %q (%q) is not usable", *reply.State, reply.Reason)
}

// PeerDecision is V1's answer to one peer-channel request of a live
// process: a send_to_peer, a send to another sandbox or a list of the
// sandboxes that can be written to.
type PeerDecision struct {
	OK        bool
	MessageID string
	Code      string
	Message   string
	// Sandboxes answers a list request: non-nil, also when empty. It is
	// sent only then, to a runtime that asked for it.
	Sandboxes []PeerSandbox
}

// PeerSandbox is one sandbox an agent can write to, as its list tool
// shows it.
type PeerSandbox struct {
	Sandbox    string `json:"sandbox"`
	Agent      string `json:"agent"`
	CLIVersion string `json:"cli_version"`
	Model      string `json:"model"`
	Repository string `json:"repository"`
	Activity   string `json:"activity,omitempty"`
}

// RuntimeHas asks the sandbox's runtime agent whether it announces an
// optional capability. An answer comes only from a runtime that supports
// the current contract; any failure to ask is an error, never "no".
func (s *Service) RuntimeHas(ctx context.Context, ownerID, sessionID, capability string) (bool, error) {
	sandbox, err := s.sessions.Get(ctx, ownerID, sessionID)
	if err != nil {
		return false, err
	}
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok || sandbox.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return false, ErrUnsupportedRuntime
	}
	identity, err := appRuntime.ProcessIdentity(ctx, agentRuntime, sandbox.RuntimeIdentity())
	if errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
		return false, nil // it answered, and is not a runtime of this contract
	}
	if err != nil {
		return false, err
	}
	return identity.HasCapability(capability), nil
}

// ReplyPeer answers a pending pair-channel request. It returns false when the
// runtime no longer waits for it (deadline passed or process ended).
func (s *Service) ReplyPeer(ctx context.Context, ownerID, id, peerRequestID string, decision PeerDecision) (bool, error) {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return false, err
	}
	if record.PeerKey == "" {
		return false, ErrInputUnsupported
	}
	request := map[string]any{
		"type": "execution.peer_reply", "request_id": appRuntime.NewRequestID("peer-reply"),
		"execution_id": record.ID, "peer_request_id": peerRequestID, "ok": decision.OK,
	}
	for name, value := range map[string]string{"message_id": decision.MessageID, "code": decision.Code, "message": decision.Message} {
		if value != "" {
			request[name] = value
		}
	}
	if decision.Sandboxes != nil {
		request["sandboxes"] = decision.Sandboxes
	}
	var reply liveAgentReply
	if err := s.callRecordAgent(ctx, ownerID, record, request, &reply); err != nil {
		return false, err
	}
	return reply.Accepted, nil
}

func (s *Service) callRecordAgent(ctx context.Context, ownerID string, record Record, request map[string]any, response any) error {
	agentRuntime, sandbox, err := s.recordRuntime(ctx, ownerID, record)
	if err != nil {
		return err
	}
	request["runtime_incarnation"] = sandbox.RuntimeIncarnation
	return appRuntime.CallAgent(ctx, agentRuntime, sandbox.RuntimeIdentity(), request, response)
}

// recordRuntime resolves the runtime that owns the execution. Its errors
// come before any request is sent.
func (s *Service) recordRuntime(ctx context.Context, ownerID string, record Record) (appRuntime.AgentRuntime, session.Record, error) {
	sandbox, err := s.sessions.Get(ctx, ownerID, record.SessionID)
	if err != nil {
		return nil, session.Record{}, ErrNotFound
	}
	if record.RuntimeIncarnation != "" && sandbox.RuntimeIncarnation != record.RuntimeIncarnation {
		return nil, session.Record{}, ErrInputClosed
	}
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return nil, session.Record{}, ErrUnsupportedRuntime
	}
	return agentRuntime, sandbox, nil
}
