package mattermost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestToolAndTurnCardsUseFullEventWithinServerBudget(t *testing.T) {
	text := strings.Repeat("é🧪", 3_000)
	for _, tc := range []struct {
		kind, heading string
		data          map[string]any
	}{
		{conversation.EventAgentTool, "🔧 shell", map[string]any{
			"phase": "completed", "name": "shell", "input": text, "output": text, "result_json": "private payload",
		}},
		{conversation.EventAgentTurn, "Turn failed", map[string]any{
			"phase": "completed", "status": "failed", "failure": text, "status_detail_json": "private payload",
		}},
		{conversation.EventAgentTurn, "Done", map[string]any{
			"phase": "completed", "status": "completed", "local_command": "compact", "local_command_result": text,
		}},
	} {
		t.Run(tc.heading, func(t *testing.T) {
			posts := make(chan post, 2)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				var p post
				if json.NewDecoder(r.Body).Decode(&p) != nil || r.URL.Path != "/api/v4/posts" {
					t.Error("unexpected card request")
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				posts <- p
				p.ID = "posted"
				_ = json.NewEncoder(out).Encode(p)
			}))
			t.Cleanup(server.Close)
			w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
			sender := testEventSender(w, "channel")
			room := conversation.Conversation{ID: "room", Participants: []conversation.Participant{{Role: conversation.Primary}, {Role: conversation.Peer}}}
			sender.setAnchor(conversation.Primary, "existing-answer")
			event := conversation.Event{Type: tc.kind, Role: conversation.Primary, Full: true, Data: tc.data}
			original, _ := json.Marshal(event.Data)
			for _, limit := range []int{16_383, 82} {
				sender.postLimit = limit
				if result := sender.SendEvent(t.Context(), room, event); result.Outcome != delivery.Delivered {
					t.Fatalf("card not delivered at limit %d: %+v", limit, result)
				}
				p := inboundReceive(t, posts)
				raw, _ := json.Marshal(p.Props)
				if strings.Contains(string(raw), "private payload") {
					t.Fatal("post contains non-display data")
				}
				card := decodeBudgetTestCard(t, p)
				if card.Title != tc.heading || p.Message != "**Primary**" {
					t.Fatalf("card heading %q or role %q differs", card.Title, p.Message)
				}
				used := utf8.RuneCountInString(p.Message + "\n\n" + card.Title + card.Text + card.Footer)
				var values []string
				if tc.kind == conversation.EventAgentTool {
					fences := strings.Split(card.Text, "```")
					if len(fences) != 5 || fences[0] != "" || fences[2] != "\n" || fences[4] != "" {
						t.Fatalf("input and output need balanced fences, got %d segments", len(fences))
					}
					values = []string{strings.Trim(fences[1], "\n"), strings.Trim(fences[3], "\n")}
				} else if card.Text != "" {
					values = append(values, card.Text)
				}
				for _, field := range card.Fields {
					used += utf8.RuneCountInString(field.Title + field.Value)
					if strings.HasPrefix(field.Title, "Command result") {
						values = append(values, field.Value)
					}
				}
				if used > limit || !propsFit(p) {
					t.Fatalf("card used %d runes for limit %d", used, limit)
				}
				wantValues := 1
				if tc.kind == conversation.EventAgentTool {
					wantValues = 2
				}
				valuesFound := 0
				for _, value := range values {
					if value == "" {
						continue
					}
					valuesFound++
					if !utf8.ValidString(value) || (limit > 82 && value != text) ||
						(limit == 82 && (!strings.HasSuffix(value, "…") || !strings.HasPrefix(text, strings.TrimSuffix(value, "…")))) {
						t.Fatalf("card text is invalid at limit %d: %d bytes", limit, len(value))
					}
				}
				if valuesFound != wantValues {
					t.Fatalf("got %d values, want %d", valuesFound, wantValues)
				}
			}
			if after, _ := json.Marshal(event.Data); string(after) != string(original) {
				t.Fatal("delivery changed the source event")
			}
		})
	}
}

func TestCardPropsBudgetIncludesJSONEscaping(t *testing.T) {
	card := newOutputCard("Turn failed", cardError)
	card.Text = strings.Repeat("\x01🧪", 200_000) // two visible runes cost seven in serialized props
	identity := answerIdentity{props: map[string]any{"from_webhook": "true"}}
	sender := eventSender{postLimit: 500_000}
	p, ok := sender.boundedCardPost(identity, card)
	if !ok || !propsFit(p) {
		t.Fatal("could not fit serialized card props")
	}
	shown := p.Props["attachments"].([]outputCard)[0].Text
	if !strings.HasSuffix(shown, "…") || !strings.HasPrefix(card.Text, strings.TrimSuffix(shown, "…")) {
		t.Fatal("props limit did not leave a valid prefix")
	}
}

