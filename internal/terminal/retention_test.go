package terminal

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type retainedTerminalRuntime struct {
	terminalAgentRuntime
	calls int
}

func (r *retainedTerminalRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.calls++
	return nil, appRuntime.ErrUnsupportedRuntime
}

func TestRetainedTerminalCloseRequiresProofAndRecoversEndedRelease(t *testing.T) {
	for _, state := range []State{StateStopping, StateEnded} {
		t.Run(string(state), func(t *testing.T) {
			rt := &retainedTerminalRuntime{}
			sandbox := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateIncompatible, Lifecycle: session.NewLifecycle("session", time.Now())}
			sandbox.Lifecycle.Incompatibility = &session.IncompatibilityLifecycle{Step: session.StepStopWorkspace}
			sr := &terminalSessionRepository{record: sandbox}
			sessions, _ := session.NewService(sr, rt, terminalProvisioner{}, terminalImages{})
			records := &terminalRepository{records: map[string]Record{
				"pending":  {ID: "pending", OwnerID: "owner", SessionID: "session", Generation: 1, State: state, CloseOperationID: "original-close", RuntimeIncarnation: "old"},
				"neighbor": {ID: "neighbor", OwnerID: "owner", SessionID: "other", Generation: 1, State: StateRunning},
			}}
			service, err := NewService(t.Context(), records, sessions, rt, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Shutdown()
			failed := sandbox
			failed.Status = session.StateFailed
			failed.CleanupPending = true
			failed.Lifecycle.Incompatibility = nil
			sr.record = failed
			if err = service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err = service.RecoverSession(t.Context(), failed); err != nil {
				t.Fatal(err)
			}
			gotBefore, _ := records.TerminalByID(t.Context(), "pending")
			if gotBefore.ClosedAt != nil || gotBefore.State != state || rt.calls != 0 {
				t.Fatal("old failed record released pending Close before lifecycle observation")
			}
			sr.record = sandbox
			if err = service.RecoverSession(t.Context(), sandbox); err != nil {
				t.Fatal(err)
			}
			got, _ := records.TerminalByID(t.Context(), "pending")
			if got.ClosedAt != nil || rt.calls != 0 {
				t.Fatalf("released before stop proof: %+v calls=%d", got, rt.calls)
			}
			now := time.Now()
			sandbox.Lifecycle.Incompatibility.WorkspaceStoppedAt = &now
			sr.record = sandbox
			if err = service.RecoverSession(t.Context(), sandbox); err != nil {
				t.Fatal(err)
			}
			got, _ = service.Close(t.Context(), "owner", "pending", "original-close", false)
			neighbor, _ := records.TerminalByID(t.Context(), "neighbor")
			if got.State != StateEnded || got.ClosedAt == nil || got.EndReason != EndRuntimeIncompatible || got.ExitCode != nil || got.CloseOperationID != "original-close" || rt.calls != 0 || neighbor.State != StateRunning {
				t.Fatalf("completion=%+v neighbor=%+v guest calls=%d", got, neighbor, rt.calls)
			}
		})
	}
}

func TestFinishStoppedLoginTerminalRejectsOtherGeneration(t *testing.T) {
	service, repo, _ := newTerminalService(t)
	defer service.Shutdown()
	repo.records["login"] = Record{ID: "login", OwnerID: "owner", SessionID: "login-owner", Purpose: PurposeCodexLogin, TargetGeneration: "new-generation", Generation: 1, State: StateRunning}
	if err := service.FinishStoppedCommand(t.Context(), StoppedLoginCommand{
		OwnerID: "owner", ID: "login", Generation: "old-generation", OperationID: "old-close", Reason: EndRuntimeIncompatible,
	}); err != ErrNotFound {
		t.Fatalf("stale finish=%v", err)
	}
	got, _ := repo.TerminalByID(t.Context(), "login")
	if got.State != StateRunning || got.CloseOperationID != "" {
		t.Fatal("stale cleaner closed new login")
	}
}

func TestConfirmedDeletionCompletesRetainedCloseBeforeStopCommit(t *testing.T) {
	service, repo, _ := newTerminalService(t)
	defer service.Shutdown()
	repo.records["pending"] = Record{ID: "pending", OwnerID: "owner", SessionID: "session", Generation: 1, State: StateStopping, CloseOperationID: "close"}
	sandbox := session.Record{ID: "session", OwnerID: "owner", Status: session.StateDeleted, Lifecycle: session.NewLifecycle("session", time.Now())}
	sandbox.Lifecycle.Incompatibility = &session.IncompatibilityLifecycle{Step: session.StepStopWorkspace}
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	got, _ := repo.TerminalByID(t.Context(), "pending")
	if got.State != StateEnded || got.ClosedAt == nil || got.ExitCode != nil {
		t.Fatalf("confirmed removal did not release pending Close: %+v", got)
	}
}
