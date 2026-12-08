package integrations

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type refusingCatalog struct {
	testIntegrationCatalog
	allowed bool
	found   *artifact.Ref
	refs    atomic.Int32
}

func (c *refusingCatalog) ConfirmArtifactUse(context.Context, artifact.Ref) (bool, error) {
	c.refs.Add(1)
	return c.allowed, nil
}

func (c *refusingCatalog) ArtifactForLocalImage(_ context.Context, local artifact.LocalImage) (artifact.Ref, bool, error) {
	if c.found == nil || c.found.LocalImage != local {
		return artifact.Ref{}, false, nil
	}
	return *c.found, true, nil
}

type countingInstallerRuntime struct {
	*fakeRuntime
	sandboxes, installers atomic.Int32
}

func (r *countingInstallerRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	r.sandboxes.Add(1)
	return r.fakeRuntime.EnsureSandbox(ctx, spec)
}

func (r *countingInstallerRuntime) EnsureToolInstaller(ctx context.Context, spec appRuntime.ToolInstallerSpec) (appRuntime.ProvisioningResult, error) {
	r.installers.Add(1)
	return r.fakeRuntime.EnsureToolInstaller(ctx, spec)
}

func bindingTestLocal(seed string) artifact.LocalImage {
	return artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat(seed, 64), Platform: "linux/amd64"}
}

// TestCodexToolBindingIsConfirmedBeforeEveryDockerStep resumes a stored
// binding at both external steps, as after a restart: a refused confirmation
// stops provisioning before Docker is called.
func TestCodexToolBindingIsConfirmedBeforeEveryDockerStep(t *testing.T) {
	for _, step := range []codexConnectionStep{stepEnsureContainer, stepEnsureTools} {
		t.Run(string(step), func(t *testing.T) {
			runtime := &countingInstallerRuntime{fakeRuntime: &fakeRuntime{}}
			service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
			catalog := &refusingCatalog{}
			service.toolCatalog = catalog
			metadata := lifecycleRegressionMetadata(connectionProvisioning, step)
			metadata.ContainerDispatch = dispatchNotStarted
			ref := artifact.Ref{BuildKey: strings.Repeat("c", 64), Generation: 2, LocalImage: bindingTestLocal("b")}
			metadata.ToolLocalImage, metadata.ToolArtifact = ref.LocalImage, &ref
			state := reserveLifecycleRegression(t, service, metadata)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _, err := service.provisionCodexOwner(ctx, state)
			if err == nil || !permanentCodexProvisioningError(err) {
				t.Fatalf("refusal = %v", err)
			}
			if catalog.refs.Load() == 0 || runtime.sandboxes.Load() != 0 || runtime.installers.Load() != 0 {
				t.Fatalf("confirmations=%d sandboxes=%d installers=%d", catalog.refs.Load(), runtime.sandboxes.Load(), runtime.installers.Load())
			}
		})
	}
}

// TestCodexToolBindingFollowsTheStoredMetadata checks the open root derived
// from each lifecycle state, which is written by the same compare-and-set.
func TestCodexToolBindingFollowsTheStoredMetadata(t *testing.T) {
	ref := artifact.Ref{BuildKey: strings.Repeat("c", 64), Generation: 2, LocalImage: bindingTestLocal("b")}
	for _, tc := range []struct {
		name  string
		phase codexConnectionPhase
		step  codexConnectionStep
		from  codexConnectionStep
		live  bool
	}{
		{"selected", connectionProvisioning, stepResolveSpec, "", false},
		{"container", connectionProvisioning, stepEnsureContainer, "", true},
		{"installer", connectionProvisioning, stepRecordTools, "", true},
		{"installer_removed", connectionProvisioning, stepEnsureStart, "", false},
		{"closing_from_tools", connectionClosing, stepCleanupInstaller, stepEnsureTools, true},
		{"closing_after_tools", connectionClosing, stepCleanupInstaller, stepVerifyAndAccept, false},
		{"closed", connectionClosed, stepDeleteConnection, stepEnsureTools, false},
	} {
		metadata := lifecycleRegressionMetadata(tc.phase, tc.step)
		metadata.CloseFromStep = tc.from
		metadata.ToolLocalImage, metadata.ToolArtifact = ref.LocalImage, &ref
		binding := codexToolBinding(metadata)
		if (binding != nil) != tc.live || binding != nil && (binding.Artifact != ref || binding.Holder != metadata.Generation) {
			t.Errorf("%s: binding = %+v", tc.name, binding)
		}
	}
	// A record stored before generations were recorded names only its image.
	metadata := lifecycleRegressionMetadata(connectionProvisioning, stepEnsureTools)
	metadata.ToolLocalImage = ref.LocalImage
	if binding := codexToolBinding(metadata); binding == nil || binding.Artifact != (artifact.Ref{LocalImage: ref.LocalImage}) {
		t.Fatalf("legacy binding = %+v", binding)
	}
}

// TestPublishRetentionBindingsCompletesRecordsOfThePreviousRelease derives
// the binding of a live record stored without one, as after the deploy of
// this release or a return from a rollback, before retention may run.
func TestPublishRetentionBindingsCompletesRecordsOfThePreviousRelease(t *testing.T) {
	service := lifecycleRegressionService(t, &fakeRuntime{}, fixedOwnerVersions(1))
	ref := artifact.Ref{BuildKey: strings.Repeat("c", 64), Generation: 4, LocalImage: bindingTestLocal("b")}
	catalog := &refusingCatalog{allowed: true, found: &ref}
	service.toolCatalog = catalog
	metadata := lifecycleRegressionMetadata(connectionProvisioning, stepEnsureTools)
	metadata.ToolLocalImage = ref.LocalImage
	stored, _, err := service.connections.create(context.Background(), "owner", metadata)
	if err != nil {
		t.Fatal(err)
	}
	// The previous release writes versions without the open binding.
	stored.Record.ImageBinding = nil
	encoded, _ := json.Marshal(stored.Metadata)
	if _, _, err := service.connections.credentials.ReplaceIfCurrent(context.Background(), "owner", stored.Record, encoded); err != nil {
		t.Fatal(err)
	}
	if err := service.PublishRetentionBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err := service.connections.load(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if current.Record.ImageBinding == nil || current.Record.ImageBinding.Artifact != ref || current.Metadata.ToolArtifact == nil || *current.Metadata.ToolArtifact != ref {
		t.Fatalf("binding = %+v metadata = %+v", current.Record.ImageBinding, current.Metadata.ToolArtifact)
	}
	// A second publication is a no-op.
	if err := service.PublishRetentionBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	again, _ := service.connections.load(context.Background(), "owner")
	if again.Metadata.Revision != current.Metadata.Revision {
		t.Fatal("an unchanged binding was written again")
	}
}
