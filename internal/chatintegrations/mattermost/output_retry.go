package mattermost

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	outputAccessProbe    = 5 * time.Minute
	outputRetryMax       = time.Minute
	archivedChannelError = "api.post.create_post.can_not_post_to_deleted.error"
)

type outputAccessLoss string

const (
	outputAccessDenied       outputAccessLoss = "the bot can no longer post in this channel (it may have been removed from it or lost permission)"
	outputAccessArchived     outputAccessLoss = "the channel is archived"
	outputAccessMissing      outputAccessLoss = "the channel no longer exists"
	outputAccessUnauthorized outputAccessLoss = "the bot could not authenticate with Mattermost"
)

func outputAccessReason(err error) outputAccessLoss {
	var membership roomMembershipError
	switch {
	case errors.Is(err, statusError(http.StatusUnauthorized)):
		return outputAccessUnauthorized
	case errors.Is(err, statusError(http.StatusForbidden)):
		return outputAccessDenied
	case errors.Is(err, statusError(http.StatusNotFound)) && errors.As(err, &membership):
		return outputAccessDenied
	case errors.Is(err, statusError(http.StatusNotFound)):
		return outputAccessMissing
	case hasPostError(err, http.StatusBadRequest, archivedChannelError):
		return outputAccessArchived
	case errors.Is(err, errRoomAccessDenied):
		return outputAccessDenied
	default:
		return ""
	}
}

// Access probes can be woken immediately. Other failures back off even when
// the channel is busy, and a provider's Retry-After cannot be bypassed by wake.
func outputRetryDelay(accessPaused bool, failures int, err error) (time.Duration, bool) {
	if accessPaused {
		delay := outputAccessProbe
		var rate delivery.RateLimited
		if errors.As(err, &rate) && rate.RetryAfter > 0 {
			return max(delay, rate.RetryAfter), false
		}
		return delay, true
	}
	var rate delivery.RateLimited
	if errors.As(err, &rate) && rate.RetryAfter > 0 {
		return rate.RetryAfter, false
	}
	base := min(time.Second<<min(failures, 6), outputRetryMax)
	jitter := base / 5
	return base - jitter + rand.N(2*jitter), false
}

func waitForOutputRetry(ctx context.Context, wake <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return ctx.Err() == nil
	case <-timer.C:
		return ctx.Err() == nil
	}
}
