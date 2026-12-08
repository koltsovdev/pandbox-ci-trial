package execution

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestAgentExecutionCancelCarriesItsReason(t *testing.T) {
	for _, c := range []struct {
		name   string
		cancel func(*Service) error
		want   CancelReason
	}{
		{"public cancel", func(s *Service) error { return s.Cancel(context.Background(), "owner", "job") }, CancelUserRequested},
		{"pair idle stop", func(s *Service) error { return s.CancelFor(context.Background(), "owner", "job", CancelPairIdle) }, CancelPairIdle},
	} {
		t.Run(c.name, func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
			repository := &executionRepo{records: map[string]Record{"job": {ID: "job", OwnerID: "owner", SessionID: "session", IdempotencyKey: "job", SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo", Status: StateRunning, RuntimeIncarnation: "incarnation"}}, keys: map[string]string{"session:job": "job"}}
			runtime.set("job", agentExecution{ID: "job", Status: StateRunning, RuntimeIncarnation: "incarnation"})
			service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			var logs bytes.Buffer
			service.SetAuditRecorder(observability.NewRecorder(slog.New(slog.NewTextHandler(&logs, nil)), "installation"))
			if err := service.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := c.cancel(service); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs.String(), "action=execution_stop_requested") || !strings.Contains(logs.String(), "reason_code="+string(c.want)) {
				t.Fatalf("stop event = %s", logs.String())
			}
			runtime.mu.Lock()
			reasons := append([]string(nil), runtime.cancelReasons...)
			runtime.mu.Unlock()
			if len(reasons) == 0 || reasons[0] != string(c.want) {
				t.Fatalf("runtime cancel reasons = %v, want %s", reasons, c.want)
			}
			repository.mu.Lock()
			stored := repository.records["job"]
			repository.mu.Unlock()
			if stored.CancelReason != c.want {
				t.Fatalf("stored cancel reason = %q", stored.CancelReason)
			}
		})
	}
}

func TestCancelRefusesAnUnknownReason(t *testing.T) {
	service := &Service{}
	if err := service.CancelFor(context.Background(), "owner", "job", "because"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown reason = %v", err)
	}
}

// A V1 conversation owns what a finished process of a
// participant left running. ReleaseResources asks the runtime to stop it
// (release_resources) only for a finished execution whose resources are
// not drained; the execution's status stays. A plain cancel of a finished
// execution asks for nothing. The release is fenced to the runtime
// incarnation that ran the execution: a new incarnation in the same running
// container is never asked, and it is no proof that the resources are gone.
func TestReleaseResourcesAsksOnlyForWhatAFinishedExecutionLeftRunning(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	record := func(id string, status State, resources string) Record {
		return Record{ID: id, OwnerID: "owner", SessionID: "session", IdempotencyKey: id, SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo",
			Status: status, RuntimeIncarnation: "incarnation", OutputComplete: status.Terminal(), ResourceState: resources}
	}
	replaced := record("replaced", StateSucceeded, "retained")
	replaced.RuntimeIncarnation = "previous"
	repository := &executionRepo{records: map[string]Record{
		"retained": record("retained", StateSucceeded, "retained"),
		"drained":  record("drained", StateSucceeded, "drained"),
		"running":  record("running", StateRunning, ""),
		"replaced": replaced,
		"answered": record("answered", StateSucceeded, "retained"),
	}, keys: map[string]string{"session:retained": "retained", "session:drained": "drained", "session:running": "running", "session:replaced": "replaced", "session:answered": "answered"}}
	runtime.set("retained", agentExecution{ID: "retained", Status: StateSucceeded, RuntimeIncarnation: "incarnation", ResourceState: "retained"})
	runtime.set("drained", agentExecution{ID: "drained", Status: StateSucceeded, RuntimeIncarnation: "incarnation", ResourceState: "drained"})
	runtime.set("running", agentExecution{ID: "running", Status: StateRunning, RuntimeIncarnation: "incarnation"})
	// The runtime answers for another incarnation than the one that ran it.
	runtime.set("answered", agentExecution{ID: "answered", Status: StateSucceeded, RuntimeIncarnation: "other", ResourceState: "retained"})
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := service.CancelFor(context.Background(), "owner", "retained", CancelUserRequested); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"retained", "drained", "running"} {
		if err := service.ReleaseResources(context.Background(), "owner", id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if err := service.ReleaseResources(context.Background(), "owner", "replaced"); !errors.Is(err, ErrResourcesUnconfirmed) {
		t.Fatalf("release under a new incarnation = %v, want ErrResourcesUnconfirmed", err)
	}
	if err := service.ReleaseResources(context.Background(), "owner", "answered"); err == nil {
		t.Fatal("a release answered for another incarnation must fail")
	}
	runtime.mu.Lock()
	releases, cancels := append([]string(nil), runtime.releases...), len(runtime.cancelReasons)
	runtime.mu.Unlock()
	if !slices.Equal(releases, []string{"retained", "answered"}) || cancels != 0 {
		t.Fatalf("releases %v, cancels %d: want the releases of the retained executions of this runtime", releases, cancels)
	}
	for id, want := range map[string]string{"retained": "drained", "replaced": "retained", "answered": "retained"} {
		stored, err := service.Lookup(context.Background(), "owner", id)
		if err != nil || stored.Status != StateSucceeded || stored.ResourceState != want {
			t.Fatalf("%s after release: %+v, %v; want resources %s", id, stored, err, want)
		}
	}
}

// A sandbox whose container is confirmed stopped or deleted runs nothing:
// what its finished executions left is released without asking any
// runtime. A failed, unreachable sandbox without that proof is no proof:
// only its runtime's answer releases them.
func TestReleaseResourcesOfAStoppedSandboxNeedsNoRuntime(t *testing.T) {
	stoppedAt := time.Now()
	for _, c := range []struct {
		name       string
		sandbox    func(*session.Record)
		askRuntime bool
	}{
		{"deleted", func(s *session.Record) { s.Status = session.StateDeleted }, false},
		{"runtime stopped", func(s *session.Record) {
			s.Status, s.RuntimeReachable, s.Lifecycle.RuntimeStoppedAt = session.StateFailed, false, &stoppedAt
		}, false},
		{"unreachable", func(s *session.Record) { s.Status, s.RuntimeReachable = session.StateFailed, false }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			sandbox := agentSessionRecord()
			sessions, _ := session.NewService(&executionSessionRepo{record: sandbox}, runtime, executionProvisioner{}, executionImages{})
			repository := &executionRepo{records: map[string]Record{"job": {ID: "job", OwnerID: "owner", SessionID: "session", IdempotencyKey: "job", SpecFingerprint: strings.Repeat("a", 64),
				Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo", Status: StateSucceeded, RuntimeIncarnation: "incarnation", OutputComplete: true, ResourceState: "retained"}},
				keys: map[string]string{"session:job": "job"}}
			runtime.set("job", agentExecution{ID: "job", Status: StateSucceeded, RuntimeIncarnation: "incarnation", ResourceState: "retained"})
			service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			c.sandbox(&sandbox)
			sessions, _ = session.NewService(&executionSessionRepo{record: sandbox}, runtime, executionProvisioner{}, executionImages{})
			service.sessions = sessions
			if err := service.ReleaseResources(context.Background(), "owner", "job"); err != nil {
				t.Fatalf("release = %v", err)
			}
			runtime.mu.Lock()
			asked := len(runtime.releases) > 0
			runtime.mu.Unlock()
			repository.mu.Lock()
			stored := repository.records["job"]
			repository.mu.Unlock()
			// Without a stop proof only the runtime's answer releases them.
			if asked != c.askRuntime || stored.ResourceState != "drained" || stored.Status != StateSucceeded {
				t.Fatalf("asked the runtime %v, stored %s/%s", asked, stored.Status, stored.ResourceState)
			}
		})
	}
}
