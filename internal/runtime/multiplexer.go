package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

// Multiplexer owns one physical bridge: its single writer slot, the routing
// table of logical channels and the transport lifetime. Journals and accepted
// work remain runtime-owned; detaching a logical reader never cancels a process.
type Multiplexer struct {
	ctx       context.Context
	writeSlot chan struct{}
	bridge    AgentBridge
	mu        sync.Mutex
	channels  map[string]*logicalBridge
	done      chan struct{}
	once      sync.Once
	err       error
	onLoss    func()
}

// multiplexFrame is one physical frame addressed to a logical channel.
type multiplexFrame struct {
	Type      string          `json:"type"`
	Channel   string          `json:"channel_id"`
	Payload   json.RawMessage `json:"payload"`
	Code      string          `json:"code"`
	Retryable bool            `json:"retryable"`
}

func NewMultiplexer(ctx context.Context, bridge AgentBridge, onLoss func()) *Multiplexer {
	m := &Multiplexer{ctx: ctx, writeSlot: make(chan struct{}, 1), bridge: bridge, channels: map[string]*logicalBridge{}, done: make(chan struct{}), onLoss: onLoss}
	m.writeSlot <- struct{}{}
	go func() {
		select {
		case <-ctx.Done():
			m.fail(ctx.Err())
		case <-m.done:
		}
	}()
	go m.read(ctx)
	return m
}
func (m *Multiplexer) Identity() AgentIdentity { return m.bridge.Identity() }
func (m *Multiplexer) Done() <-chan struct{}   { return m.done }
func (m *Multiplexer) Err() error              { m.mu.Lock(); defer m.mu.Unlock(); return m.err }

// Open registers a new logical channel while the transport is alive and below
// its logical channel capacity.
func (m *Multiplexer) Open(ctx context.Context) (AgentBridge, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	if len(m.channels) >= MaxLogicalChannels {
		return nil, &AgentError{Code: "channel_capacity", Retryable: true}
	}
	b := newLogicalBridge(m)
	m.channels[b.id] = b
	return b, nil
}
func (m *Multiplexer) Close() error { m.fail(io.EOF); return nil }

// fail ends the transport once: every logical channel finishes with err, the
// physical bridge closes and the owner is told about the loss.
func (m *Multiplexer) fail(err error) {
	m.once.Do(func() {
		m.mu.Lock()
		m.err = err
		all := m.channels
		m.channels = map[string]*logicalBridge{}
		close(m.done)
		m.mu.Unlock()
		for _, b := range all {
			b.finish(err)
		}
		_ = m.bridge.Close()
		if m.onLoss != nil {
			m.onLoss()
		}
	})
}

func (m *Multiplexer) read(ctx context.Context) {
	for {
		var wire multiplexFrame
		if err := m.bridge.Receive(ctx, &wire); err != nil {
			m.fail(err)
			return
		}
		if err := m.route(wire); err != nil {
			m.fail(err)
			return
		}
	}
}

// route delivers one physical frame. A frame for a channel that is no longer
// registered is dropped; a peer error or malformed frame ends the transport.
func (m *Multiplexer) route(wire multiplexFrame) error {
	if wire.Type == "error" {
		return &AgentError{Code: wire.Code, Retryable: wire.Retryable}
	}
	b := m.channel(wire.Channel)
	switch {
	case b == nil:
	case wire.Type == "channel.closed":
		b.acknowledgeClose()
	case wire.Type != "channel.message" || len(wire.Payload) == 0:
		return errors.New("invalid multiplex frame")
	case !b.enqueue(wire.Payload):
		go b.Close()
	}
	return nil
}

func (m *Multiplexer) channel(id string) *logicalBridge {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.channels[id]
}

func (m *Multiplexer) forget(id string) {
	m.mu.Lock()
	delete(m.channels, id)
	m.mu.Unlock()
}
