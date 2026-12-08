package terminal

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// A sandbox close stops the sandbox's open conversation first.

// headlessFixture is a headless sandbox whose close the tests drive, with
// the conversation engine fake it stops.
func headlessFixture(t *testing.T) (*Service, *policyPreferences, *policyRepository, *closeConversations) {
	t.Helper()
	service, _, preferences, repository := policyFixture(t)
	runtime := service.runtime.(*terminalAgentRuntime)
	sessions, err := session.NewService(&terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", Status: session.StateDeleted, LaunchMode: session.LaunchHeadless}}, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service.sessions = sessions
	return service, preferences, repository, service.closeConversations.(*closeConversations)
}

func closeHeadless(t *testing.T, service *Service, key string) CloseOperation {
	t.Helper()
	op, err := service.CloseHeadless(t.Context(), "owner", "session", key)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// noneBefore fails when a state the close must not reach before its
// conversation ended was saved.
func noneBefore(t *testing.T, repository *policyRepository) {
	t.Helper()
	for _, state := range repository.savedStates() {
		if state != CloseStopping {
			t.Fatalf("saved %s before the conversation ended: %v", state, repository.savedStates())
		}
	}
}

// Scenarios 1 and 2: with a conversation (a pair or a solo one) the close
// is saved stopping first, asks its stop, and waits; once its end is
// confirmed the close is closing and goes on: the question, or the
// automatic delete of the last tab's preference.
func TestHeadlessCloseStopsTheConversationFirst(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "question", true: "automatic delete"}[automatic], func(t *testing.T) {
			service, preferences, repository, conversations := headlessFixture(t)
			preferences.enabled = automatic
			conversations.add("owner", "session", "pair-1")
			op := closeHeadless(t, service, "close-1")
			if op.State != CloseStopping || op.Question != "" {
				t.Fatalf("with an open conversation = %+v", op)
			}
			if calls := conversations.calls(); !slices.Equal(calls, []string{"lookup", "stop pair-1"}) {
				t.Fatalf("calls = %v", calls)
			}
			// Recovery passes while it runs: the stop is asked again, nothing goes on.
			service.recoverCloseOperations(t.Context())
			service.recoverCloseOperations(t.Context())
			noneBefore(t, repository)
			conversations.end("pair-1")
			service.recoverCloseOperations(t.Context())
			got, _ := repository.LoadTabClose(t.Context(), op.ID)
			want := CloseQuestion
			if automatic {
				want = CloseDeleted
			}
			if got.State != want {
				t.Fatalf("after the end = %+v, want %s", got, want)
			}
			states := repository.savedStates()
			if states[0] != CloseStopping || !slices.Contains(states, CloseClosing) {
				t.Fatalf("saved %v", states)
			}
		})
	}
}

// Scenario 8: without an open conversation the same call goes on at once,
// after its first save stopping.
func TestHeadlessCloseWithoutAConversationGoesOn(t *testing.T) {
	service, _, repository, conversations := headlessFixture(t)
	op := closeHeadless(t, service, "close-1")
	if op.State != CloseQuestion {
		t.Fatalf("close = %+v", op)
	}
	if states := repository.savedStates(); !slices.Equal(states[:2], []CloseState{CloseStopping, CloseClosing}) {
		t.Fatalf("saved %v", states)
	}
	if calls := conversations.calls(); !slices.Equal(calls, []string{"lookup"}) {
		t.Fatalf("calls = %v", calls)
	}
}

// Scenario 3: a failed first save is no close (the request fails, the
// client repeats it); a lost acknowledgement of it, a failed lookup and a
// failed or unknown stop leave the same close stopping, and the repeated
// request with its key asks the same stop again.
func TestHeadlessCloseRetriesKeepOneCloseAndOneStop(t *testing.T) {
	service, _, repository, conversations := headlessFixture(t)
	conversations.add("owner", "session", "solo-1")
	repository.failSaves = 1
	if _, err := service.CloseHeadless(t.Context(), "owner", "session", "close-1"); err == nil {
		t.Fatal("a close whose first save failed was accepted")
	}
	if len(repository.operations) != 0 || len(conversations.calls()) != 0 {
		t.Fatalf("a failed save looked up or stopped: %v %v", repository.operations, conversations.calls())
	}
	repository.lostSaves = 1
	if _, err := service.CloseHeadless(t.Context(), "owner", "session", "close-1"); err == nil {
		t.Fatal("a lost acknowledgement was confirmed")
	}
	conversations.failLookups, conversations.failStops = 1, 1
	for range 3 {
		if op := closeHeadless(t, service, "close-1"); op.State != CloseStopping {
			t.Fatalf("retry = %+v", op)
		}
	}
	if len(repository.operations) != 1 {
		t.Fatalf("closes = %d", len(repository.operations))
	}
	conversations.end("solo-1")
	if op := closeHeadless(t, service, "close-1"); op.State != CloseQuestion {
		t.Fatalf("after the end = %+v", op)
	}
	noDuplicateConversation(t, conversations, "solo-1")
}

