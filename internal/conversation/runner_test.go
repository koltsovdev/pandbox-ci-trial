package conversation

import (
	"context"
	"testing"
)

// A command that ends the runner (a saved stop, or housekeeping that saves
// the terminal status) answers before done closes. A caller that reaches its
// wait only after both happened must still get that answer, not ErrStopped.
func TestCallReturnsTheAnswerOfACommandThatEndedTheRunner(t *testing.T) {
	const attempts = 200 // a random choice between ready cases fails at least once
	for i := 0; i < attempts; i++ {
		r := &runner{done: make(chan struct{})}
		result := make(chan error, 1)
		result <- nil
		close(r.done)
		if err := r.await(context.Background(), result); err != nil {
			t.Fatalf("attempt %d: completed command answered %v", i, err)
		}
	}
}

func TestCallReportsStoppedWhenTheRunnerEndedWithoutRunningTheCommand(t *testing.T) {
	r := &runner{done: make(chan struct{})}
	close(r.done)
	if err := r.await(context.Background(), make(chan error, 1)); err != ErrStopped {
		t.Fatalf("unanswered command = %v, want ErrStopped", err)
	}
}
