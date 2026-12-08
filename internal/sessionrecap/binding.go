package sessionrecap

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

var validThread = regexp.MustCompile(`^[a-fA-F0-9-]{32,40}$`)
var errStopBinding = errors.New("recap binding inspection finished")

func (w *Worker) latestAgentExecution(ctx context.Context, s session.Record) (*execution.Record, error) {
	var before time.Time
	var beforeID string
	for ctx.Err() == nil {
		records, err := w.Repository.ListSessionExecutions(ctx, s.OwnerID, s.ID, before, beforeID, 50)
		if err != nil {
			return nil, err
		}
		for _, r := range records {
			if r.Agent != nil {
				return &r, nil
			}
		}
		if len(records) < 50 {
			return nil, nil
		}
		last := records[len(records)-1]
		if last.CreatedAt.IsZero() || (last.CreatedAt.Equal(before) && last.ID == beforeID) {
			return nil, errors.New("execution pagination did not advance")
		}
		before, beforeID = last.CreatedAt, last.ID
	}
	return nil, ctx.Err()
}

// Bind to the actual annotated agent execution, never to
// whichever unrelated helper happens to have written the newest rollout file.
func (w *Worker) headlessThread(ctx context.Context, s session.Record) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, err := w.latestAgentExecution(ctx, s)
	if err != nil || r == nil {
		return "", "", err
	}
	if r.Agent != nil && s.AgentSelection != nil && (r.Agent.Kind != s.AgentSelection.Kind || (r.Agent.SelectionRevision > 0 && r.Agent.SelectionRevision != s.AgentSelectionRevision)) {
		return "", "", nil
	}
	if provider, ok := recapAgents[r.Agent.Kind]; ok && provider.prefix != "" {
		if !validThread.MatchString(r.Agent.ConversationID) {
			return "", "", nil
		}
		return r.ID, provider.prefix + r.Agent.ConversationID, nil
	}
	if s.Recap != nil && s.Recap.SourceExecutionID == r.ID {
		return r.ID, s.Recap.ThreadID, nil
	}
	if w.Executions == nil {
		return "", "", nil
	}
	thread, err := w.executionThread(ctx, s, *r)
	return r.ID, thread, err
}
