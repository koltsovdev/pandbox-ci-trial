package conversation

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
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

func TestCheckedDeletionPausesBothParticipantsUntilReopened(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	ctx, id := t.Context(), h.pair.SessionID
	before, err := h.service.DeletionActivity(ctx, "owner", id)
	if err != nil || before.AgentWorking || before.DecisionPending {
		t.Fatalf("before = %+v, %v", before, err)
	}
	if err := h.service.PauseForDeletion(ctx, "owner", id, "op"); err != nil {
		t.Fatal(err)
	}
	for _, a := range h.snapshot().Participants {
		if a.State != AgentIdle || a.Ending != nil {
			t.Fatalf("%s did not sleep: %s", a.Role, a.State)
		}
	}
	after, err := h.service.DeletionActivity(ctx, "owner", id)
	if err != nil || before != after {
		t.Fatalf("sleep changed activity: %+v -> %+v, %v", before, after, err)
	}
	key := freshKey()
	if _, err := h.send(key, Primary, "resume"); !errors.Is(err, ErrSandboxClosing) {
		t.Fatalf("paused send = %v", err)
	}
	h.onRunner(func(r *runner) {
		r.takeOutside("owner", OutsideSend{MessageID: "external", To: OutsideDestination{SessionID: id, ConversationID: h.pair.ID}}, func(outcome outsideOutcome) {
			if outcome.code != "sandbox_closing" || outcome.admitted {
				t.Errorf("outside outcome: %+v", outcome)
			}
		})
	})
	if h.snapshot().MessageSeq != before.MessageSeq {
		t.Fatal("paused input was accepted")
	}
	h.service.ResumeAfterDeletion(id, "op")
	m, err := h.send(key, Primary, "resume")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("retried input delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	if h.snapshot().MessageSeq != before.MessageSeq+1 {
		t.Fatal("expected one admission")
	}
}

func TestCheckedDeletionCanceledWhileStopping(t *testing.T) {
	h := newSoloHarness(t, "claude")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.slowCancels = true
		f.onCancel = func(string) { cancel() }
	})
	if err := h.service.PauseForDeletion(ctx, "owner", h.pair.SessionID, "op"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	if h.service.inputPaused(h.pair.SessionID) {
		t.Fatal("canceled request left input paused")
	}
	h.executions.end(h.executionOf(Primary), 143)
}

func TestCheckedDeletionRefusals(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.onRunner(func(r *runner) {
		original := r.conv
		defer func() { r.conv = original }()
		for _, tc := range []struct {
			name             string
			change           func(*Conversation)
			working, pending bool
		}{
			{"turn", func(c *Conversation) { c.Participants[0].State = AgentWorking }, true, false},
			{"launch", func(c *Conversation) { c.Participants[0].State = AgentStarting }, true, false},
			{"unknown", func(c *Conversation) { c.Participants[0].State = AgentUnavailable }, true, false},
			{"input", func(c *Conversation) { c.Inbox = []InboxEntry{{To: Primary}} }, true, false},
			{"operation", func(c *Conversation) { c.Operations = []Operation{{Role: Primary}} }, true, false},
			{"background", func(c *Conversation) { c.Participants[0].Background = []string{"task"} }, true, false},
			{"controlled", func(c *Conversation) {
				c.ServiceControlled = true
				c.ControlledTurn = &ControlledTurn{Deadline: r.now().Add(time.Minute)}
			}, true, false},
			{"released", func(c *Conversation) {
				c.ServiceControlled = true
				c.ControlledTurn = &ControlledTurn{Released: true, Deadline: r.now().Add(time.Minute)}
			}, false, false},
			{"expired", func(c *Conversation) {
				c.ServiceControlled = true
				c.ControlledTurn = &ControlledTurn{Deadline: r.now()}
			}, false, false},
			{"open question", func(c *Conversation) { c.Questions = []Question{{State: QuestionOpen}} }, false, false},
			{"answer", func(c *Conversation) {
				c.Questions = []Question{{State: QuestionOpen, Action: &QuestionAction{State: AnswerPending}}}
			}, false, true},
			{"merge", func(c *Conversation) {
				c.MergeRequests = []MergeRequest{{Action: &QuestionAction{State: DecisionExecuting}}}
			}, false, true},
		} {
			r.conv = original
			r.conv.Participants = append([]Participant(nil), original.Participants...)
			tc.change(&r.conv)
			got, checking := r.deletionActivity()
			if checking || got.AgentWorking != tc.working || got.DecisionPending != tc.pending {
				t.Errorf("%s: %+v, inspecting %v", tc.name, got, checking)
			}
		}
	})
}

// The startup inventory is handed off before the first worker starts.
type deletionInventory struct {
	session.Repository
	session.LifecycleRepository
	session.Provisioner
	session.ImageResolver
	appRuntime.SandboxRuntime
	appRuntime.ProvisioningRuntime
	record    session.Record
	loseReply bool
}

func (d deletionInventory) SessionByID(context.Context, string) (session.Record, error) {
	return d.record, nil
}
func (d *deletionInventory) CommitSessionLifecycle(_ context.Context, _ string, _, _ int64, _ string, patch session.LifecyclePatch, _ time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	d.record.Lifecycle = patch.Lifecycle
	d.record.Status = *patch.Status
	if d.loseReply {
		return session.Record{}, "", context.DeadlineExceeded
	}
	return d.record, session.LifecycleApplied, nil
}

func (d deletionInventory) ListRecoverableSessions(context.Context) ([]session.Record, error) {
	return []session.Record{d.record}, nil
}

