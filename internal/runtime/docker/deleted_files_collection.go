package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

// CollectDeletedFiles never removes a referenced volume. Docker enforces the
// final reference check with Force=false.
func (r *Runtime) CollectDeletedFiles(ctx context.Context, now time.Time, lowSpace bool) error {
	if r.deletedFilesRepository() == nil {
		return errors.New("deleted file retention is unavailable")
	}
	records, err := r.deletedFilesRepository().ListDeletedFiles(ctx, r.installationID)
	if err != nil {
		return err
	}
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return errors.New("docker volume API unavailable")
	}
	engineID, err := r.codexHomeEngineID(ctx)
	if err != nil {
		return err
	}
	var failures error
	for _, record := range records {
		if err := r.checkMutation(ctx); err != nil {
			return errors.Join(failures, err)
		}
		collected, err := r.collectDeletedFilesRecord(ctx, engine, engineID, record, now, lowSpace)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("retained container %s: %w", record.ID, err))
			r.logBlockedDeletedFiles(ctx, record, err)
			continue
		}
		if collected && lowSpace {
			lowSpace, err = r.workspaceDiskPressure(ctx)
			if err != nil {
				// An unavailable capacity probe must not prevent expiry cleanup.
				lowSpace = false
				failures = errors.Join(failures, err)
			}
		}
	}
	return failures
}

func (r *Runtime) collectDeletedFilesRecord(ctx context.Context, engine ownerVolumeEngine, engineID string, record appRuntime.DeletedFiles, now time.Time, lowSpace bool) (bool, error) {
	if record.EngineID != engineID || record.InstallationID != r.installationID {
		return false, appRuntime.ErrSandboxIdentityMismatch
	}
	_, inspectErr := r.engine.ContainerInspect(ctx, record.ID, client.ContainerInspectOptions{})
	if inspectErr == nil {
		return false, nil
	}
	if !errdefs.IsNotFound(inspectErr) {
		return false, inspectErr
	}
	if !record.DeletionConfirmed {
		var err error
		record, err = r.deletedFilesRepository().ConfirmDeletedFiles(ctx, record.ID, now)
		if err != nil {
			return false, err
		}
		r.logRetainedFiles(record)
	}
	if err := r.removeDisposableVolumes(ctx, engine, record.ImmediateVolumes); err != nil {
		return false, err
	}
	if now.Before(record.ExpiresAt) && !lowSpace {
		return false, nil
	}
	if err := r.removeDisposableVolumes(ctx, engine, record.Volumes); err != nil {
		return false, err
	}
	if err := r.deletedFilesRepository().ForgetDeletedFiles(ctx, record.ID); err != nil {
		return false, err
	}
	r.logger.Info("deleted sandbox files expired", "event", "sandbox_files_expired", "session_id", record.SessionID, "container_id", record.ID, "early", now.Before(record.ExpiresAt))
	return true, nil
}

func (r *Runtime) RunDeletedFilesCollector(ctx context.Context) {
	collect := func() {
		bounded, cancel := context.WithTimeout(ctx, deletedFilesPassTimeout)
		defer cancel()
		pressureCtx, stopPressure := context.WithTimeout(bounded, diskPressureTimeout)
		lowSpace, err := r.workspaceDiskPressure(pressureCtx)
		stopPressure()
		err = errors.Join(err, r.CollectDeletedFiles(bounded, time.Now().UTC(), lowSpace))
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("collect deleted sandbox files", "error", fmt.Sprint(err))
		}
	}
	collect()
	ticker := time.NewTicker(deletedFilesCollectionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			collect()
		}
	}
}

func (r *Runtime) logBlockedDeletedFiles(ctx context.Context, record appRuntime.DeletedFiles, cause error) {
	attrs := []slog.Attr{slog.String("event", "sandbox_files_collection_blocked"), slog.String("session_id", record.SessionID), slog.String("container_id", record.ID), slog.String("engine_id", record.EngineID)}
	r.logger.LogAttrs(ctx, slog.LevelWarn, "deleted sandbox file collection blocked", append(attrs, diagnostics.ErrorAttrs(cause)...)...)
}
