package mattermost

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type restartConversations struct {
	Conversations
	mu      sync.Mutex
	current conversation.Conversation
	events  []conversation.Event
	wake    chan struct{}
	reads   []uint64
}

func (s *restartConversations) Get(context.Context, string, string) (conversation.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current, nil
}

func (s *restartConversations) ChatFileDeliveryOpen(context.Context, string, string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.current.Status.Terminal() && s.current.StopStatus == "", nil
}

func (s *restartConversations) Events(_ context.Context, _, _ string, after uint64, _ int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, after)
	var batch []conversation.Event
	for _, event := range s.events {
		if event.Seq > after {
			batch = append(batch, event)
		}
	}
	return batch, s.wake, s.current, nil
}

func (*restartConversations) ReleaseWaiter(string, <-chan struct{}) {}

func (s *restartConversations) publish(seq uint64, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, conversation.Event{Seq: seq, Role: conversation.Primary, Type: conversation.EventAgentText, Data: map[string]any{"text": text}})
	s.current.EventSeq = max(s.current.EventSeq, seq)
	close(s.wake)
	s.wake = make(chan struct{})
}

func TestRestartReaderStartsAtSnapshotAndCoversPublicationRace(t *testing.T) {
	conversations := &restartConversations{wake: make(chan struct{}), current: conversation.Conversation{
		ID: "bound-conversation", Status: conversation.StatusActive, EventSeq: 2,
		Participants: []conversation.Participant{
			{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.2-sol", Effort: "high"}},
			{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
		},
	}}
	conversations.publish(1, "Already published during the outage")
	var afterSnapshot sync.Once
	output := make(chan post, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/channels/bound-channel/posts":
			_ = json.NewEncoder(w).Encode(receiptPage())
		case "/api/v4/config/client":
			// The reader has read its snapshot and has not yet queried
			// events. One old event is still waiting for publication.
			afterSnapshot.Do(func() {
				conversations.publish(2, "Already reflected in the snapshot")
				conversations.publish(3, strings.Repeat("é🧪", 8))
			})
			_ = json.NewEncoder(w).Encode(map[string]string{"MaxPostSize": "44"})
		case "/api/v4/channels/bound-channel":
			_ = json.NewEncoder(w).Encode(channel{ID: "bound-channel", Type: "P"})
		case "/api/v4/channels/bound-channel/members/bot", "/api/v4/channels/bound-channel/members/chat-owner":
			w.WriteHeader(http.StatusOK)
		case "/api/v4/posts":
			var p post
			_ = json.NewDecoder(r.Body).Decode(&p)
			output <- p
			p.ID = "answer"
			_ = json.NewEncoder(w).Encode(p)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	config := credentials.MattermostConfig{ServerURL: server.URL, BotID: "bot", PublicURL: "https://pandbox.example"}
	scope := instance(config)
	r := &room{id: "bound-channel"}
	link := Link{Instance: linkScope(server.URL), ChannelID: r.id, ConversationID: conversations.current.ID}
	store := &replayLinkStore{link: link}
	w := &worker{ctx: ctx, client: newClient(server.URL, "bot"), owner: "owner", config: config, scope: scope,
		server: link.Instance, bound: chatintegrations.Binding{Instance: scope, UserID: "chat-owner"}, outputPacer: delivery.NewPacer(0, nil),
		service: New(Dependencies{Links: store, Conversations: conversations, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})}
	w.service.worker = w
	defer r.output.Stop()
	if err := w.resumeReader(ctx, r, link); err != nil {
		t.Fatal("could not attach linked room")
	}
	firstReader := r.output.Reader
	if w.resumeReader(ctx, r, link) != nil || r.output.Reader != firstReader {
		t.Fatal("reattaching the channel replaced its reader")
	}
	var got strings.Builder
	for range 2 {
		select {
		case p := <-output:
			if p.ChannelID != r.id || utf8.RuneCountInString(p.Message) > 44 ||
				p.Props["override_username"] != "Primary · Codex · GPT-6.2 Sol" ||
				p.Props["override_icon_url"] != "https://pandbox.example/agent-icons/codex.png" {
				t.Fatalf("invalid agent post: %+v", p)
			}
			got.WriteString(p.Message)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for output after the snapshot")
		}
	}
	if want := strings.Repeat("é🧪", 8); got.String() != want {
		t.Fatalf("output = %q, want %q", got.String(), want)
	}
	conversations.mu.Lock()
	reads := slices.Clone(conversations.reads)
	conversations.mu.Unlock()
	if len(reads) == 0 || reads[0] != 2 {
		t.Fatalf("reader cursors = %v, want snapshot state_seq 2", reads)
	}
}

func TestAnswerSplitsDefinitivePayloadRejection(t *testing.T) {
	const prefix = "**Peer · Claude Code**\n\n"
	var messages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p post
		_ = json.NewDecoder(r.Body).Decode(&p)
		if len(p.Message) > len(prefix)+8 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		messages = append(messages, p.Message)
		_ = json.NewEncoder(w).Encode(p)
	}))
	defer server.Close()
	w := &worker{client: newClient(server.URL, "bot"),
		ctx:     t.Context(),
		config:  credentials.MattermostConfig{PublicURL: "https://pandbox.example"},
		service: New(Dependencies{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})}
	w.presentation.Store(&installation.ChatPresentation{AuthorDisplay: installation.ChatAuthorLine})
	pair := conversation.Conversation{Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}}
	sender := testEventSender(w, "channel")
	if result := sender.postAnswerPart(t.Context(), w.answerIdentity(pair, conversation.Event{Role: conversation.Peer}), "🧪🧪🧪🧪", &answerThread{root: "peer-root"}); len(result) != 2 || !result.settled() {
		t.Fatalf("split delivery: %+v", result)
	}
	if want := []string{prefix + "🧪🧪", "🧪🧪"}; !slices.Equal(messages, want) {
		t.Fatalf("posts = %q, want %q", messages, want)
	}
}

