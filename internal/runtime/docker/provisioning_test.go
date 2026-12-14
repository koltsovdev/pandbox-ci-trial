package docker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	mounttypes "github.com/moby/moby/api/types/mount"

	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestToolUnitMountsAreReadOnlyAndCarryTheFrozenManifest(t *testing.T) {
	unit := artifact.ToolUnit{QueueKey: strings.Repeat("a", 64), InstallKey: strings.Repeat("b", 64),
		AttemptID: "frozen-generation", EngineID: "engine", Volume: "pandbox-fixture-codex",
		ManifestSHA256: strings.Repeat("c", 64), Verification: strings.Repeat("d", 64), CodexAuthOwner: true,
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"codex"}}}
	for _, role := range []string{appRuntime.RoleWorkspace, appRuntime.RoleLogin} {
		t.Run(role, func(t *testing.T) {
			spec := appRuntime.SandboxSpec{SessionID: "fixture", Image: "base", Role: role,
				AgentRuntime: true, ToolUnits: []artifact.ToolUnit{unit}}
			options, err := buildCreateOptions(spec, "fixture-installation")
			if err != nil {
				t.Fatal(err)
			}
			mounts := options.HostConfig.Mounts
			index := slices.IndexFunc(mounts, func(mount mounttypes.Mount) bool { return mount.Target == unit.Root() })
			if index < 0 {
				t.Fatal("the frozen unit was not mounted")
			}
			mount := mounts[index]
			if !options.HostConfig.ReadonlyRootfs || !mount.ReadOnly || mount.Source != unit.Volume ||
				mount.Type != mounttypes.TypeVolume || mount.VolumeOptions == nil || !mount.VolumeOptions.NoCopy {
				t.Fatalf("unexpected tool mount: %+v", mount)
			}
			var launch artifact.ToolLaunch
			for _, entry := range options.Config.Env {
				if payload, ok := strings.CutPrefix(entry, "PANDBOX_TOOL_LAUNCH="); ok {
					if err := json.Unmarshal([]byte(payload), &launch); err != nil {
						t.Fatal(err)
					}
				}
			}
			if len(launch.Mounts) != 1 || launch.Mounts[0] != (artifact.ToolMount{Path: unit.Root(), ManifestSHA256: unit.ManifestSHA256}) ||
				!slices.Equal(launch.Path, []string{unit.Root() + "/bin"}) {
				t.Fatalf("unexpected initializer input: %+v", launch)
			}
		})
	}
}

