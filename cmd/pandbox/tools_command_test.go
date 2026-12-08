package main

import (
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestToolsReconcileOutcome(t *testing.T) {
	tests := []struct {
		name    string
		state   tools.WorkerState
		done    bool
		errText string
	}{
		{
			name:  "both targets ready",
			state: tools.WorkerState{CompletedRevision: 4, TargetBuildKeys: []string{"codex", "glab"}},
			done:  true,
		},
		{
			name: "completed revision ignores failure selected by next revision",
			state: tools.WorkerState{
				RequestedRevision: 5,
				CompletedRevision: 4,
				TargetBuildKeys:   []string{"next-codex", "next-glab"},
				Targets: []tools.Artifact{{
					Tool: "codex", Version: "0.158.0", Status: tools.ArtifactFailed,
					LastFailure: &tools.Failure{Code: "auth_probe_failed", Message: "next revision failed"},
				}},
			},
			done: true,
		},
		{
			name: "completed revision survives targets cleared by next request",
			state: tools.WorkerState{
				RequestedRevision: 5,
				CompletedRevision: 4,
			},
			done: true,
		},
		{
			name: "building target keeps waiting",
			state: tools.WorkerState{
				CompletedRevision: 3,
				TargetBuildKeys:   []string{"codex", "glab"},
				Targets:           []tools.Artifact{{Tool: "codex", Version: "0.157.0", Status: tools.ArtifactBuilding}},
			},
		},
		{
			name: "permanently failed target stops waiting",
			state: tools.WorkerState{
				CompletedRevision: 3,
				TargetBuildKeys:   []string{"codex", "glab"},
				Targets: []tools.Artifact{{
					Tool: "codex", Version: "0.157.0", Status: tools.ArtifactFailed,
					LastFailure: &tools.Failure{Code: "auth_probe_failed", Message: "compatibility probe rejected the artifact"},
				}},
			},
			errText: "required tool codex 0.157.0 failed: compatibility probe rejected the artifact (auth_probe_failed)",
		},
		{
			name: "configuration failure stops waiting",
			state: tools.WorkerState{
				Status:      "blocked",
				LastFailure: &tools.Failure{Class: tools.FailureConfiguration, Code: "bad_config", Message: "invalid worker configuration"},
			},
			errText: "builder blocked: invalid worker configuration (bad_config)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done, err := toolsReconcileOutcome(tt.state, 4)
			if done != tt.done {
				t.Fatalf("done = %v, want %v", done, tt.done)
			}
			if tt.errText == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.errText != "" && (err == nil || !strings.Contains(err.Error(), tt.errText)) {
				t.Fatalf("error = %v, want %q", err, tt.errText)
			}
		})
	}
}
