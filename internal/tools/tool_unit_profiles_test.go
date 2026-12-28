package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

func TestToolCompositionCollisionIsVisibleWithoutRevokingTheServingRelease(t *testing.T) {
	now := time.Now().UTC()
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "policy"}
	profile := environment.Profile{Definition: environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{}}}
	serving := environment.Resolution{Platform: base.Platform, LocalImage: base, WorkspaceImage: base.ImageID,
		Composition: &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(), Verification: verification, Keys: []string{}}}
	serving.WorkspaceBuildKey, serving.EnvironmentFingerprint, _ = serving.Identity()
	profile.UnitReady = &serving
	pending := environment.Definition{Tools: []environment.ToolChoice{
		{ID: "first", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1"}},
		{ID: "second", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1"}},
	}, Services: []environment.ServiceChoice{}}
	profile.PendingDefinition = &pending
	profile.UnitDesired = &environment.Resolution{Composition: &environment.ToolComposition{Definition: pending.PublicationDefinition(), Verification: verification}}
	jobs := make(map[string]ToolUnitJob)
	for _, tool := range pending.Tools {
		input := artifact.ToolInputs{Tool: tool.ID, Backend: "npm:" + tool.ID, Version: "1", Platform: base.Platform, BaseABI: "abi", Recipe: "recipe"}
		key, installed := input.QueueKey(), input.InstalledKey("lock")
		unit := artifact.ToolUnit{QueueKey: key, InstallKey: installed, Verification: verification.Key(installed),
			ManifestSHA256: strings.Repeat("d", 64), AttemptID: "attempt-" + tool.ID, EngineID: base.EngineID, Volume: "pandbox-unit-" + tool.ID,
			Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"same-command"}}}
		jobs[key] = ToolUnitJob{Key: key, Input: input, FrozenDigest: "lock", Verification: verification, Status: ArtifactReady, Published: &unit}
		profile.UnitDesired.Composition.Keys = append(profile.UnitDesired.Composition.Keys, key)
	}
	got := ProjectToolComposition(profile, jobs, nil, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now)
	if status := got.Preparation; status.State != "failed" || status.ReasonCode != "tool_exports_conflict" || status.CanRetry {
		t.Fatalf("conflict was hidden or retryable: %+v", status)
	}
	if got.Admission.State != environment.AdmissionAdmitted || got.Admission.ReleaseID != serving.ReleaseID() {
		t.Fatalf("conflicting candidate interrupted the serving release: %+v", got.Admission)
	}
}

// A failed unit names its tool and version in the public reason. The Retry
// identity, the code and the retry offer are unchanged by that wording.
func TestFailedToolUnitNamesItsComponent(t *testing.T) {
	now := time.Now().UTC()
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "policy"}
	definition := environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1.26.9"}}},
		Services: []environment.ServiceChoice{}}
	input := artifact.ToolInputs{Tool: "go", Backend: "core:go", Version: "1.26.9", Platform: base.Platform, BaseABI: "abi", Recipe: "recipe"}
	key := input.QueueKey()
	profile := environment.Profile{ID: "profile", Revision: 3, Definition: definition,
		UnitDesired: &environment.Resolution{Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Verification: verification, Keys: []string{key}}}}
	failure := &Failure{Code: "unit_source_unavailable", Message: "The tool source did not provide the locked installation bytes."}
	failed := map[string]ToolUnitJob{key: {Key: key, Input: input, Verification: verification, Status: ArtifactFailed, Generation: 4, LastFailure: failure}}
	got := ProjectToolComposition(profile, failed, nil, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now).Preparation
	if got.State != "failed" || !got.CanRetry || got.ReasonCode != "unit_source_unavailable" ||
		got.Reason != "Go 1.26.9 — The tool source did not provide the locked installation bytes." {
		t.Fatalf("failed unit preparation = %+v", got)
	}
	unnamed := failed[key]
	unnamed.LastFailure = &Failure{Code: failure.Code, Message: "another wording"}
	if other := ProjectToolComposition(profile, map[string]ToolUnitJob{key: unnamed}, nil, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now).Preparation; other.Identity != got.Identity {
		t.Fatal("the public reason changed the Retry identity")
	}
}

// Only a unit that every wanting profile selects by Latest waits for a
// platform build; an exact selection keeps the failure its owner can act on.
func TestLatestOnlyDemandFollowsEveryWantingSelector(t *testing.T) {
	job := ToolUnitJob{Key: "python-unit", Input: artifact.ToolInputs{Tool: "python", Version: "3.15.3"}}
	profile := func(id string, selector environment.Selector, keys ...string) environment.Profile {
		definition := environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1"}},
			{ID: "python", Selector: selector}}}
		return environment.Profile{ID: id, Definition: definition, UnitDesired: &environment.Resolution{
			Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Keys: keys}}}
	}
	latest := environment.Selector{Kind: environment.SelectLatest}
	exact := environment.Selector{Kind: environment.SelectExact, Version: "3.15.3"}
	for _, tc := range []struct {
		name     string
		profiles []environment.Profile
		want     bool
	}{
		{name: "Latest only", profiles: []environment.Profile{profile("default", latest, "codex-unit", job.Key)}, want: true},
		{name: "exact only", profiles: []environment.Profile{profile("pinned", exact, job.Key)}},
		{name: "shared with an exact selection", profiles: []environment.Profile{profile("default", latest, job.Key), profile("pinned", exact, job.Key)}},
		{name: "an exact profile that wants another unit", profiles: []environment.Profile{profile("default", latest, job.Key), profile("pinned", exact, "other-python")}, want: true},
		{name: "nobody wants it", profiles: []environment.Profile{profile("default", latest, "other-python")}},
		{name: "a stale target", profiles: func() []environment.Profile {
			stale := profile("default", latest, job.Key)
			stale.UnitDesired.Composition.Definition = "previous-definition"
			return []environment.Profile{stale}
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := latestOnlyDemand(tc.profiles, job); got != tc.want {
				t.Fatalf("latestOnlyDemand = %t, want %t", got, tc.want)
			}
		})
	}
}
