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

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

type uploadFunc func(context.Context, string, string, string, []byte) (string, error)

func (upload uploadFunc) UploadFile(ctx context.Context, owner, sessionID, name string, data []byte) (string, error) {
	return upload(ctx, owner, sessionID, name, data)
}

func attachmentUpdate(id int64, group string) update {
	return update{Message: &message{
		ID: id, Chat: chat{ID: testGroup, Type: chatSupergroup}, From: &user{ID: testOwner},
		MediaGroup: group, Document: &document{fileID: fileID{ID: "telegram-file"}, Name: "..\\résumé.txt"},
	}}
}

func attachmentFixture(t *testing.T) (*chatFixture, *[]string, *[]string) {
	t.Helper()
	f := setupChatFixture(t)
	f.source.current.Status = conversation.StatusActive
	f.source.current.SessionID = "current-sandbox"
	var downloads, uploads []string
	w := f.worker
	w.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/bot" + botToken + "/getFile":
			var request struct {
				ID string `json:"file_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			downloads = append(downloads, request.ID)
			return botOK(map[string]any{"file_id": request.ID, "file_size": 4, "file_path": "documents/a.txt"})
		case "/file/bot" + botToken + "/documents/a.txt":
			return &http.Response{StatusCode: http.StatusOK, ContentLength: 4, Body: io.NopCloser(strings.NewReader("data"))}, nil
		default:
			return f.request(r)
		}
	})
	w.service.deps.Attachments = uploadFunc(func(_ context.Context, owner, sandbox, name string, data []byte) (string, error) {
		if owner != "owner" || sandbox != "current-sandbox" || string(data) != "data" {
			t.Errorf("wrong sandbox or bytes: owner=%q sandbox=%q size=%d", owner, sandbox, len(data))
		}
		uploads = append(uploads, name)
		return session.AttachmentPath(name), nil
	})
	return f, &downloads, &uploads
}

func TestTelegramAlbumCombinesDocumentPhotoAndCaption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, downloads, uploads := attachmentFixture(t)
		first := attachmentUpdate(12, "album1")
		first.Message.Caption = "review these"
		f.worker.handle(first)
		time.Sleep(albumQuietWindow / 2)
		second := attachmentUpdate(13, "album1")
		second.Message.Document = nil
		second.Message.Photo = []photo{
			{fileID: fileID{ID: "large"}, Width: 800, Height: 600},
			{fileID: fileID{ID: "small"}, Width: 80, Height: 60},
		}
		f.worker.handle(second)
		synctest.Wait()
		room := f.worker.room(testGroup)
		room.mu.Lock()
		early := len(f.source.inputs) != 0 || len(*downloads) != 0
		room.mu.Unlock()
		if early {
			t.Fatal("album was processed before its quiet window")
		}
		time.Sleep(albumQuietWindow + time.Millisecond)
		synctest.Wait()
		if len(f.source.inputs) != 1 || len(*downloads) != 2 || len(*uploads) != 2 || (*downloads)[1] != "large" {
			t.Fatalf("wrong album result: %d inputs, downloads %v, uploads %v", len(f.source.inputs), *downloads, *uploads)
		}
		input := f.source.inputs[0]
		if input.Text != "review these" || input.To != conversation.Primary || !strings.HasSuffix(input.IdempotencyKey, ":album:album1") ||
			len(input.Attachments) != 2 || input.Attachments[0] != (*uploads)[0] || input.Attachments[1] != (*uploads)[1] ||
			!strings.HasSuffix(input.Attachments[0], "-résumé.txt") || !strings.HasSuffix(input.Attachments[1], "-photo.jpg") {
			t.Fatalf("wrong conversation message: %+v", input)
		}
	})
}

func TestTelegramAlbumCountLimitAndNotice(t *testing.T) {
	for _, tooMany := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f, downloads, _ := attachmentFixture(t)
			count := conversation.MaxMessageAttachments
			if tooMany {
				count++
			}
			for i := 1; i <= count; i++ {
				f.worker.handle(attachmentUpdate(int64(i), "album"))
			}
			time.Sleep(albumQuietWindow)
			synctest.Wait()
			if tooMany {
				if len(*downloads) != 0 || len(f.source.inputs) != 0 || len(f.posted) != 1 ||
					f.posted[0].Reply == nil || f.posted[0].Reply.MessageID != 1 ||
					!strings.Contains(f.posted[0].Text, "A message can include at most 10 files.") {
					t.Fatalf("too many files did not get an exact source reply: %+v", f.posted)
				}
				t.Logf("File count refusal: %s", f.posted[0].Text)
			} else if len(*downloads) != count || len(f.source.inputs) != 1 || len(f.source.inputs[0].Attachments) != count {
				t.Fatalf("ten files should be accepted: downloads %d, inputs %d", len(*downloads), len(f.source.inputs))
			}
		})
	}
}

func TestTelegramAlbumKeepsCaptionAndGoodFilesAfterPerFileRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, downloads, uploads := attachmentFixture(t)
		first := attachmentUpdate(12, "album")
		first.Message.Caption = "Review these reports"
		first.Message.Document.Name = "oversize.txt"
		over := int64(session.MaxUploadBytes + 1)
		first.Message.Document.Size = &over
		second := attachmentUpdate(13, "album")
		third := attachmentUpdate(14, "album")
		third.Message.Document = nil
		third.Message.Sticker = &document{}
		for _, item := range []update{first, second, third} {
			f.worker.handle(item)
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if len(f.source.inputs) != 1 || f.source.inputs[0].Text != first.Message.Caption ||
			len(*downloads) != 1 || len(*uploads) != 1 || len(f.source.inputs[0].Attachments) != 1 {
			t.Fatalf("a refused file discarded a good file or the caption: %+v", f.source.inputs)
		}
		if len(f.posted) != 2 || f.posted[0].Reply == nil || f.posted[1].Reply == nil ||
			f.posted[0].Reply.MessageID != 12 || f.posted[1].Reply.MessageID != 14 ||
			f.posted[0].Text != "\"oversize.txt\" was not sent: it is larger than 10 MiB. Resend a smaller attachment or upload a smaller file in Pandbox." ||
			f.posted[1].Text != "File 3 was not sent: Pandbox could not verify the Telegram file. Resend the attachment or upload it in Pandbox." {
			t.Fatalf("wrong file replies: %+v", f.posted)
		}
		t.Logf("Mixed album refusal payloads: %s | %s", f.posted[0].Text, f.posted[1].Text)
	})
}

func TestTelegramAlbumWithSandboxUploadRefusalDoesNotSendCaption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, _ := attachmentFixture(t)
		var uploads int
		f.worker.service.deps.Attachments = uploadFunc(func(context.Context, string, string, string, []byte) (string, error) {
			uploads++
			return "", session.ErrInvalidInput
		})
		first := attachmentUpdate(12, "album")
		first.Message.Caption = "Review these reports"
		var settled int
		for _, item := range []update{first, attachmentUpdate(13, "album"), attachmentUpdate(14, "album")} {
			item.settled = func() { settled++ }
			f.worker.handle(item)
		}
		time.Sleep(roomUpdateBudget)
		synctest.Wait()
		if settled != 3 || uploads != roomUpdateTries || len(f.source.inputs) != 0 {
			t.Fatalf("sandbox-wide refusal was split: settled=%d, uploads=%d, inputs=%+v", settled, uploads, f.source.inputs)
		}
		if len(f.posted) != 1 || f.posted[0].Reply == nil || f.posted[0].Reply.MessageID != 12 ||
			!strings.Contains(f.posted[0].Text, "the sandbox cannot accept files right now. Your message was not sent to the agent.") {
			t.Fatalf("expected one album refusal to the source: %+v", f.posted)
		}
	})
}

func TestTelegramFileCaptionCommandSkipsFilePreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, downloads, _ := attachmentFixture(t)
		for _, album := range []string{"", "album"} {
			event := attachmentUpdate(11, album)
			event.Message.Caption = " /StAtUs "
			f.worker.handle(event)
			if album != "" {
				f.worker.handle(attachmentUpdate(12, album))
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
		}
		if f.count("Codex Session Info", testGroup) != 2 || len(*downloads) != 0 || len(f.source.inputs) != 0 {
			t.Fatalf("exact caption commands did not bypass files: %+v", f.posted)
		}
	})
}

func TestTelegramAttachmentAuthorizesBeforeGetFile(t *testing.T) {
	for _, name := range []string{"foreign user", "anonymous", "owner left", "stale generation", "unlinked", "too large"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, downloads, uploads := attachmentFixture(t)
				item := attachmentUpdate(12, "")
				switch name {
				case "foreign user":
					item.Message.From.ID++
				case "anonymous":
					item.Message.SenderChat = &item.Message.Chat
				case "owner left":
					f.ownerStatus = "left"
				case "stale generation":
					checks := 0
					f.ownerProbe = func() (*http.Response, error) {
						checks++
						if checks == 2 {
							generation := "recreated"
							f.links.generation.Store(&generation)
						}
						return nil, nil
					}
				case "unlinked":
					f.links.link = Link{}
				case "too large":
					size := int64(session.MaxUploadBytes + 1)
					item.Message.Document.Size = &size
				}
				f.worker.handle(item)
				time.Sleep(groupWriteInterval)
				synctest.Wait()
				if len(*downloads) != 0 || len(*uploads) != 0 || len(f.source.inputs) != 0 {
					t.Fatalf("unauthorized/oversized input reached Telegram download or the agent")
				}
			})
		})
	}
}

func TestTelegramAttachmentDownloadValidatesSizeAndSource(t *testing.T) {
	for _, tc := range []struct {
		name, id, path string
		status, size   int
		wantGet        bool
		want           error
	}{
		{"maximum", "file", "photos/large.jpg", 200, session.MaxUploadBytes, true, nil},
		{"stream over limit", "file", "photos/large.jpg", 200, session.MaxUploadBytes + 1, true, errAttachmentSize},
		{"wrong file ID", "other", "photos/large.jpg", 200, 4, false, errAttachmentSource},
		{"path traversal", "file", "../bot" + botToken, 200, 4, false, errAttachmentSource},
		{"encoded traversal", "file", "photos/%2e%2e", 200, 4, false, errAttachmentSource},
		{"redirect", "file", "photos/large.jpg", 302, 0, true, errAttachmentSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(botToken)
			get := false
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return botOK(map[string]any{"file_id": tc.id, "file_path": tc.path})
				}
				get = true
				if r.URL.Host != "api.telegram.org" || r.URL.Path != "/file/bot"+botToken+"/photos/large.jpg" {
					t.Error("file request escaped the configured file origin")
				}
				return &http.Response{StatusCode: tc.status, ContentLength: -1, Header: http.Header{"Location": {"https://example.invalid"}},
					Body: io.NopCloser(strings.NewReader(strings.Repeat("x", tc.size)))}, nil
			})
			data, err := c.downloadAttachment(t.Context(), attachment{fileID: fileID{ID: "file"}}, func(context.Context) error { return nil })
			if !errors.Is(err, tc.want) || get != tc.wantGet || err != nil && strings.Contains(err.Error(), botToken) ||
				tc.want == nil && len(data) != tc.size {
				t.Fatalf("size %d, download %v, result %v", len(data), get, err)
			}
		})
	}
}

type timedInputSource struct{ *outputSource }

func (s timedInputSource) SendMessage(ctx context.Context, _ conversation.SendRequest) (conversation.Message, error) {
	<-ctx.Done()
	return conversation.Message{}, ctx.Err()
}

func TestTelegramAttachmentTimeoutStillNotifies(t *testing.T) {
	for _, stage := range []string{"preparation", "acceptance"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, _, _ := attachmentFixture(t)
				item := attachmentUpdate(1, "")
				size := int64(4)
				item.Message.Document.Size = &size
				const resend = "Resend the attachment or upload it in Pandbox."
				waitFor := resend
				if stage == "preparation" {
					f.worker.service.deps.Attachments = uploadFunc(func(ctx context.Context, _, _, _ string, _ []byte) (string, error) {
						<-ctx.Done()
						return "", ctx.Err()
					})
				} else {
					f.worker.service.deps.Conversations = timedInputSource{f.source}
					waitFor = "Check its delivery in Pandbox before resending."
				}
				start := time.Now()
				f.worker.processMessage(*item.Message)
				if elapsed := time.Since(start); elapsed > roomUpdateBudget+fileTransferAllowance(size)+time.Second {
					t.Fatalf("the %s retry renewed the attachment episode: %s", stage, elapsed)
				}
				if len(f.source.inputs) != 0 || f.count(waitFor, testGroup) != 1 ||
					stage == "acceptance" && f.count(resend, testGroup) != 0 {
					t.Fatalf("expired %s did not post a notice", stage)
				}
			})
		})
	}
}

func TestTelegramAttachmentCooldownDoesNotRenewWorkBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, _ := attachmentFixture(t)
		item := attachmentUpdate(1, "")
		size := int64(4)
		item.Message.Document.Size = &size
		c := f.worker.client.http
		original := c.Transport
		probes := 0
		c.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(req.URL.Path, "/getFile"):
				probes++
				if probes > 1 {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				time.Sleep(requestTimeout - time.Second)
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/documents/a.txt"):
				time.Sleep(requestTimeout - time.Second)
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": {"5"}},
					Body:       http.NoBody,
				}, nil
			}
			return original.RoundTrip(req)
		})
		start := time.Now()
		if !f.worker.processMessage(*item.Message) {
			t.Fatal("the timed out input did not settle")
		}
		want := roomUpdateBudget + fileTransferAllowance(size) + 5*time.Second
		if elapsed := time.Since(start); elapsed != want || probes != roomUpdateTries || len(f.source.inputs) != 0 {
			t.Fatalf("elapsed=%s probes=%d inputs=%d, want %s, %d probes and no admission", elapsed, probes, len(f.source.inputs), want, roomUpdateTries)
		}
		if f.count("Resend the attachment or upload it in Pandbox.", testGroup) != 1 {
			t.Fatal("timed out transfer did not tell the owner how to deliver it")
		}
	})
}

func TestTelegramSlowAlbumCanFinishAfterRoomActionBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.source.current.Status, f.source.current.SessionID = conversation.StatusActive, "sandbox"
		size := int64(2 << 20)
		contents := strings.Repeat("x", int(size))
		f.worker.client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/bot" + botToken + "/getFile":
				return botOK(map[string]any{"file_id": "telegram-file", "file_size": size, "file_path": "documents/a.txt"})
			case "/file/bot" + botToken + "/documents/a.txt":
				if !wait(r.Context(), requestTimeout+time.Second) {
					return nil, r.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, ContentLength: size, Body: io.NopCloser(strings.NewReader(contents))}, nil
			default:
				return f.request(r)
			}
		})
		var uploads int
		f.worker.service.deps.Attachments = uploadFunc(func(_ context.Context, _, sandbox, name string, data []byte) (string, error) {
			if sandbox != "sandbox" || int64(len(data)) != size {
				t.Fatal("did not upload the complete file to the resolved sandbox")
			}
			uploads++
			return name, nil
		})
		items := make([]message, 3)
		for i := range items {
			items[i] = *attachmentUpdate(int64(i+1), "slow-album").Message
			items[i].Document.Size = &size
		}
		started := time.Now()
		f.worker.processMessage(items[0], items[1:]...)
		if uploads != len(items) || len(f.source.inputs) != 1 || time.Since(started) <= roomActionTimeout {
			t.Fatalf("slow album did not reach the agent: uploads=%d, messages=%d, elapsed=%v", uploads, len(f.source.inputs), time.Since(started))
		}
	})
}

func TestTelegramFileCaptionCommandUsesVerifiedReplyRole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, downloads, _ := attachmentFixture(t)
		w := f.worker
		started := time.Now().Add(-time.Minute)
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, State: conversation.AgentWorking, TurnID: "peer-turn", TurnStartedAt: &started,
		})
		testOutputSink(f).rememberAgentPost(91, conversation.Peer)
		event := attachmentUpdate(21, "")
		event.Message.Date = time.Now().Unix()
		event.Message.Caption = "/cancel"
		event.Message.ReplyTo = &repliedMessage{ID: 91}
		<-dispatchRoomCommand(w, *event.Message)
		if len(*downloads) != 0 || len(f.source.inputs) != 0 || len(f.source.ops) != 1 ||
			f.source.ops[0].Role != conversation.Peer || f.source.ops[0].ExpectedTurnID != "peer-turn" {
			t.Fatalf("caption command was not addressed to the verified Peer before attachment processing: %+v", f.source.ops)
		}
	})
}
