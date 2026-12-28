// Package delivery reads conversation events in order for chat integrations.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

const (
	batchSize        = 64
	readTimeout      = 10 * time.Second
	retryDelay       = time.Second
	idlePollInterval = 5 * time.Second

	deferredReadAttempts       = 3
	deferredProbeInterval      = 30 * time.Second
	pendingOutcomePoll         = 3 * time.Second
	pendingOutcomeWatchTimeout = time.Second
)

// Checkpoint is the last complete event of an exact link. The generation is
// assigned by its store and changes when the link is replaced, even if its
// destination and conversation are the same.
type Checkpoint struct {
	Generation string
	LinkedAt   time.Time // When available, fences incoming provider commands to this link.
	Seq        uint64
	Seeded     bool
}

var (
	ErrLinkChanged = errors.New("chat room link changed")
	ErrUnsupported = errors.New("chat delivery does not support this event")
)

// Checkpoints is scoped to one link. CompareAndAdvance never inserts a link.
type Checkpoints interface {
	LoadCheckpoint(context.Context) (Checkpoint, error)
	CompareAndAdvance(context.Context, Checkpoint, uint64) (bool, error)
}

type Source interface {
	Get(context.Context, string, string) (conversation.Conversation, error)
	Events(context.Context, string, string, uint64, int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error)
	ReleaseWaiter(string, <-chan struct{})
}

// LiveStateSource lets an integration observe current state independently of
// delivery. Subscribe before Get, then wait for publication or release the
// waiter on exit. An observer never reads or updates a delivery checkpoint.
type LiveStateSource interface {
	Get(context.Context, string, string) (conversation.Conversation, error)
	WatchEvents(context.Context, string, string) (<-chan struct{}, error)
	ReleaseWaiter(string, <-chan struct{})
}

type Outcome uint8

const (
	Unconfirmed Outcome = iota
	Refused
	Delivered
	Ignored
	Skipped        // the sink confirms this event has no delivery for its destination
	Deferred       // no write took place, so the reader can retry at the same checkpoint
	PendingOutcome // the event needs a conversation outcome before it can be rendered
)

type Result struct {
	Outcome            Outcome
	Err                error
	Permanent          bool // a definite refusal specific to the event payload
	PartiallyDelivered bool // at least one earlier part was acknowledged
}

type Gap struct {
	From, Through uint64
}

// Sink delivers a whole event. It owns rendering and any parts and safe
// retries of that event. The sink delivers a gap or permanent refusal notice,
// or explicitly settles it under its provider recovery policy.
type Sink interface {
	SendEvent(context.Context, conversation.Conversation, conversation.Event) Result
	SendGap(context.Context, conversation.Conversation, Gap) Result
	SendRefusalNotice(context.Context, conversation.Conversation, uint64) Result
	// NotifyDeferred is advisory. It never authorizes a checkpoint advance.
	NotifyDeferred(context.Context, uint64, error)
}

type Blocked struct {
	Seq                uint64
	Kind               string
	Outcome            Outcome // Delivered means the checkpoint could not be confirmed after delivery.
	Err                error
	PartiallyDelivered bool
}

func (e *Blocked) Error() string {
	return fmt.Sprintf("chat delivery blocked at event %d (%s)", e.Seq, e.Kind)
}

func (e *Blocked) Unwrap() error { return e.Err }

type Reader struct {
	OwnerID, ConversationID string
	Source                  Source
	Checkpoints             Checkpoints
	Sink                    Sink
	OnDeferred              func(*Blocked) // optional notification before the first deferral delay
}

