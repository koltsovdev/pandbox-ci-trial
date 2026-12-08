package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

const (
	// logicalQueueBytes and logicalQueueFrames bound the frames one slow
	// logical reader may hold before its channel is closed.
	logicalQueueBytes  = 2 << 20
	logicalQueueFrames = 128
)

// logicalBridge is one logical channel over a Multiplexer: a bounded inbound
// queue, one admitted sender at a time and a close handshake with the peer.
type logicalBridge struct {
	mux           *Multiplexer
	id            string
	mu            sync.Mutex
	frames        []json.RawMessage
	bytes         int
	wake          chan struct{}
	done, ack     chan struct{}
	once, ackOnce sync.Once
	err           error
	closeOnce     sync.Once
	closeErr      error
	sendSlot      chan struct{}
}

func newLogicalBridge(m *Multiplexer) *logicalBridge {
	b := &logicalBridge{mux: m, id: NewRequestID("channel"), wake: make(chan struct{}, 1), sendSlot: make(chan struct{}, 1), done: make(chan struct{}), ack: make(chan struct{})}
	b.sendSlot <- struct{}{}
	return b
}

func (b *logicalBridge) Identity() AgentIdentity { return b.mux.bridge.Identity() }

func (b *logicalBridge) Send(ctx context.Context, value any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		return io.ErrClosedPipe
	case <-b.sendSlot:
	}
	if err := ctx.Err(); err != nil {
		b.sendSlot <- struct{}{}
		return err
	}
	select {
	case <-b.done:
		b.sendSlot <- struct{}{}
		return io.ErrClosedPipe
	default:
	}
	return b.sendOwned(ctx, value)
}

// enqueue reports false when the reader exceeded its queue bound; the channel
// keeps that failure and the router closes it.
func (b *logicalBridge) enqueue(frame json.RawMessage) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return true
	}
	if b.bytes+len(frame) > logicalQueueBytes || len(b.frames) >= logicalQueueFrames {
		b.err = errors.New("logical runtime reader is too slow")
		return false
	}
	b.frames = append(b.frames, frame)
	b.bytes += len(frame)
	select {
	case b.wake <- struct{}{}:
	default:
	}
	return true
}

func (b *logicalBridge) Receive(ctx context.Context, target any) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame, err := b.dequeue()
		if err != nil {
			return err
		}
		if frame != nil {
			return json.Unmarshal(frame, target)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.done:
			return io.EOF
		case <-b.wake:
		}
	}
}

// dequeue returns the next routed frame, nil when none is queued yet, or the
// channel's terminal error.
func (b *logicalBridge) dequeue() (json.RawMessage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return nil, b.err
	}
	if len(b.frames) == 0 {
		return nil, nil
	}
	frame := b.frames[0]
	b.frames[0] = nil
	b.frames = b.frames[1:]
	b.bytes -= len(frame)
	return frame, nil
}

func (b *logicalBridge) finish(err error) {
	b.once.Do(func() {
		b.mu.Lock()
		if b.err == nil {
			b.err = err
		}
		b.frames = nil
		b.bytes = 0
		close(b.done)
		b.mu.Unlock()
	})
}
