package session

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type sessionAPIRelay struct {
	connections *apiconnections.Service
	http        *apiconnections.HTTP
	mu          sync.Mutex
	owners      map[string]*apiRelayOwner
	wg          sync.WaitGroup
	stopping    bool
}
type apiRelayOwner struct {
	incarnation string
	cancel      context.CancelFunc
}

func (s *Service) SetAPIConnections(connections *apiconnections.Service) {
	s.apiConnections = connections
}
func (c *Controller) SetAPIConnections(connections *apiconnections.Service, http *apiconnections.HTTP) {
	c.apiRelay = &sessionAPIRelay{connections: connections, http: http, owners: map[string]*apiRelayOwner{}}
}
func relayEligible(record Record) bool {
	return record.Status == StateReady && record.RuntimeReachable && record.RuntimeIncarnation != "" && len(record.APIConnectionIDs) > 0 && record.Lifecycle.PendingDelete == nil && record.Lifecycle.Delete == nil
}
func (c *Controller) stopUnavailableAPIRelay(record Record) {
	if c.apiRelay == nil {
		return
	}
	state := c.apiRelay
	state.mu.Lock()
	defer state.mu.Unlock()
	if owner := state.owners[record.ID]; owner != nil && (!relayEligible(record) || owner.incarnation != record.RuntimeIncarnation) {
		owner.cancel()
	}
}
func (c *Controller) ensureAPIRelay(record Record) {
	if c.apiRelay == nil || !relayEligible(record) || c.ctx.Err() != nil {
		return
	}
	state := c.apiRelay
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stopping || state.owners[record.ID] != nil || c.ctx.Err() != nil {
		return
	}
	agent, ok := c.sandbox.(appRuntime.AgentRuntime)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	owner := &apiRelayOwner{incarnation: record.RuntimeIncarnation, cancel: cancel}
	state.owners[record.ID] = owner
	state.wg.Add(1)
	go func() {
		defer state.wg.Done()
		defer cancel()
		defer func() {
			state.mu.Lock()
			if state.owners[record.ID] == owner {
				delete(state.owners, record.ID)
			}
			state.mu.Unlock()
		}()
		c.runAPIRelay(ctx, agent, record)
	}()
}
func (c *Controller) runAPIRelay(ctx context.Context, agent appRuntime.AgentRuntime, record Record) {
	failures := 0
	for ctx.Err() == nil {
		bridge, err := agent.OpenAgent(appRuntime.RelayContext(ctx), workspaceIdentity(record))
		if err == nil {
			_ = appRuntime.ServeAPIRelay(ctx, bridge, func(requestCtx context.Context, message appRuntime.RelayEnvelope) json.RawMessage {
				response := c.serveAPIRequest(requestCtx, record, message)
				encoded, _ := json.Marshal(response)
				return encoded
			}, func(event, reason, generation string, pending int) {
				if event == "api_relay_disconnected" && !c.apiRelay.http.Authority() {
					reason = "authority_lost"
				}
				if event == "api_relay_connected" {
					failures = 0
				}
				c.logger.Info("API relay", "relay_generation", generation, "event", event, "sandbox_id", record.ID, "runtime_incarnation", record.RuntimeIncarnation, "reason_code", reason, "pending_interrupted", pending)
			})
			_ = bridge.Close()
		}
		if ctx.Err() != nil {
			return
		}
		// No payload or raw transport error is logged: only bounded diagnostics.
		failures++
		c.logger.Info("API relay recovery", "event", "api_relay_reconnect_result", "sandbox_id", record.ID, "runtime_incarnation", record.RuntimeIncarnation, "reason_code", "relay_unavailable", "outcome", "retrying", "attempt", failures)
		timer := time.NewTimer(time.Duration(float64(min(time.Second*time.Duration(1<<min(failures, 5)), 30*time.Second)) * (0.8 + rand.Float64()*0.2)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		loadCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		current, loadErr := c.repository.SessionByID(loadCtx, record.ID)
		cancel()
		if loadErr == nil && (!relayEligible(current) || current.RuntimeIncarnation != record.RuntimeIncarnation) {
			return
		}
	}
}
func (c *Controller) serveAPIRequest(ctx context.Context, expected Record, message appRuntime.RelayEnvelope) apiconnections.Response {
	current, err := c.repository.SessionByID(ctx, expected.ID)
	if err != nil || !relayEligible(current) || current.Lifecycle.OwnerGeneration != c.generation || current.RuntimeIncarnation != expected.RuntimeIncarnation || current.ContainerID != expected.ContainerID {
		return apiconnections.Failure(403, "sandbox_unavailable", "not_dispatched")
	}
	var input apiconnections.Request
	decoderErr := json.Unmarshal(message.Request, &input)
	if decoderErr != nil {
		return apiconnections.Failure(400, "invalid_request", "not_dispatched")
	}
	return c.apiRelay.http.Do(ctx, apiconnections.RequestIdentity{RequestID: message.RequestID, SandboxID: current.ID, Incarnation: current.RuntimeIncarnation, RelayGeneration: message.Generation}, current.APIConnectionIDs, input)
}
func (c *Controller) closeAPIRelays() {
	if c.apiRelay != nil {
		c.apiRelay.mu.Lock()
		c.apiRelay.stopping = true
		for _, owner := range c.apiRelay.owners {
			owner.cancel()
		}
		c.apiRelay.mu.Unlock()
		c.apiRelay.wg.Wait()
	}
}
