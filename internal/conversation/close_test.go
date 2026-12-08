package conversation

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

// A sandbox close stops its conversation first, and no new
// conversation claims a sandbox that is closing.

// fakeFence is the close fence of a test, with the terminal service's
// contract: closing refuses and err fails the check, both without a
// release; holds counts the admitted claims, release runs at their release
// and onHold when the fence is asked.
type fakeFence struct {
	mu      sync.Mutex
	closing bool
	err     error
	holds   int
	release func()
	onHold  func()
}

func (f *fakeFence) HoldSessionForConversation(context.Context, string, string) (func(), bool, error) {
	if f.onHold != nil {
		f.onHold()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, false, f.err
	}
	if f.closing {
		return nil, true, nil
	}
	f.holds++
	release := func() {
		if f.release != nil {
			f.release()
		}
	}
	return release, false, nil
}

// Scenario 6 (the conversation side): while the sandbox is closing a create
// and an adoption are refused (and store nothing); a failed fence check is
// ErrSandboxCheck; a create accepted earlier, repeated with its key, still
// returns its conversation.
func TestCreateIsRefusedWhileTheSandboxCloses(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		h := newBareHarness(t)
		fence := &fakeFence{}
		h.service.SetSessionFence(fence)
		accepted, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
		if err != nil {
			t.Fatal(err)
		}
		fence.closing = true
		if again, err := h.service.Create(context.Background(), h.createRequest("claude", "codex")); err != nil || again.ID != accepted.ID {
			t.Fatalf("a replayed create = %+v %v", again, err)
		}
		request := h.createRequest("claude", "codex")
		request.IdempotencyKey = "key-2"
		if _, err := h.service.Create(context.Background(), request); !errors.Is(err, ErrSandboxClosing) {
			t.Fatalf("a create while closing = %v", err)
		}
		if _, err := h.repo.ConversationByIdempotencyKey(context.Background(), "owner", "key-2"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a refused create was stored: %v", err)
		}
		fence.closing, fence.err = false, errors.New("read timeout")
		if _, err := h.service.Create(context.Background(), request); !errors.Is(err, ErrSandboxCheck) {
			t.Fatalf("a failed fence check = %v", err)
		}
	})
	t.Run("a create of the key accepted meanwhile", func(t *testing.T) {
		h := newBareHarness(t)
		accepted, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
		if err != nil {
			t.Fatal(err)
		}
		request := h.createRequest("claude", "codex")
		request.IdempotencyKey = "key-3"
		fence := &fakeFence{closing: true}
		fence.onHold = func() {
			// The same key's create was accepted after this one missed
			// it, then the close was accepted.
			concurrent := accepted.Clone()
			concurrent.ID, concurrent.IdempotencyKey, concurrent.Fingerprint = "concurrent", "key-3", createFingerprint(request)
			concurrent.OpenSession, concurrent.Status = "", StatusStopped
			concurrent.SessionID, concurrent.LaunchSession = "sandbox-2", "sandbox-2"
			if _, err := h.repo.InsertConversation(context.Background(), concurrent); err != nil {
				t.Error(err)
			}
		}
		h.service.SetSessionFence(fence)
		if got, err := h.service.Create(context.Background(), request); err != nil || got.ID != "concurrent" {
			t.Fatalf("a create whose key was accepted meanwhile = %+v %v", got.ID, err)
		}
	})
	t.Run("the hold covers the insert", func(t *testing.T) {
		h := newBareHarness(t)
		fence := &fakeFence{}
		stored := false
		fence.release = func() {
			_, err := h.repo.ConversationByIdempotencyKey(context.Background(), "owner", "key-1")
			stored = err == nil
		}
		h.service.SetSessionFence(fence)
		if _, err := h.service.Create(context.Background(), h.createRequest("claude", "codex")); err != nil {
			t.Fatal(err)
		}
		if fence.holds != 1 || !stored {
			t.Fatalf("holds %d, stored before the release %v", fence.holds, stored)
		}
	})
}

// The lookup a close makes: the owner's open conversation of the sandbox,
// none once it is terminal, none of another owner; a failed read is an
// error.
func TestOpenConversationIDIsTheOwnersOpenOne(t *testing.T) {
	h := newSoloHarness(t, "claude")
	ctx := context.Background()
	if id, err := h.service.OpenConversationID(ctx, "owner", h.pair.SessionID); err != nil || id != h.pair.ID {
		t.Fatalf("open = %q %v", id, err)
	}
	if id, err := h.service.OpenConversationID(ctx, "other", h.pair.SessionID); err != nil || id != "" {
		t.Fatalf("another owner's = %q %v", id, err)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOpenLookups = 1 })
	if _, err := h.service.OpenConversationID(ctx, "owner", h.pair.SessionID); err == nil {
		t.Fatal("a failed read was none")
	}
	if _, err := h.service.Stop(ctx, "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if id, err := h.service.OpenConversationID(ctx, "owner", h.pair.SessionID); err != nil || id != "" {
		t.Fatalf("after the stop = %q %v", id, err)
	}
}

