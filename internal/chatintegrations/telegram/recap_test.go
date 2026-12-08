package telegram

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

type recapCommandStore struct {
	record session.Record
	calls  int
}

func (s *recapCommandStore) Get(context.Context, string, string) (session.Record, error) {
	return s.record, nil
}

func (s *recapCommandStore) SetRecapEnabled(_ context.Context, owner, id string, expected int64, value bool) (session.Record, error) {
	if owner != "owner" || id != s.record.ID {
		return session.Record{}, session.ErrInvalidInput
	}
	s.calls++
	if expected != s.record.RecapSettingRevision {
		return s.record, recap.ErrRevisionConflict
	}
	s.record.RecapEnabled = &value
	s.record.RecapSettingRevision++
	return s.record, nil
}

func setupRecapCommand(t *testing.T, sessionID string) (*chatFixture, *recapCommandStore) {
	t.Helper()
	off := false
	sandboxes := &recapCommandStore{record: session.Record{ID: sessionID, LaunchMode: session.LaunchHeadless, RecapEnabled: &off}}
	f := setupChatFixture(t)
	f.worker.service.deps.Sandboxes = sandboxes
	f.source.current.Status, f.source.current.SessionID = conversation.StatusActive, sessionID
	return f, sandboxes
}

func TestTelegramRecapTogglesImmediatelyAndDeduplicates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, sandboxes := setupRecapCommand(t, "sandbox")
		m := telegramCommand(23, time.Now(), " /ReCaP ")
		m.From.ID = testOwner + 1
		<-dispatchRoomCommand(f.worker, m)
		if sandboxes.calls != 0 || len(f.posted) != 0 {
			t.Fatal("a non-owner changed recap")
		}
		m.From.ID = testOwner
		<-dispatchRoomCommand(f.worker, m)
		if sandboxes.calls != 1 || !recap.Enabled(sandboxes.record.RecapEnabled) ||
			f.count("Recap on for this session. It shows in Pandbox web.", testGroup) != 1 || f.posted[0].Keyboard != nil {
			t.Fatalf("the command did not turn recap on immediately: %+v", f.posted)
		}
		<-dispatchRoomCommand(f.worker, m)
		if sandboxes.calls != 1 || !recap.Enabled(sandboxes.record.RecapEnabled) || f.count("", testGroup) != 1 {
			t.Fatal("a replay changed recap or sent a second reply")
		}
		m.ID++
		<-dispatchRoomCommand(f.worker, m)
		if sandboxes.calls != 2 || recap.Enabled(sandboxes.record.RecapEnabled) ||
			f.count("Recap off for this session.", testGroup) != 1 {
			t.Fatal("a fresh command did not turn recap off")
		}
		f.worker.useStatusCardMode(credentials.ChannelHeaderFull)
		m.ID++
		<-dispatchRoomCommand(f.worker, m)
		if sandboxes.calls != 3 || f.count("The summary appears in the pinned status card when it is ready.", testGroup) != 1 {
			t.Fatalf("full mode did not explain where recap appears: %+v", f.posted)
		}
		m.ID++
		m.IsTopic = true
		<-dispatchRoomCommand(f.worker, m)
		if sandboxes.calls != 3 || len(f.source.inputs) != 0 || f.count(roomCommandUsage, testGroup) != 1 {
			t.Fatal("a topic message changed recap instead of going to the agent")
		}
		t.Logf("Recap payloads: %s | %s | %s", f.posted[0].Text, f.posted[1].Text, f.posted[2].Text)
	})
}

func TestTelegramRecapFencesRetainedCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		linkedAt := time.Now().Truncate(time.Second).Add(500 * time.Millisecond)
		retained := telegramCommand(20, linkedAt.Add(-time.Second), "/recap")
		previous, oldSettings := setupRecapCommand(t, "original-sandbox")
		previous.links.linkedAt = linkedAt.Add(-time.Minute)
		<-dispatchRoomCommand(previous.worker, retained)
		if oldSettings.calls != 1 || !recap.Enabled(oldSettings.record.RecapEnabled) {
			t.Fatal("the original room did not accept the command")
		}
		previous.worker.cancel()
		previous.worker.tasks.Wait()

		f, sandboxes := setupRecapCommand(t, "replacement-sandbox")
		f.links.link.ConversationID = "replacement-room"
		f.source.current.ID = f.links.link.ConversationID
		generation := "replacement-generation"
		f.links.generation.Store(&generation)
		f.links.linkedAt = linkedAt
		<-dispatchRoomCommand(f.worker, retained)
		if sandboxes.calls != 0 || f.count("", testGroup) != 0 || len(f.source.inputs) != 0 {
			t.Fatal("a command predating the link reached the replacement room")
		}
		first := attachmentUpdate(21, "retained-album").Message
		first.Date, first.Caption = retained.Date, ""
		last := attachmentUpdate(22, "retained-album").Message
		last.Date, last.Caption = linkedAt.Add(time.Second).Unix(), "/recap"
		if !f.worker.processMessage(*first, *last) {
			t.Fatal("the retained album did not settle")
		}
		if sandboxes.calls != 0 || f.count("", testGroup) != 0 || len(f.source.inputs) != 0 {
			t.Fatal("the album ignored the date of its oldest message")
		}
		<-dispatchRoomCommand(f.worker, telegramCommand(23, linkedAt, "/recap"))
		if sandboxes.calls != 0 || f.count("Send /recap again", testGroup) != 1 || len(f.source.inputs) != 0 {
			t.Fatal("a command in the link's creation second was not fenced with a retry hint")
		}
		<-dispatchRoomCommand(f.worker, telegramCommand(24, linkedAt.Add(time.Second), "/recap"))
		if sandboxes.calls != 1 || !recap.Enabled(sandboxes.record.RecapEnabled) {
			t.Fatal("a fresh command did not toggle recap")
		}
	})
}
