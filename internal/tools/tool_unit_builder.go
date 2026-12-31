package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

//go:embed tool_unit_install.mjs
var toolUnitInstall []byte

type unitBuilder interface {
	toolUnitBase(context.Context, string) (artifact.ToolUnitVerification, string, error)
	startToolUnit(context.Context, ToolUnitJob) (ToolUnitAttempt, error)
	buildToolUnit(context.Context, ToolUnitJob) (ToolUnitResult, error)
	discardToolUnit(context.Context, ToolUnitAttempt, bool) error
}

func (b BuildxBuilder) toolUnitBase(ctx context.Context, image string) (artifact.ToolUnitVerification, string, error) {
	var verification artifact.ToolUnitVerification
	base, missing, err := b.inspectArtifactImage(ctx, image)
	if err != nil {
		return verification, "", err
	}
	engine, err := b.engineIdentity(ctx)
	if err != nil {
		return verification, "", err
	}
	base.EngineID = engine.EngineID
	if missing || base.Platform != engine.Platform || base.Validate() != nil || base.ImageID != image {
		return verification, "", unitLocalError("unit_base_unavailable", "The exact sandbox base is unavailable.", nil)
	}
	out, err := b.unitDocker(ctx, nil, "image", "inspect", "--format", "{{json .Config.Labels}}", image)
	if err != nil {
		return verification, "", unitLocalError("unit_base_inspect_failed", "The sandbox base could not be inspected.", err)
	}
	var labels map[string]string
	if err := json.Unmarshal(out, &labels); err != nil {
		return verification, "", err
	}
	abi, contract := labels["io.pandbox.tool-unit.abi"], labels["io.pandbox.runtime.contract"]
	if abi == "" || contract == "" {
		return verification, "", unitLocalError("unit_base_contract_missing", "The sandbox base lacks a tool installation ABI or runtime contract.", nil)
	}
	verification.Base, verification.Runtime = base, contract
	verification.Policy = toolUnitProbePolicy(toolUnitVerdictPolicy)
	return verification, abi, nil
}

//go:embed tool_unit_verdict.go
var toolUnitVerdictPolicy []byte

func toolUnitProbePolicy(verdictPolicy []byte) string {
	return sha256Hex(bytes.Join([][]byte{verdictPolicy, workspaceVerificationContract, workspaceVerify, toolUnitVerify,
		[]byte(unitCodexProbes), codexCapabilityProbeRunner, codexAuthConsumerProbe, codexAuthProbeResult,
		codexAuthTUIProbe, codexAuthAppServerProbe, codexAuthOwnerProbe}, []byte{0}))
}

const (
	miseInstallerVersion = "2026.9.16"
	miseAMD64SHA256      = "9ad8d3d9fae9769bb9b388921934cebfa1f509d9ce74d7b4c6b05ac4313a867d"
	miseARM64SHA256      = "8ec6b648184928d8d48a43af445d2a781897cf4c4d508442b4ddd3392abb11c9"
)

func WorkspaceInstallerIdentity(platform string) (string, error) {
	switch platform {
	case "linux/amd64":
		return "mise:" + miseInstallerVersion + ":sha256:" + miseAMD64SHA256, nil
	case "linux/arm64":
		return "mise:" + miseInstallerVersion + ":sha256:" + miseARM64SHA256, nil
	default:
		return "", errors.New("unsupported workspace installation platform")
	}
}

func unitRecipeIdentity(platform string) (string, error) {
	installer, err := WorkspaceInstallerIdentity(platform)
	if err != nil {
		return "", err
	}
	return sha256Hex(bytes.Join([][]byte{[]byte(installer), []byte(unitInstallScript), toolUnitInstall, workspaceInstallation}, nil)), nil
}

