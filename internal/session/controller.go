package session

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"k8s.io/client-go/util/workqueue"
)

type ControllerConfig struct {
	Workers    int
	QueueItems int
	ScanPage   int
	ScanEvery  time.Duration
}

// LifecycleObservation is metadata-only. User input, commands, credentials,
// repository URLs and output are intentionally absent from this contract.
type LifecycleObservation struct {
	Attempt, MaxAttempts                                  int
	NextAttemptAt                                         *time.Time
	Action, SessionID, OperationID, Step, Reason, Outcome string
	Queued, Processing                                    int64
	PhaseDurationMillis                                   int64
	NotificationsDropped                                  uint64
	Service                                               *ServiceObservation
}

type LifecycleObserver interface {
	ObserveLifecycle(LifecycleObservation)
}

// ResourceRecovery is implemented by the terminal/execution coordinator. It
// confirms that durable public resources for one exact runtime incarnation
// have been recovered before the controller reopens mutation admission.
type ResourceRecovery interface {
	EnsureRecovered(context.Context, Record, int64) error
}

func DefaultControllerConfig() ControllerConfig {
	return ControllerConfig{Workers: 4, QueueItems: 256, ScanPage: 128, ScanEvery: time.Second}
}

type Controller struct {
	apiRelay             *sessionAPIRelay
	ctx                  context.Context
	cancel               context.CancelFunc
	generation           int64
	probeScope           EnvironmentProbeScope
	repository           LifecycleRepository
	runtime              appRuntime.ProvisioningRuntime
	sandbox              appRuntime.SandboxRuntime
	provisioner          Provisioner
	actions              *Service
	images               ImageResolver
	logger               *slog.Logger
	operationDiagnostics diagnostics.Window
	now                  func() time.Time
	jitter               func(time.Duration, string, int) time.Duration
	config               ControllerConfig
	queue                workqueue.TypedInterface[string]
	notify               chan string
	startupInventory     chan []string
	queueSpace           chan struct{}
	done                 chan struct{}
	wg                   sync.WaitGroup
	started              atomic.Bool
	dropped              atomic.Uint64
	scanAfter            LifecycleCursor // pump-owned keyset cursor; never read by workers
	observerMu           sync.RWMutex
	observer             LifecycleObserver
	recoveryMu           sync.RWMutex
	recovery             ResourceRecovery
	outputGrants         OutputGrantRecovery
	prepareDeletion      func(context.Context, string, string) error
	changeMu             sync.RWMutex
	onChange             func(string)
	processing           atomic.Int64
	driveMu              sync.Mutex // serializes the synchronous bootstrap/test driver
	dispatchProofMu      sync.Mutex
	dispatchProofs       map[string]ProvisioningNoDispatchProof
}

func (c *Controller) SetFacade(service *Service) { c.actions = service }

// SetDeletionPreparation installs the conversation stop hook before Start.
func (c *Controller) SetDeletionPreparation(prepare func(context.Context, string, string) error) {
	c.prepareDeletion = prepare
}

// SetEnvironmentProbeScope is configured before Start, including before the
// initial scan can dispatch an abandoned probe's provisioning cursor.
func (c *Controller) SetEnvironmentProbeScope(scope EnvironmentProbeScope) { c.probeScope = scope }

func (c *Controller) SetObserver(observer LifecycleObserver) {
	c.observerMu.Lock()
	c.observer = observer
	c.observerMu.Unlock()
}

func (c *Controller) SetResourceRecovery(recovery ResourceRecovery) {
	c.recoveryMu.Lock()
	c.recovery = recovery
	c.recoveryMu.Unlock()
}

// SetChangeNotifier installs the projection invalidation boundary. The
// lifecycle controller remains the only owner of durable state; the notifier
// merely asks read models to reload after a confirmed commit.
func (c *Controller) SetChangeNotifier(notify func(string)) {
	c.changeMu.Lock()
	c.onChange = notify
	c.changeMu.Unlock()
}

