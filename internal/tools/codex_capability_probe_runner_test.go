package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	runtimeagent "github.com/koltsovdev/pandbox/runtime-agent"
)

func TestToolUnitCodexEvidencePreservesOptionalCapabilityVerdicts(t *testing.T) {
	const verified = `{"status":"verified"}`
	const unsupported = `{"status":"unsupported","reason_code":"fixture_contract_missing"}`
	const uncertain = `{"status":"probe_error","reason_code":"fixture_timeout"}`
	for _, test := range []struct {
		name, plainTUI, appServer string
		class                     FailureClass
	}{
		{name: "optional capability unsupported", plainTUI: verified, appServer: unsupported},
		{name: "terminal support missing", plainTUI: unsupported, appServer: verified, class: FailureCompatibility},
		{name: "optional probe did not finish", plainTUI: verified, appServer: uncertain, class: FailureInfrastructure},
		{name: "incomplete probe takes precedence over unsupported terminal", plainTUI: unsupported, appServer: uncertain, class: FailureInfrastructure},
	} {
		t.Run(test.name, func(t *testing.T) {
			receipt := fmt.Sprintf("%s%s\n%s%s\n%s%s\n%s%s\n%s%s\n",
				codexManagedExecCapabilityMarker, verified, codexPlainTUICapabilityMarker, test.plainTUI,
				codexAppServerCapabilityMarker, test.appServer, codexAuthOwnerCapabilityMarker, verified,
				codexObserverCapabilityMarker, `{"status":"verified","adapter_contract":"codex-app-server-v1","metadata_provider":"proxy-v1"}`)
			report, err := verifiedUnitCodex([]byte(receipt))
			if test.class == "" {
				if err != nil || report == nil || report.AppServer.Status != CapabilityUnsupported {
					t.Fatalf("workspace admission lost the optional capability verdict: %+v %v", report, err)
				}
				return
			}
			var failure *ClassifiedError
			if report != nil || !errors.As(err, &failure) || failure.Class != test.class {
				t.Fatalf("expected %s with no publishable report, got %+v %v", test.class, report, err)
			}
		})
	}
}

func TestToolUnitVerdictRevisionChangesOnlyVerification(t *testing.T) {
	input := artifact.ToolInputs{Tool: "codex", Version: "0.157.0", Backend: "npm:@openai/codex", Platform: "linux/amd64", BaseABI: "fixture"}
	installKey := input.InstalledKey("frozen-lock")
	prior := artifact.ToolUnitVerification{Runtime: "runtime", Policy: toolUnitProbePolicy([]byte("tool-unit-verdict-v1"))}
	current := prior
	current.Policy = toolUnitProbePolicy(toolUnitVerdictPolicy)
	if prior.Key(installKey) == current.Key(installKey) {
		t.Fatal("a changed verdict policy reused the stale verification receipt for the same installed bytes")
	}
}

