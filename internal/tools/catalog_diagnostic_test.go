package tools

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"github.com/koltsovdev/pandbox/internal/observability"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type diagnosticBodyError struct{}

func (diagnosticBodyError) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (diagnosticBodyError) Close() error             { return nil }

func TestCatalogRequestDiagnosticsClassifyWithoutLeakingErrors(t *testing.T) {
	for _, tc := range []struct {
		name, cause string
		err         error
		body        bool
		context     func() (context.Context, context.CancelFunc)
	}{
		{name: "canceled", cause: "cancellation", err: context.Canceled, context: func() (context.Context, context.CancelFunc) {
			ctx, c := context.WithCancel(t.Context())
			c()
			return ctx, c
		}},
		{name: "deadline", cause: "deadline", err: context.DeadlineExceeded, context: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		}},
		{name: "dns", cause: "dns", err: &net.DNSError{Err: "private-secret", Name: "private-secret", IsNotFound: true}},
		{name: "tls", cause: "tls", err: x509.UnknownAuthorityError{}},
		{name: "reset", cause: "connection_reset", err: syscall.ECONNRESET},
		{name: "request_timeout", cause: "timeout", err: context.DeadlineExceeded},
		{name: "timeout", cause: "timeout", err: &net.DNSError{Err: "private-secret", IsTimeout: true}},
		{name: "body", cause: "interrupted_body", body: true},
		{name: "other", cause: "transport", err: errors.New("private-secret")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cancel := func() {}
			if tc.context != nil {
				ctx, cancel = tc.context()
			}
			defer cancel()
			p := NewGitLabCLIProviderForPlatform("https://user:private-secret@example.com/releases?token=private-secret", "linux/amd64").(*HTTPProvider)
			p.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.body {
					return &http.Response{StatusCode: 200, Body: diagnosticBodyError{}, Header: make(http.Header)}, nil
				}
				return nil, tc.err
			})}
			_, _, err := p.Discover(ctx)
			var typed *ProviderError
			if !errors.As(err, &typed) || typed.Failure.Diagnostic == nil {
				t.Fatalf("missing diagnostic: %v", err)
			}
			d := typed.Failure.Diagnostic.Requests[0]
			want := tc.cause
			if tc.name == "timeout" {
				want = "dns"
			} // DNS has a distinct typed origin, including DNS timeout.
			if d.Cause != want || d.Operation != "catalog_page" || d.Page != 1 || d.Host != "example.com" || d.Path != "/releases" {
				t.Fatalf("diagnostic=%+v", d)
			}
			if tc.body && d.HTTPStatus != 200 {
				t.Fatalf("lost received status: %+v", d)
			}
			data, _ := json.Marshal(typed.Failure.Diagnostic)
			if strings.Contains(string(data), "private-secret") {
				t.Fatalf("secret in diagnostic: %s", data)
			}
			failure := catalogFailure(err, ServiceConfig{}.ComponentKey("tools", "gitlab-cli"), time.Now())
			encoded, err := bson.Marshal(failure)
			if err != nil {
				t.Fatal(err)
			}
			var restored CatalogFailure
			if err := bson.Unmarshal(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			if restored.Diagnostic == nil || restored.Diagnostic.Requests[0].Cause != want {
				t.Fatal("diagnostic lost at durable boundary")
			}
			wire, _ := json.Marshal(failure)
			if strings.Contains(string(wire), "diagnostic") {
				t.Fatalf("private diagnostic changed public wire: %s", wire)
			}
		})
	}
}

func TestCatalogEndpointRedactsUnrecognizedPathsAndQuery(t *testing.T) {
	for _, endpoint := range []string{"https://user:secret@example.com/private-secret?token=secret", "https://example.com/checksums/secret", "https://example.com/releases/secret"} {
		host, path := catalogEndpoint(endpoint)
		if host != "example.com" || path != "redacted" {
			t.Fatalf("unsafe endpoint: %s %s", host, path)
		}
	}
}

func TestCatalogWorkerPersistsBoundedRequestBudgetAndAttempt(t *testing.T) {
	repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "glab", Backend: "gitlab:gitlab-org/cli"}}}}}
	p := NewGitLabCLIProviderForPlatform("https://example.com/releases", "linux/amd64").(*HTTPProvider)
	p.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, syscall.ECONNRESET })}
	now := time.Now().UTC()
	w := &Worker{repository: repo, providers: []ReleaseProvider{p}, config: WorkerConfig{Mise: &MiseAdapter{Command: targetMiseCommand{}}}, now: time.Now}
	claim := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("tools", "gitlab-cli"), Refresh: CatalogRefresh{Attempts: 2, Failures: 1, Deadline: now.Add(time.Minute)}}
	w.discoverComponent(t.Context(), claim)
	if len(repo.chunks) != 1 || repo.chunks[0].Failure == nil {
		t.Fatal("missing durable failure")
	}
	d := repo.chunks[0].Failure.Diagnostic
	if d == nil || d.Attempt != 2 || d.Failures != 1 || !d.Deadline.Equal(claim.Refresh.Deadline) || d.Requests[0].BudgetBeforeMS <= 0 || d.Requests[0].Cause != "connection_reset" {
		t.Fatalf("diagnostic=%+v", d)
	}
	trace := &catalogTrace{started: time.Now()}
	for range 100 {
		trace.record(t.Context(), CatalogRequestDiagnostic{Operation: "checksum"})
	}
	if trace.diagnostic.RequestCount != 100 || len(trace.diagnostic.Requests) != 32 {
		t.Fatal("unbounded diagnostics")
	}
}

