package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

func TestMattermostPartnerStatusNeedsAConfirmedUpdate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		read     int
		replace  bool
		restart  bool
		resume   bool
		fallback bool
		outcome  delivery.Outcome
	}{
		{name: "expired edit window", statuses: []int{400}, fallback: true, outcome: delivery.Delivered},
		{name: "ambiguous edit then expired window", statuses: []int{503, 400}, outcome: delivery.Unconfirmed},
		{name: "ambiguous edit then denied before reader replacement", statuses: []int{502, 403}, resume: true, outcome: delivery.Unconfirmed},
		{name: "permission denied with existing root", statuses: []int{403}, read: 200, outcome: delivery.Refused},
		{name: "removed root", statuses: []int{403}, read: 404, outcome: delivery.Ignored},
		{name: "unconfirmed root removal", statuses: []int{403}, read: 403, outcome: delivery.Refused},
		{name: "reader and worker replaced between message and delivery", statuses: []int{200}, replace: true, outcome: delivery.Delivered},
		{name: "process restart loses pending status", replace: true, restart: true, outcome: delivery.Ignored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPartnerStatus(t, tc.statuses, tc.read, tc.replace, tc.restart, tc.resume, tc.fallback, tc.outcome)
		})
	}
}

func checkPartnerStatus(t *testing.T, statuses []int, read int, replace, restart, resume, fallback bool, outcome delivery.Outcome) {
	t.Helper()
	const patch = "/api/v4/posts/partner-root/patch"
	const create = "/api/v4/posts"
	const get = "/api/v4/posts/partner-root"
	writes := make(chan threadWrite, 8)
	patches := 0
	var resumed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		encode := json.NewEncoder(out).Encode
		var p post
		if req.Method != http.MethodGet {
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				t.Errorf("decode %s %s: %v", req.Method, req.URL.Path, err)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		writes <- threadWrite{post: p, path: req.URL.Path}
		switch req.URL.Path {
		case create:
			p.ID = "partner-root"
			_ = encode(p)
		case patch:
			if resumed.Load() {
				out.WriteHeader(http.StatusOK)
				return
			}
			if patches >= len(statuses) {
				t.Error("unexpected status PATCH")
				out.WriteHeader(http.StatusForbidden)
				return
			}
			code := statuses[patches]
			patches++
			out.WriteHeader(code)
			if code == 400 {
				_ = encode(map[string]string{"id": postEditTimeLimitError})
			} else if code == 403 {
				_ = encode(map[string]string{"id": "api.context.permissions.app_error"})
			}
		case get:
			if read == 0 {
				t.Error("unexpected status-root lookup")
				out.WriteHeader(http.StatusForbidden)
				return
			}
			out.WriteHeader(read)
			_ = encode(map[string]string{"id": missingPostError})
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			out.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	source := &restartConversations{current: conversation.Conversation{ID: "room", Status: conversation.StatusStopped, EventSeq: 1,
		Participants: []conversation.Participant{{Role: conversation.Primary}, {Role: conversation.Peer}}}}
	source.events = []conversation.Event{{Seq: 1, Role: conversation.Peer, Type: conversation.EventMessage, Data: map[string]any{
		"message_id": "partner-message", "text": "Talk to primary", "from": "peer", "to": "primary",
	}}}
	store := &replayLinkStore{link: Link{ChannelID: "channel", ConversationID: "room"}, cursor: delivery.Checkpoint{Generation: "generation", Seeded: true}}
	newSender := func(service *Service) *eventSender {
		worker := &worker{ctx: w.ctx, client: w.client, service: service}
		sender := testEventSender(worker, store.link.ChannelID)
		sender.partnerPosts = service.partnerBindings(store.link, store.cursor.Generation)
		return &sender
	}
	sender := newSender(w.service)
	replay := delivery.Reader{ConversationID: "room", Source: source, Checkpoints: roomCheckpoints{store: store, link: store.link}, Sink: sender}
	if err := replay.Run(t.Context(), store.cursor); err != nil || store.cursor.Seq != 1 {
		t.Fatalf("publish initial message: cursor=%+v error=%v", store.cursor, err)
	}
	text := threadText(conversation.Primary, "Next answer")
	text.Seq = 3
	terminal := conversation.Event{Seq: 2, Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "partner-message"}}
	if replace {
		sender = newSender(w.service)
	}
	if restart {
		sender = newSender(New(Dependencies{}))
		if result := sender.SendEvent(t.Context(), source.current, terminal); result.Outcome != delivery.Ignored {
			t.Fatalf("reader replacement falsely confirmed an older status: %+v", result)
		}
	}
	source.current.EventSeq = text.Seq
	source.events = append(source.events, terminal, text)
	replay.Sink = sender
	err := replay.Run(t.Context(), store.cursor)
	wantBlocked := outcome == delivery.Unconfirmed || outcome == delivery.Refused
	_, pending := sender.partnerPosts.posts.Load("partner-message")
	if wantBlocked {
		var blocked *delivery.Blocked
		if !errors.As(err, &blocked) || blocked.Outcome != outcome || store.cursor.Seq != 1 || !pending {
			t.Fatalf("unconfirmed status moved the checkpoint or lost the binding: cursor=%+v error=%v", store.cursor, err)
		}
	} else if err != nil || store.cursor.Seq != 3 || pending {
		t.Fatalf("status and next output did not settle: cursor=%+v error=%v", store.cursor, err)
	}
	if resume {
		resumed.Store(true)
		sender = newSender(w.service)
		replay.Sink = sender
		err = replay.Run(t.Context(), store.cursor)
		if _, pending = sender.partnerPosts.posts.Load("partner-message"); err != nil || store.cursor.Seq != 3 || pending {
			t.Fatalf("resume with a replacement reader did not confirm the pending status: cursor=%+v error=%v", store.cursor, err)
		}
	}
	var gotPaths []string
	var fallbackCount int
	for len(writes) > 0 {
		got := inboundReceive(t, writes)
		gotPaths = append(gotPaths, got.path)
		if got.RootID != "" {
			fallbackCount++
			if got.RootID != "partner-root" || got.Message != "Delivery status · delivered" || got.PendingPostID == "" {
				t.Fatalf("confirmation fallback was not a status reply to the original post: %+v", got)
			}
		}
	}
	wantPaths := []string{create}
	for range statuses {
		wantPaths = append(wantPaths, patch)
	}
	if read != 0 {
		wantPaths = append(wantPaths, get)
	}
	if fallback {
		wantPaths = append(wantPaths, create)
	}
	if !wantBlocked {
		wantPaths = append(wantPaths, create)
	}
	if resume {
		wantPaths = append(wantPaths, patch, create)
	}
	if !slices.Equal(gotPaths, wantPaths) || fallbackCount > 1 || (fallbackCount == 1) != fallback {
		t.Fatalf("writes %v with %d fallback replies, want %v with fallback=%t", gotPaths, fallbackCount, wantPaths, fallback)
	}
}

func TestMattermostPendingPartnerPostsAreScopedToExactLinkGeneration(t *testing.T) {
	service := New(Dependencies{})
	link := Link{Instance: "server", ChannelID: "channel", ConversationID: "conversation"}
	first := service.partnerBindings(link, "generation")
	first.posts.Store("message", partnerPost{})
	if sameLink := service.partnerBindings(link, "generation"); sameLink != first {
		t.Fatal("same link generation lost its pending posts")
	}
	other := service.partnerBindings(Link{Instance: link.Instance, ChannelID: link.ChannelID, ConversationID: "other"}, "generation")
	next := service.partnerBindings(link, "new-generation")
	for _, bindings := range []*partnerPostBindings{other, next} {
		if _, found := bindings.posts.Load("message"); found {
			t.Fatal("a different link or generation could update an old pending post")
		}
	}
}

func TestMattermostVisiblePartnerPostSettlesAfterFiltering(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "acknowledged", status: http.StatusOK},
		{name: "rate limited", status: http.StatusTooManyRequests},
		{name: "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const server = "https://mattermost.invalid"
				const generation = "saved-generation"
				current := noticePair()
				current.Status = conversation.StatusStopped
				source := &restartConversations{wake: make(chan struct{}), current: current}
				source.events = []conversation.Event{
					{Seq: 1, Type: conversation.EventMessage, Role: conversation.Primary, Data: map[string]any{
						"from": "primary", "to": "peer", "message_id": "partner", "text": "Keep the original body."}},
					{Seq: 2, Type: conversation.EventMessageDropped, Role: conversation.Peer, Data: map[string]any{
						"message_id": "partner", "to": "peer", "reason": "hidden_reason"}},
				}
				source.publish(3, "Primary proceeds")
				link := Link{Instance: linkScope(server), ChannelID: "channel", ConversationID: current.ID}
				store := &replayLinkStore{link: link, cursor: delivery.Checkpoint{Generation: generation, Seeded: true}}
				w := connectMembershipTestWorker(t, New(Dependencies{Links: store, Conversations: source}), server)
				var posted, edited []post
				proofReads := 0
				w.client.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v4/config/client":
						return receiptResponse(t, map[string]string{"MaxPostSize": "16383"}), nil
					case "/api/v4/channels/channel":
						return receiptResponse(t, channel{ID: "channel", Type: "P"}), nil
					case "/api/v4/channels/channel/members/new-bot", "/api/v4/channels/channel/members/new-owner":
						return receiptResponse(t, nil), nil
					case "/api/v4/channels/channel/posts", "/api/v4/posts/partner-root":
						if len(posted) != 0 {
							proofReads++
							return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
						}
						return receiptResponse(t, receiptPage()), nil
					case "/api/v4/posts":
						if req.Method != http.MethodPost {
							t.Errorf("unexpected create method: %s", req.Method)
						}
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							return nil, err
						}
						if len(posted) == 0 {
							p.ID = "partner-root"
							w.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessageBetweenAgents})
						} else {
							p.ID = p.PendingPostID
						}
						p.UserID = "new-bot"
						posted = append(posted, p)
						return receiptResponse(t, p), nil
					case "/api/v4/posts/partner-root/patch":
						if req.Method != http.MethodPut {
							t.Errorf("unexpected patch method: %s", req.Method)
						}
						var p post
						if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
							return nil, err
						}
						edited = append(edited, p)
						if tc.status == 0 {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						return &http.Response{StatusCode: tc.status, Body: http.NoBody, Header: http.Header{"Retry-After": {"60"}}}, nil
					default:
						t.Errorf("unexpected provider request: %s %s", req.Method, req.URL.Path)
						return nil, errors.New("unexpected request")
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				r := w.room(link.ChannelID)
				if err := w.resumeReader(ctx, r, link); err != nil {
					t.Fatal(err)
				}
				defer r.output.Stop()
				select {
				case <-r.output.Reader.Done:
				case <-ctx.Done():
					t.Fatal("hidden outcome parked the following Primary event")
				}
				cp, err := store.MattermostCheckpoint(t.Context(), link)
				_, pending := w.service.partnerBindings(link, generation).posts.Load("partner")
				if err != nil || cp.Seq != 3 || pending || proofReads != 0 || len(posted) != 2 || len(edited) != 1 {
					t.Fatalf("checkpoint=%+v pending=%t proof reads=%d posts=%+v edits=%+v err=%v", cp, pending, proofReads, posted, edited, err)
				}
				if !strings.Contains(posted[0].Message, "accepted by Pandbox") || !strings.HasSuffix(posted[1].Message, "Primary proceeds") ||
					!strings.Contains(edited[0].Message, "not delivered") || !strings.HasSuffix(edited[0].Message, "Keep the original body.") ||
					strings.Contains(edited[0].Message, "hidden reason") || posted[0].Props[deliveryMarkerProp] == nil ||
					edited[0].Props[deliveryMarkerProp] != posted[0].Props[deliveryMarkerProp] {
					t.Fatalf("hidden outcome changed more than the known card's status: posts=%+v edit=%+v", posted, edited[0])
				}
			})
		})
	}
}