func (b BuildxBuilder) startToolUnit(ctx context.Context, job ToolUnitJob) (ToolUnitAttempt, error) {
	engine, err := b.engineIdentity(ctx)
	if err != nil {
		return ToolUnitAttempt{}, err
	}
	if b.OwnerScope == "" || engine.EngineID != job.Verification.Base.EngineID || engine.Platform != job.Input.Platform {
		return ToolUnitAttempt{}, unitLocalError("unit_engine_identity_mismatch", "The tool builder is connected to a different Engine.", nil)
	}
	attempt := ToolUnitAttempt{
		ID: sha256Hex([]byte(fmt.Sprintf("%s:%d:%s", job.Key, job.Generation, job.Claimant))), EngineID: engine.EngineID,
		InstallKey: job.Input.InstalledKey(job.FrozenDigest),
	}
	if job.Published == nil {
		attempt.Volume = b.unitName(attempt, "tool")
	}
	return attempt, nil
}

func (b BuildxBuilder) buildToolUnit(ctx context.Context, job ToolUnitJob) (ToolUnitResult, error) {
	if job.Attempt == nil || len(job.Frozen) == 0 || sha256Hex(job.Frozen) != job.FrozenDigest {
		return ToolUnitResult{}, errors.New("missing or changed tool unit inputs")
	}
	engine, err := b.inspectLocalEngine(ctx)
	if err != nil {
		return ToolUnitResult{}, err
	}
	limits, err := engine.preparationDockerArgs()
	if err != nil {
		return ToolUnitResult{}, err
	}
	if engine.EngineID != job.Attempt.EngineID || engine.Platform != job.Input.Platform {
		return ToolUnitResult{}, unitLocalError("unit_engine_identity_mismatch", "The tool builder is connected to a different Engine.", nil)
	}
	attempt := *job.Attempt
	unit := artifact.ToolUnit{QueueKey: job.Key, InstallKey: attempt.InstallKey, AttemptID: attempt.ID, EngineID: attempt.EngineID, Volume: attempt.Volume}
	if job.Published != nil {
		unit = job.Published.Clone()
	} else {
		if err := b.makeUnitVolume(ctx, attempt, unit.Volume); err != nil {
			return ToolUnitResult{}, err
		}
		if err := b.installToolUnit(ctx, job, limits, &unit); err != nil {
			return ToolUnitResult{}, err
		}
		slog.InfoContext(ctx, "Tool unit installed", "event", "tool_unit_installed", "key", job.Key, "tool", job.Input.Tool, "version", job.Input.Version)
	}
	unit.Verification = job.Verification.Key(unit.InstallKey)
	return b.verifyToolUnit(ctx, job, limits, unit)
}

func (b BuildxBuilder) installToolUnit(ctx context.Context, job ToolUnitJob, limits []string, unit *artifact.ToolUnit) error {
	var frozen MiseFrozenInput
	if err := json.Unmarshal(job.Frozen, &frozen); err != nil {
		return err
	}
	if err := validateMiseDependencyLocks(frozen); err != nil {
		return err
	}
	files := map[string]probeArchiveFile{
		"unit-install.mjs":           probeArchiveBytes(toolUnitInstall),
		"workspace-installation.mjs": probeArchiveBytes(workspaceInstallation),
	}
	if job.Browser != nil {
		files["package.json"], files["package-lock.json"] = probeArchiveBytes(frozen.BrowserPackage), probeArchiveBytes(frozen.BrowserLock)
	} else {
		mise, size, err := openUnitMise("/usr/local/bin/mise", job.Input.Platform)
		if err != nil {
			return err
		}
		defer mise.Close()
		files["mise"] = probeArchiveFile{reader: mise, size: size}
		files["mise.toml"], files["mise.lock"] = probeArchiveBytes(frozen.Config), probeArchiveBytes(frozen.Lock)
		for name, value := range frozen.DependencyLocks {
			files[name] = probeArchiveBytes(value)
		}
	}
	name := b.unitName(*job.Attempt, "install")
	mount := unitMountFlag(unit.Volume, unit.Root(), false)
	if err := b.startUnitContainer(ctx, job, limits, name, first(b.unitInstallNetwork, "bridge"), mount); err != nil {
		return err
	}
	args := []string{"exec", "-i", "--workdir", unit.Root()}
	if b.unitInstallRegistry != "" {
		args = append(args, "--env", "npm_config_registry="+b.unitInstallRegistry)
	}
	checkID := toolUnitChecks(job)[1].ID
	out, err := b.installToolUnitArchive(ctx, files, append(args, name, "/bin/sh", "-ceu", unitInstallScript,
		"unit-install", job.Input.Backend, checkID, job.Input.Version)...)
	if err != nil {
		return classifyUpstreamCommand(err, out, "unit_install", job.Source, ctx.Err())
	}
	if err := json.Unmarshal(out, &unit.Exports); err != nil {
		return fmt.Errorf("tool installer did not return its export manifest: %w", err)
	}
	if err := unit.Exports.Validate(unit.Root()); err != nil {
		return err
	}
	manifest, err := encodeToolUnitManifest(*unit)
	if err != nil {
		return err
	}
	if _, err = b.unitDocker(ctx, bytes.NewReader(manifest), "exec", "-i", "--workdir", unit.Root(), name, "/bin/sh", "-ceu",
		`umask 022; cat >complete.json; chmod 0444 complete.json; sync -f .`); err != nil {
		return unitLocalError("unit_manifest_write_failed", "The tool completion marker could not be written.", err)
	}
	unit.ManifestSHA256 = sha256Hex(manifest)
	return b.removeUnitContainer(ctx, *job.Attempt, name)
}

