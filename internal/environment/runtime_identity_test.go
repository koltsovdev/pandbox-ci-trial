package environment

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestRuntimeIdentityIsCompatibleWithPreviousProfile(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	definition := Definition{Tools: []ToolChoice{{ID: "go", Selector: Selector{Kind: SelectExact, Version: "1.27.2"}}}}
	release := Resolution{
		ResolvedAt: now, Platform: "linux/amd64", BaseImage: "sha256:original",
		BuildContract: LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "frozen",
		Tools:          []Tool{{ID: "go", Version: "1.27.2", Backend: "core:go", SourceIdentity: "go:1.27.2"}},
		WorkspaceImage: "sha256:" + strings.Repeat("a", 64),
	}
	release.LocalImage = artifact.LocalImage{EngineID: "engine", ImageID: release.WorkspaceImage, Platform: release.Platform}
	var err error
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
	if err != nil {
		t.Fatal(err)
	}
	release.RuntimeIdentity = strings.Repeat("b", 64)
	if key, fingerprint, err := release.Identity(); err != nil || key != release.WorkspaceBuildKey || fingerprint != release.EnvironmentFingerprint {
		t.Fatalf("optional observation changed the established identity: %s %s %v", key, fingerprint, err)
	}
	profile := Profile{ID: "profile", Definition: definition, Status: "ready", PublishedDefinition: definition.PublicationDefinition(), Desired: &release, Ready: &release}
	newDocument, err := bson.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := bson.Raw(newDocument).Lookup("ready", "runtime_identity").StringValueOK(); !ok || got != release.RuntimeIdentity {
		t.Fatalf("BSON runtime identity was not saved: %q", got)
	}
	payload, err := json.Marshal(profile)
	if err != nil || strings.Contains(string(payload), release.RuntimeIdentity) {
		t.Fatalf("worker observation reached the profile API: %s %v", payload, err)
	}

	// Previous-release shape for the fields used by identity and admission.
	type previousResolution struct {
		ResolvedAt             time.Time           `bson:"resolved_at"`
		Platform               string              `bson:"platform"`
		BaseImage              string              `bson:"base_image"`
		BuildContract          string              `bson:"build_contract"`
		InstallerIdentity      string              `bson:"installer_identity"`
		BuildInputDigest       string              `bson:"build_input_digest"`
		Tools                  []Tool              `bson:"tools"`
		Browser                *BrowserChoice      `bson:"browser,omitempty"`
		Services               []Service           `bson:"services"`
		WorkspaceBuildKey      string              `bson:"workspace_build_key"`
		EnvironmentFingerprint string              `bson:"environment_fingerprint"`
		WorkspaceImage         string              `bson:"workspace_image"`
		LocalImage             artifact.LocalImage `bson:"local_image"`
	}
	var previous struct {
		ID                  string             `bson:"_id"`
		Definition          Definition         `bson:"definition"`
		Status              string             `bson:"status"`
		PublishedDefinition string             `bson:"published_definition"`
		Desired             previousResolution `bson:"desired"`
		Ready               previousResolution `bson:"ready"`
	}
	if err := bson.Unmarshal(newDocument, &previous); err != nil {
		t.Fatal(err)
	}
	oldDocument, err := bson.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	var reread Profile
	if err := bson.Unmarshal(oldDocument, &reread); err != nil {
		t.Fatal(err)
	}
	if reread.Ready == nil || reread.Ready.RuntimeIdentity != "" || !reread.ReadyForCreate(now) || reread.Ready.ReleaseID() != release.ReleaseID() {
		t.Fatalf("previous reader/writer did not preserve admission: %+v", reread)
	}
}
