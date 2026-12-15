package telegram

import (
	"encoding/json"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramActivityCountsEachToolOnItsOriginalRoot(t *testing.T) {
	for _, status := range []string{"completed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				sink := testOutputSink(f)
				writes := useRichActivityFixture(t, f)
				send := func(event conversation.Event, want delivery.Outcome) {
					if result := sink.SendEvent(t.Context(), f.source.current, event); result.Outcome != want {
						t.Fatalf("seq %d: %+v, want %v", event.Seq, result, want)
					}
				}
				start := toolEvent(1, "started")
				start.Data["input"] = "echo\n\t<value> @owner"
				start.Data["started_at"] = time.Unix(1710000000, 0)
				extra := toolEvent(2, "started")
				extra.Data["tool_id"], extra.Data["name"] = "other tool", "search"
				extra.Data["started_at"] = time.Unix(1710000001, 0)
				send(start, delivery.Delivered)
				time.Sleep(time.Minute)
				if len(*writes) != 1 {
					t.Fatalf("tool made cosmetic requests: %v", *writes)
				}
				send(extra, delivery.Delivered)
				complete := toolEvent(3, "completed")
				send(complete, delivery.Delivered)
				complete.Seq++
				send(complete, delivery.Ignored)
				send(thinkingEvent(5, "new Thinking root"), delivery.Delivered)
				peerReply := thinkingEvent(6, "full reply from Peer")
				peerReply.Type, peerReply.Role = conversation.EventAgentText, conversation.Peer
				send(peerReply, delivery.Delivered)
				finish := thinkingEvent(7, "")
				finish.Type = conversation.EventAgentTurn
				finish.Data = map[string]any{"phase": "completed", "status": status, "duration_ms": int64(2300)}
				send(finish, delivery.Delivered)
				late := toolEvent(8, "completed")
				late.Data["tool_id"] = extra.Data["tool_id"]
				send(late, delivery.Delivered)
				time.Sleep(time.Minute)
				var targets []int64
				for _, write := range *writes {
					targets = append(targets, write.MessageID)
				}
				if want := []int64{0, 1, 1, 0, 0, 1, 2, 1}; !slices.Equal(targets, want) {
					t.Fatalf("targets = %v, want %v", targets, want)
				}
				last := "<b>Done</b> · <b>Execution time</b>: 2.3s"
				if status == "interrupted" {
					last = "<b>Interrupted</b> · <b>Execution time</b>: 2.3s"
				}
				for i, expected := range [][]string{
					{"Working…", "Running shell echo &lt;value&gt; @\u200bowner", `<tg-time unix="1710000000" format="r">`},
					{"Running search", "+1 running"},
					{"Tools · 1", "Running search"},
					{"new Thinking root"},
					{"full reply from Peer"},
					{"Tools · 2", "search · ended without an outcome"},
					{"new Thinking root", last},
					{"Tools · 2"},
				} {
					for _, piece := range expected {
						if !strings.Contains((*writes)[i].Rich.HTML, piece) {
							t.Fatalf("write %d missing %q: %s", i, piece, (*writes)[i].Rich.HTML)
						}
					}
					if i >= 5 && strings.Contains((*writes)[i].Rich.HTML, "Running") {
						t.Fatalf("write %d painted Running after %s", i, status)
					}
					if (*writes)[i].ChatID != testGroup || !(*writes)[i].Rich.SkipEntityDetection {
						t.Fatalf("unexpected target or entity parsing: %+v", (*writes)[i])
					}
				}
				if strings.Contains((*writes)[7].Rich.HTML, orphanToolState) {
					t.Fatal("a confirmed late result did not clear the provisional status")
				}
				t.Logf("Telegram O07 orphaned: %s", (*writes)[5].Rich.HTML)
			})
		})
	}
}

func TestTelegramActivityRolloverBecomesTheNewAnchor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t,
			thinkingEvent(1, strings.Repeat("🛠", 1720)),
			thinkingEvent(2, strings.Repeat("界", 450)),
			toolEvent(3, "started"),
		)
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 2 || len(*edits) != 1 || (*edits)[0].ID != 2 ||
			!strings.Contains((*edits)[0].Text, "Running shell") || textWidth((*edits)[0].Text) > textLimit ||
			f.links.seq.Load() != 3 {
			t.Fatalf("rollover: posts=%d, edits=%+v, seq=%d", len(f.posted), *edits, f.links.seq.Load())
		}
	})
}

