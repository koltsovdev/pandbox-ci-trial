package telegram

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func setFeedPair(f *chatFixture) {
	f.source.current.Participants = []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}
}

func partnerEvent(seq uint64, from conversation.Role, id, text string) conversation.Event {
	event := thinkingEvent(seq, "")
	event.Type, event.Role = conversation.EventMessage, from
	event.Agent = "codex"
	if from == conversation.Peer {
		event.Agent = "claude"
	}
	event.Data = map[string]any{"from": string(from), "to": string(from.Other()), "message_id": id, "text": text}
	return event
}

func partnerOutcome(seq uint64, kind string, to conversation.Role, id, reason string) conversation.Event {
	return conversation.Event{Seq: seq, Type: kind, Role: to, Data: map[string]any{"message_id": id, "to": string(to), "reason": reason}}
}

func TestTelegramFeedPartnerRootsAndDeliveryStates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := partnerEvent(1, conversation.Primary, "first", "Please check **the rebuild**.")
		next := partnerEvent(3, conversation.Primary, "next", "Check the second result.")
		back := partnerEvent(6, conversation.Peer, "back", "Here is what I found.")
		unknown := partnerOutcome(7, conversation.EventMessageUnknown, conversation.Primary, "back", "process_ended")
		duplicate := unknown
		duplicate.Seq++
		f := setupChatFixture(t, first, toolEvent(2, "started"), next,
			partnerOutcome(4, conversation.EventMessageDelivered, conversation.Peer, "first", ""),
			partnerOutcome(5, conversation.EventMessageDropped, conversation.Peer, "next", "sandbox_recovery_required"),
			back, unknown, duplicate)
		setFeedPair(f)
		writes := useRichActivityFixture(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		assertFeedWrites(t, *writes, []int64{0, 1, 0, 1, 2, 0, 3}, [][]string{
			{"<b>Primary · Codex</b>", "Codex → Claude · accepted by Pandbox", "Please check <b>the rebuild</b>."},
			{"Codex → Claude · accepted by Pandbox", "Running shell"},
			{"Codex → Claude · accepted by Pandbox", "Check the second result."},
			{"Codex → Claude · delivered", "Running shell", "Please check <b>the rebuild</b>."},
			{"Codex → Claude · not delivered: the sandbox could not be recovered automatically", "Check the second result."},
			{"<b>Peer · Claude Code</b>", "Claude → Codex · accepted by Pandbox", "Here is what I found."},
			{"Claude → Codex · delivery unknown: process ended", "Here is what I found."},
		})
		if got := f.links.seq.Load(); got != 8 {
			t.Fatalf("cursor = %d", got)
		}
		t.Logf("Telegram O12 not delivered: %s", (*writes)[4].Rich.HTML)
		t.Logf("Telegram O12 delivery unknown: %s", (*writes)[6].Rich.HTML)
	})
}

func TestTelegramFeedPartnerEditRetriesSamePostAndSurvivesPresentationChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, partnerEvent(1, conversation.Primary, "peer-message", "Review this."),
			partnerOutcome(2, conversation.EventMessageDelivered, conversation.Peer, "peer-message", ""))
		setFeedPair(f)
		attempts := 0
		edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
			if f.links.seq.Load() != 1 || edit.ID != 1 {
				t.Fatalf("wrong target or early cursor: %+v, seq=%d", edit, f.links.seq.Load())
			}
			attempts++
			if attempts == 1 {
				f.worker.presentation.Store(&installation.ChatPresentation{AuthorDisplay: installation.ChatAuthorBot})
				return nil, context.DeadlineExceeded
			}
			return botRefusal(400, 400, notModifiedDescription)
		})
		w := f.worker
		w.checkLinkedChat(testGroup)
		r := w.room(testGroup)
		<-r.output.Reader.Done
		if f.links.seq.Load() != 2 || len(*edits) != 2 || (*edits)[0] != (*edits)[1] ||
			!strings.HasPrefix((*edits)[1].Text, "Primary · Codex\n\n") || f.count("accepted by Pandbox", testGroup) != 1 {
			t.Fatalf("retry changed the target, author or body: %+v", *edits)
		}
		t.Logf("Telegram O12 accepted: %q", f.posted[0].Text)
		t.Logf("Telegram O12 delivered: %q", (*edits)[1].Text)
	})
}

