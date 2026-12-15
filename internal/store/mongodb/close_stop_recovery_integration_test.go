//go:build integration

package mongodb

import (
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

// closeOnce is the one client request of a sandbox close.
func (s *closeStack) closeOnce() terminal.CloseOperation {
	s.t.Helper()
	op, err := s.tabs.CloseHeadless(s.t.Context(), auth.OwnerID, "sandbox", "close-1")
	if err != nil {
		s.t.Fatalf("close = %+v %v", op, err)
	}
	return op
}

// stopping asserts the close still stops the conversation, neither asking
// nor deleting.
func (s *closeStack) stopping(id, at string) {
	s.t.Helper()
	if op := s.close(id); op.State != terminal.CloseStopping {
		s.t.Fatalf("%s: close %s", at, op.State)
	}
	s.noQuestionOrDeletion(at)
}

// Scenario 1, a pair and a solo conversation: the close saves its stop and
// waits; the cancellation is accepted but the processes keep running across
// a Manager restart (both services built again), and recovery alone (no
// second request) asks the question only after the conversation's terminal
// status is saved.
func TestSandboxCloseStopsALiveConversationAcrossARestart(t *testing.T) {
	for _, c := range []struct {
		name string
		peer bool
	}{{"pair", true}, {"solo", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newCloseStack(t)
			id := s.conversationWith(c.peer)
			s.executions.mu.Lock()
			s.executions.slowCancels = true
			s.executions.mu.Unlock()
			op := s.closeOnce()
			if op.State != terminal.CloseStopping {
				t.Fatalf("first answer %s", op.State)
			}
			s.eventually("stop saved", func() bool { return s.stored(id).StopStatus != "" })
			s.watched = id
			s.restart()
			stopRecovery := s.runCloseRecovery()
			t.Cleanup(stopRecovery) // before the services stop
			// Recovery of the new incarnation really processed the close
			// while the conversation was still open.
			s.awaitUnendedStop()
			s.stopping(op.ID, "processes alive after the restart")
			if stored := s.stored(id); stored.Status.Terminal() || len(s.executions.running()) == 0 {
				t.Fatalf("ended before its processes: %s, running %v", stored.Status, s.executions.running())
			}
			s.executions.endAll()
			s.eventually("terminal saved", func() bool { return s.stored(id).Status == conversation.StatusStopped })
			s.eventually("question saved", func() bool { return s.close(op.ID).State == terminal.CloseQuestion })
			stopRecovery()
			s.noEarly()
		})
	}
}
