package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
)

var (
	ErrDeletionActivityPending = errors.New("conversation activity check is still pending")
	ErrAgentWorking            = errors.New("agent is working")
	ErrDecisionPending         = errors.New("decision is pending")
)

// DeletionActivity captures the conversation before the filesystem inspection.
// Stopping an idle process changes neither message numbers nor completed turns.
type DeletionActivity struct {
	AgentWorking, DecisionPending bool
	ConversationID                string
	MessageSeq                    uint64
	LastTurns                     [2]string
}

type DeletionGuard interface {
	DeletionActivity(context.Context, string, string) (DeletionActivity, error)
	PauseForDeletion(context.Context, string, string, string) error
	ConfirmDeletion(sessionID, operationID string)
	RestoreDeletion(sessionID, operationID string)
	ResumeAfterDeletion(sessionID, operationID string)
}

func (s *Service) SetDeletionGuard(guard DeletionGuard) { s.deletionGuard = guard }

type WorkspaceActivity struct {
	Execution, Terminal           string
	OpenExecutions, OpenTerminals []string
}

type activityStore interface {
	LatestWorkspaceActivity(context.Context, string, string) (WorkspaceActivity, error)
}

type deletionStamp struct {
	DeletionActivity
	WorkspaceActivity
}

func (s *Service) deletionStamp(ctx context.Context, record Record) (stamp deletionStamp, err error) {
	if s.deletionGuard != nil {
		stamp.DeletionActivity, err = s.deletionGuard.DeletionActivity(ctx, record.OwnerID, record.ID)
		if errors.Is(err, context.DeadlineExceeded) {
			return stamp, errors.Join(ErrDeletionActivityPending, err)
		}
		if err != nil {
			return stamp, err
		}
	}
	store, ok := s.repository.(activityStore)
	if !ok {
		return stamp, errors.New("workspace activity is unavailable")
	}
	stamp.WorkspaceActivity, err = store.LatestWorkspaceActivity(ctx, record.OwnerID, record.ID)
	return stamp, err
}

// Hash the complete lists before either persistence or presentation bounds them.
// Lengths delimit arbitrary path bytes, including non-UTF-8 names.
func (stamp deletionStamp) checkID(id string, report CloseReport) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %q %d %q", id, stamp.Execution, stamp.Terminal, stamp.ConversationID, stamp.MessageSeq, stamp.LastTurns)
	for _, list := range [][]string{stamp.OpenExecutions, stamp.OpenTerminals, report.ModifiedFiles, report.UntrackedFiles, report.IgnoredFiles, report.LocalCommits, report.Stashes} {
		names := slices.Clone(list)
		slices.Sort(names)
		fmt.Fprintf(h, "/%d", len(names))
		for _, name := range names {
			fmt.Fprintf(h, ":%d:%s", len(name), name)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (l Lifecycle) checkedOperation() string {
	if d := l.Delete; d != nil && d.CheckID != "" {
		return d.OperationID
	}
	if p := l.PendingDelete; p != nil && p.CheckID != "" {
		return p.OperationID
	}
	return ""
}

func (s *Service) restoreDeletion(record Record) {
	if op := record.Lifecycle.checkedOperation(); op != "" && s.deletionGuard != nil {
		s.deletionGuard.RestoreDeletion(record.ID, op)
	}
}

func (s *Service) resumeAfterDeletion(record Record) {
	if op := record.Lifecycle.checkedOperation(); op != "" && s.deletionGuard != nil {
		s.deletionGuard.ResumeAfterDeletion(record.ID, op)
	}
}

func (result *DeleteResult) refusal() CloseReport {
	var report CloseReport
	if result.Report != nil {
		report = *result.Report
	}
	report.ReasonCode = result.Reason
	return report
}
