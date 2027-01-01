package conversation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
)

func newAnswerRoom(t *testing.T, check AnswerCheck) (questionRooms, *harness) {
	t.Helper()
	rs, _ := newQuestionRooms(t)
	if check == nil {
		check = func(context.Context, string, auth.DeferredAccess) (string, error) { return "", nil }
	}
	rs.answerCheck = check
	rs.service.SetAnswerCheck(check)
	h := rs.running("room")
	h.ask("q1")
	return rs, h
}

func (h *harness) deferred(key string, n int64) QuestionActionRequest {
	return QuestionActionRequest{AnswerRequest: AnswerRequest{OwnerID: "owner", ConversationID: h.pair.ID, Number: n, Choice: 2, Text: "Start here.", IdempotencyKey: key}, Access: auth.DeferredAccess{Version: 3, DeviceID: "phone"}}
}

func undoKey(in QuestionActionRequest) QuestionActionRequest {
	in.Cancel, in.Choice, in.Text, in.Access = true, 0, "", auth.DeferredAccess{}
	return in
}

func (h *harness) action(in QuestionActionRequest, want string) QuestionAction {
	h.t.Helper()
	a, err := h.service.ApplyQuestionAction(h.t.Context(), in)
	if err != nil || a.State != want {
		h.t.Fatalf("action for %q/%q = %+v, %v, want %s", in.IdempotencyKey, in.ActionID, a, err, want)
	}
	return a
}

func (h *harness) cards() QuestionList {
	h.t.Helper()
	list, err := h.service.Questions(h.t.Context(), "owner")
	if err != nil {
		h.t.Fatal(err)
	}
	return list
}

func (h *harness) executeDue(a QuestionAction) {
	h.t.Helper()
	h.onRunner(func(r *runner) { r.executeAnswer(a) })
}

