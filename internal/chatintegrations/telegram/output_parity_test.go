package telegram

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestTelegramParityTurnDetailsOnRootAndFooter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		turn := thinkingEvent(2, "")
		turn.Type = conversation.EventAgentTurn
		turn.Data = map[string]any{
			"phase": "completed", "status": "completed", "model": "gpt-6.1-sol", "effort": "high",
			"service_tier": conversation.ServiceTierFast, "duration_ms": 2300,
			"usage":            bson.D{{Key: "input_tokens", Value: int64(1230)}, {Key: "output_tokens", Value: int32(0)}},
			"usage_incomplete": bson.A{"input_tokens"},
		}
		missing := thinkingEvent(3, "")
		missing.Type, missing.TurnID = conversation.EventAgentTurn, "another-turn"
		missing.Data = map[string]any{"phase": "completed", "status": "failed", "service_tier": "internal-code"}
		reply := thinkingEvent(1, "🚀 Checked the inventory.")
		reply.Type = conversation.EventAgentText
		f := setupChatFixture(t, reply, turn, missing)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done

		if len(f.edits) != 1 || len(f.posted) != 2 || f.links.seq.Load() != 3 {
			t.Fatalf("turn visibility: edits=%+v posts=%+v seq=%d", f.edits, f.posted, f.links.seq.Load())
		}
		text := f.edits[0].Text
		for _, piece := range []string{"Done · Execution time: 2.3s", "Model: GPT-6.1 Sol", "Effort: High",
			"Service Tier: ⚡ Fast", "Input Total: ≈1.2k", "Output Total: 0", "Cached Total: unknown"} {
			if !strings.Contains(text, piece) {
				t.Errorf("footer has no %q: %q", piece, text)
			}
		}
		card := f.posted[1].Text
		for _, field := range []string{"Model", "Effort", "Service Tier", "Execution time", "Input Total", "Output Total", "Cached Total"} {
			if !strings.Contains(card, field+": unknown") {
				t.Errorf("standalone outcome omits absent %q: %q", field, card)
			}
		}
		if strings.Contains(card, "internal-code") || textWidth(text) > textLimit {
			t.Fatalf("private tier or oversized footer: %q / %q", card, text)
		}
		if !strings.Contains(text, "🚀 Checked the inventory.\n\nDone") {
			t.Errorf("ordinary edit needs one empty line before the footer: %q", text)
		}
		assertTurnFooterEntities(t, f.edits[0])
		t.Logf("Telegram O09 footer: %q", text)
		t.Logf("Telegram O09 standalone: %q", card)
	})
}

func TestTelegramDoesNotRepeatWhatAgentsWereTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const private = "PRIVATE_CANARY"
		event := func(seq uint64, kind string, data map[string]any) conversation.Event {
			e := thinkingEvent(seq, "")
			e.Type, e.Data = kind, data
			return e
		}
		f := setupChatFixture(t,
			event(1, conversation.EventConversationStatus, map[string]any{"status": "active", "reason": "sandbox_ready", "instructions_follow": true, "asks_questions": true, "environment_guide": private}),
			event(2, conversation.EventAgentProcess, map[string]any{"reason": "started_for_input", "instructions": private}),
			event(3, conversation.EventAgentMessenger, map[string]any{"state": "on", "text": private}),
			event(4, conversation.EventAgentText, map[string]any{"text": "Visible reply"}))
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 1 || len(f.edits) != 0 || !strings.Contains(f.posted[0].Text, "Visible reply") || strings.Contains(f.posted[0].Text, private) || f.links.seq.Load() != 4 {
			t.Fatalf("posts=%+v edits=%+v seq=%d", f.posted, f.edits, f.links.seq.Load())
		}
	})
}

