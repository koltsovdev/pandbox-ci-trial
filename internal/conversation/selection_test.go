package conversation

import (
	"context"
	"errors"
	"testing"
)

// A Codex service tier is the thread's: thread/start (and thread/resume)
// carry it, and every turn summary names it.
func TestCodexServiceTierIsSentAndReported(t *testing.T) {
	h := newBareHarness(t)
	request := h.createRequest("codex", "codex")
	request.Peer, request.Primary.ServiceTier = nil, ServiceTierFast
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	h.startParticipants()
	h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	params := inputsWithMethod(t, h.executions.process(h.executionOf(Primary)), "thread/start")[0]["params"].(map[string]any)
	if params["serviceTier"] != "fast" {
		t.Fatalf("thread/start = %+v", params)
	}
	if _, err := h.send(freshKey(), Primary, "go"); err != nil {
		t.Fatal(err)
	}
	h.eventually("turn completed", func() bool { return len(h.eventsOf(EventAgentTurn)) == 2 })
	if turn := h.eventsOf(EventAgentTurn)[1]; turn.Data["service_tier"] != "fast" {
		t.Fatalf("turn = %+v", turn)
	}
	request.IdempotencyKey, request.Primary = "key-2", AgentSpec{Kind: "claude", Model: catalogModel("claude"), Effort: "high", ServiceTier: ServiceTierFast}
	if _, err := h.service.Create(context.Background(), request); !errors.Is(err, ErrUnsupportedServiceTier) {
		t.Fatalf("Claude service tier = %v", err)
	}
}

// A turn summary names what the provider confirmed the process runs with,
// and what V1 started it with where the provider says nothing.
func TestTurnSummaryNamesTheConfirmedSelection(t *testing.T) {
	for _, test := range []struct {
		kind     string
		tier     string
		reported map[string]any
		want     Selection
	}{
		{"codex", "", map[string]any{"model": "gpt-resolved", "reasoningEffort": "low", "serviceTier": "flex"}, Selection{Model: "gpt-resolved", Effort: "low", ServiceTier: "flex"}},
		// Not reported: what V1 started the process with.
		{"codex", ServiceTierFast, map[string]any{}, Selection{Model: catalogModel("codex"), Effort: "high", ServiceTier: "fast"}},
		// Reported as null: none, not the requested value.
		{"codex", ServiceTierFast, map[string]any{"serviceTier": nil, "reasoningEffort": nil}, Selection{Model: catalogModel("codex")}},
		{"claude", "", map[string]any{"model": "claude-resolved"}, Selection{Model: "claude-resolved", Effort: "high"}},
		{"claude", "", map[string]any{}, Selection{Model: catalogModel("claude"), Effort: "high"}},
	} {
		h := newBareHarness(t)
		h.executions.reported = test.reported
		request := h.createRequest(test.kind, test.kind)
		request.Peer, request.Primary.ServiceTier = nil, test.tier
		c, err := h.service.Create(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		h.pair = c
		h.startParticipants()
		h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
		if _, err := h.send(freshKey(), Primary, "go"); err != nil {
			t.Fatal(err)
		}
		h.eventually("turn completed", func() bool { return len(h.eventsOf(EventAgentTurn)) == 2 })
		turn := h.eventsOf(EventAgentTurn)[1].Data
		got := Selection{}
		got.Model, _ = turn["model"].(string)
		got.Effort, _ = turn["effort"].(string)
		got.ServiceTier, _ = turn["service_tier"].(string)
		if got != test.want {
			t.Fatalf("%s reported %+v: turn = %+v", test.kind, test.reported, turn)
		}
	}
}