func TestQuestionActionUndoAndReplay(t *testing.T) {
	_, h := newAnswerRoom(t, nil)
	var signals atomic.Int32
	h.onRunner(func(r *runner) { r.service.conversationChanged = func(string, string) { signals.Add(1) } })
	in := h.deferred("A", 1)
	a := h.action(in, AnswerPending)
	if a.ID == "" || !a.Deadline.Equal(h.clock.Now().Truncate(time.Millisecond).Add(5*time.Second)) || signals.Load() != 1 {
		t.Fatal(a, signals.Load())
	}
	h.clock.Add(time.Second)
	h.executeDue(a)
	if again := h.action(in, AnswerPending); again != a {
		t.Fatalf("repeat extended deadline: %+v", again)
	}
	h.wantQuestions("1 open")
	if list := h.cards(); len(list.Pending) != 1 || len(list.Open) != 0 || len(h.stored().OpenQuestions()) != 0 || !list.Pending[0].Action.CanUndo || list.Pending[0].Action.Access.DeviceID != "" || list.ServerTime != QuestionTime(h.clock.Now()) {
		t.Fatalf("pending = %+v", list)
	}
	second := h.deferred("B", 1)
	second.Access.DeviceID = "other device"
	_, err := h.service.ApplyQuestionAction(t.Context(), second)
	var conflict *AnswerConflict
	if !errors.As(err, &conflict) || conflict.Expired || conflict.Action != a {
		t.Fatalf("other device = %v", err)
	}
	if _, err = h.answer("legacy", 1, 1, ""); !errors.As(err, &conflict) || conflict.Action != a {
		t.Fatalf("legacy = %v", err)
	}
	changed := in
	changed.Text = "Changed"
	if _, err = h.service.ApplyQuestionAction(t.Context(), changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	byID := QuestionActionRequest{AnswerRequest: AnswerRequest{OwnerID: "stranger", ConversationID: h.pair.ID}, Cancel: true, ActionID: a.ID}
	if _, err = h.service.ApplyQuestionAction(t.Context(), byID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	byID.OwnerID = "owner"
	cancelled := h.action(byID, AnswerCancelled)
	if signals.Load() != 2 || cancelled.Text != in.Text || cancelled.ChoiceLabel == "" || cancelled.Access.DeviceID != "" {
		t.Fatal(cancelled, signals.Load())
	}
	if list := h.cards(); len(list.Pending) != 0 || len(list.Open) != 1 || list.Open[0].LastAction.ID != a.ID || list.Open[0].LastAction.CanUndo || list.Open[0].Choice != 0 {
		t.Fatal(list)
	}
	b := h.action(second, AnswerPending)
	for _, req := range []QuestionActionRequest{in, byID, undoKey(in)} {
		if got := h.action(req, AnswerCancelled); got != cancelled {
			t.Fatal(got)
		}
	}
	if h.cards().Pending[0].Action.ID != b.ID {
		t.Fatal("undo A affected B")
	}
	h.action(undoKey(second), AnswerCancelled)
	h.onRunner(func(r *runner) { r.archive() })
	if _, err := h.repo.OperationOutcome(t.Context(), h.pair.ID, a.ID); err != nil {
		t.Fatal("missing archived cancellation", err)
	}
	if got := h.action(in, AnswerCancelled); got != cancelled {
		t.Fatal(got)
	}
	h.clock.Add(5 * time.Second)
	h.executeDue(a)
	h.executeDue(b)
	if len(h.eventsOf(EventUserInput)) != 0 || signals.Load() != 4 {
		t.Fatal("cancelled action was delivered or signalled twice", signals.Load())
	}
	if _, err = h.answer("legacy", 1, 1, ""); err != nil {
		t.Fatal(err)
	}
	if h.cards().Closed[0].LastAction != nil {
		t.Fatal("legacy answer retained cancellation")
	}
}

func TestQuestionActionRecovery(t *testing.T) {
	rs, h := newAnswerRoom(t, nil)
	in := h.deferred("A", 1)
	a := h.action(in, AnswerPending)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOperationOutcomes = 100 })
	rs.restart(func() { h.clock.Add(6 * time.Second) })
	h.deliveredCount(1)
	if got := h.action(in, AnswerExecuted); got.ID != a.ID || len(h.stored().FinishedOperations) != 1 {
		t.Fatalf("outcome before archival = %+v", got)
	}
	if _, err := h.service.ApplyQuestionAction(t.Context(), h.deferred("new", 1)); !errors.Is(err, ErrQuestionClosed) {
		t.Fatalf("unknown key for an answered question = %v", err)
	}
	if _, err := h.answer(strings.Repeat(":", maxKeyLength)+a.ID, 1, 2, in.Text); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("external replay of internal message", err)
	}
	rs.restart(func() { h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOperationOutcomes = 0 }) })
	h.action(in, AnswerExecuted)
	var conflict *AnswerConflict
	if _, err := h.service.ApplyQuestionAction(t.Context(), undoKey(in)); !errors.As(err, &conflict) || !conflict.Expired || conflict.Action.State != AnswerExecuted {
		t.Fatal(err)
	}
	if len(h.eventsOf(EventUserInput)) != 1 || len(h.eventsOf(EventMessageDelivered)) != 1 {
		t.Fatal(h.describeEvents())
	}
}

func TestQuestionActionReservation(t *testing.T) {
	_, h := newAnswerRoom(t, nil)
	reserve := func(in QuestionActionRequest, kind string) {
		t.Helper()
		cmd := OperationCommand{ConversationID: h.pair.ID, Kind: kind, Role: Primary, OperationID: newMessageID(), QuestionNumber: in.Number, IdempotencyKey: in.IdempotencyKey, Fingerprint: in.fingerprint(), CreatedAt: h.clock.Now().Add(-time.Minute)}
		if ok, err := h.repo.InsertOperationCommand(t.Context(), cmd); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	a, b := h.deferred("A", 1), h.deferred("B", 1)
	reserve(a, answerCommand)
	reserve(b, answerCommand)
	if got := h.action(a, AnswerPending); !got.Deadline.Equal(h.clock.Now().Truncate(time.Millisecond).Add(answerDelay)) || h.action(a, AnswerPending) != got {
		t.Fatal(got)
	}
	h.action(undoKey(b), AnswerCancelled)
	h.action(b, AnswerCancelled)
	h.action(undoKey(a), AnswerCancelled)
	for _, in := range []QuestionActionRequest{h.deferred("C", 1), h.deferred("D", 1)} {
		// Simulate the unique index choosing the opposite request as winner.
		h.fault(func(m *memoryRepository, _ *fakeExecutions) {
			m.beforeOperationInsert = func(cmd OperationCommand) {
				cmd.Kind = cancelBeforeAnswer
				if in.IdempotencyKey == "D" {
					cmd.Kind = answerCommand
					cmd.Fingerprint = in.fingerprint()
				}
				cmd.OperationID = newMessageID()
				m.commands[cmd.ConversationID+"/op/"+cmd.OperationID] = cmd
			}
		})
		if in.IdempotencyKey == "C" {
			h.action(in, AnswerCancelled)
		} else {
			h.action(undoKey(in), AnswerCancelled)
		}
		h.action(in, AnswerCancelled)
	}
	unknown := h.deferred("late", 1)
	if c := h.action(undoKey(unknown), AnswerCancelled); c.ID != "" || !c.Deadline.IsZero() || h.action(unknown, AnswerCancelled) != c {
		t.Fatal(c)
	}
	reserve(h.deferred("other", 1), OperationCancel)
	if _, err := h.service.SendMessage(t.Context(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, To: Primary, Text: "normal", IdempotencyKey: "message", Delivery: DeliverySteer}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"other", "message"} {
		for _, in := range []QuestionActionRequest{h.deferred(key, 1), undoKey(h.deferred(key, 1))} {
			if _, err := h.service.ApplyQuestionAction(t.Context(), in); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatal(key, err)
			}
		}
	}
	if len(h.cards().Open) != 1 || len(h.eventsOf(EventUserInput)) != 1 {
		t.Fatal(h.describeEvents())
	}
}

