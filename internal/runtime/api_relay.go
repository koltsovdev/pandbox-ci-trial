package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

const MaxLogicalChannels = 10 // observation 6, control 2, metadata 1, relay 1
const RelayDeadline = 30 * time.Second

// The relay's byte budget, the same on both sides
// (runtime-agent/src/api-relay.mjs; a test checks they are equal). Each
// admitted request holds its frame's bytes and a response quota until its
// handler ended and its reply was sent or abandoned. The quota is the
// largest physical response frame: escaping can make a frame larger than its
// raw headers and body, never larger than MaxFrameBytes and its length
// prefix. 24 MiB admits about 23 small requests or 14 with a 512 KiB body at
// once. It bounds the counted frames of one sandbox, not memory use, and is
// no amount of frames queued on the transport at once.
const (
	RelayBudgetBytes        = 24 << 20
	RelayResponseQuotaBytes = runtimewire.MaxFrameBytes + 4
)

// relayCharge is the budget one request holds: its request frame's bytes and
// the response quota.
func relayCharge(requestFrameBytes int) int { return requestFrameBytes + RelayResponseQuotaBytes }

const (
	relayOpenTimeout = 10 * time.Second
	relaySendTimeout = 3 * time.Second
	// Room for the enclosing logical-channel metadata and framing.
	relayFrameHeadroom = 2048
	maxRelayRequestID  = 128
	// Tolerated clock difference for a deadline set by the Sandbox.
	relayDeadlineSkew = time.Second
)

type relayPurposeKey struct{}

func RelayContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, relayPurposeKey{}, true)
}
func IsRelayContext(ctx context.Context) bool {
	value, _ := ctx.Value(relayPurposeKey{}).(bool)
	return value
}

// RelayEnvelope carries correlation and cancellation independently of HTTP.
// A new generation never replays requests from a previous channel.
type RelayEnvelope struct {
	Type        string          `json:"type"`
	Reason      string          `json:"reason,omitempty"`
	Outcome     string          `json:"outcome,omitempty"`
	RequestID   string          `json:"request_id"`
	SandboxID   string          `json:"sandbox_id"`
	Incarnation string          `json:"runtime_incarnation"`
	Generation  string          `json:"relay_generation"`
	Sequence    int64           `json:"sequence,omitempty"`
	Deadline    int64           `json:"deadline_unix_ms,omitempty"`
	Request     json.RawMessage `json:"request,omitempty"`
	Response    json.RawMessage `json:"response,omitempty"`
}
type RelayHandler func(context.Context, RelayEnvelope) json.RawMessage

// ServeAPIRelay opens one relay generation and serves it until the channel or
// ctx ends. A protocol violation closes the generation.
func ServeAPIRelay(ctx context.Context, bridge AgentBridge, handler RelayHandler, observe func(string, string, string, int)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	session := &relaySession{ctx: ctx, cancel: cancel, bridge: bridge, handler: handler, identity: bridge.Identity(), generation: NewRequestID("relay"), pending: map[string]*relayCall{}}
	if err := session.open(); err != nil {
		return err
	}
	observe("api_relay_connected", "connected", session.generation, 0)
	defer func() {
		observe("api_relay_disconnected", "transport_closed", session.generation, session.close())
	}()
	for {
		// The frame as received: its size is the request's charge.
		var raw json.RawMessage
		if err := bridge.Receive(ctx, &raw); err != nil {
			return err
		}
		var message RelayEnvelope
		if err := json.Unmarshal(raw, &message); err != nil {
			return err
		}
		if err := session.handle(message, len(raw)); err != nil {
			return err
		}
	}
}

// open subscribes this generation and waits for the Sandbox acknowledgement.
func (s *relaySession) open() error {
	opening, cancel := context.WithTimeout(s.ctx, relayOpenTimeout)
	defer cancel()
	if err := s.bridge.Send(opening, s.envelope("api.subscribe", s.generation)); err != nil {
		return err
	}
	var ready RelayEnvelope
	if err := s.bridge.Receive(opening, &ready); err != nil {
		return err
	}
	if ready.Type != "api.ready" || !s.owns(ready) {
		return errors.New("invalid relay acknowledgement")
	}
	return nil
}
func (s *relaySession) envelope(kind, requestID string) RelayEnvelope {
	return RelayEnvelope{Type: kind, RequestID: requestID, SandboxID: s.identity.SessionID, Incarnation: s.identity.Incarnation, Generation: s.generation}
}
func (s *relaySession) owns(message RelayEnvelope) bool {
	return message.Generation == s.generation && message.Incarnation == s.identity.Incarnation && message.SandboxID == s.identity.SessionID
}

// rejectRelayRequest answers one request that was never handed to the handler.
func rejectRelayRequest(ctx context.Context, bridge AgentBridge, message RelayEnvelope, reason string) error {
	rejected := message
	rejected.Type = "api.rejected"
	rejected.Request = nil
	rejected.Reason = reason
	rejected.Outcome = "not_dispatched"
	sendCtx, cancel := context.WithTimeout(ctx, relaySendTimeout)
	defer cancel()
	return bridge.Send(sendCtx, rejected)
}
