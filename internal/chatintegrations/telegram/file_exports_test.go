package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

type exportFixture struct {
	open bool
	read func(string, conversation.FileExportRef, int64) ([]byte, error)
}

func (f *exportFixture) ChatFileDeliveryOpen(context.Context, string, string) (bool, error) {
	return f.open, nil
}

func (f *exportFixture) ReadChatFileExport(_ context.Context, owner string, ref conversation.FileExportRef, size int64) ([]byte, error) {
	return f.read(owner, ref, size)
}

func fileExportEvent() conversation.Event {
	return conversation.Event{Seq: 1, Type: conversation.EventAgentFileExport, Role: conversation.Primary,
		Data: map[string]any{"name": "report.txt", "size": int64(4)},
		FileExport: &conversation.FileExportRef{Provider: credentials.TelegramKind, Instance: idString(testBot), ChannelID: idString(testGroup),
			LinkGeneration: "first-generation", SessionID: "sandbox", RuntimeIncarnation: "incarnation",
			RelativePath: "output/report.txt", SHA256: "digest"},
	}
}

func TestTelegramFileExportExactAckHoldsCheckpointOnUncertainty(t *testing.T) {
	for _, scenario := range []string{"confirmed", "another chat", "lost ACK", "wrong document", "gone", "foreign provider", "old link", "closing at dispatch"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				event := fileExportEvent()
				switch scenario {
				case "foreign provider":
					event.FileExport.Provider = credentials.MattermostKind
				case "old link":
					event.FileExport.LinkGeneration = "older"
				}
				f := setupChatFixture(t, event, agentText(2, "after file"))
				f.source.current.SessionID = "sandbox"
				w := f.worker
				var reads, sends int
				exports := &exportFixture{open: true}
				exports.read = func(owner string, ref conversation.FileExportRef, size int64) ([]byte, error) {
					reads++
					if owner != "owner" || ref != *event.FileExport || size != 4 {
						t.Error("outgoing file did not use the exact event reference")
					}
					switch scenario {
					case "gone":
						return nil, conversation.ErrChatFileGone
					case "closing at dispatch":
						exports.open = false
					}
					return []byte("data"), nil
				}
				w.service.deps.Exports = exports
				w.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
						return f.request(r)
					}
					sends++
					checkDocumentRequest(t, r, false)
					result := message{ID: 72, Chat: chat{ID: testGroup}, Document: &document{fileID: fileID{ID: "uploaded"}}}
					switch scenario {
					case "another chat":
						result.Chat.ID = testOwner
					case "lost ACK":
						return nil, errors.New("transport disconnected")
					case "wrong document":
						result.Document = nil
					}
					return botOK(result)
				})
				sink := testOutputSink(f)
				err := testReader(f, sink).Run(t.Context(), delivery.Checkpoint{Generation: sink.generation, Seeded: true})
				wantReads, wantSends, wantSeq := 1, 1, uint64(2)
				switch scenario {
				case "foreign provider", "old link":
					wantReads, wantSends = 0, 0
				case "closing at dispatch", "gone":
					wantSends = 0
				case "another chat", "lost ACK", "wrong document":
					wantSeq = 0
				}
				if wantSeq == 0 {
					var blocked *delivery.Blocked
					if !errors.As(err, &blocked) || blocked.Outcome != delivery.Unconfirmed || blocked.Seq != 1 {
						t.Fatalf("ambiguous sendDocument result was not held: %v", err)
					}
				} else if err != nil || f.count("after file", testGroup) != 1 {
					t.Fatalf("subsequent event was not delivered: %v", err)
				}
				if reads != wantReads || sends != wantSends || f.links.seq.Load() != wantSeq {
					t.Fatalf("read %d, sent %d, checkpoint %d", reads, sends, f.links.seq.Load())
				}
				if scenario == "gone" {
					const gone = "The workspace file is no longer available for delivery."
					if f.count(gone, testGroup) != 1 {
						t.Fatal("a permanently unavailable file was skipped without a notice")
					}
					t.Logf("Telegram F06 unavailable: %s", gone)
				}
			})
		})
	}
}

func TestTelegramSlowDocumentExportConfirmsBeforeAdvancing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		size := 2 << 20
		event := fileExportEvent()
		event.Data["size"] = int64(size)
		f := setupChatFixture(t, event, agentText(2, "after file"))
		f.source.current.SessionID = "sandbox"
		f.worker.service.deps.Exports = &exportFixture{open: true, read: func(string, conversation.FileExportRef, int64) ([]byte, error) {
			return make([]byte, size), nil
		}}
		f.worker.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
				return f.request(r)
			}
			if !wait(r.Context(), requestTimeout+time.Second) {
				return nil, r.Context().Err()
			}
			if f.links.seq.Load() != 0 {
				t.Fatal("checkpoint advanced before sendDocument was confirmed")
			}
			return botOK(message{ID: 72, Chat: chat{ID: testGroup}, Document: &document{fileID: fileID{ID: "uploaded"}}})
		})
		sink := testOutputSink(f)
		err := testReader(f, sink).Run(t.Context(), delivery.Checkpoint{Generation: sink.generation, Seeded: true})
		if err != nil || f.links.seq.Load() != 2 || f.count("after file", testGroup) != 1 {
			t.Fatalf("slow export did not settle in order: %v, checkpoint %d", err, f.links.seq.Load())
		}
	})
}

