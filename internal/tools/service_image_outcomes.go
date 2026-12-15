package tools

import (
	"errors"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (e *serviceImageEntry) observe(state, code, reason string, next *time.Time, now time.Time) {
	e.observation.State, e.observation.ReasonCode, e.observation.Reason = state, code, reason
	e.observation.NextAttemptAt, e.observation.ObservedAt = next, now
}

func (e *serviceImageEntry) succeed(now time.Time) {
	e.failures, e.due = 0, now.Add(serviceImageRecheck)
	e.observe(ServiceImageAvailable, "", "", nil, now)
}

// fail paces the next inspection of this digest. A blocked image is rechecked
// on the same schedule, since an operator may fix the cause without a restart,
// but only a waiting image shows that time as its next attempt.
func (e *serviceImageEntry) fail(now time.Time, code, reason string, retryAfter time.Duration, blocked bool) {
	e.failures++
	e.due = now.Add(UpstreamRetryDelay(e.failures, retryAfter))
	if blocked {
		e.observe(ServiceImageBlocked, code, reason, nil, now)
		return
	}
	next := e.due
	e.observe(ServiceImageWaiting, code, reason, &next, now)
}

func (s *serviceImagePrefetch) registryWaiting(now time.Time) bool {
	return now.Before(s.registryWait)
}

// postpone marks the missing images that wait for the registry, not for a
// failure of their own. They are inspected again by the end of the wait, or
// sooner, in case another path has put them on the Engine.
func (s *serviceImagePrefetch) postpone(missing []serviceImageNeed, now time.Time) {
	if !s.registryWaiting(now) {
		return
	}
	next := s.registryWait
	for _, need := range missing {
		entry := s.entries[need.key]
		entry.due = now.Add(min(next.Sub(now), serviceImageRecheck))
		entry.observe(ServiceImageWaiting, serviceRegistryWait, "The service image registry asked to wait before the next download.", &next, now)
	}
}

// classifyServiceImageFailure keeps only codes and fixed messages; provider
// text, paths and credentials never reach the report.
func classifyServiceImageFailure(err error) (code, reason string, retryAfter time.Duration, blocked bool) {
	if errors.Is(err, appRuntime.ErrCachedImagePlatform) {
		return serviceImagePlatformCode, "The Docker Engine has this service image for another platform.", 0, true
	}
	var classified *ClassifiedError
	if errors.As(err, &classified) && classified.Class == FailureConfiguration && classified.Code != "" {
		return classified.Code, classified.Message, 0, true
	}
	if appRuntime.PermanentProvisioningError(err) {
		code = appRuntime.ProvisioningReason(err)
		if code == "permission_denied" {
			return code, "The Docker Engine refused the service image download.", 0, true
		}
		return code, "The service image cannot be used on this installation.", 0, true
	}
	if classified != nil && (classified.Code == serviceRegistryUnavailable || classified.Code == ServiceRegistryRateLimited) {
		return classified.Code, classified.Message, classified.RetryAfter, false
	}
	// The shared command classifier describes image builds; its other codes
	// are not service image causes.
	return serviceImageUnavailableCode, "The service image could not be downloaded.", 0, false
}

func (s *serviceImagePrefetch) snapshot() []ServiceImageObservation {
	images := make([]ServiceImageObservation, 0, min(len(s.order), ServiceImageReportLimit))
	for _, key := range s.order {
		if len(images) == ServiceImageReportLimit {
			break
		}
		images = append(images, s.entries[key].observation)
	}
	return images
}

func sameServiceImageObservation(a, b ServiceImageObservation) bool {
	a.ObservedAt, b.ObservedAt = time.Time{}, time.Time{}
	sameNext := a.NextAttemptAt == nil && b.NextAttemptAt == nil ||
		a.NextAttemptAt != nil && b.NextAttemptAt != nil && a.NextAttemptAt.Equal(*b.NextAttemptAt)
	a.NextAttemptAt, b.NextAttemptAt = nil, nil
	return sameNext && a == b
}