func (c *Controller) notifyChange(ownerID string) {
	c.changeMu.RLock()
	notify := c.onChange
	c.changeMu.RUnlock()
	if notify != nil && ownerID != "" {
		notify(ownerID)
	}
}

func (c *Controller) recoverResources(ctx context.Context, record Record) error {
	c.recoveryMu.RLock()
	recovery := c.recovery
	c.recoveryMu.RUnlock()
	if recovery == nil {
		return nil
	}
	return recovery.EnsureRecovered(ctx, record, c.generation)
}

func NewController(parent context.Context, generation int64, repository LifecycleRepository, runtime appRuntime.ProvisioningRuntime, sandbox appRuntime.SandboxRuntime, provisioner Provisioner, images ImageResolver, config ControllerConfig, logger *slog.Logger) (*Controller, error) {
	if parent == nil || repository == nil || runtime == nil || sandbox == nil || provisioner == nil || images == nil || logger == nil {
		return nil, errors.New("lifecycle controller dependencies are required")
	}
	if generation < 1 || config.Workers < 1 || config.Workers > 32 || config.QueueItems < 16 || config.QueueItems > 4096 || config.ScanPage < 1 || config.ScanPage > 128 || config.ScanEvery <= 0 {
		return nil, errors.New("lifecycle controller configuration is invalid")
	}
	ctx, cancel := context.WithCancel(parent)
	return &Controller{
		ctx: ctx, cancel: cancel, generation: generation,
		repository: repository, runtime: runtime, sandbox: sandbox, provisioner: provisioner, images: images,
		logger: logger, now: time.Now, jitter: boundedJitter, config: config,
		queue:            workqueue.NewTyped[string](),
		notify:           make(chan string, config.QueueItems),
		startupInventory: make(chan []string, 1),
		queueSpace:       make(chan struct{}, 1),
		done:             make(chan struct{}),
		dispatchProofs:   map[string]ProvisioningNoDispatchProof{},
	}, nil
}

func (c *Controller) Start() {
	if !c.started.CompareAndSwap(false, true) {
		return
	}
	c.wg.Add(1)
	go c.pump()
	for range c.config.Workers {
		c.wg.Add(1)
		go c.worker()
	}
	go func() { c.wg.Wait(); close(c.done) }()
}

func (c *Controller) Close() error {
	if !c.started.Load() {
		c.cancel()
		c.queue.ShutDown()
		c.closeAPIRelays()
		return nil
	}
	c.cancel()
	c.queue.ShutDown()
	<-c.done
	c.closeAPIRelays()
	return nil
}

func (c *Controller) Notify(id string) {
	if id == "" {
		return
	}
	select {
	case c.notify <- id:
	default:
		c.dropped.Add(1)
		c.audit(LifecycleObservation{Action: "lifecycle_notification_dropped", SessionID: id, Reason: "notification_buffer_full", Outcome: "dropped"})
	}
}

func (c *Controller) DroppedNotifications() uint64 { return c.dropped.Load() }

// DriveAccepted executes the same state machine without worker goroutines. It
// is used by deterministic component tests and bootstrap tools only.
func (c *Controller) DriveAccepted(ctx context.Context, id string) (Record, error) {
	c.driveMu.Lock()
	defer c.driveMu.Unlock()
	for range 128 {
		if err := c.advance(id); err != nil {
			record, loadErr := c.repository.SessionByID(ctx, id)
			if loadErr == nil && record.Lifecycle.NextAttemptAt != nil {
				return record, nil
			}
			return Record{}, errors.Join(err, loadErr)
		}
		record, err := c.repository.SessionByID(ctx, id)
		if err != nil {
			return Record{}, err
		}
		activeDelete := record.Lifecycle.PendingDelete != nil || record.Lifecycle.Delete != nil
		if (!activeDelete && record.Status != StateProvisioning) || record.Lifecycle.NextAttemptAt == nil || record.Lifecycle.NextAttemptAt.After(c.now().UTC()) {
			return record, nil
		}
	}
	return Record{}, errors.New("session lifecycle did not converge")
}

