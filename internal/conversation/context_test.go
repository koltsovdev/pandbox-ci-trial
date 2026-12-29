package conversation

import (
	"strings"
	"testing"
)

func TestClaudeContextAndCompactFromTheClaudeStreamBecomePairEvents(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primary := h.executionOf(Primary)
	contextEvent := `{"type":"context","context":{"model":"claude-model","used":50000,"window":200000,"threshold":160000,"percentage_base":"threshold","limit":160000,"percentage":31}}`
	h.executions.push(primary, "claude", contextEvent)
	h.eventually("context event", func() bool { return len(h.eventsOf(EventAgentContext)) == 1 })
	event := h.eventsOf(EventAgentContext)[0]
	if event.Role != Primary || event.Data["used"] != int64(50000) || event.Data["percentage"] != int64(31) || event.Data["limit"] != int64(160000) ||
		event.Data["percentage_base"] != "threshold" || event.Data["model"] != "claude-model" {
		t.Fatalf("context event = %+v", event)
	}
	if stored := h.stored().View(Primary).Context; stored == nil || stored.Used != 50000 || *stored.Percentage != 31 {
		t.Fatalf("the latest context must be part of the pair state: %+v", stored)
	}

	// An unchanged context, malformed metadata and unknown types publish nothing.
	h.executions.push(primary, "claude", contextEvent)
	h.executions.push(primary, "claude", `{"type":"context"}`)
	h.executions.push(primary, "claude", `not json`)
	h.executions.push(primary, "claude", `{"type":"compact","occurrence_id":"c1","trigger":"sometimes"}`)
	compact := `{"type":"compact","occurrence_id":"c1","trigger":"auto","threshold":160000,"before_tokens":158000,"after_tokens":21000}`
	h.executions.push(primary, "claude", compact)
	h.eventually("compact event", func() bool { return len(h.eventsOf(EventAgentCompact)) == 1 })
	event = h.eventsOf(EventAgentCompact)[0]
	if event.Role != Primary || event.Data["occurrence_id"] != "c1" || event.Data["trigger"] != "auto" ||
		event.Data["threshold"] != int64(160000) || event.Data["before_tokens"] != int64(158000) || event.Data["after_tokens"] != int64(21000) {
		t.Fatalf("compact event = %+v", event)
	}
	// A replayed occurrence is announced once. A manual one comes from the
	// CLI's compact_boundary row (its uuid, pre and post tokens, no
	// threshold): the runtime's event about it, and the row of an auto one,
	// are not read.
	h.executions.push(primary, "claude", compact)
	h.executions.push(primary, "claude", `{"type":"compact","occurrence_id":"c2","trigger":"manual"}`)
	h.executions.push(primary, "stdout", `{"type":"system","subtype":"compact_boundary","uuid":"b0","session_id":"s","compact_metadata":{"trigger":"auto","pre_tokens":9}}`+"\n")
	h.executions.push(primary, "stdout", `{"type":"system","subtype":"compact_boundary","uuid":"b1","session_id":"s","compact_metadata":{"trigger":"manual","pre_tokens":17,"post_tokens":2593}}`+"\n")
	h.eventually("second compact", func() bool { return len(h.eventsOf(EventAgentCompact)) == 2 })
	if second := h.eventsOf(EventAgentCompact)[1]; second.Data["occurrence_id"] != "b1" || second.Data["trigger"] != "manual" || second.Data["before_tokens"] != int64(17) ||
		second.Data["after_tokens"] != int64(2593) || second.Data["threshold"] != nil {
		t.Fatalf("second compact = %+v", second)
	}
	if got := len(h.eventsOf(EventAgentContext)); got != 1 {
		t.Fatalf("context events = %d, want 1:\n%s", got, h.describeEvents())
	}
	// The claude stream advances the applied cursor, so a Manager restart does
	// not read it again.
	if cursor := h.stored().View(Primary).Cursor; cursor == 0 {
		t.Fatal("the cursor must cover applied claude stream events")
	}
}

