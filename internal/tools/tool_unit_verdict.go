package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func checkToolUnitProof(output []byte, expected []WorkspaceCheck) error {
	var checks []WorkspaceCheck
	if json.Unmarshal(output, &checks) != nil || len(checks) > len(expected) {
		return unitLocalError("unit_probe_invalid", "The offline tool verification returned incomplete evidence.", nil)
	}
	for i, check := range checks {
		if check.ID != expected[i].ID || check.Version != expected[i].Version || check.Command != expected[i].Command || check.Backend != expected[i].Backend {
			return errors.New("tool verification did not match its frozen specification")
		}
		if check.Status == CapabilityProbeError {
			return unitLocalError("unit_probe_incomplete", "The offline tool verification could not confirm the tool.", nil)
		}
		if check.Status != CapabilityVerified {
			return &ClassifiedError{Class: FailureCompatibility, Code: "unit_probe_incompatible", Stage: "verify", Message: check.Component + " did not pass its offline verification.",
				Details: sanitizeFailureDetails(check.Reason)}
		}
	}
	if len(checks) != len(expected) {
		return unitLocalError("unit_probe_invalid", "The offline tool verification returned incomplete evidence.", nil)
	}
	return nil
}

func verifiedUnitCodex(output []byte) (*CodexCapabilityReport, error) {
	report, err := decodeCodexCapabilityReport(output)
	if err != nil {
		return nil, unitLocalError("unit_codex_receipt_invalid", "The Codex verifier returned incomplete evidence.", err)
	}
	for i, result := range []CapabilityResult{report.ManagedExec, report.PlainTUI, report.AppServer, report.AuthOwner, report.Observer} {
		if result.Status == CapabilityProbeError {
			role := [...]string{"managed_exec", "plain_tui", "app_server", "auth_owner", "observer"}[i]
			return nil, unitLocalError("unit_codex_probe_incomplete", fmt.Sprintf("The Codex %s probe did not confirm behavior (%s).", role, result.ReasonCode), nil)
		}
	}
	// Workspace admission requires a working plain terminal. The other
	// callers check the recorded capability they actually use.
	if report.PlainTUI.Status != CapabilityVerified {
		return nil, &ClassifiedError{Class: FailureCompatibility, Code: "unit_codex_probe_incompatible", Stage: "verify",
			Message: fmt.Sprintf("Codex did not pass its plain_tui probe (%s).", strings.TrimSpace(report.PlainTUI.ReasonCode))}
	}
	return &report, nil
}

func decodeCodexCapabilityReport(output []byte) (CodexCapabilityReport, error) {
	managedExec, err := decodeCodexConsumerCapability(output, codexManagedExecCapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	plainTUI, err := decodeCodexConsumerCapability(output, codexPlainTUICapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	appServer, err := decodeCodexConsumerCapability(output, codexAppServerCapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	authOwner, err := decodeCodexConsumerCapability(output, codexAuthOwnerCapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	observer, err := decodeCodexObserverCapability(output)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	report := CodexCapabilityReport{ManagedExec: managedExec, PlainTUI: plainTUI, AppServer: appServer, AuthOwner: authOwner, Observer: observer}
	return report, validateCodexCapabilityReport(report)
}

func decodeCodexConsumerCapability(output []byte, marker string) (CapabilityResult, error) {
	payload, err := capabilityMarkerPayload(output, marker)
	if err != nil {
		return CapabilityResult{}, err
	}
	var result CapabilityResult
	if err := json.Unmarshal(bytes.TrimSpace(payload), &result); err != nil {
		return CapabilityResult{}, fmt.Errorf("invalid %s payload: %w", marker, err)
	}
	if result.Status != CapabilityVerified && result.Status != CapabilityUnsupported && result.Status != CapabilityProbeError {
		return CapabilityResult{}, fmt.Errorf("invalid %s status %q", marker, result.Status)
	}
	if result.Status != CapabilityVerified && strings.TrimSpace(result.ReasonCode) == "" {
		return CapabilityResult{}, fmt.Errorf("%s result is missing reason_code", marker)
	}
	return result, nil
}

func capabilityMarkerPayload(output []byte, marker string) ([]byte, error) {
	markerBytes := []byte(marker)
	index := bytes.LastIndex(output, markerBytes)
	if index < 0 {
		return nil, fmt.Errorf("capability marker %s is missing", marker)
	}
	payload := output[index+len(markerBytes):]
	if newline := bytes.IndexByte(payload, '\n'); newline >= 0 {
		payload = payload[:newline]
	}
	return payload, nil
}

func decodeCodexObserverCapability(output []byte) (CapabilityResult, error) {
	return decodeCodexConsumerCapability(output, codexObserverCapabilityMarker)
}

func validateCodexCapabilityReport(report CodexCapabilityReport) error {
	for role, result := range map[string]CapabilityResult{"managed_exec": report.ManagedExec, "plain_tui": report.PlainTUI, "app_server": report.AppServer, "auth_owner": report.AuthOwner, "observer": report.Observer} {
		if result.Status != CapabilityVerified && result.Status != CapabilityUnsupported && result.Status != CapabilityProbeError {
			return fmt.Errorf("invalid Codex %s capability status %q", role, result.Status)
		}
		if result.Status != CapabilityVerified && strings.TrimSpace(result.ReasonCode) == "" {
			return fmt.Errorf("codex %s capability %s is missing a reason code", role, result.Status)
		}
	}
	if report.Observer.Status == CapabilityVerified && (report.Observer.AdapterContract != CodexObserverContractV1 || report.Observer.MetadataProvider != CodexObserverProviderV1) {
		return errors.New("verified Codex observer evidence does not match the runtime contract")
	}
	return nil
}
