package main

import (
	"context"
	"log/slog"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobilefeed"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// The feed has its own readiness. General startup and other history
// readers do not wait for these indexes. Join the worker before storage
// is closed, including on early return from startup.
func startMobileFeed(parent context.Context, store any, conversations *conversation.Service, logger *slog.Logger) (mobilefeed.Reader, func()) {
	db, ok := store.(*mongodb.Store)
	if !ok || conversations == nil {
		return mobilefeed.Reader{}, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		db.KeepFeedIndexes(ctx, logger, mongodb.DefaultFeedIndexBuild)
	}()
	return mobilefeed.Reader{Store: db, Live: conversations.MobileFeedState}, func() { cancel(); <-done }
}