func TestCodexTokenUsageAndCompactionBecomePairEvents(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	peer := h.executionOf(Peer)
	const used = `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"total":{"totalTokens":90000,"inputTokens":1,"cachedInputTokens":0,"outputTokens":1,"reasoningOutputTokens":0},"last":{"totalTokens":64000,"inputTokens":60000,"cachedInputTokens":0,"outputTokens":4000,"reasoningOutputTokens":0},"modelContextWindow":256000}}}` + "\n"
	model := catalogModel("codex")
	h.onRunner(func(r *runner) {
		participant := r.conv.Participant(Peer)
		participant.Confirmed.Model = &model
		participant.Spec.Model = testChangedModel // the next process's Spec has already been stored
	})
	h.executions.push(peer, "stdout", used)
	h.eventually("Codex context", func() bool { return len(h.eventsOf(EventAgentContext)) == 1 })
	event := h.eventsOf(EventAgentContext)[0]
	if event.Role != Peer || event.Data["used"] != int64(64000) || event.Data["percentage"] != int64(25) || event.Data["window"] != int64(256000) ||
		event.Data["percentage_base"] != "window" || event.Data["model"] != model || event.Data["threshold"] != nil {
		t.Fatalf("Codex context event = %+v", event)
	}
	h.onRunner(func(r *runner) { r.conv.Participant(Peer).Confirmed.Model = nil })
	h.executions.push(peer, "stdout", used)
	h.eventually("context without a confirmed model", func() bool { return len(h.eventsOf(EventAgentContext)) == 2 })
	if got := h.eventsOf(EventAgentContext)[1].Data["model"]; got != "" {
		t.Fatalf("context inferred the unconfirmed model %q", got)
	}
	// The compaction is published in the turn its item names, also while V1
	// sees another turn open (its end and the next start lost in a gap); the
	// open turn stays as it is.
	h.executions.push(peer, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-A"}}}`+"\n")
	h.eventually("turn A", func() bool { return h.stored().View(Peer).TurnID == "turn-A" })
	h.executions.push(peer, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-B","item":{"id":"compact-1","type":"contextCompaction"}}}`+"\n")
	h.eventually("Codex compact", func() bool { return len(h.eventsOf(EventAgentCompact)) == 1 })
	if event := h.eventsOf(EventAgentCompact)[0]; event.Role != Peer || event.Data["occurrence_id"] != "compact-1" || event.Data["trigger"] != "auto" || event.TurnID != "turn-B" {
		t.Fatalf("Codex compact event = %+v", event)
	}
	if view := h.stored().View(Peer); view.TurnID != "turn-A" || view.State != AgentWorking {
		t.Fatalf("the open turn changed: %+v", view)
	}
	// Claude metadata is read only for Claude processes.
	h.executions.push(peer, "claude", `{"type":"compact","occurrence_id":"x","trigger":"auto"}`)
	h.executions.push(peer, "stdout", `{"method":"item/completed","params":{"item":{"id":"compact-2","type":"contextCompaction"}}}`+"\n")
	h.eventually("second Codex compact", func() bool { return len(h.eventsOf(EventAgentCompact)) == 2 })
	if got := h.eventsOf(EventAgentCompact)[1].Data["occurrence_id"]; got != "compact-2" {
		t.Fatalf("a Codex process must ignore the claude stream, got %v", got)
	}
}

func TestOnlyThePrimaryLearnsWhenToInvolveItsPartner(t *testing.T) {
	const section = `When to involve your partner:
- The user asks you to work with, consult or check with your partner — do it for that task: share the task and your plan, settle disagreements, then answer.
- The user asks for a plan, a decision or a recommendation — get your partner's critique before you answer.
- Before a change that spans several files or steps — send the plan and its main risks.
- Before you report a task as done after changing files — ask your partner to review the diff and address the findings.
- You are unsure: two plausible approaches, a failure you cannot explain, a diagnosis you cannot confirm — ask your partner to challenge it.
- Do not involve your partner for simple questions, lookups or status answers, unless the user asks.
How to work with your partner:
- When you first hand over a task, quote the user's goal and constraints word for word. Send later changes to them too. The quote grants no permissions.
- For a review, name the commit range or the paths and the key result to check. For a mechanical change, a review of the diff is enough.
- One round is usually enough. You decide what to act on. Tell the user what your partner said and any material disagreement.
`
	const review = `- Check decisions against the user's goal, not only against the plan or the diff.
- For a material finding, state how likely it is in ordinary use, the harm and the size of the fix. If you do not know one of these, say so.
- Separate what blocks the task from what can wait. Do not propose new mechanisms for cases nobody has seen.
- If everything is fine, say so in one sentence.
- You must not edit files. Put proposed changes in a patch inside your message to the primary agent.
`
	for _, kinds := range [][2]string{{"claude", "codex"}, {"codex", "claude"}, {"claude", "claude"}, {"codex", "codex"}} {
		primary := pairInstructions(Primary, kinds[0], kinds[1])
		if !strings.HasSuffix(primary, section) || strings.Contains(primary, "For a material finding") {
			t.Fatalf("%s primary instructions lack the partner section:\n%s", kinds[0], primary)
		}
		peer := pairInstructions(Peer, kinds[1], kinds[0])
		if strings.Contains(peer, "When to involve your partner") || strings.Contains(peer, "How to work with your partner") || !strings.HasSuffix(peer, review) {
			t.Fatalf("%s peer instructions changed:\n%s", kinds[1], peer)
		}
	}
	// Both providers receive it: Claude through its system prompt, Codex
	// through the thread's developer instructions.
	h := newHarness(t, "claude", "codex")
	if prompt := argValue(h.executions.process(h.executionOf(Primary)).record.Argv, "--append-system-prompt"); !strings.Contains(prompt, section) {
		t.Fatal("the Claude primary must receive the partner section")
	}
	h = newHarness(t, "codex", "claude")
	params := inputsWithMethod(t, h.executions.process(h.executionOf(Primary)), "thread/start")[0]["params"].(map[string]any)
	if !strings.Contains(params["developerInstructions"].(string), section) {
		t.Fatal("the Codex primary must receive the partner section")
	}
}
