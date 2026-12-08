package installation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	leaseTTL      = 30 * time.Second
	renewInterval = 10 * time.Second
)

var ErrAlreadyRunning = errors.New("another Pandbox instance is already managing this installation")

type Repository interface {
	InstallationID(context.Context) (string, error)
	AcquireManagerLock(context.Context, string, time.Duration) (LeaseGrant, bool, error)
	RenewManagerLock(context.Context, string, time.Duration) (LeaseGrant, bool, error)
	ReleaseManagerLock(context.Context, string) error
}

type LeaseGrant struct {
	Generation uint64
	Revision   uint64
	ValidFor   time.Duration
}

// Manager owns the exclusive right to mutate one Pandbox installation.
// Losing the MongoDB-backed lock cancels Context so Docker operations fail closed.
type Manager struct {
	installationID string
	holderID       string
	repository     Repository
	logger         *slog.Logger
	workCtx        context.Context
	cancelWork     context.CancelFunc
	mutationCtx    context.Context
	cancelMutation context.CancelFunc
	leaseGuard     *leaseContext
	leaseCtx       context.Context
	cancelLease    context.CancelFunc
	done           chan struct{}
	leaseTTL       time.Duration
	renewInterval  time.Duration
	generation     uint64

	mu  sync.Mutex
	err error
}

func Acquire(parent context.Context, repository Repository, logger *slog.Logger) (*Manager, error) {
	return acquireWithTiming(parent, repository, logger, leaseTTL, renewInterval)
}

func acquireWithTiming(parent context.Context, repository Repository, logger *slog.Logger, ttl, interval time.Duration) (*Manager, error) {
	if parent == nil || repository == nil || logger == nil {
		return nil, errors.New("installation context, repository, and logger are required")
	}
	if ttl <= 0 || interval <= 0 || interval >= ttl {
		return nil, errors.New("installation lease timing is invalid")
	}
	installationID, err := repository.InstallationID(parent)
	if err != nil {
		return nil, fmt.Errorf("load installation identity: %w", err)
	}
	holderID, err := randomID()
	if err != nil {
		return nil, fmt.Errorf("generate manager identity: %w", err)
	}
	acquireStarted := time.Now()
	grant, acquired, err := repository.AcquireManagerLock(parent, holderID, ttl)
	if err != nil {
		return nil, fmt.Errorf("acquire manager lock: %w", err)
	}
	if !acquired {
		return nil, ErrAlreadyRunning
	}
	guard := newLeaseContext(acquireStarted.Add(min(grant.ValidFor, ttl)), grant.Generation, grant.Revision)
	if err := guard.Err(); err != nil {
		guard.cancel()
		releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelRelease()
		if releaseErr := repository.ReleaseManagerLock(releaseCtx, holderID); releaseErr != nil {
			return nil, errors.Join(fmt.Errorf("manager lock expired before acquisition completed: %w", err), fmt.Errorf("release expired manager lock: %w", releaseErr))
		}
		return nil, fmt.Errorf("manager lock expired before acquisition completed: %w", err)
	}
	workCtx, cancelWork := context.WithCancel(parent)
	leaseCtx, cancelLease := context.WithCancel(context.Background())
	context.AfterFunc(guard, cancelWork)
	manager := &Manager{
		installationID: installationID,
		holderID:       holderID,
		repository:     repository,
		logger:         logger,
		workCtx:        workCtx,
		cancelWork:     cancelWork,
		mutationCtx:    guard,
		cancelMutation: guard.cancel,
		leaseGuard:     guard,
		leaseCtx:       leaseCtx,
		cancelLease:    cancelLease,
		done:           make(chan struct{}),
		leaseTTL:       ttl,
		renewInterval:  interval,
		generation:     grant.Generation,
	}
	go manager.renew()
	logger.Info("acquired Pandbox manager lock", "installation_id", installationID, "manager_id", holderID)
	return manager, nil
}

func (m *Manager) InstallationID() string { return m.installationID }
func (m *Manager) Generation() uint64     { return m.generation }

func (m *Manager) Authority() appRuntime.ManagerAuthority {
	generation, revision, notAfter := m.leaseGuard.authority()
	return appRuntime.ManagerAuthority{Generation: generation, Revision: revision, NotAfter: notAfter}
}

// Context stops normal request processing on process shutdown or lease loss.
func (m *Manager) Context() context.Context { return m.workCtx }

// MutationContext survives process shutdown while bounded cleanup is still
// running, but is canceled immediately if exclusive lock ownership is lost.
func (m *Manager) MutationContext() context.Context { return m.mutationCtx }

