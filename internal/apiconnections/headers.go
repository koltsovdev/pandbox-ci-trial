package apiconnections

import (
	"crypto/tls"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
)

func cleanHeaders(input http.Header) http.Header {
	result := http.Header{}
	for key, values := range input {
		for _, value := range values {
			result.Add(key, value)
		}
	}
	for _, value := range result.Values("Connection") {
		for _, key := range strings.Split(value, ",") {
			result.Del(strings.TrimSpace(key))
		}
	}
	for key := range result {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-forwarded-") || strings.HasPrefix(lower, "x-pandbox-") || strings.HasPrefix(lower, "proxy-") {
			result.Del(key)
		}
	}
	for _, key := range []string{"Host", "Connection", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade", "Forwarded", "Via", "X-Real-IP", "True-Client-IP", "CF-Connecting-IP", "X-Original-URL", "X-Rewrite-URL", "X-Original-Host", "Content-Length", "Accept-Encoding", "Cookie", "Set-Cookie", "Expect"} {
		result.Del(key)
	}
	return result
}
func prepareHeaders(request *http.Request, input http.Header, token string) ([]string, error) {
	canonical := http.Header{}
	for key, values := range input {
		if !validHeaderName(key) {
			return nil, invalidHeader("")
		}
		for _, value := range values {
			if strings.IndexFunc(value, func(r rune) bool { return r == 127 || r < 32 && r != 9 }) >= 0 {
				return nil, invalidHeader(key)
			}
			canonical.Add(key, value)
		}
	}
	if len(canonical.Values("Authorization")) > 1 {
		return nil, invalidHeader("Authorization")
	}
	cleaned := cleanHeaders(canonical)
	// Secret substitution cannot target routing, forwarding or framing fields.
	for key, values := range canonical {
		if _, ok := cleaned[key]; !ok {
			for _, value := range values {
				if strings.Contains(value, "{{") || strings.Contains(value, "${TOKEN") {
					return nil, invalidHeader(key)
				}
			}
		}
	}
	secrets := []string{token}
	for key, values := range cleaned {
		if strings.ContainsAny(key, "{}$") {
			return nil, invalidHeader(key)
		}
		for _, value := range values {
			materialized := value
			if key == "Authorization" && basicScheme(value) {
				probe := &http.Request{Header: http.Header{"Authorization": {strings.TrimSpace(value)}}}
				user, password, ok := probe.BasicAuth()
				if !ok {
					return nil, errInvalidBasicAuth
				}
				if invalidTemplate(user) || invalidTemplate(password) {
					return nil, invalidHeader(key)
				}
				var err error
				user, err = replaceHeaderToken(user, token)
				if err != nil {
					return nil, err
				}
				password, err = replaceHeaderToken(password, token)
				if err != nil {
					return nil, err
				}
				if base64.StdEncoding.EncodedLen(len(user)+len(password)+1)+len("Basic ")+len(key)+4 > MaxHeaderBytes {
					return nil, errSizeExceeded
				}
				if strings.Contains(user, ":") {
					return nil, invalidHeader(key)
				}
				probe.SetBasicAuth(user, password)
				materialized = probe.Header.Get("Authorization")
				secrets = append(secrets, base64.StdEncoding.EncodeToString([]byte(user+":"+password)), user+":"+password)
			} else {
				if invalidTemplate(value) {
					return nil, invalidHeader(key)
				}
				var err error
				materialized, err = replaceHeaderToken(value, token)
				if err != nil {
					return nil, err
				}
			}
			if headerSize(request.Header)+len(key)+len(materialized)+4 > MaxHeaderBytes {
				return nil, errSizeExceeded
			}
			if materialized != value || key == "Authorization" {
				secrets = append(secrets, materialized)
			}
			request.Header.Add(key, materialized)
		}
	}
	// net/http validates field syntax and control bytes without issuing a request.
	probe := request.Clone(request.Context())
	probe.Body = nil
	probe.ContentLength = 0
	if err := probe.Write(io.Discard); err != nil {
		return nil, ErrInvalid
	}
	return secrets, nil
}

// basicScheme recognizes the Basic scheme in any case, with or without
// credentials, so a bare "Basic" gets invalid_basic_auth before dispatch.
func basicScheme(value string) bool {
	scheme, _, _ := strings.Cut(strings.TrimSpace(value), " ")
	return strings.EqualFold(scheme, "basic")
}
func invalidTemplate(s string) bool {
	rest := strings.ReplaceAll(s, "{{TOKEN}}", "")
	return strings.Contains(rest, "{{") || strings.Contains(rest, "}}") || strings.Contains(rest, "${TOKEN")
}

type phaseTracker struct {
	mu    sync.Mutex
	stage string
	trace *httptrace.ClientTrace
}

func newPhaseTracker(stage string) *phaseTracker {
	p := &phaseTracker{stage: stage}
	set := func(s string) { p.mu.Lock(); p.stage = s; p.mu.Unlock() }
	p.trace = &httptrace.ClientTrace{DNSStart: func(httptrace.DNSStartInfo) { set("dns") }, ConnectStart: func(string, string) { set("connect") }, TLSHandshakeStart: func() { set("tls") }, TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
		if err == nil {
			set("write")
		}
	}, WroteHeaders: func() { set("write") }, WroteRequest: func(httptrace.WroteRequestInfo) { set("headers") }}
	return p
}
func (p *phaseTracker) get() string { p.mu.Lock(); defer p.mu.Unlock(); return p.stage }

// Field validation complements net/http transport validation before substitution.
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c > 127 || !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}

// Reject expansion before allocating the materialized value, including Basic
// username/password fields. This remains one nonrecursive fixed replacement.
func replaceHeaderToken(value, token string) (string, error) {
	const marker = "{{TOKEN}}"
	size := len(value) + strings.Count(value, marker)*(len(token)-len(marker))
	if size > MaxHeaderBytes {
		return "", errSizeExceeded
	}
	return strings.ReplaceAll(value, marker, token), nil
}
