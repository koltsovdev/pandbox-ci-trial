//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

// The production conversation engine and the
// production sandbox close on one Mongo store, both recreated like a Manager
// restart, while the agents' processes (stopExecutions) and the sandbox
// runtime outlive them.

// stopProcess is one agent process of stopExecutions.
type stopProcess struct {
	record execution.Record
	events []execution.Event
	seq    uint64
	ended  bool
	exit   int
	turns  int
}

// stopExecutions is the execution service of an agent runtime that outlives
// the Manager: Claude processes that answer each message in one turn.
// slowCancels accepts a cancellation without ending the process (end ends
// it).
type stopExecutions struct {
	mu          sync.Mutex
	changed     chan struct{}
	processes   map[string]*stopProcess
	order       []string
	slowCancels bool
	cancels     []string
	// holdText holds the result of a turn whose input contains it, until
	// releaseHeld: the turn runs meanwhile.
	holdText string
	held     map[string][]string
}

func newStopExecutions() *stopExecutions {
	return &stopExecutions{changed: make(chan struct{}), processes: map[string]*stopProcess{}}
}

func (f *stopExecutions) broadcastLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *stopExecutions) Create(_ context.Context, request execution.CreateRequest) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.order {
		if p := f.processes[id]; p.record.IdempotencyKey == request.IdempotencyKey && p.record.SessionID == request.SessionID {
			return p.record, nil
		}
	}
	id := fmt.Sprintf("exec-%d", len(f.order)+1)
	record := execution.Record{ID: id, OwnerID: request.OwnerID, SessionID: request.SessionID, IdempotencyKey: request.IdempotencyKey,
		Argv: slices.Clone(request.Argv), Agent: request.Agent, LiveInput: request.LiveInput, PeerKey: request.PeerKey, Status: execution.StateRunning}
	f.processes[id] = &stopProcess{record: record}
	f.order = append(f.order, id)
	f.broadcastLocked()
	return record, nil
}

func (f *stopExecutions) record(id string) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.processes[id]
	if !ok {
		return execution.Record{}, execution.ErrNotFound
	}
	return p.record, nil
}

func (f *stopExecutions) Get(_ context.Context, _, id string) (execution.Record, error) {
	return f.record(id)
}

func (f *stopExecutions) Lookup(_ context.Context, _, id string) (execution.Record, error) {
	return f.record(id)
}

func (f *stopExecutions) LookupByIdempotencyKey(_ context.Context, owner, sessionID, key string) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.order {
		if r := f.processes[id].record; r.IdempotencyKey == key && r.OwnerID == owner && r.SessionID == sessionID {
			return r, nil
		}
	}
	return execution.Record{}, execution.ErrNotFound
}

func (f *stopExecutions) List(_ context.Context, _, sessionID, _ string, _ int) (execution.Page, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	page := execution.Page{Executions: []execution.Record{}}
	for _, id := range f.order {
		if r := f.processes[id].record; r.SessionID == sessionID {
			page.Executions = append(page.Executions, r)
		}
	}
	return page, nil
}

func (f *stopExecutions) CancelFor(_ context.Context, _, id string, _ execution.CancelReason) error {
	f.mu.Lock()
	f.cancels = append(f.cancels, id)
	slow := f.slowCancels
	f.mu.Unlock()
	if !slow {
		f.end(id, 143)
	}
	return nil
}

// end ends the process.
func (f *stopExecutions) end(id string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	if p == nil || p.ended {
		return
	}
	p.ended, p.exit, p.record.Status, p.record.ResourceState = true, code, execution.StateFailed, "drained"
	f.broadcastLocked()
}

// endAll ends every process still running.
func (f *stopExecutions) endAll() {
	f.mu.Lock()
	ids := slices.Clone(f.order)
	f.mu.Unlock()
	for _, id := range ids {
		f.end(id, 143)
	}
}

func (f *stopExecutions) ReleaseResources(context.Context, string, string) error { return nil }

// running are the processes that still run.
func (f *stopExecutions) running() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, id := range f.order {
		if !f.processes[id].ended {
			ids = append(ids, id)
		}
	}
	return ids
}

func (f *stopExecutions) pushLocked(p *stopProcess, line string) {
	p.seq++
	p.events = append(p.events, execution.Event{Sequence: p.seq, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte(line)), Encoding: "base64"})
}