// Scenario 5: StopConversation reports the end only once the terminal
// status is saved: a participant that never started ends at once; a
// process whose cancellation was accepted but that still runs, and one
// that ended but holds its resources, keep it open.
func TestStopConversationReportsOnlyAConfirmedEnd(t *testing.T) {
	ctx := context.Background()
	t.Run("not started", func(t *testing.T) {
		h := newBareHarness(t)
		p, err := h.service.Create(ctx, h.createRequest("claude", "codex"))
		if err != nil {
			t.Fatal(err)
		}
		h.pair = p
		h.eventually("active", func() bool { return h.stored().Status == StatusActive })
		h.eventually("ended", func() bool { ended, err := h.service.StopConversation(ctx, "owner", p.ID); return err == nil && ended })
	})
	t.Run("cancel accepted, process alive", func(t *testing.T) {
		h := newSoloHarness(t, "claude")
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
		for range 3 {
			if ended, err := h.service.StopConversation(ctx, "owner", h.pair.ID); err != nil || ended {
				t.Fatalf("while the process runs = %v %v", ended, err)
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
		}
		if stored := h.stored(); stored.StopStatus == "" || stored.Status.Terminal() {
			t.Fatalf("stored %s/%s", stored.Status, stored.StopStatus)
		}
		h.executions.end(h.executionOf(Primary), 143)
		h.eventually("ended", func() bool {
			ended, err := h.service.StopConversation(ctx, "owner", h.pair.ID)
			return err == nil && ended
		})
	})
	t.Run("ended, resources held", func(t *testing.T) {
		h := newSoloHarness(t, "claude")
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.retainResources, f.holdResources = true, true })
		for range 3 {
			if ended, err := h.service.StopConversation(ctx, "owner", h.pair.ID); err != nil || ended {
				t.Fatalf("while resources are held = %v %v", ended, err)
			}
			h.onRunner(func(r *runner) { r.housekeeping() })
		}
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdResources = false })
		h.eventually("ended", func() bool {
			h.onRunner(func(r *runner) { r.housekeeping() })
			ended, err := h.service.StopConversation(ctx, "owner", h.pair.ID)
			return err == nil && ended
		})
	})
}

// A close under way refuses an adoption of the
// owner's sandbox as closing even when the sandbox would be busy (an open
// conversation, not ready, deleted); another owner's sandbox is not found
// (the fence is not asked); a key accepted before the close is replayed.
func TestAdoptionOfAClosingSandboxIsClosingNotBusy(t *testing.T) {
	for _, c := range []struct {
		name    string
		sandbox func(*session.Record)
		open    bool
	}{
		{"ready", func(*session.Record) {}, false},
		{"its conversation still open", func(*session.Record) {}, true},
		{"deleting", func(r *session.Record) { r.Status = session.StateDeleting }, false},
		{"deleted", func(r *session.Record) { r.Status = session.StateDeleted }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := adoptionHarness(t)
			record := adoptableSandbox()
			c.sandbox(&record)
			h.sandboxes.existing["sandbox-9"] = record
			if c.open {
				if _, err := h.service.Create(context.Background(), h.adoptRequest("adopt-0")); err != nil {
					t.Fatal(err)
				}
			}
			fence := &fakeFence{closing: true}
			h.service.SetSessionFence(fence)
			if _, err := h.service.Create(context.Background(), h.adoptRequest("adopt-1")); !errors.Is(err, ErrSandboxClosing) {
				t.Fatalf("an adoption while closing = %v", err)
			}
		})
	}
	t.Run("another owner's sandbox", func(t *testing.T) {
		h := adoptionHarness(t)
		record := adoptableSandbox()
		record.OwnerID = "other"
		h.sandboxes.existing["sandbox-9"] = record
		asked := false
		h.service.SetSessionFence(&fakeFence{closing: true, onHold: func() { asked = true }})
		if _, err := h.service.Create(context.Background(), h.adoptRequest("adopt-1")); !errors.Is(err, ErrNotFound) || asked {
			t.Fatalf("another owner's sandbox = %v (fence asked %v)", err, asked)
		}
	})
	t.Run("a key accepted before the close", func(t *testing.T) {
		h := adoptionHarness(t)
		accepted, err := h.service.Create(context.Background(), h.adoptRequest("adopt-1"))
		if err != nil {
			t.Fatal(err)
		}
		h.service.SetSessionFence(&fakeFence{closing: true})
		if again, err := h.service.Create(context.Background(), h.adoptRequest("adopt-1")); err != nil || again.ID != accepted.ID {
			t.Fatalf("a replayed adoption = %+v %v", again.ID, err)
		}
	})
}

// One hold per create: the fence is asked once, and its release comes
// after the insert.
func TestAdoptionHoldsTheFenceOnceUpToTheInsert(t *testing.T) {
	h := adoptionHarness(t)
	fence := &fakeFence{}
	stored := false
	fence.release = func() {
		_, err := h.repo.ConversationByIdempotencyKey(context.Background(), "owner", "adopt-1")
		stored = err == nil
	}
	h.service.SetSessionFence(fence)
	if _, err := h.service.Create(context.Background(), h.adoptRequest("adopt-1")); err != nil {
		t.Fatal(err)
	}
	if fence.holds != 1 || !stored {
		t.Fatalf("holds %d, stored before the release %v", fence.holds, stored)
	}
}