func (c *Controller) Wait(ctx context.Context, id string, done func(Record) bool) (Record, bool, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var last Record
	for {
		select {
		case <-ctx.Done():
			return last, false, nil
		default:
		}
		record, err := c.repository.SessionByID(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return last, false, nil
			}
			return Record{}, false, err
		}
		last = record
		if done(record) {
			return record, true, nil
		}
		select {
		case <-ctx.Done():
			return record, false, nil
		case <-ticker.C:
		}
	}
}

func (c *Controller) worker() {
	defer c.wg.Done()
	for {
		id, shutdown := c.queue.Get()
		if shutdown {
			return
		}
		select {
		case c.queueSpace <- struct{}{}:
		default:
		}
		func() {
			defer c.queue.Done(id)
			c.processing.Add(1)
			defer c.processing.Add(-1)
			_ = c.advance(id) // advance owns bounded structured failure logging.
		}()
	}
}

func (c *Controller) advance(id string) (failure error) {
	started := time.Now()
	record := Record{ID: id}
	step, op := "lifecycle_load", ""
	defer func() {
		failure = operationFailure(step, started, failure)
		if failure != nil {
			(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: op, Step: step, Started: started, Err: failure, Retry: false})
		}
	}()
	if err := c.ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	loaded, err := c.repository.SessionByID(ctx, id)
	record = loaded
	record.ID = id
	cancel()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	// Reopening may have committed even if its acknowledgement was lost.
	if l := record.Lifecycle; l.Delete == nil && l.PendingDelete == nil && l.LastDeleteResult != nil && c.actions != nil && c.actions.deletionGuard != nil {
		c.actions.deletionGuard.ResumeAfterDeletion(id, l.LastDeleteResult.OperationID)
	}
	if c.probeScope.orphaned(record) && !probeDeletionAccepted(record) {
		step = "delete_accept"
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		defer cancel()
		return c.actions.acceptEnvironmentProbeDeletion(ctx, record)
	}
	c.stopUnavailableAPIRelay(record)
	now := c.now().UTC()
	if record.Lifecycle.NextAttemptAt != nil && record.Lifecycle.NextAttemptAt.After(now) && record.Lifecycle.PendingDelete == nil {
		return nil
	}
	if record.Lifecycle.OwnerGeneration != c.generation {
		step = "lifecycle_claim"
		ctx, cancel = context.WithTimeout(c.ctx, 5*time.Second)
		claimed, outcome, claimErr := c.repository.ClaimSessionLifecycle(ctx, id, record.Lifecycle.Revision, c.generation, now)
		cancel()
		if claimErr != nil {
			return claimErr
		}
		if outcome != LifecycleApplied {
			c.audit(LifecycleObservation{Action: "lifecycle_cas_conflict", SessionID: id, Outcome: "conflict"})
			return nil
		}
		record = claimed
		c.audit(LifecycleObservation{Action: "lifecycle_resumed", SessionID: id, OperationID: record.Lifecycle.Provision.OperationID, Step: string(record.Lifecycle.Provision.Step), Outcome: "claimed"})
	}
	c.ensureAPIRelay(record)
	step, op = string(record.Lifecycle.Provision.Step), record.Lifecycle.Provision.OperationID
	if record.Status == StateReady || record.Status == StateFailed {
		step = string(StepObserveReady)
	}
	if record.Lifecycle.PendingDelete != nil {
		step, op = "delete_accept", record.Lifecycle.PendingDelete.OperationID
	}
	if record.Lifecycle.Delete != nil {
		step, op = string(record.Lifecycle.Delete.Step), record.Lifecycle.Delete.OperationID
	}
	if proven, proofErr := c.resolvePendingNoDispatchProof(record.ID); proofErr != nil {
		return proofErr
	} else if proven {
		return nil
	}
	// User deletion wins over retention; the provisioning cleanup cursor is not
	// a user decision and must first undergo incompatibility reconciliation.
	if record.Lifecycle.PendingDelete != nil || (record.Lifecycle.Delete != nil && record.Lifecycle.Delete.OperationID != record.Lifecycle.Provision.OperationID) {
		return c.advanceDelete(record)
	}
	if record.Status == StateIncompatible {
		return c.advanceIncompatibility(record)
	}
	if c.recoveryInterrupted(record) {
		return c.stopInterruptedRecovery(record)
	}
	if record.Status == StateFailed && record.Lifecycle.Recovery != nil {
		if handled, e := c.advanceRecovery(record); handled {
			return e
		}
	}
	if record.failedProvisioningSettled() {
		return nil
	}
	failedCleanup := record.failedProvisioningCleanup()
	d := record.Lifecycle.Delete
	// An accepted close supersedes retention. A confirmed removal no longer
	// needs an incompatibility check, including when resuming an older cursor.
	checkIncompatibility := !failedCleanup || d == nil || (d.Step != StepConfirmDeleted && d.RequestedAt.IsZero())
	if record.ContainerID != "" && record.Status == StateFailed && checkIncompatibility {
		if handled, e := c.detectIncompatibility(record); handled || e != nil {
			return e
		}
	}
	if failedCleanup {
		return c.cleanupFailed(record)
	}
	if record.Lifecycle.PendingDelete != nil || record.Lifecycle.Delete != nil {
		return c.advanceDelete(record)
	}
	if record.Status == StateDeleted {
		return c.observeDeletionTombstone(record)
	}
	if record.Status == StateProvisioning {
		return c.advanceProvision(record)
	}
	return c.observe(record)
}

