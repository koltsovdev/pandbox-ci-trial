package conversation

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestConversationListNotifiesOnCreateAndConfirmedStatus(t *testing.T) {
	for _, scenario := range []string{"accepted", "lost create acknowledgement"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBareHarness(t)
				h.sandboxes.ready = false
				request := h.createRequest("claude", "codex")
				if scenario == "lost create acknowledgement" {
					h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostInsertAcks = 1 })
				}
				type notification struct {
					owner, sandbox string
					stored         Status
				}
				updates := make(chan notification, 8)
				h.service.SetConversationChangeNotifier(func(owner, sandbox string) {
					p, _ := h.repo.ConversationByIdempotencyKey(t.Context(), owner, request.IdempotencyKey)
					updates <- notification{owner, sandbox, p.Status}
				})
				p := h.create(request)
				h.pair = p
				want := func(status Status) {
					t.Helper()
					h.eventually("conversation list invalidation", func() bool { return len(updates) > 0 })
					if update := <-updates; update != (notification{p.OwnerID, p.SessionID, status}) {
						t.Fatalf("notification = %+v, expected durable %s for %s/%s", update, status, p.OwnerID, p.SessionID)
					}
				}
				want(StatusProvisioning)
				if _, err := h.send("pending-input", Primary, "Wait while provisioning"); err != nil {
					t.Fatal(err)
				}
				if len(updates) != 0 {
					t.Fatal("adoption or an unchanged status produced an extra notification")
				}
				h.sandboxes.mu.Lock()
				h.sandboxes.ready = true
				h.sandboxes.mu.Unlock()
				want(StatusActive)
			})
		})
	}
}

// requireManaged checks that the accepted pair has a runner that starts both
// agents and takes input.
func (h *harness) requireManaged(p Conversation) {
	h.t.Helper()
	h.pair = p
	if h.runner() == nil {
		h.t.Fatal("the accepted pair has no runner")
	}
	// Both wait for their first message (lazy start); the first starts one.
	h.waitAgents(AgentIdle, AgentIdle)
	if _, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: p.ID, IdempotencyKey: freshKey(), To: Primary, Text: "hello"}); err != nil {
		h.t.Fatalf("input = %v", err)
	}
	h.waitAgents(AgentReady, AgentIdle)
}

func TestCreateAdoptsAPairWhoseInsertAcknowledgementWasLost(t *testing.T) {
	h := newBareHarness(t)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostInsertAcks = 1 })
	p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
	if err != nil {
		t.Fatalf("create with a lost acknowledgement = %v", err)
	}
	h.requireManaged(p)
}

func TestCreateRetryAdoptsAnAcceptedPair(t *testing.T) {
	h := newBareHarness(t)
	// The insert is applied but unconfirmed, and its read-back fails too.
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.lostInsertAcks, m.keyLookupErrs = 1, []error{nil, errors.New("read timeout")}
	})
	if _, err := h.service.Create(context.Background(), h.createRequest("claude", "codex")); err == nil {
		t.Fatal("an unconfirmed create must fail")
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.keyLookupErrs = nil })
	p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
	if err != nil {
		t.Fatalf("retry = %v", err)
	}
	h.requireManaged(p)
}

func TestSoloHeadlessCreateReplaysWithoutCreatingAnotherSandbox(t *testing.T) {
	h := newBareHarness(t)
	h.sandboxes.distinct = true
	request := h.createRequest("claude", "codex")
	request.Peer = nil
	request.CreationOrigin = session.CreationOriginWeb
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.lostInsertAcks, m.keyLookupErrs = 1, []error{nil, errors.New("read timeout")}
	})
	if _, err := h.service.Create(t.Context(), request); err == nil {
		t.Fatal("expected an unconfirmed first response")
	}
	accepted, err := h.service.Create(t.Context(), request)
	if err != nil || accepted.SessionID != "sandbox-1" || len(accepted.Participants) != 1 {
		t.Fatalf("accepted create = %+v, %v", accepted, err)
	}
	h.sandboxes.mu.Lock()
	defer h.sandboxes.mu.Unlock()
	h.repo.mu.Lock()
	defer h.repo.mu.Unlock()
	if len(h.sandboxes.created) != 1 || len(h.repo.pairs) != 1 {
		t.Fatalf("create produced %d sandbox requests and %d conversations", len(h.sandboxes.created), len(h.repo.pairs))
	}
	if h.sandboxes.created[0].CreationOrigin != session.CreationOriginWeb {
		t.Fatalf("sandbox creation origin = %q", h.sandboxes.created[0].CreationOrigin)
	}
}
