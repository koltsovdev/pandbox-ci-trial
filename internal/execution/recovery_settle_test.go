package execution

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// A recovery settles the owners of the stopped incarnation while its stop
// proof holds: a finished execution with retained resources, a running one,
// and one stored without a runtime incarnation are all released, so that
// the new incarnation never has to release what it did not run.
func TestRecoverSessionReleasesWhatTheStoppedIncarnationLeft(t *testing.T) {
	stoppedAt := time.Now().UTC()
	runtime := newAgentExecutionRuntime()
	sandbox := agentSessionRecord()
	sandbox.Status, sandbox.RuntimeReachable, sandbox.Lifecycle.RuntimeStoppedAt = session.StateFailed, false, &stoppedAt
	sessions, _ := session.NewService(&executionSessionRepo{record: sandbox}, runtime, executionProvisioner{}, executionImages{})
	base := Record{OwnerID: "owner", SessionID: "session", SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo"}
	records := map[string]Record{}
	for _, c := range []struct {
		id          string
		status      State
		incarnation string
		resources   string
	}{
		{"finished-retained", StateSucceeded, "incarnation", "retained"},
		{"lost-active", StateLost, "incarnation", "active"},
		{"running", StateRunning, "incarnation", "active"},
		{"unknown-without-incarnation", StateFailed, "", "unknown"},
	} {
		record := base
		record.ID, record.IdempotencyKey, record.Status, record.RuntimeIncarnation, record.ResourceState = c.id, c.id, c.status, c.incarnation, c.resources
		records[c.id] = record
	}
	repository := &executionRepo{records: records, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.RecoverSession(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
	repository.mu.Lock()
	for id, record := range repository.records {
		if !record.Status.Terminal() || record.ResourceState != "drained" {
			t.Errorf("%s: %s/%s after settling", id, record.Status, record.ResourceState)
		}
	}
	repository.mu.Unlock()

	// After the recovery the sandbox runs a new incarnation: nothing of the
	// previous one is left for it to release.
	recovered := agentSessionRecord()
	recovered.RuntimeIncarnation = "incarnation-after-recovery"
	service.sessions, _ = session.NewService(&executionSessionRepo{record: recovered}, runtime, executionProvisioner{}, executionImages{})
	for id := range records {
		if err := service.ReleaseResources(context.Background(), "owner", id); err != nil {
			t.Errorf("%s: release after recovery = %v", id, err)
		}
	}
}

// Without a stop proof nothing is declared released.
func TestRecoverSessionWithoutStopProofReleasesNothing(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sandbox := agentSessionRecord()
	sandbox.Status, sandbox.RuntimeReachable = session.StateFailed, false
	sessions, _ := session.NewService(&executionSessionRepo{record: sandbox}, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{"job": {ID: "job", OwnerID: "owner", SessionID: "session", IdempotencyKey: "job", SpecFingerprint: strings.Repeat("a", 64),
		Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo", Status: StateSucceeded, RuntimeIncarnation: "incarnation", ResourceState: "retained"}}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.RecoverSession(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if got := repository.records["job"].ResourceState; got != "retained" {
		t.Fatalf("released without a stop proof: %s", got)
	}
}

// A live or merely unreachable container, and a new incarnation after a
// recovery, are no proof that processes stopped: what finished executions
// left stays theirs to release, and nothing is declared drained.
func TestRecoverSessionDrainsNothingWithoutAStopProof(t *testing.T) {
	stoppedBefore := time.Now().UTC().Add(-time.Hour)
	for _, c := range []struct {
		name    string
		sandbox func(*session.Record)
	}{
		{"live", func(r *session.Record) {}},
		{"unreachable", func(r *session.Record) { r.Status, r.RuntimeReachable = session.StateFailed, false }},
		{"new-incarnation-after-recovery", func(r *session.Record) {
			r.RuntimeIncarnation = "incarnation-after-recovery"
			r.Lifecycle.Recovery = &session.RecoveryLifecycle{State: session.RecoveryCompleted, Trigger: "container_stopped", PreviousStoppedAt: &stoppedBefore, PreviousIncarnation: "incarnation"}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			sandbox := agentSessionRecord()
			c.sandbox(&sandbox)
			if sandbox.ProcessesStopped() {
				t.Fatal("the case must have no stop proof")
			}
			sessions, _ := session.NewService(&executionSessionRepo{record: sandbox}, runtime, executionProvisioner{}, executionImages{})
			base := Record{OwnerID: "owner", SessionID: "session", SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo", RuntimeIncarnation: sandbox.RuntimeIncarnation}
			finished, lost := base, base
			finished.ID, finished.IdempotencyKey, finished.Status, finished.ResourceState = "finished", "finished", StateSucceeded, "retained"
			lost.ID, lost.IdempotencyKey, lost.Status, lost.ResourceState = "lost", "lost", StateLost, "active"
			repository := &executionRepo{records: map[string]Record{"finished": finished, "lost": lost}, keys: map[string]string{}}
			service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err := service.RecoverSession(context.Background(), sandbox); err != nil {
				t.Fatal(err)
			}
			repository.mu.Lock()
			defer repository.mu.Unlock()
			if got := repository.records["finished"].ResourceState; got != "retained" {
				t.Fatalf("finished: %s", got)
			}
			if got := repository.records["lost"].ResourceState; got != "active" {
				t.Fatalf("lost: %s", got)
			}
		})
	}
}

// failingDrainRepo fails the next writes of a drained resource state.
type failingDrainRepo struct {
	*executionRepo
	failDrains int
}

func (r *failingDrainRepo) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if fields["resource_state"] == "drained" && r.failDrains > 0 {
		r.failDrains--
		return false, errors.New("execution store unavailable")
	}
	return r.executionRepo.UpdateExecution(ctx, id, from, to, fields)
}

// A running execution of a stopped runtime is stored lost and its owner
// (reservation and monitor) is released at once, also when the following
// drained write fails: that write is repeated by the next recovery, which
// it keeps from starting until then.
func TestLostExecutionReleasesItsOwnerAlsoWhenItsDrainFails(t *testing.T) {
	stoppedAt := time.Now().UTC()
	runtime := &lostAgentRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	record := checkpointJob("lost-drain", StateRunning)
	record.RuntimeIncarnation, record.ResourceState = "incarnation", "active"
	repository := &failingDrainRepo{executionRepo: checkpointRecords(record), failDrains: 1}
	service, sessions := checkpointService(t, runtime, repository, 1)
	sessions.record.Status, sessions.record.RuntimeReachable, sessions.record.ActiveExecutions = session.StateFailed, false, 1
	sessions.record.Lifecycle.RuntimeStoppedAt = &stoppedAt
	sandbox := sessions.record
	if !sandbox.ProcessesStopped() {
		t.Fatal("the sandbox must carry a stop proof")
	}
	monitorCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.active[record.ID] = &activeExecution{cancel: cancel, done: make(chan struct{})}
	service.restoreReservation(record.ID, sandbox.ID)

	if err := service.RecoverSession(context.Background(), sandbox); err == nil {
		t.Fatal("a failed drain must keep the recovery from starting")
	}
	lost, _ := repository.ExecutionByID(context.Background(), record.ID)
	service.mu.Lock()
	outstanding := service.outstanding
	service.mu.Unlock()
	if lost.Status != StateLost || lost.ResourceState == "drained" || monitorCtx.Err() == nil || outstanding != 0 {
		t.Fatalf("after the failed drain: %s/%s monitor=%v outstanding=%d", lost.Status, lost.ResourceState, monitorCtx.Err(), outstanding)
	}
	if err := service.RecoverSession(context.Background(), sandbox); err != nil {
		t.Fatalf("repeated recovery: %v", err)
	}
	drained, _ := repository.ExecutionByID(context.Background(), record.ID)
	if drained.ResourceState != "drained" {
		t.Fatalf("drain not repeated: %s", drained.ResourceState)
	}
}
