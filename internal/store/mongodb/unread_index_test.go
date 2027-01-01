package mongodb

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// Without a database the builder waits between its tries. It ends with its
// context at once, and no count is announced.
func TestUnreadIndexWorkerEndsWithItsContext(t *testing.T) {
	store, err := Connect(t.Context(), "mongodb://127.0.0.1:1/unread")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	from := time.Now()
	store.unreadFrom.Store(&from)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			store.KeepUnreadIndex(ctx, slog.New(slog.DiscardHandler), DefaultIndexBuild, func() { t.Error("announced without an index") })
		}()
		time.Sleep(time.Hour)
		synctest.Wait()
		canceled := time.Now()
		cancel()
		<-done
		if waited := time.Since(canceled); waited != 0 || store.unreadReady.Load() {
			t.Fatalf("the worker ended after %s, ready %t", waited, store.unreadReady.Load())
		}
	})
}
