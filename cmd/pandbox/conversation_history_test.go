package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/httpapi"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

type historyStoreStub struct {
	policy mongodb.HistoryPolicy
	err    error
}

func (s *historyStoreStub) HistoryPolicy(context.Context) (mongodb.HistoryPolicy, error) {
	return s.policy, s.err
}

func (s *historyStoreStub) UpdateHistoryPolicy(_ context.Context, expected, limit int64) (mongodb.HistoryPolicy, error) {
	if s.err != nil {
		return mongodb.HistoryPolicy{}, s.err
	}
	s.policy = mongodb.HistoryPolicy{Revision: expected + 1, LimitBytes: limit}
	return s.policy, nil
}

type historyKeeperStub struct {
	usage   mongodb.HistoryUsage
	changed int
}

func (k *historyKeeperStub) Usage() mongodb.HistoryUsage { return k.usage }
func (k *historyKeeperStub) LimitChanged()               { k.changed++ }

// The store's refusals become the API's, a saved limit wakes the keeper, and
// the use is over the limit only above it.
func TestConversationHistoryMapsTheStoreAndTheKeeper(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		err, want error
	}{
		{mongodb.ErrHistoryLimitInvalid, httpapi.ErrConversationHistoryLimitInvalid},
		{mongodb.ErrHistoryPolicyChanged, httpapi.ErrConversationHistoryConflict},
	} {
		keeper := &historyKeeperStub{}
		history := conversationHistory{store: &historyStoreStub{err: c.err}, keeper: keeper}
		if _, err := history.UpdateHistoryLimit(ctx, 0, mongodb.MinHistoryLimit); !errors.Is(err, c.want) {
			t.Fatalf("%v: got %v, want %v", c.err, err, c.want)
		}
		if keeper.changed != 0 {
			t.Fatalf("%v woke the keeper", c.err)
		}
	}
	unavailable := errors.New("store down")
	if _, err := (conversationHistory{store: &historyStoreStub{err: unavailable}, keeper: &historyKeeperStub{}}).HistorySettings(ctx); !errors.Is(err, unavailable) {
		t.Fatalf("read failure = %v", err)
	}

	finished := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	keeper := &historyKeeperStub{usage: mongodb.HistoryUsage{State: "complete", Estimate: &mongodb.HistoryEstimate{
		StartedAt: finished.Add(-time.Minute), FinishedAt: &finished, UsedBytes: 100 << 20,
		Collections: []mongodb.HistoryCollectionUsage{{Name: mongodb.ConversationEventsCollection, UsedBytes: 100 << 20, Records: 7}},
		Categories:  []mongodb.HistoryCategoryUsage{{Name: "tools", UsedBytes: 60 << 20}},
	}}}
	store := &historyStoreStub{policy: mongodb.HistoryPolicy{Revision: 3, LimitBytes: 1 << 30}}
	history := conversationHistory{store: store, keeper: keeper}
	view, err := history.HistorySettings(ctx)
	if err != nil || view.Usage.OverLimit || *view.Usage.UsedBytes != 100<<20 || view.Policy.Revision != 3 ||
		view.Policy.MinBytes != mongodb.MinHistoryLimit || view.Policy.MaxBytes != mongodb.MaxHistoryLimit {
		t.Fatalf("view = %+v, %v", view, err)
	}
	if len(view.Usage.Collections) != 1 || *view.Usage.Collections[0].Records != 7 || len(view.Usage.Categories) != 1 {
		t.Fatalf("breakdown = %+v", view.Usage)
	}
	view, err = history.UpdateHistoryLimit(ctx, 3, mongodb.MinHistoryLimit)
	if err != nil || view.Policy.Revision != 4 || view.Policy.LimitBytes != mongodb.MinHistoryLimit || !view.Usage.OverLimit || keeper.changed != 1 {
		t.Fatalf("after lowering: %+v, %v, keeper woken %d times", view, err, keeper.changed)
	}
	keeper.usage.Error = "removal_failed" // a failed pass after a complete one
	if view, _ = history.HistorySettings(ctx); view.Usage.Error != "removal_failed" || view.Usage.UsedBytes == nil {
		t.Fatalf("a failed pass beside an earlier estimate: %+v", view.Usage)
	}
	keeper.usage = mongodb.HistoryUsage{State: "failed", Error: "estimate_failed"}
	if view, _ = history.HistorySettings(ctx); view.Usage.UsedBytes != nil || view.Usage.OverLimit || view.Usage.Error != "estimate_failed" {
		t.Fatalf("a failed estimate shows a use: %+v", view.Usage)
	}
}