func assertTurnFooterEntities(t *testing.T, edit editMessage) {
	t.Helper()
	labels := []string{"Done", "Execution time", "Model", "Effort", "Service Tier", "Input Total", "Output Total", "Cached Total"}
	offset := strings.Index(edit.Text, "Done ·")
	if offset < 0 {
		t.Fatalf("missing footer: %q", edit.Text)
	}
	var expected []agentTextEntity
	for _, label := range labels {
		start := strings.Index(edit.Text[offset:], label) + offset
		expected = append(expected, agentTextEntity{Type: "bold", Offset: len(utf16.Encode([]rune(edit.Text[:start]))),
			Length: len(label)})
	}
	var actual []agentTextEntity
	for _, entity := range edit.Entities {
		if entity.Offset >= expected[0].Offset {
			actual = append(actual, entity)
		}
	}
	if !slices.Equal(actual, expected) {
		t.Errorf("footer entities = %+v, want %+v", actual, expected)
	}
	t.Logf("ordinary footer entities: %+v", actual)
}

func TestTelegramFoldedTurnFooterRichLayout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reply := thinkingEvent(1, "🚀 Reply body.")
		reply.Type = conversation.EventAgentText
		turn := thinkingEvent(2, "")
		turn.Type = conversation.EventAgentTurn
		turn.Data = map[string]any{"phase": "completed", "status": "interrupted", "duration_ms": 5700,
			"model": "Fable <5.2> @test"}
		f := setupChatFixture(t, reply, turn)
		writes := useRichActivityFixture(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		want := "<p>🚀 Reply body.</p><p>&nbsp;<br><b>Interrupted</b> · <b>Execution time</b>: 5.7s<br>" +
			"<b>Model</b>: Fable &lt;5.2&gt; @\u200btest · <b>Effort</b>: unknown · <b>Service Tier</b>: unknown<br>" +
			"<b>Input Total</b>: unknown · <b>Output Total</b>: unknown · <b>Cached Total</b>: unknown</p>"
		if len(*writes) != 2 || (*writes)[1].MessageID != 1 {
			t.Fatalf("expected an in-place rich edit: %+v", *writes)
		}
		got := (*writes)[1].Rich.HTML
		if !strings.HasSuffix(got, want) {
			t.Errorf("expected explicit gap and bold labels in the rich edit, got %s", got)
		}
		t.Logf("rich footer edit: %s", got)
	})
}

func TestTelegramParityFooterFitsLargeOutcomeWithOrphanRows(t *testing.T) {
	event := thinkingEvent(1, "")
	event.Data = map[string]any{"status": "interrupted", "kind": "background",
		"model": strings.Repeat("界", 120), "effort": strings.Repeat("🛠", 120),
		"duration_ms":      math.MaxInt64 / int64(time.Millisecond),
		"usage":            map[string]any{"input_tokens": int64(math.MaxInt64), "output_tokens": int64(math.MaxInt64), "cached_input_tokens": int64(math.MaxInt64)},
		"usage_incomplete": []string{"input_tokens", "output_tokens", "cached_input_tokens"},
	}
	author := "Primary · Codex"
	card := activityCard{
		body: plainAgentText(strings.Repeat("x", activityBodyWidth-textWidth(author)-2)), author: author,
		closed: true, final: turnFooter(turnCard(event)), tools: 4,
		orphaned: []runningTool{{name: strings.Repeat("x", 56)}, {name: "shell"}, {name: "search"}},
	}
	got := card.content().plain
	if textWidth(got) > textLimit || !strings.Contains(got, orphanToolState) ||
		!strings.Contains(got, "Interrupted · background turn · Execution time:") ||
		!strings.Contains(got, "Cached Total: ≈") {
		t.Fatalf("overflow or discarded outcome: width=%d, footer=%q", textWidth(got), got[len(card.body.plain):])
	}
}

func TestTelegramParityOrphanToolsFollowTheirExactRoleAndExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary := toolEvent(1, "started")
		peer := toolEvent(2, "started")
		peer.Role = conversation.Peer
		newProcess := thinkingEvent(3, "")
		newProcess.Type, newProcess.Generation, newProcess.ExecutionID = conversation.EventAgentProcess, 2, "new-process"
		late := toolEvent(4, "completed")
		peerResult := toolEvent(5, "completed")
		peerResult.Role = conversation.Peer
		f := setupChatFixture(t, primary, peer, newProcess, late, peerResult)
		setFeedPair(f)
		writes := useRichActivityFixture(t, f)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		assertFeedWrites(t, *writes, []int64{0, 0, 1, 1, 2}, [][]string{
			{"Running shell"}, {"Running shell"}, {"Tools · 1", "shell · ended without an outcome"},
			{"Tools · 1"}, {"Tools · 1"},
		})
		for _, write := range (*writes)[3:] {
			if strings.Contains(write.Rich.HTML, orphanToolState) || strings.Contains(write.Rich.HTML, "Tools · 2") {
				t.Fatalf("a result was counted twice or left in an orphan state: %s", write.Rich.HTML)
			}
		}
	})
}