func TestAnswerPartRetriesWithTheSameMattermostID(t *testing.T) {
	synctest.Test(t, checkAnswerPartRetriesWithTheSameMattermostID)
}

func checkAnswerPartRetriesWithTheSameMattermostID(t *testing.T) {
	attempts := make(chan post, 2)
	server := pipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p post
		_ = json.NewDecoder(r.Body).Decode(&p)
		attempts <- p
		if len(attempts) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(post{ID: "one-accepted-post"})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	w := &worker{ctx: ctx, client: pipeClient(server, "bot"), service: New(Dependencies{})}
	identity := answerIdentity{prefix: "**Peer**\n\n", props: map[string]any{"from_webhook": "true"}}
	sender := testEventSender(w, "room")
	if result := sender.postAnswerPart(ctx, identity, "answer", nil); len(result) != 1 || !result.settled() {
		t.Fatalf("retry delivery: %+v", result)
	}
	first, second := <-attempts, <-attempts
	if first.PendingPostID == "" || first.PendingPostID != second.PendingPostID ||
		first.ChannelID != second.ChannelID || first.Message != second.Message ||
		first.Props["from_webhook"] != "true" || second.Props["from_webhook"] != "true" {
		t.Fatalf("retry changed its delivery identity: %+v %+v", first, second)
	}
}

func TestAnswerRateLimitDoesNotExtendUncertainPostWindow(t *testing.T) {
	synctest.Test(t, checkAnswerRateLimitDoesNotExtendUncertainPostWindow)
}

func checkAnswerRateLimitDoesNotExtendUncertainPostWindow(t *testing.T) {
	attempts := make(chan post, 4)
	server := pipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p post
		_ = json.NewDecoder(r.Body).Decode(&p)
		attempts <- p
		if len(attempts) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	w := &worker{ctx: ctx, client: pipeClient(server, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "room")
	result := sender.postAnswerPart(ctx, answerIdentity{}, "answer", nil)
	if result.outcome() != deliveryUnconfirmed || len(attempts) != 2 || ctx.Err() != nil {
		t.Fatalf("outcome=%v, attempts=%d, context=%v", result, len(attempts), ctx.Err())
	}
	first, second := <-attempts, <-attempts
	if first.PendingPostID == "" || first.PendingPostID != second.PendingPostID {
		t.Fatalf("unsafe pending IDs: %q, %q", first.PendingPostID, second.PendingPostID)
	}
}

func TestRetryAfterKeepsLongDelays(t *testing.T) {
	if got := retryAfter("120"); got != 120*time.Second {
		t.Fatalf("numeric Retry-After = %s", got)
	}
	date := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	if got := retryAfter(date); got < 118*time.Second || got > 120*time.Second {
		t.Fatalf("date Retry-After = %s", got)
	}
}
