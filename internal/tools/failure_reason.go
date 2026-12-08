package tools

import (
	"regexp"
	"strings"
	"unicode"
)

// FailureReasonLimit bounds the human-readable cause carried in log events.
const FailureReasonLimit = 300

var (
	failureReasonURLCredential = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
	failureReasonSecretValue   = regexp.MustCompile(`(?i)\b(password|passwd|token|secret|api[_-]?key|authorization|auth|bearer|cookie)(\s*[=:]\s*|\s+)((?:(?:bearer|basic|token)\s+)?(?:"[^"]*"|'[^']*'|\S+))`)
	failureReasonKeyMaterial   = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{8,}|gl[a-z]{2,4}-[A-Za-z0-9_-]{8,}|[A-Za-z0-9+_-]{40,}={0,2})`)
	failureReasonDigest        = regexp.MustCompile(`^[0-9a-f]+$`)
)

// SafeFailureReason turns an internal or probe-produced failure message into
// one bounded line that is safe for Graylog: control characters are removed,
// credential-shaped values are redacted and the result never exceeds
// FailureReasonLimit bytes. It never returns raw multi-line process output.
func SafeFailureReason(value string) string {
	return boundFailureReason(redactFailureReason(singleFailureLine(value)))
}

// singleFailureLine removes control characters and collapses whitespace.
func singleFailureLine(value string) string {
	value = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, value)
	return strings.Join(strings.Fields(value), " ")
}

// redactFailureReason replaces credential-shaped values. Lowercase hex is a
// digest or Docker ID, which diagnostics need, and is kept.
func redactFailureReason(value string) string {
	value = failureReasonURLCredential.ReplaceAllString(value, "${1}[redacted]@")
	value = failureReasonSecretValue.ReplaceAllString(value, "${1}${2}[redacted]")
	return failureReasonKeyMaterial.ReplaceAllStringFunc(value, func(match string) string {
		if failureReasonDigest.MatchString(match) {
			return match
		}
		return "[redacted]"
	})
}

// boundFailureReason truncates to FailureReasonLimit bytes on a rune boundary.
func boundFailureReason(value string) string {
	if len(value) <= FailureReasonLimit {
		return value
	}
	cut := FailureReasonLimit - len("…")
	for cut > 0 && !utf8RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