func TestTelegramFeedPartnerDeletedPostWaitsForStandaloneStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, partnerEvent(1, conversation.Primary, "peer-message", "Review this."),
			partnerOutcome(2, conversation.EventMessageUnknown, conversation.Primary, "peer-message", "unverified"),
			partnerOutcome(3, conversation.EventMessageUnknown, conversation.Peer, "peer-message", "process_ended"),
			thinkingEvent(4, "Output still flows."))
		setFeedPair(f)
		edits := trackCardEdits(t, f, func(edit cardEditRequest) (*http.Response, error) {
			if edit.ID != 1 || f.links.seq.Load() != 2 {
				t.Errorf("edit used the wrong bound recipient or checkpoint: %+v", edit)
			}
			return botRefusal(400, 400, editNotFoundDescription)
		})
		var statuses []string
		f.reply = func(post sendMessage) (*http.Response, error) {
			if !strings.Contains(post.Text, "delivery unknown") {
				return nil, nil
			}
			if got := f.links.seq.Load(); got != 2 {
				t.Errorf("standalone status advanced the cursor before ACK: %d", got)
			}
			statuses = append(statuses, post.Text)
			if len(statuses) == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		const want = "Primary · Codex\n\nCodex → Claude · delivery unknown: process ended"
		if f.links.seq.Load() != 4 || len(*edits) != 1 || !slices.Equal(statuses, []string{want, possibleDuplicatePrefix + want}) ||
			f.count("accepted by Pandbox", testGroup) != 1 || f.count("Output still flows.", testGroup) != 1 {
			t.Fatalf("deleted partner post: edits=%+v statuses=%q seq=%d", *edits, statuses, f.links.seq.Load())
		}
	})
}

func TestTelegramFeedPartnerReservesRichBlocksForAddressAndFooter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := strings.Repeat("x\n\n", richBlockLimit-richChromeBlocks-1) + "last paragraph"
		f := setupChatFixture(t, partnerEvent(1, conversation.Primary, "peer-message", body), toolEvent(2, "started"))
		setFeedPair(f)
		writes := useRichActivityFixture(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		assertFeedWrites(t, *writes, []int64{0, 0, 1}, [][]string{
			{"Codex → Claude · accepted by Pandbox"},
			{"last paragraph"},
			{"Codex → Claude · accepted by Pandbox", "Running shell"},
		})
		if blocks := strings.Count((*writes)[2].Rich.HTML, "<p>"); blocks != richBlockLimit-1 {
			t.Fatalf("edited root has %d blocks with one reserved for recovery, want %d", blocks, richBlockLimit-1)
		}
	})
}

func TestTelegramFeedPartnerDeliveryDoesNotGuessAcrossRelink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		setFeedPair(f)
		edits := trackCardEdits(t, f, nil)
		old := testOutputSink(f)
		if result := old.SendEvent(t.Context(), f.source.current, partnerEvent(1, conversation.Primary, "old-id", "old link")); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		wrong := partnerOutcome(2, conversation.EventMessageDelivered, conversation.Primary, "old-id", "")
		if result := old.SendEvent(t.Context(), f.source.current, wrong); result.Outcome != delivery.Ignored {
			t.Fatal(result)
		}
		generation := "replacement"
		f.links.generation.Store(&generation)
		fresh := testOutputSink(f)
		right := partnerOutcome(3, conversation.EventMessageDelivered, conversation.Peer, "old-id", "")
		if result := fresh.SendEvent(t.Context(), f.source.current, right); result.Outcome != delivery.Ignored {
			t.Fatal(result)
		}
		if len(*edits) != 0 || len(f.posted) != 1 {
			t.Fatalf("a mismatched receipt changed the earlier link: posts=%v, edits=%v", f.posted, *edits)
		}
	})
}

