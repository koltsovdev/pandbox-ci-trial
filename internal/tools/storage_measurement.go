package tools

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/docker/go-units"
	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/storage"
)

// StorageCollector takes one storage measurement.
type StorageCollector interface {
	Collect(context.Context) (storage.Snapshot, error)
}

// StorageRepository stores requests and results. A measurement answers all
// requests made before it started.
type StorageRepository interface {
	StorageRequests(context.Context) (storage.State, error)
	RequestStorageMeasurement(context.Context) error
	RecordStorageSnapshot(context.Context, storage.Snapshot) error
	RecordStorageFailure(context.Context, int64, string) error
}

// storageCooldown is the shortest pause after a measurement before the next
// one: never less than storageCooldownMin, and five times as long as the last
// measurement took, so a slow Engine is not asked again at once.
const storageCooldownMin = 30 * time.Second

// StorageStabilization gives a new worker time to settle before starting a
// full Docker scan. The independent filesystem observations start immediately.
const StorageStabilization = 2 * time.Minute

func storageCooldown(took time.Duration) time.Duration {
	return max(storageCooldownMin, 5*took)
}

// storageWriteTimeout bounds writes for measurement scheduling and disk statistics.
const storageWriteTimeout = 5 * time.Second

// runStorageLoop answers measurement requests one at a time. It holds no
// lock of preparation, retention or cleanup. Requested and periodic scans
// all share the cooldown, with queued storage requests taking precedence.
func (w *Worker) runStorageLoop(ctx context.Context) {
	repository, ok := w.repository.(StorageRepository)
	if !ok || w.config.Storage == nil {
		return
	}
	if err := repository.RequestStorageMeasurement(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("Storage measurement request was not recorded", "event", "storage_measurement_request", "outcome", "failed", "trigger", "worker_start", "error", err)
	}
	schedule := storageLoopSchedule{notBefore: w.now().Add(w.config.StorageStabilization)}
	if w.config.StorageStabilization > 0 && w.ownsWorkerState(ctx) {
		w.storageSchedule(ctx, storage.MeasurementSchedule{Reason: storage.ReasonStabilizing, Until: schedule.notBefore})
	}
	poll := time.NewTicker(w.config.PollEvery)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
		w.measureScheduledStorage(ctx, repository, &schedule)
	}
}

type storageLoopSchedule struct {
	notBefore, nextSandboxSample time.Time
	fullNext                     bool
	engineDiskTime, narrowTime   time.Duration
}

func (s *storageLoopSchedule) narrowBudget() time.Duration {
	// Leave headroom above the observations, bounded by the full scan limit.
	took := min(storage.DefaultBudget, max(s.engineDiskTime, s.narrowTime))
	return min(storage.DefaultBudget, max(sandboxDiskBudgetMin, took+took/2))
}

func (w *Worker) measureScheduledStorage(ctx context.Context, repository StorageRepository, schedule *storageLoopSchedule) {
	now := w.now()
	if now.Before(schedule.notBefore) {
		return
	}
	state, err := repository.StorageRequests(ctx)
	if err != nil {
		return
	}
	requested := state.Requested > state.Completed
	due := w.config.Statistics != nil && !now.Before(schedule.nextSandboxSample)
	if (!requested && !due) || !w.ownsWorkerState(ctx) {
		return
	}

	var took time.Duration
	if requested || schedule.fullNext {
		took = w.measureScheduledFullStorage(ctx, repository, state, schedule, requested)
	} else {
		budget := schedule.narrowBudget()
		w.storageSchedule(ctx, storage.MeasurementSchedule{Reason: storage.ReasonSandboxDiskInProgress, Until: w.now().Add(budget + storageWriteTimeout)})
		var err error
		took, err = w.measureSandboxDisk(ctx, budget)
		schedule.nextSandboxSample = w.now().Add(resources.DiskCadence)
		schedule.fullNext = err != nil
		switch {
		case err == nil:
			schedule.narrowTime = took
		case errors.Is(err, context.DeadlineExceeded):
			// The completed duration is unknown, but it exceeded this budget.
			schedule.narrowTime = max(took, budget)
		}
	}
	schedule.notBefore = w.now().Add(storageCooldown(took))
	w.storageSchedule(ctx, storage.MeasurementSchedule{Reason: storage.ReasonCooldown, Until: schedule.notBefore})
}

func (w *Worker) measureScheduledFullStorage(ctx context.Context, repository StorageRepository, state storage.State, schedule *storageLoopSchedule, requested bool) time.Duration {
	active := storage.MeasurementSchedule{Reason: storage.ReasonMeasurementInProgress, Revision: state.Requested, Until: w.now().Add(storage.DefaultBudget + storageWriteTimeout)}
	if !requested {
		active.Reason = storage.ReasonSandboxDiskInProgress
	}
	w.storageSchedule(ctx, active)
	measurement := w.measureStorage(ctx, repository, state)
	if !requested {
		schedule.fullNext = false
		schedule.nextSandboxSample = w.now().Add(resources.DiskCadence)
	}
	if !measurement.sandboxDiskAt.IsZero() {
		schedule.fullNext = false
		schedule.nextSandboxSample = measurement.sandboxDiskAt.Add(resources.DiskCadence)
	}
	if measurement.engineDiskTime > 0 {
		schedule.engineDiskTime = measurement.engineDiskTime
	}
	return measurement.took
}

