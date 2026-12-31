package mattermost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type roomCloseFixture struct {
	initial, loaded terminal.CloseOperation
	pending         []terminal.CloseOperation
	loadStates      []terminal.CloseState
	answerError     error
	filter          terminal.CloseFilter
	starts          int
	loads           atomic.Int32
	answer          string
	started         chan struct{}
}

func (f *roomCloseFixture) PendingTabCloses(_ context.Context, filter terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	f.filter = filter
	return f.pending, nil
}

func (f *roomCloseFixture) CloseHeadlessAuthorized(ctx context.Context, owner, session, key string, authorize func(context.Context) error) (terminal.CloseOperation, error) {
	if err := authorize(ctx); err != nil {
		return terminal.CloseOperation{}, err
	}
	return f.CloseHeadless(ctx, owner, session, key)
}

func (f *roomCloseFixture) CloseHeadless(_ context.Context, owner, session, key string) (terminal.CloseOperation, error) {
	f.starts++
	if owner != f.initial.OwnerID || session != f.initial.SessionID || key == "" {
		return terminal.CloseOperation{}, fmt.Errorf("unexpected close request: %q %q %q", owner, session, key)
	}
	if f.started != nil {
		close(f.started)
	}
	return f.initial, nil
}

func (f *roomCloseFixture) LoadTabClose(_ context.Context, id string) (terminal.CloseOperation, error) {
	load := int(f.loads.Add(1))
	if id != f.loaded.ID {
		return terminal.CloseOperation{}, fmt.Errorf("unexpected load: %q", id)
	}
	result := f.loaded
	if load <= len(f.loadStates) {
		result.State = f.loadStates[load-1]
	}
	return result, nil
}

func (f *roomCloseFixture) AnswerClose(_ context.Context, owner, session, id, answer string) (terminal.CloseOperation, error) {
	if owner != f.initial.OwnerID || session != f.initial.SessionID || id != f.initial.ID {
		return terminal.CloseOperation{}, fmt.Errorf("unexpected close answer: %q %q %q", owner, session, id)
	}
	f.answer = answer
	if f.answerError != nil {
		return terminal.CloseOperation{}, f.answerError
	}
	result := f.initial
	switch terminal.CloseAnswer(answer) {
	case terminal.AnswerKeep:
		result.State = terminal.CloseKept
	case terminal.AnswerDelete, terminal.AnswerDeleteAndRemember:
		result.State = terminal.CloseDeleted
	default:
		return terminal.CloseOperation{}, fmt.Errorf("unexpected answer %q", answer)
	}
	return result, nil
}

func installRoomCloseFixture(w *worker) *roomCloseFixture {
	close := &roomCloseFixture{initial: terminal.CloseOperation{
		ID: "close-id", OwnerID: "owner", SessionID: "sandbox", State: terminal.CloseQuestion,
		Answers: []terminal.CloseAnswer{terminal.AnswerKeep, terminal.AnswerDelete},
	}}
	w.service.deps.Closer, w.service.deps.CloseOps = close, close
	return close
}

func TestMattermostDestructiveControlsRequireFreshMembership(t *testing.T) {
	for _, label := range []string{"Next", "Private profile", "Create 1", "Delete Sandbox"} {
		t.Run(label, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, label == "Delete Sandbox")
			close := installRoomCloseFixture(w)
			if label == "Delete Sandbox" {
				postRoomCommand(w, r, "close", "", "close")
			} else {
				f.seedRecent(t)
				openRoomWizard(t, w, r)
				if label == "Private profile" {
					pressRoomButton(t, w, r, "Next")
				}
			}
			priorReads, priorCloses := f.reads, close.starts
			f.ownerMember.Store(false)
			pressRoomButton(t, w, r, label)
			if f.reads != priorReads || len(f.creates) != 0 || close.starts != priorCloses || close.answer != "" || r.interaction != nil {
				t.Fatalf("room work after membership loss: reads=%d creates=%d closes=%d answer=%q", f.reads, len(f.creates), close.starts, close.answer)
			}
		})
	}
	for _, command := range []string{"cancel", "close"} {
		t.Run(command, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			close := installRoomCloseFixture(w)
			f.operation = func(conversation.OperationRequestInput) (conversation.Operation, error) {
				t.Error("cancel was attempted after membership loss")
				return conversation.Operation{}, nil
			}
			f.ownerMember.Store(false)
			postRoomCommand(w, r, "unauthorized", "", command)
			if f.reads != 0 || close.starts != 0 || len(f.messages()) != 0 {
				t.Fatalf("room work after membership loss: reads=%d closes=%d", f.reads, close.starts)
			}
		})
	}
}

