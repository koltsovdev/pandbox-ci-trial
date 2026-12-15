package tools

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	runtimeagent "github.com/koltsovdev/pandbox/runtime-agent"
)

//go:embed tool_unit_verify.mjs
var toolUnitVerify []byte

func (b BuildxBuilder) verifyToolUnit(ctx context.Context, job ToolUnitJob, limits []string, unit artifact.ToolUnit) (ToolUnitResult, error) {
	if err := unit.Validate(); err != nil {
		return ToolUnitResult{}, err
	}
	result := ToolUnitResult{Unit: unit}
	installed := ToolUnitAttempt{ID: unit.AttemptID, EngineID: unit.EngineID, InstallKey: unit.InstallKey}
	present, err := b.unitVolumePresent(ctx, installed, unit.Volume)
	if err != nil {
		return ToolUnitResult{}, err
	}
	if !present {
		return ToolUnitResult{}, &appRuntime.ToolUnitUnavailable{Unit: unit}
	}
	attempt := *job.Attempt
	scratch := b.unitName(attempt, "probe-state")
	if err := b.makeUnitVolume(ctx, attempt, scratch); err != nil {
		return ToolUnitResult{}, err
	}
	name := b.unitName(attempt, "verify")
	limits = append(limits,
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777,size=256m",
		"--tmpfs", "/home/sandbox:rw,exec,nosuid,uid=1000,gid=1000,mode=0700,size=512m",
		"--tmpfs", "/workspace/.pandbox-tmp:rw,exec,nosuid,uid=1000,gid=1000,mode=0700,size=256m")
	if err := b.startUnitContainer(ctx, job, limits, name, "none", unitMountFlag(unit.Volume, unit.Root(), true),
		unitMountFlag(scratch, "/s", false)); err != nil {
		return ToolUnitResult{}, err
	}
	// Codex 0.157 and later can install a daemon in this short, disk-backed
	// disposable volume and bind its control socket on the first TUI run.
	if _, err := b.unitDocker(ctx, nil, "exec", name, "/bin/sh", "-ceu", `chown 1000:1000 /s; chmod 0700 /s`); err != nil {
		return ToolUnitResult{}, unitLocalError("unit_probe_state_unavailable", "Tool verification state is unavailable.", err)
	}
	files := map[string][]byte{"tool-unit-verify.mjs": toolUnitVerify, "workspace-verify.mjs": workspaceVerify}
	if job.Input.Tool == "codex" {
		for file, contents := range codexUnitProbeFiles() {
			files[file] = contents
		}
	}
	archive, err := capabilityProbeArchive(files)
	if err != nil {
		return ToolUnitResult{}, err
	}
	// Stage only the verifier, using the same exact manifest already checked
	// by the readonly unit launcher before it allows commands.
	if _, err := b.unitDocker(ctx, bytes.NewReader(archive), "exec", "-i", name, "/bin/sh", "-ceu", `
awk -v root="$1" '$5 == root && $6 ~ /(^|,)ro(,|$)/ { accept=1 } END { exit !accept }' /proc/self/mountinfo || exit 46
test "$(sha256sum "$1/complete.json" | cut -d' ' -f1)" = "$2" || exit 46
tar -xf - -C /s
`, "unit-verify-inputs", unit.Root(), unit.ManifestSHA256); err != nil {
		var process *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &process) && process.ExitCode() == 46 {
			return ToolUnitResult{}, &appRuntime.ToolUnitUnavailable{Unit: unit}
		}
		return ToolUnitResult{}, unitLocalError("unit_manifest_unavailable", "The exact read-only tool completion marker is unavailable.", err)
	}
	checks := toolUnitChecks(job)
	rawChecks, err := json.Marshal(checks)
	if err != nil {
		return ToolUnitResult{}, err
	}
	output, err := b.unitDocker(ctx, nil, "exec", "--workdir", "/workspace/repo", name, "/usr/bin/setpriv", "--reuid=1000", "--regid=1000", "--clear-groups",
		"/usr/bin/env", "-i", "HOME=/home/sandbox", "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "TMPDIR=/workspace/.pandbox-tmp",
		"/usr/local/bin/node", "/s/pandbox-probes/tool-unit-verify.mjs", unit.Root(), string(rawChecks))
	if err != nil {
		return ToolUnitResult{}, unitLocalError("unit_probe_failed", "The offline tool verification did not complete.", err)
	}
	if err := checkToolUnitProof(output, checks); err != nil {
		return ToolUnitResult{}, err
	}
	if job.Input.Tool == "claude" {
		logClaudeProbeHomeCleanup(ctx, Artifact{BuildKey: job.Key, Generation: job.Generation, Claimant: job.Claimant,
			Image: job.Verification.Base.ImageID, Platform: job.Input.Platform, Version: job.Input.Version}, output)
	}
	if job.Input.Tool == "codex" {
		output, err := b.unitDocker(ctx, nil, "exec", "--workdir", "/s/pandbox-probes", name, "/bin/sh", "-ceu", unitCodexProbes,
			"unit-codex-probes", unit.Root()+"/bin/codex")
		if err != nil {
			return ToolUnitResult{}, unitLocalError("unit_codex_probe_failed", "The Codex verification did not complete.", err)
		}
		logProbeOutput(ctx, Artifact{BuildKey: job.Key, Generation: job.Generation, Claimant: job.Claimant,
			Image: job.Verification.Base.ImageID, Platform: job.Input.Platform, Version: job.Input.Version}, output, nil)
		result.Codex, err = verifiedUnitCodex(output)
		if err != nil {
			return ToolUnitResult{}, err
		}
		result.Unit.CodexAuthOwner = result.Codex.AuthOwner.Status == CapabilityVerified
		result.ProbeProfile = CodexProbeProfileV3
	}
	return result, b.discardToolUnit(ctx, attempt, false)
}

