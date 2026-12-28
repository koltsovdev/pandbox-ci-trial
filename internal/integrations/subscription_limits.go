package integrations

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/execution"
)

const (
	limitRecordTimeout = 10 * time.Second
	limitRetryMin      = time.Second
	limitRetryMax      = time.Minute
)

// SubscriptionLimits is the stored last measurement of one owner's agent
// subscription. Account names the authorization it was measured with; a
// measurement of any other one is not shown.
type SubscriptionLimits struct {
	Account string                   `bson:"account"`
	Usage   agents.SubscriptionUsage `bson:",inline"`
}

// SubscriptionLimitStore keeps one record per owner and agent. A record that
// does not exist loads as the zero value.
type SubscriptionLimitStore interface {
	LoadSubscriptionLimits(ctx context.Context, ownerID, agentKind string) (SubscriptionLimits, error)
	SaveSubscriptionLimits(ctx context.Context, ownerID, agentKind string, limits SubscriptionLimits) error
	DeleteSubscriptionLimits(ctx context.Context, ownerID, agentKind string) error
}

type executionLookup interface {
	Lookup(ctx context.Context, ownerID, id string) (execution.Record, error)
}

// ConfigureSubscriptionLimits is called before the coordinator starts.
// Without it, usage is neither recorded nor shown.
func (s *Service) ConfigureSubscriptionLimits(store SubscriptionLimitStore, executions executionLookup) {
	s.limitStore, s.limitExecutions = store, executions
}

type limitReportKey struct{ owner, execution string }

// ReportSubscriptionLimits accepts what a live Claude process said about its
// subscription. It never blocks the conversation; the recorder stores it.
func (s *Service) ReportSubscriptionLimits(report conversation.SubscriptionReport) {
	if s.limitStore == nil || report.OwnerID == "" {
		return
	}
	s.queueLimits(limitReportKey{report.OwnerID, report.ExecutionID}, report.Windows)
}

func (s *Service) queueLimits(key limitReportKey, windows []agents.SubscriptionWindow) {
	s.mu.Lock()
	merged, changed := agents.MergeSubscriptionWindows(s.limitReports[key], windows, time.Now())
	if changed && !s.stopping {
		if s.limitReports == nil {
			s.limitReports = make(map[limitReportKey][]agents.SubscriptionWindow)
		}
		s.limitReports[key] = merged
	}
	s.mu.Unlock()
	if changed {
		select {
		case s.limitWake <- struct{}{}:
		default:
		}
	}
}

// runLimitRecorder is the only writer of Claude measurements. A report that
// could not be recorded stays queued: Claude does not repeat an unchanged one.
func (s *Service) runLimitRecorder() {
	defer s.wg.Done()
	delay := limitRetryMin
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.limitWake:
		}
		if s.recordLimits() {
			delay = limitRetryMin
			continue
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, limitRetryMax)
	}
}

func (s *Service) recordLimits() (done bool) {
	s.mu.Lock()
	pending := s.limitReports
	s.limitReports = nil
	s.mu.Unlock()
	done = true
	for key, windows := range pending {
		ctx, cancel := context.WithTimeout(s.ctx, limitRecordTimeout)
		err := s.recordLimitReport(ctx, key, windows)
		cancel()
		if s.ctx.Err() != nil {
			return true
		}
		if err != nil {
			done = false
			s.limitsObservation(key.owner, agents.Claude, "record", err)
			s.queueLimits(key, windows)
		}
	}
	return done
}

func (s *Service) recordLimitReport(ctx context.Context, key limitReportKey, windows []agents.SubscriptionWindow) error {
	connection, _, err := s.loadClaude(ctx, key.owner)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	account := connection.limitsAccount()
	if account == "" {
		return nil
	}
	if connection.TokenPublishedAt != nil {
		// A process keeps the token it started with, whatever turn it is on.
		process, err := s.limitExecutions.Lookup(ctx, key.owner, key.execution)
		if errors.Is(err, execution.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if process.StartedAt == nil || !process.StartedAt.After(*connection.TokenPublishedAt) {
			return nil
		}
	}
	stored, err := s.limitStore.LoadSubscriptionLimits(ctx, key.owner, agents.Claude)
	if err != nil {
		return err
	}
	if stored.Account != account {
		stored = SubscriptionLimits{Account: account}
	}
	merged, changed := agents.MergeSubscriptionWindows(stored.Usage.Windows, windows, time.Now())
	if !changed {
		return nil
	}
	stored.Usage.Windows = merged
	for _, window := range merged {
		if window.MeasuredAt.After(stored.Usage.MeasuredAt) {
			stored.Usage.MeasuredAt = window.MeasuredAt
		}
	}
	return s.saveLimits(ctx, key.owner, agents.Claude, stored)
}

func (s *Service) saveLimits(ctx context.Context, owner, kind string, limits SubscriptionLimits) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	if err := s.limitStore.SaveSubscriptionLimits(ctx, owner, kind, limits); err != nil {
		return err
	}
	s.notifyWorkspace(owner)
	return nil
}

// limitsAccount names the token processes start with; empty is none. Until a
// new token is delivered, a process can still start with the previous one.
func (c claudeConnection) limitsAccount() string {
	if c.Token == "" || c.PublishedRevision < c.tokenRevision() {
		return ""
	}
	return strconv.FormatInt(c.tokenRevision(), 10)
}

func (m codexConnectionMetadata) limitsAccount() string {
	if m.Phase != connectionActive && m.Phase != connectionRecovering {
		return ""
	}
	return m.Generation
}

// shownLimits is display data: a failure to read it is logged and shown as
// no data, and never affects the connection's status.
func (s *Service) shownLimits(ctx context.Context, owner, kind, account string) *agents.SubscriptionUsage {
	if s.limitStore == nil || account == "" {
		return nil
	}
	stored, err := s.limitStore.LoadSubscriptionLimits(ctx, owner, kind)
	if err != nil {
		s.limitsObservation(owner, kind, "read", err)
		return nil
	}
	if stored.Account != account {
		return nil
	}
	usage := stored.Usage
	usage.Windows = agents.CurrentSubscriptionWindows(usage.Windows, time.Now())
	if len(usage.Windows) == 0 {
		if len(stored.Usage.Windows) > 0 {
			return nil // everything measured has reset since
		}
		usage.Windows = []agents.SubscriptionWindow{}
	}
	return &usage
}

// forgetLimits removes the measurement of an account that is gone. One left
// behind by a failure is never shown, since it names that account.
func (s *Service) forgetLimits(ctx context.Context, owner, kind string) {
	if s.limitStore == nil {
		return
	}
	if err := s.limitStore.DeleteSubscriptionLimits(ctx, owner, kind); err != nil {
		s.limitsObservation(owner, kind, "delete", err)
	}
}

func (s *Service) limitsObservation(owner, kind, stage string, err error) {
	s.observation(s.ctx, "Subscription limits diagnostic", owner+":limits:"+kind, "subscription_limits", stage, []slog.Attr{
		slog.String("owner_id", diagnostics.ID(owner)), slog.String("agent_kind", kind), slog.String("stage", stage)}, err)
}