func TestMattermostCloseUsesTheSavedOperationAndPreservesOwnerChoice(t *testing.T) {
	for _, tc := range []struct {
		label   string
		answer  terminal.CloseAnswer
		resumed bool
		outcome string
	}{
		{"Keep Sandbox", terminal.AnswerKeep, false, "Sandbox retained. The pair ended; its conversation stays stopped."},
		{"Delete Sandbox", terminal.AnswerDelete, true, "Sandbox closed. The pair ended."},
		{"Delete and remember", terminal.AnswerDeleteAndRemember, false, "Sandbox closed. The pair ended."},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			close := installRoomCloseFixture(w)
			var invalidations [][2]string
			w.service.deps.ConversationChanged = func(owner, sandbox string) {
				invalidations = append(invalidations, [2]string{owner, sandbox})
			}
			if tc.answer == terminal.AnswerDeleteAndRemember {
				close.initial.Answers = append(close.initial.Answers, tc.answer)
			}
			link := f.link.link
			wantStarts := 1
			if tc.resumed {
				close.pending = []terminal.CloseOperation{{ID: "tab-close", TerminalID: "terminal"}, close.initial}
				wantStarts = 0
			}
			postRoomCommand(w, r, "close-post", "", "/ClOsE")
			if close.filter != (terminal.CloseFilter{OwnerID: "owner", SessionID: "sandbox", Fencing: true}) ||
				close.starts != wantStarts || close.answer != "" || len(invalidations) > 0 {
				t.Fatalf("close question: filter=%+v starts=%d answer=%q", close.filter, close.starts, close.answer)
			}
			card := f.currentCard()
			for _, action := range card.Actions {
				if action.Name == "Delete and remember" && tc.answer != terminal.AnswerDeleteAndRemember {
					t.Fatal("unoffered answer shown")
				}
			}
			pressRoomButton(t, w, r, tc.label)
			_, err := f.link.MattermostLink(t.Context(), link.Instance, link.ChannelID)
			if close.answer != string(tc.answer) || !errors.Is(err, ErrNoLink) || r.interaction != nil ||
				!strings.Contains(f.currentCard().Text, tc.outcome) || len(f.currentCard().Actions) != 0 {
				t.Fatalf("settled close: answer=%q link=%v messages=%q card=%+v", close.answer, err, f.messages(), f.currentCard())
			}
			if len(invalidations) != 1 || invalidations[0] != [2]string{w.owner, close.initial.SessionID} {
				t.Fatalf("confirmed close did not invalidate its conversation list: %v", invalidations)
			}
		})
	}
}

func TestMattermostCloseStartsWhileOrdinaryInputHoldsTheRoom(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	closeOp := installRoomCloseFixture(w)
	closeOp.started = make(chan struct{})
	f.link.mu.Lock()
	f.link.cursor.Generation = "existing-link"
	f.link.mu.Unlock()
	w.recoveryFor(f.link.link, "existing-link", w.boundUser()).beginAccessPause(1, outputAccessDenied)
	r.mu.Lock()
	w.enqueuePost(post{ID: "fast-close", UserID: w.boundUser(), ChannelID: r.id, Message: "/close"})
	select {
	case <-closeOp.started:
	case <-time.After(3 * time.Second):
		r.mu.Unlock()
		t.Fatal("close waited for the room lock")
	}
	r.mu.Unlock()
	w.tasks.Wait()
	roomButton(t, w, r, "Keep Sandbox")
}

func TestMattermostCloseUpdatesTheSamePostWithoutARefreshButton(t *testing.T) {
	synctest.Test(t, checkMattermostCloseUpdatesTheSamePostWithoutARefreshButton)
}