func TestQuestionActionLimitAndClose(t *testing.T) {
	_, h := newAnswerRoom(t, nil)
	h.ask("q2")
	h.ask("q3")
	in := h.deferred("B", 2)
	h.action(in, AnswerPending)
	h.clock.Add(time.Millisecond)
	h.action(h.deferred("A", 1), AnswerPending)
	list := h.cards()
	if len(list.Pending) != 2 || list.Pending[0].Number != 2 || list.Pending[1].Number != 1 || !slices.Equal(h.stored().OpenQuestions(), []int64{3}) {
		t.Fatal(list)
	}
	if got := h.callQuestions("q4", questionAskRequest, questionArguments(nil)); got.Code != "too_many_questions" {
		t.Fatal(got)
	}
	if got := h.callQuestions("close", questionCloseRequest, map[string]any{"id": 1, "reason": "Moot."}); !got.OK {
		t.Fatal(got)
	}
	if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("ended", func() bool { return h.stored().Status.Terminal() })
	list = h.cards()
	if len(list.Closed) != 2 || len(list.Pending)+len(list.Open) != 0 {
		t.Fatal(list)
	}
	for _, card := range list.Closed {
		a := card.LastAction
		if a == nil || a.ReasonCode != map[int64]string{1: "question_withdrawn", 2: "room_closed"}[card.Number] || a.Reason == "" || a.ChoiceLabel != "Slow the answers down" || a.Text != in.Text || len(card.Options) != 0 {
			t.Fatalf("lost outcome: %+v", a)
		}
	}
	h.action(in, AnswerFailed)
	if len(h.eventsOf(EventUserInput)) != 0 {
		t.Fatal(h.describeEvents())
	}
}

// Use the production deferred access check with the device record as it
// stands at the deadline, including the reason for revocation.
type answerCredentials struct {
	auth.Repository
	auth.MobileDeviceRepository
	owner  auth.Owner
	device auth.MobileDevice
}

func (c *answerCredentials) OwnerByID(context.Context, string) (auth.Owner, error) {
	return c.owner, nil
}

func (c *answerCredentials) MobileDeviceByID(_ context.Context, id string) (auth.MobileDevice, error) {
	if c.device.ID != id {
		return auth.MobileDevice{}, auth.ErrNotFound
	}
	return c.device, nil
}

