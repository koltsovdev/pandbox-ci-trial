package apiconnections

import (
	"mime"
	"net/url"
	"regexp"
)

// The Manager substitutes the token only in request headers. A token marker in
// the target or body is an unsupported substitution attempt, so it is rejected
// instead of reaching the upstream as literal text. Other template syntax, such
// as Mustache or Jinja placeholders, is forwarded unchanged.
const ReasonTokenMarkerOutsideHeaders = "token_marker_outside_headers"

var tokenMarker = regexp.MustCompile(`(?i)\{\{\s*token\s*\}\}|\$\{\s*token`)

// tokenMarkerOutsideHeaders finds a marker in the raw target and body, in the
// percent-decoded target and in the decoded fields of a form body. Other
// bodies are opaque and only matched raw.
func tokenMarkerOutsideHeaders(input Request) bool {
	if tokenMarker.MatchString(input.Target) || tokenMarker.Match(input.Body) {
		return true
	}
	if decoded, err := url.QueryUnescape(input.Target); err == nil && tokenMarker.MatchString(decoded) {
		return true
	}
	return formBodyHasTokenMarker(input)
}

// formBodyHasTokenMarker decodes an application/x-www-form-urlencoded body.
// A malformed pair does not hide the marker in the pairs that decode.
func formBodyHasTokenMarker(input Request) bool {
	mediaType, _, err := mime.ParseMediaType(input.Headers.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		return false
	}
	fields, _ := url.ParseQuery(string(input.Body))
	for key, values := range fields {
		if tokenMarker.MatchString(key) {
			return true
		}
		for _, value := range values {
			if tokenMarker.MatchString(value) {
				return true
			}
		}
	}
	return false
}
