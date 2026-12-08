package execution

import (
	"context"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Ordinary root completion remains independent of descendant ownership. GET
// refreshes the final attempt's drain metadata just as for other executions.
func (s *Service) refreshProviderResources(ctx context.Context, r Record) (Record, error) {
	if !r.Status.Terminal() || r.ResourceState == "drained" {
		return r, nil
	}
	ctx, cancel := context.WithTimeout(ctx, providerResourceRefreshTimeout)
	defer cancel()
	sandbox, err := s.sessions.Get(ctx, r.OwnerID, r.SessionID)
	if err != nil {
		return r, nil
	}
	if outputSourceLost(r, sandbox) {
		return s.persistUnavailableOutput(ctx, r, "output_source_lost")
	}
	process := providerProcess(r)
	request := map[string]any{"type": "execution.inspect", "request_id": appRuntime.NewRequestID("provider-resources"), "runtime_incarnation": r.RuntimeIncarnation, "execution_id": process.ID}
	var response agentExecutionResponse
	if err = appRuntime.CallAgent(ctx, s.runtime.(appRuntime.AgentRuntime), sandbox.RuntimeIdentity(), request, &response); err != nil {
		return r, nil
	}
	remote := response.Execution
	if remote.ID != process.ID || remote.RuntimeIncarnation != r.RuntimeIncarnation || remote.ResourceState == r.ResourceState {
		return r, nil
	}
	fields := map[string]any{"resource_state": remote.ResourceState}
	if remote.ResourceEndedAt != nil {
		fields["resource_ended_at"] = *remote.ResourceEndedAt
	}
	if updated, err := s.updateExecution(ctx, r.ID, r.Status, r.Status, fields); err == nil && updated {
		return s.repository.ExecutionByID(ctx, r.ID)
	}
	return r, nil
}
