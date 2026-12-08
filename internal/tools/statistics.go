package tools

import (
	"context"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
)

type StatisticsProbes interface {
	FilesystemUsage() (resources.FilesystemUsage, error)
	SandboxUsage(context.Context) (resources.DiskObservation, error)
}

const sandboxDiskBudgetMin = 12 * time.Second

func (w *Worker) measureSandboxDisk(ctx context.Context, budget time.Duration) (time.Duration, error) {
	start := w.now()
	readCtx, cancel := context.WithTimeout(ctx, budget)
	reading, err := w.config.Statistics.SandboxUsage(readCtx)
	cancel()
	took := w.now().Sub(start)
	if err != nil {
		reading = resources.DiskObservation{Failed: true}
	}
	reading.Stream, reading.At = resources.SandboxDiskStream, w.now().UTC()
	w.recordDiskStatistics(ctx, reading, err, took, "narrow_df")
	return took, err
}

func (w *Worker) runFilesystemStatistics(ctx context.Context) {
	ticker := time.NewTicker(resources.MinuteCadence)
	defer ticker.Stop()
	for {
		if w.ownsWorkerState(ctx) {
			start := w.now()
			usage, err := w.config.Statistics.FilesystemUsage()
			reading := resources.DiskObservation{Stream: resources.FilesystemStream, At: w.now().UTC(), Failed: err != nil}
			if err == nil {
				reading.Filesystem = &usage
			}
			w.recordDiskStatistics(ctx, reading, err, w.now().Sub(start), "statfs")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) recordDiskStatistics(ctx context.Context, reading resources.DiskObservation, readErr error, took time.Duration, source string) bool {
	repository, ok := w.repository.(resources.DiskRepository)
	if !ok || ctx.Err() != nil {
		return false
	}
	if readErr != nil {
		slog.Warn("Statistics measurement failed", "event", "statistics_disk", "stream", reading.Stream, "source", source, "duration_ms", took.Milliseconds(), "error", readErr)
	}
	writeCtx, cancel := context.WithTimeout(ctx, storageWriteTimeout)
	defer cancel()
	if err := repository.InsertStatisticsDisk(writeCtx, reading); err != nil {
		if ctx.Err() == nil {
			slog.Warn("Statistics sample was not stored", "event", "statistics_disk", "stream", reading.Stream, "source", source, "error", err)
		}
		return false
	}
	if readErr == nil && reading.Stream == resources.SandboxDiskStream {
		slog.Info("Sandbox disk sampled", "event", "statistics_disk", "stream", reading.Stream, "source", source, "duration_ms", took.Milliseconds(), "sandboxes", len(reading.Sandboxes))
	}
	return true
}