func TestTelegramActivityClosesFailedLostAndUnknownAsSeparateRoots(t *testing.T) {
	for _, test := range []struct{ status, title string }{{"failed", "Turn failed"}, {"lost", "Turn lost"}, {"unknown", "Turn outcome unknown"}} {
		t.Run(test.status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				turn := thinkingEvent(2, "")
				turn.Type, turn.Data = conversation.EventAgentTurn, map[string]any{"phase": "completed", "status": test.status}
				f := setupChatFixture(t, toolEvent(1, "started"), turn)
				edits := trackCardEdits(t, f, nil)
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if len(f.posted) != 2 || !strings.Contains(f.posted[1].Text, test.title) ||
					len(*edits) != 1 || strings.Contains((*edits)[0].Text, "Running") || f.links.seq.Load() != 2 {
					t.Fatalf("posts = %+v, edits = %+v, cursor = %d", f.posted, *edits, f.links.seq.Load())
				}
			})
		})
	}
}

func TestTelegramActivityRelinkRetiresToolAnchors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		edits := trackCardEdits(t, f, nil)
		old := testOutputSink(f)
		if result := old.SendEvent(t.Context(), f.source.current, toolEvent(1, "started")); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		generation := "replacement"
		f.links.generation.Store(&generation)
		fresh := testOutputSink(f)
		if result := fresh.SendEvent(t.Context(), f.source.current, toolEvent(2, "completed")); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		if len(*edits) != 0 || len(f.posted) != 2 || !strings.Contains(f.posted[1].Text, "Tool completed") {
			t.Fatalf("new link changed an old root: posts=%+v, edits=%+v", f.posted, *edits)
		}
	})
}

func TestTelegramActivityDeletedAnchorRetiresAnUncertainEdit(t *testing.T) {
	for _, test := range []struct {
		name string
		want string
	}{{"tool start", "Working…"}, {"tool result", "Tool completed · shell"}, {"turn outcome", "Done"}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				events := []conversation.Event{thinkingEvent(1, "An anchor to delete.")}
				if test.name == "tool result" {
					events = append(events, toolEvent(2, "started"))
				}
				seq := uint64(len(events) + 1)
				var failing conversation.Event
				switch test.name {
				case "tool start":
					failing = toolEvent(seq, "started")
				case "tool result":
					failing = toolEvent(seq, "completed")
				case "turn outcome":
					failing = thinkingEvent(seq, "")
					failing.Type = conversation.EventAgentTurn
					failing.Data = map[string]any{"phase": "completed", "status": "completed", "duration_ms": 2000}
				}
				f := setupChatFixture(t, append(events, failing, agentText(seq+1, "Later output."))...)
				attempts := 0
				edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
					if f.links.seq.Load() < seq-1 {
						return botOK(message{ID: edit.ID, Chat: chat{ID: edit.ChatID}})
					}
					if edit.ID != 1 || f.links.seq.Load() != seq-1 {
						t.Errorf("edit used the wrong anchor or advanced early: id=%d seq=%d", edit.ID, f.links.seq.Load())
					}
					attempts++
					switch attempts {
					case 1:
						return nil, io.ErrUnexpectedEOF
					case 2:
						// A generic refusal is not deletion proof.
						return botRefusal(400, 400, "Bad Request: message can't be edited")
					case 3:
						return botRefusal(400, 400, editNotFoundDescription)
					default:
						t.Error("reader retried an edit after exact deletion proof")
						return botOK(message{ID: edit.ID, Chat: chat{ID: edit.ChatID}})
					}
				})
				var fallback []string
				f.reply = func(post sendMessage) (*http.Response, error) {
					switch {
					case strings.Contains(post.Text, test.want):
						if attempts != 3 || f.links.seq.Load() != seq-1 {
							t.Errorf("fallback before deletion proof or at the wrong sequence: edits=%d seq=%d", attempts, f.links.seq.Load())
						}
						fallback = append(fallback, post.Text)
						switch len(fallback) {
						case 1:
							return nil, io.ErrUnexpectedEOF
						case 2:
							return botRefusal(400, 400, "Bad Request: message is too long")
						}
					case strings.Contains(post.Text, "Later output."):
						if f.links.seq.Load() != seq || len(fallback) != 2 {
							t.Error("later output escaped before the marked replacement settled")
						}
					case strings.Contains(post.Text, "could not deliver conversation event"):
						t.Error("a refusal notice cannot settle an uncertain replacement")
					}
					return nil, nil
				}
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if attempts != 3 || len(fallback) != 2 || fallback[1] != possibleDuplicatePrefix+fallback[0] ||
					f.links.seq.Load() != seq+1 {
					t.Fatalf("edits=%+v fallback=%q seq=%d", *edits, fallback, f.links.seq.Load())
				}
			})
		})
	}
}