func checkMattermostCloseUpdatesTheSamePostWithoutARefreshButton(t *testing.T) {
	f, w, r := roomSettingsWithServer(t, pipeServer, true)
	close := installRoomCloseFixture(w)
	close.loaded = close.initial
	link := f.link.link
	pending := close.initial
	pending.State = terminal.CloseStopping
	r.mu.Lock()
	r.beginCommand("", "existing-link")
	w.presentClose(t.Context(), r, link, pending, true)
	id := r.postID
	r.mu.Unlock()
	if card := f.currentCard(); !strings.Contains(card.Text, "Checking Sandbox") || len(card.Actions) != 0 {
		t.Fatalf("pending close = %+v", card)
	}
	w.tasks.Wait()
	if button := roomButton(t, w, r, "Keep Sandbox"); button.PostID != id || len(f.messages()) != 1 {
		t.Fatalf("question replaced the close post: %+v %v", button, f.messages())
	}
	if close.loads.Load() != 1 || close.starts != 0 || close.answer != "" {
		t.Fatalf("watcher loads=%d starts=%d answer=%q", close.loads.Load(), close.starts, close.answer)
	}
}

func TestMattermostCloseResumesAfterRefusedAnswer(t *testing.T) {
	synctest.Test(t, checkMattermostCloseResumesAfterRefusedAnswer)
}

func checkMattermostCloseResumesAfterRefusedAnswer(t *testing.T) {
	f, w, r := roomSettingsWithServer(t, pipeServer, true)
	close := installRoomCloseFixture(w)
	close.answerError = terminal.ErrConflict
	postRoomCommand(w, r, "first-close", "", "close")
	pressRoomButton(t, w, r, "Keep Sandbox")
	if card := f.currentCard(); !strings.Contains(card.Text, "The sandbox changed.") || len(card.Actions) != 0 {
		t.Fatalf("close refusal = %+v", card)
	}

	// Another surface has already answered Delete. A new command joins
	// that operation, which is still cleaning up at the first read.
	close.loaded = close.initial
	close.loaded.State = terminal.CloseDeleting
	close.pending = []terminal.CloseOperation{close.loaded}
	close.loadStates = []terminal.CloseState{terminal.CloseDeleting, terminal.CloseDeleted}
	postRoomCommand(w, r, "second-close", "", "close")
	if len(f.cards) != 4 || !strings.Contains(f.cards[2].Text, "waiting for confirmed cleanup") || len(f.messages()) != 1 {
		t.Fatalf("close did not resume on the same post: cards=%+v posts=%q", f.cards, f.messages())
	}
	if card := f.currentCard(); card.Text != "Sandbox closed. The pair ended." || close.starts != 1 || close.loads.Load() != 2 {
		t.Fatalf("resumed close result=%+v starts=%d loads=%d", card, close.starts, close.loads.Load())
	}
	if _, err := f.link.MattermostLink(t.Context(), w.server, r.id); !errors.Is(err, ErrNoLink) {
		t.Fatalf("completed close still has its link: %v", err)
	}
}

func TestMattermostCloseAnswerDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, message string
		targetChanged bool
	}{
		{"operation unavailable", "The sandbox connection is unavailable. The close operation is retained for retry. Send `close` to retry.", false},
		{"target changed", "The sandbox changed. Close it again to get a new confirmation.", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			close := installRoomCloseFixture(w)
			postRoomCommand(w, r, "close", "", "close")
			postID := r.postID
			if test.targetChanged {
				f.snapshot.SessionID = "another-sandbox"
			} else {
				close.answerError = errors.New("sandbox unavailable")
			}

			pressRoomButton(t, w, r, "Keep Sandbox")
			message := f.currentCard().Text
			if !test.targetChanged {
				messages := f.messages()
				message = messages[len(messages)-1]
			}
			if message != test.message || r.postID != postID || r.closeOperation != close.initial.ID || r.interaction != nil {
				t.Fatalf("close diagnostic = %q, post=%q, operation=%q, active=%t", message, r.postID, r.closeOperation, r.interaction != nil)
			}
			if test.targetChanged && close.answer != "" {
				t.Fatalf("a stale answer reached the close service: %q", close.answer)
			}
		})
	}
}

type closeDeleteFailureLinks struct{ *roomSettingsLinks }

func (closeDeleteFailureLinks) DeleteMattermostLink(context.Context, Link, string) error {
	return errors.New("link store unavailable")
}

