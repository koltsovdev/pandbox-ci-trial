package sessionrecap

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type recapInspection struct {
	bind, read time.Duration
	fields     []any
}

const (
	recapNoBinding = "no_binding"
	recapNoHistory = "no_history"
)

func (w *Worker) scanSession(ctx context.Context, s session.Record) error {
	started := time.Now()
	bindings, err := w.resolveSources(ctx, s)
	inspection := recapInspection{bind: time.Since(started)}
	if err != nil {
		w.logInspectionFailure(ctx, s, inspection, "bind", "binding_failed")
		return err
	}
	if len(bindings.threads) == 0 {
		w.logInspectionFailure(ctx, s, inspection, "bind", recapNoBinding)
		return nil
	}
	w.attempts.Delete(recapAttemptKey{sessionID: s.ID, inspectionOutcome: recapNoBinding})
	history := historyReadReport{participants: make(map[string]historyInspection), providers: make(map[string]providerRead)}
	started = time.Now()
	sources, err := w.readSources(ctx, s, bindings, &history)
	inspection.read = time.Since(started)
	inspection.fields = history.fields(bindings.conversation)
	if err != nil {
		outcome := "history_read_failed"
		if errors.Is(err, errHistoryReadTimeout) {
			outcome = "read_timeout"
		}
		w.logInspectionFailure(ctx, s, inspection, "read", outcome)
		return err
	}
	if len(sources) == 0 {
		w.logInspectionFailure(ctx, s, inspection, "read", history.emptyOutcome())
		return nil
	}
	w.attempts.Delete(recapAttemptKey{sessionID: s.ID, inspectionOutcome: recapNoHistory})
	for _, source := range sources {
		if err := w.refreshSource(ctx, s, bindings, source, inspection); err != nil {
			return err
		}
	}
	return nil
}

type recapAttemptKey struct {
	sessionID string
	threadID  string
	// Diagnostic limits are independent of the generation cadence.
	inspectionOutcome string
}

func (w *Worker) allowAttempt(key recapAttemptKey, now time.Time) bool {
	if last, ok := w.attempts.Load(key); ok && now.Sub(last.(time.Time)) < time.Minute {
		return false
	}
	w.attempts.Store(key, now)
	return true
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) logInspectionFailure(ctx context.Context, s session.Record, inspection recapInspection, stage, outcome string) {
	if ctx.Err() != nil {
		return
	}
	key := recapAttemptKey{sessionID: s.ID, inspectionOutcome: outcome}
	switch outcome {
	case recapNoBinding, recapNoHistory:
		// An idle sandbox may stay in this state for days. Log the first
		// miss and rearm only when we actually observe the missing source.
		if _, logged := w.attempts.LoadOrStore(key, time.Time{}); logged {
			return
		}
	default:
		if !w.allowAttempt(key, w.now()) {
			return
		}
	}
	attempt := w.attemptLogger(s)
	if stage == "bind" {
		logRecapStage(ctx, attempt, stage, outcome, inspection.bind)
		return
	}
	logRecapStage(ctx, attempt, "bind", "bound", inspection.bind)
	logRecapStage(ctx, attempt.With(inspection.fields...), stage, outcome, inspection.read)
}

func checkpoint(previous *recap.Record, source recap.Source, value, executionID string, now time.Time, idle bool) *recap.Record {
	result := &recap.Record{SourceExecutionID: executionID, Summary: recap.Normalize(value), UpdatedAt: now, ThreadID: source.ThreadID, CadenceBucket: (source.Completed - 1) / 3}
	result.Cadence = recap.CountCompleted(previous, source)
	if result.Cadence != nil {
		result.CadenceBucket = (result.Cadence.Count - 1) / 3
	}
	if previous != nil && previous.ThreadID == source.ThreadID {
		result.IdleEvent = previous.IdleEvent
	}
	if idle {
		result.IdleEvent = source.Revision
	}
	return result
}

