//go:build integration

package mongodb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type providerMongoRuntime struct {
	appRuntime.SandboxRuntime
	mu        sync.Mutex
	processes map[string]map[string]any
	output    map[string]string
	launches  []map[string]any
	// listed is the runtime's execution.list inventory (empty when nil).
	listed []any
}
type providerMongoBridge struct {
	runtime *providerMongoRuntime
	reply   map[string]any
}

func (r *providerMongoRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &providerMongoBridge{runtime: r}, nil
}
func (*providerMongoBridge) Identity() appRuntime.AgentIdentity { return appRuntime.AgentIdentity{} }
func (*providerMongoBridge) Close() error                       { return nil }

// Receive delivers each request's reply once; afterwards it waits like a live
// stream with no new frames until the caller's context ends.
func (b *providerMongoBridge) Receive(ctx context.Context, target any) error {
	if b.reply == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	raw, _ := json.Marshal(b.reply)
	b.reply = nil
	return json.Unmarshal(raw, target)
}
func (b *providerMongoBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var req map[string]any
	_ = json.Unmarshal(raw, &req)
	r := b.runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	id, _ := req["execution_id"].(string)
	kind := req["type"].(string)
	reply := map[string]any{"type": kind + ".result", "request_id": req["request_id"]}
	switch kind {
	case "execution.start":
		if r.processes[id] == nil {
			r.launches = append(r.launches, req)
			status, code := "succeeded", 0
			output := `{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}` + "\n"
			if len(r.launches) == 1 {
				status, code = "failed", 1
				output += `{"type":"error","message":"Selected model is at capacity. Please try a different model."}` + "\n" + `{"type":"turn.failed","error":{"message":"Selected model is at capacity. Please try a different model."}}` + "\n"
			} else {
				output += `{"type":"turn.completed"}` + "\n"
			}
			r.processes[id] = map[string]any{"id": id, "status": status, "runtime_incarnation": "incarnation", "resource_state": "drained", "output_complete": true, "exit_code": code, "earliest_cursor": 1, "latest_cursor": 1}
			r.output[id] = base64.StdEncoding.EncodeToString([]byte(output))
		}
		reply["execution"] = r.processes[id]
	case "execution.subscribe", "execution.read":
		reply["execution"] = r.processes[id]
		reply["output"] = map[string]any{"earliest_cursor": 1, "latest_cursor": 1, "chunks": []map[string]any{{"cursor": 1, "stream": "stdout", "data": r.output[id]}}}
	case "execution.inspect":
		reply["execution"] = r.processes[id]
	case "execution.list":
		reply["executions"] = []any{}
		if r.listed != nil {
			reply["executions"] = r.listed
		}
	}
	b.reply = reply
	return nil
}

type providerMongoDependencies struct{}

func (providerMongoDependencies) Prepare(context.Context, session.Record) error { return nil }
func (providerMongoDependencies) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "image", nil, nil
}
func providerMongoService(t *testing.T, store *Store, r *providerMongoRuntime) *execution.Service {
	t.Helper()
	deps := providerMongoDependencies{}
	sessions, err := session.NewService(store, r, deps, deps)
	if err != nil {
		t.Fatal(err)
	}
	service, err := execution.NewService(store, sessions, r, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Shutdown(context.Background()) })
	return service
}
func awaitMongoProvider(t *testing.T, store *Store, want execution.State) execution.Record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, e := store.ExecutionByID(t.Context(), "capacity-turn")
		if e == nil && r.Status == want {
			return r
		}
		time.Sleep(time.Millisecond)
	}
	r, e := store.ExecutionByID(t.Context(), "capacity-turn")
	t.Fatal("provider state did not settle", r.Status, want, e)
	return execution.Record{}
}

// providerMongoStore owns one isolated, initialized database for a provider
// scenario: it is dropped and the store closed when the test ends. The URI
// lets a scenario reconnect as a restarted Manager would.
func providerMongoStore(t *testing.T) (*Store, string) {
	t.Helper()
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI required")
		}
		t.Skip("MONGO_TEST_URI unavailable")
	}
	uri, database := isolatedIntegrationURI(t, base)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
	store, err := Connect(t.Context(), uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	if err = store.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return store, uri
}

// seedProviderSandbox stores a ready Sandbox whose runtime is reachable.
func seedProviderSandbox(t *testing.T, store *Store, id string, now time.Time) session.Record {
	t.Helper()
	sandbox := session.Record{ID: id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64), Status: session.StateReady, SandboxImage: "image", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true, ContainerID: "container", Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
	if _, outcome, err := store.InsertSessionIntentRecord(t.Context(), sandbox, 0); err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	return sandbox
}

