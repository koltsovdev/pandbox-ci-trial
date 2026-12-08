//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeadlineUsesRemainingBudgetAndCapsBackwardClock(t *testing.T) {
	accepted := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	deadline := accepted.Add(time.Hour)
	for _, tc := range []struct {
		name      string
		now       time.Time
		remaining time.Duration
	}{
		{"forward", accepted.Add(59 * time.Minute), time.Minute},
		{"backward", accepted.Add(-time.Hour), time.Hour},
		{"expired", deadline.Add(time.Second), -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now()
			ctx, cancel := executionDeadlineContext(t.Context(), deadline, accepted, tc.now)
			defer cancel()
			due, _ := ctx.Deadline()
			remaining := due.Sub(before)
			if remaining < tc.remaining || remaining > tc.remaining+100*time.Millisecond {
				t.Fatal("fresh budget", remaining)
			}
			if tc.remaining < 0 && ctx.Err() == nil {
				t.Fatal("expired budget live")
			}
		})
	}
}
func TestDeadlineExpiredBeforeLaunchHasDurableFailureReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	result, err := expiredBeforeLaunch(Config{ResourceID: "expired", RuntimeIncarnation: "incarnation", Mode: ModeExecution, StatePath: path, DeadlineAt: time.Now().Add(-time.Second)})
	if err != nil || result.ExitCode != 124 {
		t.Fatal(result, err)
	}
	var state State
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if !state.RootExited || state.PayloadPID != 0 || state.Reason != "deadline_exceeded" || state.Status != "ended" || !state.OutputBarrier {
		t.Fatal("invalid prelaunch boundary", state)
	}
}

func TestFailedRootReceiptPreservesDeadlineStopCause(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	ended := time.Now().UTC()
	state := State{Status: "running", RootExited: true, ExitCode: intPointer(0), RootEndedAt: &ended, Reason: "payload_exited"}
	group := &rootResultTestGroup{}
	err := persistRootResult(ctx, Config{Mode: ModeExecution, StatePath: filepath.Join(blocked, "state.json"), DeadlineAt: ended}, group, &state)
	if err == nil || group.kills != 1 || state.OperationReason != "deadline_exceeded" || state.StopRequestedAt == nil || *state.ExitCode != 0 || state.Reason != "payload_exited" {
		t.Fatal("receipt failure lost stop authority or root evidence", state, err)
	}
}
func TestSupervisorDeadlineWhileRuntimeReaderIsAbsent(t *testing.T) {
	requireWritableCgroup(t)
	path := filepath.Join(t.TempDir(), "deadline.json")
	deadline := time.Now().Add(500 * time.Millisecond)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	process := startHelper(t, ModeExecution, path, []string{"/bin/sh", "-c", "trap '' TERM; while :; do printf 'blocked output'; done"}, helperOptions{Deadline: deadline, Stdout: writer})
	defer process.Kill()
	waitState(t, path, "running")
	state := deadlineReceipt(t, path)
	if state.DeadlineAt == nil || !state.DeadlineAt.Equal(deadline) {
		t.Fatal("deadline missing in trusted receipt")
	}
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		state = deadlineReceipt(t, path)
		if state.RootExited {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !state.RootExited || state.Reason != "deadline_exceeded" {
		t.Fatal("blocked output prevented trusted deadline receipt", state)
	}
	reader.Close()
	writer.Close()
	waitProcess(t, process)
	waitState(t, path, "ended")
	ended := deadlineReceipt(t, path)
	if !ended.RootExited || ended.Reason != "deadline_exceeded" || ended.ExitCode == nil || *ended.ExitCode == 0 {
		t.Fatal("deadline became success", ended)
	}
}
func TestSupervisorRunDeadlineDisarmedForNormallyRetainedServer(t *testing.T) {
	requireWritableCgroup(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "retained.json")
	marker := filepath.Join(directory, "child.pid")
	deadline := time.Now().Add(700 * time.Millisecond)
	process := startHelper(t, ModeExecution, path, []string{"/bin/sh", "-c", "sleep 30 & echo $! > " + shellQuote(marker)}, helperOptions{Deadline: deadline})
	defer process.Kill()
	waitState(t, path, "retained")
	retained := deadlineReceipt(t, path)
	pid := waitPIDFile(t, marker)
	if !retained.RootExited || *retained.ExitCode != 0 {
		t.Fatal(retained)
	}
	<-time.After(time.Until(deadline) + 100*time.Millisecond)
	if !processExists(pid) {
		t.Fatal("run deadline killed a legitimate retained server")
	}
	// A new foreground turn can complete while the first resource remains owned.
	next := startHelper(t, ModeExecution, filepath.Join(directory, "next.json"), []string{"true"})
	waitProcess(t, next)
	process.Signal(os.Interrupt)
	waitProcess(t, process)
	if processExists(pid) {
		t.Fatal("retained resource cleanup incomplete")
	}
	_ = context.Background()
}

func deadlineReceipt(t *testing.T, path string) State {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s State
	if err = json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRootResultAndDeadlineRaceKeepsTheObservedBoundary(t *testing.T) {
	due := time.Now().Add(-time.Second)
	for _, early := range []bool{true, false} {
		for index := 0; index < 20; index++ {
			run, cancel := context.WithDeadline(t.Context(), due)
			result := make(chan error, 1)
			result <- nil
			var completion atomic.Pointer[rootCompletion]
			observed := due.Add(time.Millisecond)
			if early {
				observed = due.Add(-time.Millisecond)
			}
			completion.Store(&rootCompletion{at: observed})
			reason, _ := observeRootBoundary(t.Context(), run, Config{DeadlineAt: due}, result, &completion)
			cancel()
			if early && reason != "" || !early && reason != "deadline_exceeded" {
				t.Fatalf("root/deadline race changed result: early=%t reason=%s", early, reason)
			}
		}
	}
}
