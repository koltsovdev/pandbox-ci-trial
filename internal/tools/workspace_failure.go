package tools

import "strings"

// workspaceReasonPrefixes are verifier reason codes that are specific enough
// to replace the generic workspace_command_failed code.
var workspaceReasonPrefixes = []string{"workspace_go_", "workspace_python_", "workspace_claude_"}

// workspaceCheckFailure maps one failed verifier check onto the artifact
// failure model. A check that missed its time window (probe_error) is a
// temporary infrastructure failure retried by the worker; any other failed
// check is an incompatibility of the selected component.
func workspaceCheckFailure(check WorkspaceCheck) *ClassifiedError {
	class := FailureCompatibility
	code := "workspace_command_failed"
	specific := check.ReasonCode == "workspace_check_unimplemented"
	for _, prefix := range workspaceReasonPrefixes {
		specific = specific || strings.HasPrefix(check.ReasonCode, prefix)
	}
	if specific {
		code = check.ReasonCode
	}
	if check.Status == "probe_error" {
		class = FailureInfrastructure
		if !strings.HasPrefix(check.ReasonCode, "workspace_python_") && !strings.HasPrefix(check.ReasonCode, "workspace_claude_") {
			code = "workspace_probe_timeout"
		}
	}
	return &ClassifiedError{Class: class, Code: code, Stage: "workspace_verification", Message: check.Reason, Details: boundedCommandOutput([]byte(check.Diagnostic))}
}
