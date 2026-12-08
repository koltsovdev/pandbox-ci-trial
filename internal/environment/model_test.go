package environment

import (
	"encoding/json"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCurrentCandidateRespectsLatestDeadline(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ready := &Resolution{WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}, Platform: "linux/amd64", BuildContract: LegacyWorkspaceBuildContract, ValidUntil: now.Add(time.Second)}
	ready.WorkspaceBuildKey, ready.EnvironmentFingerprint, _ = ready.Identity()
	profile := Profile{Status: "ready", Definition: Definition{Tools: []ToolChoice{{ID: "go", Selector: Selector{Kind: SelectLatest}}}}, Desired: ready, Ready: ready}
	profile.PublishedDefinition = profile.Definition.PublicationDefinition()
	if !profile.CandidateReady(now) || profile.CandidateReady(now.Add(time.Second)) {
		t.Fatal("Latest candidate did not respect its deadline")
	}
	if admission := profile.DecideAdmission(now.Add(time.Second)); admission.State != AdmissionAdmitted || admission.MetadataFresh {
		t.Fatalf("catalog expiry took away the verified release: %+v", admission)
	}
	profile.Definition.Tools[0].Selector = Selector{Kind: SelectExact, Version: "1.19.13"}
	profile.PublishedDefinition = profile.Definition.PublicationDefinition()
	if !profile.CandidateReady(now.Add(7 * 24 * time.Hour)) {
		t.Fatal("Exact acquired Latest expiry")
	}
}

func TestSelectorKeepsExactCurrentReleaseFixed(t *testing.T) {
	if err := (Selector{Kind: SelectLatest}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Selector{Kind: SelectExact, Version: "17.0.20+8"}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []Selector{{Kind: SelectLatest, Version: "1.2.3"}, {Kind: SelectExact}, {Kind: SelectExact, Version: " latest "}, {Kind: "compatible", Version: "1.2.3"}} {
		if err := selector.Validate(); err == nil {
			t.Fatalf("accepted invalid selector %+v", selector)
		}
	}
}

func TestResolutionSeparatesWorkspaceAndServiceIdentity(t *testing.T) {
	baseline := Resolution{Platform: "linux/amd64", BaseImage: "base@sha256:abc", BuildContract: "definition-1", InstallerIdentity: "mise@sha256:123", BuildInputDigest: "lock-1", Tools: []Tool{{ID: "go", Version: "1.19.13", Backend: "core:go", SourceIdentity: "go:1.19.13"}, {ID: "node", Version: "18.20.8", Backend: "core:node", SourceIdentity: "node:18.20.8"}}, WorkspaceImage: "workspace@sha256:def", Services: []Service{{ID: "mongo", Version: "4.4.29", Image: "mongo@sha256:456", PlatformDigest: "sha256:789", MongoMode: "standalone"}}}
	key, fingerprint, err := baseline.Identity()
	if err != nil {
		t.Fatal(err)
	}
	changed := baseline
	changed.Services = []Service{{ID: "mongo", Version: "7.0.30", Image: "mongo@sha256:987", PlatformDigest: "sha256:654", MongoMode: "replica_set"}}
	serviceKey, serviceFingerprint, err := changed.Identity()
	if err != nil {
		t.Fatal(err)
	}
	if serviceKey != key || serviceFingerprint == fingerprint {
		t.Fatalf("service change: build %s/%s fingerprint %s/%s", key, serviceKey, fingerprint, serviceFingerprint)
	}
	changed = baseline
	changed.WorkspaceImage = ""
	plannedKey, plannedFingerprint, err := changed.Identity()
	if err != nil || plannedKey != key || plannedFingerprint != fingerprint {
		t.Fatalf("build publication changed planned identity: %s/%s, %v", plannedKey, plannedFingerprint, err)
	}
	changed = baseline
	changed.Tools = []Tool{baseline.Tools[1], baseline.Tools[0]}
	reordered, _, err := changed.Identity()
	if err != nil || reordered != key {
		t.Fatalf("tool order changed identity: %s, %v", reordered, err)
	}
	changed.Tools[0].CatalogRev = 99
	withNewCatalogRevision, _, err := changed.Identity()
	if err != nil || withNewCatalogRevision != key {
		t.Fatalf("catalog refresh changed identical build: %s, %v", withNewCatalogRevision, err)
	}
	changed = baseline
	changed.Tools = append([]Tool(nil), baseline.Tools...)
	changed.Tools[0].Backend = "aqua:go"
	backendKey, _, err := changed.Identity()
	if err != nil || backendKey == key {
		t.Fatalf("backend change reused identity: %s, %v", backendKey, err)
	}
	for _, field := range []string{"base", "build contract"} {
		changed = baseline
		if field == "base" {
			changed.BaseImage = "base@sha256:new"
		} else {
			changed.BuildContract = "definition-2"
		}
		changedKey, _, err := changed.Identity()
		if err != nil || changedKey == key {
			t.Fatalf("changed %s reused the old image identity: %s, %v", field, changedKey, err)
		}
	}

}

func TestDefaultDefinitionAndServiceOptions(t *testing.T) {
	definition := DefaultDefinition()
	if err := definition.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(definition.Tools) != 4 || definition.Tools[0].ID != "codex" || definition.Tools[1].ID != "claude" || definition.Tools[2].ID != "gitlab-cli" || definition.Tools[3].ID != "github-cli" || definition.Tools[0].Selector.Kind != SelectLatest || definition.Tools[1].Selector.Kind != SelectLatest || definition.Tools[2].Selector.Kind != SelectLatest || definition.Tools[3].Selector.Kind != SelectLatest {
		t.Fatalf("default = %+v", definition)
	}
	definition.Services = []ServiceChoice{{ID: "mongo", Selector: Selector{Kind: SelectExact, Version: "4.4.29"}, MongoMode: "replica_set"}}
	if err := definition.Validate(); err != nil {
		t.Fatal(err)
	}
	definition.Services[0].MongoMode = "arbitrary"
	if err := definition.Validate(); err == nil {
		t.Fatal("accepted unsupported Mongo mode")
	}
}

func TestComponentOrderValidatedAndRoundTrips(t *testing.T) {
	definition := Definition{Tools: []ToolChoice{{ID: "go", Selector: Selector{Kind: SelectLatest}}}, Services: []ServiceChoice{{ID: "postgres", Selector: Selector{Kind: SelectLatest}}}, ComponentOrder: []string{"services:postgres", "tools:go"}}
	if err := definition.Validate(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(definition)
	if err != nil {
		t.Fatal(err)
	}
	var restored Definition
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(definition, restored) {
		t.Fatalf("round trip = %+v", restored)
	}
	for _, order := range [][]string{{"tools:go"}, {"tools:go", "tools:go"}, {"tools:go", "services:redis"}} {
		definition.ComponentOrder = order
		if err := definition.Validate(); err == nil {
			t.Fatalf("accepted invalid order %v", order)
		}
	}
	definition.ComponentOrder = nil
	if err := definition.Validate(); err != nil {
		t.Fatal("legacy definition rejected", err)
	}
}