func TestFreezeProvisioningSpecIncludesRuntimeAndRoleEnvironment(t *testing.T) {
	runtime := &Runtime{agentEnvironment: []string{"PANDBOX_RUNTIME_MAX_EXECUTIONS=7"}}
	spec, err := runtime.FreezeProvisioningSpec(appRuntime.SandboxSpec{
		SessionID: "login-generation", Image: "sha256:base", Role: appRuntime.RoleLogin,
		AgentRuntime: true, CodexAuthProjection: true, CodexAuthOwner: true,
		AgentEnvironment: []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=generation"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.AgentEnvironment, "PANDBOX_RUNTIME_MAX_EXECUTIONS=7") || !slices.Contains(spec.AgentEnvironment, "PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=generation") {
		t.Fatalf("frozen environment = %q", spec.AgentEnvironment)
	}
}

func TestEnsureWorkspaceRecoversCommittedCreateWithLostResponse(t *testing.T) {
	engine := &failureEngine{createErr: errors.New("response lost"), containerInspectErr: errdefs.ErrNotFound}
	engine.afterCreate = func() { engine.containerInspectErr = nil }
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	spec := workspaceSpec("recover-create")
	result, err := runtime.EnsureWorkspace(context.Background(), spec)
	if err != nil || result.Outcome != appRuntime.OutcomeConfirmed || result.Sandbox.ContainerID != "container" || engine.createCalls != 1 {
		t.Fatalf("EnsureWorkspace = %+v, %v; creates=%d", result, err, engine.createCalls)
	}
}

func TestEnsureWorkspacePreservesUnknownCreateOutcome(t *testing.T) {
	engine := &failureEngine{createErr: errors.New("response lost"), containerInspectErr: errdefs.ErrNotFound}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	for range 2 {
		result, err := runtime.EnsureWorkspace(context.Background(), workspaceSpec("unknown-create"))
		if err == nil || result.Outcome != appRuntime.OutcomeUnknown || strings.Contains(result.Reason, "deleted") {
			t.Fatalf("EnsureWorkspace = %+v, %v", result, err)
		}
	}
	if engine.createCalls != 2 || len(engine.containerEvents) != 0 {
		t.Fatalf("unknown retry creates=%d events=%v", engine.createCalls, engine.containerEvents)
	}
}

func TestProvisioningIdentityRejectsEveryForeignDimension(t *testing.T) {
	runtime := &Runtime{}
	expected := appRuntime.OperationIdentity{SessionID: "session", Role: appRuntime.RoleWorkspace, OperationID: "provision-session", StepID: "step", SpecFingerprint: strings.Repeat("a", 64), ImageID: "sha256:base"}
	matching := appRuntime.Sandbox{SessionID: expected.SessionID, Role: expected.Role, OperationID: expected.OperationID, StepID: expected.StepID, SpecFingerprint: expected.SpecFingerprint, ImageID: expected.ImageID}
	tests := map[string]func(*appRuntime.Sandbox){
		"session":   func(value *appRuntime.Sandbox) { value.SessionID = "foreign" },
		"role":      func(value *appRuntime.Sandbox) { value.Role = appRuntime.RoleLogin },
		"operation": func(value *appRuntime.Sandbox) { value.OperationID = "foreign" },
		"step":      func(value *appRuntime.Sandbox) { value.StepID = "foreign" },
		"spec":      func(value *appRuntime.Sandbox) { value.SpecFingerprint = strings.Repeat("b", 64) },
		"image":     func(value *appRuntime.Sandbox) { value.ImageID = "sha256:foreign" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			actual := matching
			mutate(&actual)
			if result := runtime.matchProvisioned(actual, expected); result.Outcome != appRuntime.OutcomeIdentityConflict {
				t.Fatalf("matchProvisioned = %+v", result)
			}
		})
	}
}

func TestToolInstallerRecoveryRetainsResultUntilDurableCleanup(t *testing.T) {
	running := false
	engine := &failureEngine{containerRunning: &running, startSetsRunning: true}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	workspace := appRuntime.Sandbox{ContainerID: "workspace", SessionID: "tool-session", Role: appRuntime.RoleWorkspace}
	spec := appRuntime.ToolInstallerSpec{Workspace: workspace, Index: 0, Bundle: appRuntime.ToolBundle{Name: "codex", Image: "sha256:" + strings.Repeat("b", 64), LocalImage: testLocalImage("b")}, OperationID: "provision-tool-session", StepID: "tool-01-codex", SpecFingerprint: strings.Repeat("a", 64)}
	created, err := runtime.EnsureToolInstaller(context.Background(), spec)
	if err != nil || created.Outcome != appRuntime.OutcomeConfirmed || !running {
		t.Fatalf("EnsureToolInstaller = %+v, %v", created, err)
	}
	identity := appRuntime.OperationIdentity{SessionID: workspace.SessionID, Role: toolInstallerRole, OperationID: spec.OperationID, StepID: spec.StepID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Bundle.Image}
	if observed, err := runtime.ObserveToolInstaller(context.Background(), created.Sandbox, identity); err != nil || observed.Outcome != appRuntime.OutcomePending {
		t.Fatalf("running installer = %+v, %v", observed, err)
	}
	running = false
	engine.startedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if observed, err := runtime.ObserveToolInstaller(context.Background(), created.Sandbox, identity); err != nil || observed.Outcome != appRuntime.OutcomeConfirmed || observed.ExitCode == nil || *observed.ExitCode != 0 || len(engine.containerEvents) != 1 {
		t.Fatalf("completed installer = %+v, %v; events=%v", observed, err, engine.containerEvents)
	}
	engine.containerExitCode = 17
	if observed, err := runtime.ObserveToolInstaller(context.Background(), created.Sandbox, identity); err != nil || observed.Outcome != appRuntime.OutcomePermanentFailure {
		t.Fatalf("failed installer = %+v, %v", observed, err)
	}
}