func TestTelegramFeedSandboxMessagesKeepNamesAndFitContinuations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		long := strings.Repeat("🚀", 4300)
		event := conversation.Event{Seq: 1, Type: conversation.EventSandboxMessage, Role: conversation.Primary, Data: map[string]any{
			"from": bson.D{{Key: "sandbox", Value: "thebe"}, {Key: "session_id", Value: "secret-source-id"}},
			"to":   bson.M{"sandbox": "io", "session_id": "secret-target-id"}, "admission": "unconfirmed", "text": long,
		}}
		named := conversation.Event{Seq: 2, Type: conversation.EventSandboxMessage, Data: map[string]any{
			"from": map[string]any{"sandbox": "io"}, "to": map[string]any{"sandbox": "thebe"}, "text": "Here is the **reply**.",
		}}
		missingName := conversation.Event{Seq: 3, Type: conversation.EventSandboxMessage, Data: map[string]any{
			"from": map[string]any{"session_id": "secret-source-id"}, "to": map[string]any{"sandbox": "thebe"}, "text": "missing name",
		}}
		f := setupChatFixture(t, event, named, missingName)
		setFeedPair(f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 4 || f.links.seq.Load() != 3 {
			t.Fatalf("posts=%d, cursor=%d", len(f.posted), f.links.seq.Load())
		}
		prefix := "thebe → io (Pandbox could not confirm that it was admitted): "
		first, ok := strings.CutPrefix(f.posted[0].Text, prefix)
		if !ok || first+f.posted[1].Text+f.posted[2].Text != long || f.posted[3].Text != "io → thebe: Here is the reply." {
			t.Fatal("the Messenger text or its neutral heading changed")
		}
		for _, post := range f.posted {
			if textWidth(post.Text) > textLimit || !utf8.ValidString(post.Text) ||
				strings.Contains(post.Text, "secret-") || strings.Contains(post.Text, "Codex") {
				t.Fatalf("invalid neutral post (width=%d): %q", textWidth(post.Text), post.Text[:min(140, len(post.Text))])
			}
		}
		title := agentTextEntity{Type: "bold", Length: textWidth(strings.TrimSuffix(prefix, " "))}
		if !slices.Equal(f.posted[0].Entities, []agentTextEntity{title}) {
			t.Fatalf("the sandbox heading is not the only bold text: %v", f.posted[0].Entities)
		}
		for _, post := range f.posted[1:3] {
			if len(post.Entities) != 0 {
				t.Fatalf("long plain text has unexpected entities: %v", post.Entities)
			}
		}
		entities := f.posted[3].Entities
		if len(entities) != 2 || entities[0] != (agentTextEntity{Type: "bold", Length: textWidth("io → thebe:")}) || entities[1].Type != "bold" ||
			entities[1].Offset != textWidth("io → thebe: Here is the ") || entities[1].Length != textWidth("reply") {
			t.Fatalf("bold fell outside its text after the sandbox names: %+v", entities)
		}
		if f.worker.room(testGroup).activity.placement.Anchor(conversation.Primary) != nil {
			t.Fatal("Messenger changed a participant anchor")
		}
		t.Logf("Telegram O13 Messenger: %q", f.posted[3].Text)
		t.Logf("Telegram O13 uncertain heading: %q", f.posted[0].Text[:len(prefix)])
	})
}

func TestTelegramFeedSandboxResumeKeepsTheConfirmedPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		event := conversation.Event{Seq: 1, Type: conversation.EventSandboxMessage, Data: map[string]any{
			"from": map[string]any{"sandbox": "thebe"}, "to": map[string]any{"sandbox": "io"},
			"text": strings.Repeat("x", textLimit) + " END",
		}}
		f := setupChatFixture(t, event)
		attempts := 0
		f.reply = func(message sendMessage) (*http.Response, error) {
			if strings.HasSuffix(message.Text, " END") {
				if f.links.seq.Load() != 0 {
					t.Fatalf("advanced before the continuation was confirmed: %d", f.links.seq.Load())
				}
				attempts++
				if attempts == 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return nil, nil
		}
		w := f.worker
		w.checkLinkedChat(testGroup)
		r := w.room(testGroup)
		<-r.output.Reader.Done
		if f.links.seq.Load() != 1 || f.count("thebe → io:", testGroup) != 1 || attempts != 2 {
			t.Fatalf("Resume retried the wrong parts: seq=%d, continuations=%d", f.links.seq.Load(), attempts)
		}
	})
}

