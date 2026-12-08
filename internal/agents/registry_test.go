package agents_test

import (
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Fable 5.2 replaces Fable 5.1 in the same position for new selections.
func TestClaudeOffersFable52InPlaceOfFable51(t *testing.T) {
	claude, ok := agents.Lookup(agents.Claude)
	if !ok {
		t.Fatal("Claude agent is missing")
	}
	model, ok := claude.Model("claude-fable-5-2")
	if !ok || model.Label != "Fable 5.2" || !model.SupportsEffort || claude.Models[2] != model {
		t.Fatalf("Fable 5.2 = %+v, %v in %+v", model, ok, claude.Models)
	}
	if old, ok := claude.Model("claude-fable-5-1"); ok {
		t.Fatalf("Fable 5.1 is still offered: %+v", old)
	}
}

// GPT-6.2 Astra and GPT-6.2 Sol are offered right after GPT-6.1 Sol, which
// stays first: clients that preselect a model start with the first one, and
// adding models does not change that default. Every model offered before
// keeps its order, and admission of sessions and conversations accepts both
// new models with every Codex effort.
func TestCodexOffersGPT62AstraAndSol(t *testing.T) {
	codex, ok := agents.Lookup(agents.Codex)
	if !ok {
		t.Fatal("Codex agent is missing")
	}
	added := []agents.Model{
		{ID: "gpt-6.2-astra", Label: "GPT-6.2 Astra", SupportsEffort: true},
		{ID: "gpt-6.2-sol", Label: "GPT-6.2 Sol", SupportsEffort: true},
	}
	want := []string{"gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol",
		"gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.5", "gpt-5.4", "gpt-5.4-mini", "gpt-5.3-codex-spark"}
	got := make([]string, 0, len(codex.Models))
	for _, model := range codex.Models {
		got = append(got, model.ID)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("Codex models = %v, want %v", got, want)
	}
	for i, model := range added {
		if codex.Models[1+i] != model {
			t.Fatalf("Codex model %d = %+v, want %+v", 1+i, codex.Models[1+i], model)
		}
		for _, effort := range codex.Efforts {
			selection := session.AgentSelection{Kind: agents.Codex, Model: model.ID, Effort: effort.ID}
			if err := selection.Offered(); err != nil {
				t.Errorf("%+v is not admitted: %v", selection, err)
			}
		}
		if err := (session.AgentSelection{Kind: agents.Claude, Model: model.ID, Effort: "high"}).Offered(); err == nil {
			t.Errorf("Claude admits Codex model %s", model.ID)
		}
	}
}
