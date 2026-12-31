package tools

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestPythonReasonsSurviveVerifierTranslationAndDurableFailure(t *testing.T) {
	for _, reason := range []string{"workspace_python_timeout", "workspace_python_identity_invalid", "workspace_python_scratch_invalid", "workspace_python_interpreter_missing", "workspace_python_interpreter_failed", "workspace_python_version_mismatch", "workspace_python_pip_unavailable", "workspace_python_ssl_unavailable", "workspace_python_venv_unavailable"} {
		t.Run(reason, func(t *testing.T) {
			for _, status := range []string{"failed", "probe_error"} {
				translated := workspaceCheckFailure(WorkspaceCheck{Status: status, ReasonCode: reason, Reason: "Python verification failed"})
				durable := classifyFailure(translated, "fallback", Artifact{BuildKey: strings.Repeat("a", 64), Generation: 7})
				if durable.Code != reason || durable.Stage != "workspace_verification" || durable.Generation != 7 {
					t.Fatalf("reason lost: %+v", durable)
				}
				if status == "probe_error" && durable.Class != FailureInfrastructure {
					t.Fatalf("retry class lost: %+v", durable)
				}
			}
		})
	}
}

func TestClaudeProbeTimingIsRetriedAndMismatchIsIncompatible(t *testing.T) {
	const reason = "Claude 2.1.316: Claude artifact behavior could not be verified: TUI fixture did not complete within 10s"
	timing := classifyFailure(workspaceCheckFailure(WorkspaceCheck{Status: "probe_error", ReasonCode: "workspace_claude_probe_timeout", Reason: reason}), "fallback", Artifact{})
	if timing.Class != FailureInfrastructure || timing.Code != "workspace_claude_probe_timeout" || timing.Message != reason {
		t.Fatalf("timing failure was not temporary: %+v", timing)
	}
	mismatch := classifyFailure(workspaceCheckFailure(WorkspaceCheck{Status: "failed", ReasonCode: "workspace_claude_behavior_mismatch", Reason: "Claude 9: Claude artifact behavior could not be verified: resume changed identity"}), "fallback", Artifact{})
	if mismatch.Class != FailureCompatibility || mismatch.Code != "workspace_claude_behavior_mismatch" || !strings.Contains(mismatch.Message, "resume changed identity") {
		t.Fatalf("behavior mismatch lost its cause: %+v", mismatch)
	}
}

type failureMessageRepo struct {
	workerRepositoryStub
	recorded Failure
}

func (r *failureMessageRepo) RecordArtifactFailure(_ context.Context, _, _ string, _ int64, failure Failure) (bool, error) {
	r.recorded = failure
	return true, nil
}

func TestAttemptFailureEventCarriesSanitizedProbeCause(t *testing.T) {
	repository := &failureMessageRepo{}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, builderStub{}, WorkerConfig{Service: ServiceConfig{BaseImage: "base"}})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	cause := "Claude 2.1.316: Claude artifact behavior could not be verified: CLI command failed: -p exit=1 token=PRIVATE_CANARY"
	check := WorkspaceCheck{Status: "failed", ReasonCode: "workspace_claude_behavior_mismatch", Reason: cause}
	if _, err := worker.failArtifact(t.Context(), Artifact{BuildKey: strings.Repeat("a", 64), Generation: 2}, workspaceCheckFailure(check)); err != nil {
		t.Fatal(err)
	}
	if repository.recorded.Message != cause {
		t.Fatalf("persisted message is not the probe cause: %q", repository.recorded.Message)
	}
	raw := logs.String()
	if !strings.Contains(raw, `"event":"artifact_attempt_failed"`) || !strings.Contains(raw, `"failure_message":"Claude 2.1.316: Claude artifact behavior could not be verified: CLI command failed: -p exit=1 token=[redacted]"`) || strings.Contains(raw, "PRIVATE_CANARY") {
		t.Fatal(raw)
	}
}
