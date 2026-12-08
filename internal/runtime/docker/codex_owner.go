package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

const codexHomeRole = "codex-private-home"
const codexGenerationLabel = "io.pandbox.connection-generation"

type ownerVolumeEngine interface {
	VolumeCreate(context.Context, client.VolumeCreateOptions) (client.VolumeCreateResult, error)
	VolumeInspect(context.Context, string, client.VolumeInspectOptions) (client.VolumeInspectResult, error)
	VolumeRemove(context.Context, string, client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
}

func (r *Runtime) EnsureCodexOwnerHome(ctx context.Context, generation string) (appRuntime.CodexOwnerHome, error) {
	if generation == "" {
		return appRuntime.CodexOwnerHome{}, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.CodexOwnerHome{}, err
	}
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return appRuntime.CodexOwnerHome{}, errors.New("docker volume API unavailable")
	}
	engineID, err := r.codexHomeEngineID(ctx)
	if err != nil {
		return appRuntime.CodexOwnerHome{}, err
	}
	sum := sha256.Sum256([]byte(generation))
	name := "pandbox-" + r.installationID + "-codex-home-" + hex.EncodeToString(sum[:12])
	labels := map[string]string{managedLabel: "true", installationLabel: r.installationID, roleLabel: codexHomeRole, codexGenerationLabel: generation}
	r.decorateResourceLabels(labels)
	observed, err := r.inspectOwnerVolume(ctx, engine, name)
	if errdefs.IsNotFound(err) {
		_, createErr := engine.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: labels})
		observed, err = r.inspectOwnerVolume(ctx, engine, name)
		if err != nil {
			return appRuntime.CodexOwnerHome{}, errors.Join(createErr, err)
		}
	}
	if err != nil {
		return appRuntime.CodexOwnerHome{}, err
	}
	for k, v := range labels {
		if observed.Volume.Labels[k] != v {
			return appRuntime.CodexOwnerHome{}, appRuntime.ErrSandboxIdentityMismatch
		}
	}
	return appRuntime.CodexOwnerHome{EngineID: engineID, Volume: name, InstallationID: r.installationID, Generation: generation, CreatedAt: observed.Volume.CreatedAt}, nil
}

