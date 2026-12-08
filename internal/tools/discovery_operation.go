package tools

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type DiscoveryOperation struct {
	Operation  string `bson:"operation" json:"operation"`
	Cause      string `bson:"cause" json:"cause"`
	DurationMS int64  `bson:"duration_ms" json:"duration_ms"`
	ExitCode   *int   `bson:"exit_code,omitempty" json:"exit_code,omitempty"`
	Signal     string `bson:"signal,omitempty" json:"signal,omitempty"`
	Stderr     string `bson:"stderr,omitempty" json:"stderr,omitempty"`
}

type discoveryOperationError struct {
	Diagnostic DiscoveryOperation
	Retryable  bool
	Err        error
}

func (e *discoveryOperationError) Error() string {
	return e.Diagnostic.Operation + ": " + e.Diagnostic.Cause
}
func (e *discoveryOperationError) Unwrap() error { return e.Err }

// Persist only recognized diagnostic fragments, never arbitrary provider output.
// This deliberately redacts URLs, user paths, environment and credential values.
var discoverySafeFragments = regexp.MustCompile(`(?i)connection refused|connection reset|connection timed out|operation timed out|no such host|temporary failure in name resolution|certificate verify failed|permission denied|invalid json|unexpected end of json|too many requests|HTTP (?:status )?[45][0-9]{2}`)

func safeDiscoveryStderr(raw []byte) string {
	matches := discoverySafeFragments.FindAllString(string(raw), 16)
	if len(matches) == 0 {
		if len(raw) == 0 {
			return ""
		}
		return "[unrecognized output redacted]"
	}
	return strings.Join(matches, "; ")
}
func discoveryError(operation, cause string, err error, retryable bool) error {
	return &discoveryOperationError{Diagnostic: DiscoveryOperation{Operation: operation, Cause: cause}, Retryable: retryable, Err: err}
}
func commandDiscoveryError(ctx context.Context, operation string, started time.Time, err error, stderr []byte) error {
	d := DiscoveryOperation{Operation: "mise." + operation, Cause: "subprocess_failed", DurationMS: time.Since(started).Milliseconds(), Stderr: safeDiscoveryStderr(stderr)}
	retryable := true
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		code := exited.ExitCode()
		d.ExitCode = &code
		if status, ok := exited.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			d.Signal = status.Signal().String()
		}
	} else {
		d.Cause = "subprocess_start_failed"
		retryable = false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		d.Cause = "deadline"
		retryable = true
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		d.Cause = "canceled"
		retryable = false
	}
	return &discoveryOperationError{Diagnostic: d, Retryable: retryable, Err: err}
}

// LogValue exposes the sanitized operation snapshot as supported scalar fields.
func (d DiscoveryOperation) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("operation", d.Operation), slog.String("cause", d.Cause), slog.Int64("duration_ms", d.DurationMS), slog.String("signal", d.Signal), slog.String("stderr", d.Stderr)}
	if d.ExitCode != nil {
		attrs = append(attrs, slog.Int("exit_code", *d.ExitCode))
	}
	return slog.GroupValue(attrs...)
}
