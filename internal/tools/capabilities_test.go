package tools

import (
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func TestCodexLaunchBindingUsesArtifactEvidenceNotReleaseNumber(t *testing.T) {
	artifact := Artifact{BuildKey: "key", Tool: "codex", Version: "9.99.0", Image: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64", BaseImage: "base", RecipeRevision: CurrentRecipeRevision, SourceIdentity: "npm:9.99.0", Integrity: "sha512-x", BuildInputDigest: "lock"}
	evidence := testArtifactEvidence(artifact)
	selection := environment.Resolution{}
	applyCodexEnvironmentBinding(&selection, evidence)
	if selection.CodexAdapterContract != CodexObserverContractV1 || selection.CodexMetadataProvider != CodexObserverProviderV1 || selection.CodexCapabilityEvidence != CodexProbeProfileV3 {
		t.Fatalf("binding = %+v", selection)
	}
}

func TestCodexOptionalObserverFailureKeepsVerifiedPlainTUI(t *testing.T) {
	artifact := Artifact{BuildKey: "key", Tool: "codex", Version: "9.99.0", Image: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64", BaseImage: "base", RecipeRevision: CurrentRecipeRevision, SourceIdentity: "npm:9.99.0", Integrity: "sha512-x", BuildInputDigest: "lock"}
	evidence := testArtifactEvidence(artifact)
	evidence.Codex.Observer = CapabilityResult{Status: CapabilityUnsupported, ReasonCode: "observer_protocol_mismatch"}
	selection := environment.Resolution{}
	applyCodexEnvironmentBinding(&selection, evidence)
	if selection.CodexAdapterContract != "" || selection.CodexMetadataProvider != "legacy-process-v1" {
		t.Fatalf("plain binding = %+v", selection)
	}
}

func TestCodexObservedLaunchRequiresVerifiedAppServerAuth(t *testing.T) {
	artifact := Artifact{BuildKey: "key", Tool: "codex", Version: "9.99.0", Image: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64", BaseImage: "base", RecipeRevision: CurrentRecipeRevision, SourceIdentity: "npm:9.99.0", Integrity: "sha512-x", BuildInputDigest: "lock"}
	for _, status := range []string{CapabilityUnsupported, CapabilityProbeError} {
		t.Run(status, func(t *testing.T) {
			evidence := testArtifactEvidence(artifact)
			evidence.Codex.AppServer = CapabilityResult{Status: status, ReasonCode: "app_server_auth_unavailable"}
			selection := environment.Resolution{}
			applyCodexEnvironmentBinding(&selection, evidence)
			if selection.CodexAdapterContract != "" || selection.CodexMetadataProvider != "legacy-process-v1" {
				t.Fatalf("unverified app-server selected observed launcher: %+v", selection)
			}
		})
	}
}

func testArtifactEvidence(artifact Artifact) ArtifactEvidence {
	verified := CapabilityResult{Status: CapabilityVerified}
	return ArtifactEvidence{SchemaVersion: CapabilityEvidenceVersion, LocalImage: localTestImage(artifact.Image), Image: artifact.Image, BuildKey: artifact.BuildKey, Platform: artifact.Platform, BaseImage: artifact.BaseImage, RecipeRevision: artifact.RecipeRevision, SourceIdentity: artifact.SourceIdentity, SourceIntegrity: artifact.Integrity, BuildInputDigest: artifact.BuildInputDigest, Tool: artifact.Tool, Version: artifact.Version, ProbeProfile: CodexProbeProfileV3, Codex: &CodexCapabilityReport{ManagedExec: verified, PlainTUI: verified, AppServer: verified, AuthOwner: verified, Observer: CapabilityResult{Status: CapabilityVerified, AdapterContract: CodexObserverContractV1, MetadataProvider: CodexObserverProviderV1}}}
}