func TestTelegramWebInputIsLiteralAndResumesWithoutRepeatingPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := "  /command @channel\n<>& **literal**\n" + strings.Repeat("🚀", textLimit) + "\nEND"
		event := conversation.Event{Seq: 3, Type: conversation.EventUserInput, Role: conversation.Peer, Data: map[string]any{"from_web": true, "text": text}}
		f := setupChatFixture(t,
			conversation.Event{Seq: 1, Type: conversation.EventUserInput, Data: map[string]any{"from_web": true, "text": "before link"}},
			conversation.Event{Seq: 2, Type: conversation.EventUserInput, Data: map[string]any{"text": "API or old input"}},
			event)
		f.worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools | installation.ChatMessageBetweenAgents |
			installation.ChatMessageSystem})
		f.links.seq.Store(1)
		attempts := 0
		f.reply = func(message sendMessage) (*http.Response, error) {
			if strings.HasSuffix(message.Text, "\nEND") {
				attempts++
				if attempts == 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return nil, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if f.links.seq.Load() != 3 || f.count("Message from the web:", testGroup) != 1 || attempts != 2 {
			t.Fatalf("cursor=%d, final attempts=%d, posts=%d", f.links.seq.Load(), attempts, len(f.posted))
		}
		var quoted strings.Builder
		for index, post := range f.posted {
			entities := post.Entities
			if index == 0 {
				if len(entities) == 0 || entities[0] != (agentTextEntity{Type: "bold", Length: textWidth("Message from the web:")}) {
					t.Fatalf("the web title is not bold: %+v", entities)
				}
				entities = entities[1:]
			}
			if len(entities) != 1 || entities[0].Type != "pre" || textWidth(post.Text) > textLimit ||
				strings.Contains(post.Text, "@channel") {
				t.Fatalf("invalid quote: %+v", post.Entities)
			}
			if index != len(f.posted)-1 { // The final continuation is retried with identical text.
				quoted.WriteString(strings.TrimPrefix(post.Text, "Message from the web:\n\n"))
			}
		}
		if strings.ReplaceAll(quoted.String(), "\u200b", "") != text {
			t.Fatal("quoted text differs from the committed input")
		}
	})
}

func TestTelegramFeedRefusalsAreSeparateFromExistingActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unavailable := partnerEvent(2, conversation.Primary, "", "")
		unavailable.Type, unavailable.Data["code"] = conversation.EventMessageRefused, "peer_unavailable"
		refused := partnerEvent(3, conversation.Primary, "", "")
		refused.Type, refused.Data["reason"] = conversation.EventMessageRefused, "The inbox is full."
		first := partnerEvent(5, conversation.Peer, "", "")
		first.Type, first.Data["reason"] = conversation.EventMessageRefused, "The inbox is full."
		peerTool := toolEvent(6, "started")
		peerTool.Role = conversation.Peer
		f := setupChatFixture(t, thinkingEvent(1, "Check the inbox."), unavailable, refused, toolEvent(4, "started"), first, peerTool)
		setFeedPair(f)
		f.worker.presentation.Store(&installation.ChatPresentation{ThinkingDetails: true, AuthorDisplay: installation.ChatAuthorBot})
		writes := useRichActivityFixture(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		assertFeedWrites(t, *writes, []int64{0, 0, 0, 1, 0, 4}, [][]string{
			{"Check the inbox."},
			{"Codex could not reach Claude: it is unavailable. Codex continues on its own."},
			{"Message to Claude refused: The inbox is full."},
			{"Check the inbox.", "Running shell"},
			{"Message to Codex refused: The inbox is full."},
			{"Message to Codex refused: The inbox is full.", "Running shell"},
		})
		for _, write := range *writes {
			if strings.Contains(write.Rich.HTML, "<b>Primary") || strings.Contains(write.Rich.HTML, "<b>Peer") {
				t.Fatalf("Bot only emitted an author line: %s", write.Rich.HTML)
			}
		}
		t.Logf("Telegram E10 unavailable: %s", (*writes)[1].Rich.HTML)
		t.Logf("Telegram E10 refused: %s", (*writes)[2].Rich.HTML)
	})
}

