//go:build e2e

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type deleteOverlapPair struct {
	victim, healthy session.Record
	healthyBefore   appRuntime.Sandbox
}

func TestSandboxDeleteFaultCollectorOverlap(t *testing.T) {
	f := setupDeleteOverlap(t)
	pair := f.readyPair(t)
	failed := f.refuseRemove(t, pair.victim)
	f.overlapLostACK(t, pair)
	f.assertRecovery(t, pair.victim, failed)
}

func (f *deleteOverlapFixture) readyPair(t *testing.T) deleteOverlapPair {
	t.Helper()
	victim := createReadyRuntimeLossSession(t, f.ctx, f.sessions, "delete-overlap-victim")
	healthy := createReadyRuntimeLossSession(t, f.ctx, f.sessions, "delete-overlap-neighbor")
	before, err := f.runtime.Inspect(f.ctx, healthy.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.collector.Collect(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.recorder.Snapshot().RuntimeIncarnations != 2 {
		t.Fatal("both owned runtimes must be sampled before the fault")
	}
	f.fault.target.Store(victim.ContainerID)
	return deleteOverlapPair{victim: victim, healthy: healthy, healthyBefore: before}
}

func (f *deleteOverlapFixture) refuseRemove(t *testing.T, victim session.Record) map[string]any {
	t.Helper()
	f.fault.phase.Store(1)
	// Delete waits up to five seconds for completion. Observe the first failure
	// concurrently: waiting for Delete first would inject several refusals and
	// enter the production one-minute cleanup backoff before releasing the fault.
	deleteCtx, cancel := context.WithCancel(f.ctx)
	f.deleteDone = make(chan error, 1)
	go func() {
		_, err := f.sessions.Delete(deleteCtx, "owner", victim.ID, true)
		f.deleteDone <- err
	}()
	t.Cleanup(cancel)
	failed := f.logs.wait(t, func(event map[string]any) bool {
		return event["_event"] == "sandbox_operation" && event["_sandbox_id"] == victim.ID && event["_failure_operation"] == "docker_container_remove"
	})
	pending, err := f.sessions.Get(f.ctx, "owner", victim.ID)
	if err != nil || pending.Status != session.StateDeleting || pending.OperationID != failed["_operation_id"] || pending.DeletionError != "container_remove_failed" {
		t.Fatalf("refused removal lost its durable obligation: %+v %v", pending, err)
	}
	if failed["_docker_http_status"] != float64(503) || failed["_retry_scheduled"] != true {
		t.Fatalf("remove refusal lost diagnostics: %+v", failed)
	}
	return failed
}

func (f *deleteOverlapFixture) overlapLostACK(t *testing.T, pair deleteOverlapPair) {
	t.Helper()
	if got := f.fault.deletes.Load(); got != 1 {
		t.Fatalf("fault release must follow the first refusal: DELETE requests=%d", got)
	}
	f.fault.phase.Store(2)
	wait, stop := context.WithTimeout(f.ctx, 15*time.Second)
	defer stop()
	select {
	case <-f.fault.applied:
	case <-wait.Done():
		current, err := f.sessions.Get(f.ctx, "owner", pair.victim.ID)
		t.Fatalf("real removal missed ACK boundary: wait=%v read=%v deletes=%d retry=%+v next=%v", wait.Err(), err, f.fault.deletes.Load(), current.Lifecycle.Retry, current.Lifecycle.NextAttemptAt)
	}
	f.assertHealthyDuringUncertainACK(t, pair.healthy, pair.healthyBefore)
	f.fault.releaseACK()
	f.waitDeletedByReadback(t, pair.victim)
	select {
	case err := <-f.deleteDone:
		if err != nil && !errors.Is(err, session.ErrOperationPending) {
			t.Fatal("accepted deletion failed", err)
		}
	case <-wait.Done():
		t.Fatal("accepted deletion caller did not return", wait.Err())
	}
}

func (f *deleteOverlapFixture) assertRecovery(t *testing.T, victim session.Record, failed map[string]any) {
	t.Helper()
	recovered := f.logs.wait(t, func(event map[string]any) bool {
		return event["_event"] == "sandbox_operation" && event["_sandbox_id"] == victim.ID && event["_outcome"] == "recovered"
	})
	if recovered["_operation_id"] != failed["_operation_id"] {
		t.Fatal("failure and recovery lost operation correlation")
	}
	encoded, _ := json.Marshal([]map[string]any{failed, recovered})
	if bytes.Contains(encoded, []byte("PRIVATE_DELETE_CANARY")) {
		t.Fatal("Docker response leaked into GELF")
	}
	if f.fault.deletes.Load() != 2 {
		t.Fatalf("lost ACK replayed removal: DELETE requests=%d", f.fault.deletes.Load())
	}
	t.Log("PANDBOX_DELETE_COLLECTOR_OVERLAP_PASS refused_remove=correlated real_remove=applied ack=lost readback=confirmed neighbor=preserved collector=concurrent")
}

func (f *deleteOverlapFixture) assertHealthyDuringUncertainACK(t *testing.T, healthy session.Record, before appRuntime.Sandbox) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	started := time.Now()
	if err := f.collector.Collect(ctx); err != nil {
		t.Fatal("concurrent collector failed", err)
	}
	if f.recorder.Snapshot().RuntimeIncarnations != 1 {
		t.Fatal("collector did not retain the healthy neighbor while ACK was withheld")
	}
	after, err := f.runtime.Inspect(ctx, healthy.ContainerID)
	if err != nil || !after.Running || after.ContainerID != before.ContainerID || after.SessionID != before.SessionID || after.ImageID != before.ImageID || after.OperationID != before.OperationID || after.SpecFingerprint != before.SpecFingerprint {
		t.Fatalf("neighbor identity changed: %+v %v", after, err)
	}
	result, err := appRuntime.RunManaged(ctx, f.runtime, healthy.RuntimeIdentity(), appRuntime.RunRequest{Argv: []string{"/usr/bin/id", "-u"}, WorkingDir: "/workspace/repo", Timeout: 3 * time.Second})
	if err != nil || result.ExitCode != 0 || strings.TrimSpace(string(result.Stdout)) != "1000" {
		t.Fatalf("healthy neighbor became unusable: %+v %v", result, err)
	}
	t.Logf("PANDBOX_DELETE_COLLECTOR_OVERLAP phase=ack_withheld collector_and_neighbor_ms=%d budget_ms=5000", time.Since(started).Milliseconds())
}

func (f *deleteOverlapFixture) waitDeletedByReadback(t *testing.T, victim session.Record) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		current, err := f.sessions.Get(f.ctx, "owner", victim.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == session.StateDeleted {
			if _, err := f.runtime.Inspect(f.ctx, victim.ContainerID); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
				t.Fatal("delete publication preceded physical absence", err)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("lost remove ACK was not recovered by authoritative readback")
}
