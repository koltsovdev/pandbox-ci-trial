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

func TestFailureMessageNamesTheOutcomeOnly(t *testing.T) {
	quota := &Error{Outcome: OutcomeQuotaExceeded, Status: 429}
	if got := FailureMessage(fmt.Errorf("wrapped: %w", quota)); got != "Your OpenAI quota or billing limit is exhausted" {
		t.Fatalf("quota: %q", got)
	}
	if got := FailureMessage(errors.New("upstream body sk-owner")); got != FailedMessage {
		t.Fatalf("unknown: %q", got)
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
