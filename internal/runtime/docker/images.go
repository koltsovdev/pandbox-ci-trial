package docker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// VerifyLocalImage uses the same Engine client as ContainerCreate. Local IDs are
// never resolved through a tag or fetched from any registry.
func (r *Runtime) VerifyLocalImage(ctx context.Context, expected artifact.LocalImage) error {
	_, err := r.verifyLocalImage(ctx, expected)
	return err
}

func (r *Runtime) verifyLocalImage(ctx context.Context, expected artifact.LocalImage) (_ int, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	fault := func(reason string, cause error) error {
		return &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomePermanentFailure, Reason: reason, Cause: cause}
	}
	if err := expected.Validate(); err != nil {
		return 0, fault("invalid_runtime_spec", err)
	}
	inspector, ok := r.engine.(imagePlatformEngine)
	if !ok {
		return 0, fault("invalid_runtime_spec", errors.New("docker Engine identity is unavailable"))
	}
	info, err := inspector.Info(ctx, client.InfoOptions{})
	if err != nil {
		return 0, err
	}
	if info.Info.ID != expected.EngineID {
		return 0, fault("engine_mismatch", errors.New("frozen artifact belongs to another Docker Engine"))
	}
	architecture := info.Info.Architecture
	if architecture == "x86_64" {
		architecture = "amd64"
	}
	if architecture == "aarch64" {
		architecture = "arm64"
	}
	if info.Info.OSType+"/"+architecture != expected.Platform {
		return 0, fault("image_platform_mismatch", errors.New("frozen artifact differs from the native Docker Engine platform"))
	}
	result, err := r.engine.ImageInspect(ctx, expected.ImageID)
	if errdefs.IsNotFound(err) {
		return 0, fault("local_image_missing", err)
	}
	if err != nil {
		return 0, err
	}
	if result.ID != expected.ImageID || result.Config == nil {
		return 0, fault("image_identity_mismatch", errors.New("docker returned a different local image identity"))
	}
	if result.Os+"/"+result.Architecture != expected.Platform {
		return 0, fault("image_platform_mismatch", errors.New("local image differs from the frozen platform"))
	}
	return info.Info.NCPU, nil
}

type imagePullEngine interface {
	ImagePull(context.Context, string, client.ImagePullOptions) (client.ImagePullResponse, error)
}

// EnsureImage pulls anonymously on a cache miss.
func (r *Runtime) EnsureImage(ctx context.Context, image, platform string) (string, error) {
	return r.ensureImage(ctx, image, platform, true, RegistryCredentials{})
}

// EnsureImageWithCredentials uses the given credentials only on a cache miss.
func (r *Runtime) EnsureImageWithCredentials(ctx context.Context, image, platform string, credentials RegistryCredentials) (string, error) {
	return r.ensureImage(ctx, image, platform, true, credentials)
}

func (r *Runtime) EnsureCachedImage(ctx context.Context, image, platform string) (string, error) {
	return r.ensureImage(ctx, image, platform, false, RegistryCredentials{})
}

func (r *Runtime) ensureImage(ctx context.Context, image, platform string, allowPull bool, credentials RegistryCredentials) (value string, err error) {
	ctx, wrap := providerAttempt(ctx)
	defer func() { err = wrap(err) }()
	if err := r.checkMutation(ctx); err != nil {
		return "", err
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return "", err
	}
	digested, ok := named.(reference.Digested)
	if !ok || digested.Digest().Algorithm() != godigest.SHA256 {
		return "", fmt.Errorf("image materialization requires an immutable registry digest: %w", errdefs.ErrInvalidArgument)
	}
	parts := strings.Split(platform, "/")
	if len(parts) != 2 || parts[0] != "linux" || (parts[1] != "amd64" && parts[1] != "arm64") {
		return "", fmt.Errorf("unsupported frozen image platform: %w", errdefs.ErrInvalidArgument)
	}
	if result, inspectErr := r.inspectRunnableImage(ctx, image); inspectErr == nil && result.ID != "" {
		if result.Os != parts[0] || result.Architecture != parts[1] {
			return "", fmt.Errorf("%w: %w", appRuntime.ErrCachedImagePlatform, errdefs.ErrInvalidArgument)
		}
		return result.ID, nil
	} else if inspectErr != nil && !errdefs.IsNotFound(inspectErr) {
		return "", inspectErr
	}
	if !allowPull {
		return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing}
	}
	puller, ok := r.engine.(imagePullEngine)
	if !ok {
		return "", errors.New("docker image pull is unavailable")
	}
	authorization, err := credentials.authorization(named)
	if err != nil {
		return "", err
	}
	if err := r.checkMutation(ctx); err != nil {
		return "", err
	}
	response, err := puller.ImagePull(ctx, image, client.ImagePullOptions{RegistryAuth: authorization, Platforms: []ocispec.Platform{{OS: parts[0], Architecture: parts[1]}}})
	if err != nil {
		return "", fmt.Errorf("pull frozen image: %w", err)
	}
	defer response.Close()
	if err := response.Wait(ctx); err != nil {
		return "", fmt.Errorf("materialize frozen image: %w", err)
	}
	result, err := r.inspectRunnableImage(ctx, image)
	if err != nil {
		return "", fmt.Errorf("verify pulled image: %w", err)
	}
	if result.ID == "" || result.Os != parts[0] || result.Architecture != parts[1] {
		return "", fmt.Errorf("pulled image identity or platform could not be verified: %w", errdefs.ErrInvalidArgument)
	}
	return result.ID, nil
}