func (w *Worker) storageSchedule(ctx context.Context, schedule storage.MeasurementSchedule) {
	repository, ok := w.repository.(interface {
		SetStorageSchedule(context.Context, storage.MeasurementSchedule) error
	})
	if !ok || ctx.Err() != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, storageWriteTimeout)
	defer cancel()
	if err := repository.SetStorageSchedule(writeCtx, schedule); err != nil && ctx.Err() == nil {
		slog.Warn("Storage measurement status was not stored", "event", "storage_measurement", "error", err)
	}
}

// ownsWorkerState keeps a second worker of the same installation from
// measuring at the same time.
func (w *Worker) ownsWorkerState(ctx context.Context) bool {
	if w.retentionOwnershipLost.Load() {
		return false
	}
	repository, ok := w.repository.(retentionRepository)
	if !ok {
		return true
	}
	owned, err := repository.RetentionOwnershipCurrent(ctx, w.id)
	return err == nil && owned
}

type fullStorageMeasurement struct {
	took, engineDiskTime time.Duration
	sandboxDiskAt        time.Time
}

func (w *Worker) measureStorage(ctx context.Context, repository StorageRepository, requests storage.State) fullStorageMeasurement {
	revision := requests.Requested
	started := w.now()
	snapshot, err := w.config.Storage.Collect(ctx)
	took := w.now().Sub(started)
	measurement := fullStorageMeasurement{took: took}
	if ctx.Err() != nil {
		return measurement
	}
	attrs := []any{"event", "storage_measurement", "revision", revision, "duration_ms", took.Milliseconds()}
	if err != nil {
		reason := storage.ReasonFailed
		if errors.Is(err, storage.ErrEngineUnavailable) {
			reason = storage.ReasonEngineUnavailable
		}
		if recordErr := repository.RecordStorageFailure(ctx, revision, reason); recordErr != nil {
			attrs = append(attrs, "record_error", recordErr)
		}
		slog.Warn("Storage measurement failed", append(attrs, "outcome", "failed", "reason_code", reason, "error", err)...)
		return measurement
	}
	snapshot.Revision = revision
	if err := repository.RecordStorageSnapshot(ctx, snapshot); err != nil {
		slog.Warn("Storage measurement was not stored", append(attrs, "outcome", "not_stored", "error", err)...)
		return measurement
	}
	for _, source := range snapshot.Sources {
		attrs = append(attrs, "source_"+source.ID+"_duration_ms", source.DurationMS)
		if source.State != storage.Measured {
			attrs = append(attrs, "source_"+source.ID, source.State+":"+source.Reason)
		} else if source.ID == storage.SourceEngineDisk {
			measurement.engineDiskTime = time.Duration(source.DurationMS) * time.Millisecond
		}
	}
	slog.Info("Storage measured", append(attrs, "outcome", "stored", "filesystems", len(snapshot.Filesystems))...)
	if reading := snapshot.SandboxDisk; w.config.Statistics != nil && reading != nil && w.recordDiskStatistics(ctx, *reading, nil, took, "storage_measurement") {
		measurement.sandboxDiskAt = reading.At
	}
	return measurement
}

// BuilderBinding reports the verified preparation builder without starting it.
func (b BuildxBuilder) BuilderBinding(ctx context.Context) (storage.BuilderBinding, error) {
	if err := ctx.Err(); err != nil {
		return storage.BuilderBinding{}, err
	}
	binding, err := b.localInputTransport()
	if err != nil {
		return storage.BuilderBinding{}, err
	}
	if binding != nil {
		return storage.BuilderBinding{Bound: true, EngineID: binding.EngineID, Name: binding.Builder, ContainerID: binding.BuilderContainerID, RegistryContainerID: binding.RegistryContainerID}, nil
	}
	if !b.ManagedBuilder {
		return storage.BuilderBinding{}, nil
	}
	m, container, engine, err := b.managedContainer(ctx)
	if err != nil {
		return storage.BuilderBinding{}, err
	}
	result := storage.BuilderBinding{Bound: true, EngineID: b.EngineID, Name: m.name}
	if container == nil {
		return result, nil
	}
	if container.State.Running {
		err = b.verifyRunningManagedBuilder(ctx, m, container, engine.SwapLimit)
	} else {
		err = b.verifyManagedVolume(ctx, m)
	}
	if err != nil {
		return storage.BuilderBinding{}, err
	}
	result.ContainerID = container.ID
	return result, nil
}

// BuilderRecords asks a running bound builder, by name, for BuildKit's
// totals. It never creates, selects or starts a builder.
func (b BuildxBuilder) BuilderRecords(ctx context.Context, name string) (total, reclaimable *int64, err error) {
	output, err := runOwnedCommand(ctx, exec.Command(first(b.DockerBinary, "docker"), "buildx", "du", "--builder", name))
	if err != nil {
		return nil, nil, err
	}
	total, reclaimable = buildxTotals(output)
	return total, reclaimable, nil
}

// buildxTotals reads the summary lines of `buildx du`. Buildx prints them
// rounded to four significant digits; the records themselves are not read.
func buildxTotals(output []byte) (total, reclaimable *int64) {
	for _, line := range strings.Split(string(output), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		bytes, err := units.FromHumanSize(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Total":
			total = &bytes
		case "Reclaimable":
			reclaimable = &bytes
		}
	}
	return total, reclaimable
}
