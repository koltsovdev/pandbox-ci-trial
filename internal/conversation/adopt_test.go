package conversation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// adoptionHarness has an existing headless sandbox, sandbox-9, offering
// Claude and Codex, whose Claude session claude-native exists.
func adoptionHarness(t *testing.T) *harness {
	t.Helper()
	h := newBareHarness(t)
	h.sandboxes.existing = map[string]session.Record{"sandbox-9": adoptableSandbox()}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.claudeSessions["claude-native"] = true })
	return h
}

func adoptableSandbox() session.Record {
	claude, _ := agents.Lookup(agents.Claude)
	codex, _ := agents.Lookup(agents.Codex)
	return session.Record{ID: "sandbox-9", OwnerID: "owner", Status: session.StateReady, RuntimeReachable: true,
		LaunchMode: session.LaunchHeadless, Capabilities: []string{claude.Capability, codex.Capability}}
}

func TestRecoveredConversationPreservesAnExistingLaunchClaim(t *testing.T) {
	repo := newMemoryRepository()
	s := NewService(repo, nil, nil, nil)
	defer s.cancel()
	old := Conversation{ID: "canonical", OwnerID: "owner", IdempotencyKey: "original", SessionID: "sandbox", LaunchSession: "sandbox", Status: StatusStopped, Revision: 1}
	reopened := Conversation{ID: "reopened", OwnerID: "owner", IdempotencyKey: "reopened", SessionID: "sandbox", OpenSession: "sandbox", Status: StatusActive, Revision: 1}
	for _, conversation := range []Conversation{old, reopened} {
		if inserted, err := repo.InsertConversation(t.Context(), conversation); err != nil || !inserted {
			t.Fatalf("insert %s: %t %v", conversation.ID, inserted, err)
		}
	}
	r := newRunner(s, reopened)
	defer r.cancel()
	if err := r.writeState(); err != nil {
		t.Fatal(err)
	}
	result, err := repo.ConversationByID(t.Context(), reopened.ID)
	if err != nil || result.Revision != 2 || result.LaunchSession != "" || result.OpenSession != "sandbox" {
		t.Fatalf("the restored conversation could not save independently of the canonical claim: %+v %v", result, err)
	}
}

func (h *harness) adoptRequest(key string) CreateRequest {
	return CreateRequest{OwnerID: "owner", IdempotencyKey: key, SessionID: "sandbox-9",
		Primary: AgentSpec{Kind: agents.Claude, Model: catalogModel(agents.Claude), Effort: "high"}, PrimaryNative: "claude-native",
		Peer: &AgentSpec{Kind: agents.Codex, Model: catalogModel(agents.Codex), Effort: "medium"}, PeerNative: "thread-native"}
}

