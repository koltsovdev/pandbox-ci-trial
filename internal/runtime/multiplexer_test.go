package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type muxTestBridge struct {
	incoming chan any
	closed   chan struct{}
	closes   atomic.Int32
	sends    atomic.Int32
}

func newMuxTestBridge() *muxTestBridge {
	return &muxTestBridge{incoming: make(chan any, 512), closed: make(chan struct{})}
}
func (b *muxTestBridge) Identity() AgentIdentity { return AgentIdentity{Incarnation: "runtime"} }
func (b *muxTestBridge) Close() error {
	if b.closes.Add(1) == 1 {
		close(b.closed)
	}
	return nil
}
func (b *muxTestBridge) Send(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.sends.Add(1)
	raw, _ := json.Marshal(value)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	reply := map[string]any{"type": "channel.message", "channel_id": wire["channel_id"], "payload": wire["payload"]}
	if wire["type"] == "channel.close" {
		reply["type"] = "channel.closed"
	}
	select {
	case b.incoming <- reply:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closed:
		return errors.New("closed")
	}
}
func (b *muxTestBridge) Receive(ctx context.Context, value any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closed:
		return errors.New("closed")
	case frame := <-b.incoming:
		raw, _ := json.Marshal(frame)
		return json.Unmarshal(raw, value)
	}
}
func TestMultiplexerIsolatesRequestsAndClosesOnlyLogicalAttachment(t *testing.T) {
	physical := newMuxTestBridge()
	mux := NewMultiplexer(t.Context(), physical, nil)
	defer mux.Close()
	a, _ := mux.Open(t.Context())
	b, _ := mux.Open(t.Context())
	if err := a.Send(t.Context(), map[string]any{"request_id": "a", "data": "first"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(t.Context(), map[string]any{"request_id": "b", "data": "second"}); err != nil {
		t.Fatal(err)
	}
	var right, left map[string]any
	if err := b.Receive(t.Context(), &right); err != nil {
		t.Fatal(err)
	}
	if err := a.Receive(t.Context(), &left); err != nil {
		t.Fatal(err)
	}
	if left["request_id"] != "a" || right["request_id"] != "b" {
		t.Fatal("cross-channel delivery", left, right)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	if physical.closes.Load() != 0 {
		t.Fatal("logical detach closed physical owner")
	}
	if err := b.Send(t.Context(), map[string]any{"request_id": "still-live"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Receive(t.Context(), &right); err != nil || right["request_id"] != "still-live" {
		t.Fatal(right, err)
	}
	_ = b.Close()
	_ = mux.Close()
	if physical.closes.Load() != 1 {
		t.Fatal("physical close count", physical.closes.Load())
	}
}
func TestMultiplexerOverflowDetachesSlowReaderAndOwnerCancellationDrains(t *testing.T) {
	physical := newMuxTestBridge()
	ctx, cancel := context.WithCancel(t.Context())
	mux := NewMultiplexer(ctx, physical, nil)
	slow, _ := mux.Open(ctx)
	fast, _ := mux.Open(ctx)
	id := slow.(*logicalBridge).id
	for i := 0; i < 130; i++ {
		physical.incoming <- map[string]any{"type": "channel.message", "channel_id": id, "payload": map[string]any{"sequence": i}}
	}
	select {
	case <-slow.(*logicalBridge).done:
	case <-time.After(time.Second):
		t.Fatal("unbounded slow reader")
	}
	if err := fast.Send(ctx, map[string]any{"request_id": "healthy"}); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := fast.Receive(ctx, &reply); err != nil || reply["request_id"] != "healthy" {
		t.Fatal(reply, err)
	}
	cancel()
	select {
	case <-mux.Done():
	case <-time.After(time.Second):
		t.Fatal("owner did not drain")
	}
	_ = mux.Close()
	if physical.closes.Load() != 1 {
		t.Fatal("physical process closed repeatedly", physical.closes.Load())
	}
}

type delayedMuxBridge struct {
	*muxTestBridge
	started, release chan struct{}
}

func (b *delayedMuxBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	payload, _ := wire["payload"].(map[string]any)
	if payload["request_id"] == "blocked" {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.muxTestBridge.Send(ctx, value)
}
func TestMultiplexerCanceledRequestLeavesOtherChannelsAlive(t *testing.T) {
	physical := newMuxTestBridge()
	mux := NewMultiplexer(t.Context(), physical, nil)
	defer mux.Close()
	reader, _ := mux.Open(t.Context())
	peer, _ := mux.Open(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := reader.Send(ctx, map[string]any{"request_id": "cancelled"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-mux.Done():
		t.Fatal("one canceled logical request closed sandbox transport")
	default:
	}
	if err := peer.Send(t.Context(), map[string]any{"request_id": "healthy"}); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := peer.Receive(t.Context(), &reply); err != nil || reply["request_id"] != "healthy" {
		t.Fatal(reply, err)
	}
	_ = reader.Close()
	_ = peer.Close()
}
func TestMultiplexerCloseWaitsForAlreadyStartedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		physical := &delayedMuxBridge{muxTestBridge: newMuxTestBridge(), started: make(chan struct{}), release: make(chan struct{})}
		mux := NewMultiplexer(t.Context(), physical, nil)
		defer mux.Close()
		reader, _ := mux.Open(t.Context())
		sent := make(chan error, 1)
		go func() { sent <- reader.Send(t.Context(), map[string]any{"request_id": "blocked"}) }()
		<-physical.started
		closed := make(chan error, 1)
		go func() { closed <- reader.Close() }()
		<-reader.(*logicalBridge).done
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatal("close acknowledged before an earlier send reached the wire", err)
		default:
		}
		close(physical.release)
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		if err := reader.Send(t.Context(), map[string]any{"request_id": "after-close"}); err == nil {
			t.Fatal("closed logical channel was resurrected")
		}
	})
}

func TestMultiplexerCancellationWhileWaitingToSendLeavesPeersAlive(t *testing.T) {
	physical := &delayedMuxBridge{muxTestBridge: newMuxTestBridge(), started: make(chan struct{}), release: make(chan struct{})}
	mux := NewMultiplexer(t.Context(), physical, nil)
	defer mux.Close()
	reader, _ := mux.Open(t.Context())
	peer, _ := mux.Open(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	sent := make(chan error, 1)
	go func() { sent <- reader.Send(ctx, map[string]any{"request_id": "blocked"}) }()
	<-physical.started
	cancel()
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-mux.Done():
		t.Fatal("pre-wire cancellation closed peers")
	default:
	}
	close(physical.release)
	if err := peer.Send(t.Context(), map[string]any{"request_id": "healthy"}); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := peer.Receive(t.Context(), &reply); err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	_ = peer.Close()
}