// Input is a Claude stdin message: the process acknowledges it and answers
// in one turn (init, replay, result), like the CLI.
func (f *stopExecutions) Input(_ context.Context, _, id string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	if p == nil || p.ended {
		return fmt.Errorf("%w: %w", execution.ErrInputNotDelivered, execution.ErrInputClosed)
	}
	var message map[string]any
	_ = json.Unmarshal(bytes.TrimSpace(data), &message)
	uuid, _ := message["uuid"].(string)
	sessionID := stopArg(p.record.Argv, "--session-id") + stopArg(p.record.Argv, "--resume")
	p.turns++
	row := func(fields map[string]any) {
		fields["session_id"] = sessionID
		encoded, _ := json.Marshal(fields)
		f.pushLocked(p, string(encoded)+"\n")
	}
	row(map[string]any{"type": "system", "subtype": "init", "uuid": fmt.Sprintf("init-%d", p.turns), "user_message_uuids": []string{uuid}})
	row(map[string]any{"type": "user", "uuid": uuid, "message": message["message"], "parent_tool_use_id": nil, "isReplay": true})
	result := map[string]any{"type": "result", "subtype": "success", "is_error": false, "uuid": fmt.Sprintf("result-%d", p.turns), "duration_ms": 10,
		"total_cost_usd": 0.01, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}, "user_message_uuids": []string{uuid}, "terminal_reason": "completed",
		"session_id": sessionID}
	if f.holdText != "" && bytes.Contains(data, []byte(f.holdText)) {
		encoded, _ := json.Marshal(result)
		if f.held == nil {
			f.held = map[string][]string{}
		}
		f.held[id] = append(f.held[id], string(encoded)+"\n")
	} else {
		row(result)
	}
	f.broadcastLocked()
	return nil
}

// releaseHeld ends the held turns.
func (f *stopExecutions) releaseHeld() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, lines := range f.held {
		for _, line := range lines {
			f.pushLocked(f.processes[id], line)
		}
	}
	f.held = nil
	f.broadcastLocked()
}

func (f *stopExecutions) InputOnce(ctx context.Context, owner, id string, _ int64, data []byte) (bool, error) {
	err := f.Input(ctx, owner, id, data)
	return err == nil, err
}

