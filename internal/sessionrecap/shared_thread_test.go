package sessionrecap

import (
	"context"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type sharedThreadRepo struct {
	recapRepo
	tabs []terminal.Record
}

func (r *sharedThreadRepo) ListTerminals(context.Context, string) ([]terminal.Record, error) {
	return r.tabs, nil
}
func (r *sharedThreadRepo) SaveSessionRecap(_ context.Context, _ session.Record, target *terminal.Record, value *recap.Record) (bool, error) {
	for i, tab := range r.tabs {
		if tab.ID == target.ID && tab.Generation == target.Generation && tab.RuntimeIncarnation == target.RuntimeIncarnation && tab.Agent.Binding == target.Agent.Binding {
			r.tabs[i].Recap = value
			r.saves++
			return true, nil
		}
	}
	return false, nil
}

func TestResumedConversationUpdatesEveryBoundTerminal(t *testing.T) {
	for _, rebind := range []bool{false, true} {
		t.Run(map[bool]string{false: "shared", true: "sibling_rebound_during_inference"}[rebind], func(t *testing.T) {
			now := time.Now()
			repo := &sharedThreadRepo{}
			for _, id := range []string{"original", "resumed"} {
				repo.tabs = append(repo.tabs, terminal.Record{ID: id, Generation: 1, RuntimeIncarnation: "runtime", State: terminal.StateRunning, LaunchKind: "codex", Agent: &terminal.AgentMetadata{Binding: fixtureThread}})
			}
			repo.tabs[0].Recap = &recap.Record{Summary: "Earlier recap", ThreadID: fixtureThread, CadenceBucket: 1, UpdatedAt: now.Add(-time.Minute)}
			source := recap.Source{ThreadID: fixtureThread, Completed: 4, LastEvent: now, History: "User: task", Revision: "latest"}
			generated, changed := 0, 0
			w := &Worker{Repository: repo, Now: func() time.Time { return now }, Changed: func(string) { changed++ }}
			w.readHistory = func(_ context.Context, _ session.Record, threads []string) ([]recap.Source, error) {
				if len(threads) != 1 || threads[0] != fixtureThread {
					t.Fatal("duplicate or wrong source", threads)
				}
				return []recap.Source{source}, nil
			}
			w.generateSummary = func(_ context.Context, _ session.Record, _ recap.Source, previous *recap.Record) (string, error) {
				generated++
				if previous == nil || previous.Summary != "Earlier recap" {
					t.Fatal("lost shared context", previous)
				}
				if rebind {
					repo.tabs[1].Agent = &terminal.AgentMetadata{Binding: "another-thread"}
				}
				return "Shared progress", nil
			}
			if err := w.scanSession(t.Context(), session.Record{}); err != nil {
				t.Fatal(err)
			}
			if generated != 1 || changed != 1 || repo.tabs[0].Recap.Summary != "Shared progress" {
				t.Fatal(generated, changed, repo.tabs)
			}
			if rebind {
				if repo.saves != 1 || repo.tabs[1].Recap != nil {
					t.Fatal("rebound sibling accepted stale recap", repo.saves, repo.tabs[1])
				}
				return
			}
			if repo.saves != 2 || repo.tabs[1].Recap == nil || repo.tabs[1].Recap.Summary != "Shared progress" {
				t.Fatal("missing sibling recap", repo.saves, repo.tabs[1])
			}
			now = now.Add(2 * time.Minute)
			repo.tabs[0], repo.tabs[1] = repo.tabs[1], repo.tabs[0]
			if err := w.scanSession(t.Context(), session.Record{}); err != nil {
				t.Fatal(err)
			}
			if generated != 1 || repo.saves != 2 {
				t.Fatal("inventory order changed cadence", generated, repo.saves)
			}
		})
	}
}
