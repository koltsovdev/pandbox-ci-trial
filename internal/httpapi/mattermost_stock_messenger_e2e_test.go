//go:build e2e

package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

func runMattermostStockMessenger(t *testing.T) {
	address := os.Getenv("PANDBOX_TEST_MATTERMOST_URL")
	if address == "" {
		t.Skip("stock Mattermost is supplied by the API Docker job")
	}
	password := os.Getenv("PANDBOX_TEST_MATTERMOST_PASSWORD")
	mongo, err := url.Parse(os.Getenv("MONGO_TEST_URI"))
	if err != nil || mongo.Host == "" || password == "" {
		t.Fatal("stock Messenger proof requires seeded Mattermost and MongoDB")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	stock := stockMattermost{t: t, ctx: ctx, server: strings.TrimRight(address, "/"), client: http.Client{Timeout: 4 * time.Second}}
	admin := stock.login("fixtureadmin", password)
	owner := stock.login("fixtureowner", password)
	member := stock.login("fixturemember", password)
	runID := fmt.Sprintf("%x", time.Now().UnixNano())
	username := "messenger" + runID
	bot := stock.bot(admin, username)
	team := stock.team(admin, username, owner, member, bot)
	sendingChannel := stock.channel(admin, team, "messenger-sender", owner, member, bot)
	receivingChannel := stock.channel(admin, team, "messenger-recipient", owner, member, bot)
	agentChannel := stock.channel(admin, team, "agent-events", owner, member, bot)
	toolChannel := stock.channel(admin, team, "tool-restart", owner, member, bot)
	thinkingChannel := stock.channel(admin, team, "thinking", owner, member, bot)
	mongo.Path = "/pandbox_stock_messenger_" + runID
	store, err := mongodb.Open(ctx, mongo.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := store.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	config := credentials.MattermostConfig{ServerURL: stock.server, PublicURL: stock.server, BotID: bot.id,
		BotUsername: username, BotToken: bot.token, BoundUserID: owner.id, ChannelHeaderMode: credentials.ChannelHeaderOff}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Put(ctx, auth.OwnerID, credentials.MattermostKind, credentials.MattermostName, encoded); err != nil {
		t.Fatal(err)
	}

	// Persist the same events the conversation core publishes. The adapter
	// reads them through the real conversation service and MongoDB codec.
	scope := sha256.Sum256([]byte(stock.server))
	sender := mattermost.Link{Instance: hex.EncodeToString(scope[:]), ChannelID: sendingChannel, ConversationID: "messenger-io"}
	recipient := mattermost.Link{Instance: sender.Instance, ChannelID: receivingChannel, ConversationID: "messenger-europa"}
	agentRoom := mattermost.Link{Instance: sender.Instance, ChannelID: agentChannel, ConversationID: "agent-events"}
	toolRoom := mattermost.Link{Instance: sender.Instance, ChannelID: toolChannel, ConversationID: "tool-restart"}
	thinkingRoom := mattermost.Link{Instance: sender.Instance, ChannelID: thinkingChannel, ConversationID: "thinking"}
	forward := func(direction string) conversation.Event {
		return messengerStockMessage("io", "europa", direction, "forward", "Please check this change.")
	}
	reply := func(direction string) conversation.Event {
		return messengerStockMessage("europa", "io", direction, "reply", "The change looks good.")
	}
	stockMessengerHistory(t, store, sender, []conversation.Event{forward("sent"), reply("received"),
		{Type: conversation.EventUserInput, Data: map[string]any{"text": "Owner input"}}})
	stockMessengerHistory(t, store, recipient, []conversation.Event{forward("received"),
		{Type: conversation.EventMessageDelivered, Data: map[string]any{"message_id": "forward", "to": "primary"}},
		reply("sent"), {Type: conversation.EventSandboxMessageRefused, Data: map[string]any{"sandbox": "io", "code": "messenger_unavailable"}}})
	agentEvents := []conversation.Event{
		{Type: conversation.EventAgentStatus, Role: conversation.Primary, Data: map[string]any{"state": "pending", "waiting": map[string]any{"cause": "capacity", "since": "2026-11-23T01:02:03Z"}}},
		{Type: conversation.EventMessageRefused, Role: conversation.Primary, Data: map[string]any{"from": "primary", "to": "peer", "code": "peer_unavailable"}},
		{Type: conversation.EventAgentTool, Role: conversation.Primary, Agent: "codex", Generation: 1, ExecutionID: "before", TurnID: "turn",
			Data: map[string]any{"phase": "started", "tool_id": "test-tool", "name": "Read"}},
		{Type: conversation.EventAgentStatus, Role: conversation.Primary, Generation: 2, ExecutionID: "after", Data: map[string]any{"state": "restarting", "reason": "process_exited"}},
	}
	for _, state := range []string{conversation.OperationRequested, conversation.OperationSent, conversation.OperationCompleted} {
		agentEvents = append(agentEvents, conversation.Event{Type: conversation.EventOperationState, Role: conversation.Peer, Agent: "claude",
			Data: map[string]any{"kind": conversation.OperationCancel, "operation_id": "cancel-peer", "target_turn_id": "peer-turn", "state": state}})
	}
	agentEvents = append(agentEvents,
		conversation.Event{Type: conversation.EventAgentOutputGap, Role: conversation.Peer, Data: map[string]any{"reason": "line_too_long"}},
		conversation.Event{Type: conversation.EventConversationStatus, Data: map[string]any{"status": "failed", "reason": "process_exited"}},
	)
	stockMessengerHistory(t, store, agentRoom, agentEvents, conversation.Participant{Role: conversation.Peer, State: conversation.AgentStopped,
		Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}})
	startedTool := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Agent: "codex",
		Generation: 1, ExecutionID: "exec", TurnID: "turn",
		Data: map[string]any{"phase": "started", "tool_id": "recover-tool", "name": "Read", "input": "original input"}}
	stockMessengerHistory(t, store, toolRoom, []conversation.Event{startedTool})
	thinking := func(id, text string) conversation.Event {
		return conversation.Event{Type: conversation.EventAgentReasoning, Role: conversation.Primary, Agent: "codex",
			Generation: 1, ExecutionID: "exec", TurnID: "turn", Data: map[string]any{"item_id": id, "text": text}}
	}
	nextTool := startedTool
	nextTool.Data = map[string]any{"phase": "started", "tool_id": "next-tool", "name": "Write"}
	thinkingEvents := []conversation.Event{
		thinking("first", "First thought"),
		{Type: conversation.EventAgentContext, Role: conversation.Primary},
		thinking("second", "Second thought"),
		startedTool,
		thinking("third", "Third thought"),
		nextTool,
		thinking("fourth", "Fourth thought"),
		{Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "Now answering"}},
		thinking("fifth", "Fifth thought"),
		{Type: conversation.EventAgentTurn, Role: conversation.Primary, Agent: "codex",
			Generation: 1, ExecutionID: "exec", TurnID: "turn", Data: map[string]any{"phase": "completed", "status": "completed"}},
	}
	stockMessengerHistory(t, store, thinkingRoom, thinkingEvents)
	conversations := conversation.NewService(store, nil, nil, nil)
	defer conversations.Close()
	startAdapter := func() func() {
		adapter := mattermost.New(mattermost.Dependencies{Credentials: vault, Presentation: store, Links: store, Conversations: conversations, PublicOrigin: stock.server})
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			adapter.Run(runCtx, auth.OwnerID)
		}()
		return func() {
			stop()
			<-done
		}
	}
	stop := startAdapter()
	defer stop()
	assertStockMessengerChannel(t, stock, store, member, bot, sender, 3)
	assertStockMessengerChannel(t, stock, store, member, bot, recipient, 4)
	t.Log("PANDBOX_MATTERMOST_MESSENGER_STOCK_PASS both_channels=true mongo_events=true neutral_posts=true")
	t.Run("agent_events", func(t *testing.T) {
		stock.t = t
		awaitStockConversation(t, stock, store, agentRoom, uint64(len(agentEvents)))
		assertStockAgentEvents(t, stock, member, bot, agentRoom)
	})
	t.Run("thinking_chains", func(t *testing.T) {
		stock.t = t
		awaitStockConversation(t, stock, store, thinkingRoom, uint64(len(thinkingEvents)))
		assertStockThinkingChain(t, stock, member, bot, thinkingRoom)
		t.Log("PANDBOX_MATTERMOST_THINKING_STOCK_PASS root=true reply=true telemetry_transparent=true text_resets=true tools_threaded=true done_threaded=true")
	})
	t.Run("tool_restart", func(t *testing.T) {
		stock.t = t
		awaitStockConversation(t, stock, store, toolRoom, 1)
		originalID, original := stockRestartToolCard(t, stock, member, bot, toolRoom, "in progress")
		stop()
		current, err := store.ConversationByIdempotencyKey(ctx, auth.OwnerID, toolRoom.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		current.Revision++
		current.EventSeq++
		finished := startedTool
		finished.ConversationID, finished.Seq, finished.At = current.ID, current.EventSeq, time.Now()
		finished.Data = map[string]any{"phase": "completed", "tool_id": "recover-tool", "name": "Read", "output": "after restart"}
		if err := store.InsertConversationEvent(ctx, finished); err != nil {
			t.Fatal(err)
		}
		if saved, err := store.ReplaceConversation(ctx, current); err != nil || !saved {
			t.Fatalf("could not publish completion while the adapter was stopped: saved=%v, err=%v", saved, err)
		}
		stopRestarted := startAdapter()
		defer stopRestarted()
		awaitStockConversation(t, stock, store, toolRoom, current.EventSeq)
		finalID, final := stockRestartToolCard(t, stock, member, bot, toolRoom, "duration unknown")
		if finalID != originalID || final.RootID != original.RootID ||
			final.Props["pandbox_tool_invocation"] != original.Props["pandbox_tool_invocation"] {
			t.Fatalf("restart replaced the original card or changed its marker: before=%s %+v, after=%s %+v", originalID, original, finalID, final)
		}
		t.Log("PANDBOX_MATTERMOST_TOOL_RESTART_STOCK_PASS same_post=true same_thread=true invocation_marker=true original_input=true")
	})
}

