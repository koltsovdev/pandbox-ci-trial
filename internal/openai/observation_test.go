package openai

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestHasSpeechNeedsAVisibleCharacter(t *testing.T) {
	for text, want := range map[string]bool{
		"": false, " \n\t": false, "\u00a0\u2003": false, "\u200b\ufeff": false, "\x7f": false,
		"ok": true, "  да ": true, "🚀": true,
	} {
		if HasSpeech(text) != want {
			t.Errorf("HasSpeech(%q) = %v", text, !want)
		}
	}
}

func TestFailureFactNamesTheOutcomeOnly(t *testing.T) {
	quota := &Error{Outcome: OutcomeQuotaExceeded, Status: 429}
	if outcome, fact := FailureFact(fmt.Errorf("wrapped: %w", quota)); outcome != OutcomeQuotaExceeded ||
		fact != "Your OpenAI quota or billing limit is exhausted" {
		t.Fatalf("quota: %q %q", outcome, fact)
	}
	for _, err := range []error{errors.New("upstream body sk-owner"), &Error{Outcome: OutcomeFailed, Status: 400}} {
		if outcome, fact := FailureFact(err); outcome != "" || fact != "" {
			t.Fatalf("unknown failure got a fact: %q %q", outcome, fact)
		}
	}
}

func TestObservationKeepsMetadataOnly(t *testing.T) {
	audio := Audio{Data: []byte("secret audio"), ContentType: "audio/ogg"}
	for err, outcome := range map[error]string{
		nil: "success", ErrBusy: "busy", ErrNotConnected: "not_connected",
		fmt.Errorf("%w: sealed", ErrKeyUnavailable):             "key_unavailable",
		&Error{Outcome: OutcomeRateLimited, RequestID: "req_1"}: "rate_limited",
	} {
		o := StartObservation(audio).Finish(Transcript{Text: "secret words", Status: 200}, err)
		var line strings.Builder
		for _, attr := range o.Attrs() {
			line.WriteString(attr.String() + " ")
		}
		if !strings.Contains(line.String(), "outcome="+outcome) || !strings.Contains(line.String(), "audio_bytes=12") ||
			strings.Contains(line.String(), "secret") || (o.Level() == slog.LevelInfo) != (outcome == "success") {
			t.Errorf("%v: %s level=%v", err, line.String(), o.Level())
		}
	}
}
