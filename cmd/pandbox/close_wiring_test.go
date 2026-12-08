package main

import (
	"testing"

	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// The production store runs the conversation engine, and the
// terminal service gets it at construction (with the close policy), so
// close recovery, a method of that service, never runs without it.
func TestTheCloseGetsTheConversationEngineAtConstruction(t *testing.T) {
	engine := conversationEngine((*mongodb.Store)(nil), nil, nil, nil)
	if engine == nil {
		t.Fatal("the Mongo store runs no conversation engine")
	}
	defer engine.Close()
	if options := terminalCloseOptions(nil, engine); len(options) != 2 {
		t.Fatalf("terminal close options = %d, want the policy and the conversations", len(options))
	}
	if engine := conversationEngine(struct{}{}, nil, nil, nil); engine != nil {
		t.Fatal("a store without conversations got an engine")
	}
}