func TestGeneratedCapabilityRunnerCanonicalContract(t *testing.T) {
	dir := t.TempDir()
	for name, content := range codexUnitProbeFiles() {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	wrapper := regexp.MustCompile(`run_probe\(\) \{[^}]+};`).FindString(unitCodexProbes)
	if wrapper != codexCapabilityShellRunner {
		t.Fatalf("generated wrapper differs: %s", wrapper)
	}
	for _, role := range []string{"managed_exec", "plain_tui", "app_server", "auth_owner", "observer"} {
		for _, tc := range []struct{ name, script, want, reason string }{
			{"verified", `printf '%s\n' '{"result":"compatible"}'`, CapabilityVerified, ""},
			{"unsupported", `printf '%s\n' '{"result":"incompatible","reason":"contract_mismatch"}'; exit 3`, CapabilityUnsupported, "contract_mismatch"},
			{"empty", `exit 0`, CapabilityProbeError, "empty_output"},
			{"invalid", `printf 'truncated JSON'`, CapabilityProbeError, "invalid_output"},
			{"contradictory exit", `printf '%s\n' '{"result":"compatible"}'; exit 7`, CapabilityProbeError, "process_failed"},
			{"signal", `kill -TERM $$`, CapabilityProbeError, "terminated_by_signal"},
		} {
			t.Run(role+"/"+tc.name, func(t *testing.T) {
				script := tc.script
				if role == "observer" {
					script = strings.ReplaceAll(script, `{"result":"compatible"}`, `{"status":"verified","adapter_contract":"codex-app-server-v1","metadata_provider":"proxy-v1"}`)
					script = strings.ReplaceAll(script, `{"result":"incompatible","reason":"contract_mismatch"}`, `{"status":"unsupported","reason_code":"contract_mismatch"}`)
					script = strings.ReplaceAll(script, "exit 3", "exit 0")
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				target := filepath.Join(t.TempDir(), "result.json")
				command := exec.CommandContext(ctx, "sh", "-ceu", wrapper+"\n"+`run_probe "$1" --file "$2" sh -c "$3"`, "fixture", role, target, script)
				command.Dir = dir
				command.Env = append(os.Environ(), "PANDBOX_PROBE_STAGE=build", "PANDBOX_PROBE_IDENTITY=fixture-build-key")
				if out, err := command.CombinedOutput(); err != nil {
					t.Fatalf("generated wrapper: %v %s", err, out)
				}
				raw, err := os.ReadFile(target)
				if err != nil {
					t.Fatal(err)
				}
				result, err := decodeCodexConsumerCapability(append([]byte(codexPlainTUICapabilityMarker), raw...), codexPlainTUICapabilityMarker)
				if err != nil || result.Status != tc.want || result.ReasonCode != tc.reason {
					t.Fatalf("result=%+v err=%v want=%s/%s", result, err, tc.want, tc.reason)
				}
				reprobe := exec.CommandContext(ctx, "sh", "-ceu", wrapper+"\n"+`run_probe "$1" --marker PANDBOX_PLAIN_TUI_CAPABILITY= sh -c "$2"`, "fixture", role, script)
				reprobe.Dir = dir
				reprobe.Env = append(os.Environ(), "PANDBOX_PROBE_STAGE=reprobe", "PANDBOX_PROBE_IDENTITY=sha256:fixture-image")
				out, err := reprobe.Output()
				if err != nil {
					t.Fatal(err)
				}
				other, err := decodeCodexConsumerCapability(out, codexPlainTUICapabilityMarker)
				other.Diagnostic, result.Diagnostic = nil, nil
				if err != nil || other != result {
					t.Fatalf("build/reprobe differ: %+v %+v err=%v", result, other, err)
				}
			})
		}
	}
}

func TestCapabilityRunnerLaunchImportAndDeadlineEvidence(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{"codex_capability_probe_runner.mjs": codexCapabilityProbeRunner, "codex_auth_probe_result.mjs": codexAuthProbeResult, "failure-diagnostics.mjs": runtimeagent.FailureDiagnostics, "probe-failure-loader.mjs": runtimeagent.ProbeFailureLoader} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"managed_exec", "plain_tui", "app_server", "auth_owner", "observer"} {
		for _, tc := range []struct{ name, command, reason, stderrCode string }{
			{"missing executable", `["/fixture/missing-executable"]`, "launch_failed", ""},
			{"import error", `[process.execPath,"--input-type=module","-e","import '/fixture/missing-module.mjs'"]`, "probe_process_failed", ""},
			{"deadline", `[process.execPath,"-e","console.log(JSON.stringify({status:'verified',adapter_contract:'codex-app-server-v1',metadata_provider:'proxy-v1'}));setInterval(()=>{},1000)"]`, "deadline_exceeded", ""},
		} {
			t.Run(role+"/"+tc.name, func(t *testing.T) {
				script := `import {runCapabilityProbe} from './codex_capability_probe_runner.mjs'; console.log(JSON.stringify(await runCapabilityProbe('` + role + `',` + tc.command + `,{stage:'fixture',identity:'sha256:fixture',timeoutMS:` + func() string {
					if tc.name == "deadline" {
						return "150"
					}
					return "2000"
				}() + `})));`
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", script)
				cmd.Dir = dir
				out, err := cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				var result CapabilityResult
				if err := json.Unmarshal(out, &result); err != nil {
					t.Fatal(err)
				}
				if result.Status != CapabilityProbeError || result.ReasonCode != tc.reason {
					t.Fatalf("result=%s", out)
				}
				if tc.stderrCode != "" && !strings.Contains(string(out), tc.stderrCode) {
					t.Fatalf("missing safe fault code: %s", out)
				}
			})
		}
	}
}

func TestCapabilityRunnerPreservesActualPermissionErrorThroughDecoder(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "pandbox-diagnostic-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for name, data := range map[string][]byte{"codex_capability_probe_runner.mjs": codexCapabilityProbeRunner, "codex_auth_probe_result.mjs": codexAuthProbeResult, "failure-diagnostics.mjs": runtimeagent.FailureDiagnostics, "probe-failure-loader.mjs": runtimeagent.ProbeFailureLoader} {
		if err = os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	denied := filepath.Join(dir, "denied-executable")
	if err = os.WriteFile(denied, []byte("#!/bin/sh\nprintf 'TOKEN_SENTINEL'\n"), 0000); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"build", "reprobe"} {
		script := fmt.Sprintf(`import {runCapabilityProbe} from './codex_capability_probe_runner.mjs'; console.log('PANDBOX_OBSERVER_CAPABILITY='+JSON.stringify(await runCapabilityProbe('observer',[%q],{stage:%q,identity:'parent-owned-artifact'})));`, denied, stage)
		cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", script)
		cmd.Dir = dir
		out, runErr := cmd.Output()
		if runErr != nil {
			t.Fatal(runErr)
		}
		result, decodeErr := decodeCodexObserverCapability(out)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if result.Status != CapabilityProbeError || result.ReasonCode != "launch_failed" || result.Diagnostic == nil || result.Diagnostic.Failure == nil {
			t.Fatalf("actual denial lost: %+v", result)
		}
		failure := result.Diagnostic.Failure
		if failure.ErrorCode != "EACCES" || failure.Syscall != "spawn" {
			t.Fatalf("code/syscall lost: %+v", failure)
		}
		if failure.Path != denied || failure.UID == nil || len(failure.Files) == 0 {
			t.Fatalf("identity/path/stat lost: %+v", failure)
		}
		if strings.Contains(string(out), "TOKEN_SENTINEL") {
			t.Fatal("executable content exported")
		}
	}
}