func (m *Manager) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.cancelWork()
	m.cancelMutation()
	m.cancelLease()
	<-m.done
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.repository.ReleaseManagerLock(ctx, m.holderID); err != nil {
		return fmt.Errorf("release manager lock: %w", err)
	}
	return nil
}

func (m *Manager) renew() {
	defer close(m.done)
	ticker := time.NewTicker(m.renewInterval)
	defer ticker.Stop()
	// expected mirrors the ticker schedule for diagnostics only: a delayed
	// goroutine reports its lag from the oldest tick it has not served yet.
	expected := time.Now().Add(m.renewInterval)
	for {
		select {
		case <-m.leaseCtx.Done():
			return
		case <-ticker.C:
			scheduled := expected
			for now := time.Now(); !expected.After(now); {
				expected = expected.Add(m.renewInterval)
			}
			if !m.renewAttempt(scheduled) {
				return
			}
		}
	}
}

func (m *Manager) renewOnce() bool { return m.renewAttempt(time.Time{}) }

// renewAttempt keeps the renewal decision unchanged and only adds records
// around it. The start is logged before the repository call so a hung attempt
// is visible; the completion separates a store or context error, a repository
// refusal and a successful response rejected by the local fencing check.
func (m *Manager) renewAttempt(scheduled time.Time) bool {
	renewStarted := time.Now()
	previous := m.leaseGuard.observe()
	m.logRenewStart(renewStarted, scheduled, previous)
	renewCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	grant, renewed, err := m.repository.RenewManagerLock(renewCtx, m.holderID, m.leaseTTL)
	completed := time.Now()
	grantedUntil := renewStarted.Add(min(grant.ValidFor, m.leaseTTL))
	accepted := err == nil && renewed && m.leaseGuard != nil && m.leaseGuard.extend(grantedUntil, grant.Generation, grant.Revision)
	m.logRenewCompletion(renewStarted, completed, scheduled, previous, grant, grantedUntil, renewed, accepted, err)
	if accepted {
		return true
	}
	if err == nil && renewed {
		err = context.DeadlineExceeded
	}
	if err == nil {
		err = errors.New("manager lock ownership was lost")
	}
	m.mu.Lock()
	m.err = fmt.Errorf("renew manager lock: %w", err)
	m.mu.Unlock()
	m.logger.Error("lost Pandbox manager lock; stopping", "installation_id", m.installationID, "manager_id", m.holderID, "error", err)
	m.cancelWork()
	m.cancelMutation()
	m.cancelLease()
	return false
}

// slowLeaseRenewal only raises the completion log level; it never changes the
// renewal decision or its timing.
const slowLeaseRenewal = time.Second

func (m *Manager) logRenewStart(started, scheduled time.Time, previous leaseObservation) {
	attrs := append([]slog.Attr{slog.String("event", "manager_lease_renew_started")}, m.renewAttrs(started, scheduled, previous)...)
	attrs = append(attrs, slog.Int64("remaining_ms", previous.validUntil.Sub(started).Milliseconds()))
	m.logger.LogAttrs(context.Background(), slog.LevelInfo, "Manager lease renewal started", attrs...)
}

// logRenewCompletion reports remaining_ms against completed_at: a negative
// value means the response arrived after the confirmed local validity ended.
func (m *Manager) logRenewCompletion(started, completed, scheduled time.Time, previous leaseObservation, grant LeaseGrant, grantedUntil time.Time, renewed, accepted bool, err error) {
	duration := completed.Sub(started)
	level, outcome := slog.LevelInfo, "renewed"
	var detail []slog.Attr
	switch {
	case err != nil:
		level, outcome = slog.LevelWarn, "store_error"
		detail = append(detail, slog.Any("error", err))
	case !renewed:
		level, outcome = slog.LevelWarn, "ownership_lost"
	case !accepted:
		level, outcome = slog.LevelWarn, "local_check_rejected"
		detail = append(detail, slog.String("rejection_reason", leaseRejection(m.leaseGuard == nil, previous, grant, grantedUntil, time.Now())))
	}
	if renewed {
		detail = append(detail, slog.Uint64("grant_generation", grant.Generation), slog.Uint64("grant_revision", grant.Revision), slog.Int64("grant_valid_for_ms", grant.ValidFor.Milliseconds()), slog.Time("granted_not_after", grantedUntil))
	}
	if level == slog.LevelInfo && duration >= slowLeaseRenewal {
		level = slog.LevelWarn
	}
	attrs := append([]slog.Attr{slog.String("event", "manager_lease_renew_completed"), slog.String("outcome", outcome)}, m.renewAttrs(started, scheduled, previous)...)
	attrs = append(attrs, slog.Time("completed_at", completed), slog.Int64("duration_ms", duration.Milliseconds()), slog.Int64("remaining_ms", previous.validUntil.Sub(completed).Milliseconds()), slog.Bool("renewed", renewed), slog.Bool("local_extension_accepted", accepted))
	m.logger.LogAttrs(context.Background(), level, "Manager lease renewal completed", append(attrs, detail...)...)
}