// Run drains saved and live events through the same cursor. The caller owns
// the lifetime and makes sure only one reader runs for the link.
func (r Reader) Run(ctx context.Context, cursor Checkpoint) error {
	cursor, err := r.Prepare(ctx, cursor)
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		done, err := r.readBatch(ctx, &cursor)
		if done || err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Prepare initializes an old link before the integration admits input. Events
// produced by that input must fall after the baseline even if the reader has
// not started yet. Run also calls Prepare for callers that only send output.
func (r Reader) Prepare(ctx context.Context, cursor Checkpoint) (Checkpoint, error) {
	if cursor.Seeded {
		return cursor, nil
	}
	for {
		readCtx, cancel := context.WithTimeout(ctx, readTimeout)
		current, err := r.Source.Get(readCtx, r.OwnerID, r.ConversationID)
		cancel()
		if err == nil {
			// Initial adoption deliberately skips all state reflected before
			// the link was followed, including unpublished events.
			return r.advance(ctx, cursor, current.EventSeq)
		}
		if errors.Is(err, conversation.ErrNotFound) {
			return cursor, err
		}
		if err := sleep(ctx, retryDelay); err != nil {
			return cursor, err
		}
	}
}

func (r Reader) readBatch(ctx context.Context, cursor *Checkpoint) (bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	events, wake, current, err := r.Source.Events(readCtx, r.OwnerID, r.ConversationID, cursor.Seq, batchSize)
	cancel()
	if wake != nil {
		defer r.Source.ReleaseWaiter(r.ConversationID, wake)
	}
	if errors.Is(err, conversation.ErrNotFound) {
		return false, err
	}
	if err != nil {
		return false, sleep(ctx, retryDelay)
	}
	if len(events) > 0 {
		return false, r.sendBatch(ctx, cursor, current, events)
	}
	if served := current.Snapshot().EventSeq; served > cursor.Seq {
		if err := r.sendGap(ctx, cursor, current, served); err != nil {
			return false, err
		}
	}
	if current.Status.Terminal() && cursor.Seq >= current.EventSeq {
		return true, nil
	}
	return false, waitForEvents(ctx, wake, idlePollInterval)
}

func (r Reader) sendBatch(ctx context.Context, cursor *Checkpoint, current conversation.Conversation, events []conversation.Event) error {
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		if event.Seq <= cursor.Seq {
			continue
		}
		if event.Seq-1 > cursor.Seq {
			if err := r.sendGap(ctx, cursor, current, event.Seq-1); err != nil {
				return err
			}
			if event.Seq <= cursor.Seq {
				continue
			}
		}
		if err := r.sendEvent(ctx, cursor, current, event); err != nil {
			return err
		}
	}
	return nil
}

func (r Reader) sendEvent(ctx context.Context, cursor *Checkpoint, current conversation.Conversation, event conversation.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := admittedDelivery(ctx)
	defer cancel()
	// No chat was available when this file was admitted. Only the web
	// conversation offers it, so no sink has anything to deliver.
	if event.Type == conversation.EventAgentFileExport && event.FileExport != nil && event.FileExport.WebOnly() {
		return r.commit(ctx, cursor, event.Seq, event.Type, Result{Outcome: Skipped})
	}
	result, err := r.sendWithDeferredRetry(ctx, current, event)
	if err != nil {
		return err
	}
	// A sink without file support must leave the event for a newer release.
	if event.Type == conversation.EventAgentFileExport && result.Outcome == Ignored {
		return &Blocked{Seq: event.Seq, Kind: event.Type, Outcome: Refused, Err: ErrUnsupported}
	}
	if result.Outcome == Refused && result.Permanent && !errors.Is(result.Err, ErrUnsupported) {
		notice := r.Sink.SendRefusalNotice(ctx, current, event.Seq)
		notice.PartiallyDelivered = notice.PartiallyDelivered || result.PartiallyDelivered
		return r.confirmNotice(ctx, cursor, event.Seq, event.Type, notice)
	}
	if result.Outcome != Delivered && result.Outcome != Ignored && result.Outcome != Skipped {
		return &Blocked{Seq: event.Seq, Kind: event.Type, Outcome: result.Outcome, Err: result.Err,
			PartiallyDelivered: result.PartiallyDelivered}
	}
	return r.commit(ctx, cursor, event.Seq, event.Type, result)
}

// A deferral proves that no provider write occurred. Once the fast retry
// budget is spent, probe periodically at the same sequence until it resolves.
func (r Reader) sendWithDeferredRetry(ctx context.Context, current conversation.Conversation, event conversation.Event) (Result, error) {
	for attempt := 1; ctx.Err() == nil; attempt++ {
		result := r.Sink.SendEvent(ctx, current, event)
		if result.Outcome == PendingOutcome {
			var err error
			result, err = r.awaitPendingOutcome(ctx, current, event)
			if err != nil {
				return Result{}, err
			}
		}
		if result.Outcome != Deferred {
			return result, nil
		}
		if attempt == 1 && r.OnDeferred != nil {
			r.OnDeferred(&Blocked{Seq: event.Seq, Kind: event.Type, Outcome: Deferred, Err: result.Err})
		}
		delay := deferredProbeInterval
		switch {
		case attempt < deferredReadAttempts:
			delay = time.Duration(attempt) * retryDelay
		case attempt == deferredReadAttempts:
			r.Sink.NotifyDeferred(ctx, event.Seq, result.Err)
		}
		if err := sleep(ctx, delay); err != nil {
			return Result{}, err
		}
	}
	return Result{}, ctx.Err()
}