func TestCheckedDeletionRestoredBeforeFirstWorker(t *testing.T) {
	t.Run("confirmed", func(t *testing.T) { testDeletionReopen(t, false) })
	t.Run("lost acknowledgement", func(t *testing.T) { testDeletionReopen(t, true) })
}

func testDeletionReopen(t *testing.T, loseReply bool) {
	h := newSoloHarness(t, "claude")
	id := h.pair.SessionID
	if err := h.service.PauseForDeletion(t.Context(), "owner", id, "op"); err != nil {
		t.Fatal(err)
	}
	h.service.Close()
	h.service = h.newService()
	store := &deletionInventory{loseReply: loseReply, record: session.Record{ID: id, Status: session.StateCheckingClose, Lifecycle: session.Lifecycle{
		OwnerGeneration:  1,
		Delete:           &session.DeleteLifecycle{OperationID: "op", CheckID: "checked", Step: session.StepReopenAdmission},
		LastDeleteResult: &session.DeleteResult{OperationID: "op", Outcome: "rejected"},
	}}}
	sessions, err := session.NewService(store, store, store, store)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := session.NewController(t.Context(), 1, store, store, store, store, store, session.DefaultControllerConfig(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	if err := sessions.SetController(controller); err != nil {
		t.Fatal(err)
	}
	sessions.SetDeletionGuard(h.service)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := sessions.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := freshKey()
	if _, err := h.send(key, Primary, "retry"); !errors.Is(err, ErrSandboxClosing) {
		t.Fatalf("before first worker: %v", err)
	}
	if record, err := controller.DriveAccepted(t.Context(), id); err != nil || record.Status != session.StateReady || record.Lifecycle.Delete != nil {
		t.Fatalf("reopen = %+v, %v", record, err)
	}
	if loseReply {
		if !h.service.inputPaused(id) {
			t.Fatal("expected a lost acknowledgement")
		}
		if _, err := controller.DriveAccepted(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	h.service.ConfirmDeletion(id, "op")
	if _, err := h.send(key, Primary, "retry"); err != nil {
		t.Fatalf("after reopening: %v", err)
	}
}

func TestCheckedDeletionLegacyMerge(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.pair.SessionID
	decision := MergeDecision{ConversationID: h.pair.ID, Number: 1, MergeChoice: MergeChoice{Action: MergeClose}}
	h.onRunner(func(r *runner) { r.conv.MergeRequests = []MergeRequest{{Number: 1, Stage: MergeOpen}} })
	done, err := h.service.mergeDecisions.begin(decision)
	if err != nil {
		t.Fatal(err)
	}
	err = h.service.PauseForDeletion(t.Context(), "owner", id, "op")
	done()
	if !errors.Is(err, session.ErrDecisionPending) {
		t.Fatalf("in-flight merge: %v", err)
	}
	h.service.RestoreDeletion(id, "op")
	h.onRunner(func(r *runner) {
		_, err := r.openMergeRequest(decision)
		if !errors.Is(err, ErrSandboxClosing) || r.conv.MergeRequests[0].Choice != nil {
			t.Errorf("decision during pause: %v", err)
		}
	})
}

func TestCheckedDeletionUnavailableWithNoProcess(t *testing.T) {
	h := newSoloHarness(t, "claude")
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.ExecutionID, a.ConversationID = "", ""
		a.ConversationStarted = false
		r.setAgentState(Primary, AgentUnavailable, "start_failed")
	})
	if a := h.snapshot().View(Primary); a.State != AgentUnavailable || a.ExecutionID != "" || a.StateReason != "start_failed" {
		t.Fatalf("expected a failed start without a process, got %s %q %q", a.State, a.ExecutionID, a.StateReason)
	}
	if err := h.service.PauseForDeletion(t.Context(), "owner", h.pair.SessionID, "op"); err != nil {
		t.Fatal(err)
	}
	if a := h.snapshot().View(Primary); a.State != AgentUnavailable || a.StateReason != "start_failed" {
		t.Fatalf("changed unavailable participant: %s %q", a.State, a.StateReason)
	}
}

type deletionLookup struct {
	Repository
	lookups  int
	keepOpen bool
}

func (r *deletionLookup) OpenConversationIDOn(context.Context, string, string) (string, error) {
	r.lookups++
	if r.keepOpen || r.lookups == 1 {
		return "old", nil
	}
	return "", nil
}

func TestDeletionCheckLooksUpConversationAgain(t *testing.T) {
	for _, state := range []string{"recovering", "missing", "stopped"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				repo := &deletionLookup{}
				s := NewService(repo, nil, nil, nil)
				defer s.Close()
				s.recovered.Store(state != "recovering")
				if state == "stopped" {
					r := &runner{done: make(chan struct{})}
					close(r.done)
					s.runners["old"] = r
				}
				got, err := s.DeletionActivity(t.Context(), "owner", "sandbox")
				if err != nil || repo.lookups != 2 || got != (session.DeletionActivity{}) {
					t.Fatalf("activity = %+v, lookups = %d, error = %v", got, repo.lookups, err)
				}
			})
		})
	}
}

func TestDeletionCheckBoundsRecoveryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &deletionLookup{keepOpen: true}
		s := NewService(repo, nil, nil, nil)
		defer s.Close()
		start := time.Now()
		_, err := s.DeletionActivity(t.Context(), "owner", "sandbox")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != deletionCheckTimeout || repo.lookups < 2 {
			t.Fatalf("after %v and %d lookups: %v", time.Since(start), repo.lookups, err)
		}
	})
}