// A create naming an existing headless sandbox
// creates none; each participant resumes the native conversation it names
// at its first message (Claude --resume, Codex thread/resume), as one
// resumed for input. The conversation holds the sandbox (open_session)
// until it ended.
func TestAdoptionResumesTheNativeConversations(t *testing.T) {
	h := adoptionHarness(t)
	p, err := h.service.Create(context.Background(), h.adoptRequest("adopt-1"))
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	if h.sandboxesCreated() != 0 || p.SessionID != "sandbox-9" {
		t.Fatalf("adoption created a sandbox: %+v %s", h.sandboxes.created, p.SessionID)
	}
	h.waitAgents(AgentIdle, AgentIdle)
	snapshot := h.snapshot().Snapshot()
	if snapshot.Participants[0].NativeConversationID != "claude-native" || snapshot.Participants[1].NativeConversationID != "thread-native" {
		t.Fatalf("native conversations = %+v", snapshot.Participants)
	}
	if stored, _ := h.repo.ConversationByID(context.Background(), p.ID); stored.OpenSession != "sandbox-9" {
		t.Fatalf("open_session = %q", stored.OpenSession)
	}
	for _, role := range []Role{Primary, Peer} {
		if _, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: p.ID, IdempotencyKey: freshKey(), To: role, Text: "go on"}); err != nil {
			t.Fatal(err)
		}
	}
	h.eventually("both delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 2 })
	if argv := h.executions.process(h.executionOf(Primary)).record.Argv; argValue(argv, "--resume") != "claude-native" || slices.Contains(argv, "--session-id") {
		t.Fatalf("Claude argv = %v", argv)
	}
	resume := inputsWithMethod(t, h.executions.process(h.executionOf(Peer)), "thread/resume")
	if len(resume) != 1 || resume[0]["params"].(map[string]any)["threadId"] != "thread-native" {
		t.Fatalf("Codex resume = %v", resume)
	}
	if start := inputsWithMethod(t, h.executions.process(h.executionOf(Peer)), "thread/start"); len(start) != 0 {
		t.Fatalf("an adopted Codex thread was started anew: %v", start)
	}
	starting := 0
	for _, e := range h.eventsOf(EventAgentStatus) {
		if e.Data["state"] == string(AgentStarting) {
			starting++
			if e.Data["reason"] != "resumed_for_input" {
				t.Fatalf("start of an adopted conversation = %v", e.Data)
			}
		}
	}
	if starting != 2 {
		t.Fatalf("starts = %d\n%s", starting, h.describeEvents())
	}
	if _, err := h.service.Stop(context.Background(), "owner", p.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool {
		stored, _ := h.repo.ConversationByID(context.Background(), p.ID)
		return stored.Status == StatusStopped && stored.OpenSession == ""
	})
	// Closing the conversation releases its processes but preserves the one
	// logical launch across retries, even after a Manager restart.
	h.restart()
	if _, err := h.service.Create(t.Context(), h.adoptRequest("adopt-2")); !errors.Is(err, ErrSandboxBusy) {
		t.Fatalf("second conversation on the same launch = %v", err)
	}
	replay, err := h.service.Create(t.Context(), h.adoptRequest("adopt-1"))
	if err != nil || replay.ID != p.ID || replay.Status != StatusStopped {
		t.Fatalf("replay of closed launch = %v, %v", replay.ID, err)
	}
}