func messengerStockMessage(from, to, direction, id, text string) conversation.Event {
	data := map[string]any{"direction": direction, "message_id": id, "text": text,
		"from": map[string]any{"sandbox": from}, "to": map[string]any{"sandbox": to}}
	if direction == "sent" {
		data["admission"] = "admitted"
	}
	return conversation.Event{Type: conversation.EventSandboxMessage, Role: conversation.Primary, Data: data}
}

func stockMessengerHistory(t *testing.T, store *mongodb.Store, link mattermost.Link, events []conversation.Event, others ...conversation.Participant) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	current := conversation.Conversation{ID: link.ConversationID, OwnerID: auth.OwnerID, SessionID: link.ConversationID + "-sandbox",
		IdempotencyKey: link.ConversationID, Fingerprint: strings.Repeat("a", 64), Revision: 1,
		Status: conversation.StatusStopped, CreatedAt: now, UpdatedAt: now, EventSeq: uint64(len(events)),
		Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentStopped,
			Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "low"}}}}
	current.Participants = append(current.Participants, others...)
	if inserted, err := store.InsertConversation(ctx, current); err != nil || !inserted {
		t.Fatalf("seed conversation %s: inserted=%t, error=%v", current.ID, inserted, err)
	}
	for i, event := range events {
		event.ConversationID, event.Seq, event.At = current.ID, uint64(i+1), now
		if err := store.InsertConversationEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertMattermostLinkAt(ctx, link, 0); err != nil {
		t.Fatal(err)
	}
}

