package execution

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const providerLineLimit = 1 << 20
const providerDiagnosticLimit = 1536

var validProviderCode = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,64}$`)
var validProviderThread = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var credentialPattern = regexp.MustCompile(`(?i)(?:\b(?:authorization|proxy-authorization|cookie|set-cookie)\s*[:=][^\r\n]*|\b(?:[a-z0-9_.-]*(?:token|secret|password|passwd|api[_-]?key|credential|cookie)[a-z0-9_.-]*|auth)\s*["']?\s*[:=]\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;&}]+)|\b(?:sk|glpat|gloas|glrt|glcbt)-[a-zA-Z0-9_-]{8,}|eyJ[a-zA-Z0-9_-]{12,}\.[a-zA-Z0-9_-]{12,}\.[a-zA-Z0-9_-]+)`)
var credentialURL = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s@]+@`)

type codexProviderParser struct {
	pending string
	discard bool
}
type providerDiagnostic struct {
	message, code string
	bytes         int
	truncated     bool
}

func (p *codexProviderParser) feed(data []byte, final bool, emit func(string, *providerDiagnostic) error) error {
	for len(data) > 0 {
		n := strings.IndexByte(string(data), '\n')
		end := n >= 0
		size := len(data)
		if end {
			size = n + 1
		}
		if !p.discard {
			if len(p.pending)+size > providerLineLimit {
				p.pending = ""
				p.discard = true
			} else {
				p.pending += string(data[:size])
			}
		}
		data = data[size:]
		if end {
			if !p.discard {
				if err := parseCodexProviderLine(p.pending, emit); err != nil {
					return err
				}
			}
			p.pending = ""
			p.discard = false
		}
	}
	if final && !p.discard && p.pending != "" {
		err := parseCodexProviderLine(p.pending, emit)
		p.pending = ""
		return err
	}
	return nil
}
func parseCodexProviderLine(line string, emit func(string, *providerDiagnostic) error) error {
	var event struct {
		Type      string `json:"type"`
		Thread    string `json:"thread_id"`
		Message   string `json:"message"`
		Code      string `json:"code"`
		Bytes     int    `json:"message_bytes"`
		Truncated bool   `json:"message_truncated"`
		Error     *struct {
			Message   string `json:"message"`
			Code      string `json:"code"`
			Bytes     int    `json:"message_bytes"`
			Truncated bool   `json:"message_truncated"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(line), &event) != nil {
		return nil
	}
	switch event.Type {
	case "thread.started":
		if validProviderThread.MatchString(event.Thread) {
			return emit(event.Thread, nil)
		}
	case "error":
		if event.Message != "" {
			return emit("", &providerDiagnostic{message: event.Message, code: event.Code, bytes: event.Bytes, truncated: event.Truncated})
		}
	case "turn.failed":
		if event.Error != nil && event.Error.Message != "" {
			return emit("", &providerDiagnostic{message: event.Error.Message, code: event.Error.Code, bytes: event.Error.Bytes, truncated: event.Error.Truncated})
		}
	}
	return nil
}
func cleanProviderDiagnostic(message string, env []string) (string, bool) {
	safe := strings.ToValidUTF8(message, "")
	// Match values as well as common credential formats before clipping. Inherited
	// credentials are still covered by the format/header/URL redactors.
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		lower := strings.ToLower(name)
		if strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "password") || strings.Contains(lower, "key") || strings.Contains(lower, "credential") {
			for _, v := range []string{value, base64.StdEncoding.EncodeToString([]byte(value))} {
				safe = strings.ReplaceAll(safe, v, "[REDACTED]")
			}
		}
	}
	safe = credentialURL.ReplaceAllString(safe, "${1}[REDACTED]@")
	safe = credentialPattern.ReplaceAllString(safe, "[REDACTED]")
	safe = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, safe)
	truncated := len(safe) > providerDiagnosticLimit
	if truncated {
		safe = safe[:providerDiagnosticLimit]
		for !utf8.ValidString(safe) {
			safe = safe[:len(safe)-1]
		}
	}
	return safe, truncated
}
