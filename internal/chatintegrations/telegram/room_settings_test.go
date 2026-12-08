package telegram

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

type settingsCommands struct {
	*outputSource
	selection      conversation.SelectionChangeRequest
	selectionErr   error
	selectionErrs  []error
	selectionCalls int
	messenger      [2]session.MessengerMode
	sandbox        session.Record
}

func (s *settingsCommands) ChangeParticipantSelection(_ context.Context, request conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
	s.selection = request
	s.selectionCalls++
	if s.selectionCalls <= len(s.selectionErrs) {
		return conversation.SelectionChangeResult{}, s.selectionErrs[s.selectionCalls-1]
	}
	return conversation.SelectionChangeResult{Changed: s.selectionErr == nil}, s.selectionErr
}

func (s *settingsCommands) ChangeMessenger(_ context.Context, _, _ string, target, expected session.MessengerMode) (conversation.MessengerChangeResult, error) {
	s.messenger = [2]session.MessengerMode{target, expected}
	s.sandbox.Messenger, s.sandbox.MessengerScope = target == session.MessengerAll, ""
	if target == session.MessengerProject {
		s.sandbox.MessengerScope = string(target)
	}
	return conversation.MessengerChangeResult{Changed: true, Mode: target}, nil
}

type settingsSandbox struct{ commands *settingsCommands }

func (s settingsSandbox) Get(context.Context, string, string) (session.Record, error) {
	return s.commands.sandbox, nil
}

func callbackFor(t *testing.T, r *room, label string) callbackQuery {
	t.Helper()
	for _, current := range []*menu{r.menu, r.form.menu, r.closing.menu} {
		if current == nil {
			continue
		}
		for key, option := range current.choices {
			if option.label == label {
				return callbackQuery{ID: key, Data: key, From: user{ID: testOwner}, Message: &message{
					ID: current.messageID, Date: 1, ThreadID: current.threadID, Chat: chat{ID: r.id, Type: chatSupergroup},
				}}
			}
		}
	}
	t.Fatalf("no %q callback in the current menu", label)
	return callbackQuery{}
}

func TestSelectionUsesShownValueAndLinkGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w, link := f.worker, f.links.link
		r := w.room(link.ChatID)
		f.source.current.Status = conversation.StatusActive
		f.source.current.Participants[0].Spec.Effort = "medium"
		commands := &settingsCommands{outputSource: f.source, selectionErr: &conversation.SelectionChangeRefusal{
			Code: "participant_turn_running", Message: "The participant has a running turn",
		}}
		w.service.deps.Conversations = commands
		agent, _ := agents.Lookup(agents.Codex)
		model := agent.Models[0]
		effort, _ := agent.Effort("high")
		target := linkedRoom{link: link, generation: *f.links.generation.Load()}
		w.openRoomModel(w.ctx, r, target, conversation.Primary)
		w.handleCallback(callbackFor(t, r, model.Label))
		w.handleCallback(callbackFor(t, r, effort.Label))
		f.source.current.Participants[0].Spec.Effort = "low"
		tap := callbackFor(t, r, "Save")
		w.handleCallback(tap)
		w.handleCallback(tap)
		if got := commands.selection; got.Role != conversation.Primary || got.Expected.Effort != "medium" || got.Effort != "high" {
			t.Fatalf("selection did not carry the shown value: %+v", got)
		}
		if len(f.posted) != 1 || len(f.edits) != 4 || f.edits[3].MessageID != r.form.card.id ||
			!strings.HasPrefix(f.edits[2].Text, "Saving the model and reasoning effort…") ||
			!strings.Contains(f.edits[3].Text, "The participant is running a turn.") {
			t.Fatalf("the original form did not show the refusal and fresh settings: %+v", f.edits)
		}
		t.Logf("Model form:\n%s\n\n%s\n\n%s\n\n%s", f.posted[0].Text, f.edits[0].Text, f.edits[1].Text, f.edits[2].Text)
		commands.selection = conversation.SelectionChangeRequest{}
		w.openRoomModel(w.ctx, r, target, conversation.Primary)
		w.handleCallback(callbackFor(t, r, model.Label))
		w.handleCallback(callbackFor(t, r, effort.Label))
		stale := callbackFor(t, r, "Save")
		generation := "replacement-link"
		f.links.generation.Store(&generation)
		w.handleCallback(stale)
		if commands.selection != (conversation.SelectionChangeRequest{}) {
			t.Fatal("a callback from an old link generation changed the selection")
		}
	})
}

func TestTelegramModelFormRetriesBackgroundWorkAndShowsSavedSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w, link := f.worker, f.links.link
		r := w.room(link.ChatID)
		f.source.current.Status = conversation.StatusActive
		pending := &conversation.SelectionChangeRefusal{Code: "checking_background_work"}
		commands := &settingsCommands{outputSource: f.source, selectionErrs: []error{pending, pending}}
		w.service.deps.Conversations = commands
		agent, _ := agents.Lookup(agents.Codex)
		model := agent.Models[0]
		target := linkedRoom{link, *f.links.generation.Load()}
		w.openRoomModel(w.ctx, r, target, conversation.Primary)
		w.handleCallback(callbackFor(t, r, model.Label))
		w.handleCallback(callbackFor(t, r, "High"))
		w.handleCallback(callbackFor(t, r, "Save"))
		if commands.selectionCalls != 3 || len(f.edits) != 4 || len(f.posted) != 1 ||
			f.edits[2].MessageID != f.edits[3].MessageID ||
			f.edits[3].Text != "Saved Codex · "+model.Label+" · High for the primary. It takes effect with the participant's next message." {
			t.Fatalf("model change did not settle on the same form: calls=%d edits=%+v", commands.selectionCalls, f.edits)
		}
		t.Logf("Model pending: %s", f.edits[2].Text)
		t.Logf("Model saved: %s", f.edits[3].Text)
	})
}

func TestMessengerProjectRequiresRepositoryAndUsesShownPosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w, link := f.worker, f.links.link
		r := w.room(link.ChatID)
		f.source.current.Status = conversation.StatusActive
		commands := &settingsCommands{outputSource: f.source, sandbox: session.Record{Messenger: true}}
		w.service.deps.Conversations = commands
		w.service.deps.Sandboxes = settingsSandbox{commands}
		target := linkedRoom{link: link, generation: *f.links.generation.Load()}
		r.form = controlView{target: target}
		w.chooseRoomMessenger(w.ctx, r, target, "")
		if r.form.menu != nil || f.count("This project requires a repository.", testGroup) != 1 {
			t.Fatal("Project was available without a repository")
		}
		commands.sandbox.RepositoryID = "42"
		w.chooseRoomMessenger(w.ctx, r, target, "")
		w.handleCallback(callbackFor(t, r, "Switch to This project"))
		if len(f.posted) != 1 || len(f.edits) != 2 || f.edits[0].MessageID != r.form.card.id ||
			f.edits[1].MessageID != r.form.card.id || !strings.Contains(f.edits[1].Text, "Messenger saved.") {
			t.Fatalf("Messenger did not edit its form in place: %+v", f.edits)
		}
		t.Logf("Messenger form:\n%s\n\n%s\n\n%s", f.posted[0].Text, f.edits[0].Text, f.edits[1].Text)
		if commands.messenger != [2]session.MessengerMode{session.MessengerProject, session.MessengerAll} {
			t.Fatalf("Messenger changed without the displayed position: %v", commands.messenger)
		}
	})
}
