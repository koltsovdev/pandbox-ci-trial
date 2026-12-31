package mobileview

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func secretProfile() environment.Profile {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	until := now.Add(time.Hour)
	percentage := 40
	definition := environment.Definition{ComponentOrder: []string{"tool:go", "service:mongo"},
		Tools:    []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}},
		Services: []environment.ServiceChoice{{ID: "mongo", Selector: environment.Selector{Kind: environment.SelectLatest}}}}
	resolution := &environment.Resolution{ResolvedAt: now, ValidUntil: until, BaseImage: secret, BuildContract: secret, InstallerIdentity: secret,
		BuildInputDigest: secret, WorkspaceBuildKey: secret, WorkspaceImage: secret, CodexCapabilityEvidence: secret, EnvironmentFingerprint: "1111aaaa" + secret,
		Tools:    []environment.Tool{{ID: "go", Version: "1.26.1", Backend: secret, SourceIdentity: secret, SourceDigest: secret}},
		Services: []environment.Service{{ID: "mongo", Version: "8.0.4", Image: secret, PlatformDigest: secret, MongoMode: "replica_set"}},
		Browser:  &environment.BrowserChoice{ID: "chromium", Version: "140", Integrity: secret}}
	return environment.Profile{ID: "p1", Name: "Main", Revision: 3, Status: "failed", CreatedAt: now, UpdatedAt: now, Definition: definition,
		APIConnectionIDs: []string{"api-1"}, APIConnectionsRevision: 9, Failure: "resolve go: " + secret,
		Candidate: &environment.Candidate{Definition: definition, State: "failed", Reason: "text " + secret},
		Admission: &environment.Admission{State: "rejected", ReasonCode: "environment_failed", ReleaseID: secret, PreparationID: secret},
		Preparation: &environment.Preparation{Identity: "prep-1", ProfileRevision: 3, DesiredFingerprint: "3333cccc" + secret, State: "failed", Stage: "resolving_versions",
			Attempt: 2, MaxAttempts: 3, ReasonCode: "profile_preparation_failed", Reason: "exact version " + secret, CanRetry: true, Percentage: &percentage,
			Component: "Go", SelectorKind: "latest", Source: "mise versions", FailedAt: &now, Solving: true, Lookup: true,
			ArtifactGeneration: 5, ProgressRevision: 6, InfrastructureRetries: 1},
		Ready: resolution, Desired: resolution}
}

// The profile view is an allowlist; the definition is returned whole.
func TestProfileViewIsAnAllowlist(t *testing.T) {
	profile := secretProfile()
	view := FromProfile(profile)
	if got, want := keys(t, view), []string{"admission", "api_connection_ids", "api_connections_revision", "candidate", "created_at", "definition", "desired", "id", "name", "preparation", "ready", "revision", "status", "updated_at"}; !slices.Equal(got, want) {
		t.Fatalf("fields = %q, want %q", got, want)
	}
	if got, want := keys(t, view.Preparation), []string{"attempt", "can_retry", "component", "failed_at", "identity", "max_attempts", "percentage",
		"profile_revision", "reason_code", "rebuilding", "selector_kind", "source", "stage", "state", "target_build"}; !slices.Equal(got, want) {
		t.Fatalf("preparation fields = %q, want %q", got, want)
	}
	body := encoded(t, view)
	if strings.Contains(body, secret) || strings.Contains(body, "failure") {
		t.Fatalf("a hidden field reached the view: %s", body)
	}
	if encoded(t, view.Definition) != encoded(t, profile.Definition) || !strings.Contains(body, `"componentOrder":["tool:go","service:mongo"]`) {
		t.Fatalf("definition changed: %s", encoded(t, view.Definition))
	}
	if view.Candidate.ReasonCode != "profile_preparation_failed" || view.Admission.ReasonCode != "environment_failed" || view.Preparation.Identity != "prep-1" {
		t.Fatalf("view = %+v", view)
	}
	if p := view.Preparation; p.Component != "Go" || p.SelectorKind != "latest" || p.Source != "mise versions" || !p.FailedAt.Equal(profile.UpdatedAt) {
		t.Fatalf("preparation = %+v", p)
	}
	if !slices.Equal(view.APIConnectionIDs, []string{"api-1"}) || view.APIConnectionsRevision != 9 || NewProfileCard(profile).APIConnectionsRevision != 9 {
		t.Fatalf("connections = %q at %d", view.APIConnectionIDs, view.APIConnectionsRevision)
	}
	profile.APIConnectionIDs, profile.APIConnectionsRevision = nil, 0
	if none := encoded(t, FromProfile(profile)); !strings.Contains(none, `"api_connection_ids":[],"api_connections_revision":0`) {
		t.Fatalf("a profile without connections = %s", none)
	}
	ready := view.Ready
	if len(ready.Tools) != 1 || ready.Tools[0] != (ProfileResolvedTool{ID: "go", Version: "1.26.1"}) ||
		ready.Services[0] != (ProfileResolvedService{ID: "mongo", Version: "8.0.4", MongoMode: "replica_set"}) ||
		*ready.Browser != (ProfileResolvedTool{ID: "chromium", Version: "140"}) || ready.ValidUntil == nil {
		t.Fatalf("ready = %+v", ready)
	}
	archived := time.Now()
	profile.ArchivedAt = &archived
	if Visible(profile) || !Visible(secretProfile()) {
		t.Fatal("archived profiles must not be visible")
	}
}
