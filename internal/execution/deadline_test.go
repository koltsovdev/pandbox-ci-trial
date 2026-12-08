package execution

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type deadlineRuntime struct {
	*agentExecutionRuntime
	muDeadline sync.Mutex
	starts     []map[string]any
	old        bool
}
type deadlineBridge struct {
	appRuntime.AgentBridge
	runtime *deadlineRuntime
}

func (r *deadlineRuntime) OpenAgent(ctx context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	b, e := r.agentExecutionRuntime.OpenAgent(ctx, s)
	return &deadlineBridge{b, r}, e
}
func (b *deadlineBridge) Identity() appRuntime.AgentIdentity {
	i := b.AgentBridge.Identity()
	if b.runtime.old {
		i.Capabilities = i.Capabilities[1:]
	}
	return i
}
func (b *deadlineBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["type"] == "execution.start" {
		b.runtime.muDeadline.Lock()
		b.runtime.starts = append(b.runtime.starts, m)
		b.runtime.muDeadline.Unlock()
	}
	return b.AgentBridge.Send(ctx, value)
}
func TestFrozenDeadlineSurvivesAmbiguousDispatchAndRecovery(t *testing.T) {
	runtime := &deadlineRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	runtime.dropStartRequest.Store(true)
	runtime.holdStarts.Store(true)
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	accepted := time.Now().UTC().Truncate(time.Millisecond)
	deadline := accepted.Add(time.Hour)
	request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "deadline", Argv: []string{"sleep", "30"}, AcceptedAt: &accepted, DeadlineAt: &deadline, PolicyRevision: "interactive-v1"}
	first, err := service.Create(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err = service.Shutdown(stop); err != nil {
		t.Fatal(err)
	}
	recovered, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer recovered.Shutdown(stop)
	if err = recovered.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	duplicate, err := recovered.Create(t.Context(), request)
	if err != nil || duplicate.ID != first.ID || duplicate.DeadlineAt == nil || !duplicate.DeadlineAt.Equal(deadline) {
		t.Fatalf("deadline/identity changed: %+v %v", duplicate, err)
	}
	runtime.muDeadline.Lock()
	defer runtime.muDeadline.Unlock()
	if len(runtime.starts) < 2 {
		t.Fatal("recovery did not retry uncertain dispatch")
	}
	for _, start := range runtime.starts {
		if start["execution_id"] != first.ID || start["deadline_at"] != deadline.Format(time.RFC3339Nano) || start["timeout_seconds"] != nil {
			t.Fatal("recovery granted new budget", start["deadline_at"])
		}
	}
	changed := request
	later := deadline.Add(time.Second)
	changed.DeadlineAt = &later
	if _, err = recovered.Create(t.Context(), changed); err != ErrInvalidInput {
		t.Fatal("changed deadline reused operation", err)
	}
}
func TestDeadlineValidationAndExpiredQueue(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Second)
	accepted := past.Add(-time.Hour)
	if validateDeadline(CreateRequest{DeadlineAt: &past, AcceptedAt: &accepted}, now) != nil {
		t.Fatal("elapsed frozen request must remain retryable")
	}
	if validateDeadline(CreateRequest{DeadlineAt: &past, Timeout: time.Second}, now) == nil {
		t.Fatal("conflicting budgets accepted")
	}
	runtime := &deadlineRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	record, err := service.Create(t.Context(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "expired", Argv: []string{"true"}, AcceptedAt: &accepted, DeadlineAt: &past})
	if err != nil || record.Status != StateFailed || record.Reason != "deadline_exceeded" || runtime.starts != nil {
		t.Fatalf("expired launch: %+v %v", record, err)
	}
}