func TestTelegramFeedAgentNoticesFollowMeaningfulTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		status := func(seq uint64, role conversation.Role, generation int, data map[string]any) conversation.Event {
			return conversation.Event{Seq: seq, Role: role, Generation: generation, Type: conversation.EventAgentStatus, Data: data}
		}
		wait := map[string]any{"state": "pending", "waiting": bson.D{{Key: "cause", Value: "capacity"}, {Key: "since", Value: "time"}}}
		start := map[string]any{"state": "starting", "waiting": nil}
		restart := map[string]any{"state": "restarting", "reason": "process_exited"}
		unavailable := map[string]any{"state": "unavailable", "reason": "restart_budget_exhausted"}
		f := setupChatFixture(t, thinkingEvent(1, "first"),
			status(2, conversation.Peer, 1, map[string]any{"state": "ready"}), thinkingEvent(3, "continuation"),
			status(4, conversation.Peer, 1, wait), status(5, conversation.Peer, 1, wait),
			status(6, conversation.Peer, 1, start), status(7, conversation.Peer, 1, start),
			status(8, conversation.Peer, 2, restart), status(9, conversation.Peer, 3, restart),
			status(10, conversation.Peer, 2, unavailable), // older process
			status(11, conversation.Peer, 3, unavailable), status(12, conversation.Peer, 3, unavailable),
			status(13, conversation.Peer, 3, map[string]any{"state": "unavailable", "reason": "agent_error", "message": "routine detail"}),
			status(14, conversation.Peer, 4, map[string]any{"state": "working"}),
			status(15, conversation.Peer, 4, unavailable), // meaningful new transition
			status(16, conversation.Primary, 1, map[string]any{"state": "unavailable", "reason": "sandbox_recovery_required"}))
		setFeedPair(f)
		writes := useRichActivityFixture(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		assertFeedWrites(t, *writes, []int64{0, 1, 0, 0, 0, 0, 0, 0}, [][]string{
			{"first"}, {"first", "continuation"},
			{"<b>Peer · Claude Code</b>", "Claude is waiting to start: no execution slot is free. Messages to it are kept while it waits."},
			{"Claude is starting."}, {"Claude stopped unexpectedly and is restarting with its conversation."},
			{"Claude is unavailable (restart budget exhausted). The primary agent continues alone; your next message sent with /peer tries to start it again."},
			{"Claude is unavailable (restart budget exhausted)."},
			{"Codex is unavailable: its sandbox could not be recovered automatically. Messages to it are not delivered; send a new message once the problem is solved."},
		})
		for _, write := range (*writes)[2:] {
			t.Logf("Telegram E04 status: %s", write.Rich.HTML)
		}
		if got := f.links.seq.Load(); got != 16 {
			t.Fatalf("cursor=%d", got)
		}
	})
}

func TestTelegramPostsOneNoticeForSandboxDeletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t,
			conversation.Event{Seq: 1, Type: conversation.EventAgentStatus, Role: conversation.Primary,
				Data: map[string]any{"state": "stopped", "reason": "sandbox_closed"}},
			conversation.Event{Seq: 2, Type: conversation.EventAgentTurn, Role: conversation.Primary,
				Data: map[string]any{"phase": "completed", "status": "interrupted", "reason": "sandbox_closed"}},
			conversation.Event{Seq: 3, Type: conversation.EventMessageUnknown, Role: conversation.Primary,
				Data: map[string]any{"message_id": "input", "reason": conversation.ReasonSandboxClosed}},
			conversation.Event{Seq: 4, Type: conversation.EventConversationStatus,
				Data: map[string]any{"status": "stopped", "reason": "sandbox_closed"}})
		f.source.current.StatusReason = conversation.ReasonSandboxClosed
		f.source.readMessage = func(context.Context, string, string, string) (conversation.Message, error) {
			return conversation.Message{ID: "input", To: conversation.Primary}, nil
		}
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if writes := f.postedTo(testGroup); len(writes) != 1 || writes[0].Text != "The sandbox was closed. The connection has ended." || writes[0].Reply != nil {
			t.Fatalf("posts = %+v", writes)
		}
	})
}

type deletionOutcomeWatchSource struct {
	*outputSource
	mu   sync.Mutex
	wake chan struct{}
}

func (s *deletionOutcomeWatchSource) Get(ctx context.Context, owner, id string) (conversation.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outputSource.Get(ctx, owner, id)
}

func (s *deletionOutcomeWatchSource) Events(ctx context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outputSource.Events(ctx, owner, id, after, limit)
}

func (s *deletionOutcomeWatchSource) WatchEvents(context.Context, string, string) (<-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wake, nil
}

func (*deletionOutcomeWatchSource) ReleaseWaiter(string, <-chan struct{}) {}

func (s *deletionOutcomeWatchSource) publishClosed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Status, s.current.StatusReason, s.current.EventSeq = conversation.StatusStopped, conversation.ReasonSandboxClosed, 2
	s.events = append(s.events, conversation.Event{Seq: 2, Type: conversation.EventConversationStatus,
		Data: map[string]any{"status": "stopped", "reason": conversation.ReasonSandboxClosed}})
	if s.wake != nil {
		close(s.wake)
		s.wake = make(chan struct{})
	}
}

