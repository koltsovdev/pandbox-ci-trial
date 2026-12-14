package telegram

import (
	"encoding/json"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramRetainedInputCannotEnterReplacementLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := time.Now().Truncate(time.Second)
		setPair := func(f *chatFixture) {
			f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
				Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
			})
		}
		previous := setupChatFixture(t)
		previous.links.linkedAt = at.Add(-time.Minute)
		setPair(previous)
		peer := telegramCommand(10, at, "/peer accepted before relink")
		<-dispatchRoomCommand(previous.worker, peer)
		<-dispatchRoomCommand(previous.worker, peer) // Retained update in the same generation.
		if len(previous.source.inputs) != 2 || previous.source.inputs[0].To != conversation.Peer ||
			previous.source.inputs[0].IdempotencyKey != previous.source.inputs[1].IdempotencyKey {
			t.Fatalf("original input did not reach Peer: %+v", previous.source.inputs)
		}
		previous.worker.cancel()
		previous.worker.tasks.Wait()

		f, downloads, _ := attachmentFixture(t)
		w := f.worker
		linkedAt := at.Add(time.Second + 350*time.Millisecond)
		f.links.linkedAt = linkedAt
		f.links.link.ConversationID = "replacement-room"
		f.source.current.ID = f.links.link.ConversationID
		replacement := "replacement-generation"
		f.links.generation.Store(&replacement)
		setPair(f)
		<-dispatchRoomCommand(w, peer) // Telegram replays the old update after restart.
		<-dispatchRoomCommand(w, telegramCommand(11, linkedAt, "same-second retained input"))
		if f.count("This message arrived while the room was being set up and was not sent to the agent. Please send it again.", testGroup) != 1 ||
			f.count("same-second retained input", testGroup) != 0 {
			t.Fatalf("same-second refusal was silent or repeated the source: %+v", f.posted)
		}
		album := attachmentUpdate(12, "retained-album")
		album.Message.Date = at.Unix()
		w.handle(album)
		other := attachmentUpdate(13, "retained-album")
		other.Message.Date = linkedAt.Add(time.Second).Unix()
		w.handle(other)
		time.Sleep(albumMaxWindow)
		synctest.Wait()
		if len(f.source.inputs) != 0 || len(*downloads) != 0 {
			t.Fatalf("retained text or album reached replacement: %+v, downloads=%v", f.source.inputs, *downloads)
		}

		<-dispatchRoomCommand(w, telegramCommand(14, linkedAt.Add(time.Second), "/peer fresh input"))
		if len(f.source.inputs) != 1 || f.source.inputs[0].ConversationID != "replacement-room" ||
			f.source.inputs[0].To != conversation.Peer || f.source.inputs[0].Text != "fresh input" {
			t.Fatalf("fresh input did not reach Peer on the new link: %+v", f.source.inputs)
		}
	})
}

func TestTelegramRichMultipartRefusalSettlesAndLaterOutputContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := "known first part " + strings.Repeat("a", activityBodyWidth-100) + "\n\nrejected part " + strings.Repeat("b", 250)
		f := setupChatFixture(t, agentText(1, source), agentText(2, "later output"))
		w := f.worker
		var writes []string
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch path.Base(req.URL.Path) {
			case "sendRichMessage":
				var input agentTextRequest
				if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Rich == nil {
					t.Errorf("Rich request did not contain its body: %v", err)
					return nil, io.ErrUnexpectedEOF
				}
				switch {
				case strings.Contains(input.Rich.HTML, "rejected part"):
					writes = append(writes, "rejected part")
					return botRefusal(400, 400, "Bad Request: can't parse rich message: fixture detail")
				case strings.Contains(input.Rich.HTML, "known first part"):
					writes = append(writes, "known first part")
				case strings.Contains(input.Rich.HTML, "later output"):
					writes = append(writes, "later output")
				default:
					t.Errorf("unexpected Rich write: %s", input.Rich.HTML)
				}
				return botOK(message{ID: int64(len(writes)), Chat: chat{ID: input.ChatID}})
			default:
				return f.request(req)
			}
		})
		notices := 0
		f.reply = func(post sendMessage) (*http.Response, error) {
			want := "Pandbox could not deliver conversation event 1 in full."
			if notices > 0 {
				want = possibleDuplicatePrefix + want
			}
			if post.Text != want {
				t.Errorf("unexpected ordinary write: %q", post.Text)
			}
			writes = append(writes, "refusal notice")
			notices++
			if notices == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, nil
		}
		r := w.room(testGroup)
		if err := w.followOutput(w.ctx, r, f.links.link); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		want := []string{"known first part", "rejected part", "refusal notice", "refusal notice", "later output"}
		if !slices.Equal(writes, want) || f.links.seq.Load() != 2 {
			t.Fatalf("ordered reader stalled or repeated a confirmed part: writes=%v, checkpoint=%d", writes, f.links.seq.Load())
		}
	})
}

