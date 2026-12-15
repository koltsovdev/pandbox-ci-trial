//go:build e2e

package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/moby/moby/client"
)

// seedReadyDefaultE2E publishes a prebuilt, immutable workspace fixture through
// the same profile CAS boundary as the worker. The cold environment family
// exercises the worker and artifact queue separately.
func seedReadyDefaultE2E(t *testing.T, ctx context.Context, store *mongodb.Store, baseImage, workspaceImage string) environment.Profile {
	t.Helper()
	if workspaceImage == "" {
		t.Fatal("PANDBOX_TEST_WORKSPACE_IMAGE is required for the API E2E")
	}
	profile, err := store.EnvironmentProfile(ctx, "owner", environment.DefaultProfileID)
	if err != nil {
		t.Fatal(err)
	}
	if profile.ReadyForCreate(time.Now()) {
		return profile
	}
	resolution := readyWorkspaceResolutionE2E(t, ctx, baseImage, workspaceImage)
	now := resolution.ResolvedAt
	if applied, err := store.SetLegacyFixtureTarget(ctx, profile.ID, profile.Revision, resolution, now); err != nil || !applied {
		t.Fatalf("set E2E Default desired: applied=%t err=%v", applied, err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, profile.Revision, resolution.EnvironmentFingerprint, resolution, now); err != nil || !applied {
		t.Fatalf("publish E2E Default ready: applied=%t err=%v", applied, err)
	}
	profile, err = store.EnvironmentProfile(ctx, "owner", profile.ID)
	if err != nil || !profile.ReadyForCreate(now) {
		t.Fatalf("E2E Default readiness: profile=%+v err=%v", profile, err)
	}
	return profile
}

// Both provider and API journeys consume the same inspected immutable fixture.
func readyWorkspaceResolutionE2E(t *testing.T, ctx context.Context, baseImage, workspaceImage string) environment.Resolution {
	t.Helper()
	localImage := e2eLocalImage(t, ctx, workspaceImage)
	now := time.Now().UTC()
	resolution := environment.Resolution{
		ResolvedAt: now, ValidUntil: now.Add(2 * time.Hour), Platform: localImage.Platform,
		BaseImage: baseImage, BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "prebuilt-fixture", BuildInputDigest: "e2e-fixture",
		Tools: []environment.Tool{
			{ID: "codex", Version: "0.157.0", Backend: "npm", SourceIdentity: "npm:@openai/codex@0.157.0", CatalogRev: 1},
			{ID: "claude", Version: "2.1.311", Backend: "npm", SourceIdentity: "npm:@anthropic-ai/claude-code@2.1.311", CatalogRev: 1},
			{ID: "gitlab-cli", Version: "1.116.0", Backend: "aqua", SourceIdentity: "gitlab-cli:v1.116.0", CatalogRev: 1},
		},
		WorkspaceImage: localImage.ImageID, LocalImage: localImage, Services: []environment.Service{},
		CodexCapabilityEvidence: "e2e-prebuilt-codex", CodexAdapterContract: tools.CodexObserverContractV1,
		CodexMetadataProvider: tools.CodexObserverProviderV1,
	}
	var err error
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, err = resolution.Identity()
	if err != nil {
		t.Fatal(err)
	}
	return resolution
}

func e2eLocalImage(t *testing.T, ctx context.Context, reference string) artifact.LocalImage {
	t.Helper()
	engine, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	info, err := engine.Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := engine.ImageInspect(ctx, reference)
	if err != nil {
		t.Fatal(err)
	}
	identity := artifact.LocalImage{EngineID: info.Info.ID, ImageID: inspected.ID, Platform: inspected.Os + "/" + inspected.Architecture}
	if err := identity.Validate(); err != nil {
		t.Fatal(err)
	}
	return identity
}

type e2eLocalToolCatalog struct {
	base artifact.LocalImage
	unit *artifact.ToolUnit
}

func (c e2eLocalToolCatalog) ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	return c.base, c.unit, nil
}
func (c e2eLocalToolCatalog) ConfirmToolUnitUse(_ context.Context, units []artifact.ToolUnit) (bool, error) {
	return c.unit != nil && len(units) == 1 && units[0].SameToolGeneration(*c.unit), nil
}

func seedMountedCodexE2E(t *testing.T, ctx context.Context, installation, baseImage, bundleImage string) e2eLocalToolCatalog {
	t.Helper()
	base, bundle := e2eLocalImage(t, ctx, baseImage), e2eLocalImage(t, ctx, bundleImage)
	if bundle.EngineID != base.EngineID || bundle.Platform != base.Platform {
		t.Fatal("Codex fixture must be local to the login Engine and platform")
	}
	attempt := appRuntime.NewRequestID("codex-fixture")
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(bundle.ImageID)))
	marker := fmt.Sprintf("{\"attempt\":%q,\"install\":%q}\n", attempt, key)
	unit := artifact.ToolUnit{QueueKey: key, InstallKey: key, EngineID: base.EngineID, AttemptID: attempt,
		Volume: "pandbox-" + installation + "-" + attempt, ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(marker))),
		Verification: key, CodexAuthOwner: true, Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"codex"}}}
	labels := ciResourceLabels(t)
	labels["io.pandbox.managed"], labels["io.pandbox.installation-id"] = "true", installation
	labels[artifact.ToolUnitVolumeLabel], labels[artifact.ToolUnitAttemptLabel] = key, attempt
	labels["io.pandbox.role"] = artifact.ToolUnitVolumeRole
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	created, err := docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: unit.Volume, Labels: labels})
	if err != nil || created.Volume.Name != unit.Volume || created.Volume.Labels[artifact.ToolUnitAttemptLabel] != attempt {
		t.Fatalf("create the exact Codex fixture volume: %v", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if _, err := docker.VolumeRemove(cleanup, unit.Volume, client.VolumeRemoveOptions{}); err != nil {
			t.Errorf("remove the Codex fixture volume: %v", err)
		}
	})
	args := []string{"run", "--rm", "--pull=never", "--network=none", "--read-only", "--user=0:0", "--entrypoint=/bin/sh",
		"--mount", "type=volume,source=" + unit.Volume + ",target=" + unit.Root() + ",volume-nocopy"}
	for key, value := range labels {
		args = append(args, "--label", key+"="+value)
	}
	args = append(args, bundle.ImageID, "-ceu", `
cp -a /bundle/bin /bundle/codex "$1/"
test -x "$1/bin/codex"
printf '%s' "$2" > "$1/complete.json"
chmod 0444 "$1/complete.json"
`, "seed-codex-unit", unit.Root(), marker)
	if output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("seed Codex fixture volume: %v: %s", err, strings.TrimSpace(string(output)))
	}
	return e2eLocalToolCatalog{base: base, unit: &unit}
}
