package conversation

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// admissionTiming measures one SendMessage attempt, step by step, so the
// time between a client's Send and its 202 can be attributed: the waits in
// the runner's queue (the runner also does agent work and housekeeping), the
// ownership load, and each store step of the admission. It is logged once
// per attempt (logAdmission) with IDs, durations and an outcome class only:
// never a key, a client_ref, text or an error message. One exception: an
// attempt whose caller left before its command ran gets a caller_timeout
// record, and the command, if it still runs, a late one of its own
// (caller_waiting=false).
//
// The runner goroutine owns the fields set inside the send command; the
// caller sets the rest before it posts that command (the channel send
// orders them), and reads nothing the command sets unless the command
// answered.
type admissionTiming struct {
	start time.Time
	// The ownership and snapshot load (Service.load): its wait in the
	// runner's queue and its run.
	loadQueue, load time.Duration
	// posted is when the send command was offered to the runner.
	posted time.Time
	// Set by the send command, on the runner.
	sendQueue, confirm, keyLookup, payloadInsert time.Duration
	stateWrite, publish, wake                    time.Duration
	kind                                         string
	messageID                                    string
	// saving: a save is being timed; a save nested in it (a wake that
	// saves) counts as the outer save's wake.
	saving bool
}

// Admission kinds.
const (
	admissionNew           = "new"
	admissionReplay        = "replay"
	admissionTerminal      = "terminal_replay"
	admissionCallerTimeout = "caller_timeout"
	admissionRunnerStopped = "runner_stopped"
)

func newAdmissionTiming(start time.Time) *admissionTiming { return &admissionTiming{start: start} }

// since measures a step with the monotonic clock.
func since(start time.Time) time.Duration { return time.Since(start) }

// timedCall is call with the queue wait and run time of fn measured. queue
// and run are set only once fn ran; the caller reads them after call
// answered.
func (r *runner) timedCall(ctx context.Context, queue, run *time.Duration, fn func() error) error {
	posted := time.Now()
	return r.call(ctx, func() error {
		started := time.Now()
		*queue = started.Sub(posted)
		err := fn()
		*run = since(started)
		return err
	})
}

// commandAnswered: err is the answer of a command that ran (what it set
// is visible to the caller), not a caller that stopped waiting or a runner
// that ended before it.
func commandAnswered(err error) bool {
	return !errors.Is(err, ErrStopped) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// timeSave splits a save timed for an admission into its state write, its
// event publication and the actions after it (the wake). Saves nested in
// those actions are part of the wake.
func (t *admissionTiming) timeSave() (outer bool) {
	if t == nil || t.saving {
		return false
	}
	t.saving = true
	return true
}

func (t *admissionTiming) endSave() {
	t.saving = false
}

// admissionOutcome names the result class of an attempt for the log.
func admissionOutcome(err error) string {
	switch {
	case err == nil:
		return "admitted"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "caller_gone"
	case errors.Is(err, ErrUnconfirmed):
		return "unconfirmed"
	case errors.Is(err, ErrIdempotencyConflict):
		return "idempotency_conflict"
	case errors.Is(err, ErrInboxFull):
		return "inbox_full"
	case errors.Is(err, ErrBacklog):
		return "backlog"
	case errors.Is(err, ErrMessageTooLarge):
		return "too_large"
	case errors.Is(err, ErrUnsupportedCommand):
		return "unsupported_command"
	case errors.Is(err, ErrInvalidInput):
		return "invalid"
	case errors.Is(err, ErrStopped):
		return "stopped"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrConflict):
		return "conflict"
	}
	return "error"
}

func milliseconds(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// logAdmission writes the attempt's one record. callerWaiting is false for a
// send command that ran after its HTTP caller gave up: its admission still
// happened, but no client saw this answer.
func (s *Service) logAdmission(conversationID string, t *admissionTiming, err error, callerWaiting bool) {
	s.logger.Info("conversation message admission",
		slog.String("event", "message_admission"),
		slog.String("conversation_id", conversationID),
		slog.String("message_id", t.messageID),
		slog.String("kind", t.kind),
		slog.String("outcome", admissionOutcome(err)),
		slog.Bool("caller_waiting", callerWaiting),
		slog.Float64("load_queue_ms", milliseconds(t.loadQueue)),
		slog.Float64("load_ms", milliseconds(t.load)),
		slog.Float64("send_queue_ms", milliseconds(t.sendQueue)),
		slog.Float64("confirm_ms", milliseconds(t.confirm)),
		slog.Float64("key_lookup_ms", milliseconds(t.keyLookup)),
		slog.Float64("payload_insert_ms", milliseconds(t.payloadInsert)),
		slog.Float64("state_write_ms", milliseconds(t.stateWrite)),
		slog.Float64("publish_ms", milliseconds(t.publish)),
		slog.Float64("wake_ms", milliseconds(t.wake)),
		slog.Float64("total_ms", milliseconds(since(t.start))),
	)
}