func TestQuestionActionAtDeadline(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"self", ""}, {"expired", ""}, {"owner", "device_revoked"}, {"password", "credentials_changed"}, {"removed", "device_missing"}, {"inbox", "inbox_full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creds := &answerCredentials{
				owner:  auth.Owner{ID: "owner", SetupState: auth.SetupActive, SessionVersion: 3, MobileDeviceEpoch: "epoch", MFA: &auth.ActiveMFA{Generation: 1}},
				device: auth.MobileDevice{ID: "phone", OwnerID: "owner", SessionVersion: 3, DeviceEpoch: "epoch", FactorGeneration: 1, ExpiresAt: time.Now().Add(time.Hour)},
			}
			service, err := auth.NewService(creds)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			_, h := newAnswerRoom(t, func(ctx context.Context, owner string, access auth.DeferredAccess) (string, error) {
				if calls.Add(1) == 1 {
					return "", errors.New("temporarily offline")
				}
				return service.CheckDeferredAccess(ctx, owner, access)
			})
			in := h.deferred("key", 1)
			in.Access = auth.Principal{Owner: creds.owner, Device: &creds.device}.DeferredAccess()
			a := h.action(in, AnswerPending)
			at := h.clock.Now().Add(time.Second)
			h.onRunner(func(*runner) {
				switch tc.name {
				case "self":
					creds.device.RevokedAt, creds.device.RevokedReason = &at, auth.MobileRevokedSelf
				case "owner":
					creds.device.RevokedAt, creds.device.RevokedReason = &at, auth.MobileRevokedOwner
				case "expired":
					creds.device.ExpiresAt = at
				case "password":
					creds.owner.SessionVersion++
				case "removed":
					creds.device = auth.MobileDevice{}
				}
			})
			h.clock.Add(5 * time.Second)
			var conflict *AnswerConflict
			if _, err := h.service.ApplyQuestionAction(t.Context(), undoKey(in)); !errors.As(err, &conflict) || !conflict.Expired || h.cards().Pending[0].Action.CanUndo {
				t.Fatal(err)
			}
			h.executeDue(a)
			h.action(in, AnswerPending)
			h.onRunner(func(r *runner) {
				if tc.name == "inbox" {
					r.conv.Inbox = append(r.conv.Inbox, InboxEntry{To: Primary, ID: "full", Bytes: inboxBytes})
				}
				r.executeAnswer(a)
			})
			h.executeDue(a)
			if calls.Load() != 2 {
				t.Fatal(calls.Load())
			}
			if tc.reason == "" {
				h.deliveredCount(1)
				h.action(in, AnswerExecuted)
				if len(h.eventsOf(EventUserInput)) != 1 || len(h.cards().Closed) != 1 {
					t.Fatal(h.describeEvents())
				}
			} else {
				h.action(in, AnswerFailed)
				list := h.cards()
				if len(list.Pending) != 0 || len(list.Open) != 1 || list.Open[0].LastAction.ReasonCode != tc.reason || list.Open[0].LastAction.Text != in.Text || len(h.eventsOf(EventUserInput)) != 0 {
					t.Fatal(list)
				}
			}
		})
	}
}

func TestQuestionActionUnconfirmedAdmission(t *testing.T) {
	_, h := newAnswerRoom(t, nil)
	in := h.deferred("A", 1)
	a := h.action(in, AnswerPending)
	h.clock.Add(answerDelay)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(c Conversation) bool { return c.Questions[0].State == QuestionAnswered }
	})
	h.executeDue(a)
	if len(h.cards().Pending) != 1 || len(h.eventsOf(EventUserInput)) != 0 {
		t.Fatal("published unconfirmed answer")
	}
	if _, err := h.service.ApplyQuestionAction(t.Context(), in); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("repeat during storage outage = %v", err)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.action(in, AnswerExecuted)
	h.deliveredCount(1)
	if len(h.eventsOf(EventUserInput)) != 1 {
		t.Fatal(h.describeEvents())
	}
}

func TestQuestionActionRetryDoesNotBlockOtherDevices(t *testing.T) {
	rs, h := newAnswerRoom(t, func(_ context.Context, _ string, a auth.DeferredAccess) (string, error) {
		if a.DeviceID == "phone" {
			return "", errors.New("read failed")
		}
		return "", nil
	})
	h.ask("q2")
	h.action(h.deferred("phone", 1), AnswerPending)
	h.clock.Add(time.Millisecond)
	second := h.deferred("desktop", 2)
	second.Access.DeviceID = "desktop"
	h.action(second, AnswerPending)
	rs.restart(func() { h.clock.Add(6 * time.Second) })
	h.deliveredCount(1)
	list := h.cards()
	if len(list.Pending) != 1 || list.Pending[0].Number != 1 || len(list.Closed) != 1 || list.Closed[0].Number != 2 {
		t.Fatal(list)
	}
}

