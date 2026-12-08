package docker

import (
	"context"
	"errors"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type retryHintKey struct{}
type retryHint struct {
	mu    sync.Mutex
	delay time.Duration
}

// The hint belongs to a single operation context, never to the shared client.
func providerAttempt(ctx context.Context) (context.Context, func(error) error) {
	hint := &retryHint{}
	return context.WithValue(ctx, retryHintKey{}, hint), func(err error) error {
		if err == nil {
			return nil
		}
		hint.mu.Lock()
		delay := hint.delay
		hint.mu.Unlock()
		if delay <= 0 {
			return err
		}
		var existing *appRuntime.ProvisioningFault
		if errors.As(err, &existing) {
			copy := *existing
			copy.RetryAfter = delay
			return &copy
		}
		return &appRuntime.ProvisioningFault{Reason: appRuntime.ProvisioningReason(err), Cause: err, RetryAfter: delay}
	}
}
func captureRetryAfter(response *http.Response) {
	if response.Request == nil || (response.StatusCode != 429 && response.StatusCode < 500) {
		return
	}
	hint, ok := response.Request.Context().Value(retryHintKey{}).(*retryHint)
	if !ok {
		return
	}
	value := response.Header.Get("Retry-After")
	var delay time.Duration
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 && seconds <= 86400 {
		delay = time.Duration(seconds) * time.Second
	} else if deadline, err := http.ParseTime(value); err == nil {
		delay = time.Until(deadline)
	}
	if delay > time.Minute {
		delay = time.Minute
	}
	if delay > 0 {
		hint.mu.Lock()
		hint.delay = delay
		hint.mu.Unlock()
	}
}

func safeDockerPath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) > 0 && strings.HasPrefix(parts[0], "v1.") {
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return "/"
	}
	switch parts[0] {
	case "containers", "networks", "volumes", "images", "exec":
		result := "/" + parts[0]
		if len(parts) == 1 {
			return result
		}
		if parts[1] == "create" || parts[1] == "json" {
			return result + "/" + parts[1]
		}
		result += "/{identity}"
		if len(parts) > 2 {
			switch parts[len(parts)-1] {
			case "json", "start", "stop", "exec", "archive", "attach", "resize", "wait", "kill", "logs", "rename", "update", "stats":
				result += "/" + parts[len(parts)-1]
			}
		}
		return result
	case "_ping", "info", "version", "events":
		return "/" + parts[0]
	}
	return "/other"
}