func TestMattermostConfirmedCloseReportsUnconfirmedUnlink(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	close := installRoomCloseFixture(w)
	w.service.deps.Links = closeDeleteFailureLinks{&f.link}

	postRoomCommand(w, r, "close", "", "close")
	postID := r.postID
	pressRoomButton(t, w, r, "Delete Sandbox")
	messages := f.messages()
	if messages[len(messages)-1] != "Pandbox could not confirm the close result. Send `close` to check again." {
		t.Fatalf("unlink diagnostic: %q", messages)
	}
	if _, err := f.link.MattermostLink(t.Context(), w.server, r.id); err != nil ||
		r.postID != postID || r.closeOperation != close.initial.ID || close.answer != string(terminal.AnswerDelete) {
		t.Fatalf("confirmed close lost retry state: link=%v post=%q operation=%q answer=%q", err, r.postID, r.closeOperation, close.answer)
	}
}

func TestMattermostPeerCancelBypassesTheInboxAndRetriesTheFrozenTurn(t *testing.T) {
	for _, firstError := range []error{conversation.ErrUnconfirmed, context.DeadlineExceeded} {
		t.Run(firstError.Error(), func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			f.snapshot.Participants[1].TurnID = "displayed-turn"
			requests := make(chan conversation.OperationRequestInput, 3)
			f.operation = func(req conversation.OperationRequestInput) (conversation.Operation, error) {
				requests <- req
				if len(requests) == 1 {
					// Change the observable turn after the first dispatch.
					f.snapshot.Participants[1].TurnID = "next-turn"
					return conversation.Operation{}, firstError
				}
				return conversation.Operation{State: conversation.OperationCompleted}, nil
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			p := post{ID: "cancel-post", ChannelID: r.id, UserID: w.boundUser(), RootID: "peer-root", Message: " /CaNcEl "}
			w.enqueuePost(p)
			done := make(chan struct{})
			go func() { w.tasks.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("priority cancel waited for the room lock")
			}
			if len(requests) != 2 {
				t.Fatalf("cancel sent %d requests", len(requests))
			}
			first, second := <-requests, <-requests
			if first != second || first.Role != conversation.Peer || first.ExpectedTurnID != "displayed-turn" ||
				first.IdempotencyKey != w.key("cancel", p.ID) || first.ConversationID != f.snapshot.ID || first.Kind != conversation.OperationCancel {
				t.Fatalf("first = %+v, second = %+v", first, second)
			}
			w.enqueuePost(p)
			w.tasks.Wait()
			if len(requests) != 0 || len(f.messages()) != 0 {
				t.Fatalf("duplicate cancel or command-generated outcome: requests=%d messages=%v", len(requests), f.messages())
			}
		})
	}
}

func TestMattermostCancelDoesNotRetryAfterAuthorityChanges(t *testing.T) {
	for _, changed := range []string{"generation", "membership"} {
		t.Run(changed, withVirtualTime(func(t *testing.T) {
			f, w, r := roomSettingsWithServer(t, pipeServer, true)
			f.snapshot.Participants[0].TurnID = "active"
			var calls int
			f.operation = func(conversation.OperationRequestInput) (conversation.Operation, error) {
				calls++
				if changed == "generation" {
					f.link.mu.Lock()
					f.link.cursor.Generation = "rebound"
					f.link.mu.Unlock()
				} else {
					f.ownerMember.Store(false)
				}
				return conversation.Operation{}, conversation.ErrUnconfirmed
			}
			postRoomCommand(w, r, "cancel", "", "cancel")
			if changed == "generation" {
				postRoomCommand(w, r, "cancel", "", "cancel")
			}
			if calls != 1 || len(f.messages()) != 0 {
				t.Fatalf("after authority change: cancel requests=%d messages=%v", calls, f.messages())
			}
		}))
	}
}

func TestMattermostCancelRefusesUnverifiedThreadAndReportsDefiniteRefusal(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	f.snapshot.Participants[0].TurnID = "active"
	var calls int
	f.operation = func(conversation.OperationRequestInput) (conversation.Operation, error) {
		calls++
		return conversation.Operation{}, conversation.ErrTurnChanged
	}
	postRoomCommand(w, r, "unknown-root", "unknown-root", "cancel")
	postRoomCommand(w, r, "root-cancel", "", "cancel")
	messages := f.messages()
	if calls != 1 || len(messages) != 2 || !strings.Contains(messages[0], "could not verify which agent") ||
		messages[1] != "Not canceled: Claude Opus 5.5 · High is on another turn now." {
		t.Fatalf("cancel requests=%d, messages=%v", calls, messages)
	}
}
