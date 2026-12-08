package tools

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Private diagnostic metadata never changes the public catalog/retry contract.
// Keep only bounded request identities and typed causes, never raw errors/URLs.
type CatalogRequestDiagnostic struct {
	Operation      string `bson:"operation" json:"operation"`
	Page           int    `bson:"page" json:"page"`
	Host           string `bson:"host" json:"host"`
	Path           string `bson:"path" json:"path"`
	Cause          string `bson:"cause" json:"cause"`
	HTTPStatus     int    `bson:"http_status" json:"http_status"`
	DurationMS     int64  `bson:"duration_ms" json:"duration_ms"`
	BudgetBeforeMS int64  `bson:"budget_before_ms" json:"budget_before_ms"`
	BudgetAfterMS  int64  `bson:"budget_after_ms" json:"budget_after_ms"`
	Context        string `bson:"context" json:"context"`
}

type CatalogDiagnostic struct {
	Operation     *DiscoveryOperation        `bson:"operation,omitempty" json:"operation,omitempty"`
	CatalogID     string                     `bson:"catalog_id,omitempty" json:"catalog_id,omitempty"`
	Generation    int64                      `bson:"generation" json:"generation"`
	Component     string                     `bson:"component" json:"component"`
	Attempt       int64                      `bson:"attempt" json:"attempt"`
	Failures      int64                      `bson:"failures" json:"failures"`
	Deadline      time.Time                  `bson:"deadline" json:"deadline"`
	NextAttemptAt *time.Time                 `bson:"next_attempt_at,omitempty" json:"next_attempt_at,omitempty"`
	Context       string                     `bson:"context" json:"context"`
	ParentContext string                     `bson:"parent_context" json:"parent_context"`
	RemainingMS   int64                      `bson:"remaining_ms" json:"remaining_ms"`
	DurationMS    int64                      `bson:"duration_ms" json:"duration_ms"`
	BeforeHTTPMS  int64                      `bson:"before_http_ms" json:"before_http_ms"`
	RequestCount  int                        `bson:"request_count" json:"request_count"`
	Requests      []CatalogRequestDiagnostic `bson:"requests" json:"requests"`
}

type catalogTraceKey struct{}
type catalogTrace struct {
	started    time.Time
	diagnostic CatalogDiagnostic
}

// The transport supplies status/read phase; this observer owns safe request
// evidence and attaches failures through the existing trace/snapshot boundary.
type catalogRequestObservation struct {
	started    time.Time
	component  string
	trace      *catalogTrace
	diagnostic CatalogRequestDiagnostic
	reading    bool
}

func newCatalogRequestObservation(ctx context.Context, endpoint string, key ComponentCatalogKey, page int) *catalogRequestObservation {
	started := time.Now()
	host, path := catalogEndpoint(endpoint)
	trace, _ := ctx.Value(catalogTraceKey{}).(*catalogTrace)
	return &catalogRequestObservation{started: started, component: key.Kind + ":" + key.ID, trace: trace,
		diagnostic: CatalogRequestDiagnostic{Operation: key.Kind + ".catalog", Page: page, Host: host, Path: path, BudgetBeforeMS: catalogRemaining(ctx)}}
}

func (o *catalogRequestObservation) finish(ctx context.Context, result error) {
	o.diagnostic.DurationMS = time.Since(o.started).Milliseconds()
	o.diagnostic.BudgetAfterMS = catalogRemaining(ctx)
	o.diagnostic.Context = catalogContextState(ctx)
	o.diagnostic.Cause = catalogCause(ctx, result, o.reading)
	provider := o.projectFailure(result)
	if o.trace != nil {
		o.trace.record(ctx, o.diagnostic)
	}
	if provider != nil {
		provider.Failure.Diagnostic = o.failureSnapshot(provider.Failure.Operation)
	}
}

func (o *catalogRequestObservation) projectFailure(result error) *ProviderError {
	var provider *ProviderError
	if !errors.As(result, &provider) {
		return nil
	}
	switch {
	case provider.Failure.Code == "invalid_metadata" || provider.Failure.Code == "catalog_incomplete":
		o.diagnostic.Cause = provider.Failure.Code
	case provider.Failure.HTTPStatus != 0:
		o.diagnostic.Cause = "http_status"
	}
	provider.Failure.Operation = &DiscoveryOperation{Operation: o.diagnostic.Operation, Cause: o.diagnostic.Cause, DurationMS: o.diagnostic.DurationMS}
	return provider
}

func (o *catalogRequestObservation) failureSnapshot(operation *DiscoveryOperation) *CatalogDiagnostic {
	if o.trace != nil {
		return o.trace.snapshot()
	}
	return &CatalogDiagnostic{Component: o.component, RequestCount: 1, Requests: []CatalogRequestDiagnostic{o.diagnostic}, Operation: operation}
}

func catalogContextState(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return "canceled"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	return "active"
}
func catalogRemaining(ctx context.Context) int64 {
	if deadline, ok := ctx.Deadline(); ok {
		return max(0, time.Until(deadline).Milliseconds())
	}
	return -1
}

var safeCatalogPath = regexp.MustCompile(`^(?:/(?:releases|checksums|catalog)|/api/v4/projects/gitlab-org(?:%2[Ff]|/)cli/releases|/gitlab-org/cli/-/releases/v[0-9A-Za-z.+-]+/downloads/[0-9A-Za-z_.-]+|/@openai(?:%2[Ff]|/)codex)$`)

