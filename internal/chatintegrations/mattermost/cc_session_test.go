package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type ccCloseLinks struct {
	*replayLinkStore
	beforeDelete func(string)
}

func (s *ccCloseLinks) DeleteMattermostLink(ctx context.Context, link Link, generation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.beforeDelete(generation)
	return s.replayLinkStore.DeleteMattermostLink(ctx, link, generation)
}

type ccCloseConversations struct {
	presenceTestConversations
	current conversation.Conversation
}

func (s *ccCloseConversations) Get(context.Context, string, string) (conversation.Conversation, error) {
	return s.current, nil
}

func TestPresentCloseClearsCcSessionBeforeUnlink(t *testing.T) {
	for _, tc := range []struct {
		name                string
		live                bool
		header              bool
		refusal             int
		clearStalls         bool
		replaceLink         bool
		replaceBeforeDelete bool
		want                []string
	}{
		{name: "live observer", live: true, want: []string{"active", "clear", "delete"}},
		{name: "signed Close clears header and indicator after the observer joins", live: true, header: true,
			want: []string{"active", "clear header", "clear", "delete"}},
		{name: "stored link without observer", want: []string{"clear", "delete"}},
		{name: "unconfirmed clear leaves time to unlink", clearStalls: true, want: []string{"clear", "delete"}},
		{name: "link replaced during capability read", replaceLink: true},
		{name: "same room relinked after both clears", live: true, header: true, replaceBeforeDelete: true,
			want: []string{"active", "clear header", "clear", "delete"}},
		{name: "400 falls back to typing", live: true, refusal: http.StatusBadRequest, want: []string{"active", "delete"}},
		{name: "501 falls back to typing", live: true, refusal: http.StatusNotImplemented, want: []string{"active", "delete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const base = "https://mattermost.invalid"
				link := Link{Instance: linkScope(base), ChannelID: "channel", ConversationID: "room"}
				var actions []string
				var typed int
				var postedCloseNotice string
				var remoteHeader atomic.Value
				var headerWrites atomic.Int32
				remoteHeader.Store("")
				var sight *linkedRoomPresence
				var logs bytes.Buffer
				remote := ccSession{ccSessionStatus: ccSessionStatus{Active: true, Working: true, Bot: "codex-v2", Since: time.Now().UnixMilli()}}
				checkpoint := delivery.Checkpoint{Generation: "link-generation", Seeded: true}
				links := &ccCloseLinks{
					replayLinkStore: &replayLinkStore{link: link, cursor: checkpoint},
				}
				links.beforeDelete = func(generation string) {
					if generation != checkpoint.Generation {
						t.Errorf("unlink used generation %q, want %q", generation, checkpoint.Generation)
					}
					actions = append(actions, "delete")
					if tc.refusal == 0 && !tc.clearStalls && remote.Active {
						t.Error("link deleted while the remote indicator was still active")
					}
					if remoteHeader.Load().(string) != "" {
						t.Error("link deleted while the remote header was still set")
					}
					if tc.replaceBeforeDelete {
						links.mu.Lock()
						links.cursor.Generation = "replacement"
						links.mu.Unlock()
					}
				}
				source := &ccCloseConversations{current: conversation.Conversation{
					ID: link.ConversationID, SessionID: "sandbox", Status: conversation.StatusActive, CreatedAt: time.Now(),
					Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentWorking,
						Stream: &conversation.StreamHealth{State: conversation.StreamAttached}}},
				}}
				w := connectMembershipTestWorker(t, New(Dependencies{Links: links, Conversations: source,
					Logger: slog.New(slog.NewTextHandler(&logs, nil))}), base)
				closeOp := installRoomCloseFixture(w)
				if tc.header {
					w.config.ChannelHeaderMode = credentials.ChannelHeaderFull
					header := formatChannelHeader(source.current.Snapshot(), "", credentials.ChannelHeaderFull)
					remoteHeader.Store(header)
				}
				checkCloseDispatch := func(ctx context.Context) {
					if generation, err := links.MattermostLinkGeneration(ctx, link); err != nil || generation != checkpoint.Generation {
						t.Errorf("Close dispatched after losing the exact link: %q, %v", generation, err)
					}
					if sight != nil {
						select {
						case <-sight.done:
						default:
							t.Error("Close dispatched before joining presence")
						}
					}
				}
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v4/channels/channel":
						if tc.replaceLink {
							links.mu.Lock()
							links.cursor.Generation = "replacement"
							links.mu.Unlock()
						}
						return receiptResponse(t, channel{ID: "channel", Type: "P", Header: remoteHeader.Load().(string), CcSession: json.RawMessage(`null`)}), nil
					case "/api/v4/channels/channel/patch":
						var patch struct {
							Header    *string    `json:"header"`
							CcSession *ccSession `json:"cc_session"`
						}
						if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
							t.Fatal(err)
						}
						if patch.Header != nil {
							remoteHeader.Store(*patch.Header)
							if *patch.Header == "" {
								checkCloseDispatch(req.Context())
								actions = append(actions, "clear header")
							} else {
								headerWrites.Add(1)
							}
							break
						}
						if patch.CcSession == nil {
							t.Fatal("expected a channel header or cc_session patch")
						}
						state := *patch.CcSession
						if state.Active {
							actions = append(actions, "active")
						} else {
							checkCloseDispatch(req.Context())
							actions = append(actions, "clear")
						}
						if tc.refusal != 0 {
							return &http.Response{StatusCode: tc.refusal, Body: http.NoBody}, nil
						}
						if tc.clearStalls {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						remote = state
					case "/api/v4/users/new-bot/typing":
						typed++
					case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
					case "/api/v4/posts":
						var sent post
						if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
							t.Fatal(err)
						}
						postedCloseNotice = sent.Message
						return receiptResponse(t, post{ID: "close-post"}), nil
					case "/api/v4/posts/close-post/patch":
					default:
						t.Errorf("unexpected Mattermost request %s %s", req.Method, req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})
				r := w.room(link.ChannelID)
				r.mu.Lock()
				if !tc.header {
					r.beginCommand("", checkpoint.Generation)
				}
				if tc.live {
					w.resumePresence(r, roomCheckpoints{store: links, link: link}, checkpoint.Generation, source.current.Snapshot())
					sight = r.presence
				}
				r.mu.Unlock()
				synctest.Wait()
				if tc.header && (headerWrites.Load() != 1 || r.writtenHeader.Load() == nil) {
					t.Fatal("the restored observer did not reassert and confirm the existing header")
				}
				if tc.refusal != 0 {
					time.Sleep(2 * ccSessionRetryInterval)
					synctest.Wait()
					if typed < 2 || len(actions) != 1 || logs.Len() != 0 {
						t.Fatalf("refusal affected typing: typed=%d actions=%v logs=%q", typed, actions, logs.String())
					}
				}
				if tc.header {
					p := post{ID: "close-request", ChannelID: r.id, UserID: w.boundUser(), Message: "/close"}
					done, _ := w.startPriorityCommand(r, p, "close", nil)
					inboundReceive(t, done)
					if closeOp.starts != 1 || r.commandGeneration != checkpoint.Generation {
						t.Fatal("Close question was not opened for the current link generation")
					}
					if !slices.Equal(actions, []string{"active"}) {
						t.Fatalf("the question changed presence before the answer: %v", actions)
					}
					action := roomButton(t, w, r, "Keep Sandbox")
					if reply, err := w.service.Action(action); err != nil || reply.EphemeralText != "" {
						t.Fatalf("Close form was not accepted: %+v, %v", reply, err)
					}
					synctest.Wait()
					if closeOp.answer != string(terminal.AnswerKeep) {
						t.Fatalf("Close form answer = %q", closeOp.answer)
					}
				} else {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					r.mu.Lock()
					w.answerClose(ctx, r, link, closeOp.initial, terminal.AnswerKeep)
					r.mu.Unlock()
					cancel()
				}
				time.Sleep(2 * ccSessionRetryInterval)
				synctest.Wait()
				if tc.replaceLink || tc.replaceBeforeDelete {
					generation, err := links.MattermostLinkGeneration(t.Context(), link)
					if err != nil || generation != "replacement" {
						t.Fatalf("Close changed the replacement link: %q, %v", generation, err)
					}
					if postedCloseNotice != "Pandbox could not confirm the close result. Send `close` to check again." {
						t.Fatalf("Close reported %q after replacement", postedCloseNotice)
					}
				} else if _, err := links.MattermostLink(t.Context(), link.Instance, link.ChannelID); !errors.Is(err, ErrNoLink) || r.presence != nil {
					t.Fatalf("Close left the link or observer: %v, %v", err, r.presence != nil)
				}
				if !slices.Equal(actions, tc.want) {
					t.Fatalf("indicator and delete order = %v, want %v", actions, tc.want)
				}
			})
		})
	}
}