func TestTelegramExternalReplyCannotUseLocalAgentPostOrCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		testOutputSink(f).rememberAgentPost(7, conversation.Peer)
		for i, body := range []string{"Review this", "/cancel", "/close"} {
			m := telegramCommand(int64(10+i), time.Now(), body)
			if err := json.Unmarshal([]byte(`{"external_reply":{"message_id":7},"reply_to_message":{"message_id":7}}`), &m); err != nil {
				t.Fatal(err)
			}
			<-dispatchRoomCommand(w, m)
		}
		if len(f.source.inputs) != 0 || len(f.source.ops) != 0 || f.count(unverifiedReply, testGroup) != 3 {
			t.Fatalf("external reply bypassed routing guard: inputs=%+v, operations=%+v, replies=%+v", f.source.inputs, f.source.ops, f.posted)
		}
	})
}

func TestTelegramPeerCancelAndCloseRetryNameTheIntendedChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		at := time.Now().Truncate(time.Second)
		f.links.linkedAt = at
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, State: conversation.AgentWorking, TurnID: "peer-turn", TurnStartedAt: &at,
		})
		dispatch := func(id int64, when time.Time, text string) {
			m := telegramCommand(id, when, text)
			m.Chat.Title = "Release engineering"
			<-dispatchRoomCommand(w, m)
		}
		dispatch(10, at, "/cancel_peer")
		if f.count("The room just opened. Send /cancel_peer again.", testGroup) != 1 || len(f.source.ops) != 0 {
			t.Fatal("same-second link fence was silent or allowed cancellation")
		}
		f.links.linkedAt = at.Add(-time.Minute)
		dispatch(11, at, "cancel peer")
		if f.count("No confirmed current Peer turn to cancel. Send /cancel_peer again.", testGroup) != 1 || len(f.source.ops) != 0 {
			t.Fatal("same-second turn fence did not preserve the requested Peer command")
		}
		f.ownerProbe = func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }
		dispatch(12, at.Add(time.Second), "/cancel_peer")
		dispatch(13, at.Add(time.Second), "/close")
		if f.count("Send /cancel_peer again in “Release engineering”.", testOwner) != 1 ||
			f.count("Send /close again in “Release engineering”.", testOwner) != 1 ||
			f.count("Send /cancel again", testOwner) != 0 || len(f.source.ops) != 0 {
			t.Fatalf("retry instructions did not preserve the command or chat: %+v", f.posted)
		}
	})
}

func TestTelegramMultipartRetriesOnlyTheUnconfirmedPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := "known first part " + strings.Repeat("a", activityBodyWidth-100) + "\n\nunconfirmed part " + strings.Repeat("b", 250)
		f := setupChatFixture(t, agentText(1, text), agentText(2, "later output"))
		var counts [3]int
		f.reply = func(post sendMessage) (*http.Response, error) {
			switch {
			case strings.Contains(post.Text, "known first part"):
				counts[0]++
				if strings.HasPrefix(post.Text, possibleDuplicatePrefix) {
					t.Error("confirmed prefix was marked as a possible duplicate")
				}
			case strings.Contains(post.Text, "unconfirmed part"):
				counts[1]++
				if marked := strings.HasPrefix(post.Text, possibleDuplicatePrefix); marked != (counts[1] > 1) {
					t.Error("uncertain part was retried without the duplicate marker")
				}
				return nil, io.ErrUnexpectedEOF
			case strings.Contains(post.Text, "later output"):
				counts[2]++
			default:
				t.Errorf("unexpected post: %q", post.Text)
			}
			return nil, nil
		}
		w := f.worker
		if err := w.followOutput(w.ctx, w.room(testGroup), f.links.link); err != nil {
			t.Fatal(err)
		}
		<-w.room(testGroup).output.Reader.Done
		if counts != [3]int{1, 2, 1} || f.links.seq.Load() != 2 {
			t.Fatalf("writes=%v checkpoint=%d", counts, f.links.seq.Load())
		}
	})
}

