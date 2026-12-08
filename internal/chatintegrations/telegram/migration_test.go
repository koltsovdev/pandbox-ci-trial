package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const testSupergroup = testGroup - 100

func TestTelegramGroupMigrationServiceMessage(t *testing.T) {
	for _, migration := range []struct {
		name string
		data string
	}{
		{"from the basic group", `{"message_id":9,"chat":{"id":-1099511627778,"type":"group"},"migrate_to_chat_id":-1099511627878}`},
		{"from the supergroup", `{"message_id":9,"chat":{"id":-1099511627878,"type":"supergroup"},"migrate_from_chat_id":-1099511627778}`},
	} {
		t.Run(migration.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t, agentText(4, "pending"))
				w := f.worker
				f.links.seq.Store(3)
				f.links.statusMessageID.Store(22)
				f.source.current.SessionID = "sandbox"
				old := f.links.link
				r := w.room(testGroup)
				inFlight := make(chan struct{})
				w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/sendMessage") {
						var request sendMessage
						_ = json.NewDecoder(req.Body).Decode(&request)
						if request.ChatID == testGroup && strings.HasSuffix(request.Text, "\n\npending") {
							close(inFlight)
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						return botOK(message{ID: 40, Date: 1, Chat: chat{ID: request.ChatID}})
					}
					return f.request(req)
				})
				if err := w.followOutput(w.ctx, r, old); err != nil {
					t.Fatal(err)
				}
				<-inFlight
				f.ownerStatus = "left"
				var m message
				if err := json.Unmarshal([]byte(migration.data), &m); err != nil {
					t.Fatal(err)
				}
				w.handle(update{Message: &m})
				synctest.Wait()
				if f.links.link != old || f.links.statusMessageID.Load() != 22 {
					t.Fatal("a service message moved an unauthorized link")
				}

				f.ownerStatus = "member"
				w.checkLinkedChat(testGroup)
				moved := old
				moved.ChatID = testSupergroup
				cp, err := f.links.TelegramCheckpoint(w.ctx, moved)
				if err != nil || f.links.link != moved || cp.Seq != 3 || cp.Generation != "first-generation" ||
					f.links.statusMessageID.Load() != 0 {
					t.Fatalf("the move lost the exact link, checkpoint or status reset: %+v, %v", cp, err)
				}
				if len(f.commandWrites) != 2 {
					t.Fatalf("group migration did not set and clear scoped commands: %+v", f.commandWrites)
				}
				assertCommandWrite(t, f.commandWrites[0], "deleteMyCommands", testGroup, false)
				assertCommandWrite(t, f.commandWrites[1], "setMyCommands", testSupergroup, false)
				closer := &closeFixture{}
				w.service.deps.Closer, w.service.deps.CloseOps = closer, closer
				group := chat{ID: testSupergroup, Type: chatSupergroup}
				next := w.room(testSupergroup)
				<-next.output.Reader.Done
				if f.links.seq.Load() != 4 {
					t.Fatal("output did not automatically replay pending events in the new chat")
				}
				w.processMessage(message{ID: 11, Date: 2, Chat: group, From: &user{ID: testOwner}, Text: "/close"})
				pressMigrationControl(t, w, next, group, "Keep")
				if closer.answered != "keep" || f.links.link != (Link{}) {
					t.Fatal("Close did not unlink the migrated chat")
				}
			})
		})
	}
}

func pressMigrationControl(t *testing.T, w *worker, r *room, group chat, label string) {
	t.Helper()
	tap := callbackFor(t, r, label)
	tap.Message.Chat = group
	w.handleCallback(tap)
}

