package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type failedMaterializationRuntime struct{ fakeRuntime }

func (r *failedMaterializationRuntime) Inspect(ctx context.Context, id string) (appRuntime.Sandbox, error) {
	if r.deletes > 0 {
		return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
	}
	return r.fakeRuntime.Inspect(ctx, id)
}

type failedMaterializationPlanner struct {
	passProvisioner
	runtime *failedMaterializationRuntime
}

func (p failedMaterializationPlanner) BuildPreparationPlan(context.Context, Record) (PreparationPlan, error) {
	return PreparationPlan{}, nil
}

func (p failedMaterializationPlanner) MaterializeWorkspace(_ context.Context, record Record, _ PreparationPlan) (MaterializedWorkspace, error) {
	workspace := workspaceIdentity(record)
	workspace.RuntimeProtocol, workspace.RuntimeContract = record.RuntimeProtocol, record.RuntimeContract
	workspace.Running = true
	p.runtime.inspectSandbox = &workspace
	return MaterializedWorkspace{}, fmt.Errorf("begin scoped file write: %w", &appRuntime.AgentError{
		Code: "file_operation_failed", Message: "PRIVATE_CANARY missing directory",
	})
}

type failedCleanupRecovery struct {
	runtime  *failedMaterializationRuntime
	calls    int
	failOnce bool
}

func (r *failedCleanupRecovery) EnsureRecovered(ctx context.Context, record Record, _ int64) error {
	r.calls++
	if record.RuntimeReachable {
		_, err := r.runtime.Inspect(ctx, record.ContainerID)
		return err
	}
	if !record.ProcessesStopped() {
		return errors.New("child recovery requires durable stop proof")
	}
	if r.failOnce {
		r.failOnce = false
		return errors.New("child recovery temporarily unavailable")
	}
	return nil
}

