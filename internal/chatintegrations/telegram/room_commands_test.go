package telegram

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type commandWrite struct {
	method   string
	Scope    botCommandScope `json:"scope"`
	Commands []botCommand    `json:"commands"`
}

func TestTelegramRoomCommandGrammar(t *testing.T) {
	for _, kind := range []string{"status", "model", "messenger", "cancel", "close", "recap", "new", "fast"} {
		want := roomCommand{kind: kind}
		if kind == "cancel" || kind == "model" {
			want.role = conversation.Primary
		}
		for _, text := range []string{kind, "/" + kind, " /" + strings.ToUpper(kind) + "@pAnDbOx_BoT "} {
			if got := parseRoomCommand(message{Text: text}, "Pandbox_Bot"); got != want {
				t.Errorf("%q = %+v, want %+v", text, got, want)
			}
		}
	}
	for _, kind := range []string{"cancel", "model"} {
		for _, text := range []string{kind + " peer", "/" + kind + " peer", "/" + kind + "_peer", "/" + kind + "_peer@pandbox_bot"} {
			if got := parseRoomCommand(message{Text: text}, "pandbox_bot"); got.kind != kind || got.role != conversation.Peer {
				t.Errorf("%q = %+v, want Peer", text, got)
			}
		}
	}
	for _, m := range []message{{Text: "Can we /close?"}, {Text: "/resume"}, {Text: "resume"}, {Text: "status today"},
		{Text: "connect foo bar"}, {Text: "connect london", ReplyTo: &repliedMessage{ID: 1}}, {Text: "connect london", IsTopic: true},
		{Text: "connect london", Document: &document{}}, {Caption: "connect london", MediaGroup: "album"}, {Caption: "connect london", Photo: []photo{{}}}} {
		if got := parseRoomCommand(m, "pandbox_bot"); got != (roomCommand{}) {
			t.Errorf("non-command %+v dispatched as %+v", m, got)
		}
	}
	for _, m := range []message{{Text: "/status please"}, {Text: "/connect foo bar"},
		{Text: "/close", ReplyTo: &repliedMessage{ID: 900}}, {Text: "/close", IsTopic: true}} {
		if got := parseRoomCommand(m, "pandbox_bot"); got.kind != "refuse" {
			t.Errorf("command %+v was sent to the agent: %+v", m, got)
		}
	}
	for _, m := range []message{{Caption: "/close", Document: &document{}}, {Caption: "close", MediaGroup: "album"}} {
		if got := parseRoomCommand(m, "pandbox_bot"); got.kind != "close" {
			t.Fatalf("file command was not consumed: %+v", got)
		}
	}
	if got := parseRoomCommand(message{Text: "/cancel_peer@other_bot"}, "pandbox_bot"); !got.ignore || got.kind != "" {
		t.Fatalf("command addressed elsewhere = %+v", got)
	}
}

func telegramCommand(id int64, at time.Time, text string) message {
	return message{ID: id, Date: at.Unix(), Text: text, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner}}
}

func dispatchRoomCommand(w *worker, m message) <-chan struct{} {
	done := make(chan struct{})
	w.handle(update{Message: &m, settled: func() { close(done) }})
	return done
}