func awaitStockConversation(t *testing.T, stock stockMattermost, store *mongodb.Store, link mattermost.Link, seq uint64) {
	t.Helper()
	for {
		checkpoint, err := store.MattermostCheckpoint(stock.ctx, link)
		if err != nil {
			t.Fatal(err)
		}
		if checkpoint.Seeded && checkpoint.Seq >= seq {
			return
		}
		select {
		case <-stock.ctx.Done():
			t.Fatalf("stock channel did not finish delivering conversation events: %+v", checkpoint)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type stockConversationPost struct {
	RootID  string `json:"root_id"`
	UserID  string `json:"user_id"`
	Message string
	Type    string
	Props   map[string]any
}

func stockConversationPosts(stock stockMattermost, member stockMattermostAccount, link mattermost.Link) map[string]stockConversationPost {
	var channel struct {
		Posts map[string]stockConversationPost
	}
	stock.request(http.MethodGet, "/channels/"+link.ChannelID+"/posts", member.token, nil, &channel, 200)
	return channel.Posts
}

func assertStockThinkingChain(t *testing.T, stock stockMattermost, member, bot stockMattermostAccount, link mattermost.Link) {
	t.Helper()
	type location struct{ id, root string }
	cardsByName := make(map[string]location)
	for id, item := range stockConversationPosts(stock, member, link) {
		cards, _ := item.Props["attachments"].([]any)
		for _, raw := range cards {
			card, _ := raw.(map[string]any)
			name, _ := card["title"].(string)
			switch name {
			case "Thinking":
				name, _ = card["text"].(string)
			case "🔧 Read", "🔧 Write", "Done":
			default:
				continue
			}
			if item.Message != "**Codex · GPT-6.1 Sol**" ||
				item.Props["override_username"] != nil || item.Props["override_icon_url"] != nil {
				t.Fatalf("stock should display the author line under the bot identity: %+v", item)
			}
			if cardsByName[name].id != "" || item.UserID != bot.id {
				t.Fatalf("unexpected post in Thinking threads: %+v", item)
			}
			cardsByName[name] = location{id: id, root: item.RootID}
		}
	}
	for _, want := range []struct{ name, root string }{
		{"First thought", ""}, {"Second thought", "First thought"}, {"🔧 Read", "First thought"},
		{"Third thought", ""}, {"🔧 Write", "Third thought"}, {"Fourth thought", ""}, {"Fifth thought", ""}, {"Done", "Fifth thought"},
	} {
		rootID := cardsByName[want.root].id
		if got := cardsByName[want.name]; got.id == "" || got.root != rootID || (want.root != "" && rootID == "") {
			t.Fatalf("stock %s used root %q, want %q (%s): %+v", want.name, got.root, rootID, want.root, cardsByName)
		}
	}
}

func stockRestartToolCard(t *testing.T, stock stockMattermost, member, bot stockMattermostAccount, link mattermost.Link, footer string) (string, stockConversationPost) {
	t.Helper()
	posts := stockConversationPosts(stock, member, link)
	var toolID string
	var tool stockConversationPost
	for id, item := range posts {
		if item.Type != "" || item.RootID == "" {
			continue
		}
		marker, _ := item.Props["pandbox_tool_invocation"].(string)
		cards, _ := item.Props["attachments"].([]any)
		if toolID != "" || marker == "" || len(cards) != 1 || item.UserID != bot.id {
			t.Fatalf("unexpected reply in tool thread: %+v", item)
		}
		card, _ := cards[0].(map[string]any)
		text, _ := card["text"].(string)
		actualFooter, _ := card["footer"].(string)
		if card["title"] != "🔧 Read" || !strings.HasPrefix(actualFooter, footer) || !strings.HasPrefix(text, "```\noriginal input\n```") {
			t.Fatalf("unexpected tool card: %+v", card)
		}
		if footer == "duration unknown" && !strings.HasSuffix(text, "```\nafter restart\n```") {
			t.Fatalf("completion lost its result: %+v", card)
		}
		toolID, tool = id, item
	}
	if toolID == "" || posts[tool.RootID].Message != "**Codex · GPT-6.1 Sol**\n\nWorking…" {
		t.Fatalf("missing tool card or its root: %+v", posts)
	}
	return toolID, tool
}

func assertStockMessengerChannel(t *testing.T, stock stockMattermost, store *mongodb.Store, member, bot stockMattermostAccount, link mattermost.Link, seq uint64) {
	t.Helper()
	awaitStockConversation(t, stock, store, link, seq)
	want := map[string]int{"io → europa: Please check this change.": 1, "europa → io: The change looks good.": 1}
	for _, post := range stockConversationPosts(stock, member, link) {
		if post.Type != "" {
			continue
		}
		if want[post.Message] != 1 || post.RootID != "" || post.UserID != bot.id || post.Props["override_username"] != nil ||
			post.Props["override_icon_url"] != nil || post.Props["from_webhook"] != nil || post.Props["attachments"] != nil {
			t.Fatalf("unexpected bot post in %s: %+v", link.ConversationID, post)
		}
		delete(want, post.Message)
	}
	if len(want) != 0 {
		t.Fatalf("%s is missing Messenger posts: %v", link.ConversationID, want)
	}
}

func assertStockAgentEvents(t *testing.T, stock stockMattermost, member, bot stockMattermostAccount, link mattermost.Link) {
	t.Helper()
	want := map[string]bool{
		"Codex GPT-6.1 Sol · Low is waiting to start: no execution slot is free. Messages to it are kept while it waits.":                  true,
		"Codex GPT-6.1 Sol · Low could not reach Claude Opus 5.5 · High: it is unavailable. Codex GPT-6.1 Sol · Low continues on its own.": true,
		"Codex GPT-6.1 Sol · Low stopped unexpectedly and is restarting with its conversation.":                                            true,
		"Claude Opus 5.5 · High's target turn has ended.":                                                                                  true,
		"Pair failed: process exited.": true,
	}
	var anchorID, toolRoot string
	for id, p := range stockConversationPosts(stock, member, link) {
		if p.Type != "" {
			continue
		}
		if p.UserID != bot.id {
			t.Fatalf("agent event posted as another user: %+v", p)
		}
		switch {
		case p.Message == "**Primary · Codex · GPT-6.1 Sol**\n\nWorking…" && p.RootID == "" && anchorID == "":
			anchorID = id
		case p.RootID == "" && want[p.Message] && p.Props["override_username"] == nil && p.Props["attachments"] == nil:
			delete(want, p.Message)
		case p.RootID != "" && toolRoot == "":
			cards, ok := p.Props["attachments"].([]any)
			if !ok || len(cards) != 1 {
				t.Fatalf("unexpected thread message: %+v", p)
			}
			card, ok := cards[0].(map[string]any)
			if !ok || card["footer"] != "ended without an outcome" || card["color"] != "#8a8a8a" {
				t.Fatalf("orphan tool was not updated in place: %+v", p)
			}
			toolRoot = p.RootID
		default:
			t.Fatalf("unexpected stock agent event post: %+v", p)
		}
	}
	if len(want) > 0 || anchorID == "" || toolRoot != anchorID {
		t.Fatalf("missing agent notices %v or tool in anchor %q: tool root %q", want, anchorID, toolRoot)
	}
	t.Log("PANDBOX_MATTERMOST_AGENT_EVENTS_STOCK_PASS refused=true wait=true orphan_patch=true restart=true cancel_outcome_only=true failure=true no_output_gap_notice=true")
}
