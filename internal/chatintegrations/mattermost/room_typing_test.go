package mattermost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestRoomTypingAggregatesFreshTurns(t *testing.T) {
	now := time.Now()
	var typing roomTyping
	moment := func(seconds int) time.Time { return now.Add(time.Duration(seconds) * time.Second) }
	attached := &conversation.StreamHealth{State: conversation.StreamAttached}
	reconnecting := &conversation.StreamHealth{State: conversation.StreamReconnecting}
	primary := conversation.ParticipantSnapshot{Role: conversation.Primary, Generation: 1, Stream: attached}
	peer := conversation.ParticipantSnapshot{Role: conversation.Peer, Generation: 2, Stream: attached}
	observe := func(seconds int, seq uint64) {
		typing.observe(conversation.Snapshot{Status: "active", StateSeq: seq, Participants: []conversation.ParticipantSnapshot{primary, peer}}, moment(seconds))
	}
	var calls int
	check := func(seconds, expected int) {
		t.Helper()
		err := typing.send(t.Context(), moment(seconds), func(context.Context) error { calls++; return nil })
		if err != nil || calls != expected {
			t.Fatalf("at %ds, typing calls = %d, want %d (error %v)", seconds, calls, expected, err)
		}
	}
	primary.State = conversation.AgentWorking
	primary.Turn = &conversation.TurnSnapshot{ID: "background", Kind: "background"}
	observe(0, 1)
	check(0, 1)
	primary.Turn = &conversation.TurnSnapshot{ID: "first", Kind: "user"}
	observe(1, 2)
	check(1, 1)
	peer.State = conversation.AgentWorking
	peer.Turn = &conversation.TurnSnapshot{ID: "second", Kind: "user"}
	observe(2, 5)
	check(2, 1)
	primary.State = conversation.AgentReady
	primary.Turn = nil
	peer.Stream = reconnecting
	observe(6, 6)
	check(6, 2)
	observe(11, 7)
	check(11, 3)
	observe(18, 8)
	check(18, 3) // reconnecting reads did not extend the lease
	peer.Stream = attached
	observe(19, 7)
	check(19, 3) // older observation cannot reopen work
	observe(20, 9)
	check(20, 4)
	peer.State = conversation.AgentReady
	peer.Turn = nil
	observe(21, 10)
	check(25, 4)
}

func TestRoomTypingRateLimitAndCancellation(t *testing.T) {
	now := time.Now()
	var typing roomTyping
	typing.observe(conversation.Snapshot{Status: "active", Participants: []conversation.ParticipantSnapshot{
		{Role: conversation.Primary, State: conversation.AgentWorking, Turn: &conversation.TurnSnapshot{ID: "one", Kind: "user"},
			Stream: &conversation.StreamHealth{State: conversation.StreamAttached}},
	}}, now)
	calls := 0
	send := func(context.Context) error {
		calls++
		return rateLimitError{wait: 11 * time.Second}
	}
	var limit rateLimitError
	if err := typing.send(t.Context(), now, send); !errors.As(err, &limit) {
		t.Fatalf("wanted 429, got %v", err)
	}
	if err := typing.send(t.Context(), now.Add(10*time.Second), send); err != nil || calls != 1 {
		t.Fatalf("sent before Retry-After: %d, %v", calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := typing.send(ctx, now.Add(11*time.Second), send); err != nil || calls != 1 {
		t.Fatalf("sent after context cancellation: %d, %v", calls, err)
	}
	if err := typing.send(t.Context(), now.Add(11*time.Second), send); !errors.As(err, &limit) || calls != 2 {
		t.Fatalf("typing did not resume at Retry-After: %d, %v", calls, err)
	}
}
