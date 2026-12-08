package terminal

import (
	"context"
	"time"
)

// RunCloseRecovery resumes accepted closes using their original identity and
// force intent. Definitively failed receipts are not selected for recovery.
func (s *Service) RunCloseRecovery(ctx context.Context) {
	s.recoverCloseOperations(ctx)
	ticker := time.NewTicker(closeRecoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.recoverCloseOperations(ctx)
		}
	}
}

func (s *Service) recoverCloseOperations(ctx context.Context) {
	repository, ok := s.repository.(PendingCloseRepository)
	if !ok {
		return
	}
	operations, err := repository.PendingTabCloses(ctx, CloseFilter{})
	if err != nil {
		s.logger.Warn("load pending tab closes", "error", err)
		return
	}
	for _, op := range operations {
		s.recoverTabClose(ctx, op)
	}
}

func (s *Service) recoverTabClose(ctx context.Context, op CloseOperation) {
	bounded, cancel := context.WithTimeout(ctx, closeRecoveryTimeout)
	defer cancel()
	request := closeRequest{ownerID: op.OwnerID, sessionID: op.SessionID, terminalID: op.TerminalID, key: op.Key, force: op.Force}
	if _, err := s.closeWorkspace(bounded, request); err != nil && ctx.Err() == nil {
		s.logPendingClose(op, err)
	}
}
