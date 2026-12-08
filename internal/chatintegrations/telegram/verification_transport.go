package telegram

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"time"
)

type verificationTraceKey struct{}

func startVerificationTrace(ctx context.Context) (context.Context, *verificationTrace) {
	trace := &verificationTrace{started: time.Now()}
	ctx = context.WithValue(ctx, verificationTraceKey{}, trace)
	return httptrace.WithClientTrace(ctx, trace.hooks()), trace
}

// Build the transport once before the service creates any Telegram clients.
// Delivery and verification share its pool. Traced reads carry the
// context value that lets the selector record its decision.
func transportWithProxyTrace(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	clone := transport.Clone()
	selectProxy := clone.Proxy
	clone.Proxy = func(req *http.Request) (proxy *url.URL, err error) {
		if selectProxy != nil {
			proxy, err = selectProxy(req)
		}
		if trace, ok := req.Context().Value(verificationTraceKey{}).(*verificationTrace); ok {
			used, failed := proxy != nil && err == nil, err != nil
			trace.record(func(s *verificationSnapshot, _ time.Duration) {
				s.proxyObserved, s.proxyUsed, s.proxyFailed = true, used, failed
			})
		}
		return proxy, err
	}
	return clone
}