func (c *Controller) commit(record Record, operationID string, patch LifecyclePatch) (Record, bool, error) {
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	// Record the first work-ready fact in the same fenced lifecycle commit.
	// Infra readiness and early context publication cannot count as success.
	prospective := record
	prospective.Lifecycle = patch.Lifecycle
	if patch.Status != nil {
		prospective.Status = *patch.Status
	}
	if patch.RuntimeReachable != nil {
		prospective.RuntimeReachable = *patch.RuntimeReachable
	}
	if record.FirstWorkReadyAt == nil && prospective.Lifecycle.ProjectPreparation != nil && prospective.IsReadyForWork() {
		now := c.now().UTC()
		patch.FirstWorkReadyAt = &now
	}
	// Progress belongs to a confirmed transition, never to a heartbeat/retry write.
	if patch.Lifecycle.Provision.Step != record.Lifecycle.Provision.Step {
		patch.Lifecycle.Provision.StepStartedAt = c.now().UTC()
		if patch.Lifecycle.Provision.Step != StepFailed {
			patch.Lifecycle.Provision.LastProgressAt = c.now().UTC()
			patch.Lifecycle.Provision.DispatchAttempts = 0
			patch.Lifecycle.Retry = RetryState{}
		}
	}
	updated, outcome, err := c.repository.CommitSessionLifecycle(ctx, record.ID, record.Lifecycle.Revision, c.generation, operationID, patch, c.now().UTC())
	if err == nil && outcome == LifecycleApplied {
		c.notifyChange(updated.OwnerID)
		beforeStep := record.Lifecycle.Provision.Step
		step := patch.Lifecycle.Provision.Step
		if record.Lifecycle.Delete != nil {
			beforeStep = record.Lifecycle.Delete.Step
		}
		if patch.Lifecycle.Delete != nil {
			step = patch.Lifecycle.Delete.Step
		}
		statusChanged := patch.Status != nil && *patch.Status != record.Status
		if step != beforeStep || statusChanged {
			duration := int64(0)
			if !record.UpdatedAt.IsZero() {
				duration = c.now().UTC().Sub(record.UpdatedAt).Milliseconds()
			}
			if duration < 0 {
				duration = 0
			}
			c.audit(LifecycleObservation{Action: "lifecycle_step_confirmed", SessionID: record.ID, OperationID: operationID, Step: string(step), Outcome: "confirmed", PhaseDurationMillis: duration})
		}
	} else if err == nil && outcome == LifecycleConflict {
		c.audit(LifecycleObservation{Action: "lifecycle_cas_conflict", SessionID: record.ID, OperationID: operationID, Outcome: "conflict"})
	}
	return updated, outcome == LifecycleApplied, err
}

