package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMiseDiscoveryPersistsProcessFailureWithoutSecrets(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "mise")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'connection refused https://user:SECRET@private/?token=SECRET\\n' >&2\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := (LocalMiseCommand{Binary: binary}).Run(t.Context(), []string{"ls-remote", "npm:@openai/codex"})
	f := catalogFailure(err, ServiceConfig{}.ComponentKey("tools", "codex"), time.Now())
	if f.Operation == nil || f.Operation.Operation != "mise.ls-remote" || f.Operation.ExitCode == nil || *f.Operation.ExitCode != 7 || f.Code != "subprocess_failed" || !f.Retryable {
		t.Fatalf("failure=%+v operation=%+v", f, f.Operation)
	}
	encoded, _ := json.Marshal(f.Operation)
	if strings.Contains(string(encoded), "SECRET") || strings.Contains(string(encoded), "private") || f.Operation.Stderr != "connection refused" {
		t.Fatalf("unsafe or missing diagnostic %s", encoded)
	}
}

func TestPythonFailureRetainsSpecificOutcomeAndPrivateOperation(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "mise")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'HTTP status 403 https://user:SECRET@private/?token=SECRET\\n' >&2\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := (LocalMiseCommand{Binary: binary}).Run(t.Context(), []string{"ls-remote", "core:python"})
	f := catalogFailure(err, ServiceConfig{}.ComponentKey("tools", "python"), time.Now())
	if f.Code != "upstream_rejected" || f.Retryable || f.HTTPStatus != 403 || f.Operation == nil || f.Operation.Operation != "mise.ls-remote" || f.Operation.ExitCode == nil || *f.Operation.ExitCode != 7 {
		t.Fatalf("failure=%+v operation=%+v", f, f.Operation)
	}
	encoded, _ := json.Marshal(f.Operation)
	if strings.Contains(string(encoded), "SECRET") || strings.Contains(string(encoded), "private") || f.Operation.Stderr != "HTTP status 403" {
		t.Fatalf("unsafe or missing diagnostic %s", encoded)
	}
	public, _ := json.Marshal(f)
	if strings.Contains(string(public), "operation") || strings.Contains(string(public), "stderr") {
		t.Fatalf("private operation exposed: %s", public)
	}
}

type discoveryOutputCommand struct{ list, latest string }

func (c discoveryOutputCommand) Run(_ context.Context, args []string) ([]byte, error) {
	if args[0] == "latest" {
		return []byte(c.latest), nil
	}
	return []byte(c.list), nil
}
func TestMiseDiscoveryClassifiesInvalidOutput(t *testing.T) {
	for _, tc := range []struct{ name, list, latest, cause string }{
		{"json", "invalid", "1", "invalid_json"},
		{"empty_latest", "[{\"version\":\"1\"}]", "", "invalid_latest"},
		{"mismatch", "[{\"version\":\"1\"}]", "2", "latest_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (MiseAdapter{Command: discoveryOutputCommand{tc.list, tc.latest}}).Versions(t.Context(), MiseRegistryEntry{Backend: "npm:codex"})
			f := catalogFailure(err, ComponentCatalogKey{}, time.Now())
			if f.Code != tc.cause || f.Retryable || f.Operation == nil {
				t.Fatalf("failure=%+v", f)
			}
		})
	}
}
func TestDiscoveryCancellationAndUnknownAreDistinct(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		cause string
		retry bool
	}{
		{"deadline", context.DeadlineExceeded, "deadline", true},
		{"cancel", context.Canceled, "canceled", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := commandDiscoveryError(context.Background(), "latest", time.Now(), tc.err, nil)
			f := catalogFailure(err, ComponentCatalogKey{}, time.Now())
			if f.Code != tc.cause || f.Retryable != tc.retry || !errors.Is(err, tc.err) {
				t.Fatalf("failure=%+v", f)
			}
		})
	}
	if f := catalogFailure(errors.New("secret unknown"), ComponentCatalogKey{}, time.Now()); f.Code != "discovery_unknown" {
		t.Fatalf("unknown cause invented: %+v", f)
	}
}
func TestCatalogScheduledRefreshIsSeparateFromFailedOperation(t *testing.T) {
	now := time.Now()
	r := CatalogRefresh{Phase: CatalogFailed, Generation: 4, Failures: 3, Failure: &CatalogFailure{OccurredAt: now, Retryable: true, RetryAfter: 2 * time.Hour}}
	if r.ScheduledRefreshDue(now.Add(time.Hour)) || !r.ScheduledRefreshDue(now.Add(2*time.Hour)) {
		t.Fatal("Retry-After not respected")
	}
	r.Continuation.Exact = "1"
	if !r.ScheduledRefreshDue(now.Add(3 * time.Hour)) {
		t.Fatal("legacy transient exact lookup cannot recover")
	}
	r.Continuation.Exact = ""
	r.Failure.Retryable = false
	if r.ScheduledRefreshDue(now.Add(3 * time.Hour)) {
		t.Fatal("permanent failure reopened")
	}
}

func TestMiseStdoutProtocolIsIndependentOfStderrAndSignalIsPreserved(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		signal       bool
	}{
		{"stderr_warning", "#!/bin/sh\nprintf 'warning on stderr\\n' >&2\nprintf '[{\"version\":\"1\"}]'\n", false},
		{"signal", "#!/bin/sh\nkill -TERM $$\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "mise")
			if err := os.WriteFile(binary, []byte(tc.script), 0700); err != nil {
				t.Fatal(err)
			}
			output, err := (LocalMiseCommand{Binary: binary}).Run(t.Context(), []string{"ls-remote"})
			if tc.signal {
				f := catalogFailure(err, ComponentCatalogKey{}, time.Now())
				if f.Operation == nil || f.Operation.Signal != "terminated" {
					t.Fatalf("signal lost %+v", f.Operation)
				}
			} else if err != nil || string(output) != `[{"version":"1"}]` {
				t.Fatalf("stderr corrupted JSON: %q %v", output, err)
			}
		})
	}
}