func TestTelegramPostsClosedNoticePromptlyWithoutRecordingDeliveryDelay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		watch   bool
		maxWait time.Duration
	}{
		{name: "wake on publication", watch: true, maxWait: time.Second},
		{name: "poll without a watcher", maxWait: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t,
					conversation.Event{Seq: 1, Type: conversation.EventAgentTurn, Role: conversation.Primary,
						Data: map[string]any{"phase": "completed", "status": "interrupted", "reason": conversation.ReasonSandboxClosed}})
				f.source.current.Status = conversation.StatusActive
				source := &deletionOutcomeWatchSource{outputSource: f.source}
				if tc.watch {
					source.wake = make(chan struct{})
				}
				f.worker.service.deps.Conversations = source
				var warnings bytes.Buffer
				f.worker.service.deps.Logger = slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))
				var postedAt time.Time
				f.reply = func(sendMessage) (*http.Response, error) {
					postedAt = time.Now()
					return nil, nil
				}
				r := f.worker.room(testGroup)
				if err := f.worker.followOutput(f.worker.ctx, r, f.links.link); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				time.Sleep(4 * time.Second)
				synctest.Wait()
				if seq, delay := f.links.seq.Load(), r.deliveryDelay.Load(); seq != 0 || delay != nil || !postedAt.IsZero() || warnings.Len() != 0 {
					t.Fatalf("normal deletion was reported as delayed while pending: cursor=%d delay=%+v posted=%v warnings=%s", seq, delay, postedAt, &warnings)
				}
				outcomeAt := time.Now()
				source.publishClosed()
				<-r.output.Reader.Done
				writes := f.postedTo(testGroup)
				if elapsed := postedAt.Sub(outcomeAt); postedAt.IsZero() || elapsed < 0 || elapsed > tc.maxWait {
					t.Fatalf("closed notice arrived %v after the outcome", elapsed)
				}
				if len(writes) != 1 || writes[0].Text != "The sandbox was closed. The connection has ended." || r.deliveryDelay.Load() != nil || warnings.Len() != 0 {
					t.Fatalf("posts=%+v delay=%+v warnings=%s", writes, r.deliveryDelay.Load(), &warnings)
				}
			})
		})
	}
}

func TestTelegramReportsIncompleteSandboxDeletionAndInterruptedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t,
			conversation.Event{Seq: 1, Type: conversation.EventAgentStatus, Role: conversation.Primary,
				Data: map[string]any{"state": "stopped", "reason": conversation.ReasonSandboxClosed}},
			conversation.Event{Seq: 2, Type: conversation.EventAgentTurn, Role: conversation.Primary,
				Data: map[string]any{"phase": "completed", "status": "interrupted", "reason": conversation.ReasonSandboxClosed}},
			conversation.Event{Seq: 3, Type: conversation.EventMessageUnknown, Role: conversation.Primary,
				Data: map[string]any{"message_id": "input", "reason": conversation.ReasonSandboxClosed}})
		f.source.current.Status = conversation.StatusActive
		f.source.readMessage = func(context.Context, string, string, string) (conversation.Message, error) {
			return conversation.Message{ID: "input", To: conversation.Primary}, nil
		}
		f.worker.checkLinkedChat(testGroup)
		synctest.Wait()
		if seq, writes := f.links.seq.Load(), f.postedTo(testGroup); seq != 1 || len(writes) != 0 {
			t.Fatalf("pending deletion advanced cursor=%d, posts=%+v", seq, writes)
		}
		reader := f.worker.room(testGroup).output.Reader
		reader.Cancel()
		<-reader.Done
		f.source.current.Status, f.source.current.StatusReason, f.source.current.EventSeq = conversation.StatusStopped, conversation.ReasonSandboxDeleteIncomplete, 4
		f.source.events = append(f.source.events, conversation.Event{Seq: 4, Type: conversation.EventConversationStatus,
			Data: map[string]any{"status": "stopped", "reason": conversation.ReasonSandboxDeleteIncomplete}})
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		writes := f.postedTo(testGroup)
		if len(writes) != 3 || !strings.Contains(writes[0].Text, "Interrupted") ||
			!strings.Contains(writes[1].Text, "has an unknown outcome (process stopped)") ||
			writes[2].Text != "The sandbox deletion did not finish. The conversation has stopped." {
			t.Fatalf("posts = %+v", writes)
		}
	})
}

func assertFeedWrites(t *testing.T, writes []agentTextRequest, targets []int64, lines [][]string) {
	t.Helper()
	var actual []int64
	for _, write := range writes {
		actual = append(actual, write.MessageID)
	}
	if !slices.Equal(actual, targets) {
		t.Fatalf("Telegram targets=%v, want %v", actual, targets)
	}
	for i, pieces := range lines {
		for _, piece := range pieces {
			if writes[i].Rich == nil || !strings.Contains(writes[i].Rich.HTML, piece) {
				t.Fatalf("write %d missing %q: %+v", i, piece, writes[i].Rich)
			}
		}
	}
}