func TestTelegramNewGroupCommandWithPrivacyEnabled(t *testing.T) {
	const generic = "Pandbox could not confirm your access to the chat. Check the chat before resending."
	for _, tc := range []struct {
		name, botStatus, notice string
		ownerLookupFails        bool
	}{
		{name: "regular bot", botStatus: memberRegular,
			notice: "Make the Pandbox bot an administrator in this group, then resend your message. The bot has privacy mode enabled."},
		{name: "administrator bot and group creator", botStatus: memberAdministrator},
		{name: "failed owner lookup", botStatus: memberAdministrator, ownerLookupFails: true, notice: generic},
		{name: "bot removed from group", botStatus: "left", notice: generic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				f.links.link = Link{}
				w := f.worker
				setupWizardFixture(t, w)
				w.config.PrivacyOff = false
				w.config.Username = "pandboxappbot"
				f.groupStatus, f.ownerStatus = tc.botStatus, memberCreator
				f.memberLookupUnavailable = tc.ownerLookupFails

				m := telegramCommand(1, time.Now(), "/new@pandboxappbot")
				m.Chat.Type, m.Chat.Title = chatGroup, "Project group"
				<-dispatchRoomCommand(w, m)
				synctest.Wait()

				if tc.notice == "" {
					if f.count("set the switches, then Next.", testGroup) != 1 || f.count("", testOwner) != 0 {
						t.Fatalf("expected the group wizard and no direct message, got %+v", f.posted)
					}
					return
				}
				want := "Message in “Project group”. " + tc.notice
				if len(f.posted) != 1 || f.posted[0].ChatID != testOwner || f.posted[0].Text != want {
					t.Fatalf("expected only a direct message %q, got %+v", want, f.posted)
				}
			})
		})
	}
}

type priorityCommandFixture struct {
	*outputSource
	entered, release chan struct{}
	beforeOperation  func(conversation.OperationRequestInput) error
	afterRead        func()
	snapshot         atomic.Pointer[conversation.Conversation]
}

func (s *priorityCommandFixture) Get(ctx context.Context, owner, id string) (conversation.Conversation, error) {
	if current := s.snapshot.Load(); current != nil {
		return *current, nil
	}
	current, err := s.outputSource.Get(ctx, owner, id)
	if s.afterRead != nil {
		s.afterRead()
	}
	return current, err
}

func (s *priorityCommandFixture) SendMessage(ctx context.Context, input conversation.SendRequest) (conversation.Message, error) {
	close(s.entered)
	select {
	case <-s.release:
	case <-ctx.Done():
		return conversation.Message{}, ctx.Err()
	}
	return s.outputSource.SendMessage(ctx, input)
}

func (s *priorityCommandFixture) RequestOperation(ctx context.Context, input conversation.OperationRequestInput) (conversation.Operation, error) {
	op, err := s.outputSource.RequestOperation(ctx, input)
	if err == nil && s.beforeOperation != nil {
		err = s.beforeOperation(input)
	}
	return op, err
}

func TestTelegramCancelBypassesInputAndFreezesTurnAcrossRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		w.config.Username = "Pandbox_Bot"
		at := time.Now().Truncate(time.Second)
		started := at.Add(-time.Minute)
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, State: conversation.AgentWorking, TurnID: "peer-old", TurnStartedAt: &started,
			Spec: conversation.AgentSpec{Kind: "codex"},
		})
		s := &priorityCommandFixture{outputSource: f.source, entered: make(chan struct{}), release: make(chan struct{})}
		w.service.deps.Conversations = s
		defer close(s.release)
		s.beforeOperation = func(request conversation.OperationRequestInput) error {
			if len(s.ops) == 1 {
				current := s.current
				current.Participants = slices.Clone(current.Participants)
				p := current.Participant(conversation.Peer)
				p.TurnID, p.TurnStartedAt = "peer-new", &at
				s.snapshot.Store(&current)
				return conversation.ErrUnconfirmed
			}
			return conversation.ErrTurnChanged
		}
		input := dispatchRoomCommand(w, telegramCommand(1, at, "ordinary input"))
		<-s.entered
		<-dispatchRoomCommand(w, telegramCommand(2, at, "/cancel_peer@pandbox_BOT"))
		if len(s.ops) != 2 || !reflect.DeepEqual(s.ops[0], s.ops[1]) || s.ops[0].Role != conversation.Peer ||
			s.ops[0].ExpectedTurnID != "peer-old" || s.ops[0].IdempotencyKey != w.actionKey(w.room(testGroup), "cancel", "2") {
			t.Fatalf("cancel did not keep its exact request outside the ordered inbox: %+v", s.ops)
		}
		select {
		case <-input:
			t.Fatal("input finished before the cancel request")
		default:
		}
		<-dispatchRoomCommand(w, telegramCommand(2, at, "/cancel_peer"))
		<-dispatchRoomCommand(w, telegramCommand(3, at, "cancel"))
		if len(s.ops) != 2 || f.count("is on another turn now", testGroup) != 1 ||
			f.count("To target Peer, send /cancel_peer.", testGroup) != 1 {
			t.Fatalf("a replay retargeted, or a refusal was missing: ops=%+v posts=%+v", s.ops, f.posted)
		}
	})
}