func TestTelegramConfirmedOrdinaryPayloadRefusalDoesNotBlockAndRichStaysOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "refused text"), agentText(2, "next output"))
		w := f.worker
		rich := 0
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if path.Base(req.URL.Path) == "sendRichMessage" {
				rich++
			}
			return f.request(req)
		})
		f.reply = func(post sendMessage) (*http.Response, error) {
			if strings.HasSuffix(post.Text, "refused text") {
				return botRefusal(400, 400, "Bad Request: message is too long")
			}
			return nil, nil
		}
		if err := w.followOutput(w.ctx, w.room(testGroup), f.links.link); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if f.links.seq.Load() != 2 || rich != 1 || f.count("refused text", testGroup) != 1 ||
			f.count("Pandbox could not deliver conversation event 1 in full.", testGroup) != 1 || f.count("next output", testGroup) != 1 {
			t.Fatalf("rich attempts=%d writes=%+v checkpoint=%d", rich, f.posted, f.links.seq.Load())
		}
	})
}

func TestTelegramKnownCommandsNeverBecomeAgentText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, downloads, _ := attachmentFixture(t)
		w := f.worker
		w.config.Username = "pandbox_bot"
		at := time.Now()
		started := at.Add(-time.Minute)
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
			State: conversation.AgentWorking, TurnID: "peer-turn", TurnStartedAt: &started,
		})
		testOutputSink(f).rememberAgentPost(7, conversation.Primary)
		for i, body := range []string{"/close@other_bot now", "/cancel peer", "/model peer", "/status please"} {
			<-dispatchRoomCommand(w, telegramCommand(int64(i+1), at, body))
		}
		for i, body := range []string{"/close", "/status@other_bot", "/peer please review"} {
			reply := telegramCommand(int64(10+i), at, body)
			reply.ReplyTo = &repliedMessage{ID: 7}
			<-dispatchRoomCommand(w, reply)
		}
		file := attachmentUpdate(20, "album")
		w.handle(file)
		caption := attachmentUpdate(21, "album")
		caption.Message.Caption = "/peer inspect these"
		w.handle(caption)
		time.Sleep(2 * albumMaxWindow)
		synctest.Wait()
		if len(f.source.inputs) != 1 || f.source.inputs[0].To != conversation.Peer ||
			f.source.inputs[0].Text != "inspect these" || len(*downloads) != 2 || len(f.source.ops) != 1 ||
			f.source.ops[0].Role != conversation.Peer || f.source.ops[0].ExpectedTurnID != "peer-turn" {
			t.Fatalf("a control leaked into agent input or used the wrong role: inputs=%+v ops=%+v", f.source.inputs, f.source.ops)
		}
		if f.count("Peer · Codex", testGroup) != 1 ||
			f.count(roomCommandUsage, testGroup) != 2 || f.count("as a new message to reach Peer", testGroup) != 1 {
			t.Fatalf("missing Peer form or command refusal: %+v", f.posted)
		}
	})
}

func TestTelegramAccessNoticeRetriesAndSurvivesWorkerReplacement(t *testing.T) {
	for _, recoverBeforeRetry := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := setupChatFixture(t)
			w := f.worker
			target := linkedRoom{f.links.link, *f.links.generation.Load()}
			attempts := 0
			f.reply = func(post sendMessage) (*http.Response, error) {
				if strings.Contains(post.Text, "paused Telegram output") {
					attempts++
					if attempts == 1 {
						return botRefusal(400, 400, "Bad Request: test refusal")
					}
				}
				return nil, nil
			}
			w.noteOutputAccess(w.ctx, target, true)
			w.noteOutputAccess(w.ctx, target, true)
			if attempts != 1 {
				t.Fatal("the failed notice retried without a delay")
			}
			w.cancel()
			w.tasks.Wait()
			replacement := setupChatFixture(t).worker
			replacement.service, replacement.client = w.service, w.client
			if !recoverBeforeRetry {
				time.Sleep(outputAccessProbe)
				replacement.noteOutputAccess(replacement.ctx, target, true)
				replacement.noteOutputAccess(replacement.ctx, target, true)
				if attempts != 2 {
					t.Fatalf("replacement did not retry exactly once: %d attempts", attempts)
				}
			}
			replacement.noteOutputAccess(replacement.ctx, target, false)
			replacement.noteOutputAccess(replacement.ctx, target, false)
			if f.count("Telegram output for the linked Telegram group has resumed.", testOwner) != 1 {
				t.Fatalf("missing recovery notification: %+v", f.posted)
			}
		})
	}
}

func TestTelegramOutputAccessProbesBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "blocked event"))
		w := f.worker
		var denied bool
		var probes []time.Time
		f.reply = func(post sendMessage) (*http.Response, error) {
			if strings.HasSuffix(post.Text, "blocked event") {
				denied = true
				return botRefusal(403, 403, "Forbidden: fixture membership changed")
			}
			return nil, nil
		}
		f.ownerProbe = func() (*http.Response, error) {
			if denied {
				probes = append(probes, time.Now())
				return botOK(chatMember{User: user{ID: testOwner}, Status: "left"})
			}
			return nil, nil
		}
		if err := w.followOutput(w.ctx, w.room(testGroup), f.links.link); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Second)
		synctest.Wait()
		if len(probes) != 4 || probes[1].Sub(probes[0]) != 5*time.Second ||
			probes[2].Sub(probes[1]) != 10*time.Second || probes[3].Sub(probes[2]) != 20*time.Second ||
			f.links.seq.Load() != 0 || f.count("paused Telegram output", testOwner) != 1 {
			t.Fatalf("access retry intervals or checkpoint were wrong: %v, seq=%d", probes, f.links.seq.Load())
		}
	})
}

func TestTelegramMarkedRichPayloadRefusalSettlesWithoutOrdinaryFallback(t *testing.T) {
	for _, kind := range []struct {
		name  string
		event func(uint64, string) conversation.Event
	}{{"agent text", agentText}, {"standalone Thinking", thinkingEvent}} {
		t.Run(kind.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := "confirmed prefix " + strings.Repeat("a", activityBodyWidth-165) + "\n\n**uncertain part** " + strings.Repeat("b", 390)
				f := setupChatFixture(t, kind.event(1, body), agentText(2, "queued next event"))
				w := f.worker
				var mu sync.Mutex
				first, richReplay, ordinary, next := 0, 0, 0, 0
				w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					method := path.Base(req.URL.Path)
					if method != "sendRichMessage" && method != "sendMessage" {
						return f.request(req)
					}
					var input agentTextRequest
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Errorf("invalid text payload: %v", err)
						return nil, io.ErrUnexpectedEOF
					}
					mu.Lock()
					defer mu.Unlock()
					switch {
					case input.Rich == nil:
						ordinary++
						t.Errorf("marked payload refusal sent another POST with ordinary text: %q", input.Text)
					case strings.Contains(input.Rich.HTML, "confirmed prefix"):
						first++
					case strings.Contains(input.Rich.HTML, "uncertain part"):
						richReplay++
						if marked := strings.HasPrefix(input.Rich.HTML, "<p>"+possibleDuplicateNotice+"</p>"); marked != (richReplay == 2) {
							t.Error("expected one marked rich POST after the first unknown outcome")
						}
						if richReplay == 1 {
							return nil, io.ErrUnexpectedEOF
						}
						return botRefusal(400, 400, "Bad Request: can't parse rich message")
					case strings.Contains(input.Rich.HTML, "queued next event"):
						next++
					default:
						t.Errorf("unexpected Rich text %q", input.Rich.HTML)
					}
					return botOK(message{ID: int64(first + richReplay + ordinary + next), Chat: chat{ID: input.ChatID}})
				})
				r := w.room(testGroup)
				if err := w.followOutput(w.ctx, r, f.links.link); err != nil {
					t.Fatal(err)
				}
				<-r.output.Reader.Done
				mu.Lock()
				defer mu.Unlock()
				if first != 1 || richReplay != 2 || ordinary != 0 || next != 1 || f.links.seq.Load() != 2 || r.deliveryDelay.Load() != nil {
					t.Fatalf("marked refusal did not drain in order: first=%d rich=%d ordinary=%d next=%d checkpoint=%d",
						first, richReplay, ordinary, next, f.links.seq.Load())
				}
			})
		})
	}
}