func (f *stopExecutions) RuntimeHas(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (f *stopExecutions) ReplyPeer(context.Context, string, string, string, execution.PeerDecision) (bool, error) {
	return true, nil
}

// Stream is execution.Stream: a state frame, the backlog, caught_up, live
// output and, once the process ended, a terminal frame.
func (f *stopExecutions) Stream(ctx context.Context, _, id string, after uint64, emit func(execution.StreamFrame) error) error {
	state := func(p *stopProcess) execution.StreamState {
		s := execution.StreamState{ID: id, Status: execution.StateRunning, RuntimeIncarnation: "runtime-1"}
		if p.ended {
			exit := p.exit
			s.Status, s.OutputComplete, s.ExitCode, s.ResourceState = p.record.Status, true, &exit, p.record.ResourceState
		}
		return s
	}
	f.mu.Lock()
	p, ok := f.processes[id]
	if !ok {
		f.mu.Unlock()
		return execution.ErrNotFound
	}
	first := state(p)
	f.mu.Unlock()
	if err := emit(execution.StreamFrame{Kind: "state", State: &first}); err != nil {
		return err
	}
	caught := false
	for {
		f.mu.Lock()
		var pending []execution.Event
		for _, event := range p.events {
			if event.Sequence > after {
				pending = append(pending, event)
			}
		}
		ended, current, wait := p.ended, state(p), f.changed
		f.mu.Unlock()
		for _, event := range pending {
			after = event.Sequence
			if err := emit(execution.StreamFrame{Kind: "output", Output: &event}); err != nil {
				return err
			}
		}
		if len(pending) > 0 {
			continue
		}
		if !caught {
			caught = true
			if err := emit(execution.StreamFrame{Kind: "caught_up", State: &current}); err != nil {
				return err
			}
			continue
		}
		if ended {
			return emit(execution.StreamFrame{Kind: "terminal", State: &current})
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func stopArg(argv []string, name string) string {
	for index, value := range argv {
		if value == name && index+1 < len(argv) {
			return argv[index+1]
		}
		if after, ok := strings.CutPrefix(value, name+"="); ok {
			return after
		}
	}
	return ""
}

// stopStore is the Mongo store with the check that no close question,
// deletion or closing is saved while a conversation of its sandbox is open.
type stopStore struct {
	*Store
	mu sync.Mutex
	// questions and deletions count the close saves in question and in
	// deleting/deleted; early counts those (and closing saves) made while a
	// conversation of the sandbox was open.
	questions, deletions, early int
}

func (s *stopStore) SaveTabClose(ctx context.Context, op terminal.CloseOperation) error {
	if op.State == terminal.CloseClosing || op.State == terminal.CloseQuestion || op.State == terminal.CloseDeleting || op.State == terminal.CloseDeleted {
		open, err := s.Store.OpenConversationIDOn(ctx, op.OwnerID, op.SessionID)
		s.mu.Lock()
		if err != nil || open != "" {
			s.early++
		}
		switch op.State {
		case terminal.CloseQuestion:
			s.questions++
		case terminal.CloseDeleting, terminal.CloseDeleted:
			s.deletions++
		}
		s.mu.Unlock()
	}
	return s.Store.SaveTabClose(ctx, op)
}

func (s *stopStore) counts() (questions, deletions, early int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions, s.deletions, s.early
}

// stopRuntime is the sandbox runtime: deletions are counted, and one made
// while a conversation of the sandbox is open counts as early.
type stopRuntime struct {
	lastTabSandboxRuntime
	store            *Store
	deletes, earlyDe atomic.Int32
}

func (r *stopRuntime) Delete(ctx context.Context, sandbox appRuntime.Sandbox) error {
	r.deletes.Add(1)
	if open, err := r.store.OpenConversationIDOn(ctx, auth.OwnerID, "sandbox"); err != nil || open != "" {
		r.earlyDe.Add(1)
	}
	return nil
}

// Run is a workspace inspection of the close question: the guest does not
// answer, so the question says the inspection is unavailable.
func (r *stopRuntime) Run(context.Context, appRuntime.RunRequest) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, errors.New("guest unreachable")
}

func (r *stopRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, errors.New("the guest is not contacted by a forced deletion")
}

// stopSandboxes is the sandbox service of the engine: a new conversation
// takes the prepared sandbox; reads are the session service's.
type stopSandboxes struct{ sessions *session.Service }

func (s stopSandboxes) Create(ctx context.Context, _ session.CreateRequest) (session.Record, error) {
	return s.sessions.Get(ctx, auth.OwnerID, "sandbox")
}
func (s stopSandboxes) Get(ctx context.Context, owner, id string) (session.Record, error) {
	return s.sessions.Get(ctx, owner, id)
}
func (s stopSandboxes) List(ctx context.Context, owner string) ([]session.Record, error) {
	return s.sessions.List(ctx, owner)
}

// closeStack is one Manager incarnation of the stack: the engine bound to
// the terminal service at construction, as run.go binds them.
type closeStack struct {
	t           *testing.T
	store       *stopStore
	executions  *stopExecutions
	runtime     *stopRuntime
	preferences *auth.Service
	sessions    *session.Service
	engine      *conversation.Service
	tabs        *terminal.Service
	// watched is the conversation whose unended stops the observer of each
	// service incarnation reports.
	watched  string
	observer *stopObserver
}

// stopObserver is the terminal service's view of the production engine
// (terminal.CloseConversations): it delegates every call, and reports on
// unended once a close's StopConversation of the watched conversation was
// really processed and answered not ended, without an error.
type stopObserver struct {
	*conversation.Service
	watched string
	unended chan struct{}
}

func (o *stopObserver) StopConversation(ctx context.Context, ownerID, id string) (bool, error) {
	ended, err := o.Service.StopConversation(ctx, ownerID, id)
	if id == o.watched && !ended && err == nil {
		select {
		case o.unended <- struct{}{}:
		default:
		}
	}
	return ended, err
}

// awaitUnendedStop returns once close recovery of this incarnation stopped
// the watched conversation and found it not ended yet.
func (s *closeStack) awaitUnendedStop() {
	s.t.Helper()
	select {
	case <-s.observer.unended:
	case <-s.t.Context().Done():
		s.t.Fatal("close recovery never processed the open conversation")
	}
}

func newCloseStack(t *testing.T) *closeStack {
	t.Helper()
	store := pairMongoStore(t)
	preferences, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := preferences.Bootstrap(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	claude, _ := agents.Lookup(agents.Claude)
	now := time.Now().UTC().Truncate(time.Millisecond)
	record := session.Record{ID: "sandbox", OwnerID: auth.OwnerID, ContainerID: "container", Capabilities: []string{claude.Capability}, IdempotencyKey: "sandbox",
		RequestFingerprint: strings.Repeat("c", 64), Status: session.StateReady, RuntimeReachable: true, LaunchMode: session.LaunchHeadless,
		SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("sandbox", now), CreatedAt: now, UpdatedAt: now}
	if outcome, err := store.InsertSessionIntent(t.Context(), record, 0); err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert sandbox = %s %v", outcome, err)
	}
	s := &closeStack{t: t, store: &stopStore{Store: store}, executions: newStopExecutions(),
		runtime: &stopRuntime{store: store}, preferences: preferences}
	s.start()
	t.Cleanup(s.stop)
	return s
}

// start builds the engine and the terminal service and recovers the engine.
func (s *closeStack) start() {
	t := s.t
	t.Helper()
	sessions, err := session.NewService(s.store, s.runtime, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s.sessions = sessions
	s.engine = conversation.NewService(s.store, stopSandboxes{sessions}, s.executions, logger)
	s.observer = &stopObserver{Service: s.engine, watched: s.watched, unended: make(chan struct{}, 1)}
	s.tabs, err = terminal.NewService(t.Context(), s.store, sessions, s.runtime, logger, terminal.WithClosePolicy(s.preferences), terminal.WithCloseConversations(s.observer))
	if err != nil {
		t.Fatal(err)
	}
	s.engine.SetSessionFence(s.tabs)
	if err := s.engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (s *closeStack) stop() {
	if s.engine != nil {
		s.engine.Close()
		s.tabs.Shutdown()
		s.engine, s.tabs = nil, nil
	}
}

// restart is a Manager restart: both services end and are built again on
// the same store; the processes keep running.
func (s *closeStack) restart() {
	s.t.Helper()
	s.stop()
	s.start()
}

// runCloseRecovery runs close recovery in the background, as the Manager
// does (no client request); the returned stop cancels it and waits until it
// returned.
func (s *closeStack) runCloseRecovery() (stop func()) {
	ctx, cancel := context.WithCancel(s.t.Context())
	done := make(chan struct{})
	tabs := s.tabs
	go func() {
		defer close(done)
		tabs.RunCloseRecovery(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// conversationWith creates a conversation (peer: a pair) and starts its
// participants with a message each; it returns its ID once every process
// answered.
func (s *closeStack) conversationWith(peer bool) string {
	t := s.t
	t.Helper()
	claude, _ := agents.Lookup(agents.Claude)
	request := conversation.CreateRequest{OwnerID: auth.OwnerID, IdempotencyKey: "create-1", ProfileID: "profile", ProfileRevision: 1,
		Primary: conversation.AgentSpec{Kind: agents.Claude, Model: claude.Models[0].ID, Effort: "high"}}
	roles := []conversation.Role{conversation.Primary}
	if peer {
		request.Peer = &conversation.AgentSpec{Kind: agents.Claude, Model: claude.Models[0].ID, Effort: "medium"}
		roles = append(roles, conversation.Peer)
	}
	c, err := s.engine.Create(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	s.eventually("active", func() bool { return s.stored(c.ID).Status == conversation.StatusActive })
	for _, role := range roles {
		if _, err := s.engine.SendMessage(t.Context(), conversation.SendRequest{OwnerID: auth.OwnerID, ConversationID: c.ID, IdempotencyKey: "m-" + string(role), To: role, Text: "work"}); err != nil {
			t.Fatal(err)
		}
	}
	s.eventually("processes run", func() bool { return len(s.executions.running()) == len(roles) })
	return c.ID
}

func (s *closeStack) stored(id string) conversation.Conversation {
	s.t.Helper()
	c, err := s.store.ConversationByID(s.t.Context(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

func (s *closeStack) close(id string) terminal.CloseOperation {
	s.t.Helper()
	op, err := s.store.LoadTabClose(s.t.Context(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return op
}

func (s *closeStack) eventually(what string, condition func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			s.t.Fatalf("timeout: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// noQuestionOrDeletion asserts that the close neither asked nor deleted.
func (s *closeStack) noQuestionOrDeletion(at string) {
	s.t.Helper()
	questions, deletions, early := s.store.counts()
	if questions != 0 || deletions != 0 || early != 0 || s.runtime.deletes.Load() != 0 {
		s.t.Fatalf("%s: questions %d, deletions %d (runtime %d), early %d", at, questions, deletions, s.runtime.deletes.Load(), early)
	}
}

// noEarly asserts that no closing, question or deletion came while a
// conversation of the sandbox was open.
func (s *closeStack) noEarly() {
	s.t.Helper()
	if _, _, early := s.store.counts(); early != 0 || s.runtime.earlyDe.Load() != 0 {
		s.t.Fatalf("closing, question or deletion beside an open conversation: %d / %d", early, s.runtime.earlyDe.Load())
	}
}
