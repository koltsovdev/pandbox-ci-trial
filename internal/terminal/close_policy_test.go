package terminal

import (
	"errors"
	"testing"
	"time"
)

func TestLastTabQuestionOnceForConcurrentClosesAndRetries(t *testing.T) {
	service, _, _, repository := policyFixture(t)
	first, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "two"})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan CloseOperation, 2)
	failures := make(chan error, 2)
	for _, id := range []string{first.ID, second.ID} {
		go func() {
			_, op, e := service.CloseTab(t.Context(), "owner", id, "close-"+id, false)
			results <- op
			failures <- e
		}()
	}
	questions := 0
	for range 2 {
		op := <-results
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
		if op.State == "question" {
			questions++
		}
		if op.State != "question" && op.State != "closed" {
			t.Fatalf("close=%+v", op)
		}
	}
	if questions != 1 {
		t.Fatalf("questions=%d", questions)
	}
	for _, id := range []string{first.ID, second.ID} {
		_, op, e := service.CloseTab(t.Context(), "owner", id, "retry-key", false)
		if e != nil {
			t.Fatal(e)
		}
		if op.State == "question" {
			if _, e := service.AnswerClose(t.Context(), "another-owner", "session", op.ID, "delete"); !errors.Is(e, ErrNotFound) {
				t.Fatalf("ownership: %v", e)
			}
			kept, e := service.AnswerClose(t.Context(), "owner", "session", op.ID, "keep")
			if e != nil || kept.State != "kept" {
				t.Fatalf("keep=%+v %v", kept, e)
			}
			repeated, e := service.AnswerClose(t.Context(), "owner", "session", op.ID, "keep")
			if e != nil || repeated.State != "kept" {
				t.Fatalf("repeated=%+v %v", repeated, e)
			}
		}
	}
	if len(repository.operations) != 2 {
		t.Fatal("retry created another operation")
	}
	// Keeping is not remembered: a newly opened last tab asks again.
	third, e := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "three"})
	if e != nil {
		t.Fatal(e)
	}
	_, op, e := service.CloseTab(t.Context(), "owner", third.ID, "close-three", false)
	if e != nil || op.State != "question" {
		t.Fatalf("next close=%+v %v", op, e)
	}
}

func TestAnswerCannotDeleteTabsOpenedAfterQuestion(t *testing.T) {
	service, _, _, _ := policyFixture(t)
	tab, e := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "one"})
	if e != nil {
		t.Fatal(e)
	}
	_, op, e := service.CloseTab(t.Context(), "owner", tab.ID, "close-one", false)
	if e != nil {
		t.Fatal(e)
	}
	_, e = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "two"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = service.AnswerClose(t.Context(), "owner", "session", op.ID, "delete"); !errors.Is(e, ErrConflict) {
		t.Fatalf("stale answer=%v", e)
	}
}

func TestReconciliationPreservesFirstClosedAt(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	tab, e := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "one"})
	if e != nil {
		t.Fatal(e)
	}
	tab, e = service.Close(t.Context(), "owner", tab.ID, "close", false)
	if e != nil {
		t.Fatal(e)
	}
	original := *tab.ClosedAt
	service.now = func() time.Time { return original.Add(24 * time.Hour) }
	runtime.mu.Lock()
	remote := runtime.terminals[tab.ID]
	runtime.mu.Unlock()
	reconciled, e := service.apply(t.Context(), tab, remote)
	if e != nil {
		t.Fatal(e)
	}
	if reconciled.ClosedAt == nil || !reconciled.ClosedAt.Equal(original) {
		t.Fatalf("closed_at changed: %v -> %v", original, reconciled.ClosedAt)
	}
}
