package main

import (
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// The server does not start without the date its unread counts begin at: a
// conversation recovered before it would publish messages nobody counts.
func TestStartUnreadNeedsItsDate(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	announced := func() { t.Error("counts announced") }
	stop, err := startUnread(t.Context(), struct{}{}, quiet, mongodb.DefaultIndexBuild, announced)
	if err != nil {
		t.Fatalf("a store without conversations: %v", err)
	}
	stop()
	db, err := mongodb.Connect(t.Context(), "mongodb://127.0.0.1:1/unread")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := startUnread(t.Context(), db, quiet, mongodb.DefaultIndexBuild, announced); err == nil {
		t.Fatal("started without the date")
	}
}
