// Package sessionrecap owns V1 catch-up generation independently of API clients
// and terminal viewers. The existing managed runtime owns every model process.
package sessionrecap

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type Repository interface {
	ListSessionExecutions(context.Context, string, string, time.Time, string, int) ([]execution.Record, error)
	ListSessions(context.Context, string) ([]session.Record, error)
	ListTerminals(context.Context, string) ([]terminal.Record, error)
	SaveSessionRecap(context.Context, session.Record, *terminal.Record, *recap.Record) (bool, error)
	AdvanceRecapCadence(context.Context, session.Record, *terminal.Record, *recap.ConversationSource, *recap.Record, recap.Cadence) (bool, error)
}

type Worker struct {
	Executions interface {
		Stream(context.Context, string, string, uint64, func(execution.StreamFrame) error) error
	}
	readHistory     func(context.Context, session.Record, []string) ([]recap.Source, error)
	generateSummary func(context.Context, session.Record, recap.Source, *recap.Record) (string, error)
	Repository      Repository
	Runtime         appRuntime.AgentRuntime
	Logger          *slog.Logger
	Changed         func(string)
	Now             func() time.Time
	// Run serializes scans; each sandbox has at most one in-flight generator.
	attempts sync.Map
}

func (w *Worker) Run(ctx context.Context, ownerID string) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.Scan(ctx, ownerID)
		}
	}
}
func (w *Worker) Scan(ctx context.Context, ownerID string) {
	sessions, err := w.Repository.ListSessions(ctx, ownerID)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	live := map[string]bool{}
	for _, sandbox := range sessions {
		live[sandbox.ID] = true
		if !sandbox.IsReadyForWork() || !sandbox.RuntimeReachable || sandbox.TaskDescription != "" ||
			sandbox.IsHeadless() && !recap.Enabled(sandbox.RecapEnabled) {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(s session.Record) {
			defer wg.Done()
			defer func() { <-slots }()
			_ = w.scanSession(ctx, s)
		}(sandbox)
	}
	wg.Wait()
	w.attempts.Range(func(key, value any) bool {
		if !live[key.(recapAttemptKey).sessionID] {
			w.attempts.Delete(key)
		}
		return true
	})
}
