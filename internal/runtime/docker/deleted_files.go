package docker

import (
	"context"
	"errors"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

func (r *Runtime) SetDeletedFilesRepository(repository appRuntime.DeletedFilesRepository) {
	r.deletedFilesMu.Lock()
	defer r.deletedFilesMu.Unlock()
	r.deletedFiles = repository
}

func (r *Runtime) deletedFilesRepository() appRuntime.DeletedFilesRepository {
	r.deletedFilesMu.RLock()
	defer r.deletedFilesMu.RUnlock()
	return r.deletedFiles
}

func (r *Runtime) retainWorkspaceFiles(ctx context.Context, sandbox appRuntime.Sandbox) error {
	if sandbox.Role != appRuntime.RoleWorkspace {
		return nil
	}
	if r.deletedFilesRepository() == nil {
		return errors.New("deleted file retention is unavailable")
	}
	record, err := r.workspaceFilesManifest(ctx, sandbox)
	if err != nil {
		return err
	}
	record, err = r.deletedFilesRepository().RetainDeletedFiles(ctx, record)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(record.Volumes))
	for _, volume := range record.Volumes {
		names = append(names, volume.Name)
	}
	r.logger.Info("sandbox file retention prepared", "event", "sandbox_files_retention_prepared", "session_id", record.SessionID, "container_id", record.ID, "volume_names", names, "deleted_at", record.DeletedAt, "retain_until", record.ExpiresAt)
	return nil
}

func (r *Runtime) workspaceFilesManifest(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.DeletedFiles, error) {
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return appRuntime.DeletedFiles{}, errors.New("docker volume API unavailable")
	}
	inspected, err := r.engine.ContainerInspect(ctx, sandbox.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return appRuntime.DeletedFiles{}, err
	}
	if inspected.Container.ID != sandbox.ContainerID {
		return appRuntime.DeletedFiles{}, appRuntime.ErrSandboxIdentityMismatch
	}
	engineID, err := r.codexHomeEngineID(ctx)
	if err != nil {
		return appRuntime.DeletedFiles{}, err
	}
	now := time.Now().UTC()
	record := appRuntime.DeletedFiles{ID: sandbox.ContainerID, SessionID: sandbox.SessionID, InstallationID: r.installationID, EngineID: engineID, ImageID: sandbox.ImageID, DeletedAt: now, ExpiresAt: now.Add(appRuntime.DeletedFilesRetention)}
	// Only workspace/home files get a recovery window. Other anonymous mounts
	// keep exact cleanup authority so removal can retry after a lost reply.
	for _, mount := range inspected.Container.Mounts {
		if string(mount.Type) != "volume" || !anonymousVolumeName.MatchString(mount.Name) {
			continue
		}
		volume, e := r.inspectOwnerVolume(ctx, engine, mount.Name)
		if e != nil {
			return appRuntime.DeletedFiles{}, e
		}
		if !anonymousFileVolume(volume) {
			return appRuntime.DeletedFiles{}, appRuntime.ErrSandboxIdentityMismatch
		}
		ref := appRuntime.DisposableVolume{Name: mount.Name, CreatedAt: volume.Volume.CreatedAt}
		if mount.Destination == "/workspace" || mount.Destination == "/home/sandbox" {
			record.Volumes = append(record.Volumes, ref)
		} else {
			record.ImmediateVolumes = append(record.ImmediateVolumes, ref)
		}
	}
	return record, nil
}

func (r *Runtime) confirmWorkspaceFiles(ctx context.Context, sandbox appRuntime.Sandbox) error {
	if sandbox.Role != appRuntime.RoleWorkspace {
		return nil
	}
	repository := r.deletedFilesRepository()
	if repository == nil {
		return errors.New("deleted file retention is unavailable")
	}
	record, err := repository.ConfirmDeletedFiles(ctx, sandbox.ContainerID, time.Now().UTC())
	if err == nil && record.ID != "" {
		r.logRetainedFiles(record)
		engineID, e := r.codexHomeEngineID(ctx)
		if e != nil {
			return e
		}
		if record.EngineID != engineID || record.InstallationID != r.installationID {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		engine, ok := r.engine.(ownerVolumeEngine)
		if !ok {
			return errors.New("docker volume API unavailable")
		}
		return r.removeDisposableVolumes(ctx, engine, record.ImmediateVolumes)
	}
	return err
}

func (r *Runtime) logRetainedFiles(record appRuntime.DeletedFiles) {
	names := make([]string, 0, len(record.Volumes))
	for _, volume := range record.Volumes {
		names = append(names, volume.Name)
	}
	r.logger.Info("deleted sandbox files retained", "event", "sandbox_files_retained", "session_id", record.SessionID, "container_id", record.ID, "volume_names", names, "deleted_at", record.DeletedAt, "retain_until", record.ExpiresAt)
}