// logClaudeProbeHomeCleanup records how the accepted Claude probe removed its
// temporary HOME. A failed removal does not change the verdict, so this event
// is where a process still writing into HOME after the probe becomes visible.
func logClaudeProbeHomeCleanup(ctx context.Context, a Artifact, output []byte) {
	var checks []WorkspaceCheck
	if json.Unmarshal(output, &checks) != nil {
		return
	}
	for _, check := range checks {
		if check.ID != "installed:claude" || check.Status != CapabilityVerified {
			continue
		}
		cleanup, outcome, level := "unreported", "unknown", slog.LevelInfo
		switch check.ProbeHomeCleanup {
		case "removed":
			cleanup, outcome = "removed", "completed"
		case "failed":
			cleanup, outcome, level = "failed", "failed", slog.LevelWarn
		}
		attrs := []slog.Attr{slog.String("event", "claude_probe_home_cleanup"), slog.String("outcome", outcome),
			slog.String("probe_home_cleanup", cleanup), slog.Int("probe_home_stopped_processes", check.ProbeHomeStoppedProcesses),
			slog.String("worker_id", diagnostics.ID(a.Claimant)), slog.String("artifact_key", diagnostics.ID(a.BuildKey)),
			slog.Int64("artifact_generation", a.Generation), slog.String("image_id", diagnostics.ID(a.Image)),
			slog.String("platform", diagnostics.ID(a.Platform)), slog.String("claude_version", diagnostics.ID(a.Version))}
		if cleanup == "failed" {
			attrs = append(attrs, slog.String("reason_code", diagnostics.ID(check.ProbeHomeCleanupCode)))
		}
		slog.LogAttrs(ctx, level, "Claude probe HOME cleanup", attrs...)
	}
}

func toolUnitChecks(job ToolUnitJob) []WorkspaceCheck {
	selected := &environment.Resolution{}
	if job.Browser == nil {
		selected.Tools = []environment.Tool{{ID: job.Input.Tool, Backend: job.Input.Backend, Version: job.Input.Version}}
	} else {
		pinned := *job.Browser
		pinned.Version = job.Input.Version
		selected.Browser = &pinned
	}
	return workspaceChecks(selected)
}

func codexUnitProbeFiles() map[string][]byte {
	return map[string][]byte{
		"codex_capability_probe_runner.mjs": codexCapabilityProbeRunner,
		"failure-diagnostics.mjs":           runtimeagent.FailureDiagnostics, "probe-failure-loader.mjs": runtimeagent.ProbeFailureLoader,
		"codex_auth_consumer_probe.mjs": codexAuthConsumerProbe, "codex_auth_probe_result.mjs": codexAuthProbeResult,
		"codex_auth_tui_probe.mjs": codexAuthTUIProbe, "codex_auth_appserver_probe.mjs": codexAuthAppServerProbe,
		"codex_auth_owner_probe.mjs": codexAuthOwnerProbe,
	}
}

const unitCodexProbes = `
export HOME=/s TMPDIR=/s PROBED_CODEX="$1" PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules
export PANDBOX_PROBE_STAGE=tool-unit PANDBOX_PROBE_IDENTITY="$1"
` + codexCapabilityShellRunner + `
for specification in 'exec managed_exec PANDBOX_MANAGED_EXEC_CAPABILITY=' 'tui plain_tui PANDBOX_PLAIN_TUI_CAPABILITY=' 'app-server app_server PANDBOX_APP_SERVER_CAPABILITY='; do
    set -- $specification
    run_probe "$2" --marker "$3" /usr/local/bin/node codex_auth_consumer_probe.mjs "$PROBED_CODEX" --mode "$1"
done
run_probe auth_owner --marker PANDBOX_AUTH_OWNER_CAPABILITY= setpriv --reuid=1000 --regid=1000 --clear-groups /usr/local/bin/node codex_auth_owner_probe.mjs "$PROBED_CODEX"
run_probe observer --marker PANDBOX_OBSERVER_CAPABILITY= setpriv --reuid=1000 --regid=1000 --clear-groups /usr/local/bin/node /opt/pandbox/runtime/codex-artifact-observer-probe.mjs "$PROBED_CODEX"
`