func TestQuestionActionConcurrentUndo(t *testing.T) {
	_, h := newAnswerRoom(t, nil)
	in := h.deferred("same", 1)
	type response struct {
		a   QuestionAction
		err error
	}
	apply := func(req QuestionActionRequest, ch chan response) {
		a, err := h.service.ApplyQuestionAction(t.Context(), req)
		ch <- response{a, err}
	}
	answer, undo := make(chan response, 1), make(chan response, 1)
	go apply(in, answer)
	go apply(undoKey(in), undo)
	sent, undone := <-answer, <-undo
	if sent.err != nil || undone.err != nil || undone.a.State != AnswerCancelled || sent.a.ID != undone.a.ID {
		t.Fatal(sent, undone)
	}
	if replay := h.action(in, AnswerCancelled); replay != undone.a {
		t.Fatal(replay)
	}
	if len(h.cards().Pending) != 0 || len(h.eventsOf(EventUserInput)) != 0 {
		t.Fatal("late answer revived cancellation")
	}
}

func TestLongQuestionAnswerReachesAgentOnce(t *testing.T) {
	for _, mode := range []string{"immediate", "deferred"} {
		t.Run(mode, func(t *testing.T) {
			_, h := newAnswerRoom(t, nil)
			if got := h.cards().AnswerMaxChars; got != 20_000 {
				t.Fatalf("advertised answer limit = %d", got)
			}
			text := strings.Repeat("🌍", 20_000)
			padded := " \n" + text + "\u2003"
			if mode == "deferred" {
				in := h.deferred("long", 1)
				in.Text = text + "!"
				if _, err := h.service.ApplyQuestionAction(t.Context(), in); !errors.Is(err, ErrAnswerTooLong) {
					t.Fatalf("over limit: %v", err)
				}
				in.Text = padded
				a := h.action(in, AnswerPending)
				h.clock.Add(answerDelay)
				h.executeDue(a)
				h.onRunner(func(r *runner) { r.housekeeping() })
				stored := h.stored()
				card := stored.Questions[0]
				if len(stored.FinishedOperations) != 0 || card.Answer != text || card.Action == nil || card.Action.Text != "" {
					t.Fatal("expected the archived answer only in the card's answer field")
				}
				if op, err := h.repo.OperationOutcome(t.Context(), h.pair.ID, a.ID); err != nil || op.QuestionAction == nil || op.QuestionAction.Text != text {
					t.Fatalf("archive missing the full answer: %v", err)
				}
				if again := h.action(in, AnswerExecuted); again.ID != a.ID || again.Text != text {
					t.Fatal("replay changed the answer")
				}
				if last := h.cards().Closed[0].LastAction; last == nil || last.Text != "" {
					t.Fatal("closed card repeats the answer in last_action")
				}
			} else {
				first, err := h.answer("long", 1, 2, padded)
				if err != nil {
					t.Fatal(err)
				}
				again, err := h.answer("long", 1, 2, text)
				if err != nil || again.ID != first.ID || again.Text != first.Text {
					t.Fatalf("replay changed the message: %v", err)
				}
			}
			h.deliveredCount(1)
			process := h.executions.process(h.executionOf(Primary))
			if len(h.eventsOf(EventUserInput)) != 1 || !slices.ContainsFunc(claudeInputs(t, process), func(input string) bool {
				return strings.Contains(input, text)
			}) || h.cards().Closed[0].Answer != text {
				t.Fatal("expected one complete answer in the agent input and closed card")
			}
		})
	}
}

func TestQuestionActionArchiveByteLimit(t *testing.T) {
	_, h := newAnswerRoom(t, nil)
	h.ask("q2")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOperationOutcomes = 1 << 20 })
	in := h.deferred("first", 1)
	in.Text = strings.Repeat("🌍", 20_000)
	// Fill the archive queue up to the space needed by the first action.
	h.onRunner(func(r *runner) {
		for left := actionTextLimit - len(in.Text); left > 0; left -= len(in.Text) {
			r.finishAction(QuestionAction{ID: newMessageID(), Kind: "answer", ConversationID: r.conv.ID,
				Number: 1, Text: in.Text[:min(left, len(in.Text))]}, AnswerCancelled, "")
		}
	})
	first := h.action(in, AnswerPending)
	second := h.deferred("second", 2)
	wantBacklog := func() {
		t.Helper()
		if _, err := h.service.ApplyQuestionAction(t.Context(), second); !errors.Is(err, ErrBacklog) {
			t.Fatalf("full archive queue: %v", err)
		}
	}
	wantBacklog()
	h.clock.Add(answerDelay)
	h.executeDue(first)
	h.action(in, AnswerExecuted)
	h.deliveredCount(1)
	wantBacklog()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOperationOutcomes = 0 })
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.action(second, AnswerPending)
}