func TestColdAdoptionStartsANewNativeConversation(t *testing.T) {
	for _, kind := range []string{agents.Codex, agents.Claude} {
		t.Run(kind, func(t *testing.T) {
			h := adoptionHarness(t)
			req := h.adoptRequest("cold-attach")
			req.Primary, req.PrimaryNative, req.Peer, req.PeerNative = AgentSpec{Kind: kind, Model: catalogModel(kind), Effort: "high"}, "", nil, ""
			c, err := h.service.Create(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			h.pair = c
			h.eventually("adopted sandbox active", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
			if h.sandboxesCreated() != 0 || c.SessionID != req.SessionID || h.snapshot().View(Primary).ExecutionID != "" {
				t.Fatal("cold adoption must hold the existing sandbox before any launch")
			}
			h.userTurn("start fresh")
			process := h.executions.process(h.executionOf(Primary))
			if kind == agents.Claude {
				if argValue(process.record.Argv, "--session-id") == "" || slices.Contains(process.record.Argv, "--resume") {
					t.Fatal("cold Claude adoption did not open a fresh session")
				}
			} else if len(inputsWithMethod(t, process, "thread/start")) != 1 || len(inputsWithMethod(t, process, "thread/resume")) != 0 {
				t.Fatal("cold Codex adoption did not open a fresh thread")
			}
		})
	}
}

// An ordinary create claims the sandbox it creates too.
func TestCreateClaimsItsSandbox(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	if stored, _ := h.repo.ConversationByID(context.Background(), h.pair.ID); stored.OpenSession != "sandbox-1" {
		t.Fatalf("open_session = %q", stored.OpenSession)
	}
}

// The sandbox replaces the profile, repository and task. Each optional
// native ID identifies a distinct conversation for its provider.
func TestAdoptionRequestShape(t *testing.T) {
	h := adoptionHarness(t)
	for name, change := range map[string]func(*CreateRequest){
		"profile":            func(r *CreateRequest) { r.ProfileID = "profile" },
		"profile revision":   func(r *CreateRequest) { r.ProfileRevision = 1 },
		"release":            func(r *CreateRequest) { r.ReleaseID = "release" },
		"repository":         func(r *CreateRequest) { r.RepositoryID = "42" },
		"task":               func(r *CreateRequest) { r.TaskDescription = "task" },
		"full access":        func(r *CreateRequest) { r.AgentFullAccess = true },
		"native charset":     func(r *CreateRequest) { r.PrimaryNative = "a b" },
		"native first char":  func(r *CreateRequest) { r.PeerNative = "-thread" },
		"native too long":    func(r *CreateRequest) { r.PrimaryNative = strings.Repeat("a", idLimit+1) },
		"sandbox too long":   func(r *CreateRequest) { r.SessionID = strings.Repeat("s", idLimit+1) },
		"peer native solo":   func(r *CreateRequest) { r.Peer, r.SessionID, r.PrimaryNative = nil, "", "" },
		"native, no sandbox": func(r *CreateRequest) { r.SessionID = "" },
		"one native twice": func(r *CreateRequest) {
			r.Peer = &AgentSpec{Kind: agents.Claude, Model: catalogModel(agents.Claude), Effort: "medium"}
			r.PeerNative = r.PrimaryNative
		},
	} {
		request := h.adoptRequest("shape")
		change(&request)
		if _, err := h.service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s = %v", name, err)
		}
	}
	// One ID for two kinds names two different conversations.
	request := h.adoptRequest("shape")
	request.PeerNative = request.PrimaryNative
	if err := validAdoption(request); err != nil {
		t.Fatalf("one ID for two kinds = %v", err)
	}
	if h.storedCount() != 0 {
		t.Fatal("a refused create stored a conversation")
	}
}

// A sandbox is adopted only when it is the owner's, headless, ready,
// offers every participant's agent, holds no other open conversation and
// no agent execution that runs or left processes running. A state that
// could not be read is never taken as free (ErrSandboxCheck), also on a
// later page of its executions or a list that repeats a page.
func TestAdoptionRefusesASandboxThatIsNotFree(t *testing.T) {
	agent := &execution.AgentAnnotation{Kind: agents.Claude, Model: "opus", Effort: "high"}
	running := execution.Record{ID: "legacy-1", SessionID: "sandbox-9", Agent: agent, Status: execution.StateRunning}
	retained := execution.Record{ID: "legacy-2", SessionID: "sandbox-9", Agent: agent, Status: execution.StateSucceeded, ResourceState: "retained"}
	pages := func(second func() (execution.Page, error)) func(*harness) {
		return func(h *harness) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.list = func(cursor string) (execution.Page, error) {
					if cursor == "" {
						return execution.Page{Executions: []execution.Record{}, NextCursor: "page-2"}, nil
					}
					return second()
				}
			})
		}
	}
	for _, test := range []struct {
		name  string
		setup func(*harness)
		want  error
	}{
		{"another owner's", func(h *harness) { h.sandboxes.existing["sandbox-9"] = withOwner(adoptableSandbox(), "other") }, ErrNotFound},
		{"missing", func(h *harness) { delete(h.sandboxes.existing, "sandbox-9") }, ErrNotFound},
		{"unreadable", func(h *harness) { h.sandboxes.getErr = errors.New("mongo down") }, ErrSandboxCheck},
		{"interactive", func(h *harness) {
			record := adoptableSandbox()
			record.LaunchMode = session.LaunchInteractive
			h.sandboxes.existing["sandbox-9"] = record
		}, ErrSandboxBusy},
		{"not ready", func(h *harness) {
			record := adoptableSandbox()
			record.Status = session.StateProvisioning
			h.sandboxes.existing["sandbox-9"] = record
		}, ErrSandboxBusy},
		{"without the agent", func(h *harness) {
			record := adoptableSandbox()
			record.Capabilities = record.Capabilities[:1]
			h.sandboxes.existing["sandbox-9"] = record
		}, ErrInvalidInput},
		{"open conversation unreadable", func(h *harness) { h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOpenChecks = 1 }) }, ErrSandboxCheck},
		{"another open conversation", func(h *harness) {
			if _, err := h.service.Create(context.Background(), h.adoptRequest("first")); err != nil {
				h.t.Fatal(err)
			}
		}, ErrSandboxBusy},
		{"an open conversation stored before the claim", func(h *harness) {
			h.fault(func(m *memoryRepository, _ *fakeExecutions) {
				m.pairs["legacy"] = Conversation{ID: "legacy", OwnerID: "owner", IdempotencyKey: "legacy", SessionID: "sandbox-9", Status: StatusActive, Revision: 1}
			})
		}, ErrSandboxBusy},
		{"running agent", func(h *harness) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.others = map[string]execution.Record{running.ID: running}
			})
		}, ErrSandboxBusy},
		{"ended agent still running processes", func(h *harness) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.others = map[string]execution.Record{retained.ID: retained}
			})
		}, ErrSandboxBusy},
		{"ended agent whose processes are not read", func(h *harness) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.others, f.failGets = map[string]execution.Record{retained.ID: retained}, map[string]bool{retained.ID: true}
			})
		}, ErrSandboxCheck},
		{"executions unreadable", func(h *harness) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.list = func(string) (execution.Page, error) { return execution.Page{}, execution.ErrNotFound }
			})
		}, ErrSandboxCheck},
		{"second page unreadable", pages(func() (execution.Page, error) { return execution.Page{}, errors.New("mongo down") }), ErrSandboxCheck},
		{"running agent on the second page", pages(func() (execution.Page, error) {
			return execution.Page{Executions: []execution.Record{running}}, nil
		}), ErrSandboxBusy},
		{"repeated page", pages(func() (execution.Page, error) {
			return execution.Page{Executions: []execution.Record{}, NextCursor: "page-2"}, nil
		}), ErrSandboxCheck},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := adoptionHarness(t)
			test.setup(h)
			stored := h.storedCount()
			if _, err := h.service.Create(context.Background(), h.adoptRequest("adopt")); !errors.Is(err, test.want) {
				t.Fatalf("create = %v, want %v", err, test.want)
			}
			if h.storedCount() != stored || h.sandboxesCreated() != 0 {
				t.Fatal("a refused adoption stored a conversation or created a sandbox")
			}
		})
	}
}