func TestObserverDecoderPreservesNestedSpawnFailure(t *testing.T) {
	// The path is the original Node PATH lookup name, not an inferred absolute
	// executable. It must survive the worker's repeated redaction for export.
	for _, stage := range []string{"build", "reprobe"} {
		payload := fmt.Sprintf(`PANDBOX_OBSERVER_CAPABILITY={"status":"probe_error","reason_code":"observer_probe_unavailable","diagnostic":{"stage":%q,"role":"observer","failure":{"stage":"observer_probe","error_code":"EACCES","errno":-13,"syscall":"spawn","path":"script","euid":1000,"egid":1000,"files":[]}}}`, stage)
		result, err := decodeCodexObserverCapability([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != CapabilityProbeError || result.ReasonCode != "observer_probe_unavailable" || result.Diagnostic == nil || result.Diagnostic.Failure == nil {
			t.Fatalf("failure lost: %+v", result)
		}
		fields := map[string]any{}
		for _, attr := range result.Diagnostic.Failure.Attrs() {
			fields[attr.Key] = attr.Value.Any()
		}
		if fields["error_code"] != "EACCES" || fields["syscall"] != "spawn" || fields["path"] != "script" || fields["euid"] != int64(1000) || fields["errno"] != int64(-13) {
			t.Fatalf("worker export lost diagnostic: %#v", fields)
		}
	}
}