func TestTelegramParityRichPlanUsesVerifiedReplyRouting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		setFeedPair(f)
		f.source.current.Participants[1].Spec.Kind = "codex"
		f.worker.presentation.Store(&installation.ChatPresentation{AuthorDisplay: installation.ChatAuthorBot})
		writes := useRichActivityFixture(t, f)
		sink := testOutputSink(f)
		plan := planEvent(1, conversation.Peer, "turn",
			conversation.PlanItem{Text: "inspect <values>", Status: conversation.PlanPending},
			conversation.PlanItem{Text: "validate", Status: conversation.PlanInProgress},
			conversation.PlanItem{Text: "write", Status: conversation.PlanCompleted})
		if result := sink.SendEvent(t.Context(), f.source.current, plan); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		plan.Seq++
		plan.Data["items"] = []conversation.PlanItem{{Text: "inspect <values>", Status: conversation.PlanCompleted}}
		if result := sink.SendEvent(t.Context(), f.source.current, plan); result.Outcome != delivery.Delivered {
			t.Fatal(result)
		}
		assertFeedWrites(t, *writes, []int64{0, 1}, [][]string{
			{"<p><b>Plan</b></p>", "☐ inspect &lt;values&gt;", "◐ validate", "☑ write"},
			{"<p><b>Plan</b></p>", "☑ inspect &lt;values&gt;"},
		})
		if strings.Contains((*writes)[1].Rich.HTML, "Peer ·") {
			t.Fatal("Bot only added an author line")
		}
		m := telegramCommand(100, time.Now(), "Review the plan")
		m.ReplyTo = &repliedMessage{ID: 1}
		<-dispatchRoomCommand(f.worker, m)
		if len(f.source.inputs) != 1 || f.source.inputs[0].To != conversation.Peer {
			t.Fatalf("reply to confirmed Peer plan was misrouted: %+v", f.source.inputs)
		}
		t.Logf("Telegram O10 Plan: %s", (*writes)[0].Rich.HTML)
	})
}

func TestTelegramParityCompactIsAnIndependentRoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		compact := func(seq uint64, role conversation.Role, trigger string) conversation.Event {
			return conversation.Event{Seq: seq, Type: conversation.EventAgentCompact, Role: role, Agent: "codex",
				Data: map[string]any{"trigger": trigger, "occurrence_id": "matching-provider-id", "threshold": 1200, "before_tokens": 1234, "after_tokens": 20}}
		}
		f := setupChatFixture(t, thinkingEvent(1, "Earlier anchor"),
			compact(2, conversation.Primary, "invalid"), compact(3, "", "auto"), compact(4, conversation.Primary, "auto"),
			compact(5, conversation.Primary, "auto"), compact(6, conversation.Peer, "manual"), toolEvent(7, "started"))
		f.source.current.Participants = append(f.source.current.Participants, conversation.Participant{
			Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex"},
		})
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 3 || len(*edits) != 1 || (*edits)[0].ID != 1 || f.links.seq.Load() != 7 {
			t.Fatalf("compaction affected the anchor or repeated: posts=%+v edits=%+v seq=%d", f.posted, *edits, f.links.seq.Load())
		}
		for _, text := range []string{"Context compacted", "Codex compacted its conversation's context (auto — threshold 1.2k). Before: 1.2k. After: 20.",
			"Trigger: auto", "Model: gpt-6.1-sol"} {
			if !strings.Contains(f.posted[1].Text, text) {
				t.Errorf("missing %q in %q", text, f.posted[1].Text)
			}
		}
		if !strings.Contains(f.posted[2].Text, "context (manual).") || strings.Contains(f.posted[2].Text, "threshold") {
			t.Fatalf("manual compaction used automatic details: %q", f.posted[2].Text)
		}
		t.Logf("Telegram O11 compact: %q", f.posted[1].Text)
	})
}