// What does not hold the sandbox: a command that runs (not an agent), an
// agent execution that ended with its processes drained, or one whose
// stored retained state is drained when read again from its runtime.
func TestAdoptionOfASandboxWithEndedWork(t *testing.T) {
	h := adoptionHarness(t)
	agent := &execution.AgentAnnotation{Kind: agents.Codex, Model: "gpt", Effort: "high"}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.others = map[string]execution.Record{
			"command": {ID: "command", SessionID: "sandbox-9", Status: execution.StateRunning},
			"drained": {ID: "drained", SessionID: "sandbox-9", Agent: agent, Status: execution.StateFailed, ResourceState: "drained"},
			"old":     {ID: "old", SessionID: "sandbox-9", Agent: agent, Status: execution.StateSucceeded},
			"stale":   {ID: "stale", SessionID: "sandbox-9", Agent: agent, Status: execution.StateSucceeded, ResourceState: "retained"},
			"other":   {ID: "other", SessionID: "sandbox-1", Agent: agent, Status: execution.StateRunning},
		}
		f.refreshed = map[string]execution.Record{"stale": {ID: "stale", SessionID: "sandbox-9", Agent: agent, Status: execution.StateSucceeded, ResourceState: "drained"}}
		// What the list shows ended and drained is not read again.
		f.failGets = map[string]bool{"command": true, "drained": true, "old": true}
	})
	if _, err := h.service.Create(context.Background(), h.adoptRequest("adopt")); err != nil {
		t.Fatalf("create = %v", err)
	}
}

// Two adopters of one sandbox that both found it free: the insert is the
// claim, and the second is refused as busy.
func TestTwoAdoptersOfOneSandbox(t *testing.T) {
	h := adoptionHarness(t)
	var second error
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.list = func(string) (execution.Page, error) {
			f.list = nil // the second adopter reads the list as stored
			_, second = h.service.Create(context.Background(), h.adoptRequest("second"))
			return execution.Page{Executions: []execution.Record{}}, nil
		}
	})
	if _, err := h.service.Create(context.Background(), h.adoptRequest("first")); !errors.Is(err, ErrSandboxBusy) {
		t.Fatalf("the later insert = %v, want busy", err)
	}
	if second != nil {
		t.Fatalf("the first insert = %v", second)
	}
	if stored := h.storedCount(); stored != 1 {
		t.Fatalf("stored %d conversations", stored)
	}
}

