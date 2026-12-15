package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

var serviceExactVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}$`)

type ServiceImageResolver struct {
	Client            *http.Client
	Endpoint          string
	EnsureImage       func(context.Context, string, string) (string, error)
	EnsureCachedImage func(context.Context, string, string) (string, error)
}

type dockerHubTag struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Images []struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Digest       string `json:"digest"`
	} `json:"images"`
}

// Materialize only the immutable resolved index. This is safe to repeat after
// local Docker cache eviction and cannot drift to a new tag.
func (r ServiceImageResolver) Materialize(ctx context.Context, manifest environment.Service, platform string) error {
	if r.EnsureImage == nil {
		return errors.New("service image materializer unavailable")
	}
	_, err := r.EnsureImage(ctx, manifest.Image, platform)
	if err != nil {
		var fault *appRuntime.ProvisioningFault
		evidence := err
		if errors.As(err, &fault) && fault.Cause != nil {
			evidence = fault.Cause
		}
		if fault != nil && (fault.Reason == appRuntime.RegistryCredentialsInvalid || fault.Reason == appRuntime.RegistryCredentialsMissing) {
			message := "The configured Docker credentials cannot be used for the service image."
			if fault.Reason == appRuntime.RegistryCredentialsMissing {
				message = "The configured Docker credentials do not cover the service image registry."
			}
			return &ClassifiedError{Class: FailureConfiguration, Code: fault.Reason, Stage: "service_images", Message: message, Details: evidence.Error(), Err: fmt.Errorf("%w: %s", err, evidence)}
		}
		output := []byte(evidence.Error())
		if registryRateLimited(err, output) {
			failure := &ClassifiedError{Class: FailureInfrastructure, Code: ServiceRegistryRateLimited, Stage: "service_images",
				Source: serviceImageSource, Message: "The service image registry is limiting downloads.", Err: err}
			if fault != nil {
				failure.RetryAfter = fault.RetryAfter
			}
			return failure
		}
		if retryableMiseHTTP(miseHTTPCode(output)) || errors.Is(ctx.Err(), context.DeadlineExceeded) || fault != nil && fault.RetryAfter > 0 {
			failure := &ClassifiedError{Class: FailureInfrastructure, Code: serviceRegistryUnavailable, Stage: "service_images",
				Source: serviceImageSource, Message: "The service image registry is unavailable.", Err: err}
			if fault != nil {
				failure.RetryAfter = fault.RetryAfter
			}
			return failure
		}
		return classifyUpstreamCommand(err, output, "service_images", serviceImageSource, ctx.Err())
	}
	return nil
}

// registryRateLimited is an explicit limit for the whole registry: the Engine
// answered 429, or relayed the distribution error code TOOMANYREQUESTS while
// streaming the pull.
func registryRateLimited(err error, output []byte) bool {
	return errdefs.IsResourceExhausted(err) || miseHTTPCode(output) == http.StatusTooManyRequests ||
		bytes.Contains(bytes.ToLower(output), []byte("toomanyrequests"))
}

// A sibling registry wait must never prevent use of cached immutable images.
func (r ServiceImageResolver) MaterializeCached(ctx context.Context, service environment.Service, platform string) error {
	if r.EnsureCachedImage == nil {
		return errors.New("cached service image materializer unavailable")
	}
	_, err := r.EnsureCachedImage(ctx, service.Image, platform)
	return err
}
