package execution

import (
	"context"
	"errors"
)

const (
	// attachmentQueueFrames bounds the live frames buffered for one reader.
	attachmentQueueFrames = 64
)

var errReplayCaughtUp = errors.New("replay caught up")

// fanoutAttachment is one reader of a live execution hub. It owns the
// reader's registration, its output cursor and the replay high-water mark.
type fanoutAttachment struct {
	hub    *executionFanout
	reader *executionReader
	record Record
	after  uint64
	high   uint64
}

func (h *executionFanout) attachment(record Record, after uint64) *fanoutAttachment {
	reader := &executionReader{frames: make(chan StreamFrame, attachmentQueueFrames), done: make(chan struct{})}
	return &fanoutAttachment{hub: h, reader: reader, record: record, after: after}
}

// streamFanout registers before the finite journal catch-up so no live frame
// is missed, then delivers buffered live frames past the replayed cursor.
func streamFanout(ctx context.Context, a *fanoutAttachment, bridge *finiteReplayBridge, emit func(StreamFrame) error) error {
	defer bridge.Close()
	if err := a.register(); err != nil {
		return err
	}
	defer a.unregister()
	complete, err := a.catchUp(ctx, bridge, emit)
	if complete {
		return err
	}
	return a.deliverLive(ctx, emit)
}

func (a *fanoutAttachment) register() error {
	h := a.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seen.IsZero() || h.incarnation != a.record.RuntimeIncarnation {
		if h.failure != nil {
			return h.failure
		}
		return streamError("source_unavailable", a.record, true)
	}
	h.readers[a.reader] = struct{}{}
	return nil
}

func (a *fanoutAttachment) unregister() {
	a.hub.mu.Lock()
	delete(a.hub.readers, a.reader)
	a.hub.mu.Unlock()
}

// catchUp replays the journal until the runtime reports caught_up. It is
// complete when replay failed, ended without catching up, or reached a
// terminal execution whose output is complete.
func (a *fanoutAttachment) catchUp(ctx context.Context, bridge *finiteReplayBridge, emit func(StreamFrame) error) (bool, error) {
	terminal := false
	err := readAgentStream(ctx, bridge, a.record, &a.after, func(f StreamFrame) error {
		if f.State != nil {
			a.high = f.State.HighWater
		}
		if err := emit(f); err != nil {
			return err
		}
		if f.Kind != "caught_up" {
			return nil
		}
		if f.State.Status.Terminal() && f.State.OutputComplete {
			terminal = true
			if err := emit(StreamFrame{Kind: "terminal", State: f.State}); err != nil {
				return err
			}
		}
		return errReplayCaughtUp
	})
	_ = bridge.Close()
	if !errors.Is(err, errReplayCaughtUp) {
		return true, err
	}
	return terminal, nil
}

// deliverLive forwards buffered live frames until a terminal frame, a reader
// drop, cancellation or an emit failure.
func (a *fanoutAttachment) deliverLive(ctx context.Context, emit func(StreamFrame) error) error {
	for {
		f, open, err := a.receive(ctx)
		if !open {
			return err
		}
		deliver, err := a.admit(&f)
		if err != nil {
			return err
		}
		if !deliver {
			continue
		}
		if err := emit(f); err != nil {
			return err
		}
		if f.Kind == "terminal" {
			return nil
		}
	}
}

// receive prefers disconnection to draining frames after a known gap/overflow.
func (a *fanoutAttachment) receive(ctx context.Context) (StreamFrame, bool, error) {
	select {
	case <-a.reader.done:
		return StreamFrame{}, false, a.dropReason()
	default:
	}
	select {
	case <-ctx.Done():
		return StreamFrame{}, false, ctx.Err()
	case <-a.reader.done:
		return StreamFrame{}, false, a.dropReason()
	case f := <-a.reader.frames:
		a.hub.mu.Lock()
		a.reader.bytes -= frameSize(f)
		a.hub.mu.Unlock()
		return f, true, nil
	}
}

func (a *fanoutAttachment) dropReason() error {
	a.hub.mu.Lock()
	defer a.hub.mu.Unlock()
	return a.reader.err
}

// admit deduplicates a live frame against the cursor replay already covered,
// rebases gaps on that cursor and stamps state with the replay high water.
func (a *fanoutAttachment) admit(f *StreamFrame) (bool, error) {
	if f.Kind == "caught_up" {
		return false, nil
	}
	if f.Output != nil {
		if f.Output.Sequence <= a.after {
			return false, nil
		}
		if f.Output.Sequence != a.after+1 {
			return false, streamError("noncontiguous_output", a.record, true)
		}
		a.after = f.Output.Sequence
	}
	if f.Gap != nil && !a.admitGap(f) {
		return false, nil
	}
	return f.State == nil || a.admitState(f), nil
}

func (a *fanoutAttachment) admitGap(f *StreamFrame) bool {
	if f.Gap.MissingThrough <= a.after {
		return false
	}
	gap := *f.Gap
	gap.RequestedCursor = a.after
	gap.MissingFrom = a.after + 1
	f.Gap = &gap
	a.after = f.Gap.MissingThrough
	return true
}

func (a *fanoutAttachment) admitState(f *StreamFrame) bool {
	if f.Kind == "state" && f.State.LatestCursor < max(a.after, a.high) {
		return false
	}
	copied := *f.State
	copied.HighWater = a.high
	f.State = &copied
	return true
}
