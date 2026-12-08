package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

// relaySession is one relay generation: its identity, its admitted calls,
// the budget they hold and the handlers serving them.
type relaySession struct {
	ctx          context.Context
	cancel       context.CancelFunc
	bridge       AgentBridge
	handler      RelayHandler
	identity     AgentIdentity
	generation   string
	lastSequence int64
	mu           sync.Mutex
	pending      map[string]*relayCall
	used         int
	wg           sync.WaitGroup
}

// relayCall is one admitted request: its charge stays held until its handler
// ended, also after api.cancel (canceled: no reply is sent).
type relayCall struct {
	stop     context.CancelFunc
	charge   int
	canceled bool
}

// close stops every admitted call, waits for its handler and reports how many
// calls the closed generation interrupted.
func (s *relaySession) close() int {
	s.cancel()
	s.mu.Lock()
	count := 0
	for _, call := range s.pending {
		if !call.canceled {
			count++
		}
		call.stop()
	}
	s.mu.Unlock()
	_ = s.bridge.Close()
	s.wg.Wait()
	return count
}

func (s *relaySession) handle(message RelayEnvelope, frameBytes int) error {
	if !s.owns(message) {
		return errors.New("stale relay identity")
	}
	if message.Type == "api.cancel" {
		s.cancelCall(message.RequestID)
		return nil
	}
	deadline, err := s.validate(message)
	if err != nil {
		return err
	}
	// An honest request can expire in transit; it fails alone, never the
	// generation that carries its neighbors.
	if !deadline.After(time.Now()) {
		return rejectRelayRequest(s.ctx, s.bridge, message, "request_timeout")
	}
	return s.admit(message, deadline, relayCharge(frameBytes))
}

// cancelCall stops a canceled request's handler and never sends its reply;
// its charge stays held until the handler ended (serve releases it).
func (s *relaySession) cancelCall(requestID string) {
	s.mu.Lock()
	call := s.pending[requestID]
	if call != nil {
		call.canceled = true
	}
	s.mu.Unlock()
	if call != nil {
		call.stop()
	}
}

// validate rejects malformed, replayed, oversized or far-future requests.
func (s *relaySession) validate(message RelayEnvelope) (time.Time, error) {
	if message.Type != "api.request" || message.RequestID == "" || len(message.RequestID) > maxRelayRequestID || message.Sequence <= s.lastSequence {
		return time.Time{}, errors.New("invalid relay request")
	}
	s.lastSequence = message.Sequence
	if !fitsRelayFrame(message) {
		return time.Time{}, errors.New("relay frame too large")
	}
	deadline := time.UnixMilli(message.Deadline)
	if deadline.After(time.Now().Add(RelayDeadline + relayDeadlineSkew)) {
		return time.Time{}, errors.New("invalid relay deadline")
	}
	return deadline, nil
}
func fitsRelayFrame(message RelayEnvelope) bool {
	encoded, err := json.Marshal(message)
	return err == nil && len(encoded) <= runtimewire.MaxFrameBytes-relayFrameHeadroom
}

// admit starts a handler when the budget holds the request's charge and
// rejects the request before dispatch otherwise.
func (s *relaySession) admit(message RelayEnvelope, deadline time.Time, charge int) error {
	s.mu.Lock()
	if _, duplicate := s.pending[message.RequestID]; duplicate {
		s.mu.Unlock()
		return errors.New("duplicate relay request identity")
	}
	if s.used+charge > RelayBudgetBytes {
		s.mu.Unlock()
		return rejectRelayRequest(s.ctx, s.bridge, message, "relay_overloaded")
	}
	requestCtx, stop := context.WithDeadline(s.ctx, deadline)
	call := &relayCall{stop: stop, charge: charge}
	s.pending[message.RequestID] = call
	s.used += charge
	s.mu.Unlock()
	s.wg.Add(1)
	go s.serve(requestCtx, call, message)
	return nil
}

// serve runs the handler, replies unless the request was canceled, and only
// then releases the call's charge.
func (s *relaySession) serve(ctx context.Context, call *relayCall, message RelayEnvelope) {
	defer s.wg.Done()
	defer call.stop()
	response := s.handler(ctx, message)
	s.mu.Lock()
	canceled := call.canceled
	s.mu.Unlock()
	if !canceled {
		s.reply(message, response)
	}
	s.release(message.RequestID, call)
}

// release frees the call and its charge.
func (s *relaySession) release(requestID string, call *relayCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[requestID] == call {
		delete(s.pending, requestID)
		s.used -= call.charge
	}
}

// A reply that cannot be framed or sent closes this generation; no new
// request inherits its result.
func (s *relaySession) reply(message RelayEnvelope, response json.RawMessage) {
	reply := message
	reply.Type = "api.response"
	reply.Request = nil
	reply.Response = response
	if !fitsRelayFrame(reply) {
		s.cancel()
		return
	}
	sendCtx, cancel := context.WithTimeout(s.ctx, relaySendTimeout)
	defer cancel()
	if err := s.bridge.Send(sendCtx, reply); err != nil {
		s.cancel()
	}
}
