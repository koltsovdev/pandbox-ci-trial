package mongodb

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Some indexes are built apart from the schema, while the server already
// serves: a large collection can take longer than the start's budget.

// IndexBuild is how such a build tries: each attempt in its own budget, and
// a pause after a failure that doubles up to MaxPause.
type IndexBuild struct {
	Attempt  time.Duration
	Pause    time.Duration
	MaxPause time.Duration
}

// DefaultIndexBuild: half an hour an attempt, then 30 s doubling to 5 min
// between failures.
var DefaultIndexBuild = IndexBuild{Attempt: 30 * time.Minute, Pause: 30 * time.Second, MaxPause: 5 * time.Minute}

// backgroundIndex is one such build and what it says of its outcome.
type backgroundIndex struct {
	attempt func(context.Context) error
	// readyLine and failedLine are the log messages of the two states.
	readyLine, failedLine string
	// conflict is the error trying again cannot help. It is logged by
	// onConflict, or as any failure without one.
	conflict   error
	onConflict func(error)
	// ready, when set, is called once the index is built.
	ready func()
}

// keepIndex tries until an attempt succeeds or fails with a conflict, ctx
// ends (the start of a stop) or the store's mutation fence is lost. The
// caller waits for it before closing the store. A failure is logged once
// until its reason changes.
func (s *Store) keepIndex(ctx context.Context, logger *slog.Logger, build IndexBuild, index backgroundIndex) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.mutationCtx != nil {
		defer context.AfterFunc(s.mutationCtx, cancel)()
	}
	pause, failed := build.Pause, ""
	for {
		started := time.Now()
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, build.Attempt)
		err := index.attempt(attemptCtx)
		cancelAttempt()
		if err == nil {
			logger.Info(index.readyLine, "state", "ready", "duration_ms", time.Since(started).Milliseconds())
			if index.ready != nil {
				index.ready()
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		conflict := errors.Is(err, index.conflict)
		if conflict && index.onConflict != nil {
			index.onConflict(err)
			return
		}
		if reason := err.Error(); reason != failed {
			failed = reason
			logger.Error(index.failedLine, "state", "failed", "error", err, "retry_in", pause.String())
		}
		if conflict {
			return
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		pause = min(2*pause, build.MaxPause)
	}
}

// The codes of createIndexes for an index listed with another definition:
// IndexOptionsConflict and IndexKeySpecsConflict.
const (
	indexOptionsConflict  = 85
	indexKeySpecsConflict = 86
)

func isIndexConflict(err error) bool {
	var command mongo.CommandError
	return errors.As(err, &command) && (command.Code == indexOptionsConflict || command.Code == indexKeySpecsConflict)
}
