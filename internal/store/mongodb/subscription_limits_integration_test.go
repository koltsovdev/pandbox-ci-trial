//go:build integration

package mongodb

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

func TestSubscriptionLimitsSurviveARestart(t *testing.T) {
	store, uri := providerMongoStore(t)
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	limits := func(account string, percent int64) integrations.SubscriptionLimits {
		return integrations.SubscriptionLimits{Account: account, Usage: agents.SubscriptionUsage{Plan: "pro", MeasuredAt: at, Windows: []agents.SubscriptionWindow{
			{DurationMinutes: 10080, UsedPercent: percent, ResetsAt: at.Add(time.Hour), MeasuredAt: at},
			{Scope: "model", DurationMinutes: 10080, UsedPercent: percent, ResetsAt: at.Add(time.Hour), MeasuredAt: at}}}}
	}
	save := func(owner, kind string, value integrations.SubscriptionLimits) {
		t.Helper()
		if err := store.SaveSubscriptionLimits(t.Context(), owner, kind, value); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(s *Store, owner, kind string, want integrations.SubscriptionLimits) {
		t.Helper()
		got, err := s.LoadSubscriptionLimits(t.Context(), owner, kind)
		got.Usage.MeasuredAt = got.Usage.MeasuredAt.UTC()
		for index := range got.Usage.Windows {
			window := &got.Usage.Windows[index]
			window.ResetsAt, window.MeasuredAt = window.ResetsAt.UTC(), window.MeasuredAt.UTC()
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s %s = %+v, %v; want %+v", owner, kind, got, err, want)
		}
	}
	expect(store, "owner", agents.Codex, integrations.SubscriptionLimits{})
	save("owner", agents.Codex, limits("a", 0))
	save("owner", agents.Codex, limits("b", 82))
	save("owner", agents.Claude, limits("7", 22))
	save("other", agents.Codex, limits("c", 1))
	nothingLimited := limits("d", 0)
	nothingLimited.Usage.Windows = []agents.SubscriptionWindow{}
	save("unlimited", agents.Codex, nothingLimited)

	restarted, err := Open(t.Context(), uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close(context.Background()) })
	expect(restarted, "owner", agents.Codex, limits("b", 82))
	if err := restarted.DeleteSubscriptionLimits(t.Context(), "owner", agents.Codex); err != nil {
		t.Fatal(err)
	}
	expect(restarted, "owner", agents.Codex, integrations.SubscriptionLimits{})
	expect(restarted, "owner", agents.Claude, limits("7", 22))
	expect(restarted, "other", agents.Codex, limits("c", 1))
	expect(restarted, "unlimited", agents.Codex, nothingLimited)
}