func TestTelegramParityWorkerRestartStartsFreshThinkingAndToolResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := setupChatFixture(t, toolEvent(1, "started"), thinkingEvent(2, "Visible before restart."))
		first.worker.checkLinkedChat(testGroup)
		<-first.worker.room(testGroup).output.Reader.Done
		if first.links.seq.Load() != 2 || len(first.posted) != 2 {
			t.Fatalf("first worker failed to checkpoint: %d %+v", first.links.seq.Load(), first.posted)
		}
		first.worker.cancel()

		restarted := setupChatFixture(t, thinkingEvent(3, "Fresh Thinking after restart."), toolEvent(4, "completed"))
		restarted.links, restarted.worker.service.deps.Links = first.links, first.links
		edits := trackCardEdits(t, restarted, nil)
		restarted.worker.checkLinkedChat(testGroup)
		<-restarted.worker.room(testGroup).output.Reader.Done
		if len(*edits) != 0 || len(restarted.posted) != 2 || restarted.links.seq.Load() != 4 ||
			!strings.HasSuffix(restarted.posted[0].Text, "Fresh Thinking after restart.") ||
			!strings.Contains(restarted.posted[1].Text, "Tool completed · shell") {
			t.Fatalf("restarted worker guessed old targets: edits=%+v posts=%+v", *edits, restarted.posted)
		}
		t.Logf("Telegram O14 fresh Thinking: %q", restarted.posted[0].Text)
		t.Logf("Telegram O07 untracked completion: %q", restarted.posted[1].Text)
	})
}

type ownerDeliveryNoticeSource struct{ *outputSource }

func (s ownerDeliveryNoticeSource) SendMessage(ctx context.Context, request conversation.SendRequest) (conversation.Message, error) {
	_, err := s.outputSource.SendMessage(ctx, request)
	return conversation.Message{ID: "owner-input", State: conversation.MessageAccepted}, err
}

func TestTelegramParityOwnerAndMessengerDeliveryNotices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := partnerOutcome(1, conversation.EventMessageDropped, conversation.Primary, "owner-input", "sandbox_recovery_required")
		messenger := partnerOutcome(2, conversation.EventMessageUnknown, conversation.Peer, "messenger-input", "process_ended")
		ownerLookups, messengerLookups := 0, 0
		f := setupChatFixture(t)
		setFeedPair(f)
		f.worker.service.deps.Conversations = ownerDeliveryNoticeSource{f.source}
		f.source.readMessage = func(_ context.Context, owner, conversationID, id string) (conversation.Message, error) {
			if owner != "owner" || conversationID != f.links.link.ConversationID {
				t.Fatal("invalid delivery notice lookup")
			}
			switch id {
			case "owner-input":
				ownerLookups++
				if ownerLookups > 2 {
					return conversation.Message{}, conversation.ErrNotFound
				}
				return conversation.Message{ID: id, To: conversation.Primary, State: conversation.MessageFailed}, nil
			case "messenger-input":
				messengerLookups++
				if messengerLookups == 1 {
					return conversation.Message{}, errors.New("temporary lookup failure")
				}
				return conversation.Message{ID: id, To: conversation.Peer, Outside: &conversation.OutsideOrigin{}}, nil
			default:
				return conversation.Message{ID: id, From: conversation.Peer}, nil
			}
		}
		w := f.worker
		w.checkLinkedChat(testGroup)
		room := w.room(testGroup)
		w.processMessage(message{ID: 42, From: &user{ID: testOwner}, Chat: chat{ID: testGroup, Type: chatSupergroup}, Text: "input"})
		<-room.output.Reader.Done
		sink := testOutputSink(f)
		sink.marks = &room.output.Reader.Data
		if ownerLookups != 1 || len(sink.marks.pending) != 0 || sink.marks.messageID("owner-input") != 42 {
			t.Fatal("an input already finished at read-back must keep its reply target outside the pending marks")
		}
		lost := false
		f.reply = func(input sendMessage) (*http.Response, error) {
			if input.Reply != nil && !lost {
				lost = true
				return nil, io.ErrUnexpectedEOF
			}
			return nil, nil
		}
		for _, test := range []struct {
			event conversation.Event
			want  delivery.Outcome
		}{{owner, delivery.Unconfirmed}, {owner, delivery.Delivered}, {messenger, delivery.Deferred}, {messenger, delivery.Delivered},
			{partnerOutcome(3, conversation.EventMessageUnknown, conversation.Primary, "partner-input", ""), delivery.Ignored}} {
			if got := sink.SendEvent(t.Context(), f.source.current, test.event); got.Outcome != test.want {
				t.Fatalf("delivery outcome for %d = %+v, want %v", test.event.Seq, got, test.want)
			}
		}
		posts := f.posted
		if len(posts) != 3 || posts[0].Reply == nil || posts[0].Reply.MessageID != 42 ||
			!posts[0].Reply.AllowWithoutReply || posts[1].Reply == nil || *posts[1].Reply != *posts[0].Reply ||
			posts[1].Text != possibleDuplicatePrefix+posts[0].Text || posts[2].Reply != nil {
			t.Fatalf("wrong outcome targets: %+v", posts)
		}
		if !strings.Contains(posts[0].Text, "A message to the primary agent was not delivered: its sandbox could not be recovered automatically.") ||
			posts[2].Text != "A message to the peer has an unknown outcome (process ended): it may have reached the agent and is not sent again. Check before you repeat it." {
			t.Fatalf("cause-specific notices changed: %+v", posts)
		}
		t.Logf("Telegram E05 owner: %s", posts[0].Text)
		t.Logf("Telegram E05 Messenger: %s", posts[2].Text)
	})
}