func encodeToolUnitManifest(unit artifact.ToolUnit) ([]byte, error) {
	manifest, err := json.Marshal(struct {
		Attempt string               `json:"attempt"`
		Key     string               `json:"key"`
		Exports artifact.ToolExports `json:"exports"`
	}{unit.AttemptID, unit.InstallKey, unit.Exports})
	if err != nil {
		return nil, err
	}
	// Keep this limit aligned with runtime-agent/src/tool-launch.mjs.
	if len(manifest) > 16_384 {
		return nil, &ClassifiedError{Class: FailureConfiguration, Code: "unit_manifest_too_large",
			Stage: UnitBuild, Message: "The tool exports exceed the maximum tool manifest size."}
	}
	return manifest, nil
}

func openUnitMise(path, platform string) (*os.File, int64, error) {
	identity, err := WorkspaceInstallerIdentity(platform)
	if err != nil {
		return nil, 0, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, unitLocalError("unit_mise_missing", "The pinned tool installer is unavailable.", err)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err == nil && !strings.HasSuffix(identity, hex.EncodeToString(hash.Sum(nil))) {
		err = errors.New("the pinned tool installer checksum changed")
	}
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, size, nil
}

func (b BuildxBuilder) installToolUnitArchive(ctx context.Context, files map[string]probeArchiveFile, args ...string) ([]byte, error) {
	// The pinned installer is over 130 MB. Backpressure from the Docker stdin
	// pipe keeps only a small part of it in the Worker at a time.
	input, archive := io.Pipe()
	stop := context.AfterFunc(ctx, func() { _ = input.CloseWithError(ctx.Err()) })
	defer stop()
	archiveDone := make(chan error, 1)
	go func() {
		err := writeCapabilityProbeArchive(archive, files)
		_ = archive.CloseWithError(err)
		archiveDone <- err
	}()
	output, err := b.unitDocker(ctx, input, args...)
	_ = input.Close()
	archiveErr := <-archiveDone
	if err == nil {
		err = archiveErr
	}
	return output, err
}

const unitInstallScript = `
mkdir -p .build
tar -xf - --strip-components=1 -C .build
backend=$1
check=$2
version=$3
export HOME="$PWD/.build/home" TMPDIR="$PWD/.build/tmp"
mkdir -p "$HOME" "$TMPDIR"
if [ "$backend" = playwright ]; then
    mkdir browser
    mv .build/package.json .build/package-lock.json browser/
    npm_config_cache="$PWD/.build/npm" npm ci --ignore-scripts --omit=dev --no-audit --no-fund --prefix browser >&2
    PLAYWRIGHT_BROWSERS_PATH="$PWD/browsers" /usr/local/bin/node browser/node_modules/playwright/cli.js install chromium >&2
else
    export XDG_CONFIG_HOME="$HOME/config" MISE_ALL_COMPILE=0 MISE_NODE_COMPILE=0 MISE_USE_VERSIONS_HOST=0
    export MISE_DATA_DIR="$PWD/data" MISE_CACHE_DIR="$PWD/.build/cache" MISE_CONFIG_DIR="$PWD/.build"
    export MISE_STATE_DIR="$PWD/.build/state" MISE_CONFIG_FILE="$PWD/.build/mise.toml" MISE_TRUSTED_CONFIG_PATHS="$PWD/.build"
    .build/mise --no-hooks install --locked >&2
    .build/mise --no-hooks ls "$backend" --current --installed --offline --json >.build/installed.json
    .build/mise --no-hooks --locked env --json >.build/environment.json
fi
/usr/local/bin/node .build/unit-install.mjs "$backend" "$check" "$version"
rm -r -- .build
chown -R root:root .
chmod -R go-w,a+rX .
`

func (b BuildxBuilder) unitDocker(ctx context.Context, input io.Reader, args ...string) ([]byte, error) {
	command := exec.Command(first(b.DockerBinary, "docker"), args...)
	command.Stdin = input
	stderr := &commandOutput{}
	command.Stderr = stderr
	output, err := runOwnedCommand(ctx, command)
	if err != nil {
		output = append(output, stderr.Bytes()...)
	}
	return output, err
}

func unitLocalError(code, message string, cause error) error {
	return &ClassifiedError{Class: FailureInfrastructure, Code: code, Stage: "tool_unit", Message: message, Err: cause}
}

func (b BuildxBuilder) unitName(attempt ToolUnitAttempt, role string) string {
	return "pandbox-" + b.OwnerScope + "-" + role + "-" + attempt.ID[:32]
}

func (b BuildxBuilder) unitLabels(attempt ToolUnitAttempt) map[string]string {
	labels := map[string]string{
		"io.pandbox.managed": "true", "io.pandbox.installation-id": b.OwnerScope,
		artifact.ToolUnitVolumeLabel: attempt.InstallKey, artifact.ToolUnitAttemptLabel: attempt.ID,
	}
	for key, value := range b.ImageLabels {
		if _, protected := labels[key]; !protected {
			labels[key] = value
		}
	}
	return labels
}

func unitMountFlag(volume, target string, readonly bool) string {
	flag := "type=volume,src=" + volume + ",dst=" + target + ",volume-nocopy"
	if readonly {
		flag += ",readonly"
	}
	return flag
}

func (b BuildxBuilder) makeUnitVolume(ctx context.Context, attempt ToolUnitAttempt, name string) error {
	labels := b.unitLabels(attempt)
	if name == attempt.Volume {
		labels["io.pandbox.role"] = artifact.ToolUnitVolumeRole
	}
	out, err := b.unitDocker(ctx, nil, appendDockerLabels([]string{"volume", "create"}, labels, name)...)
	if err != nil || strings.TrimSpace(string(out)) != name {
		return unitLocalError("unit_volume_create_failed", "The named tool volume was not created.", err)
	}
	present, err := b.unitVolumePresent(ctx, attempt, name)
	if err != nil || !present {
		return errors.Join(err, unitLocalError("unit_volume_unavailable", "The named tool volume could not be verified.", nil))
	}
	return nil
}

// poolCgroupArgs places a preparation unit in the installation's sandbox
// pool, checked before every run: the parent must be this installation's,
// running, and hold exactly the budget the Manager computes for this
// Engine, read back from its cgroup. A unit never starts below a stopped or
// unconfirmed parent, and never outside a pool this Engine supports.
func (b BuildxBuilder) poolCgroupArgs(ctx context.Context) ([]string, error) {
	if b.PoolRecord == nil {
		return nil, nil
	}
	record, err := b.PoolRecord(ctx)
	if err != nil {
		return nil, refusedPool(err)
	}
	engine, err := b.inspectLocalEngine(ctx)
	if err != nil {
		return nil, err
	}
	platform := appRuntime.ResourcePoolEngine{CgroupDriver: engine.CgroupDriver, CgroupVersion: engine.CgroupVersion,
		SliceMounted: b.PoolSlice != nil, OperatingSystem: engine.OperatingSystem, MacPhysicalCPUs: b.MacPhysicalCPUs}
	budget, unsupported, err := appRuntime.PlanResourcePool(platform,
		&appRuntime.EngineCapacity{CPUs: engine.CPUs, MemoryBytes: engine.MemoryBytes})
	kind := appRuntime.ChoosePoolParent(platform, record, unsupported)
	// Only an installation that never had a pool runs without one.
	if kind == appRuntime.PoolParentNone && record == (appRuntime.ResourcePoolRecord{}) {
		return nil, nil
	}
	parent, pathErr := record.CgroupParent()
	if kind == appRuntime.PoolParentNone || err != nil || pathErr != nil {
		return nil, refusedPool(errors.Join(err, pathErr))
	}
	switch kind {
	case appRuntime.PoolParentSlice:
		err = b.confirmPoolSlice(record, parent, budget)
	case appRuntime.PoolParentContainer:
		err = b.confirmPoolContainer(ctx, record.ContainerID, budget)
	default:
		err = refusedPool(errors.New("pool driver changed"))
	}
	if err != nil {
		return nil, err
	}
	return []string{"--cgroup-parent", parent}, nil
}

func refusedPool(err error) error {
	return unitLocalError("resource_pool_unavailable", "The shared sandbox resource limit is not confirmed; tool preparation waits for it.", err)
}

// confirmPoolSlice requires this installation's recorded slice and reads
// its limits back from the read-only mount.
func (b BuildxBuilder) confirmPoolSlice(record appRuntime.ResourcePoolRecord, parent string, budget appRuntime.ResourcePoolBudget) error {
	if parent != appRuntime.PoolSliceName(b.OwnerScope) || record.Revision == 0 {
		return refusedPool(errors.New("unconfirmed pool slice"))
	}
	if _, err := appRuntime.ReadPoolSlice(b.PoolSlice, budget); err != nil {
		return refusedPool(err)
	}
	return nil
}

// confirmPoolContainer requires the running parent container of this
// installation and reads its limits back from inside it.
func (b BuildxBuilder) confirmPoolContainer(ctx context.Context, id string, budget appRuntime.ResourcePoolBudget) error {
	out, err := b.unitDocker(ctx, nil, "container", "inspect", "--format", `{{.State.Running}} {{index .Config.Labels "io.pandbox.role"}} {{index .Config.Labels "io.pandbox.installation-id"}}`, id)
	if err != nil || strings.TrimSpace(string(out)) != "true "+appRuntime.ResourcePoolParentRole+" "+b.OwnerScope {
		return refusedPool(err)
	}
	out, err = b.unitDocker(ctx, nil, "exec", id, "/bin/sh", "-c", budget.ReadScript())
	if err := errors.Join(err, budget.VerifyLimits(string(out))); err != nil {
		return refusedPool(err)
	}
	return nil
}

func (b BuildxBuilder) startUnitContainer(ctx context.Context, job ToolUnitJob, limits []string, name, network string, mounts ...string) error {
	pool, err := b.poolCgroupArgs(ctx)
	if err != nil {
		return err
	}
	args := append(append([]string{"run", "-d"}, limits...), pool...)
	args = append(args, "--name", name, "--pull=never", "--read-only", "--init", "--network", network, "--user=0:0",
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER", "--cap-add", "SETUID", "--cap-add", "SETGID", "--cap-add", "KILL",
		"--security-opt", "no-new-privileges=true")
	for _, mount := range mounts {
		args = append(args, "--mount", mount)
	}
	out, err := b.unitDocker(ctx, nil, appendDockerLabels(args, b.unitLabels(*job.Attempt), job.Verification.Base.ImageID, "/bin/sleep", "infinity")...)
	if err != nil || !fullContainerID.MatchString(strings.TrimSpace(string(out))) {
		return unitLocalError("unit_container_create_failed", "The tool preparation container was not created.", err)
	}
	return nil
}
