package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceDiagnosticsRetainIndependentOperationIdentities(t *testing.T) {
	next := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	a := Artifact{BuildKey: strings.Repeat("a", 64), Generation: 3, Claimant: "old-build-worker", ExecutionAttempts: 2,
		CapabilityRetryClaimant: "retry-worker", CapabilityRetryGeneration: 7, CapabilityRetryAttempts: 4, CapabilityRetryLeaseExpiresAt: &next, CapabilityRetryNextAttemptAt: &next,
		VerificationRevision: 11, VerificationAttempts: 5, VerificationNextAttemptAt: &next, CleanupAttempts: 6, CleanupNextAttemptAt: &next}
	for operation, want := range map[string]map[string]any{
		"capability_probe":     {"capability_claimant": "retry-worker", "capability_generation": float64(7), "capability_attempt": float64(5), "capability_lease_expires_at": next.Format(time.RFC3339), "capability_next_attempt_at": next.Format(time.RFC3339)},
		"verification_inspect": {"verification_revision": float64(11), "verification_attempt": float64(5), "verification_next_attempt_at": next.Format(time.RFC3339)},
		"cleanup_resources":    {"cleanup_attempt": float64(7), "cleanup_next_attempt_at": next.Format(time.RFC3339)},
	} {
		t.Run(operation, func(t *testing.T) {
			var output bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
			defer slog.SetDefault(previous)
			worker := &Worker{id: "retry-worker", config: WorkerConfig{PollEvery: time.Second}}
			worker.artifactOperation(operation, a).complete(context.Background(), errors.New("PRIVATE_CANARY"))
			var event map[string]any
			if err := json.Unmarshal(output.Bytes(), &event); err != nil {
				t.Fatal(err)
			}
			want["artifact_generation"], want["claimant"], want["attempt"] = float64(3), "old-build-worker", float64(2)
			for key, value := range want {
				if event[key] != value {
					t.Fatalf("%s: got %v want %v", key, event[key], value)
				}
			}
			if strings.Contains(output.String(), "PRIVATE_CANARY") {
				t.Fatal("raw error escaped")
			}
		})
	}
}