func TestTelegramActivityDeletedAnchorReplacementSettlesProvenPayloadRefusals(t *testing.T) {
	for _, test := range []struct {
		name           string
		replacement    string
		refuseOrdinary bool
		richAttempts   int
	}{
		{"rich rejection switches to ordinary", "Working…", false, 1},
		{"rejection in both formats uses the refusal notice", "Working…", true, 1},
		{"ordinary rejection uses the refusal notice", "Done", true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				replacement := toolEvent(2, "started")
				if test.richAttempts == 0 {
					replacement = thinkingEvent(2, "")
					replacement.Type = conversation.EventAgentTurn
					replacement.Data = map[string]any{"phase": "completed", "status": "completed"}
				}
				f := setupChatFixture(t, thinkingEvent(1, "An anchor to delete."), replacement, agentText(3, "Later output."))
				edits, rich, ordinary, notices, later := 0, 0, 0, 0, 0
				f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					method := path.Base(req.URL.Path)
					if method != "sendRichMessage" && method != "editMessageText" {
						return f.request(req)
					}
					var input agentTextRequest
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Rich == nil {
						t.Errorf("unexpected %s payload: %+v, %v", method, input, err)
						return nil, io.ErrUnexpectedEOF
					}
					if method == "editMessageText" {
						edits++
						if input.MessageID != 1 || f.links.seq.Load() != 1 {
							t.Errorf("wrong edit target or checkpoint: %+v", input)
						}
						return botRefusal(400, 400, editNotFoundDescription)
					}
					switch {
					case strings.Contains(input.Rich.HTML, test.replacement):
						rich++
						if f.links.seq.Load() != 1 || edits != 1 || rich != 1 {
							t.Error("rich replacement was sent before deletion or retried after definite rejection")
							break
						}
						return botRefusal(400, 400, "Bad Request: can't parse rich message")
					case strings.Contains(input.Rich.HTML, "Later output."):
						later++
						if f.links.seq.Load() != 2 {
							t.Error("later output escaped before the replacement event settled")
						}
					}
					return botOK(message{ID: 1 + 2*int64(later), Chat: chat{ID: input.ChatID}})
				})
				f.reply = func(post sendMessage) (*http.Response, error) {
					if f.links.seq.Load() != 1 || edits != 1 {
						t.Errorf("ordinary output was sent at the wrong checkpoint: %q", post.Text)
					}
					switch {
					case strings.Contains(post.Text, test.replacement):
						ordinary++
						if ordinary != 1 {
							t.Error("the reader repeated a definitely rejected create")
						}
						if test.refuseOrdinary && ordinary == 1 {
							return botRefusal(400, 400, "Bad Request: message is too long")
						}
					case strings.HasSuffix(post.Text, "Pandbox could not deliver conversation event 2 in full."):
						notices++
						marked := strings.HasPrefix(post.Text, possibleDuplicatePrefix)
						if marked != (notices > 1) {
							t.Error("refusal notice has the wrong duplicate marker")
						}
						if notices == 1 {
							return nil, io.ErrUnexpectedEOF
						}
					default:
						t.Errorf("unexpected ordinary output: %q", post.Text)
					}
					return botOK(message{ID: 2, Chat: chat{ID: post.ChatID}})
				}
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				wantNotices := 0
				if test.refuseOrdinary {
					wantNotices = 2
				}
				if edits != 1 || rich != test.richAttempts || ordinary != 1 || notices != wantNotices || later != 1 || f.links.seq.Load() != 3 {
					t.Fatalf("edits=%d rich=%d ordinary=%d notices=%d later=%d seq=%d", edits, rich, ordinary, notices, later, f.links.seq.Load())
				}
			})
		})
	}
}

