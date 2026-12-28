package agents_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/session"
)

// The first model is the default. Keep both 5.5 selections available and
// offer Fable 5.2 in place of 5.1.
func TestClaudeCatalog(t *testing.T) {
	claude, ok := agents.Lookup(agents.Claude)
	want := []agents.Model{
		{ID: "claude-opus-5-5", Label: "Opus 5.5", SupportsEffort: true},
		{ID: "claude-opus-5-6", Label: "Opus 5.6", SupportsEffort: true},
		{ID: "claude-sonnet-5-6", Label: "Sonnet 5.6", SupportsEffort: true},
		{ID: "claude-haiku-5-5", Label: "Haiku 5.5", SupportsEffort: true},
		{ID: "claude-fable-5-2", Label: "Fable 5.2", SupportsEffort: true},
		{ID: "claude-sonnet-5-5", Label: "Sonnet 5.5", SupportsEffort: true},
	}
	if !ok || !slices.Equal(claude.Models, want) {
		t.Fatalf("Claude models = %+v, want %+v", claude.Models, want)
	}
}

func TestClaudeAdmitsOpusAndSonnet56(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
			selection := session.AgentSelection{Kind: agents.Claude, Model: model, Effort: effort}
			if err := selection.Offered(); err != nil {
				t.Errorf("%+v is not admitted: %v", selection, err)
			}
		}
	}
}

// Keep the default first and check that the newer models are admitted with
// every Codex effort.
func TestCodexOffersAstraAndSolModels(t *testing.T) {
	codex, ok := agents.Lookup(agents.Codex)
	if !ok {
		t.Fatal("Codex agent is missing")
	}
	added := []agents.Model{
		{ID: "gpt-6.3-astra", Label: "GPT-6.3 Astra", SupportsEffort: true},
		{ID: "gpt-6.2-astra", Label: "GPT-6.2 Astra", SupportsEffort: true},
		{ID: "gpt-6.2-sol", Label: "GPT-6.2 Sol", SupportsEffort: true},
	}
	want := []string{"gpt-6.1-sol", "gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol",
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