func TestTelegramMarkedDocumentKeepsSizeBasedUploadBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 4 << 20
		event := fileExportEvent()
		event.Data["size"] = int64(size)
		f := setupChatFixture(t, event, agentText(2, "after file"))
		f.source.current.SessionID = "sandbox"
		f.worker.service.deps.Exports = &exportFixture{open: true, read: func(string, conversation.FileExportRef, int64) ([]byte, error) {
			return make([]byte, size), nil
		}}
		sends := 0
		acknowledged := false
		f.worker.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
				return f.request(r)
			}
			sends++
			if sends == 1 {
				return nil, errors.New("initial upload acknowledgment lost")
			}
			if !strings.HasPrefix(r.FormValue("caption"), possibleDuplicatePrefix) {
				t.Fatal("upload recovery omitted the duplicate mark")
			}
			defer r.MultipartForm.RemoveAll()
			if !wait(r.Context(), filePreparationTime+requestTimeout+time.Second) {
				return nil, r.Context().Err()
			}
			if f.links.seq.Load() != 0 {
				t.Fatal("checkpoint advanced before the upload acknowledgment")
			}
			acknowledged = true
			return botOK(message{ID: 72, Chat: chat{ID: testGroup}, Document: &document{fileID: fileID{ID: "uploaded"}}})
		})
		sink := testOutputSink(f)
		reader := testReader(f, sink)
		cp := delivery.Checkpoint{Generation: sink.generation, Seeded: true}
		var blocked *delivery.Blocked
		if err := reader.Run(t.Context(), cp); !errors.As(err, &blocked) || blocked.Outcome != delivery.Unconfirmed || blocked.Seq != 1 {
			t.Fatalf("initial upload did not leave an uncertain head: %v", err)
		}
		if err := reader.Run(t.Context(), cp); err != nil || sends != 2 || !acknowledged || f.links.seq.Load() != 2 || f.count("after file", testGroup) != 1 {
			t.Fatalf("slow marked upload was not confirmed: sends=%d ack=%t seq=%d err=%v", sends, acknowledged, f.links.seq.Load(), err)
		}
	})
}

func checkDocumentRequest(t *testing.T, request *http.Request, marked bool) {
	t.Helper()
	if err := request.ParseMultipartForm(session.MaxUploadBytes); err != nil {
		t.Fatal(err)
	}
	defer request.MultipartForm.RemoveAll()
	file, header, err := request.FormFile("document")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	const label = "Codex · GPT-6.1 Sol"
	captionPrefix := ""
	if marked {
		captionPrefix = possibleDuplicatePrefix
	}
	var entities []agentTextEntity
	if err := json.Unmarshal([]byte(request.FormValue("caption_entities")), &entities); err != nil ||
		len(entities) != 1 || entities[0] != (agentTextEntity{Type: "bold", Offset: textWidth(captionPrefix), Length: textWidth(label)}) {
		t.Fatalf("caption entities: %+v, %v", entities, err)
	}
	if err != nil || string(data) != "data" || header.Filename != "report.txt" ||
		request.FormValue("chat_id") != idString(testGroup) || request.FormValue("caption") != captionPrefix+label+"\n\nShared a file." {
		t.Error("multipart request did not identify the expected destination, role and verified bytes")
	}
}

type fileTargetLinks struct {
	*testLinks
	all []Link
}

func (f fileTargetLinks) TelegramLinks(context.Context, string, int64) ([]Link, error) {
	return f.all, nil
}

func TestTelegramFileTargetUsesBoundBotAndSeededLink(t *testing.T) {
	f := setupChatFixture(t)
	s := f.worker.service
	link := f.links.link
	s.deps.Exports = &exportFixture{}
	s.deps.Links = fileTargetLinks{testLinks: f.links, all: []Link{
		{OwnerID: "owner", BotID: testBot + 1, ChatID: testOwner, ConversationID: link.ConversationID}, link,
	}}
	want := conversation.FileExportRef{Provider: credentials.TelegramKind, Instance: idString(testBot), ChannelID: idString(testGroup),
		LinkGeneration: "first-generation"}
	got, maxSize, err := s.ResolveChatFileTarget(t.Context(), "owner", link.ConversationID)
	if !s.CanOfferChatFileTool("owner") || got != want || maxSize != session.MaxUploadBytes || err != nil {
		t.Fatalf("wrong exact target: %+v, %d, %v", got, maxSize, err)
	}
	twin := link
	twin.ChatID = testOwner
	s.deps.Links = fileTargetLinks{testLinks: f.links, all: []Link{link, twin}}
	if _, _, err := s.ResolveChatFileTarget(t.Context(), "owner", link.ConversationID); !errors.Is(err, conversation.ErrAmbiguousChatFileTarget) {
		t.Fatalf("multiple destinations were not rejected: %v", err)
	}
	s.deps.Links = fileTargetLinks{testLinks: f.links, all: []Link{link}}
	f.links.generation.Store(nil)
	if _, _, err := s.ResolveChatFileTarget(t.Context(), "owner", link.ConversationID); !errors.Is(err, conversation.ErrNoChatFileTarget) {
		t.Fatalf("missing link generation was usable: %v", err)
	}
}