func TestToolInstallerCleanupIsIdempotentAfterLostRemoveResponse(t *testing.T) {
	running := false
	engine := &failureEngine{containerRunning: &running, startedAt: time.Now().UTC().Format(time.RFC3339Nano), removeMakesMissing: true}
	spec := appRuntime.ToolInstallerSpec{Workspace: appRuntime.Sandbox{ContainerID: "workspace", SessionID: "cleanup-tool", Role: appRuntime.RoleWorkspace}, Index: 0, Bundle: appRuntime.ToolBundle{Name: "codex", Image: "sha256:" + strings.Repeat("b", 64), LocalImage: testLocalImage("b")}, OperationID: "provision-cleanup", StepID: "tool-01-codex", SpecFingerprint: strings.Repeat("a", 64)}
	engine.containerLabels = map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: spec.Workspace.SessionID, roleLabel: toolInstallerRole, operationLabel: spec.OperationID, stepLabel: spec.StepID, specFingerprintLabel: spec.SpecFingerprint}
	engine.containerImage = spec.Bundle.Image
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	installer := appRuntime.Sandbox{ContainerID: "container", SessionID: spec.Workspace.SessionID, Role: toolInstallerRole}
	identity := appRuntime.OperationIdentity{SessionID: spec.Workspace.SessionID, Role: toolInstallerRole, OperationID: spec.OperationID, StepID: spec.StepID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Bundle.Image}
	for range 2 {
		result, err := runtime.RemoveCompletedToolInstaller(context.Background(), installer, identity)
		if err != nil || result.Outcome != appRuntime.OutcomeConfirmed {
			t.Fatalf("RemoveCompletedToolInstaller = %+v, %v", result, err)
		}
	}
	if count(engine.containerEvents, "remove") != 1 {
		t.Fatalf("remove events = %v", engine.containerEvents)
	}
}

func TestObserveMissingKnownInstallerDoesNotAcceptPartialTools(t *testing.T) {
	engine := &failureEngine{containerInspectErr: errdefs.ErrNotFound}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	result, err := runtime.ObserveToolInstaller(context.Background(), appRuntime.Sandbox{ContainerID: "missing", SessionID: "session", Role: toolInstallerRole}, appRuntime.OperationIdentity{SessionID: "session", Role: toolInstallerRole})
	if err != nil || result.Outcome != appRuntime.OutcomePermanentFailure || result.Reason != "tool_installation_result_lost" {
		t.Fatalf("ObserveToolInstaller = %+v, %v", result, err)
	}
}

func TestInitialStartLostResponseIsObservedWithoutSecondStart(t *testing.T) {
	running := false
	fingerprint := strings.Repeat("a", 64)
	engine := &failureEngine{containerRunning: &running, startSetsRunning: true, startErr: errors.New("response lost"), containerImage: "sha256:base", containerLabels: map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "start-session", roleLabel: workspaceRole, operationLabel: "provision-start", specFingerprintLabel: fingerprint}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	workspace := appRuntime.Sandbox{ContainerID: "container", SessionID: "start-session", Role: appRuntime.RoleWorkspace}
	identity := appRuntime.OperationIdentity{SessionID: workspace.SessionID, Role: workspace.Role, OperationID: "provision-start", SpecFingerprint: fingerprint, ImageID: "sha256:base"}
	first, err := runtime.EnsureInitialWorkspaceStart(context.Background(), workspace, identity)
	if err == nil || first.Outcome != appRuntime.OutcomeUnknown {
		t.Fatalf("first start = %+v, %v", first, err)
	}
	second, err := runtime.EnsureInitialWorkspaceStart(context.Background(), workspace, identity)
	if err != nil || second.Outcome != appRuntime.OutcomeConfirmed || count(engine.containerEvents, "start") != 1 {
		t.Fatalf("second start = %+v, %v; events=%v", second, err, engine.containerEvents)
	}
}

func workspaceSpec(id string) appRuntime.WorkspaceSpec {
	return appRuntime.WorkspaceSpec{SandboxSpec: appRuntime.SandboxSpec{SessionID: id, Image: "sha256:" + strings.Repeat("a", 64), LocalImage: testLocalImage("a"), AgentRuntime: true}, OperationID: "provision-" + id, SpecFingerprint: strings.Repeat("a", 64)}
}

func count(values []string, expected string) int {
	total := 0
	for _, value := range values {
		if value == expected {
			total++
		}
	}
	return total
}

func testLocalImage(digit string) artifact.LocalImage {
	return artifact.LocalImage{EngineID: "test-engine", ImageID: "sha256:" + strings.Repeat(digit, 64), Platform: "linux/amd64"}
}
