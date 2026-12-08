package runtime

import (
	"context"
	"io"
)

// closeHandshakeTimeout bounds waiting for admitted sends plus the peer ack.
const closeHandshakeTimeout = 2 * physicalWriteTimeout

func (b *logicalBridge) Close() error {
	b.closeOnce.Do(func() { b.closeErr = b.close() })
	return b.closeErr
}

// close finishes the reader at once, then tells the peer after every admitted
// send. A handshake failure or timeout fails the shared physical transport.
func (b *logicalBridge) close() error {
	b.finish(io.EOF)
	ctx, cancel := context.WithTimeout(context.Background(), closeHandshakeTimeout)
	defer cancel()
	acquired, err := b.acquireCloseSlot(ctx)
	if !acquired {
		return err
	}
	defer func() { b.sendSlot <- struct{}{} }()
	if err = b.closeHandshake(ctx); err != nil {
		b.mux.fail(err)
	}
	b.mux.forget(b.id)
	return err
}

// acquireCloseSlot takes the send slot so a close follows every admitted send,
// including a writer descheduled before reaching the shared physical writer.
// It reports false when the transport already ended or the wait timed out.
func (b *logicalBridge) acquireCloseSlot(ctx context.Context) (bool, error) {
	select {
	case <-b.mux.done:
		return false, nil
	case <-ctx.Done():
		b.mux.fail(ctx.Err())
		return false, ctx.Err()
	case <-b.sendSlot:
	}
	select {
	case <-b.mux.done:
		b.sendSlot <- struct{}{}
		return false, nil
	default:
		return true, nil
	}
}

func (b *logicalBridge) closeHandshake(ctx context.Context) error {
	if err := b.mux.bridge.Send(ctx, map[string]any{"type": "channel.close", "runtime_incarnation": b.Identity().Incarnation, "channel_id": b.id}); err != nil {
		return err
	}
	select {
	case <-b.ack:
	case <-b.mux.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// acknowledgeClose records the peer's channel.closed and ends the reader.
func (b *logicalBridge) acknowledgeClose() {
	b.ackOnce.Do(func() { close(b.ack) })
	b.finish(io.EOF)
}