func (w *Worker) refreshSource(ctx context.Context, s session.Record, bindings sourceBindings, source recap.Source, inspection recapInspection) error {
	started := time.Now()
	targets, err := w.advanceCadence(ctx, s, bindings, source)
	if err != nil {
		attempt := w.logSourceInspection(ctx, s, source, inspection)
		logRecapStage(ctx, attempt, "publish", "cadence_checkpoint_failed", time.Since(started))
		return err
	}
	now := w.now()
	previous, due, idle := planRefresh(targets, source, now)
	if !due || !w.allowAttempt(recapAttemptKey{sessionID: s.ID, threadID: source.ThreadID}, now) {
		return nil
	}
	if repository, ok := w.Repository.(interface {
		BeginRecapGeneration(context.Context, session.Record, []*terminal.Record) (context.Context, func(), error)
	}); ok {
		tabs := make([]*terminal.Record, 0, len(targets))
		for _, target := range targets {
			tabs = append(tabs, target.tab)
		}
		started := time.Now()
		generation, finish, err := repository.BeginRecapGeneration(ctx, s, tabs)
		if err != nil {
			if ctx.Err() == nil {
				elapsed := time.Since(started)
				attempt := w.logSourceInspection(ctx, s, source, inspection)
				logRecapStage(ctx, attempt, "generate", "generation_guard_failed", elapsed)
			}
			return err
		}
		if generation == nil {
			return nil
		}
		defer finish()
		ctx = generation
	}
	attempt := w.logSourceInspection(ctx, s, source, inspection)
	started = time.Now()
	generation, err := w.generate(ctx, s, source, previous)
	_, provider := recapAgentForThread(source.ThreadID)
	generateLog := attempt.With("model", provider.model).With(generation.Usage.fields()...)
	if err != nil || recap.Normalize(generation.Summary) == "" {
		logRecapStage(ctx, generateLog, "generate", "generation_unavailable", time.Since(started))
		return nil
	}
	logRecapStage(ctx, generateLog, "generate", "generated", time.Since(started))
	started = time.Now()
	unchanged, checkErr := w.sourceUnchanged(ctx, s, bindings, source)
	if checkErr != nil {
		logRecapStage(ctx, attempt, "publish", "source_check_failed", time.Since(started))
		return nil
	}
	if !unchanged {
		logRecapStage(ctx, attempt, "publish", "source_changed", time.Since(started))
		return nil
	}
	refresh := recapRefresh{session: s, executionID: bindings.executionID, conversation: bindings.conversation, targets: targets, source: source, observedAt: now, idle: idle}
	saved, rejected, err := w.saveTargets(ctx, refresh, generation.Summary)
	outcome := "saved"
	switch {
	case err != nil:
		outcome = "save_failed"
	case saved == 0:
		outcome = "stale_rejected"
	case rejected != 0:
		outcome = "partially_saved"
	}
	logRecapStage(ctx, attempt.With("saved_targets", saved, "rejected_targets", rejected), "publish", outcome, time.Since(started))
	return err
}

func (w *Worker) logSourceInspection(ctx context.Context, s session.Record, source recap.Source, inspection recapInspection) *slog.Logger {
	provider, _ := recapAgentForThread(source.ThreadID)
	attempt := w.attemptLogger(s).With("agent_kind", provider)
	logRecapStage(ctx, attempt, "bind", "bound", inspection.bind)
	logRecapStage(ctx, attempt.With(inspection.fields...), "read", "history_read", inspection.read)
	return attempt
}

func (w *Worker) attemptLogger(s session.Record) *slog.Logger {
	logger := w.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return logger.With("event", "session_recap_refresh", "session_id", s.ID, "recap_attempt_id", rand.Text())
}

func logRecapStage(ctx context.Context, logger *slog.Logger, stage, outcome string, elapsed time.Duration) {
	logger.InfoContext(ctx, "Session recap", "stage", stage, "outcome", outcome, "duration_ms", elapsed.Milliseconds())
}
