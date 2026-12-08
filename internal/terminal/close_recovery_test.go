package terminal

import (
	"context"
	"errors"
	"testing"
	"time"
)

func runRecoveryPass(t *testing.T, service *Service, repository *policyRepository, id string, want CloseState) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); service.RunCloseRecovery(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.After(time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		op, err := repository.LoadTabClose(t.Context(), id)
		if err == nil && op.State == want {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("recovery state=%s err=%v, want %s", op.State, err, want)
		case <-ticker.C:
		}
	}
}

func TestAcceptedCloseRecoversOriginalForceIntent(t *testing.T) {
	service, _, _, repository := policyFixture(t)
	runtime := service.runtime.(*terminalAgentRuntime)
	tab, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open"})
	if err != nil {
		t.Fatal(err)
	}
	runtime.failTerminate.Store(true)
	_, pending, err := service.CloseTab(t.Context(), "owner", tab.ID, "original-close", true)
	if err != nil || pending.State != CloseClosing || !pending.Force {
		t.Fatalf("accepted=%+v %v", pending, err)
	}
	runtime.failTerminate.Store(false)
	runRecoveryPass(t, service, repository, pending.ID, CloseQuestion)
	if !runtime.lastTerminateForce.Load() {
		t.Fatal("recovery lost the accepted force intent")
	}
	closed, err := service.Get(t.Context(), "owner", tab.ID)
	if err != nil || closed.ClosedAt == nil || closed.CloseOperationID != "original-close" {
		t.Fatalf("recovered=%+v %v", closed, err)
	}
}

func TestDefinitiveCloseRejectionDoesNotRecoverOrBlockOpening(t *testing.T) {
	service, _, _, repository := policyFixture(t)
	tab, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open"})
	if err != nil {
		t.Fatal(err)
	}
	// Another accepted process close owns the terminal. The policy request must
	// reject this key definitively rather than execute it later in recovery.
	if _, err = service.update(t.Context(), tab.ID, tab.State, map[string]any{"close_operation_id": "other-close"}); err != nil {
		t.Fatal(err)
	}
	_, failed, err := service.CloseTab(t.Context(), "owner", tab.ID, "conflicting-close", false)
	if !errors.Is(err, ErrConflict) || failed.State != CloseFailed {
		t.Fatalf("rejected=%+v %v", failed, err)
	}
	pending, err := repository.PendingTabCloses(t.Context(), CloseFilter{})
	if err != nil || len(pending) != 0 {
		t.Fatalf("rejected operation selected for recovery: %+v %v", pending, err)
	}
	service.recoverCloseOperations(t.Context())
	persisted, _ := repository.LoadTabClose(t.Context(), failed.ID)
	if persisted.State != CloseFailed {
		t.Fatal("recovery resumed a rejected close")
	}
	if _, err = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "sibling"}); err != nil {
		t.Fatalf("rejection retained open fence: %v", err)
	}
	// A deliberate new close using the process's actual key can retry.
	_, retried, err := service.CloseTab(t.Context(), "owner", tab.ID, "other-close", false)
	if err != nil || retried.State != CloseClosed {
		t.Fatalf("explicit retry=%+v %v", retried, err)
	}
}