// An adoption whose insert answer was lost is the same conversation, and a
// retry of an accepted adoption is answered before the sandbox is checked:
// its own participants run there by then.
func TestAdoptionIsReplayed(t *testing.T) {
	h := adoptionHarness(t)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostInsertAcks = 1 })
	p, err := h.service.Create(context.Background(), h.adoptRequest("adopt"))
	if err != nil {
		t.Fatalf("create with a lost acknowledgement = %v", err)
	}
	h.pair = p
	h.waitAgents(AgentIdle, AgentIdle)
	if _, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: p.ID, IdempotencyKey: freshKey(), To: Primary, Text: "go on"}); err != nil {
		t.Fatal(err)
	}
	h.waitAgents(AgentReady, AgentIdle)
	listed := func() (n int) {
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { n = f.lists })
		return n
	}
	lists := listed()
	again, err := h.service.Create(context.Background(), h.adoptRequest("adopt"))
	if err != nil || again.ID != p.ID {
		t.Fatalf("retry = %v %v", again.ID, err)
	}
	if listed() != lists {
		t.Fatal("a replay checked the sandbox again")
	}
	changed := h.adoptRequest("adopt")
	changed.PeerNative = "thread-other"
	if _, err := h.service.Create(context.Background(), changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("the key with another native conversation = %v", err)
	}
}

// A retry of an adoption that runs beside the create of the same key (both
// found the key free) gets that create's conversation, or its idempotency
// conflict when it asks for something else; never sandbox_busy: the
// refusal the other create caused is checked against the key again,
// before the check (another open conversation) and at the insert (the
// claim, whichever duplicate the store reports).
func TestAdoptionBesideTheCreateOfItsKey(t *testing.T) {
	for _, test := range []struct {
		name       string
		claimFirst bool
		missAt     int // the outer create's key lookup that runs the inner one
		change     func(*CreateRequest)
		want       error
	}{
		{name: "at the check", missAt: 1},
		{name: "at the check, another request", missAt: 1, change: func(r *CreateRequest) { r.PeerNative = "thread-other" }, want: ErrIdempotencyConflict},
		{name: "at the insert", missAt: 2, claimFirst: true},
		{name: "at the insert, another request", missAt: 2, claimFirst: true, change: func(r *CreateRequest) { r.PeerNative = "thread-other" }, want: ErrIdempotencyConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := adoptionHarness(t)
			var inner Conversation
			var innerErr error
			lookups := 0
			h.fault(func(m *memoryRepository, f *fakeExecutions) {
				m.claimFirst = test.claimFirst
				if test.missAt == 2 {
					// The inner create runs once the outer passed its checks.
					f.list = func(string) (execution.Page, error) {
						lookups++
						if lookups == 1 {
							f.list = nil
							m.onKeyMiss = nil
							inner, innerErr = h.service.Create(context.Background(), h.adoptRequest("adopt"))
						}
						return execution.Page{Executions: []execution.Record{}}, nil
					}
					return
				}
				m.onKeyMiss = func() {
					h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.onKeyMiss = nil })
					inner, innerErr = h.service.Create(context.Background(), h.adoptRequest("adopt"))
				}
			})
			request := h.adoptRequest("adopt")
			if test.change != nil {
				test.change(&request)
			}
			got, err := h.service.Create(context.Background(), request)
			if innerErr != nil {
				t.Fatalf("the inner create = %v", innerErr)
			}
			switch {
			case test.want != nil && !errors.Is(err, test.want):
				t.Fatalf("outer = %v, want %v", err, test.want)
			case test.want == nil && (err != nil || got.ID != inner.ID):
				t.Fatalf("outer = %v %v, want the inner %s", got.ID, err, inner.ID)
			}
			if stored := h.storedCount(); stored != 1 {
				t.Fatalf("stored %d conversations", stored)
			}
		})
	}
}

func (h *harness) storedCount() (n int) {
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { n = len(m.pairs) })
	return n
}

func (h *harness) sandboxesCreated() int {
	h.sandboxes.mu.Lock()
	defer h.sandboxes.mu.Unlock()
	return len(h.sandboxes.created)
}

func withOwner(record session.Record, owner string) session.Record {
	record.OwnerID = owner
	return record
}