func TestCloseAfterWorkspaceMaterializationFails(t *testing.T) {
	for _, test := range []struct {
		name    string
		restart bool
		legacy  bool
	}{
		{name: "same_manager"},
		{name: "resume_accepted_close", restart: true},
		{name: "resume_legacy_cursor", restart: true, legacy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			repository := &identitySessionRepo{&sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}}
			runtime := &failedMaterializationRuntime{}
			planner := failedMaterializationPlanner{runtime: runtime}
			service, err := NewServiceWithLogger(repository, runtime, planner, fixedImages("image"), logger)
			if err != nil {
				t.Fatal(err)
			}
			controller := service.controller
			t.Cleanup(func() { _ = controller.Close() })
			service.now = func() time.Time { return now }
			controller.now = service.now
			recovery := &failedCleanupRecovery{runtime: runtime}
			controller.SetResourceRecovery(recovery)

			record, err := service.Create(ctx, CreateRequest{OwnerID: "owner", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, IdempotencyKey: "failed-materialization"})
			if err != nil || record.Status != StateProvisioning || record.Lifecycle.Provision.Step != StepMaterializeWorkspace || !record.RuntimeReachable {
				t.Fatalf("initial start: status=%s step=%s reachable=%v err=%v", record.Status, record.Lifecycle.Provision.Step, record.RuntimeReachable, err)
			}
			for range 2 {
				now = *record.Lifecycle.NextAttemptAt
				record, err = controller.DriveAccepted(ctx, record.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if record.Status != StateFailed || !record.CleanupPending || record.Lifecycle.Provision.FailedStep != StepMaterializeWorkspace {
				t.Fatalf("create failure: status=%s cleanup=%v failed step=%s", record.Status, record.CleanupPending, record.Lifecycle.Provision.FailedStep)
			}
			if record.RuntimeReachable || !record.PendingWorkspaceCleanup() || record.ProcessesStopped() {
				t.Errorf("failure must defer child recovery until removal: reachable=%v pending=%v stopped=%v", record.RuntimeReachable, record.PendingWorkspaceCleanup(), record.ProcessesStopped())
			}
			if !strings.Contains(logs.String(), `"error_code":"file_operation_failed"`) || strings.Contains(logs.String(), "PRIVATE_CANARY") {
				t.Errorf("expected only the safe file operation error code in the log, got %s", logs.String())
			}
			now = *record.Lifecycle.NextAttemptAt
			if err := controller.advance(record.ID); err != nil {
				t.Fatal(err)
			}
			record, err = repository.SessionByID(ctx, record.ID)
			if err != nil || record.Lifecycle.Delete == nil || record.Lifecycle.Delete.Step != StepConfirmDeleted || runtime.deletes != 1 {
				t.Fatalf("automatic cleanup did not persist confirm_deleted: delete=%+v removals=%d err=%v", record.Lifecycle.Delete, runtime.deletes, err)
			}
			if !record.ProcessesStopped() || record.RuntimeReachable {
				t.Errorf("removal must persist stop proof: reachable=%v stopped=%v", record.RuntimeReachable, record.ProcessesStopped())
			}
			if test.legacy {
				// Model the cursor written by the earlier manager release.
				record.RuntimeReachable = true
				record.Lifecycle.RuntimeStoppedAt = nil
				repository.records[record.ID] = record
				if !record.PendingWorkspaceCleanup() {
					t.Error("startup child recovery must wait until the legacy cursor is restored")
				}
			}
			resumeAcceptedClose := test.restart && !test.legacy
			wantRecoveries := 1
			if resumeAcceptedClose {
				recovery.failOnce = true
				if _, err := service.Delete(ctx, record.OwnerID, record.ID, true); !errors.Is(err, ErrOperationPending) {
					t.Fatalf("close with interrupted child recovery: %v", err)
				}
				record, err = repository.SessionByID(ctx, record.ID)
				if err != nil || record.Lifecycle.Delete == nil || record.Lifecycle.Delete.Step != StepConfirmDeleted || record.Lifecycle.Delete.RequestedAt.IsZero() || record.Lifecycle.NextAttemptAt == nil {
					t.Fatalf("close did not leave an accepted cleanup cursor: delete=%+v err=%v", record.Lifecycle.Delete, err)
				}
				now = *record.Lifecycle.NextAttemptAt
				wantRecoveries++
			}
			generation := controller.generation
			if test.restart {
				if err := controller.Close(); err != nil {
					t.Fatal(err)
				}
				generation++
				restarted, err := NewController(ctx, generation, repository, runtime, runtime, planner, fixedImages("image"), DefaultControllerConfig(), logger)
				if err != nil {
					t.Fatal(err)
				}
				restarted.now = service.now
				restarted.SetResourceRecovery(recovery)
				if err := service.SetController(restarted); err != nil {
					t.Fatal(err)
				}
				controller = restarted
			}
			if resumeAcceptedClose {
				_, err = controller.DriveAccepted(ctx, record.ID)
			} else {
				_, err = service.Delete(ctx, record.OwnerID, record.ID, true)
			}
			if err != nil {
				t.Errorf("close failed: %v", err)
			}
			current, err := repository.SessionByID(ctx, record.ID)
			if err != nil || current.Status != StateDeleted || current.CleanupPending || current.NamespaceSlot != nil || current.Lifecycle.OwnerGeneration != generation {
				t.Fatalf("close did not finish: status=%s cleanup=%v cursor=%+v revision=%d generation=%d err=%v", current.Status, current.CleanupPending, current.Lifecycle.Delete, current.Lifecycle.Revision, current.Lifecycle.OwnerGeneration, err)
			}
			if runtime.deletes != 1 || recovery.calls != wantRecoveries || current.Lifecycle.LastDeleteResult == nil || current.Lifecycle.LastDeleteResult.OperationID != record.Lifecycle.Delete.OperationID {
				t.Fatalf("cleanup did not finish the existing operation: deletes=%d recoveries=%d result=%+v", runtime.deletes, recovery.calls, current.Lifecycle.LastDeleteResult)
			}
		})
	}
}
