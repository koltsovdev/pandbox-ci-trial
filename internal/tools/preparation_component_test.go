package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

// With two catalogs waiting, the projection names the one it reports: the
// failed GitHub CLI lookup outranks the running Codex lookup listed first.
func TestCatalogWaitNamesTheComponentItReports(t *testing.T) {
	now := time.Now().UTC()
	next := now.Add(15 * time.Minute)
	definition := environment.Definition{Tools: []environment.ToolChoice{
		{ID: "codex", Selector: environment.Selector{Kind: environment.SelectLatest}},
		{ID: "github-cli", Selector: environment.Selector{Kind: environment.SelectLatest}},
	}, Services: []environment.ServiceChoice{}}
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: definition}
	lease := now.Add(time.Minute)
	catalogs := map[string]ComponentCatalog{
		"tools:codex": {Key: ServiceConfig{}.ComponentKey("tools", "codex"), Refresh: CatalogRefresh{Phase: CatalogRunning, LeaseUntil: &lease, StartedAt: now}},
		"tools:github-cli": {Key: ServiceConfig{}.ComponentKey("tools", "github-cli"), Refresh: CatalogRefresh{Phase: CatalogRetryWait, Failures: 6, NextAttemptAt: &next,
			Failure: &CatalogFailure{Code: "subprocess_failed", Message: "Version discovery failed at mise.ls-remote.", Retryable: true}}},
	}
	p := ProjectProfilePreparation(profile, nil, catalogs, WorkerState{HeartbeatAt: now}, now).Preparation
	if p.State != "retry_wait" || p.Source != "mise versions" || p.Component != "GitHub CLI" || !p.Lookup || p.Attempt != 6 {
		t.Fatalf("projection reports %q %q on %q (lookup %v, attempt %d)", p.State, p.Source, p.Component, p.Lookup, p.Attempt)
	}
}

// Two queued units: the first one is the active row, but the reported delay
// comes from the second one's source, so that unit is the one named.
func TestUnitSourceWaitNamesTheUnitWhoseSourceIsWaiting(t *testing.T) {
	now := time.Now().UTC()
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "policy"}
	definition := environment.Definition{Tools: []environment.ToolChoice{
		{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.174.0"}},
		{ID: "github-cli", Selector: environment.Selector{Kind: environment.SelectExact, Version: "2.106.1"}},
	}, Services: []environment.ServiceChoice{}}
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: definition,
		UnitDesired: &environment.Resolution{Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Verification: verification}}}
	rows := map[string]ToolUnitJob{}
	for _, unit := range []struct{ tool, backend, version, source string }{
		{"codex", "npm:@openai/codex", "0.174.0", "npm"},
		{"github-cli", "aqua:cli/cli", "2.106.1", "GitHub"},
	} {
		input := artifact.ToolInputs{Tool: unit.tool, Backend: unit.backend, Version: unit.version, Platform: base.Platform, BaseABI: "abi", Recipe: "recipe"}
		key := input.QueueKey()
		rows[key] = ToolUnitJob{Key: key, Input: input, Verification: verification, Status: ArtifactQueued, Source: unit.source}
		profile.UnitDesired.Composition.Keys = append(profile.UnitDesired.Composition.Keys, key)
	}
	due := now.Add(10 * time.Minute)
	waits := map[string]UpstreamWait{"GitHub": {Source: "GitHub releases", Code: "upstream_rate_limited", Reason: "The source asked Pandbox to wait.", Due: due}}

	p := ProjectToolComposition(profile, rows, waits, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now).Preparation
	if p.State != "retry_wait" || p.Component != "GitHub CLI 2.106.1" || p.Lookup || p.NextAttemptAt == nil || !p.NextAttemptAt.Equal(due) {
		t.Fatalf("source wait reported on %q (%s, lookup %v)", p.Component, p.State, p.Lookup)
	}
	if p := ProjectToolComposition(profile, rows, nil, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now).Preparation; p.State != "queued" || p.Component != "Codex 0.174.0" {
		t.Fatalf("queued units reported on %q (%s)", p.Component, p.State)
	}
	// failed_at belongs to the named unit, not to the active one.
	codexFailed, githubFailed := now.Add(-2*time.Minute), now.Add(-time.Minute)
	for key, row := range rows {
		row.LastFailure = &Failure{Code: "unit_failed", Message: "failed", OccurredAt: codexFailed}
		if row.Input.Tool == "github-cli" {
			row.LastFailure.OccurredAt = githubFailed
		}
		rows[key] = row
	}
	if p := ProjectToolComposition(profile, rows, waits, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now).Preparation; p.FailedAt == nil || !p.FailedAt.Equal(githubFailed) {
		t.Fatalf("source wait failed_at=%v", p.FailedAt)
	}
	for key, row := range rows {
		if row.Input.Tool == "github-cli" {
			row.LastFailure = nil
			rows[key] = row
		}
	}
	if p := ProjectToolComposition(profile, rows, waits, WorkerState{HeartbeatAt: now}, ServiceConfig{}, now).Preparation; p.FailedAt != nil {
		t.Fatalf("source wait took another unit's failure time: %v", p.FailedAt)
	}
}
