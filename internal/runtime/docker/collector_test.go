package docker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
)

// collectorAdapter keeps the production Docker inventory implementation and
// replaces only the authenticated wire transport. This protects the adapter /
// collector contract: Docker labels do not contain a runtime incarnation.
type collectorAdapter struct {
	*Runtime
	opens atomic.Int32
}

func (r *collectorAdapter) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.opens.Add(1)
	return &dockerDiagnosticsBridge{}, nil
}

type dockerDiagnosticsBridge struct{ requestID string }

func (*dockerDiagnosticsBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(),
		InstallationID: "test-installation", SessionID: "session-1",
		Role: appRuntime.RoleWorkspace, Incarnation: "runtime-live",
	}
}

func (*dockerDiagnosticsBridge) Close() error { return nil }

func (b *dockerDiagnosticsBridge) Send(_ context.Context, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var message map[string]any
	if err := json.Unmarshal(encoded, &message); err != nil {
		return err
	}
	b.requestID, _ = message["request_id"].(string)
	return nil
}

func (b *dockerDiagnosticsBridge) Receive(_ context.Context, value any) error {
	encoded, err := json.Marshal(map[string]any{
		"type": "runtime.diagnostics.result", "request_id": b.requestID,
		"audit": map[string]any{
			"earliest_sequence": 1, "latest_sequence": 1, "through_sequence": 1,
			"next_sequence": 1, "has_more": false,
			"events": []map[string]any{{"action": "terminal_started", "resource_type": "terminal", "resource_id": "terminal-1", "sequence": 1, "outcome": "accepted"}},
		},
		"metrics": map[string]any{"active_terminals": 1},
	})
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, value)
}

func TestDockerInventoryFeedsRuntimeDiagnosticsCollector(t *testing.T) {
	engine := &failureEngine{listed: []containertypes.Summary{{
		ID: "container-1", State: containertypes.StateRunning,
		Labels: map[string]string{
			managedLabel: "true", installationLabel: "test-installation",
			sessionLabel: "session-1", roleLabel: workspaceRole,
			runtimeProtocolLabel: appRuntime.AgentProtocolV1,
			runtimeContractLabel: appRuntime.CurrentContractDigest(),
		},
	}}}
	runtime := &collectorAdapter{Runtime: &Runtime{engine: engine, installationID: "test-installation"}}
	inventory, err := runtime.ListManaged(context.Background())
	if err != nil || len(inventory) != 1 {
		t.Fatalf("ListManaged() = %+v, %v", inventory, err)
	}
	if inventory[0].RuntimeIncarnation != "" {
		t.Fatalf("Docker inventory unexpectedly supplied agent incarnation %q", inventory[0].RuntimeIncarnation)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := observability.NewRecorder(logger, "test-installation")
	collector, err := observability.NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot := recorder.Snapshot()
	if runtime.opens.Load() != 1 || snapshot.RuntimeIncarnations != 1 || snapshot.Runtime.ActiveTerminals != 1 || snapshot.AuditEventsTotal != 1 {
		t.Fatalf("supported Docker runtime was not collected: opens=%d snapshot=%+v", runtime.opens.Load(), snapshot)
	}
}