func TestTelegramCancelSettlesSilentlyWhenItsLinkChanges(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		changeOnRead bool
		removeLink   bool
		wantAttempts int
	}{
		{name: "generation changes before authorization", changeOnRead: true},
		{name: "generation changes after an unconfirmed operation", wantAttempts: 1},
		{name: "missing old link after an unconfirmed operation", removeLink: true, wantAttempts: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				now := time.Now()
				started := now.Add(-time.Minute)
				primary := f.source.current.Participant(conversation.Primary)
				primary.State, primary.TurnID, primary.TurnStartedAt = conversation.AgentWorking, "turn", &started
				changeLink := func() {
					if scenario.removeLink {
						// The Mongo checkpoint read reports a missing old link as ErrLinkChanged.
						f.links.link = Link{}
					} else {
						replacement := "new-generation"
						f.links.generation.Store(&replacement)
					}
				}
				source := &priorityCommandFixture{outputSource: f.source}
				if scenario.changeOnRead {
					source.afterRead = changeLink
				} else {
					source.beforeOperation = func(conversation.OperationRequestInput) error {
						changeLink()
						return conversation.ErrUnconfirmed
					}
				}
				w.service.deps.Conversations = source
				settled := dispatchRoomCommand(w, telegramCommand(8, now, "/cancel"))
				select {
				case <-settled:
				case <-time.After(roomUpdateBudget + time.Second):
					t.Fatal("the stale command did not settle its update")
				}
				if len(source.ops) != scenario.wantAttempts || len(f.posted) != 0 {
					t.Fatalf("stale command tried to cancel or gave a retry hint: operations=%+v posts=%+v", source.ops, f.posted)
				}
				if len(source.ops) != 0 && source.ops[0].ExpectedTurnID != "turn" {
					t.Fatalf("the original attempt targeted another turn: %+v", source.ops[0])
				}
			})
		})
	}
}

type commandCloseFixture struct {
	state atomic.Pointer[terminal.CloseOperation]
	keys  []string
	last  terminal.CloseAnswer
}

func (s *commandCloseFixture) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	op := s.state.Load()
	if op != nil {
		return []terminal.CloseOperation{*op}, nil
	}
	return nil, nil
}

func (s *commandCloseFixture) CloseHeadless(_ context.Context, owner, id, key string) (terminal.CloseOperation, error) {
	s.keys = append(s.keys, key)
	op := terminal.CloseOperation{ID: "persistent-close", OwnerID: owner, SessionID: id, State: terminal.CloseStopping}
	s.state.Store(&op)
	return op, nil
}

func (s *commandCloseFixture) LoadTabClose(context.Context, string) (terminal.CloseOperation, error) {
	return *s.state.Load(), nil
}

func (s *commandCloseFixture) AnswerClose(_ context.Context, owner, session, id, answer string) (terminal.CloseOperation, error) {
	s.last = terminal.CloseAnswer(answer)
	op := terminal.CloseOperation{ID: id, OwnerID: owner, SessionID: session, State: terminal.CloseDeleted}
	s.state.Store(&op)
	return op, nil
}

