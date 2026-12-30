package tools

import (
	_ "embed"
	"encoding/json"
	"errors"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
)

//go:embed workspace_verify.mjs
var workspaceVerify []byte

//go:embed workspace_installation.mjs
var workspaceInstallation []byte

//go:embed workspace_verification.go
var workspaceVerificationContract []byte

type WorkspaceCheck struct {
	ID         string   `json:"id"`
	Component  string   `json:"component"`
	Version    string   `json:"version,omitempty"`
	Command    string   `json:"command,omitempty"`
	Backend    string   `json:"backend,omitempty"`
	Steps      []string `json:"steps,omitempty"`
	UID        int      `json:"uid,omitempty"`
	DurationMS int64    `json:"duration_ms,omitempty"`
	Status     string   `json:"status,omitempty"`
	ReasonCode string   `json:"reason_code,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Diagnostic string   `json:"diagnostic,omitempty"`
	// How the Claude probe removed its temporary HOME; logged, never a verdict.
	ProbeHomeCleanup          string `json:"probe_home_cleanup,omitempty"`
	ProbeHomeCleanupCode      string `json:"probe_home_cleanup_code,omitempty"`
	ProbeHomeStoppedProcesses int    `json:"probe_home_stopped_processes,omitempty"`
}

type WorkspaceVerification struct {
	Image         string           `json:"image"`
	Platform      string           `json:"platform"`
	ProfileDigest string           `json:"profile_digest"`
	ProfileJSON   string           `json:"profile_json"`
	Checks        []WorkspaceCheck `json:"checks"`
}

// Both generation of consumer checks and publication validation use this
// frozen contract. No second list of required commands lives in the worker.
func workspaceChecks(resolution *environment.Resolution) []WorkspaceCheck {
	checks := []WorkspaceCheck{{ID: "process-profile", Component: "Process profile"}}
	if resolution == nil {
		return checks
	}
	for _, tool := range resolution.Tools {
		check := WorkspaceCheck{ID: "installed:" + tool.ID, Component: tool.ID, Version: tool.Version, Backend: tool.Backend}
		switch tool.ID {
		case "go":
			check.ID = "go-native-workflow"
			check.Component = "Go"
		case "node":
			check.ID = "node-public-commands"
			check.Component = "Node.js"
		case "python":
			check.ID = "python-public-workflow"
			check.Component = "Python"
		case "claude":
			check.Command = "claude"
		case "codex":
			check.Command = "codex"
		case "gitlab-cli":
			check.Command = "glab"
		case "github-cli":
			check.Command = "gh"
		}
		checks = append(checks, check)
	}
	if resolution.Browser != nil {
		checks = append(checks, WorkspaceCheck{ID: "playwright-public-browser", Component: "Playwright", Version: resolution.Browser.Version})
	}
	return checks
}

func validateWorkspaceVerification(artifact Artifact, image string, proof *WorkspaceVerification) error {
	if proof == nil || proof.Image != image || proof.Platform != artifact.Platform || len(proof.ProfileJSON) > 16<<10 || len(proof.ProfileDigest) != 64 || sha256Hex([]byte(proof.ProfileJSON)) != proof.ProfileDigest {
		return errors.New("workspace verification identity does not match immutable image and process profile")
	}
	var profile struct {
		Path        string            `json:"path"`
		UID         int               `json:"uid"`
		Environment map[string]string `json:"environment"`
	}
	if json.Unmarshal([]byte(proof.ProfileJSON), &profile) != nil || profile.UID != 1000 || profile.Path == "" || profile.Environment["NODE_PATH"] != "" {
		return errors.New("workspace verification process profile is invalid")
	}
	required := workspaceChecks(artifact.Environment)
	if len(proof.Checks) != len(required) {
		return errors.New("workspace verification is incomplete")
	}
	for i, check := range required {
		actual := proof.Checks[i]
		if actual.ID != check.ID || actual.Component != check.Component || actual.Version != check.Version || actual.Command != check.Command || actual.Backend != check.Backend || actual.Status != CapabilityVerified || strings.TrimSpace(actual.Reason) != "" || actual.Diagnostic != "" || actual.ReasonCode != "" {
			return errors.New("workspace verification is missing a successful frozen component check")
		}
		if check.ID == "installed:claude" && (actual.UID != 1000 || strings.Join(actual.Steps, ",") != "auth_status,credentials,headless,resume,hooks,history,recap,plain_tui" || actual.DurationMS <= 0) {
			return errors.New("workspace verification lacks Claude behavioral evidence")
		}
		if check.ID == "go-native-workflow" && (actual.UID != 1000 || strings.Join(actual.Steps, ",") != "identity,configuration,compile,run,test,race" || actual.DurationMS <= 0) {
			return errors.New("workspace verification lacks native Go workflow evidence")
		}
		if check.ID == "python-public-workflow" && (actual.UID != 1000 || strings.Join(actual.Steps, ",") != "identity,interpreter,pip,standard-library,venv,venv-fixture" || actual.DurationMS <= 0) {
			return errors.New("workspace verification lacks public Python, pip and virtual-environment evidence")
		}
	}
	return nil
}