func (c *Controller) retry(record Record, operationID string, step LifecycleStep, cause error) error {
	lifecycle := record.Lifecycle.Clone()
	if lifecycle.Retry.Step != step {
		lifecycle.Retry = RetryState{Step: step}
	}
	lifecycle.Retry.Attempts++
	now := c.now().UTC()
	lifecycle.Retry.LastErrorAt = &now
	lifecycle.Retry.Reason = appRuntime.ProvisioningReason(cause)
	if record.Lifecycle.Delete != nil {
		var origin *diagnostics.OperationError
		if errors.As(cause, &origin) {
			lifecycle.Retry.Reason = diagnostics.ID(origin.Reason)
		}
	}
	if lifecycle.Retry.Reason == "permission_denied" {
		if readiness, ok := c.runtime.(appRuntime.CapabilityReadiness); ok {
			readiness.InvalidateCapabilities(lifecycle.Retry.Reason)
		}
	}
	provisioning := record.Status == StateProvisioning && record.Lifecycle.Delete == nil && record.Lifecycle.PendingDelete == nil
	if provisioning && (appRuntime.PermanentProvisioningError(cause) || lifecycle.Provision.DispatchAttempts >= 3 || lifecycle.Retry.Attempts >= 3) {
		record.Lifecycle = lifecycle
		(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: operationID, Step: string(step), Started: time.Now(), Err: operationFailure(string(step), time.Now(), cause), Retry: false})
		return c.fail(record, operationID, "Docker provisioning failed: "+lifecycle.Retry.Reason)
	}
	delay := c.jitter(retryDelay(lifecycle.Retry.Attempts), record.ID+":"+string(step), lifecycle.Retry.Attempts)
	var fault *appRuntime.ProvisioningFault
	if errors.As(cause, &fault) && fault.RetryAfter > delay {
		delay = fault.RetryAfter
	}
	next := now.Add(delay)
	if provisioning && next.After(lifecycle.Provision.Deadline) {
		next = lifecycle.Provision.Deadline
	}
	// An optional service never waits into the time kept for the workspace.
	if cutoff := serviceStartDeadline(lifecycle.Provision); provisioning && serviceStartStep(step) && next.After(cutoff) {
		next = cutoff
	}
	if record.Status == StateIncompatible && (appRuntime.PermanentProvisioningError(cause) || lifecycle.Retry.Attempts >= 3) {
		next = now.Add(time.Minute)
	}
	if !provisioning && (step == StepDeleteResources || step == StepConfirmDeleted) {
		lifecycle.Provision.CleanupBlockedReason = lifecycle.Retry.Reason
		// Cleanup is a durable obligation, not a new provisioning attempt.
		if appRuntime.PermanentProvisioningError(cause) || lifecycle.Retry.Attempts >= 3 {
			next = now.Add(time.Minute)
		}
	}
	return c.scheduleRetry(record, operationID, step, cause, lifecycle, next)
}

func (c *Controller) scheduleRetry(record Record, operationID string, step LifecycleStep, cause error, lifecycle Lifecycle, next time.Time) error {
	lifecycle.NextAttemptAt = &next
	_, _, err := c.commit(record, operationID, LifecyclePatch{Lifecycle: lifecycle})
	c.audit(LifecycleObservation{Action: "lifecycle_retry_scheduled", SessionID: record.ID, OperationID: operationID, Step: string(step), Reason: lifecycle.Retry.Reason, Outcome: "retry", Attempt: lifecycle.Retry.Attempts, NextAttemptAt: &next})
	cause = operationFailure(string(step), time.Now(), cause)
	var origin *diagnostics.OperationError
	if errors.As(cause, &origin) {
		cause = diagnostics.At(origin.Operation, origin.Reason, time.Now().Add(-origin.Duration), cause, append(append([]slog.Attr{}, origin.Attrs...), slog.Bool("retry_scheduled", err == nil), slog.Int("attempt", lifecycle.Retry.Attempts), slog.Time("next_attempt_at", next))...)
	}
	return errors.Join(cause, err)
}

