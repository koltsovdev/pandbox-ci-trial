package runtime

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

const physicalWriteTimeout = 3 * time.Second

// Admission is cancelable; once admitted, a complete physical frame belongs to
// the transport. The logical caller can leave without corrupting peer frames.
func (b *logicalBridge) sendOwned(ctx context.Context, value any) error {
	frame, err := json.Marshal(map[string]any{"type": "channel.message", "runtime_incarnation": b.Identity().Incarnation, "channel_id": b.id, "payload": value})
	if err != nil {
		b.sendSlot <- struct{}{}
		return err
	}
	select {
	case <-ctx.Done():
		b.sendSlot <- struct{}{}
		return ctx.Err()
	case <-b.done:
		b.sendSlot <- struct{}{}
		return io.ErrClosedPipe
	case <-b.mux.done:
		b.sendSlot <- struct{}{}
		return b.mux.Err()
	case <-b.mux.writeSlot:
	}
	select {
	case <-ctx.Done():
		b.mux.writeSlot <- struct{}{}
		b.sendSlot <- struct{}{}
		return ctx.Err()
	case <-b.done:
		b.mux.writeSlot <- struct{}{}
		b.sendSlot <- struct{}{}
		return io.ErrClosedPipe
	default:
	}
	return b.writeAdmitted(ctx, frame)
}

func (b *logicalBridge) writeAdmitted(ctx context.Context, frame json.RawMessage) error {
	result := make(chan error, 1)
	go func() {
		defer func() { b.mux.writeSlot <- struct{}{}; b.sendSlot <- struct{}{} }()
		writeCtx, cancel := context.WithTimeout(b.mux.ctx, physicalWriteTimeout)
		defer cancel()
		err := b.mux.bridge.Send(writeCtx, frame)
		if err != nil {
			b.mux.fail(err)
		}
		result <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-result:
		return err
	}
}
