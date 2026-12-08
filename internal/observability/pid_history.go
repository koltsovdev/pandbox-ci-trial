package observability

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	PIDHistoryWindow   = 3 * time.Hour
	PIDSampleInterval  = 5 * time.Second
	PIDHistoryMaxItems = int(PIDHistoryWindow/PIDSampleInterval) + 16
	pidHistoryQueue    = 256
	pidHistoryWorkers  = 4
	pidWriteTimeout    = 2 * time.Second
)

// PIDSample is one verified observation of the complete workspace cgroup.
// It deliberately contains no process names, commands, environment or output.
type PIDSample struct {
	InstallationID     string    `bson:"installation_id" json:"-"`
	SandboxID          string    `bson:"sandbox_id" json:"sandbox_id"`
	ContainerID        string    `bson:"container_id" json:"container_id"`
	RuntimeIncarnation string    `bson:"runtime_incarnation" json:"runtime_incarnation"`
	ObservedBucket     time.Time `bson:"observed_bucket" json:"-"`
	ObservedAt         time.Time `bson:"observed_at" json:"observed_at"`
	PIDsCurrent        int64     `bson:"pids_current" json:"pids_current"`
	PIDsMax            *int64    `bson:"pids_max,omitempty" json:"pids_max,omitempty"`
	PIDsUnlimited      bool      `bson:"pids_unlimited" json:"pids_unlimited"`
	PIDsEventsMax      *int64    `bson:"pids_events_max,omitempty" json:"pids_events_max,omitempty"`
	ExpiresAt          time.Time `bson:"expires_at" json:"-"`
}

type PIDSampleRepository interface {
	UpsertSandboxPIDSample(context.Context, PIDSample) error
	ListSandboxPIDSamples(context.Context, string, time.Time, int) ([]PIDSample, error)
	LatestSandboxPIDSample(context.Context, string) (PIDSample, bool, error)
}

// PIDHistory owns a bounded best-effort persistence queue. MongoDB latency or
// failure must never block runtime diagnostics, PTYs or Sandbox lifecycle.
type PIDHistory struct {
	ctx            context.Context
	cancel         context.CancelFunc
	repository     PIDSampleRepository
	installationID string
	logger         *slog.Logger
	queue          chan PIDSample
	now            func() time.Time
	wg             sync.WaitGroup
	closeOnce      sync.Once
}

func NewPIDHistory(parent context.Context, repository PIDSampleRepository, installationID string, logger *slog.Logger) (*PIDHistory, error) {
	if parent == nil || repository == nil || installationID == "" || logger == nil {
		return nil, errors.New("PID history dependencies are required")
	}
	ctx, cancel := context.WithCancel(parent)
	history := &PIDHistory{ctx: ctx, cancel: cancel, repository: repository, installationID: installationID, logger: logger, queue: make(chan PIDSample, pidHistoryQueue), now: time.Now}
	for range pidHistoryWorkers {
		history.wg.Add(1)
		go history.runWriter()
	}
	return history, nil
}

func (h *PIDHistory) Close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		h.cancel()
		h.wg.Wait()
	})
}

// Observe queues at most one immutable sample per successful diagnostics pass.
// Missing pids.current means the runtime does not support this metric.
func (h *PIDHistory) Observe(sandbox appRuntime.Sandbox, incarnation string, metrics RuntimeMetrics, observedAt time.Time) bool {
	if h == nil || sandbox.Role != appRuntime.RoleWorkspace || sandbox.ContainerID == "" || sandbox.SessionID == "" || incarnation == "" || metrics.PIDsCurrent == nil {
		return false
	}
	observedAt = observedAt.UTC()
	sample := PIDSample{
		InstallationID: h.installationID, SandboxID: sandbox.SessionID, ContainerID: sandbox.ContainerID,
		RuntimeIncarnation: incarnation, ObservedBucket: observedAt.Truncate(PIDSampleInterval), ObservedAt: observedAt,
		PIDsCurrent: *metrics.PIDsCurrent, PIDsMax: cloneInt64(metrics.PIDsMax), PIDsUnlimited: metrics.PIDsMax == nil,
		PIDsEventsMax: cloneInt64(metrics.PIDsEventsMax), ExpiresAt: observedAt.Add(PIDHistoryWindow),
	}
	select {
	case <-h.ctx.Done():
		return false
	case h.queue <- sample:
		return true
	default:
		h.logger.Warn("drop sandbox PID sample", "sandbox_id", sandbox.SessionID, "reason", "history_queue_full")
		return false
	}
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (h *PIDHistory) runWriter() {
	defer h.wg.Done()
	for {
		select {
		case <-h.ctx.Done():
			return
		case sample := <-h.queue:
			ctx, cancel := context.WithTimeout(h.ctx, pidWriteTimeout)
			err := h.repository.UpsertSandboxPIDSample(ctx, sample)
			cancel()
			if err != nil && h.ctx.Err() == nil {
				h.logger.Warn("store sandbox PID sample", "sandbox_id", sample.SandboxID, "error", err)
			}
		}
	}
}

func (h *PIDHistory) History(ctx context.Context, sandboxID string, since time.Time) ([]PIDSample, error) {
	if h == nil || sandboxID == "" {
		return nil, errors.New("sandbox PID history is unavailable")
	}
	minimum := h.now().UTC().Add(-PIDHistoryWindow)
	if since.IsZero() || since.Before(minimum) {
		since = minimum
	}
	return h.repository.ListSandboxPIDSamples(ctx, sandboxID, since.UTC(), PIDHistoryMaxItems)
}

func (h *PIDHistory) Latest(ctx context.Context, sandboxID string) (*PIDSample, error) {
	if h == nil || sandboxID == "" {
		return nil, nil
	}
	sample, found, err := h.repository.LatestSandboxPIDSample(ctx, sandboxID)
	if err != nil || !found {
		return nil, err
	}
	if sample.ObservedAt.Before(h.now().UTC().Add(-PIDHistoryWindow)) {
		return nil, nil
	}
	return &sample, nil
}
