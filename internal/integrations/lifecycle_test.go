package integrations

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

func TestCodexLoginReadModelDoesNotConvertLegacyExecutionToTerminal(t *testing.T) {
	metadata := codexConnectionMetadata{
		Generation:       "legacy-generation",
		Phase:            connectionAuthorizing,
		LoginExecutionID: "legacy-managed-execution",
	}
	legacy := codexLoginFlowReadModel(metadata)
	if legacy.TerminalID != "" {
		t.Fatalf("legacy managed execution exposed as terminal %q", legacy.TerminalID)
	}
	if !legacy.RestartRequired {
		t.Fatal("unfinished legacy login did not require an explicit restart")
	}
	metadata.LoginTransport = codexLoginTransportTerminalV1
	current := codexLoginFlowReadModel(metadata)
	if current.TerminalID != metadata.LoginExecutionID {
		t.Fatalf("terminal id=%q, want %q", current.TerminalID, metadata.LoginExecutionID)
	}
	if current.RestartRequired {
		t.Fatal("current terminal login unexpectedly requires restart")
	}
}

func TestNormalizeCodexConnectionPreservesOnlyProvenLegacyState(t *testing.T) {
	tests := []struct {
		name       string
		metadata   codexConnectionMetadata
		phase      codexConnectionPhase
		step       codexConnectionStep
		acceptance string
		reason     string
	}{
		{
			name: "accepted owner", metadata: codexConnectionMetadata{Generation: "accepted", SessionID: "login-accepted", ContainerID: "container", Acceptance: codexAcceptanceAccepted},
			phase: connectionActive, step: stepVerifyAndAccept, acceptance: codexAcceptanceAccepted,
		},
		{
			name: "closing owner", metadata: codexConnectionMetadata{Generation: "closing", SessionID: "login-closing", ContainerID: "container", Closing: true, CloseOperationID: "close"},
			phase: connectionClosing, step: stepRevokeProjection,
		},
		{
			name: "pending ready owner", metadata: codexConnectionMetadata{Generation: "pending", SessionID: "login-pending", ContainerID: "container", Acceptance: codexAcceptancePending},
			phase: connectionVerifying, step: stepVerifyAndAccept, acceptance: codexAcceptancePending,
		},
		{
			name: "missing legacy identity", metadata: codexConnectionMetadata{Generation: "missing", SessionID: "login-missing", Acceptance: codexAcceptancePending},
			phase: connectionFailed, step: stepEnsureContainer, acceptance: codexAcceptancePending, reason: "owner_missing",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := normalizeCodexConnection(test.metadata)
			if got.SchemaVersion != codexConnectionSchemaVersion || got.Revision != 1 || got.OperationID != test.metadata.Generation || got.Phase != test.phase || got.Step != test.step || got.Acceptance != test.acceptance || got.Retry.Reason != test.reason {
				t.Fatalf("normalized metadata = %+v", got)
			}
		})
	}
}

func TestNormalizeCodexConnectionDoesNotRewriteCurrentSchema(t *testing.T) {
	original := codexConnectionMetadata{SchemaVersion: codexConnectionSchemaVersion, Revision: 17, Generation: "current", SessionID: "login-current", Phase: connectionProvisioning, Step: stepObserveTools, Acceptance: codexAcceptancePending}
	if got := normalizeCodexConnection(original); got.Revision != original.Revision || got.Phase != original.Phase || got.Step != original.Step {
		t.Fatalf("current lifecycle was rewritten: before=%+v after=%+v", original, got)
	}
}

func TestStaleManagerCannotAdvanceClaimedCodexLifecycle(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetManagerGeneration(1); err != nil {
		t.Fatal(err)
	}
	metadata := codexConnectionMetadata{
		SchemaVersion: codexConnectionSchemaVersion, Revision: 4, ManagerGeneration: 2,
		Phase: connectionProvisioning, Step: stepEnsureContainer, OperationID: "operation",
		Generation: "generation", SessionID: "login-generation", Acceptance: codexAcceptancePending,
	}
	if _, outcome, err := service.connections.create(context.Background(), "owner", metadata); err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("seed lifecycle = %v, %v", outcome, err)
	}
	state := &flowState{ownerID: "owner", authGeneration: "generation", sandboxID: "login-generation"}
	if _, err := service.transitionCodexConnection(context.Background(), state, connectionProvisioning, stepEnsureContainer, func(next *codexConnectionMetadata) {
		next.ContainerID = "late-container"
	}); !errors.Is(err, errCodexLifecycleChanged) {
		t.Fatalf("stale manager transition error = %v", err)
	}
	stored, err := service.connections.load(context.Background(), "owner")
	if err != nil || stored.Metadata.ContainerID != "" || stored.Metadata.Revision != 4 || stored.Metadata.ManagerGeneration != 2 {
		t.Fatalf("stale manager changed lifecycle: %+v, %v", stored.Metadata, err)
	}
}