func (m *Manager) renewAttrs(started, scheduled time.Time, previous leaseObservation) []slog.Attr {
	attrs := []slog.Attr{slog.String("installation_id", m.installationID), slog.String("manager_id", m.holderID), slog.Time("started_at", started), slog.Time("previous_not_after", previous.validUntil), slog.Uint64("lease_generation", previous.authorityGeneration), slog.Uint64("lease_revision", previous.revision)}
	if !scheduled.IsZero() {
		attrs = append(attrs, slog.Time("scheduled_at", scheduled), slog.Int64("scheduling_delay_ms", started.Sub(scheduled).Milliseconds()))
	}
	return attrs
}

// leaseRejection names why extend refused a successful repository response.
// Authority mismatches are deterministic and come first; the clock checks use
// a reading taken after extend returned, so a boundary race reports the lease
// as closed instead of guessing.
func leaseRejection(guardMissing bool, previous leaseObservation, grant LeaseGrant, grantedUntil, checked time.Time) string {
	switch {
	case guardMissing:
		return "lease_guard_missing"
	case grant.Generation != previous.authorityGeneration:
		return "generation_mismatch"
	case grant.Revision <= previous.revision:
		return "revision_not_newer"
	case !checked.Before(previous.validUntil):
		return "local_lease_expired"
	case !previous.closed && !checked.Before(grantedUntil):
		return "grant_expired_on_arrival"
	}
	return "lease_closed"
}

type leaseObservation struct {
	validUntil          time.Time
	authorityGeneration uint64
	revision            uint64
	closed              bool
}

// observe reads the confirmed lease for diagnostics without the fencing side
// effect of Err or authority.
func (c *leaseContext) observe() leaseObservation {
	if c == nil {
		return leaseObservation{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return leaseObservation{validUntil: c.validUntil, authorityGeneration: c.authorityGeneration, revision: c.revision, closed: c.err != nil}
}

// leaseContext is a renewable local fencing context. Deadline deliberately
// reports false because the confirmed validity can be extended; Err still
// checks the monotonic deadline synchronously before a mutation begins.
type leaseContext struct {
	mu                  sync.Mutex
	done                chan struct{}
	err                 error
	validUntil          time.Time
	generation          uint64
	authorityGeneration uint64
	revision            uint64
	timer               *time.Timer
}

func newLeaseContext(validUntil time.Time, authorityGeneration, revision uint64) *leaseContext {
	ctx := &leaseContext{done: make(chan struct{}), validUntil: validUntil, authorityGeneration: authorityGeneration, revision: revision}
	ctx.scheduleLocked()
	return ctx
}

func (*leaseContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *leaseContext) Done() <-chan struct{}     { return c.done }
func (*leaseContext) Value(any) any               { return nil }

func (c *leaseContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil && !time.Now().Before(c.validUntil) {
		c.cancelLocked(context.DeadlineExceeded)
	}
	return c.err
}

func (c *leaseContext) extend(validUntil time.Time, authorityGeneration, revision uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil || !time.Now().Before(c.validUntil) || !time.Now().Before(validUntil) || authorityGeneration != c.authorityGeneration || revision <= c.revision {
		c.cancelLocked(context.DeadlineExceeded)
		return false
	}
	c.validUntil = validUntil
	c.revision = revision
	c.generation++
	if c.timer != nil {
		c.timer.Stop()
	}
	c.scheduleLocked()
	return true
}

func (c *leaseContext) authority() (uint64, uint64, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil && !time.Now().Before(c.validUntil) {
		c.cancelLocked(context.DeadlineExceeded)
	}
	return c.authorityGeneration, c.revision, c.validUntil
}

func (c *leaseContext) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelLocked(context.Canceled)
}

func (c *leaseContext) scheduleLocked() {
	generation := c.generation
	delay := time.Until(c.validUntil)
	if delay < 0 {
		delay = 0
	}
	c.timer = time.AfterFunc(delay, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.err == nil && c.generation == generation && !time.Now().Before(c.validUntil) {
			c.cancelLocked(context.DeadlineExceeded)
		}
	})
}

func (c *leaseContext) cancelLocked(err error) {
	if c.err != nil {
		return
	}
	c.err = err
	if c.timer != nil {
		c.timer.Stop()
	}
	close(c.done)
}

func randomID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}
