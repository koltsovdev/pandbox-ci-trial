package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/resourcegroup"
)

const networkSubnetPoolExhaustedReason = "network_subnet_pool_exhausted"

const (
	CgroupKillMissing              = "cgroup_kill_missing"
	ServiceImagePrefetchMissing    = "service_image_prefetch_missing"
	GitLabRateLimitedReason        = "gitlab_rate_limited"
	GitLabRateLimitExhaustedReason = "gitlab_rate_limit_exhausted"
	// A configured Docker config.json is present but cannot be used, or does
	// not cover a registry other than Docker Hub. No pull is attempted.
	RegistryCredentialsInvalid = "registry_credentials_invalid"
	RegistryCredentialsMissing = "registry_credentials_missing"
)

// ProvisioningReason is safe for public projection: provider response bodies,
// credentials and URLs never cross this boundary.
func ProvisioningReason(err error) string {
	var fault *ProvisioningFault
	if errors.As(err, &fault) && fault.Reason != "" {
		return fault.Reason
	}
	switch {
	case errors.Is(err, resourcegroup.ErrKillMissing):
		return CgroupKillMissing
	case errors.Is(err, ErrWorkspaceCapacityUnknown):
		return "engine_capacity_unknown"
	case errors.Is(err, ErrNetworkSubnetPoolExhausted):
		return networkSubnetPoolExhaustedReason
	case errdefs.IsPermissionDenied(err), errdefs.IsUnauthorized(err):
		return "permission_denied"
	case errors.Is(err, ErrSandboxIdentityMismatch):
		return "identity_conflict"
	case errdefs.IsInvalidArgument(err), errdefs.IsNotImplemented(err):
		return "invalid_runtime_spec"
	case errdefs.IsNotFound(err):
		return "resource_not_found"
	case errdefs.IsConflict(err):
		return "identity_conflict"
	default:
		return "dependency_unavailable"
	}
}
func PermanentProvisioningError(err error) bool {
	switch ProvisioningReason(err) {
	case CgroupKillMissing:
		return true
	case ServiceImagePrefetchMissing, "permission_denied", "identity_conflict", "invalid_runtime_spec", "local_image_missing", "engine_mismatch", "image_identity_mismatch", "image_platform_mismatch", networkSubnetPoolExhaustedReason:
		return true
	}
	return false
}

// CapabilityReadiness exposes a stored verdict. Read endpoints never probe or
// allocate resources. Only startup/installation owns the semantic probe.
type CapabilityReadiness interface {
	CheckAllocation() error
	InvalidateCapabilities(string)
}

var ErrRuntimeCapabilityUnavailable = errors.New("runtime_capability_unavailable")

// ErrCachedImagePlatform marks a cached image whose platform positively
// differs from the frozen one. It also wraps errdefs.ErrInvalidArgument, so
// ProvisioningReason still reports invalid_runtime_spec.
var ErrCachedImagePlatform = errors.New("cached image platform differs from frozen environment")
var ErrNetworkSubnetPoolExhausted = errors.New(networkSubnetPoolExhaustedReason)

// ErrServiceCheckTimedOut is a readiness check that ran in the running
// container and was ended by its own time limit: the service did not answer
// in time. The probe returns it as an error, so a caller that needs a verdict
// treats it as no answer by default; one that already saw the service miss
// its whole readiness bound may take it as "not ready".
var ErrServiceCheckTimedOut = errors.New("the readiness check timed out")

// ProvisioningFault records certainty at the provider boundary. A transport
// error after Create is different from a failed read before dispatch.
type ProvisioningFault struct {
	Outcome    ProvisioningOutcome
	Reason     string
	Cause      error
	RetryAfter time.Duration
}

func (e *ProvisioningFault) Error() string { return e.Reason }
func (e *ProvisioningFault) Unwrap() error { return e.Cause }

// ProvisioningMetadata joins safe provider status with the durable lifecycle.
// It contains identities/policy only, never URLs, credentials or response bodies.
type ProvisioningMetadata struct {
	SessionID, OperationID, Step string
	Generation                   int64
	Attempt                      int
	Deadline, DispatchedAt       time.Time
}
type provisioningMetadataKey struct{}

func WithProvisioningMetadata(ctx context.Context, value ProvisioningMetadata) context.Context {
	return context.WithValue(ctx, provisioningMetadataKey{}, value)
}
func ProvisioningMetadataFrom(ctx context.Context) ProvisioningMetadata {
	value, _ := ctx.Value(provisioningMetadataKey{}).(ProvisioningMetadata)
	return value
}
