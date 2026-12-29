package environment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
)

func TestUnitSessionRequiresACompositionAwareManager(t *testing.T) {
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	release := Resolution{LocalImage: base, WorkspaceImage: base.ImageID, BaseImage: base.ImageID, Platform: base.Platform,
		EnvironmentFingerprint: "composition", Composition: &ToolComposition{Verification: artifact.ToolUnitVerification{Base: base}}}
	frozen := release.FreezeForSession()
	if frozen.WorkspaceImage != "" || frozen.LocalImage != (artifact.LocalImage{}) {
		t.Fatal("unit-backed session would admit its base as a complete workspace to an older Manager")
	}
	if frozen.FrozenSandboxImage() != base || frozen.ReleaseID() != release.ReleaseID() {
		t.Fatal("freezing lost the exact base or release identity")
	}
	encoded, err := json.Marshal(frozen)
	var public Resolution
	if err != nil || json.Unmarshal(encoded, &public) != nil || public.LocalImage != base || public.WorkspaceImage != base.ImageID {
		t.Fatalf("the API lost the actual local image of a unit session: %s, %v", encoded, err)
	}
	release.Composition = nil
	legacy := release.FreezeForSession()
	if legacy.WorkspaceImage != base.ImageID || legacy.FrozenSandboxImage() != base {
		t.Fatal("freezing changed a legacy workspace image binding")
	}
}

func publishedFixture(now time.Time) Profile {
	r := Resolution{ResolvedAt: now.Add(-2 * time.Hour), ValidUntil: now.Add(-time.Hour), Platform: "linux/arm64", BuildContract: LegacyWorkspaceBuildContract, BuildInputDigest: "lock", Tools: []Tool{{ID: "codex", Version: "1", SourceIdentity: "npm:codex@1"}}, Services: []Service{}, LocalImage: artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/arm64"}}
	r.WorkspaceImage = r.LocalImage.ImageID
	r.WorkspaceBuildKey, r.EnvironmentFingerprint, _ = r.Identity()
	p := Profile{ID: "p", Revision: 1, Status: "failed", Definition: Definition{Tools: []ToolChoice{{ID: "codex", Selector: Selector{Kind: SelectLatest}}}, Services: []ServiceChoice{}}, Desired: &r, Ready: &r, Preparation: &Preparation{State: "failed", ReasonCode: "subprocess_failed"}}
	p.PublishedDefinition = p.Definition.PublicationDefinition()
	return p
}

func TestAdmissionUsesLastVerifiedReleaseRegardlessOfCandidate(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		change func(*Profile)
		state  string
	}{
		{"refresh_failed", func(*Profile) {}, AdmissionAdmitted},
		{"candidate_changed", func(p *Profile) { r := *p.Desired; r.EnvironmentFingerprint = "next"; p.Desired = &r }, AdmissionAdmitted},
		{"candidate_preparing", func(p *Profile) {
			r := *p.Desired
			r.EnvironmentFingerprint = "next"
			p.Desired, p.Status, p.Preparation = &r, "preparing", &Preparation{State: "running"}
		}, AdmissionAdmitted},
		{"first_build_preparing", func(p *Profile) { p.Ready, p.Status, p.Preparation = nil, "preparing", &Preparation{State: "running"} }, AdmissionWaiting},
		{"pending_candidate_keeps_live_release", func(p *Profile) {
			candidate := p.Definition
			candidate.Tools = []ToolChoice{{ID: "codex", Selector: Selector{Kind: SelectExact, Version: "2"}}}
			p.PendingDefinition, p.Desired, p.Status, p.Preparation = &candidate, nil, "preparing", &Preparation{State: "queued"}
		}, AdmissionAdmitted},
		{"unstamped_legacy_ready", func(p *Profile) { p.PublishedDefinition = "" }, AdmissionRejected},
		{"build_contract_changed", func(p *Profile) { r := *p.Desired; r.BuildContract = "next"; p.Desired = &r }, AdmissionAdmitted},
		{"build_contract_rebuilding", func(p *Profile) {
			r := *p.Desired
			r.BuildContract = "next"
			p.Desired, p.Status, p.Preparation = &r, "preparing", &Preparation{State: "running"}
		}, AdmissionAdmitted},
		{"failed_candidate_keeps_live_release", func(p *Profile) {
			candidate := p.Definition
			candidate.Tools = []ToolChoice{{ID: "codex", Selector: Selector{Kind: SelectExact, Version: "2"}}}
			p.PendingDefinition = &candidate
		}, AdmissionAdmitted},
		// Before candidates existed an edit replaced Definition directly; such a
		// profile keeps waiting for a release of its definition.
		{"definition_unpublished_before_candidates", func(p *Profile) { p.Definition.Tools[0].Selector = Selector{Kind: SelectExact, Version: "2"} }, AdmissionRejected},
		{"missing_artifact", func(p *Profile) { p.Ready = nil }, AdmissionRejected},
		{"invalid_image", func(p *Profile) { p.Ready.LocalImage.ImageID = "tag" }, AdmissionRejected},
		{"corrupt_resolution", func(p *Profile) { p.Ready.EnvironmentFingerprint = "wrong" }, AdmissionRejected},
		{"archived", func(p *Profile) { p.Status = "archived" }, AdmissionRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publishedFixture(now)
			tc.change(&p)
			d := p.DecideAdmission(now)
			if d.State != tc.state {
				t.Fatalf("decision=%+v", d)
			}
			if d.MetadataFresh && p.Definition.HasLatest() {
				t.Fatal("stale observation advertised as fresh")
			}
			if d.State == AdmissionAdmitted && (d.ReleaseID == "" || p.PublicAt(now).Preparation.State != p.Preparation.State) {
				t.Fatal("publication hid candidate state")
			}
			if d.State == AdmissionRejected && tc.name != "archived" && d.ReasonCode == "" {
				t.Fatal("rejection lost its reason")
			}
		})
	}
}