func TestTelegramParityRawGapKeepsAnchorAndRetentionGapUsesExactCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gap := thinkingEvent(2, "")
		gap.Type = conversation.EventAgentOutputGap
		f := setupChatFixture(t, thinkingEvent(1, "Original anchor"), gap, toolEvent(3, "started"),
			thinkingEvent(5, "After one missing event"), thinkingEvent(8, "After two missing events"))
		edits := trackCardEdits(t, f, nil)
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 5 || len(*edits) != 1 || (*edits)[0].ID != 1 ||
			!strings.Contains((*edits)[0].Text, "Running shell") || f.links.seq.Load() != 8 {
			t.Fatalf("raw output gap replaced the anchor or produced a warning: posts=%+v edits=%+v", f.posted, *edits)
		}
		for _, test := range []struct {
			i    int
			text string
		}{
			{1, "Pandbox's retained history no longer includes conversation event 4."},
			{3, "Pandbox's retained history no longer includes conversation events 6–7."},
		} {
			if f.posted[test.i].Text != test.text {
				t.Fatalf("retention notice = %q", f.posted[test.i].Text)
			}
			t.Logf("Telegram E08 retention: %s", f.posted[test.i].Text)
		}
	})
}

func TestTelegramParityDeferredFileNoticesOnceAndPreservesOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, fileExportEvent(), agentText(2, "Output after the file."))
		f.source.current.SessionID = "sandbox"
		reads, sends := 0, 0
		f.worker.service.deps.Exports = &exportFixture{open: true, read: func(string, conversation.FileExportRef, int64) ([]byte, error) {
			reads++
			if reads <= 5 {
				return nil, errors.New("temporary workspace read failure")
			}
			return []byte("data"), nil
		}}
		f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(req.URL.Path, "/sendDocument") {
				return f.request(req)
			}
			if f.links.seq.Load() != 0 || f.count("Output after the file.", testGroup) != 0 || f.count(fileWaitingNotice, testGroup) != 1 {
				t.Fatal("waiting notice, file and later output were out of order")
			}
			sends++
			return botOK(message{ID: 72, Chat: chat{ID: testGroup}, Document: &document{fileID: fileID{ID: "uploaded"}}})
		})
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if reads != 6 || sends != 1 || f.links.seq.Load() != 2 || f.count(fileWaitingNotice, testGroup) != 1 ||
			f.count("Output after the file.", testGroup) != 1 {
			t.Fatalf("waiting export was skipped or repeated: reads=%d sends=%d seq=%d posts=%+v", reads, sends, f.links.seq.Load(), f.posted)
		}
		t.Logf("Telegram F06 deferred: %s", f.posted[0].Text)
	})
}