const (
	gitLabRateLimitWaitMessage    = "Waiting for GitLab rate limit to reset."
	GitLabRateLimitFailureMessage = "GitLab's rate limit could not reset within the sandbox preparation deadline."
)

// GitLab's repository lookup is read-only. Release its dispatch attempt and
// leave the ordinary transient retry budget available for other failures.
func (c *Controller) waitForGitLab(record Record, fault *appRuntime.ProvisioningFault) error {
	lifecycle := record.Lifecycle.Clone()
	now := c.now().UTC()
	next := now.Add(max(time.Second, fault.RetryAfter))
	if !next.Before(lifecycle.Provision.Deadline) {
		return c.failGitLabRateLimit(record)
	}
	lifecycle.Provision.DispatchAttempts--
	if lifecycle.Retry.Step != StepResolveSpec {
		lifecycle.Retry = RetryState{Step: StepResolveSpec}
	}
	lifecycle.Retry.Reason, lifecycle.Retry.LastErrorAt = fault.Reason, &now
	return c.scheduleRetry(record, lifecycle.Provision.OperationID, StepResolveSpec, fault, lifecycle, next)
}

func (c *Controller) failGitLabRateLimit(record Record) error {
	record.Lifecycle.Retry.Reason = appRuntime.GitLabRateLimitExhaustedReason
	return c.fail(record, record.Lifecycle.Provision.OperationID, GitLabRateLimitFailureMessage)
}

func (c *Controller) audit(event LifecycleObservation) {
	c.observerMu.RLock()
	observer := c.observer
	c.observerMu.RUnlock()
	if observer == nil {
		return
	}
	event.Queued = int64(c.queue.Len())
	event.Processing = c.processing.Load()
	event.NotificationsDropped = c.dropped.Load()
	observer.ObserveLifecycle(event)
}

func retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Second << min(attempt-1, 4)
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

func boundedJitter(base time.Duration, key string, attempt int) time.Duration {
	if base <= 0 {
		return base
	}
	hash := fnv.New32a()
	_, _ = fmt.Fprintf(hash, "%s:%d", key, attempt)
	// Stable 81-point range gives an inclusive factor from 0.80 to 1.20.
	percent := 80 + int(hash.Sum32()%41)
	delay := time.Duration(int64(base) * int64(percent) / 100)
	if delay > 30*time.Second {
		return 30 * time.Second
	}
	return delay
}

func (c *Controller) fail(record Record, operationID, reason string) error {
	return c.failWithCode(record, operationID, reason, record.Lifecycle.Retry.Reason)
}

// The audit code must be a fixed category, never an initializer error string.
func (c *Controller) failWithCode(record Record, operationID, reason, code string) error {
	lifecycle := record.Lifecycle.Clone()
	lifecycle.RuntimeStoppedAt = nil
	lifecycle.Provision.FailedStep = lifecycle.Provision.Step
	lifecycle.Provision.Step = StepFailed
	lifecycle.NextAttemptAt = nil
	status := StateFailed
	cleanup := record.ContainerID != "" || lifecycle.Provision.ResourcesMayExist || lifecycle.Provision.ServiceNetworkConfirmed
	reachable := false
	if cleanup {
		next := c.now().UTC().Add(time.Second)
		lifecycle.NextAttemptAt = &next
	}
	_, applied, err := c.commit(record, operationID, LifecyclePatch{Status: &status, Failure: &reason, CleanupPending: &cleanup, RuntimeReachable: &reachable, Lifecycle: lifecycle})
	if err == nil && applied {
		c.audit(LifecycleObservation{Action: "provisioning_failed", SessionID: record.ID, OperationID: operationID, Step: string(lifecycle.Provision.FailedStep), Reason: code, Outcome: "failed", PhaseDurationMillis: c.now().Sub(lifecycle.Provision.StartedAt).Milliseconds()})
	}
	if err == nil && !applied {
		return fmt.Errorf("lifecycle failure commit conflicted")
	}
	return err
}

