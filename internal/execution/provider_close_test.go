package execution

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// A close request can still be rejected (sandbox_busy, workspace_not_clean)
// until it is committed past inspection; only then does it end a durable wait.
func TestProviderWaitSurvivesARejectedClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		service, sessions := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("rejected-close"))
		if err != nil {
			t.Fatal(err)
		}
		waiting := providerRecord(t, service, original.ID, StateRetryWaiting)
		time.Sleep(time.Until(*waiting.Provider.NextAttemptAt))
		closing := map[string]func(*session.Record){
			"accepted": func(r *session.Record) {
				r.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "close", RequestedAt: time.Now()}
			},
			"admission_closed": func(r *session.Record) {
				r.Lifecycle.PendingDelete = nil
				r.Status = session.StateCheckingClose
				r.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "close", Step: session.StepCloseAdmission}
			},
			"inspecting": func(r *session.Record) { r.Lifecycle.Delete.Step = session.StepInspectClose },
			"rejected":   func(r *session.Record) { r.Lifecycle.Delete.Step = session.StepReopenAdmission },
		}
		for _, step := range []string{"accepted", "admission_closed", "inspecting", "rejected"} {
			sessions.mu.Lock()
			closing[step](&sessions.record)
			sessions.mu.Unlock()
			if err = service.Reconcile(t.Context()); err != nil {
				t.Fatal(step, err)
			}
			still, _ := service.Get(t.Context(), "owner", original.ID)
			if still.Status != StateRetryWaiting || runtime.starts.Load() != 1 {
				t.Fatalf("%s close ended the wait: status=%s reason=%s", step, still.Status, still.Reason)
			}
		}
		sessions.mu.Lock()
		sessions.record.Status = session.StateReady
		sessions.record.Lifecycle.Delete = nil
		sessions.mu.Unlock()
		if err = service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		done := providerRecord(t, service, original.ID, StateSucceeded)
		if done.Provider.Attempt != 1 || runtime.starts.Load() != 2 {
			t.Fatal("reopened sandbox did not continue the wait", done.Provider, runtime.starts.Load())
		}
	})
}

func TestProviderWaitEndsOnceTheCloseIsCommitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := newCapacityRuntime(1)
		service, sessions := checkpointService(t, runtime, checkpointRecords(), 1)
		defer service.Shutdown(context.Background())
		original, err := service.Create(t.Context(), capacityRequest("committed-close"))
		if err != nil {
			t.Fatal(err)
		}
		providerRecord(t, service, original.ID, StateRetryWaiting)
		sessions.mu.Lock()
		sessions.record.Status = session.StateDeleting
		sessions.record.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "close", Step: session.StepDeleteResources}
		sessions.mu.Unlock()
		if err = service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		done := providerRecord(t, service, original.ID, StateCanceled)
		if done.Reason != "session_closed" || done.Provider.NextAttemptAt != nil || runtime.starts.Load() != 1 {
			t.Fatal(done.Reason, done.Provider, runtime.starts.Load())
		}
	})
}