func TestTelegramGroupMigration400ReplaysPendingExport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		export := fileExportEvent()
		f := setupChatFixture(t, export, agentText(2, "after export"))
		w := f.worker
		f.source.current.SessionID = "sandbox"
		w.service.deps.Exports = &exportFixture{open: true, read: func(owner string, ref conversation.FileExportRef, size int64) ([]byte, error) {
			if owner != "owner" || ref != *export.FileExport || size != 4 {
				t.Error("the authorized export source changed during migration")
			}
			return []byte("data"), nil
		}}
		authorizeMove := make(chan struct{})
		var sent []string
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/getChatMember") && len(sent) == 1 {
				<-authorizeMove
			}
			if !strings.HasSuffix(req.URL.Path, "/sendDocument") {
				return f.request(req)
			}
			if err := req.ParseMultipartForm(1024); err != nil {
				t.Error(err)
				return nil, err
			}
			defer req.MultipartForm.RemoveAll()
			chatID := req.FormValue("chat_id")
			sent = append(sent, chatID)
			if chatID == idString(testGroup) {
				return botResponse(400, map[string]any{
					"ok": false, "error_code": 400, "description": "Bad Request: file must be non-empty",
					"parameters": map[string]any{"migrate_to_chat_id": testSupergroup},
				})
			}
			return botOK(message{ID: 8, Chat: chat{ID: testSupergroup}, Document: &document{fileID: fileID{ID: "uploaded"}}})
		})
		old := f.links.link
		if err := w.followOutput(w.ctx, w.room(testGroup), old); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pending := w.pendingChatMigration(testGroup)
		if f.links.seq.Load() != 0 || len(sent) != 1 || f.count("could not deliver conversation event", testGroup) != 0 ||
			!errors.Is(pending, chatMigrated{to: testSupergroup}) {
			t.Error("migration was not held at the pending export until the new chat was authorized")
		}
		if result := fileExportResult(pending); result.Outcome != delivery.Refused || result.Permanent {
			t.Error("a migration response was classified as a permanent file refusal")
		}
		close(authorizeMove)
		time.Sleep(2 * groupWriteInterval)
		synctest.Wait()
		if f.links.link.ChatID != testSupergroup || f.links.seq.Load() != 2 || len(sent) != 2 || sent[1] != idString(testSupergroup) ||
			f.count("after export", testSupergroup) != 1 || f.count("after export", testGroup) != 0 || w.room(testSupergroup).deliveryDelay.Load() != nil {
			t.Fatalf("the pending export and next event did not follow the migrated link: chat %d, seq %d, posts %v",
				f.links.link.ChatID, f.links.seq.Load(), sent)
		}
	})
}

func TestTelegramGroupMigration400OnDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "pending"))
		w := f.worker
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/getChatMember") {
				var input struct {
					ChatID int64 `json:"chat_id"`
					UserID int64 `json:"user_id"`
				}
				if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
					return nil, err
				}
				if input.ChatID == testGroup {
					return botResponse(400, map[string]any{
						"ok": false, "error_code": 400,
						"parameters": map[string]any{"migrate_to_chat_id": testSupergroup},
					})
				}
				return botOK(chatMember{User: user{ID: input.UserID}, Status: "administrator"})
			}
			return f.request(req)
		})
		w.checkLinkedChat(testGroup)
		time.Sleep(groupWriteInterval)
		synctest.Wait()
		if f.links.link.ChatID != testSupergroup || f.links.seq.Load() != 1 || f.count("pending", testSupergroup) != 1 || f.count("pending", testGroup) != 0 {
			t.Fatalf("membership discovery did not redirect delivery to the supergroup: chat %d, seq %d, posts %+v",
				f.links.link.ChatID, f.links.seq.Load(), f.posted)
		}
	})
}

type occupiedMigrationLinks struct{ *testLinks }

func (s occupiedMigrationLinks) TelegramLink(ctx context.Context, owner string, botID, chatID int64) (Link, error) {
	if chatID == testSupergroup {
		return Link{OwnerID: owner, BotID: botID, ChatID: chatID, ConversationID: "another-room"}, nil
	}
	return s.testLinks.TelegramLink(ctx, owner, botID, chatID)
}

func TestTelegramMigrationDiagnosesQueuedOwnerInputPrivately(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ownerLeft  bool
		occupied   bool
		diagnostic string
	}{
		{name: "verified move"},
		{name: "refused", ownerLeft: true, diagnostic: "could not confirm access to the new group"},
		{name: "occupied", occupied: true, diagnostic: "new group already has a Pandbox room"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				if tc.ownerLeft {
					f.ownerStatus = "left"
				}
				if tc.occupied {
					w.service.deps.Links = occupiedMigrationLinks{f.links}
				}
				group := chat{ID: testGroup, Type: chatGroup}
				settled := 0
				w.handle(update{Message: &message{ID: 10, Chat: group, MigrateToChatID: testSupergroup},
					settled: func() { settled++ }})
				w.handle(update{Message: &message{
					ID: 11, Chat: group, From: &user{ID: testOwner}, Text: "queued before the move",
				}, settled: func() { settled++ }})
				time.Sleep(3 * time.Second)
				synctest.Wait()
				wantChat := testSupergroup
				if tc.diagnostic != "" {
					wantChat = testGroup
					if f.count(tc.diagnostic, testOwner) != 1 {
						t.Errorf("owner did not receive the migration refusal %q", tc.diagnostic)
					}
				}
				if settled != 2 || f.links.link.ChatID != wantChat || len(f.source.inputs) != 0 {
					t.Fatalf("settled %d, linked chat %d, dispatched inputs %+v", settled, f.links.link.ChatID, f.source.inputs)
				}
				if f.count("Pandbox could not send this message because the Telegram group moved.", testOwner) != 1 || f.count("Pandbox could not send this message because the Telegram group moved.", testGroup) != 0 ||
					f.count("Pandbox could not send this message because the Telegram group moved.", testSupergroup) != 0 {
					t.Fatal("the refused input was not identified privately")
				}
			})
		})
	}
}