// runtimeLost publishes the loss of an already identified runtime before any
// terminal or execution owner is asked to reconcile its child resources. The
// single lifecycle CAS preserves the accepted container/incarnation identity
// while making the failed/unreachable projection impossible to observe only
// half-applied.
func (c *Controller) runtimeLost(record Record, operationID string, step LifecycleStep, cause error, reason string) error {
	lifecycle := record.Lifecycle.Clone()
	lifecycle.Provision.Step = StepFailed
	lifecycle.Retry = RetryState{}
	now := c.now().UTC()
	confirmedStopped := errors.Is(cause, appRuntime.ErrSandboxContainerStopped) || errors.Is(cause, appRuntime.ErrSandboxContainerMissing)
	lifecycle.RuntimeStoppedAt = nil
	lifecycle.ResourcesRecoveredGeneration = 0
	if confirmedStopped {
		lifecycle.RuntimeStoppedAt = &now
	}
	lifecycle.Recovery = c.recoveryAfterLoss(record, cause, confirmedStopped, now)
	reason = recoveryFailure(lifecycle.Recovery, reason)
	next := now.Add(time.Minute)
	lifecycle.NextAttemptAt = &next
	status := StateFailed
	reachable := false
	cleanup := record.ContainerID != "" || lifecycle.Provision.ResourcesMayExist || lifecycle.Provision.ServiceNetworkConfirmed
	updated, applied, err := c.commit(record, operationID, LifecyclePatch{
		Status:           &status,
		Failure:          &reason,
		CleanupPending:   &cleanup,
		RuntimeReachable: &reachable,
		Lifecycle:        lifecycle,
	})
	if err != nil || !applied {
		return err
	}
	(sandboxDiagnostics{logger: c.logger, window: &c.operationDiagnostics}).record(c.ctx, record, sandboxOperation{ID: operationID, Step: string(step), Started: time.Now(), Err: operationFailure("runtime_observation", time.Now(), cause), Retry: false})
	c.audit(LifecycleObservation{
		Action:      "runtime_lost",
		SessionID:   record.ID,
		OperationID: operationID,
		Step:        string(step),
		Reason:      runtimeLossReason(cause),
		Outcome:     "failed",
	})

	if !confirmedStopped {
		// An ownership/incarnation conflict closes admission but does not prove
		// that the previously accepted processes have stopped.
		return nil
	}
	recoveryCtx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if err := c.recoverResources(recoveryCtx, updated); err != nil {
		return fmt.Errorf("recover resources after runtime loss: %w", err)
	}

	// A crash after the loss CAS but before this acknowledgement is harmless:
	// NextAttemptAt keeps the record recoverable and the next manager repeats
	// the idempotent child-resource reconciliation.
	completed := updated.Lifecycle.Clone()
	completed.ResourcesRecoveredGeneration = c.generation
	completed.NextAttemptAt = nil
	if updated.recovering() {
		// The stopped workspace of a previously ready sandbox is recovered
		// next (controller_recovery.go); nothing else would start it.
		completed = immediate(completed, c.now)
		return c.commitAndNotify(updated, operationID, LifecyclePatch{Lifecycle: completed})
	}
	// Nothing follows by itself: a stopped recovery is settled here.
	_, _, err = c.commit(updated, operationID, LifecyclePatch{Lifecycle: completed})
	return err
}

func runtimeLossReason(err error) string {
	switch {
	case errors.Is(err, appRuntime.ErrSandboxContainerMissing):
		return "container_missing"
	case errors.Is(err, appRuntime.ErrSandboxContainerStopped):
		return "container_stopped"
	case errors.Is(err, appRuntime.ErrSandboxIdentityMismatch):
		return "identity_mismatch"
	case appRuntime.IsAgentError(err, "stale_runtime"):
		return "stale_runtime"
	default:
		return "runtime_lost"
	}
}
