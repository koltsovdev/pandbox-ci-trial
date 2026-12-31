package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const (
	testBot   = int64(1) << 40
	testOwner = testBot + 1
	testGroup = -testBot - 2
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func botResponse(status int, payload any) (*http.Response, error) {
	body, _ := json.Marshal(payload)
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func botOK(result any) (*http.Response, error) {
	return botResponse(200, map[string]any{"ok": true, "result": result})
}

type testLinks struct {
	Links
	link             Link
	seq              atomic.Uint64
	generation       atomic.Pointer[string]
	statusMessageID  atomic.Int64
	migratedFrom     int64
	interruptAdvance func(context.Context, uint64) error
	linkedAt         time.Time
}

func (s *testLinks) TelegramLink(_ context.Context, owner string, botID, chatID int64) (Link, error) {
	if s.link.OwnerID == owner && s.link.BotID == botID && s.link.ChatID == chatID {
		return s.link, nil
	}
	return Link{}, ErrNoLink
}

func (s *testLinks) TelegramCheckpoint(_ context.Context, link Link) (delivery.Checkpoint, error) {
	if link != s.link || s.generation.Load() == nil {
		return delivery.Checkpoint{}, delivery.ErrLinkChanged
	}
	return delivery.Checkpoint{Generation: *s.generation.Load(), Seq: s.seq.Load(), LinkedAt: s.linkedAt, Seeded: true}, nil
}

func (s *testLinks) AdvanceTelegramCheckpoint(ctx context.Context, link Link, cp delivery.Checkpoint, seq uint64) (bool, error) {
	if link != s.link || cp.Generation != *s.generation.Load() {
		return false, delivery.ErrLinkChanged
	}
	if s.interruptAdvance != nil {
		if err := s.interruptAdvance(ctx, seq); err != nil {
			return false, err
		}
	}
	return s.seq.CompareAndSwap(cp.Seq, seq), nil
}

func (s *testLinks) TelegramStatusMessage(ctx context.Context, link Link, generation string) (int64, error) {
	cp, err := s.TelegramCheckpoint(ctx, link)
	if err != nil || cp.Generation != generation {
		return 0, delivery.ErrLinkChanged
	}
	return s.statusMessageID.Load(), nil
}

func (s *testLinks) SaveTelegramStatusMessage(ctx context.Context, link Link, generation string, id int64) error {
	old, err := s.TelegramStatusMessage(ctx, link, generation)
	if err != nil {
		return err
	}
	if old != id && !s.statusMessageID.CompareAndSwap(0, id) {
		return delivery.ErrLinkChanged
	}
	return nil
}

func (s *testLinks) ClearTelegramStatusMessage(ctx context.Context, link Link, generation string, id int64) error {
	old, err := s.TelegramStatusMessage(ctx, link, generation)
	if err != nil {
		return err
	}
	if old != 0 && !s.statusMessageID.CompareAndSwap(id, 0) {
		return delivery.ErrLinkChanged
	}
	return nil
}

func (s *testLinks) InsertTelegramLink(_ context.Context, link Link, seq uint64) error {
	s.link = link
	s.seq.Store(seq)
	s.statusMessageID.Store(0)
	s.migratedFrom = 0
	generation := "created-link"
	s.generation.Store(&generation)
	return nil
}

func (s *testLinks) InsertTelegramConnectedLink(ctx context.Context, link Link, seq uint64) (string, error) {
	if err := s.InsertTelegramLink(ctx, link, seq); err != nil {
		return "", err
	}
	return *s.generation.Load(), nil
}

func (s *testLinks) MoveTelegramLink(ctx context.Context, link Link, generation string, to int64) error {
	cp, err := s.TelegramCheckpoint(ctx, link)
	if err != nil || cp.Generation != generation || s.migratedFrom != 0 {
		return delivery.ErrLinkChanged
	}
	s.migratedFrom = s.link.ChatID
	s.link.ChatID = to
	s.statusMessageID.Store(0)
	return nil
}

func (s *testLinks) TelegramMigrationSource(ctx context.Context, link Link, generation string) (int64, error) {
	cp, err := s.TelegramCheckpoint(ctx, link)
	if err != nil || cp.Generation != generation {
		return 0, delivery.ErrLinkChanged
	}
	return s.migratedFrom, nil
}
func (s *testLinks) DeleteTelegramLink(_ context.Context, link Link, generation string) error {
	if s.link != link || *s.generation.Load() != generation {
		return delivery.ErrLinkChanged
	}
	s.link = Link{}
	s.generation.Store(nil)
	return nil
}

type outputSource struct {
	Conversations
	current     conversation.Conversation
	events      []conversation.Event
	inputs      []conversation.SendRequest
	created     []conversation.CreateRequest
	recent      []conversation.RecentConfiguration
	createErr   error
	ops         []conversation.OperationRequestInput
	readMessage func(context.Context, string, string, string) (conversation.Message, error)
}

func (s *outputSource) Message(ctx context.Context, owner, conversationID, id string) (conversation.Message, error) {
	if s.readMessage != nil {
		return s.readMessage(ctx, owner, conversationID, id)
	}
	if s.Conversations != nil {
		return s.Conversations.Message(ctx, owner, conversationID, id)
	}
	return conversation.Message{}, conversation.ErrNotFound
}

func (s *outputSource) Get(context.Context, string, string) (conversation.Conversation, error) {
	return s.current, nil
}

func (s *outputSource) Events(_ context.Context, _, _ string, after uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	for i, event := range s.events {
		if event.Seq > after {
			return s.events[i:], nil, s.current, nil
		}
	}
	return nil, nil, s.current, nil
}

func (s *outputSource) SendMessage(_ context.Context, request conversation.SendRequest) (conversation.Message, error) {
	s.inputs = append(s.inputs, request)
	return conversation.Message{}, nil
}

func (s *outputSource) Create(_ context.Context, request conversation.CreateRequest) (conversation.Conversation, error) {
	s.created = append(s.created, request)
	if s.createErr != nil {
		return conversation.Conversation{}, s.createErr
	}
	s.current.EventSeq = 27
	if request.Peer != nil && !s.current.Paired() {
		s.current.Participants = append(s.current.Participants, conversation.Participant{Role: conversation.Peer, Spec: *request.Peer})
	}
	return s.current, nil
}

func (s *outputSource) RecentConfigurations(context.Context, string) ([]conversation.RecentConfiguration, error) {
	return s.recent, nil
}

func (s *outputSource) RequestOperation(_ context.Context, request conversation.OperationRequestInput) (conversation.Operation, error) {
	s.ops = append(s.ops, request)
	return conversation.Operation{}, nil
}

type chatFixture struct {
	worker                  *worker
	links                   *testLinks
	source                  *outputSource
	groupStatus             string
	ownerStatus             string
	memberLookupUnavailable bool
	ownerAdmin              bool
	postsMu                 sync.Mutex
	posted                  []sendMessage
	edits                   []editMessage
	editMethods             []string
	editReply               func(string, editMessage) (*http.Response, error)
	tapReply                func(string, string)
	reply                   func(sendMessage) (*http.Response, error)
	ownerProbe              func() (*http.Response, error)
	commandWrites           []commandWrite
}

func setupChatFixture(t *testing.T, events ...conversation.Event) *chatFixture {
	t.Helper()
	link := Link{OwnerID: "owner", BotID: testBot, ChatID: testGroup, ConversationID: "conversation"}
	links := &testLinks{link: link}
	generation := "first-generation"
	links.generation.Store(&generation)
	source := &outputSource{events: events, current: conversation.Conversation{
		ID: link.ConversationID, Status: conversation.StatusStopped,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol"}}},
	}}
	if len(events) > 0 {
		source.current.EventSeq = events[len(events)-1].Seq
	}
	ctx, cancel := context.WithCancel(t.Context())
	service := New(Dependencies{Links: links, Conversations: source, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	w := &worker{owner: link.OwnerID, ctx: ctx, cancel: cancel, service: service, botPacer: delivery.NewPacer(time.Second/30, nil),
		config: credentials.TelegramConfig{BotID: testBot, PrivacyOff: true}}
	w.bound.Store(testOwner)
	w.room(testGroup).freshGeneration = generation
	fixture := &chatFixture{worker: w, links: links, source: source, groupStatus: "administrator", ownerStatus: "member"}
	w.client = newClient(botToken)
	w.client.http.Transport = roundTripFunc(fixture.request)
	service.worker = w
	t.Cleanup(func() { cancel(); w.tasks.Wait() })
	return fixture
}

func (f *chatFixture) request(r *http.Request) (*http.Response, error) {
	switch method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]; method {
	case "getChatMember":
		var input struct {
			UserID int64 `json:"user_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&input)
		if input.UserID == testBot {
			return botOK(chatMember{User: user{ID: testBot}, Status: f.groupStatus})
		}
		if f.ownerProbe != nil {
			if response, err := f.ownerProbe(); response != nil || err != nil {
				return response, err
			}
		}
		if f.memberLookupUnavailable {
			return botResponse(400, map[string]any{"ok": false, "error_code": 400})
		}
		return botOK(chatMember{User: user{ID: testOwner}, Status: f.ownerStatus})
	case "getChatAdministrators":
		var admins []chatMember
		if f.ownerAdmin {
			admins = append(admins, chatMember{User: user{ID: testOwner}, Status: "creator"})
		}
		return botOK(append([]chatMember{}, admins...))
	case "setMyCommands", "deleteMyCommands":
		var input commandWrite
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, err
		}
		input.method = method
		f.postsMu.Lock()
		f.commandWrites = append(f.commandWrites, input)
		f.postsMu.Unlock()
		return botOK(true)
	case "answerCallbackQuery":
		if f.tapReply != nil {
			var input struct {
				ID   string `json:"callback_query_id"`
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&input)
			f.tapReply(input.ID, input.Text)
		}
		return botOK(true)
	case "editMessageText", "editMessageReplyMarkup":
		var input editMessage
		_ = json.NewDecoder(r.Body).Decode(&input)
		f.postsMu.Lock()
		f.edits = append(f.edits, input)
		f.editMethods = append(f.editMethods, method)
		f.postsMu.Unlock()
		if f.editReply != nil {
			if result, err := f.editReply(method, input); result != nil || err != nil {
				return result, err
			}
		}
		return botOK(message{ID: input.MessageID, Chat: chat{ID: input.ChatID}})
	case "sendRichMessage":
		return botResponse(http.StatusNotFound, map[string]any{
			"ok": false, "error_code": 404, "description": "Not Found: method not found",
		})
	case "sendMessage":
		var input sendMessage
		_ = json.NewDecoder(r.Body).Decode(&input)
		f.postsMu.Lock()
		f.posted = append(f.posted, input)
		id := int64(len(f.posted))
		f.postsMu.Unlock()
		if f.reply != nil {
			if result, err := f.reply(input); result != nil || err != nil {
				return result, err
			}
		}
		return botOK(message{ID: id, Date: 1, Chat: chat{ID: input.ChatID}})
	default:
		return nil, errors.New("unexpected Bot API method")
	}
}

func (f *chatFixture) count(text string, chatID int64) int {
	f.postsMu.Lock()
	defer f.postsMu.Unlock()
	var total int
	for _, sent := range f.posted {
		if sent.ChatID == chatID && strings.Contains(sent.Text, text) {
			total++
		}
	}
	return total
}

func TestTelegramChat429DoesNotFenceOtherChats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		rejected := make(chan struct{})
		var attempts atomic.Int32
		f.reply = func(input sendMessage) (*http.Response, error) {
			if input.ChatID == testGroup && attempts.Add(1) == 1 {
				close(rejected)
				return botResponse(429, map[string]any{"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 10}})
			}
			return nil, nil
		}
		started := time.Now()
		groupSent := make(chan error, 1)
		w.tasks.Go(func() {
			groupSent <- w.send(w.ctx, w.room(testGroup), sendMessage{ChatID: testGroup, Text: "group reply"}, func(context.Context) error { return nil })
		})
		<-rejected
		w.say(w.ctx, w.room(testOwner), "private reply")
		if time.Since(started) >= 10*time.Second || f.count("private reply", testOwner) != 1 {
			t.Fatal("local 429 delayed output in a different chat")
		}
		if err := <-groupSent; err != nil || attempts.Load() != 2 || time.Since(started) < 10*time.Second {
			t.Fatalf("429 did not retry with the provider delay: %v, %d, %v", err, attempts.Load(), time.Since(started))
		}
	})
}

func TestTelegramMembershipFailureBeforeFirstWriteRetriesWithoutPause(t *testing.T) {
	for _, fromDiscovery := range []bool{false, true} {
		name := "reader"
		if fromDiscovery {
			name = "discovery"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t, agentText(1, "delivered once"))
				w := f.worker
				r := w.room(testGroup)
				var checks atomic.Int32
				failedAt := int32(2)
				if fromDiscovery {
					failedAt = 1
				}
				firstFailure := make(chan struct{})
				f.ownerProbe = func() (*http.Response, error) {
					if checks.Add(1) != failedAt {
						return nil, nil
					}
					close(firstFailure)
					return botResponse(429, map[string]any{"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 7}})
				}
				var advances atomic.Int32
				f.links.interruptAdvance = func(context.Context, uint64) error {
					advances.Add(1)
					return nil
				}
				started := time.Now()
				w.checkLinkedChat(testGroup)
				<-firstFailure
				synctest.Wait()
				if f.count("", testGroup) != 0 || advances.Load() != 0 || r.deliveryDelay.Load() != nil {
					t.Fatal("unconfirmed access produced a write, advanced the checkpoint, or required Resume")
				}
				if fromDiscovery {
					w.checkLinkedChat(testGroup)
				}
				if r.output.Reader == nil {
					t.Fatal("reader did not start when access returned")
				}
				<-r.output.Reader.Done
				if f.count("delivered once", testGroup) != 1 || advances.Load() != 1 || f.links.seq.Load() != 1 || r.deliveryDelay.Load() != nil {
					t.Fatal("restored access did not deliver and commit exactly once")
				}
				if !fromDiscovery && time.Since(started) < 7*time.Second {
					t.Fatal("membership did not honor Retry-After")
				}
			})
		})
	}
}

func TestTelegramMembershipFailureAfterVisiblePrefixResumesRemainingParts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := strings.Repeat("x", textLimit) + "last part"
		f := setupChatFixture(t, agentText(1, text))
		w := f.worker
		r, link := w.room(testGroup), f.links.link
		var checks atomic.Int32
		f.ownerProbe = func() (*http.Response, error) {
			if checks.Add(1) == 4 { // admission, rich refusal, and confirmed ordinary text
				return botResponse(429, map[string]any{"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 7}})
			}
			return nil, nil
		}
		if err := w.followOutput(w.ctx, r, link); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * groupWriteInterval)
		synctest.Wait()
		if r.deliveryDelay.Load() == nil || f.links.seq.Load() != 0 || f.count("\n\n", testGroup) != 1 || f.count("last part", testGroup) != 0 {
			t.Fatal("membership failure after visible output did not pause at the preceding checkpoint")
		}

		<-r.output.Reader.Done
		var content strings.Builder
		parts := 0
		for _, post := range f.posted {
			if body, ok := strings.CutPrefix(post.Text, "Codex · GPT-6.1 Sol\n\n"); ok {
				content.WriteString(body)
				parts++
			}
		}
		if f.links.seq.Load() != 1 || parts != 2 || content.String() != text {
			t.Fatal("automatic retry repeated the confirmed prefix or did not settle its continuation")
		}
	})
}

func TestTelegramMembershipAndOneUseMenuFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		r := w.room(testGroup)
		link := f.links.link
		var changes int
		show := func() callbackQuery {
			w.show(w.ctx, r, link, "Room action", choice{"Perform the action", func(context.Context, string) { changes++ }})
			var key string
			for key = range r.menu.choices {
				break
			}
			return callbackQuery{ID: "callback", Data: key, From: user{ID: testOwner}, Message: &message{
				ID: r.menu.messageID, Date: 1, Chat: chat{ID: testGroup, Type: "supergroup"},
			}}
		}
		query := show()
		foreign := query
		foreign.From.ID++
		w.handleCallback(foreign)
		if changes != 0 || r.menu == nil {
			t.Fatal("foreign callback changed the room or invalidated its menu")
		}
		f.ownerStatus = "left"
		w.handleCallback(query)
		if changes != 0 || f.count("paused Telegram output", testOwner) != 1 {
			t.Fatal("callback lost its membership fence or no private diagnosis was sent")
		}
		f.ownerStatus = "administrator"
		f.groupStatus = "member"
		f.memberLookupUnavailable = true
		if err := w.access(w.ctx, testGroup, testOwner); err != errAccessUnknown {
			t.Fatalf("unproved non-admin access: %v", err)
		}
		f.ownerAdmin = true
		query = show()
		generation := "replacement-generation"
		f.links.generation.Store(&generation)
		w.handleCallback(query)
		if changes != 0 {
			t.Fatal("old menu mutated replacement link")
		}
		query = show()
		w.handleCallback(query)
		w.handleCallback(query)
		if changes != 1 {
			t.Fatalf("expected one owner action, got %d", changes)
		}
	})
}

func agentText(seq uint64, text string) conversation.Event {
	return conversation.Event{Seq: seq, Role: conversation.Primary, Type: conversation.EventAgentText, Data: map[string]any{"text": text}}
}

func TestTelegramMarkedRecoverySettlesAfterOnePossiblyAcceptedPost(t *testing.T) {
	for _, test := range []struct {
		reason string
		reply  func() (*http.Response, error)
	}{
		{"unconfirmed", func() (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
		{"payload_refused", func() (*http.Response, error) {
			return botRefusal(http.StatusBadRequest, http.StatusBadRequest, "Bad Request: message is too long")
		}},
	} {
		t.Run(test.reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t, agentText(1, "first private text"), agentText(2, "second"))
				w := f.worker
				r, link := w.room(testGroup), f.links.link
				r.pacer = delivery.NewPacer(0, nil)
				w.botPacer = delivery.NewPacer(0, nil)
				var logs strings.Builder
				w.service.deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				var attempts []time.Time
				f.reply = func(input sendMessage) (*http.Response, error) {
					if !strings.HasSuffix(input.Text, "first private text") {
						return nil, nil
					}
					attempts = append(attempts, time.Now())
					if f.links.seq.Load() != 0 {
						t.Error("first event advanced before its marked attempt")
					}
					if len(attempts) == 1 {
						return nil, io.ErrUnexpectedEOF
					}
					if len(attempts) == 2 {
						return test.reply()
					}
					return nil, nil
				}
				if err := w.followOutput(w.ctx, r, link); err != nil {
					t.Fatal(err)
				}
				<-r.output.Reader.Done
				if len(f.posted) != 3 || f.links.seq.Load() != 2 || len(attempts) != 2 ||
					strings.HasPrefix(f.posted[0].Text, possibleDuplicatePrefix) ||
					f.posted[1].Text != possibleDuplicatePrefix+f.posted[0].Text ||
					!strings.HasSuffix(f.posted[2].Text, "second") || strings.HasPrefix(f.posted[2].Text, possibleDuplicatePrefix) ||
					r.deliveryDelay.Load() != nil {
					t.Fatalf("one marked repost did not drain the original order: %+v, seq %d", f.posted, f.links.seq.Load())
				}
				if attempts[1].Sub(attempts[0]) < time.Second {
					t.Fatal("initial ambiguity did not back off before recovery")
				}
				if !strings.Contains(logs.String(), "event_seq=1 reason="+test.reason) || strings.Contains(logs.String(), "first private text") {
					t.Fatalf("missing or unsafe recovery diagnostic: %s", logs.String())
				}
			})
		})
	}
}

func TestTelegramMultipartRecoveryAllowsOneMarkedPostPerPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		names := []string{"confirmed prefix", "second part", "third part", "untouched tail"}
		f := setupChatFixture(t, agentText(1, multipartText(names...)), agentText(2, "following"))
		var calls []string
		f.reply = func(input sendMessage) (*http.Response, error) {
			marked := strings.HasPrefix(input.Text, possibleDuplicatePrefix)
			for _, part := range names {
				if !strings.Contains(input.Text, part) {
					continue
				}
				if marked {
					calls = append(calls, "marked "+part)
				} else {
					calls = append(calls, part)
				}
				if part == "second part" || part == "third part" && !marked {
					return nil, io.ErrUnexpectedEOF
				}
				return nil, nil
			}
			if strings.HasSuffix(input.Text, "following") {
				calls = append(calls, "following")
			}
			return nil, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		want := []string{"confirmed prefix", "second part", "marked second part", "third part", "marked third part", "untouched tail", "following"}
		if f.links.seq.Load() != 2 || !slices.Equal(calls, want) || len(f.posted) != len(want) {
			t.Fatalf("multipart recovery calls=%v cursor=%d, want %v and cursor 2", calls, f.links.seq.Load(), want)
		}
	})
}

func TestTelegramMultipartContinuesAfterFirstMarkedPostIsUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		names := []string{"first part", "second part", "third part"}
		f := setupChatFixture(t, agentText(1, multipartText(names...)), agentText(2, "following"))
		f.reply = func(input sendMessage) (*http.Response, error) {
			if strings.Contains(input.Text, "first part") {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		want := []string{"first part", "first part", "second part", "third part", "following"}
		if f.links.seq.Load() != 2 || len(f.posted) != len(want) {
			t.Fatalf("first marked ambiguity dropped untouched output: cursor=%d posts=%d, want cursor 2 and %d posts",
				f.links.seq.Load(), len(f.posted), len(want))
		}
		for i, post := range f.posted {
			if marked := strings.HasPrefix(post.Text, possibleDuplicatePrefix); !strings.Contains(post.Text, want[i]) || marked != (i == 1) {
				t.Errorf("post %d did not deliver %q with the expected marker", i, want[i])
			}
		}
	})
}

func multipartText(names ...string) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + " " + strings.Repeat("x", 2500)
	}
	return strings.Join(parts, "\n\n")
}

func TestTelegramUsesFreshCheckpointAfterPriorReaderStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, agentText(1, "event"))
		w := f.worker
		r, link := w.room(testGroup), f.links.link
		entered := make(chan struct{})
		f.links.interruptAdvance = func(ctx context.Context, seq uint64) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		if err := w.followOutput(w.ctx, r, link); err != nil {
			t.Fatal(err)
		}
		<-entered
		r.output.Reader.Cancel()
		<-r.output.Reader.Done
		// The acknowledged post's CAS committed after the reader stopped.
		f.links.seq.Store(1)
		if err := w.followOutput(w.ctx, r, link); err != nil {
			t.Fatal(err)
		}
		<-r.output.Reader.Done
		if f.count("\n\nevent", testGroup) != 1 || r.deliveryDelay.Load() != nil {
			t.Fatal("confirmed post was sent again despite its fresh checkpoint")
		}
	})
}

func TestTelegramRestartMarksOnlyTheUncheckpointedHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := []conversation.Event{agentText(1, "first"), agentText(2, "second")}
		first := setupChatFixture(t, events...)
		entered := make(chan struct{})
		first.links.interruptAdvance = func(ctx context.Context, seq uint64) error {
			if seq != 1 {
				t.Errorf("advanced the cursor to %d before confirming the head", seq)
			}
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		first.worker.checkLinkedChat(testGroup)
		<-entered
		first.worker.cancel()
		<-first.worker.room(testGroup).output.Reader.Done
		if first.links.seq.Load() != 0 || len(first.posted) != 1 || strings.HasPrefix(first.posted[0].Text, possibleDuplicatePrefix) {
			t.Fatalf("fresh link did not publish its first event normally: cursor=%d, posts=%+v", first.links.seq.Load(), first.posted)
		}

		restarted := setupChatFixture(t, events...)
		restarted.worker.room(testGroup).freshGeneration = "another-generation"
		first.links.interruptAdvance = nil
		restarted.links, restarted.worker.service.deps.Links = first.links, first.links
		restarted.worker.checkLinkedChat(testGroup)
		<-restarted.worker.room(testGroup).output.Reader.Done
		if restarted.links.seq.Load() != 2 || len(restarted.posted) != 2 ||
			restarted.posted[0].Text != possibleDuplicatePrefix+first.posted[0].Text ||
			strings.HasPrefix(restarted.posted[1].Text, possibleDuplicatePrefix) {
			t.Fatalf("restart did not mark only the ambiguous head: cursor=%d, posts=%+v", restarted.links.seq.Load(), restarted.posted)
		}
	})
}

func TestTelegramRestartMarksEveryPartOfTheRetainedHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parts := []string{"first part", "second part", "third part", "fourth part"}
		events := []conversation.Event{agentText(1, multipartText(parts...)), agentText(2, "following")}
		first := setupChatFixture(t, events...)
		first.reply = func(post sendMessage) (*http.Response, error) {
			if strings.Contains(post.Text, parts[1]) {
				// The provider accepted two posts before the worker went away.
				first.worker.cancel()
			}
			return nil, nil
		}
		first.worker.checkLinkedChat(testGroup)
		<-first.worker.room(testGroup).output.Reader.Done
		if first.links.seq.Load() != 0 || len(first.posted) != 2 {
			t.Fatalf("old worker did not stop after two posts before the event checkpoint: cursor=%d posts=%d",
				first.links.seq.Load(), len(first.posted))
		}
		for i, post := range first.posted {
			if !strings.Contains(post.Text, parts[i]) || strings.HasPrefix(post.Text, possibleDuplicatePrefix) {
				t.Errorf("old worker posted the wrong part or marked a live post: index=%d", i)
			}
		}

		restarted := setupChatFixture(t, events...)
		restarted.worker.room(testGroup).freshGeneration = ""
		restarted.links, restarted.worker.service.deps.Links = first.links, first.links
		restarted.worker.checkLinkedChat(testGroup)
		<-restarted.worker.room(testGroup).output.Reader.Done
		if restarted.links.seq.Load() != 2 || len(restarted.posted) != len(parts)+1 {
			t.Fatalf("restart did not post every retained part once and drain the next event: cursor=%d posts=%d",
				restarted.links.seq.Load(), len(restarted.posted))
		}
		for i, part := range parts {
			post := restarted.posted[i].Text
			if !strings.Contains(post, part) || !strings.HasPrefix(post, possibleDuplicatePrefix) {
				t.Errorf("retained part %d was out of order or missing its marker", i)
			}
		}
		if next := restarted.posted[len(parts)].Text; !strings.HasSuffix(next, "following") || strings.HasPrefix(next, possibleDuplicatePrefix) {
			t.Fatal("the following event was not posted normally")
		}
	})
}

type idleRestartSource struct {
	*outputSource
	publish <-chan struct{}
}

func (s idleRestartSource) Events(_ context.Context, _, _ string, after uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	current := s.current
	select {
	case <-s.publish:
		current.Status, current.EventSeq = conversation.StatusStopped, 1
		if after == 0 {
			return []conversation.Event{agentText(1, "later")}, nil, current, nil
		}
	default:
	}
	return nil, nil, current, nil
}

func TestTelegramIdleRestartDoesNotMarkLaterLiveOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		f.source.current.Status = conversation.StatusActive
		room := f.worker.room(testGroup)
		room.freshGeneration = ""
		publish := make(chan struct{})
		f.worker.service.deps.Conversations = idleRestartSource{f.source, publish}
		f.worker.checkLinkedChat(testGroup)
		synctest.Wait()
		close(publish)
		<-room.output.Reader.Done
		if f.links.seq.Load() != 1 || len(f.posted) != 1 || strings.HasPrefix(f.posted[0].Text, possibleDuplicatePrefix) {
			t.Fatalf("idle restart marked later live output: cursor=%d, posts=%+v", f.links.seq.Load(), f.posted)
		}
	})
}

type readyProfile struct{ profile environment.Profile }

func (s readyProfile) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return []environment.Profile{s.profile}, nil
}

type closeFixture struct {
	CloseOperations
	answered string
}

func (*closeFixture) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return nil, nil
}

func (*closeFixture) CloseHeadless(_ context.Context, owner, session, _ string) (terminal.CloseOperation, error) {
	return terminal.CloseOperation{ID: "close", OwnerID: owner, SessionID: session, State: terminal.CloseQuestion,
		Answers: []terminal.CloseAnswer{terminal.AnswerKeep, terminal.AnswerDelete}}, nil
}

func (s *closeFixture) AnswerClose(_ context.Context, owner, session, id, answer string) (terminal.CloseOperation, error) {
	s.answered = answer
	return terminal.CloseOperation{ID: id, OwnerID: owner, SessionID: session, State: terminal.CloseKept}, nil
}

type roomNameTestSandbox struct{}

func (roomNameTestSandbox) Get(_ context.Context, owner, id string) (session.Record, error) {
	if owner != "owner" || id != "sandbox" {
		return session.Record{}, session.ErrNotFound
	}
	return session.Record{DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}, nil
}

type unconfirmedRoomLink struct{ *testLinks }

func (unconfirmedRoomLink) InsertTelegramConnectedLink(context.Context, Link, uint64) (string, error) {
	return "", errors.New("link outcome unknown")
}

func TestTelegramUnconfirmedCreateAndLinkNoticesUseTheSandboxName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w := f.worker
		w.service.deps.Sandboxes = roomNameTestSandbox{}
		w.service.deps.Links = unconfirmedRoomLink{f.links}
		r := w.room(testOwner)
		w.presentWizard(t.Context(), r, wizardView{text: "Creating…"})
		messageID := r.wizardCard.id
		created := conversation.Conversation{ID: "internal-room-id", SessionID: "sandbox"}
		w.wizardCreateFailedFromStep(r, conversation.Configuration{}, "", created, conversation.ErrUnconfirmed, nil, nil)
		w.linkCreatedRoom(t.Context(), r, created)
		w.wizardCreateFailedFromStep(r, conversation.Configuration{}, "", conversation.Conversation{}, conversation.ErrUnconfirmed, nil, nil)

		want := []string{
			"Pandbox could not confirm creation of himalia. " + wizardWebCheck("himalia"),
			"Pandbox created himalia but could not confirm the chat link. " + wizardWebCheck("himalia"),
			"Pandbox could not confirm creation of this room. " + wizardWebCheck("this room"),
		}
		if messageID == 0 || len(f.posted) != 1 || len(f.edits) != len(want) || r.wizardBlocked != want[2] {
			t.Fatalf("unexpected create/link presentation: posts=%+v, edits=%+v, block=%q", f.posted, f.edits, r.wizardBlocked)
		}
		for i, text := range want {
			if got := f.edits[i]; got.MessageID != messageID || got.ChatID != testOwner || got.Text != text ||
				got.Keyboard == nil || len(got.Keyboard.Buttons) != 0 {
				t.Errorf("edit %d = %+v, want %q on wizard message %d with no buttons", i+1, got, text, messageID)
			}
		}
	})
}

func TestTelegramNewTextStatusCancelAndClose(t *testing.T) {
	for _, mode := range []string{"Solo", "Pair"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				w := f.worker
				f.links.link = Link{}
				f.source.current.OwnerID = w.owner
				f.source.current.SessionID = "sandbox"
				w.service.deps.Sandboxes = roomNameTestSandbox{}
				f.source.current.Participants[0].State = conversation.AgentWorking
				f.source.current.Participants[0].TurnID = "running-turn"
				turnStarted := time.Unix(1, 0)
				f.source.current.Participants[0].TurnStartedAt = &turnStarted
				setupWizardFixture(t, w)
				closer := &closeFixture{}
				w.service.deps.Closer, w.service.deps.CloseOps = closer, closer
				var invalidations [][2]string
				w.service.deps.ConversationChanged = func(owner, sandbox string) {
					invalidations = append(invalidations, [2]string{owner, sandbox})
				}
				dm := chat{ID: testOwner, Type: "private"}
				r := w.room(testOwner)
				send := func(id int64, sender int64, text string, reply bool) {
					m := message{ID: id, Chat: dm, From: &user{ID: sender}, Text: text, Date: 2}
					if reply {
						m.ReplyTo = &repliedMessage{ID: 900}
					}
					done := make(chan struct{})
					w.handle(update{Message: &m, settled: func() { close(done) }})
					<-done
				}
				press := func(label string) {
					t.Helper()
					tap := callbackFor(t, r, label)
					tap.Message.Chat = dm
					w.handleCallback(tap)
				}
				send(1, testOwner, "/new", false)
				wizardMessageID := r.menu.messageID
				if mode == "Pair" {
					press("Pair")
				}
				press("This project")
				press("Next")
				press("Ready profile")
				press("No repository")
				previous := r.menu
				send(8, testOwner, "keep my draft", false)
				if r.menu != previous {
					t.Fatal("arbitrary text reset the wizard")
				}
				modelView := r.wizard.text
				send(9, testOwner, " new ", false)
				if r.wizard.text != modelView || previous.messageID != r.menu.messageID || r.menu == previous {
					t.Fatal("fresh new did not reopen the selected model step on the same message")
				}
				for key := range previous.choices {
					w.handleCallback(callbackQuery{ID: "expired", Data: key, From: user{ID: testOwner}, Message: &message{ID: previous.messageID, Date: 1, Chat: dm}})
				}
				if r.wizard.text != modelView || len(f.source.created) != 0 {
					t.Fatal("a stale button changed the reopened wizard")
				}
				press("Codex · GPT-6.1 Sol")
				press("Medium")
				if mode == "Pair" {
					claude, _ := agents.Lookup(agents.Claude)
					press("Claude · " + claude.Models[0].Label)
					press(claude.Efforts[0].Label)
				}
				if r.output.Reader == nil {
					t.Fatal("final effort did not create and link the room")
				}
				if r.freshGeneration != *f.links.generation.Load() {
					t.Fatal("fresh wizard link did not carry the inserted generation to output")
				}
				changed := [2]string{w.owner, "sandbox"}
				if len(invalidations) != 1 || invalidations[0] != changed {
					t.Fatalf("confirmed creation did not invalidate its conversation list: %v", invalidations)
				}
				<-r.output.Reader.Done
				ready := f.edits[len(f.edits)-1]
				if r.menu != nil || ready.MessageID != wizardMessageID || len(f.posted) != 1 ||
					ready.Text != readyText("himalia", mode == "Pair") || len(ready.Keyboard.Buttons) != 0 {
					t.Fatalf("the named room did not replace the wizard on its original message: %+v", ready)
				}
				if strings.Contains(ready.Text, "/resume") ||
					strings.Contains(ready.Text, "/peer <message>") != (mode == "Pair") {
					t.Fatalf("Ready showed the wrong slash commands: %s", ready.Text)
				}
				t.Logf("Ready payload:\n%s", ready.Text)
				assertCommandWrite(t, f.commandWrites[0], "setMyCommands", testOwner, mode == "Pair")
				if len(f.source.created) != 1 {
					t.Fatalf("create attempts = %d", len(f.source.created))
				}
				request := f.source.created[0]
				if (request.Peer != nil) != (mode == "Pair") || request.ProfileRevision != 4 || !request.AgentFullAccess ||
					request.Primary.Effort != "medium" || request.RepositoryID != "" || request.Messenger || request.MessengerScope != "" || f.links.seq.Load() != 27 {
					t.Fatalf("wrong create request or initial checkpoint: %+v", request)
				}
				config, _, err := w.service.config(t.Context(), w.owner)
				if err != nil || config.WizardMessenger != string(session.MessengerProject) {
					t.Fatalf("No repository changed the saved Messenger choice: %v", err)
				}
				f.source.current.Status = conversation.StatusActive
				send(10, testOwner, "new", false)
				if f.count("Close it first with /close.", testOwner) != 1 || len(f.source.created) != 1 {
					t.Fatal("new in the linked chat did not refuse to create a second room")
				}
				send(2, testOwner+1, "foreign input", false)
				send(3, testOwner, "hello agent", false)
				send(4, testOwner, "status", true)
				send(5, testOwner, "status", false)
				if len(f.source.inputs) != 1 || f.source.inputs[0].Text != "hello agent" || f.count(roomCommandUsage, testOwner) != 1 {
					t.Fatal("status/input ordering or owner guard failed")
				}
				if f.count("Sandbox · himalia", testOwner) != 1 || f.count("Room conversation", testOwner) != 0 {
					t.Fatalf("room presentation did not use the sandbox name: %+v", f.posted)
				}
				send(11, testOwner, "/cancel", false)
				if len(f.source.ops) != 1 || f.source.ops[0].ExpectedTurnID != "running-turn" {
					t.Fatal("cancel did not fence the shown turn")
				}
				send(12, testOwner, "/close", false)
				press("Keep")
				if closer.answered != "keep" || f.links.link != (Link{}) {
					t.Fatal("close did not keep and unlink the sandbox")
				}
				wantClose := "Sandbox retained. The conversation ended and stays stopped."
				if mode == "Pair" {
					wantClose = "Sandbox retained. The pair ended; its conversation stays stopped."
				}
				if f.wizardEditCount(wantClose) != 1 {
					t.Fatalf("the final close message was missing: %+v", f.edits)
				}
				t.Logf("Confirmed close: %s", wantClose)
				if len(invalidations) != 2 || invalidations[1] != changed {
					t.Fatalf("confirmed close did not invalidate its conversation list: %v", invalidations)
				}
			})
		})
	}
}
