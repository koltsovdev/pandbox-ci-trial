package main

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

type feedWorkerLog struct {
	slog.Handler
	failed  chan struct{}
	release chan struct{}
}

func (l feedWorkerLog) Handle(_ context.Context, record slog.Record) error {
	if record.Level == slog.LevelError {
		close(l.failed)
		<-l.release
	}
	return nil
}

func TestStartMobileFeed(t *testing.T) {
	// A disconnected client fails the first index listing immediately.
	// Hold the worker in its failure log before the first retry timer.
	db, err := mongodb.Connect(t.Context(), "mongodb://127.0.0.1:1/feed")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		log := feedWorkerLog{slog.Default().Handler(), make(chan struct{}), make(chan struct{})}
		reader, stop := startMobileFeed(t.Context(), db, &conversation.Service{}, slog.New(log))
		<-log.failed
		done := make(chan struct{})
		start := time.Now()
		go func() { stop(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Error("stop returned while worker was blocked")
		default:
		}
		close(log.release)
		<-done
		if time.Since(start) != 0 {
			t.Fatal("stop waited for retry timer")
		}
		if reader.Store != db || reader.Live == nil || reader.Live(t.Context(), "owner", "unknown") != nil {
			t.Fatal("missing feed wiring")
		}
	})
}
