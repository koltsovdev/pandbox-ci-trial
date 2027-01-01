package execution

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type refusingOutputBudget struct{ err error }

func (b refusingOutputBudget) Ensure(context.Context, string, string) error { return b.err }

// A refused output is told apart from a start whose outcome is not known, and
// from a full execution service, which HTTP clients see as another status.
func TestCreateWithoutOutputSpaceStoresNothing(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessions, err := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, err := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "first", Argv: []string{"/bin/true"}}
	for _, cause := range []error{errors.New("the limit is full"), appRuntime.ErrRuntimeUpgradeRequired} {
		service.SetOutputBudget(refusingOutputBudget{cause})
		_, err = service.Create(t.Context(), request)
		if !errors.Is(err, ErrOutputNotAdmitted) || !errors.Is(err, cause) || errors.Is(err, ErrCapacity) {
			t.Fatalf("refusal = %v", err)
		}
	}
	if len(repository.records) != 0 || runtime.starts.Load() != 0 {
		t.Fatalf("a refused start left %d records and %d starts", len(repository.records), runtime.starts.Load())
	}
	service.SetOutputBudget(refusingOutputBudget{})
	defer func() { _ = service.Shutdown(context.Background()) }()
	if record, err := service.Create(t.Context(), request); err != nil || record.IdempotencyKey != "first" {
		t.Fatalf("the repeated start = %+v, %v", record, err)
	}
}