// Keep the durable cursor at this event until the conversation outcome is
// stored. Subscribing before the fresh read closes the publication race.
func (r Reader) awaitPendingOutcome(ctx context.Context, current conversation.Conversation, event conversation.Event) (Result, error) {
	source, _ := r.Source.(LiveStateSource)
	for ctx.Err() == nil {
		var wake <-chan struct{}
		if source != nil {
			watch, cancel := context.WithTimeout(ctx, pendingOutcomeWatchTimeout)
			wake, _ = source.WatchEvents(watch, r.OwnerID, r.ConversationID)
			cancel()
		}
		result := r.Sink.SendEvent(ctx, current, event)
		var err error
		if result.Outcome == PendingOutcome {
			err = waitForEvents(ctx, wake, pendingOutcomePoll)
		}
		if wake != nil {
			source.ReleaseWaiter(r.ConversationID, wake)
		}
		if result.Outcome != PendingOutcome || err != nil {
			return result, err
		}
	}
	return Result{}, ctx.Err()
}

func (r Reader) sendGap(ctx context.Context, cursor *Checkpoint, current conversation.Conversation, through uint64) error {
	ctx, cancel := admittedDelivery(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	result := r.Sink.SendGap(ctx, current, Gap{From: cursor.Seq + 1, Through: through})
	return r.confirmNotice(ctx, cursor, through, "retention_gap", result)
}

func (r Reader) confirmNotice(ctx context.Context, cursor *Checkpoint, through uint64, kind string, result Result) error {
	if result.Outcome != Delivered && result.Outcome != Skipped {
		return &Blocked{Seq: through, Kind: kind, Outcome: result.Outcome, Err: result.Err,
			PartiallyDelivered: result.PartiallyDelivered}
	}
	return r.commit(ctx, cursor, through, kind, result)
}

func (r Reader) commit(ctx context.Context, cursor *Checkpoint, seq uint64, kind string, result Result) error {
	saved, err := r.advance(ctx, *cursor, seq)
	if err == nil {
		*cursor = saved
	} else if result.Outcome == Delivered && !errors.Is(err, ErrLinkChanged) {
		// The write is already visible. A reader that stops resolving its
		// checkpoint must tell the integration before the next reader starts.
		return &Blocked{Seq: seq, Kind: kind, Outcome: Delivered, Err: err,
			PartiallyDelivered: result.PartiallyDelivered}
	}
	return err
}

// advance resolves a lost write acknowledgement without ever sending the
// already confirmed event again. The same check arbitrates first-time seeds.
func (r Reader) advance(ctx context.Context, previous Checkpoint, seq uint64) (Checkpoint, error) {
	seeding := !previous.Seeded
	for ctx.Err() == nil {
		writeCtx, cancel := context.WithTimeout(ctx, readTimeout)
		committed, err := r.Checkpoints.CompareAndAdvance(writeCtx, previous, seq)
		cancel()
		if errors.Is(err, ErrLinkChanged) {
			return previous, err
		}
		if err == nil && committed {
			return Checkpoint{Generation: previous.Generation, Seq: seq, Seeded: true}, nil
		}

		current, err := r.readCheckpoint(ctx, previous.Generation)
		if err != nil {
			return previous, err
		}
		if current.Seeded && (seeding || current.Seq >= seq) {
			return current, nil
		}
		previous = current
		if err := sleep(ctx, retryDelay); err != nil {
			return previous, err
		}
	}
	return previous, ctx.Err()
}

func (r Reader) readCheckpoint(ctx context.Context, generation string) (Checkpoint, error) {
	for {
		readCtx, cancel := context.WithTimeout(ctx, readTimeout)
		current, err := r.Checkpoints.LoadCheckpoint(readCtx)
		cancel()
		if errors.Is(err, ErrLinkChanged) || (err == nil && current.Generation != generation) {
			return current, ErrLinkChanged
		}
		if err == nil {
			return current, nil
		}
		if err := sleep(ctx, retryDelay); err != nil {
			return current, err
		}
	}
}

func waitForEvents(ctx context.Context, wake <-chan struct{}, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
	case <-timer.C:
	}
	return nil
}

func sleep(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
