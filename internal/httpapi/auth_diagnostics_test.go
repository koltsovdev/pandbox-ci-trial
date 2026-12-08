package httpapi

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestAuthTransitionDiagnosticFieldsAreSafe(t *testing.T) {
	input := browserConnectionObservation{Event: "auth_transition", AuthTransitionID: 7, AuthGeneration: -1, AuthChallengeID: 1 << 54, AuthDecision: "PRIVATE_FACTOR_OR_TOKEN"}
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	logger.LogAttrs(context.Background(), slog.LevelInfo, "auth decision", authTransitionDiagnosticAttrs(input)...)
	for _, field := range []string{`"auth_transition_id":7`, `"auth_generation":0`, `"auth_challenge_id":0`, `"auth_decision":"unrecognized"`} {
		if !strings.Contains(output.String(), field) {
			t.Fatalf("missing safe field %s: %s", field, output.String())
		}
	}
	if strings.Contains(output.String(), "PRIVATE") {
		t.Fatal("diagnostics disclosed an arbitrary credential value")
	}
}
