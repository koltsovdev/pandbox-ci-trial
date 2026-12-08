package main

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/httpapi"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// conversationHistory serves the history limit and its use from the Mongo
// store and its history keeper.
type conversationHistory struct {
	store interface {
		HistoryPolicy(context.Context) (mongodb.HistoryPolicy, error)
		UpdateHistoryPolicy(ctx context.Context, expected, limit int64) (mongodb.HistoryPolicy, error)
	}
	keeper interface {
		Usage() mongodb.HistoryUsage
		LimitChanged()
	}
}

func (h conversationHistory) HistorySettings(ctx context.Context) (httpapi.ConversationHistoryView, error) {
	policy, err := h.store.HistoryPolicy(ctx)
	if err != nil {
		return httpapi.ConversationHistoryView{}, err
	}
	return h.view(policy), nil
}

func (h conversationHistory) UpdateHistoryLimit(ctx context.Context, expected, limit int64) (httpapi.ConversationHistoryView, error) {
	policy, err := h.store.UpdateHistoryPolicy(ctx, expected, limit)
	switch {
	case errors.Is(err, mongodb.ErrHistoryLimitInvalid):
		return httpapi.ConversationHistoryView{}, httpapi.ErrConversationHistoryLimitInvalid
	case errors.Is(err, mongodb.ErrHistoryPolicyChanged):
		return httpapi.ConversationHistoryView{}, httpapi.ErrConversationHistoryConflict
	case err != nil:
		return httpapi.ConversationHistoryView{}, err
	}
	h.keeper.LimitChanged() // a lowered limit removes the oldest now
	return h.view(policy), nil
}

func (h conversationHistory) view(policy mongodb.HistoryPolicy) httpapi.ConversationHistoryView {
	usage := h.keeper.Usage()
	view := httpapi.ConversationHistoryView{
		Policy: httpapi.ConversationHistoryPolicy{Revision: policy.Revision, LimitBytes: policy.LimitBytes, MinBytes: mongodb.MinHistoryLimit, MaxBytes: mongodb.MaxHistoryLimit},
		Usage: httpapi.ConversationHistoryUsage{State: usage.State, Estimating: usage.Estimating, Error: usage.Error,
			Collections: []httpapi.ConversationHistoryPart{}, Categories: []httpapi.ConversationHistoryPart{}},
	}
	if estimate := usage.Estimate; estimate != nil {
		used := estimate.UsedBytes
		started := estimate.StartedAt
		view.Usage.UsedBytes, view.Usage.OverLimit = &used, used > policy.LimitBytes
		view.Usage.ObservedFrom, view.Usage.ObservedAt = &started, estimate.FinishedAt
		for _, collection := range estimate.Collections {
			records := collection.Records
			view.Usage.Collections = append(view.Usage.Collections, httpapi.ConversationHistoryPart{Name: collection.Name, UsedBytes: collection.UsedBytes,
				Records: &records, OldestRecordAt: collection.OldestRecordAt})
		}
		for _, category := range estimate.Categories {
			view.Usage.Categories = append(view.Usage.Categories, httpapi.ConversationHistoryPart{Name: category.Name, UsedBytes: category.UsedBytes})
		}
	}
	return view
}