func readTestCcSession(t *testing.T, req *http.Request) ccSession {
	t.Helper()
	var patch struct {
		CcSession *ccSession `json:"cc_session"`
	}
	if req.Method != http.MethodPut || json.NewDecoder(req.Body).Decode(&patch) != nil || patch.CcSession == nil {
		t.Error("invalid cc_session patch")
		return ccSession{}
	}
	return *patch.CcSession
}

func startTestCcSessionWriter(t *testing.T, transport fileTestTransport, logs *bytes.Buffer) func(bool) {
	t.Helper()
	client := newClient("https://mattermost.invalid", "bot")
	client.http.Transport = transport
	presence := &roomPresence{channelID: "channel", client: client, pacer: delivery.NewPacer(0, nil),
		checkLink: activeOutputContext, logger: slog.New(slog.NewTextHandler(logs, nil)), ccSupport: ccSessionAvailable}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	updates := make(chan observedRoom, 1)
	go presence.sendCcSessions(ctx, updates)
	created := time.Now()
	return func(working bool) {
		state := conversation.AgentReady
		if working {
			state = conversation.AgentWorking
		}
		updates <- observedRoom{snapshot: conversation.Snapshot{ID: "room", CreatedAt: created,
			Participants: []conversation.ParticipantSnapshot{{Role: conversation.Primary, State: state}}}, at: time.Now()}
		synctest.Wait()
	}
}

