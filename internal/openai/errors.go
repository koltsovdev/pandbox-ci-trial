package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Outcome classifies a failed transcription without exposing OpenAI's body.
type Outcome string

const (
	OutcomeKeyRejected      Outcome = "key_rejected"
	OutcomePermissionDenied Outcome = "permission_denied"
	OutcomeRateLimited      Outcome = "rate_limited"
	OutcomeQuotaExceeded    Outcome = "quota_exceeded"
	OutcomeAudioTooLarge    Outcome = "audio_too_large"
	OutcomeUnavailable      Outcome = "unavailable"
	OutcomeTimeout          Outcome = "timeout"
	OutcomeCanceled         Outcome = "canceled"
	OutcomeFailed           Outcome = "failed"
)

// Error is a classified OpenAI failure. It carries metadata only.
type Error struct {
	Outcome   Outcome
	Status    int
	RequestID string
	cause     error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("OpenAI transcription failed: %s (HTTP %d)", e.Outcome, e.Status)
	}
	return fmt.Sprintf("OpenAI transcription failed: %s", e.Outcome)
}

func (e *Error) Unwrap() error { return e.cause }

var statusOutcomes = map[int]Outcome{
	http.StatusUnauthorized:          OutcomeKeyRejected,
	http.StatusForbidden:             OutcomePermissionDenied,
	http.StatusRequestEntityTooLarge: OutcomeAudioTooLarge,
}

func statusOutcome(status int, payload []byte) Outcome {
	if outcome, ok := statusOutcomes[status]; ok {
		return outcome
	}
	switch {
	case status == http.StatusTooManyRequests && quotaError(payload):
		return OutcomeQuotaExceeded
	case status == http.StatusTooManyRequests:
		return OutcomeRateLimited
	case status >= http.StatusInternalServerError:
		return OutcomeUnavailable
	}
	return OutcomeFailed
}

// quotaError reads only OpenAI's machine-readable error code and type.
func quotaError(payload []byte) bool {
	var decoded struct {
		Error struct {
			Code any    `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(payload, &decoded) != nil {
		return false
	}
	code, _ := decoded.Error.Code.(string)
	return code == "insufficient_quota" || decoded.Error.Type == "insufficient_quota"
}

func transportError(ctx context.Context) *Error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &Error{Outcome: OutcomeTimeout, cause: ctx.Err()}
	case ctx.Err() != nil:
		return &Error{Outcome: OutcomeCanceled, cause: ctx.Err()}
	}
	return &Error{Outcome: OutcomeUnavailable}
}

// safeRequestID keeps a log-safe identifier only.
func safeRequestID(value string) string {
	if len(value) == 0 || len(value) > 128 {
		return ""
	}
	for _, r := range value {
		if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return ""
		}
	}
	return value
}
