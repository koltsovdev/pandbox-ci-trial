package terminal

import (
	"context"
	"errors"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestHeadlessCloseRechecksAuthorizationInsideWorkspaceGate(t *testing.T) {
	service, _, _, repository := policyFixture(t)
	runtime := service.runtime.(*terminalAgentRuntime)
	sessions, err := session.NewService(&terminalSessionRepository{record: session.Record{
		ID: "session", OwnerID: "owner", LaunchMode: session.LaunchHeadless,
	}}, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service.sessions = sessions
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	release, _, err := service.HoldSessionForConversation(ctx, "owner", "session")
	if err != nil || release == nil {
		t.Fatalf("transfer could not hold the gate: %v", err)
	}
	revoked := make(chan struct{})
	checked := make(chan struct{})
	result := make(chan error, 1)
	stale := errors.New("the chat generation changed")
	go func() {
		_, err := service.CloseHeadlessAuthorized(ctx, "owner", "session", "old-close", func(context.Context) error {
			close(checked)
			select {
			case <-revoked:
				return stale
			default:
				return nil
			}
		})
		result <- err
	}()
	for {
		service.openGateMu.Lock()
		refs := service.openGates["workspace\x00owner\x00session"].refs
		service.openGateMu.Unlock()
		if refs == 2 {
			break
		}
		select {
		case <-checked:
			release()
			t.Fatal("close checked the chat before acquiring the gate")
		case <-ctx.Done():
			release()
			t.Fatal("close did not wait on the transfer")
		case <-time.After(time.Millisecond):
		}
	}
	close(revoked)
	release()
	if err := <-result; !errors.Is(err, stale) || len(repository.operations) != 0 {
		t.Fatalf("a stale close reached the sandbox: %v, operations %v", err, repository.operations)
	}
}

type policySandboxRuntime struct{ appRuntime.SandboxRuntime }

func TestHeadlessCloseAlwaysAsksUnlessPreferenceEnabled(t *testing.T) {
	for _, kind := range []string{"ask", "remember", "enabled"} {
		t.Run(kind, func(t *testing.T) {
			service, _, preferences, repository := policyFixture(t)
			runtime := service.runtime.(*terminalAgentRuntime)
			sessions, err := session.NewService(&terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", Status: session.StateDeleted, LaunchMode: session.LaunchHeadless}}, runtime, terminalProvisioner{}, terminalImages{})
			if err != nil {
				t.Fatal(err)
			}
			service.sessions = sessions
			preferences.enabled = kind == "enabled"
			op, err := service.CloseHeadless(t.Context(), "owner", "session", "close-headless")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "enabled" {
				if op.State != "deleted" || op.Question != "" {
					t.Fatalf("automatic close=%+v", op)
				}
				return
			}
			if op.State != "question" || len(op.Answers) != 3 {
				t.Fatalf("question=%+v", op)
			}
			if kind == "remember" {
				op, err = service.AnswerClose(t.Context(), "owner", "session", op.ID, "delete_and_remember")
				if err != nil || op.State != "deleted" || !preferences.enabled {
					t.Fatalf("remember=%+v %v", op, err)
				}
				_, err = service.AnswerClose(t.Context(), "owner", "session", op.ID, "delete_and_remember")
				if err != nil || preferences.remembers != 1 {
					t.Fatalf("remember replay: %v count=%d", err, preferences.remembers)
				}
			}
			if len(repository.operations) != 1 {
				t.Fatal("duplicate operation")
			}
		})
	}
}

func TestWorkspaceGateCannotCollideWithClientOperationKey(t *testing.T) {
	service, _, _, _ := policyFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := service.Open(ctx, OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "workspace-lifecycle"}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingNonLastCloseDoesNotBlockOpeningSibling(t *testing.T) {
	service, _, _, _ := policyFixture(t)
	runtime := service.runtime.(*terminalAgentRuntime)
	runtime.hangTerminate = true
	first, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-first"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-second"}); err != nil {
		t.Fatal(err)
	}
	closed, op, err := service.CloseTab(t.Context(), "owner", first.ID, "close-first", false)
	if err != nil || op.Last || op.State != "closing" || closed.ClosedAt != nil {
		t.Fatalf("pending non-last=%+v %v", op, err)
	}
	if _, err = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-third"}); err != nil {
		t.Fatalf("non-last close blocked sibling: %v", err)
	}
}
