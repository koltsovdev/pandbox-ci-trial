package tools

import (
	"errors"

	"testing"
)

func TestToolUnitInstallSharesTheNPMSourceWait(t *testing.T) {
	const message = "registry error for @openai/codex: HTTP error: HTTP status server error (503 Service Unavailable) for url (http://127.0.0.1/private-fixture)"
	output := []byte(message)
	if code := miseHTTPCode(output); code != 503 || !retryableMiseHTTP(code) {
		t.Fatalf("mise registry status = %d, want retryable 503", code)
	}
	failure := classifyFailure(classifyUpstreamCommand(errors.New("mise failed"), output, "unit_install", "npm", nil), "installing", Artifact{})
	if failure.Source != "npm" || failure.Class != FailureInfrastructure || failure.Code != "unit_source_unavailable" || failure.Details != "" {
		t.Fatalf("wrong or unredacted source failure: %+v", failure)
	}
}