func TestClaudeCompletionUpdatesTheStartCardAndPreservesInput(t *testing.T) {
	const postLimit = 16_383
	longInput := strings.Repeat("é", 800) + " <full input @channel>"
	for _, tc := range []struct {
		name, input, resultInput string
	}{
		{"complete recovered input", "ls", "ls"},
		{"recovered prefix", longInput, longInput[:1000]},
		{"missing result input", longInput, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type write struct {
				method, path string
				post         post
			}
			writes := make(chan write, 2)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var p post
				if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
					t.Errorf("decode card: %v", err)
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				writes <- write{method: req.Method, path: req.URL.Path, post: p}
				p.ID = "tool-post"
				_ = json.NewEncoder(out).Encode(p)
			}))
			defer server.Close()
			w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
			sender := testEventSender(w, "channel")
			sender.postLimit = postLimit
			sender.setAnchor(conversation.Primary, "existing-answer")
			room := conversation.Conversation{ID: "room"}
			started := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Agent: "claude",
				Generation: 1, ExecutionID: "execution", TurnID: "turn", Full: true,
				Data: map[string]any{"phase": "started", "tool_id": "toolu_1", "name": "Bash", "input": tc.input}}
			completed := started
			completed.Data = map[string]any{"phase": "completed", "tool_id": "toolu_1", "name": "Bash", "output": "command result"}
			if tc.resultInput != "" {
				completed.Data["input"], completed.Data["input_recovered"] = tc.resultInput, true
			}
			for _, event := range []conversation.Event{started, completed} {
				if result := sender.SendEvent(t.Context(), room, event); result.Outcome != delivery.Delivered {
					t.Fatalf("tool event was not delivered: %+v", result)
				}
			}
			start, end := inboundReceive(t, writes), inboundReceive(t, writes)
			if start.method != http.MethodPost || start.path != "/api/v4/posts" || start.post.PendingPostID == "" {
				t.Fatalf("start did not create a post: %s %s", start.method, start.path)
			}
			if end.method != http.MethodPut || end.path != "/api/v4/posts/tool-post/patch" || len(writes) != 0 {
				t.Fatalf("completion did not update the existing post: %s %s", end.method, end.path)
			}
			startCard, endCard := decodeBudgetTestCard(t, start.post), decodeBudgetTestCard(t, end.post)
			input := "```\n" + strings.ReplaceAll(tc.input, "@", "@\u200b") + "\n```"
			if startCard.Title != "🔧 Bash" || startCard.Text != input || startCard.Footer != "in progress" {
				t.Fatalf("start card did not show complete input: %+v", startCard)
			}
			if endCard.Title != "🔧 Bash" || endCard.Text != input+"\n```\ncommand result\n```" ||
				endCard.Footer != "duration unknown" || len(sender.toolPosts) != 0 {
				t.Fatalf("updated card did not show both input and result: %+v", endCard)
			}
		})
	}
}

func TestClaudeCompletionWithoutBoundStartShowsRecoveredInput(t *testing.T) {
	posts := make(chan post, 2)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if err := json.NewDecoder(req.Body).Decode(&p); err != nil || req.Method != http.MethodPost || req.URL.Path != "/api/v4/posts" {
			t.Errorf("expected a new post, got %s %s: %v", req.Method, req.URL.Path, err)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		posts <- p
		p.ID = "tool-post"
		_ = json.NewEncoder(out).Encode(p)
	}))
	t.Cleanup(server.Close)
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	sender.setAnchor(conversation.Primary, "existing-answer")
	room := conversation.Conversation{ID: "room"}
	input := strings.Repeat("é", 490) + " @channel …"
	completed := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Agent: "claude",
		Generation: 1, ExecutionID: "execution", TurnID: "turn", Full: true,
		Data: map[string]any{"phase": "completed", "tool_id": "toolu_1", "name": "Bash", "input": input, "input_recovered": true, "output": "command result"}}
	if result := sender.SendEvent(t.Context(), room, completed); result.Outcome != delivery.Delivered {
		t.Fatalf("tool completion was not delivered: %+v", result)
	}
	card := decodeBudgetTestCard(t, inboundReceive(t, posts))
	wantBody := "```\n" + strings.ReplaceAll(input, "@", "@\u200b") + "\n```\n```\ncommand result\n```"
	if card.Title != "🔧 Bash" || card.Text != wantBody || len(posts) != 0 {
		t.Fatalf("standalone completion did not retain recovered input and output: %+v", card)
	}
}

func decodeBudgetTestCard(t *testing.T, p post) outputCard {
	t.Helper()
	raw, _ := json.Marshal(p.Props["attachments"])
	var cards []outputCard
	if err := json.Unmarshal(raw, &cards); err != nil || len(cards) != 1 {
		t.Fatalf("wrong card attachment: %v", err)
	}
	return cards[0]
}