func catalogEndpoint(endpoint string) (string, string) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "invalid", "redacted"
	}
	host := u.Hostname()
	if len(host) > 253 || strings.ContainsAny(host, "\r\n\t ") {
		host = "redacted"
	}
	path := u.EscapedPath()
	if !safeCatalogPath.MatchString(path) {
		path = "redacted"
	}
	return host, path
}
func catalogCause(ctx context.Context, err error, reading bool) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return "cancellation"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "deadline"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	var cert x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	var verify *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	if errors.As(err, &cert) || errors.As(err, &invalid) || errors.As(err, &host) || errors.As(err, &verify) || errors.As(err, &record) {
		return "tls"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "connection_reset"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "connection_refused"
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "timeout"
	}
	if errors.Is(err, ErrMetadataTooLarge) {
		return "body_too_large"
	}
	if reading {
		return "interrupted_body"
	}
	return "transport"
}
func (t *catalogTrace) record(ctx context.Context, d CatalogRequestDiagnostic) {
	if t.diagnostic.RequestCount == 0 {
		t.diagnostic.BeforeHTTPMS = max(0, time.Since(t.started).Milliseconds()-d.DurationMS)
	}
	t.diagnostic.RequestCount++
	// Last 32 requests identify a failed tail without unbounded pagination logs.
	if len(t.diagnostic.Requests) == 32 {
		t.diagnostic.Requests = t.diagnostic.Requests[1:]
	}
	t.diagnostic.Requests = append(t.diagnostic.Requests, d)
	t.diagnostic.Context = catalogContextState(ctx)
	t.diagnostic.RemainingMS = catalogRemaining(ctx)
	t.diagnostic.DurationMS = time.Since(t.started).Milliseconds()
}
func (t *catalogTrace) snapshot() *CatalogDiagnostic {
	d := t.diagnostic
	d.Requests = append([]CatalogRequestDiagnostic(nil), d.Requests...)
	return &d
}
func logCatalogDiagnostic(t *catalogTrace) {
	d := t.diagnostic
	attrs := []any{"catalog_id", d.CatalogID, "generation", d.Generation, "catalog_component", d.Component, "attempt", d.Attempt, "failures", d.Failures, "deadline", d.Deadline, "context", d.Context, "parent_context", d.ParentContext, "remaining_ms", d.RemainingMS, "duration_ms", d.DurationMS, "before_http_ms", d.BeforeHTTPMS, "request_count", d.RequestCount}
	if d.Operation != nil {
		attrs = append(attrs, "operation_diagnostic", d.Operation)
	}
	if d.NextAttemptAt != nil {
		attrs = append(attrs, "next_attempt_at", *d.NextAttemptAt)
	}
	slog.Info("component discovery diagnostic", attrs...)
	for _, r := range d.Requests {
		fields := append([]any(nil), attrs...)
		fields = append(fields, "operation", r.Operation, "page", r.Page, "host", r.Host, "path", r.Path, "cause", r.Cause, "http_status", r.HTTPStatus, "request_duration_ms", r.DurationMS, "budget_before_ms", r.BudgetBeforeMS, "budget_after_ms", r.BudgetAfterMS, "request_context", r.Context)
		slog.Info("component discovery request", fields...)
	}
}

func (p *HTTPProvider) readCatalog(ctx context.Context, endpoint, operation string, page int, maxBytes int64, readBodies ...func(io.Reader) ([]byte, error)) (body []byte, header http.Header, resultErr error) {
	started := time.Now()
	host, path := catalogEndpoint(endpoint)
	d := CatalogRequestDiagnostic{Operation: operation, Page: page, Host: host, Path: path, BudgetBeforeMS: catalogRemaining(ctx)}
	reading, rejectedStatus := false, false
	defer func() {
		d.DurationMS = time.Since(started).Milliseconds()
		d.BudgetAfterMS = catalogRemaining(ctx)
		d.Context = catalogContextState(ctx)
		d.Cause = catalogCause(ctx, resultErr, reading)
		var metadata *ProviderError
		if errors.As(resultErr, &metadata) && metadata.Failure.Code == "invalid_metadata" {
			d.Cause = "invalid_metadata"
		}
		if rejectedStatus {
			d.Cause = "http_status"
		}
		trace, _ := ctx.Value(catalogTraceKey{}).(*catalogTrace)
		if trace != nil {
			trace.record(ctx, d)
		}
		if resultErr != nil {
			var typed *ProviderError
			if !errors.As(resultErr, &typed) {
				if errors.Is(resultErr, ErrMetadataTooLarge) {
					typed = metadataError(ServiceConfig{}.ComponentKey("tools", p.tool), page, "catalog_incomplete", false).(*ProviderError)
					typed.Err = resultErr
				} else {
					typed = providerCatalogTransport(p.tool, resultErr).(*ProviderError)
				}
			}
			typed.Failure.Page = page
			typed.Failure.HTTPStatus = d.HTTPStatus
			if trace != nil {
				typed.Failure.Diagnostic = trace.snapshot()
			} else {
				typed.Failure.Diagnostic = &CatalogDiagnostic{Component: "tools:" + p.tool, RequestCount: 1, Requests: []CatalogRequestDiagnostic{d}, Context: catalogContextState(ctx), RemainingMS: catalogRemaining(ctx)}
			}
			resultErr = typed
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := p.client.Do(req)
	if response != nil {
		d.HTTPStatus = response.StatusCode
	}
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	d.HTTPStatus = response.StatusCode
	if response.StatusCode != http.StatusOK {
		rejectedStatus = true
		return nil, response.Header, catalogHTTPFailure(response, ServiceConfig{}.ComponentKey("tools", p.tool), page)
	}
	reading = true
	if len(readBodies) != 0 {
		body, err = readBodies[0](response.Body)
	} else {
		body, err = readBoundedBody(response.Body, maxBytes)
	}
	return body, response.Header, err
}
