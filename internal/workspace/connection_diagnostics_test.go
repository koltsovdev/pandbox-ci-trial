package workspace

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type failedDiagnosticSource struct{ *memorySource }

func (*failedDiagnosticSource) IntegrationStatus(context.Context, string) (IntegrationStatus, error) {
	return IntegrationStatus{}, errors.New("PRIVATE_PROVIDER_ERROR")
}
func TestWorkspaceDiagnosticFailurePreservesSnapshotDelivery(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	source := &failedDiagnosticSource{&memorySource{}}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 2})
	if err != nil {
		t.Fatal(err)
	}
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	for {
		frame := nextMessage(t, subscription)
		if frame.Type == "snapshot.end" {
			break
		}
	}
	deadline := time.Now().Add(time.Second)
	for {
		manager.mu.Lock()
		owner := manager.owners["owner"]
		done := owner.integrations == nil && owner.snapshot.SourceHealth["integrations"] == "degraded"
		manager.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("read failure not completed")
		}
		time.Sleep(time.Millisecond)
	}
	fresh, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if frame := nextMessage(t, fresh); frame.Type != "snapshot.begin" {
		t.Fatalf("missing snapshot after a source failure: %+v", frame)
	}
	fresh.Close()
	subscription.Close()
	manager.Close()
	output := logs.String()
	for _, field := range []string{"codex_workspace_refresh", "read_failed", "operation_failed", "codex_workspace_subscription", "snapshot", "workspace_sequence", "source_health", "last_observed_at"} {
		if !strings.Contains(output, field) {
			t.Fatalf("missing diagnostic %s", field)
		}
	}
	if strings.Contains(output, "PRIVATE_PROVIDER_ERROR") {
		t.Fatal("raw source error leaked")
	}
}
