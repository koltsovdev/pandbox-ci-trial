package telegram

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramFileRefusalAdvancesOnlyAfterConfirmedNotice(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		description    string
		parameters     map[string]any
		empty, bare    bool
		loseNotice     bool
		wantNotice     bool
		wantCheckpoint uint64
	}{
		{name: "empty", empty: true, status: 400, description: "Bad Request: file must be non-empty", wantNotice: true, wantCheckpoint: 2},
		{name: "provider empty refusal", status: 400, description: "Bad Request: file must be non-empty", wantNotice: true, wantCheckpoint: 2},
		{name: "provider missing document", status: 400, description: "Bad Request: there is no document in the request", wantNotice: true, wantCheckpoint: 2},
		{name: "provider payload too large", status: 413, wantNotice: true, wantCheckpoint: 2},
		{name: "lost notice", status: 400, description: "Bad Request: file must be non-empty", wantNotice: true, loseNotice: true},
		{name: "migration", status: 400, description: "Bad Request: group chat was upgraded to a supergroup chat",
			parameters: map[string]any{"migrate_to_chat_id": testGroup - 20}},
		{name: "migration takes precedence", status: 400, description: "Bad Request: file must be non-empty",
			parameters: map[string]any{"migrate_to_chat_id": testGroup - 20}},
		{name: "malformed migration ID", status: 400, description: "Bad Request: file must be non-empty",
			parameters: map[string]any{"migrate_to_chat_id": 0}},
		{name: "null migration ID", status: 400, description: "Bad Request: file must be non-empty",
			parameters: map[string]any{"migrate_to_chat_id": nil}},
		{name: "permission", status: 403, description: "Forbidden: bot is not a member"},
		{name: "unknown payload description", status: 400, description: "Bad Request: file must be non-empty or the chat was upgraded"},
		{name: "unconfirmed backend response", status: 502, description: "Bad Request: file must be non-empty"},
		{name: "unconfirmed bare 413", status: 413, bare: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				event := fileExportEvent()
				data := []byte("data")
				if tc.empty {
					data = nil
					event.Data["size"] = int64(0)
				}
				f := setupChatFixture(t, event, agentText(2, "after file"))
				f.source.current.SessionID = "sandbox"
				reads, sends, notices := 0, 0, 0
				f.worker.service.deps.Exports = &exportFixture{open: true, read: func(string, conversation.FileExportRef, int64) ([]byte, error) {
					reads++
					return data, nil
				}}
				f.worker.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if tc.parameters != nil && strings.HasSuffix(r.URL.Path, "/getChatMember") {
						var member struct {
							ChatID int64 `json:"chat_id"`
							UserID int64 `json:"user_id"`
						}
						if err := json.NewDecoder(r.Body).Decode(&member); err != nil {
							return nil, err
						}
						status := memberAdministrator
						if member.ChatID != testGroup {
							// Keep the move pending so this test isolates the refusal.
							status = "left"
						}
						return botOK(chatMember{User: user{ID: member.UserID}, Status: status})
					}
					if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
						return f.request(r)
					}
					sends++
					if tc.bare {
						return botResponse(tc.status, "upstream refused a request")
					}
					return botResponse(tc.status, map[string]any{"ok": false, "error_code": tc.status,
						"description": tc.description, "parameters": tc.parameters})
				})
				f.reply = func(input sendMessage) (*http.Response, error) {
					if strings.HasPrefix(input.Text, "Telegram refused the attachment") {
						notices++
						if f.links.seq.Load() != 0 {
							t.Error("checkpoint advanced before the refusal notice was confirmed")
						}
						if tc.loseNotice {
							return nil, errors.New("lost notice acknowledgement")
						}
						if tc.status == http.StatusRequestEntityTooLarge {
							const sizeRefusal = "Telegram refused the attachment because it exceeds its size limit."
							if input.Text != sizeRefusal {
								t.Errorf("size refusal = %q", input.Text)
							}
							t.Logf("Telegram F06 size: %s", input.Text)
						}
					}
					return nil, nil
				}
				sink := testOutputSink(f)
				err := testReader(f, sink).Run(t.Context(), delivery.Checkpoint{Generation: sink.generation, Seeded: true})
				if tc.wantCheckpoint == 0 {
					var blocked *delivery.Blocked
					if !errors.As(err, &blocked) || blocked.Seq != 1 || f.count("after file", testGroup) != 0 {
						t.Fatalf("failure must hold the checkpoint and later text: %v", err)
					}
				} else if err != nil || f.count("after file", testGroup) != 1 {
					t.Fatalf("later text did not follow the confirmed notice: %v", err)
				}
				wantDownloads := 1
				if tc.empty {
					wantDownloads = 0
				}
				if f.links.seq.Load() != tc.wantCheckpoint || notices > 1 || (notices == 1) != tc.wantNotice ||
					sends != wantDownloads || reads != wantDownloads {
					t.Fatalf("checkpoint=%d notices=%d sends=%d reads=%d", f.links.seq.Load(), notices, sends, reads)
				}
			})
		})
	}
}
