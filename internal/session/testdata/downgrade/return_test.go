package session

import (
	"testing"
)

// TestNewerReleaseReadsWhatTheDeployedOneSaved: this release starts on what
// the deployed release saved after a rollback. The deployed release writes
// its whole lifecycle, which has no recovery: each sandbox continues from
// the facts that remain.
func TestNewerReleaseReadsWhatTheDeployedOneSaved(t *testing.T) {
	handoffDir(t)
	for _, name := range downgradeStates {
		t.Run(name, func(t *testing.T) {
			state := readHandoff(t, name, "deployed")
			record := documentRecord(t, state.Document)
			if state.Committed && record.Lifecycle.Recovery != nil {
				t.Fatalf("a lifecycle the deployed release wrote kept its recovery: %+v", record.Lifecycle.Recovery)
			}
			h := newRecoveryHarness(t, record)
			h.clock = state.Now
			h.runtime.set(func(r *recoveryRuntime) {
				r.running, r.startedAt, r.incarnation = state.Container.Running, state.Container.StartedAt, state.Container.Incarnation
				r.starts, r.serviceRunning = state.Container.Starts, state.Container.ServiceRunning
			})
			h.start(record.Lifecycle.OwnerGeneration + 1)
			starts := state.Container.Starts
			// The Manager start notifies every session; a failed one is then
			// observed every minute.
			var got Record
			for range 40 {
				got = h.record()
				if recovered(got) {
					break
				}
				if next := got.Lifecycle.NextAttemptAt; next != nil && next.After(h.clock) {
					h.clock = *next
				}
				_ = h.controller.advance(recoverySession)
			}
			got = h.record()
			t.Logf("%s: status=%s failure=%q recovery=%+v starts=%d", name, got.Status, got.Failure, got.PublicRecovery(), h.runtime.starts)
			switch name {
			case "stopped-before-start":
				// The deployed release saw the stopped container and recorded
				// its stop: recovery runs again from the start.
				if !recovered(got) || h.runtime.starts != starts+1 {
					t.Fatalf("did not recover: %+v", got.Lifecycle.Recovery)
				}
			case "started-answer-lost":
				// The deployed release cannot see that the start was ours: its
				// runtime changed in place. Recovery stops and says so; the
				// running container is left alone.
				if got.PublicRecovery() == nil || got.PublicRecovery().ReasonCode != RecoveryRestartedInPlace || got.IsReadyForWork() || h.runtime.starts != starts {
					t.Fatalf("restarted in place: %+v starts=%d", got.Lifecycle.Recovery, h.runtime.starts)
				}
			case "new-incarnation-unfinished":
				// The recovery record is gone, its failure text says it
				// recovers and no stop proof is left: nothing says which start
				// ran. Recovery stops and says why; nothing is started.
				if got.PublicRecovery() == nil || got.PublicRecovery().ReasonCode != RecoveryInterrupted || !got.RecoveryRequired() || got.IsReadyForWork() || h.runtime.starts != starts || got.Lifecycle.NextAttemptAt != nil {
					t.Fatalf("after an unfinished rebind: status=%s failure=%q recovery=%+v next=%v", got.Status, got.Failure, got.Lifecycle.Recovery, got.Lifecycle.NextAttemptAt)
				}
			}
			if h.runtime.stops != 0 {
				t.Fatalf("the return stopped the workspace %d times", h.runtime.stops)
			}
		})
	}
}