func TestProviderCapacityMongoRestartResumeAndAggregateStream(t *testing.T) {
	store, uri := providerMongoStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	deadline := now.Add(time.Hour)
	sandbox := seedProviderSandbox(t, store, "capacity-sandbox", now)
	record := execution.Record{ID: "capacity-turn", OwnerID: "owner", SessionID: sandbox.ID, IdempotencyKey: "capacity-key", SpecFingerprint: strings.Repeat("b", 64), Status: execution.StateDispatching, Argv: []string{"codex", "exec", "--json", "-m", "gpt-6.1-sol", "--", "Original payment task"}, WorkingDir: "/workspace/repo", Environment: []string{}, Agent: &execution.AgentAnnotation{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}, AcceptedAt: &now, DeadlineAt: &deadline, RuntimeIncarnation: "incarnation", CreatedAt: now, Provider: &execution.ProviderState{MaxRetries: 4, Phase: "started", Attempts: []execution.ProviderAttempt{{ID: "capacity-turn"}}}}
	if inserted, err := store.InsertExecution(t.Context(), record); err != nil || !inserted {
		t.Fatal(inserted, err)
	}
	runtime := &providerMongoRuntime{processes: map[string]map[string]any{}, output: map[string]string{}}
	first := providerMongoService(t, store, runtime)
	if err := first.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	waiting := awaitMongoProvider(t, store, execution.StateRetryWaiting)
	if waiting.Provider.DiagnosticBytes != 60 || waiting.Provider.ThreadID == "" || waiting.Provider.Attempt != 0 {
		t.Fatal(waiting.Provider)
	}
	if err := first.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Advance only the durable fixture deadline; production uses its manager timer.
	due := now.Add(-time.Second)
	waiting.Provider.NextAttemptAt = &due
	if ok, err := store.UpdateExecution(t.Context(), record.ID, execution.StateRetryWaiting, execution.StateRetryWaiting, map[string]any{"provider": waiting.Provider}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := store.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	reconnected, err := Connect(t.Context(), uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close(context.Background())
	restarted := providerMongoService(t, reconnected, runtime)
	if err = restarted.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	done := awaitMongoProvider(t, reconnected, execution.StateSucceeded)
	if done.Provider.Attempt != 1 || done.Provider.Phase != "recovered" || done.LatestCursor != 2 || !done.DeadlineAt.Equal(deadline) {
		t.Fatal(done.Provider, done.LatestCursor)
	}
	page, err := restarted.List(t.Context(), "owner", sandbox.ID, "", 10)
	if err != nil || len(page.Executions) != 1 {
		t.Fatal(page, err)
	}
	sequences := []uint64{}
	terminals := 0
	err = restarted.Stream(t.Context(), "owner", record.ID, 0, func(f execution.StreamFrame) error {
		if f.Output != nil {
			sequences = append(sequences, f.Output.Sequence)
		}
		if f.Kind == "terminal" {
			terminals++
		}
		return nil
	})
	if err != nil || len(sequences) != 2 || sequences[0] != 1 || sequences[1] != 2 || terminals != 1 {
		t.Fatal(sequences, terminals, err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.launches) != 2 {
		t.Fatal(runtime.launches)
	}
	argv, _ := json.Marshal(runtime.launches[1]["argv"])
	if strings.Contains(string(argv), "Original payment task") || !strings.Contains(string(argv), "resume") || runtime.launches[0]["execution_id"] == runtime.launches[1]["execution_id"] {
		t.Fatal(string(argv))
	}
}

// A retry attempt's process has no execution record of its own. With the
// production store, the Sandbox observation must still name the logical
// execution that owns the attempt.
func TestProviderAttemptObservationNamesItsExecutionWithMongo(t *testing.T) {
	store, _ := providerMongoStore(t)
	if _, err := store.ExecutionByID(t.Context(), "missing"); !errors.Is(err, execution.ErrNotFound) {
		t.Fatalf("missing execution error = %v, want execution.ErrNotFound", err)
	}
	sandbox, record, runtime := seedObservedRetryAttempt(t, store)
	service := providerMongoService(t, store, runtime)
	stored, err := store.SessionByID(t.Context(), sandbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.RecoverSession(t.Context(), stored); err != nil {
		t.Fatalf("recovering a Sandbox whose runtime lists a retry attempt failed: %v", err)
	}
	projected, err := store.SessionByID(t.Context(), sandbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if projected.ExecutionObservation == nil || projected.ExecutionObservation.ExecutionID != record.ID || projected.ExecutionObservation.State != "no_recent_progress" {
		t.Fatalf("sandbox observation = %+v, want the logical execution %s", projected.ExecutionObservation, record.ID)
	}
}

// seedObservedRetryAttempt stores a running provider execution on its first
// retry and a runtime that lists only that attempt's process, observed as
// making no progress.
func seedObservedRetryAttempt(t *testing.T, store *Store) (session.Record, execution.Record, *providerMongoRuntime) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	deadline := now.Add(time.Hour)
	sandbox := seedProviderSandbox(t, store, "observed-sandbox", now)
	attempt := "observed-turn-attempt-1"
	record := execution.Record{ID: "observed-turn", OwnerID: "owner", SessionID: sandbox.ID, IdempotencyKey: "observed-key", SpecFingerprint: strings.Repeat("b", 64), Status: execution.StateRunning, Argv: []string{"codex", "exec", "--json", "--", "task"}, WorkingDir: "/workspace/repo", Environment: []string{}, Agent: &execution.AgentAnnotation{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}, AcceptedAt: &now, DeadlineAt: &deadline, RuntimeIncarnation: "incarnation", CreatedAt: now, Provider: &execution.ProviderState{MaxRetries: 4, Attempt: 1, Phase: "started", Attempts: []execution.ProviderAttempt{{ID: "observed-turn"}, {ID: attempt}}}}
	if inserted, err := store.InsertExecution(t.Context(), record); err != nil || !inserted {
		t.Fatal(inserted, err)
	}
	process := map[string]any{"id": attempt, "status": "running", "runtime_incarnation": "incarnation", "resource_state": "active", "earliest_cursor": 1, "latest_cursor": 0, "observation": map[string]any{"execution_id": attempt, "observation_state": "no_recent_progress"}}
	runtime := &providerMongoRuntime{processes: map[string]map[string]any{attempt: process}, output: map[string]string{attempt: ""}, listed: []any{process}}
	return sandbox, record, runtime
}
