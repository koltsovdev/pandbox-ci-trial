package session

import (
	"testing"
	"time"
)

// TestExportDowngradeStates leaves one sandbox at each moment of a recovery
// an older release may find after a rollback.
func TestExportDowngradeStates(t *testing.T) {
	handoffDir(t)
	for _, name := range downgradeStates {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHarness(t, readyRecoveryRecord(time.Now().UTC()))
			// The service is up: no step waits, so the saved times are now.
			h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = false, true })
			stage := func(name string) func(Record) bool {
				return func(r Record) bool { return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Stage == name }
			}
			var got Record
			switch name {
			case "stopped-before-start":
				got = h.drive(stage(recoveryStartWorkspace))
				if got.Lifecycle.Recovery.Start != nil || !got.ProcessesStopped() {
					t.Fatalf("not before the start: %+v", got.Lifecycle.Recovery)
				}
			case "started-answer-lost":
				h.runtime.set(func(r *recoveryRuntime) { r.loseAck = true })
				got = h.drive(func(Record) bool { return h.runtime.starts == 1 })
				if got.Lifecycle.Recovery.Start == nil || got.Lifecycle.RuntimeStoppedAt != nil || got.RuntimeIncarnation != "incarnation-0" {
					t.Fatalf("not after a lost start: %+v", got.Lifecycle.Recovery)
				}
			case "new-incarnation-unfinished":
				got = h.drive(stage(recoveryPublishContext))
				if got.RuntimeIncarnation != "incarnation-1" || got.Status != StateFailed || got.IsReadyForWork() {
					t.Fatalf("not after the rebind: status=%s incarnation=%s", got.Status, got.RuntimeIncarnation)
				}
			}
			_ = h.controller.Close()
			var state lifecycleHandoff
			state.Now, state.Document = h.clock, mustDocument(t, got)
			h.runtime.set(func(r *recoveryRuntime) {
				state.Container.Running, state.Container.StartedAt, state.Container.Incarnation = r.running, r.startedAt, r.incarnation
				state.Container.Starts, state.Container.ServiceRunning = r.starts, r.serviceRunning
			})
			writeHandoff(t, name, "newer", state)
		})
	}
}
