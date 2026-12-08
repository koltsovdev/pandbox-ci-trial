package mattermost

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestOutputRetryWaitsForFiveMinutesOrAChannelPost(t *testing.T) {
	for _, trigger := range []string{"timer", "post", "cancel"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				wake := make(chan struct{}, 1)
				done := make(chan bool, 1)
				delay, canWake := outputRetryDelay(true, 1, statusError(http.StatusForbidden))
				if !canWake || delay != 5*time.Minute {
					t.Fatalf("access retry: delay=%s wake=%t", delay, canWake)
				}
				started := time.Now()
				go func() { done <- waitForOutputRetry(ctx, wake, delay) }()
				time.Sleep(time.Second)
				select {
				case <-done:
					t.Fatal("access retry did not wait")
				default:
				}
				wantElapsed := time.Second
				switch trigger {
				case "post":
					wake <- struct{}{}
				case "cancel":
					cancel()
				default:
					wantElapsed = 5 * time.Minute
				}
				if got := <-done; got != (trigger != "cancel") || time.Since(started) != wantElapsed {
					t.Fatalf("retry=%t elapsed=%s", got, time.Since(started))
				}
			})
		})
	}
}

func TestOutputRetryHonorsProviderRetryAfter(t *testing.T) {
	wait := rateLimitError{wait: 6 * time.Minute}
	for _, paused := range []bool{false, true} {
		if delay, canWake := outputRetryDelay(paused, 1, wait); delay != wait.wait || canWake {
			t.Fatalf("paused=%t retry=%s wake=%t", paused, delay, canWake)
		}
	}
}
