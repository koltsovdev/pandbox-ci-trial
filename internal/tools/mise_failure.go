package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	MisePinnedVersion      = miseInstallerVersion
	miseFailureDependency  = "dependency_missing"
	miseFailureLaunch      = "launch_failed"
	miseFailureTimeout     = "timed_out"
	miseFailureCommand     = "command_failed"
	miseFailureResponse    = "invalid_response"
	miseFailureUpstream    = "upstream_failed"
	miseFailureUnsupported = "unsupported_selection"
	miseFailureNoBuild     = "no_platform_build"
)

func miseFailureLogAttrs(err error) []any {
	var failure *MiseCommandError
	if !errors.As(err, &failure) {
		return nil
	}
	attrs := []any{}
	if failure.Dependency != "" {
		attrs = append(attrs, "dependency", failure.Dependency)
	}
	if failure.ExitCode != nil {
		attrs = append(attrs, "exit_code", *failure.ExitCode)
	}
	if failure.Signal != "" {
		attrs = append(attrs, "signal", failure.Signal)
	}
	if failure.TimedOut {
		attrs = append(attrs, "timed_out", true)
	}
	if failure.Version != "" {
		attrs = append(attrs, "selected_version", failure.Version)
	}
	if failure.TargetPlatform != "" {
		attrs = append(attrs, "target_platform", failure.TargetPlatform)
	}
	return attrs
}

// MiseCommandError carries approved command facts without retaining command
// output. Its wrapped cause remains available to errors.Is and errors.As.
type MiseCommandError struct {
	Stage          string
	Backend        string
	Kind           string
	Dependency     string
	Version        string
	TargetPlatform string
	LockIssue      string // Fixed code from frozen lock validation.
	ExitCode       *int
	Signal         string
	TimedOut       bool
	HTTPStatus     int
	Transient      bool
	Source         string
	Err            error
}

func (e *MiseCommandError) Error() string {
	if e.Dependency != "" {
		return fmt.Sprintf("mise %s requires local dependency %s", e.Stage, e.Dependency)
	}
	if e.TimedOut {
		return fmt.Sprintf("mise %s command timed out", e.Stage)
	}
	if e.Kind == miseFailureResponse {
		return fmt.Sprintf("mise returned an invalid response during %s", e.Stage)
	}
	if e.Kind == miseFailureUnsupported {
		return "mise has no verified Python artifact for the selected target platform"
	}
	if e.Kind == miseFailureNoBuild {
		return "mise found no Python build for the selected target platform"
	}
	return fmt.Sprintf("mise %s command failed", e.Stage)
}

func (e *MiseCommandError) Unwrap() error { return e.Err }

var miseHTTPStatus = regexp.MustCompile(`(?i)\b(?:http(?:/[0-9.]+)?\s+|status(?:\s+code)?[:= ]+|HTTP status (?:client|server) error \()\s*([1-5][0-9]{2})\b`)

func miseHTTPCode(stderr []byte) int {
	if match := miseHTTPStatus.FindSubmatch(stderr); len(match) == 2 {
		status, _ := strconv.Atoi(string(match[1]))
		return status
	}
	return 0
}

func retryableMiseHTTP(status int) bool {
	return status == 429 || status >= 500
}

func miseContextError(stage, backend string, err error) *MiseCommandError {
	timedOut := errors.Is(err, context.DeadlineExceeded)
	kind := "cancelled"
	if timedOut {
		kind = miseFailureTimeout
	}
	return &MiseCommandError{Stage: stage, Backend: backend, Kind: kind, TimedOut: timedOut, Err: err}
}

// miseNetworkFailures are the phrases of a request that got no answer.
var miseNetworkFailures = []string{"error sending request", "timed out", "temporary failure in name resolution", "connection refused", "connection reset", "network is unreachable"}

func miseNetworkFailure(text string) bool {
	lower := strings.ToLower(text)
	return slices.ContainsFunc(miseNetworkFailures, func(phrase string) bool { return strings.Contains(lower, phrase) })
}

func classifyMiseProcessError(stage, backend string, err error, stderr []byte) *MiseCommandError {
	failure := &MiseCommandError{Stage: stage, Backend: backend, Kind: miseFailureCommand, Err: err}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitCode()
		failure.ExitCode = &code
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			failure.Signal = status.Signal().String()
		}
		text := string(stderr)
		if backend == "core:python" && knownPythonBuildExecutionDenied(text) {
			failure.Kind = miseFailureLaunch
			failure.Dependency = "python-build"
			return failure
		}
		if backend == "core:python" && code == 127 && knownMissingBashDiagnostic(text) {
			failure.Kind = miseFailureDependency
			failure.Dependency = "bash"
			return failure
		}
		if status := miseHTTPCode(stderr); status != 0 {
			failure.HTTPStatus = status
			failure.Transient = retryableMiseHTTP(status)
			failure.Kind = miseFailureUpstream
		}
		if miseNetworkFailure(text) {
			failure.Transient = true
		}
		if failure.Transient {
			failure.Kind = miseFailureUpstream
			failure.Source = miseUpstreamSource(stderr)
		}
		return failure
	}
	var pathError *os.PathError
	if errors.As(err, &pathError) && (errors.Is(pathError.Err, os.ErrPermission) || errors.Is(pathError.Err, syscall.EACCES)) {
		failure.Kind = miseFailureLaunch
		failure.Dependency = "mise"
		return failure
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EACCES) {
		failure.Kind = miseFailureLaunch
		failure.Dependency = "mise"
	}
	return failure
}

func knownPythonBuildExecutionDenied(stderr string) bool {
	return strings.Contains(stderr, "failed to execute command:") &&
		strings.Contains(stderr, "python-build") &&
		strings.Contains(stderr, "Permission denied (os error 13)")
}

func knownMissingBashDiagnostic(stderr string) bool {
	return strings.Contains(stderr, "env: can't execute 'bash': No such file or directory") ||
		strings.Contains(stderr, `env: can't execute "bash": No such file or directory`) ||
		strings.Contains(stderr, "/usr/bin/env: bash: No such file or directory")
}

func invalidMiseResponse(stage, backend string, err error) error {
	return &MiseCommandError{Stage: stage, Backend: backend, Kind: miseFailureResponse, Err: err}
}

func miseUpstreamSource(output []byte) string {
	lines := strings.Split(strings.ToLower(string(output)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !buildxDependencyFailure([]byte(line)) {
			continue
		}
		switch {
		case strings.Contains(line, "registry.npmjs.org"):
			return browserLockSource
		case strings.Contains(line, "registry-1.docker.io") || strings.Contains(line, "auth.docker.io"):
			return serviceImageSource
		case strings.Contains(line, "go.dev") || strings.Contains(line, "golang.org"):
			return "Go releases"
		case strings.Contains(line, "python.org"):
			return "Python releases"
		case strings.Contains(line, "github.com") || strings.Contains(line, "githubusercontent.com"):
			return "GitHub releases"
		}
	}
	return ""
}