func TestReleaseIdentityIgnoresRefreshButIncludesImageAndCapabilities(t *testing.T) {
	p := publishedFixture(time.Now())
	r := *p.Ready
	id := r.ReleaseID()
	r.ResolvedAt = time.Now()
	r.ValidUntil = time.Now().Add(time.Hour)
	r.Tools[0].CatalogRev++
	if r.ReleaseID() != id {
		t.Fatal("metadata renewal changed release identity")
	}
	r.CodexAdapterContract = "next"
	if r.ReleaseID() == id {
		t.Fatal("capability change retained release identity")
	}
	r = *p.Ready
	r.LocalImage.EngineID = "other"
	if r.ReleaseID() == id {
		t.Fatal("Engine change retained release identity")
	}
}

func TestPublicationDefinitionIsStableAcrossPolicyRemoval(t *testing.T) {
	// Releases stamped while Definition still carried an omitted policy field
	// must keep matching: the encoded definition bytes are unchanged.
	d := Definition{Tools: []ToolChoice{{ID: "codex", Selector: Selector{Kind: SelectLatest}}}, Services: []ServiceChoice{}}
	digest := sha256.Sum256([]byte(`{"tools":[{"id":"codex","selector":{"kind":"latest"}}],"services":[]}`))
	if d.PublicationDefinition() != hex.EncodeToString(digest[:]) {
		t.Fatal("publication binding changed for existing releases")
	}
}

func TestPublicationDefinitionExcludesPresentation(t *testing.T) {
	d := Definition{Tools: []ToolChoice{{ID: "go", Selector: Selector{Kind: SelectLatest}}, {ID: "node", Selector: Selector{Kind: SelectExact, Version: "22"}}}}
	id := d.PublicationDefinition()
	d.ComponentOrder = []string{"tools:node", "tools:go"}
	d.Tools[0], d.Tools[1] = d.Tools[1], d.Tools[0]
	if d.PublicationDefinition() != id {
		t.Fatal("presentation changed publication binding")
	}
	d.Tools[0].Selector.Version = "23"
	if d.PublicationDefinition() == id {
		t.Fatal("component change retained publication binding")
	}
}

func TestPublicProfileReportsCandidateBesideLiveDefinition(t *testing.T) {
	now := time.Now()
	p := publishedFixture(now)
	live := p.Definition
	candidate := Definition{Tools: []ToolChoice{{ID: "codex", Selector: Selector{Kind: SelectExact, Version: "2"}}}, Services: []ServiceChoice{}}
	p.PendingDefinition, p.Status, p.Preparation = &candidate, "preparing", &Preparation{State: "running"}
	public := p.PublicAt(now)
	if public.Candidate == nil || public.Candidate.State != "verifying" || public.Candidate.Definition.Tools[0].Selector.Version != "2" || public.Definition.PublicationDefinition() != live.PublicationDefinition() || public.Status != "ready" {
		t.Fatalf("verifying candidate = %+v profile=%+v", public.Candidate, public)
	}
	p.Status, p.Failure, p.Preparation = "failed", "Versions could not be resolved for codex", &Preparation{State: "failed"}
	public = p.PublicAt(now).PublicAt(now)
	if public.Candidate == nil || public.Candidate.State != "failed" || public.Candidate.Reason != "Versions could not be resolved for codex" || public.Admission.State != AdmissionAdmitted {
		t.Fatalf("failed candidate = %+v admission=%+v", public.Candidate, public.Admission)
	}
	p.PendingDefinition = nil
	if p.PublicAt(now).Candidate != nil {
		t.Fatal("profile without a pending definition reported a candidate")
	}
}