func noDuplicateConversation(t *testing.T, conversations *closeConversations, id string) {
	t.Helper()
	for _, call := range conversations.calls() {
		if call != "lookup" && call != "stop "+id {
			t.Fatalf("stopped another conversation: %v", conversations.calls())
		}
	}
}

// Scenario 4: recovery alone goes on from each boundary (the first save
// with its acknowledgement lost, a failed stop, the end), with no second
// request.
func TestHeadlessCloseRecoveryContinuesFromEachBoundary(t *testing.T) {
	service, _, repository, conversations := headlessFixture(t)
	conversations.add("owner", "session", "pair-1")
	repository.lostSaves = 1
	conversations.failLookups = 1
	_, _ = service.CloseHeadless(t.Context(), "owner", "session", "close-1") // the Manager stops here
	if states := repository.savedStates(); !slices.Equal(states, []CloseState{CloseStopping}) || len(conversations.calls()) != 0 {
		t.Fatalf("first save %v, calls %v", states, conversations.calls())
	}
	service.recoverCloseOperations(t.Context()) // the lookup fails
	conversations.failStops = 1
	service.recoverCloseOperations(t.Context()) // the stop fails
	service.recoverCloseOperations(t.Context()) // the stop is saved
	noneBefore(t, repository)
	conversations.end("pair-1")
	service.recoverCloseOperations(t.Context())
	ops, _ := repository.PendingTabCloses(t.Context(), CloseFilter{Fencing: true})
	if len(ops) != 1 || ops[0].State != CloseQuestion {
		t.Fatalf("after recovery = %+v", ops)
	}
	if calls := conversations.calls(); !slices.Equal(calls, []string{"lookup", "lookup", "stop pair-1", "lookup", "stop pair-1", "lookup"}) {
		t.Fatalf("calls = %v", calls)
	}
}

// Scenario 7: a stop that never completes keeps the close stopping and
// visible; it never deletes under a live process. Without the conversation
// engine a close stays stopping too, and never goes on as if none ran.
func TestHeadlessCloseWaitsForAStopThatDoesNotComplete(t *testing.T) {
	t.Run("stop never completes", func(t *testing.T) {
		service, preferences, repository, conversations := headlessFixture(t)
		preferences.enabled = true
		conversations.add("owner", "session", "pair-1")
		closeHeadless(t, service, "close-1")
		for range 20 {
			service.recoverCloseOperations(t.Context())
		}
		noneBefore(t, repository)
		if ops, _ := repository.PendingTabCloses(t.Context(), CloseFilter{}); len(ops) != 1 || ops[0].State != CloseStopping {
			t.Fatalf("pending = %+v", ops)
		}
	})
	t.Run("no conversation engine", func(t *testing.T) {
		service, preferences, repository, _ := headlessFixture(t)
		preferences.enabled = true
		service.closeConversations = nil
		if op := closeHeadless(t, service, "close-1"); op.State != CloseStopping {
			t.Fatalf("close = %+v", op)
		}
		service.recoverCloseOperations(t.Context())
		noneBefore(t, repository)
	})
}

// A sandbox close saved closing before its conversation is
// checked first, and the close is moved to stopping (saved) while one is
// open. A deleting one keeps going: its delete may have started.
func TestHeadlessCloseSavedBeforeStoppingChecksTheConversation(t *testing.T) {
	service, _, repository, conversations := headlessFixture(t)
	conversations.add("owner", "session", "pair-1")
	old := CloseOperation{ID: closeOperationID("owner", "session:close-1"), OwnerID: "owner", SessionID: "session", Key: "close-1", State: CloseClosing, Last: true}
	repository.operations[old.ID] = old
	service.recoverCloseOperations(t.Context())
	if got := repository.operations[old.ID]; got.State != CloseStopping {
		t.Fatalf("an old closing = %+v", got)
	}
	conversations.end("pair-1")
	service.recoverCloseOperations(t.Context())
	if got := repository.operations[old.ID]; got.State != CloseQuestion {
		t.Fatalf("after the end = %+v", got)
	}

	deleting := CloseOperation{ID: closeOperationID("owner", "session:close-2"), OwnerID: "owner", SessionID: "session", Key: "close-2", State: CloseDeleting, Answer: AnswerDelete}
	repository.operations[deleting.ID] = deleting
	conversations.add("owner", "session", "pair-2")
	service.recoverCloseOperations(t.Context())
	if got := repository.operations[deleting.ID]; got.State != CloseDeleted {
		t.Fatalf("an old deleting = %+v", got)
	}
}