func TestCcSessionReassertsIdleAfterLostWorkingAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var remote ccSession
		var history []bool
		var logs bytes.Buffer
		observe := startTestCcSessionWriter(t, func(req *http.Request) (*http.Response, error) {
			remote = readTestCcSession(t, req)
			history = append(history, remote.Working)
			if remote.Working {
				<-req.Context().Done() // the server stored Working before its ACK was lost
				return nil, req.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}, &logs)
		observe(false)
		observe(true)
		time.Sleep(roomPresenceTimeout)
		observe(false)
		if !remote.Working || len(history) != 2 {
			t.Fatalf("the fake server did not keep Working during backoff: %v", history)
		}
		time.Sleep(ccSessionRetryInterval)
		observe(false)
		if remote.Working || !slices.Equal(history, []bool{false, true, false}) {
			t.Fatalf("latest idle state was not reasserted after losing the ACK: %v", history)
		}
	})
}

func TestCcSessionRetriesRefusalsAndThrottlesWarnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		attempts := 0
		replies := []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests,
			http.StatusOK, http.StatusForbidden, http.StatusForbidden}
		const providerDelay = 30 * time.Second
		observe := startTestCcSessionWriter(t, func(_ *http.Request) (*http.Response, error) {
			if attempts >= len(replies) {
				t.Fatal("unexpected extra indicator retry")
			}
			status := replies[attempts]
			attempts++
			return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"30"}}, Body: http.NoBody}, nil
		}, &logs)
		check := func(wantAttempts, wantWarnings int) {
			t.Helper()
			if attempts != wantAttempts || strings.Count(logs.String(), "level=WARN") != wantWarnings {
				t.Fatalf("attempts=%d want=%d, warnings=%q want=%d", attempts, wantAttempts, logs.String(), wantWarnings)
			}
		}
		observe(true)
		check(1, 1)
		for attempt := 2; attempt <= 4; attempt++ {
			time.Sleep(ccSessionRetryInterval)
			observe(true)
			check(attempt, 1)
		}
		time.Sleep(providerDelay - time.Second)
		observe(true)
		check(4, 1)
		time.Sleep(time.Second)
		observe(true)
		check(5, 1)
		observe(false)
		check(6, 2) // success reset the warning window
		time.Sleep(ccSessionWarningInterval)
		observe(false)
		check(7, 3)
	})
}