func TestCatalogDiagnosticSurvivesProductionLogSanitizer(t *testing.T) {
	var output strings.Builder
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	exitCode := 7
	trace := &catalogTrace{started: time.Now(), diagnostic: CatalogDiagnostic{Component: "tools:gitlab-cli", Attempt: 3, Failures: 2, Operation: &DiscoveryOperation{Operation: "mise.latest", Cause: "subprocess_failed", DurationMS: 123, ExitCode: &exitCode, Signal: "terminated", Stderr: "connection refused"}}}
	for range 32 {
		trace.record(t.Context(), CatalogRequestDiagnostic{Operation: "checksum", Host: "gitlab.com", Path: "/checksums", Cause: "deadline"})
	}
	logCatalogDiagnostic(trace)
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["operation_diagnostic_operation"] != "mise.latest" || record["operation_diagnostic_cause"] != "subprocess_failed" || record["operation_diagnostic_exit_code"] != float64(7) || record["operation_diagnostic_signal"] != "terminated" || record["operation_diagnostic_stderr"] != "connection refused" {
			t.Fatalf("subprocess diagnostic lost through production handler: %+v", record)
		}
		if record["msg"] == "component discovery request" {
			count++
			if record["operation"] != "checksum" || record["cause"] != "deadline" {
				t.Fatalf("request lost through production handler: %+v", record)
			}
		}
	}
	if count != 32 {
		t.Fatalf("retained requests=%d, want 32; production handler truncates opaque strings", count)
	}
}

func TestBrowserAndServiceWorkerPreserveTypedDiscoveryCause(t *testing.T) {
	for _, family := range []string{"browser", "services"} {
		t.Run(family, func(t *testing.T) {
			for _, failure := range []struct {
				name  string
				cause string
				err   error
				body  bool
			}{
				{name: "dns", cause: "dns", err: &net.DNSError{Err: "PRIVATE_SENTINEL", Name: "private.invalid"}},
				{name: "tls", cause: "tls", err: x509.UnknownAuthorityError{}},
				{name: "reset", cause: "connection_reset", err: syscall.ECONNRESET},
				{name: "body", cause: "interrupted_body", body: true},
			} {
				t.Run(failure.name, func(t *testing.T) {
					client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						if failure.body {
							return &http.Response{StatusCode: 200, Body: diagnosticBodyError{}, Header: make(http.Header)}, nil
						}
						return nil, failure.err
					})}
					repo := &targetChunkRepository{}
					config := WorkerConfig{Browser: PlaywrightBrowserAdapter{Client: client, Registry: "https://registry.invalid"}, ServiceImages: ServiceImageResolver{Client: client, Endpoint: "https://registry.invalid"}}
					worker := &Worker{repository: repo, config: config, now: time.Now}
					id := "playwright-chromium"
					if family == "services" {
						id = "mongo"
					}
					worker.discoverComponent(t.Context(), ComponentCatalog{Key: ServiceConfig{Platform: "linux/amd64"}.ComponentKey(family, id), Refresh: CatalogRefresh{Deadline: time.Now().Add(time.Minute)}})
					if len(repo.chunks) != 1 || repo.chunks[0].Failure == nil {
						t.Fatal("missing durable failure")
					}
					stored := repo.chunks[0].Failure
					if stored.Operation == nil || stored.Operation.Cause != failure.cause || stored.Diagnostic == nil || stored.Diagnostic.RequestCount != 1 || stored.Diagnostic.Requests[0].Cause != failure.cause {
						t.Fatalf("typed origin lost: %+v", stored)
					}
					raw, _ := bson.Marshal(stored)
					var restored CatalogFailure
					if err := bson.Unmarshal(raw, &restored); err != nil || restored.Operation == nil || restored.Operation.Cause != failure.cause {
						t.Fatal("operation lost at persistence boundary", err)
					}
					if strings.Contains(string(raw), "PRIVATE_SENTINEL") || strings.Contains(string(raw), "private.invalid") {
						t.Fatal("raw transport details escaped sanitizer")
					}
				})
			}
		})
	}
}