func TestTelegramActivityNearLimitFooterInBothFormats(t *testing.T) {
	for _, format := range []string{"rich", "ordinary"} {
		t.Run(format, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const heading = "Near-limit anchor"
				const author = "Codex · GPT-6.1 Sol"
				body := strings.Repeat("界", activityBodyWidth-textWidth(author)-textWidth(heading)-4)
				anchor := thinkingEvent(1, "**"+heading+"**\n\n"+body)
				anchor.Type = conversation.EventAgentText
				finish := thinkingEvent(3, "")
				finish.Type = conversation.EventAgentTurn
				finish.Data = map[string]any{"phase": "completed", "status": "completed", "duration_ms": 2300}
				f := setupChatFixture(t, anchor, toolEvent(2, "started"), finish)
				var rendered func() string
				outcome := "Done · Execution time: 2.3s"
				if format == "rich" {
					outcome = "<b>Done</b> · <b>Execution time</b>: 2.3s"
					writes := useRichActivityFixture(t, f)
					rendered = func() string {
						if len(*writes) != 3 || (*writes)[2].MessageID != 1 {
							t.Fatalf("wrong rich continuation: %d writes", len(*writes))
						}
						return (*writes)[2].Rich.HTML
					}
				} else {
					edits := trackCardEdits(t, f, nil)
					rendered = func() string {
						if len(f.posted) != 1 || len(*edits) != 2 || (*edits)[1].ID != 1 {
							t.Fatalf("wrong ordinary continuation: %d posts, %d edits", len(f.posted), len(*edits))
						}
						return (*edits)[1].Text
					}
				}
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				got := rendered()
				if !strings.Contains(got, body) || !strings.Contains(got, heading) ||
					!strings.Contains(got, "shell · ended without an outcome") || !strings.Contains(got, outcome) ||
					f.links.seq.Load() != 3 {
					t.Fatal("the footer replaced part of the original body or delivery did not complete")
				}
				if format == "ordinary" && textWidth(got) > textLimit || format == "rich" && len(got) > richHTMLLimit {
					t.Fatal("a near-limit edit exceeded the transport budget")
				}
				t.Logf("NEAR_LIMIT_%s %q", format, got)
			})
		})
	}
}

func useRichActivityFixture(t *testing.T, f *chatFixture) *[]agentTextRequest {
	t.Helper()
	var writes []agentTextRequest
	var rootID int64
	f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		method := path.Base(req.URL.Path)
		if method != "sendRichMessage" && method != "editMessageText" {
			return f.request(req)
		}
		var input agentTextRequest
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Rich == nil {
			t.Fatalf("unexpected %s input: %+v, %v", method, input, err)
		}
		writes = append(writes, input)
		id := input.MessageID
		if id == 0 {
			rootID++
			id = rootID
		}
		return botOK(message{ID: id, Chat: chat{ID: input.ChatID}})
	})
	return &writes
}

func TestTelegramActivityBindsBackgroundToolToItsExactExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, late := toolEvent(1, "started"), toolEvent(3, "completed")
		start.TurnID, late.TurnID = "", ""
		other := toolEvent(2, "started")
		other.TurnID, other.Generation, other.ExecutionID = "", 2, "other-execution"
		f := setupChatFixture(t, start, other, late)
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 2 || len(*edits) != 2 || (*edits)[0].ID != 1 || (*edits)[1].ID != 1 ||
			!strings.Contains((*edits)[0].Text, orphanToolState) || strings.Contains((*edits)[1].Text, orphanToolState) ||
			!strings.Contains((*edits)[1].Text, "Tools · 1") || f.links.seq.Load() != 3 {
			t.Fatalf("background tool lost its exact execution: posts=%+v, edits=%+v", f.posted, *edits)
		}
	})
}

func TestTelegramActivityOwnerInputResetsBothAnchorsAfterAPeerReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := thinkingEvent(1, "peer anchor")
		peer.Role = conversation.Peer
		reply := thinkingEvent(3, "substantive peer response")
		reply.Type, reply.Role = conversation.EventAgentText, conversation.Peer
		first, second := toolEvent(4, "started"), toolEvent(6, "started")
		first.Role, second.Role = conversation.Peer, conversation.Peer
		second.Data["tool_id"] = "new"
		input := conversation.Event{Seq: 5, Type: conversation.EventUserInput, Data: map[string]any{"text": "reset both roles"}}
		f := setupChatFixture(t, peer, thinkingEvent(2, "primary anchor"), reply, first, input, second, toolEvent(7, "started"))
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 5 || len(*edits) != 1 ||
			!strings.Contains(f.posted[2].Text, "substantive peer response") || (*edits)[0].ID != 1 ||
			!strings.Contains(f.posted[3].Text, "Working…") || !strings.Contains(f.posted[4].Text, "Working…") ||
			f.links.seq.Load() != 7 {
			t.Fatalf("owner input or Peer reply changed placement: posts=%+v, edits=%+v", f.posted, *edits)
		}
	})
}
