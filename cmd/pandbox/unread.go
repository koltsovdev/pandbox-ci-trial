package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// unreadStartTimeout bounds the one write and read of the starting date.
const unreadStartTimeout = 10 * time.Second

// startUnread begins the unread counts of the session list: it saves the
// date of the installation's first start with them, before recovery publishes
// anything, and builds the count's index in the background. ready rereads
// the list once the counts are there. Join the worker before storage is
// closed, including on early return from startup.
func startUnread(parent context.Context, store any, logger *slog.Logger, build mongodb.IndexBuild, ready func()) (func(), error) {
	db, ok := store.(*mongodb.Store)
	if !ok {
		return func() {}, nil
	}
	startCtx, cancelStart := context.WithTimeout(parent, unreadStartTimeout)
	err := db.StartUnreadCounting(startCtx, time.Now())
	cancelStart()
	if err != nil {
		return nil, err
	}
	return startBackground(parent, func(ctx context.Context) { db.KeepUnreadIndex(ctx, logger, build, ready) }), nil
}