func (r *Runtime) AdoptCodexOwnerHome(ctx context.Context, expected appRuntime.Sandbox, generation string) (appRuntime.CodexOwnerHome, error) {
	if expected.ContainerID == "" || expected.OperationID == "" || expected.SpecFingerprint == "" || expected.ImageID == "" || expected.Role != appRuntime.RoleLogin || generation == "" {
		return appRuntime.CodexOwnerHome{}, appRuntime.ErrSandboxIdentityMismatch
	}
	actual, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		return appRuntime.CodexOwnerHome{}, err
	}
	if actual.ContainerID != expected.ContainerID || !sandboxIdentityMatches(actual, expected) {
		return appRuntime.CodexOwnerHome{}, appRuntime.ErrSandboxIdentityMismatch
	}
	observed, err := r.engine.ContainerInspect(ctx, expected.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return appRuntime.CodexOwnerHome{}, err
	}
	if observed.Container.ID != expected.ContainerID {
		return appRuntime.CodexOwnerHome{}, appRuntime.ErrSandboxIdentityMismatch
	}
	// Revalidate the second observation; no guest runtime or historical executable.
	if observed.Container.Config == nil || observed.Container.Config.Labels[installationLabel] != r.installationID || observed.Container.Config.Labels[sessionLabel] != expected.SessionID || observed.Container.Config.Labels[roleLabel] != expected.Role || observed.Container.Config.Labels[operationLabel] != expected.OperationID || observed.Container.Config.Labels[specFingerprintLabel] != expected.SpecFingerprint || observed.Container.Image != expected.ImageID {
		return appRuntime.CodexOwnerHome{}, appRuntime.ErrSandboxIdentityMismatch
	}
	engineID, err := r.codexHomeEngineID(ctx)
	if err != nil {
		return appRuntime.CodexOwnerHome{}, err
	}
	home := appRuntime.CodexOwnerHome{EngineID: engineID, InstallationID: r.installationID, Generation: generation, AdoptedFrom: actual}
	count := 0
	for _, m := range observed.Container.Mounts {
		if m.Destination != "/home/sandbox" {
			continue
		}
		count++
		if string(m.Type) != "volume" || m.Name == "" || !m.RW {
			return home, fmt.Errorf("%w: private home mount is not a writable Docker volume", appRuntime.ErrSandboxIdentityMismatch)
		}
		home.Volume = m.Name
	}
	if count == 0 {
		return home, appRuntime.ErrCodexOwnerHomeMissing
	}
	if count != 1 {
		return home, fmt.Errorf("%w: private home mount is missing or ambiguous", appRuntime.ErrSandboxIdentityMismatch)
	}
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return home, errors.New("docker volume API unavailable")
	}
	v, err := r.inspectOwnerVolume(ctx, engine, home.Volume)
	if err != nil {
		return home, err
	}
	home.CreatedAt = v.Volume.CreatedAt
	if err := r.VerifyCodexOwnerHome(ctx, home); err != nil {
		return home, err
	}
	return home, nil
}
func (r *Runtime) VerifyCodexOwnerHome(ctx context.Context, home appRuntime.CodexOwnerHome) error {
	engineID, err := r.codexHomeEngineID(ctx)
	if err != nil {
		return err
	}
	if home.EngineID != engineID {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if home.EngineID == "" || home.Volume == "" || home.Generation == "" || home.InstallationID != r.installationID || home.CreatedAt == "" {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return errors.New("docker volume API unavailable")
	}
	v, err := r.inspectOwnerVolume(ctx, engine, home.Volume)
	if err != nil {
		return err
	}
	if v.Volume.Name != home.Volume || v.Volume.CreatedAt != home.CreatedAt || v.Volume.Driver != "local" || v.Volume.Scope != "local" {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	labels := v.Volume.Labels
	if home.AdoptedFrom.ContainerID == "" {
		if labels[managedLabel] != "true" || labels[installationLabel] != r.installationID || labels[roleLabel] != codexHomeRole || labels[codexGenerationLabel] != home.Generation {
			return appRuntime.ErrSandboxIdentityMismatch
		}
	} else if (labels[installationLabel] != "" && labels[installationLabel] != r.installationID) || (labels[roleLabel] != "" && labels[roleLabel] != codexHomeRole) || (labels[codexGenerationLabel] != "" && labels[codexGenerationLabel] != home.Generation) {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}

func (r *Runtime) VerifyRoleRuntimeImage(ctx context.Context, image, role string) error {
	observed, err := r.inspectRunnableImage(ctx, image)
	if err != nil {
		return err
	}
	label := runtimeContractLabel
	if role == appRuntime.RoleLogin {
		label = authContractLabel
	}
	if observed.Config == nil || observed.Config.Labels[label] != appRuntime.ContractDigestForRole(role) {
		return fmt.Errorf("%w: %s", appRuntime.ErrRuntimeUpgradeRequired, role)
	}
	return nil
}

var anonymousVolumeName = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (r *Runtime) verifyCodexHomeMount(ctx context.Context, id string, home *appRuntime.CodexOwnerHome) error {
	if home == nil {
		return nil
	}
	if err := r.VerifyCodexOwnerHome(ctx, *home); err != nil {
		return err
	}
	value, err := r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if value.Container.ID != id {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	count := 0
	for _, m := range value.Container.Mounts {
		if m.Destination == "/home/sandbox" {
			count++
			if string(m.Type) != "volume" || m.Name != home.Volume || !m.RW {
				return appRuntime.ErrSandboxIdentityMismatch
			}
		}
	}
	if count != 1 {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}

func (r *Runtime) inspectOwnerVolume(ctx context.Context, engine ownerVolumeEngine, name string) (client.VolumeInspectResult, error) {
	ctx, observation := observeDocker(ctx)
	started := time.Now()
	value, err := engine.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		err = diagnostics.At("docker_owner_volume_inspect", "owner_volume_inspect_failed", started, err, append([]slog.Attr{slog.String("installation_id", diagnostics.ID(r.installationID)), slog.String("volume_id", diagnostics.ID(name))}, observation.attrs()...)...)
	}
	return value, err
}

func (r *Runtime) codexHomeEngineID(ctx context.Context) (string, error) {
	engine, ok := r.engine.(imagePlatformEngine)
	if !ok {
		return "", errors.New("docker Engine identity is unavailable")
	}
	ctx, observation := observeDocker(ctx)
	started := time.Now()
	info, err := engine.Info(ctx, client.InfoOptions{})
	if err != nil {
		return "", diagnostics.At("docker_owner_engine_info", "owner_engine_observation_failed", started, err, observation.attrs()...)
	}
	if info.Info.ID == "" {
		return "", appRuntime.ErrSandboxIdentityMismatch
	}
	return info.Info.ID, nil
}