func TestTelegramGroupedThinkingTracksTheStandaloneWriteAfterAnEditRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, thinkingEvent(1, "first Thinking card"),
			thinkingEvent(2, "**standalone fragment**"), agentText(3, "later output"))
		w := f.worker
		var mu sync.Mutex
		initial, edits, standalone, later := 0, 0, 0, 0
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			method := path.Base(req.URL.Path)
			if method != "sendRichMessage" && method != "editMessageText" && method != "sendMessage" {
				return f.request(req)
			}
			var input agentTextRequest
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Errorf("invalid payload: %v", err)
				return nil, io.ErrUnexpectedEOF
			}
			mu.Lock()
			defer mu.Unlock()
			if input.Rich == nil {
				t.Errorf("the refused edit became an event refusal notice: %q", input.Text)
				return botOK(message{ID: 5, Chat: chat{ID: input.ChatID}})
			}
			switch {
			case method == "editMessageText":
				edits++
				if input.MessageID != 1 || !strings.Contains(input.Rich.HTML, "first Thinking card") ||
					!strings.Contains(input.Rich.HTML, "standalone fragment") {
					t.Errorf("wrong grouped edit: %+v", input)
				}
				return botRefusal(400, 400, "Bad Request: can't parse rich message")
			case strings.Contains(input.Rich.HTML, "first Thinking card"):
				initial++
			case strings.Contains(input.Rich.HTML, "standalone fragment"):
				standalone++
				if marked := strings.HasPrefix(input.Rich.HTML, "<p>"+possibleDuplicateNotice+"</p>"); marked != (standalone == 2) {
					t.Error("standalone card was not marked on its only repost")
				}
				return nil, io.ErrUnexpectedEOF
			case strings.Contains(input.Rich.HTML, "later output"):
				later++
			}
			return botOK(message{ID: int64(initial + edits + standalone + later), Chat: chat{ID: input.ChatID}})
		})
		r := w.room(testGroup)
		if err := w.followOutput(w.ctx, r, f.links.link); err != nil {
			t.Fatal(err)
		}
		<-r.output.Reader.Done
		mu.Lock()
		defer mu.Unlock()
		if initial != 1 || edits != 1 || standalone != 2 || later != 1 || f.links.seq.Load() != 3 {
			t.Fatalf("output did not resume after the marked standalone card: initial=%d edits=%d standalone=%d later=%d checkpoint=%d",
				initial, edits, standalone, later, f.links.seq.Load())
		}
	})
}

func TestTelegramConfirmedAccessRefusalDoesNotMakeLaterContentRefusalUncertain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "rejected content"), agentText(2, "later output"))
		w := f.worker
		var attempts atomic.Int64
		var restored atomic.Bool
		f.ownerProbe = func() (*http.Response, error) {
			if attempts.Load() != 0 && !restored.Load() {
				return botOK(chatMember{User: user{ID: testOwner}, Status: "left"})
			}
			return nil, nil
		}
		var later atomic.Int64
		w.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if path.Base(req.URL.Path) != "sendRichMessage" {
				return f.request(req)
			}
			var input agentTextRequest
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Rich == nil {
				t.Errorf("invalid Rich payload: %v", err)
				return nil, io.ErrUnexpectedEOF
			}
			if strings.Contains(input.Rich.HTML, "rejected content") {
				if attempts.Add(1) == 1 {
					return botRefusal(403, 403, "Forbidden: fixture access was removed")
				}
				return botRefusal(400, 400, "Bad Request: can't parse rich message")
			}
			if strings.Contains(input.Rich.HTML, "later output") {
				later.Add(1)
			}
			return botOK(message{ID: 100, Chat: chat{ID: input.ChatID}})
		})
		if err := w.followOutput(w.ctx, w.room(testGroup), f.links.link); err != nil {
			t.Fatal(err)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if f.links.seq.Load() != 0 || attempts.Load() != 1 {
			t.Fatal("access denial was not held at the original checkpoint")
		}
		restored.Store(true)
		time.Sleep(40 * time.Second)
		synctest.Wait()
		if attempts.Load() != 2 || later.Load() != 1 || f.links.seq.Load() != 2 ||
			f.count("Pandbox could not deliver conversation event 1 in full.", testGroup) != 1 {
			t.Fatalf("confirmed content refusal did not settle after access recovered: attempts=%d later=%d cursor=%d",
				attempts.Load(), later.Load(), f.links.seq.Load())
		}
	})
}