func TestTelegramCloseEditsProgressAndReopensDurableQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		r := w.room(testGroup)
		f.source.current.SessionID = "sandbox"
		closer := &commandCloseFixture{}
		w.service.deps.CloseOps, w.service.deps.Closer = closer, closer
		at := time.Now()
		<-dispatchRoomCommand(w, telegramCommand(9, at, "/close"))
		id := r.closing.card.id
		if len(f.posted) != 1 || f.posted[0].Text != "Closing room…" || f.edits[0].MessageID != id ||
			!slices.Equal(closer.keys, []string{w.actionKey(r, "close", "9")}) {
			t.Fatalf("unexpected close progress: posts=%+v edits=%+v keys=%v", f.posted, f.edits, closer.keys)
		}
		op := *closer.state.Load()
		op.State = terminal.CloseQuestion
		op.Answers = []terminal.CloseAnswer{terminal.AnswerKeep, terminal.AnswerDeleteAndRemember}
		op.InspectionUnavailable = true
		closer.state.Store(&op)
		time.Sleep(2*groupWriteInterval + time.Second)
		synctest.Wait()
		question := f.edits[len(f.edits)-1]
		if question.MessageID != id || len(question.Keyboard.Buttons) != 2 ||
			!strings.Contains(question.Text, "could not inspect") || len(f.posted) != 1 {
			t.Fatalf("close question did not replace progress: %+v", question)
		}
		t.Logf("Close payload:\n%s", question.Text)
		oldTap := callbackFor(t, r, "Delete and remember")
		// Drop process-local view state while retaining the durable operation.
		r.closing = closeView{}
		<-dispatchRoomCommand(w, telegramCommand(10, at, "close"))
		if r.closing.card.id == id || len(closer.keys) != 1 || r.closing.operation != op.ID {
			t.Fatal("a new command failed to recover the pending question")
		}
		w.handleCallback(oldTap)
		if closer.last != "" {
			t.Fatal("expired button answered the durable question")
		}
		currentID := r.closing.card.id
		w.handleCallback(callbackFor(t, r, "Delete and remember"))
		final := f.edits[len(f.edits)-1]
		if closer.last != terminal.AnswerDeleteAndRemember || f.links.link != (Link{}) ||
			final.MessageID != currentID || final.Text != "Sandbox closed. The conversation ended." {
			t.Fatalf("close did not finalize the same message: %+v", final)
		}
		assertCommandWrite(t, f.commandWrites[0], "deleteMyCommands", testGroup, false)
	})
}

func TestTelegramCloseReplayCannotCloseRelinkedRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		f.source.current.SessionID = "sandbox"
		closer := &commandCloseFixture{}
		w.service.deps.CloseOps, w.service.deps.Closer = closer, closer
		issued := time.Now().Truncate(time.Second)
		f.links.linkedAt = issued
		<-dispatchRoomCommand(w, telegramCommand(9, issued, "/close"))
		if len(closer.keys) != 0 || f.count("The room just opened. Send /close again.", testGroup) != 1 {
			t.Fatal("retained close was applied or the same-second retry hint was missing")
		}
		<-dispatchRoomCommand(w, telegramCommand(10, issued.Add(time.Second), "/close"))
		if len(closer.keys) != 1 {
			t.Fatal("fresh close did not dispatch")
		}
	})
}

type commandScopeLinks struct{ *testLinks }

func (s commandScopeLinks) TelegramLinks(context.Context, string, int64) ([]Link, error) {
	return []Link{s.link}, nil
}

func TestTelegramScopedCommandsOnBindingAndDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		s := w.service
		cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
		if err != nil {
			t.Fatal(err)
		}
		s.deps.Credentials, err = credentials.NewService(&vaultRepository{}, cipher)
		if err != nil {
			t.Fatal(err)
		}
		s.deps.Links = commandScopeLinks{testLinks: f.links}
		s.newClient = func(string) client { return w.client }
		config := credentials.TelegramConfig{BotID: testBot, BotToken: botToken, Username: "pandbox_bot", BoundUserID: testOwner}
		if err := s.save(w.ctx, w.owner, config); err != nil {
			t.Fatal(err)
		}
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{Role: conversation.Peer})
		w.installBoundCommands()
		if len(f.commandWrites) != 3 {
			t.Fatalf("registered scopes = %+v", f.commandWrites)
		}
		if got := f.commandWrites[0]; got.method != "setMyCommands" || got.Scope != (botCommandScope{Type: "all_group_chats"}) || !slices.Equal(got.Commands, unlinkedOwnerCommands) {
			t.Fatalf("unexpected unlinked group commands: %+v", got)
		}
		assertCommandWrite(t, f.commandWrites[1], "setMyCommands", testGroup, true)
		if got := f.commandWrites[2]; got.method != "setMyCommands" || got.Scope.Type != "chat" ||
			got.Scope.ChatID != testOwner || !slices.Equal(got.Commands, unlinkedOwnerCommands) {
			t.Fatalf("unexpected unlinked private room commands: %+v", got)
		}
		for i, commands := range f.commandWrites {
			for _, word := range []string{"peer", "model_peer", "cancel_peer", "resume"} {
				got := slices.ContainsFunc(commands.Commands, func(c botCommand) bool { return c.Command == word })
				if want := i == 1 && word != "resume"; got != want {
					t.Errorf("scope %+v contains %q = %t, want %t", commands.Scope, word, got, want)
				}
			}
		}
		// Model a stopped poller with its saved binding still present.
		s.worker = nil
		if err := s.Disconnect(w.ctx, w.owner, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if len(f.commandWrites) != 6 {
			t.Fatalf("disconnection did not clear the prior scopes: %+v", f.commandWrites)
		}
		if got := f.commandWrites[3]; got.method != "deleteMyCommands" || got.Scope != (botCommandScope{Type: "all_group_chats"}) {
			t.Fatalf("unbinding did not remove the generic group commands: %+v", got)
		}
		assertCommandWrite(t, f.commandWrites[4], "deleteMyCommands", testOwner, false)
		assertCommandWrite(t, f.commandWrites[5], "deleteMyCommands", testGroup, false)
	})
}

func assertCommandWrite(t *testing.T, got commandWrite, method string, chatID int64, paired bool) {
	t.Helper()
	scope, _ := ownerCommandScope(chatID, testOwner)
	var commands []botCommand
	if method == "setMyCommands" {
		commands = telegramRoomCommands(paired)
	}
	if got.method != method || got.Scope != scope || !slices.Equal(got.Commands, commands) {
		t.Fatalf("command registration = %+v, want %s %+v %+v", got, method, scope, commands)
	}
}

func TestTelegramRoomCommandRefusalAndOutcomeCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		f.source.current.Status = conversation.StatusActive
		f.source.current.Participants[0].Spec.Kind = "claude"
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
		})
		at := time.Now()
		for id, command := range []string{"/fast", "model", "/model_peer", "/close@another_bot"} {
			<-dispatchRoomCommand(w, telegramCommand(int64(id+1), at, command))
		}
		if f.count("fast is not available for a running conversation.", testGroup) != 1 ||
			f.count("Primary is not a Codex participant.", testGroup) != 1 ||
			f.count("To target Peer, send /model_peer.", testGroup) != 1 ||
			f.count("Peer · Codex", testGroup) != 1 || len(f.source.inputs) != 0 {
			t.Fatalf("wrong role, forwarded command or missing refusal: %+v", f.posted)
		}
		sink := testOutputSink(f)
		for _, state := range []string{conversation.OperationCompleted, conversation.OperationNoop, conversation.OperationFailed, conversation.OperationUnknown} {
			event := conversation.Event{Type: conversation.EventOperationState, Role: conversation.Primary,
				Data: map[string]any{"kind": conversation.OperationCancel, "state": state}}
			if result := sink.SendEvent(w.ctx, f.source.current, event); result.Outcome != delivery.Delivered {
				t.Fatal(result)
			}
		}
		for _, want := range []string{"Claude's target turn has ended.", "Nothing to cancel: Claude's turn had ended.",
			"Cancel failed: Claude did not take it.", "Could not confirm cancellation of Claude's turn."} {
			if f.count(want, testGroup) != 1 {
				t.Errorf("missing final outcome %q", want)
			}
		}
	})
}
