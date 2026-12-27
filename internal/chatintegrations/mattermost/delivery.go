package mattermost

import (
	"context"
	"errors"
	"net/http"
	"time"
)

type deliveryOutcome uint8

const (
	deliveryUnconfirmed deliveryOutcome = iota
	deliveryRefused
	deliveryConfirmed
	deliveryIgnored
	deliverySkipped
	deliveryDeferred
)

type partResult struct {
	outcome   deliveryOutcome
	post      post
	err       error
	permanent bool
}

type eventResult []partResult

func (r eventResult) outcome() deliveryOutcome {
	if len(r) == 0 {
		return deliveryIgnored
	}
	return r[len(r)-1].outcome // sending stops at the first unsuccessful part
}

func (r eventResult) settled() bool {
	outcome := r.outcome()
	return outcome == deliveryConfirmed || outcome == deliveryIgnored || outcome == deliverySkipped
}

const (
	postRetryBudget = 25 * time.Second // within Mattermost's 30-second deduplication window
	postRetryMin    = 500 * time.Millisecond
	postRetryMax    = 4 * time.Second
)

// Post creation uses one pending_post_id for this part. Clean rate limits
// can defer a write past the deduplication window. Once a request may have
// committed, its original attempt fixes the deadline for every safe retry.
func deliverPart(parent context.Context, write func(context.Context, func(context.Context) error) error, send func(context.Context) (post, error)) partResult {
	ctx := parent
	uncertain := false
	for delay := postRetryMin; ; delay = min(2*delay, postRetryMax) {
		result, uncertainSince, err := writePost(ctx, write, send)
		if err == nil {
			return partResult{outcome: deliveryConfirmed, post: result}
		}
		if !uncertain && !uncertainSince.IsZero() {
			uncertain = true
			retryCtx, cancel := context.WithDeadline(parent, uncertainSince.Add(postRetryBudget))
			defer cancel()
			ctx = retryCtx
		}
		if uncertainSince.IsZero() || !wait(ctx, delay) {
			outcome := deliveryRefused
			if uncertain {
				outcome = deliveryUnconfirmed
			}
			return partResult{outcome: outcome, err: err}
		}
	}
}

func writePost(ctx context.Context, write func(context.Context, func(context.Context) error) error, send func(context.Context) (post, error)) (post, time.Time, error) {
	var result post
	var uncertainSince time.Time
	err := write(ctx, func(ctx context.Context) error {
		attemptAt := time.Now()
		response, err := send(ctx)
		result = response
		if postMayHaveSucceeded(err) {
			uncertainSince = attemptAt
		}
		return err
	})
	return result, uncertainSince, err
}

func postMayHaveSucceeded(err error) bool {
	var status statusError
	return errors.Is(err, errTransport) || errors.Is(err, errResponse) ||
		(errors.As(err, &status) && (status == http.StatusRequestTimeout || status >= 500))
}
