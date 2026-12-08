package conversation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

func TestPairReadCarriesEachAgentsExecutionObservation(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	since := h.clock.Now().Add(-4 * time.Minute)
	observations := map[Role]*execution.Observation{
		Primary: {State: "progressing", PendingBoundary: "provider_tool_pending", PendingSince: &since},
		Peer:    {State: "progressing", PendingBoundary: "provider_boundary_unobservable"},
	}
	for role, observation := range observations {
		id := h.executionOf(role)
		h.executions.mu.Lock()
		h.executions.processes[id].record.Observation = observation
		h.executions.mu.Unlock()
	}
	p := h.snapshot()
	for role, want := range observations {
		if got := p.View(role).Observation; got == nil || got.PendingBoundary != want.PendingBoundary {
			t.Fatalf("%s observation = %+v, want %+v", role, got, want)
		}
	}
	if got := p.View(Primary).Observation.PendingSince; got == nil || !got.Equal(since) {
		t.Fatalf("primary pending_since = %v", got)
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Participants []struct {
			Observation *struct {
				PendingBoundary string     `json:"pending_boundary"`
				PendingSince    *time.Time `json:"pending_since"`
			} `json:"observation"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil || wire.Participants[0].Observation == nil || wire.Participants[0].Observation.PendingSince == nil || wire.Participants[1].Observation == nil {
		t.Fatalf("pair API agents lack their observation: %s", encoded)
	}
	stored, err := h.repo.ConversationByID(context.Background(), h.pair.ID)
	if err != nil || stored.View(Primary).Observation != nil || stored.View(Peer).Observation != nil {
		t.Fatalf("observation is read from the execution, never stored with the pair: %+v", stored.Participants)
	}
}