// An answer to a close that is still stopping is a conflict.
func TestAnswerToAStoppingCloseConflicts(t *testing.T) {
	service, _, _, conversations := headlessFixture(t)
	conversations.add("owner", "session", "pair-1")
	op := closeHeadless(t, service, "close-1")
	if _, err := service.AnswerClose(t.Context(), "owner", "session", op.ID, "delete"); err == nil {
		t.Fatal("a stopping close took an answer")
	}
}

// Scenario 6 (the terminal side): a close of the sandbox in stopping,
// closing, question, deleting or deleted fences new conversations, by any
// of its keys, and holds nothing then; kept, closed and failed lift the
// fence.
func TestCloseFencesNewConversations(t *testing.T) {
	for _, c := range []struct {
		states []CloseState
		fenced bool
	}{
		{[]CloseState{CloseStopping}, true}, {[]CloseState{CloseClosing}, true}, {[]CloseState{CloseQuestion}, true}, {[]CloseState{CloseDeleting}, true},
		{[]CloseState{CloseDeleted}, true},
		{[]CloseState{CloseKept}, false}, {[]CloseState{CloseClosed}, false}, {[]CloseState{CloseFailed}, false}, {nil, false},
		// A second close key with its own state: the question still fences.
		{[]CloseState{CloseKept, CloseQuestion}, true},
	} {
		t.Run(fmt.Sprint(c.states), func(t *testing.T) {
			service, _, repository, _ := headlessFixture(t)
			for index, state := range c.states {
				id := closeOperationID("owner", fmt.Sprintf("session:close-%d", index))
				repository.operations[id] = CloseOperation{ID: id, OwnerID: "owner", SessionID: "session", State: state}
			}
			other := closeOperationID("owner", "other:close")
			repository.operations[other] = CloseOperation{ID: other, OwnerID: "owner", SessionID: "other", State: CloseStopping}
			release, closing, err := service.HoldSessionForConversation(t.Context(), "owner", "session")
			if err != nil || closing != c.fenced || (release == nil) != c.fenced {
				t.Fatalf("closing = %v %v (release %v), want %v", closing, err, release != nil, c.fenced)
			}
			if release != nil {
				release()
			}
			// A refused claim left the gate free.
			bounded, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			again, err := service.acquireWorkspaceOperation(bounded, "owner", "session")
			if err != nil {
				t.Fatal(err)
			}
			again()
		})
	}
}

// Scenario 6 (both orders): a close is not accepted while a conversation's
// claim holds the sandbox; once released, the close finds and stops the
// conversation that claim stored.
func TestCloseWaitsForAConversationClaimOfTheSandbox(t *testing.T) {
	service, _, repository, conversations := headlessFixture(t)
	release, closing, err := service.HoldSessionForConversation(t.Context(), "owner", "session")
	if err != nil || closing {
		t.Fatalf("hold = %v %v", closing, err)
	}
	type closed struct {
		op  CloseOperation
		err error
	}
	done := make(chan closed, 1)
	go func() {
		op, err := service.CloseHeadless(t.Context(), "owner", "session", "close-1")
		done <- closed{op, err}
	}()
	waitForGateWaiter(t, service, "owner", "session")
	select {
	case got := <-done:
		t.Fatalf("a close was accepted during the claim: %+v %v", got.op, got.err)
	default:
	}
	if ops, _ := repository.PendingTabCloses(t.Context(), CloseFilter{Fencing: true}); len(ops) != 0 {
		t.Fatalf("a close was saved during the claim: %+v", ops)
	}
	conversations.add("owner", "session", "pair-1") // the claim's insert
	release()
	select {
	case got := <-done:
		if got.err != nil || got.op.State != CloseStopping {
			t.Fatalf("close after the claim = %+v %v", got.op, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the close did not go on after the claim's release")
	}
	if _, closing, err := service.HoldSessionForConversation(t.Context(), "owner", "session"); err != nil || !closing {
		t.Fatalf("a claim after the close = %v %v", closing, err)
	}
}

// waitForGateWaiter returns once a second operation waits at the sandbox's
// workspace gate, held by the test.
func waitForGateWaiter(t *testing.T, service *Service, ownerID, sessionID string) {
	t.Helper()
	key := "workspace\x00" + ownerID + "\x00" + sessionID
	deadline := time.Now().Add(5 * time.Second)
	for {
		service.openGateMu.Lock()
		gate := service.openGates[key]
		waiting := gate != nil && gate.refs >= 2
		service.openGateMu.Unlock()
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no close reached the held gate")
		}
		time.Sleep(time.Millisecond)
	}
}
