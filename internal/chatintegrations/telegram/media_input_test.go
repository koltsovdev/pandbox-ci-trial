package telegram

import (
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestTelegramNativeMediaUsesVerifiedFileAndCaption(t *testing.T) {
	for _, kind := range []string{"voice", "video", "video_note", "audio", "animation"} {
		for _, chatKind := range []string{chatPrivate, chatSupergroup} {
			t.Run(kind+"/"+chatKind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f, downloads, uploads := attachmentFixture(t)
					chatID := testGroup
					if chatKind == chatPrivate {
						chatID = testOwner
					}
					f.links.link.ChatID = chatID
					f.worker.handle(mediaUpdate(t, kind, chatKind, chatID, testOwner))
					synctest.Wait()
					if !slices.Equal(*downloads, []string{"test-media"}) || len(*uploads) != 1 ||
						len(f.source.inputs) != 1 || f.source.inputs[0].Text != "Review this file" ||
						!slices.Equal(f.source.inputs[0].Attachments, *uploads) {
						t.Fatalf("wrong %s delivery: downloads=%v, uploads=%v, inputs=%+v", kind, *downloads, *uploads, f.source.inputs)
					}
				})
			})
		}
	}
}

func TestTelegramMediaRequiresAnAuthorizedSource(t *testing.T) {
	for _, denied := range []string{"foreign sender", "anonymous sender", "owner removed from group", "bot removed from group"} {
		t.Run(denied, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, downloads, _ := attachmentFixture(t)
				event := mediaUpdate(t, "voice", chatSupergroup, testGroup, testOwner)
				event.Message.Chat.Title = "Release engineering"
				switch denied {
				case "foreign sender":
					event.Message.From.ID++
				case "anonymous sender":
					event.Message.SenderChat = &event.Message.Chat
				case "owner removed from group":
					f.ownerStatus = "left"
				case "bot removed from group":
					f.groupStatus = "left"
				}
				f.worker.handle(event)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if f.count("", testGroup) != 0 || len(f.source.inputs) != 0 || len(*downloads) != 0 {
					t.Fatal("unauthorized media was read, sent, or replied to in the group")
				}
				hasNotice := f.count("Message in “Release engineering”.", testOwner) == 1
				shouldNotify := denied == "owner removed from group" || denied == "bot removed from group"
				if hasNotice != shouldNotify {
					t.Fatalf("wrong private notice: %+v", f.posted)
				}
			})
		})
	}
}

func mediaUpdate(t *testing.T, kind, chatKind string, chatID, userID int64) update {
	t.Helper()
	m := map[string]any{
		"message_id": 100, "chat": chat{ID: chatID, Type: chatKind}, "from": user{ID: userID},
		kind: map[string]string{"file_id": "test-media"},
	}
	if kind != "sticker" {
		m["caption"] = "Review this file"
	}
	if kind == "animation" {
		m["document"] = map[string]string{"file_id": "compatibility-document", "file_name": "a.gif"}
	}
	wire, err := json.Marshal(map[string]any{"message": m})
	if err != nil {
		t.Fatal(err)
	}
	var event update
	if err := json.Unmarshal(wire, &event); err != nil {
		t.Fatal(err)
	}
	return event
}
