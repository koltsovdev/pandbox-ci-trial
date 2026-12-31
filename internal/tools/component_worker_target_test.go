package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

type targetChunkRepository struct {
	demandCatalogFixture
	chunks           []CatalogChunk
	corePublications int
}

func (r *targetChunkRepository) ClaimComponentCatalog(context.Context, string, string, time.Time, time.Duration) (ComponentCatalog, bool, error) {
	return ComponentCatalog{}, false, nil
}
func (r *targetChunkRepository) PublishComponentCatalogChunk(_ context.Context, claim ComponentCatalog, chunk CatalogChunk, _ time.Time) (bool, error) {
	chunk.Continuation.Exact = claim.Refresh.Continuation.Exact
	r.chunks = append(r.chunks, chunk)
	return true, nil
}
func (r *targetChunkRepository) FailComponentCatalog(context.Context, ComponentCatalog, CatalogFailure, time.Time) (bool, error) {
	return false, nil
}
func (r *targetChunkRepository) PublishCoreMetadata(context.Context, string, []Release) error {
	r.corePublications++
	return nil
}

type targetMiseCommand struct{}

func (targetMiseCommand) Run(_ context.Context, args []string) ([]byte, error) {
	if args[0] == "latest" {
		return []byte("1.0.0"), nil
	}
	return []byte(`[{"version":"1.0.0"}]`), nil
}

type targetCoreProvider string

func (p targetCoreProvider) Tool() string { return string(p) }
func (p targetCoreProvider) Discover(context.Context) ([]Release, string, error) {
	return []Release{{Tool: string(p), Version: "1.0.0", SourceIdentity: "fixture:1.0.0", SourceURL: "https://fixture.invalid/release", Integrity: "sha512-fixture"}}, "1.0.0", nil
}

func TestExactCoreCatalogCompletesPendingPublication(t *testing.T) {
	for _, id := range []string{"codex", "gitlab-cli"} {
		for _, exact := range []string{"1.0.0", "99.0.0"} {
			t.Run(id+"/"+exact, func(t *testing.T) {
				now := time.Now().UTC()
				registryID := id
				if id == "gitlab-cli" {
					registryID = "glab"
				}
				repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: registryID, Backend: "npm:fixture"}}}}}
				worker := &Worker{repository: repo, providers: []ReleaseProvider{targetCoreProvider(id)}, config: WorkerConfig{Mise: &MiseAdapter{Command: targetMiseCommand{}}}, now: func() time.Time { return now }}
				claim := ComponentCatalog{Key: ServiceConfig{}.ComponentKey("tools", id), Refresh: CatalogRefresh{Generation: 1, Fence: 1, Continuation: CatalogContinuation{Exact: exact}}}
				worker.discoverComponent(t.Context(), claim)
				first := repo.chunks[0]
				if exact == "99.0.0" {
					if first.Failure == nil || first.Complete {
						t.Fatal("missing Exact accepted")
					}
					return
				}
				if first.Failure != nil || first.Complete || first.Continuation.PendingCore == nil {
					t.Fatalf("first publication=%+v", first)
				}
				claim.Refresh.Continuation = first.Continuation
				claim.Refresh.Fence++
				worker.discoverComponent(t.Context(), claim)
				second := repo.chunks[1]
				if second.Failure != nil || !second.Complete || second.Latest == nil || repo.corePublications != 1 || len(second.Releases) != 0 {
					t.Fatalf("checkpointed Exact falsely failed on core publication: %+v; writes=%d", second, repo.corePublications)
				}
			})
		}
	}
}

// releaseAgeMiseCommand models mise's built-in minimum_release_age: 2.1.322 is
// younger than 24 h, so only a call with "--minimum-release-age 0s" sees it.
type releaseAgeMiseCommand struct{}

func (releaseAgeMiseCommand) Run(_ context.Context, args []string) ([]byte, error) {
	ungated := false
	for i := 0; i+1 < len(args); i++ {
		ungated = ungated || (args[i] == "--minimum-release-age" && args[i+1] == "0s")
	}
	if args[0] == "latest" {
		if ungated {
			return []byte("2.1.322\n"), nil
		}
		return []byte("2.1.319\n"), nil
	}
	if ungated {
		return []byte(`[{"version":"2.1.318"},{"version":"2.1.319"},{"version":"2.1.322"}]`), nil
	}
	return []byte(`[{"version":"2.1.318"},{"version":"2.1.319"}]`), nil
}

// The Codex and Claude Code catalogs keep mise's gated Latest but expose a
// young release to exact selectors and exact discovery. GitLab CLI keeps
// the gate for its version list too.
func TestAgentCatalogOffersYoungExactReleasesWithGatedLatest(t *testing.T) {
	for _, tc := range []struct {
		id, registryID, backend string
		young                   bool
	}{
		{"claude", "claude", "npm:@anthropic-ai/claude-code", true},
		{"codex", "codex", "npm:@openai/codex", true},
		{"gitlab-cli", "glab", "aqua:gitlab-org/cli", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			now := time.Now().UTC()
			repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: tc.registryID, Backend: tc.backend}}}}}
			worker := &Worker{repository: repo, config: WorkerConfig{Mise: &MiseAdapter{Command: releaseAgeMiseCommand{}}}, now: func() time.Time { return now }}
			key := ServiceConfig{}.ComponentKey("tools", tc.id)

			worker.discoverComponent(t.Context(), ComponentCatalog{Key: key, Refresh: CatalogRefresh{Phase: CatalogRunning, Generation: 1, Fence: 1}})
			if len(repo.chunks) != 1 || repo.chunks[0].Failure != nil || !repo.chunks[0].Complete {
				t.Fatalf("scheduled refresh publication = %+v", repo.chunks)
			}
			chunk := repo.chunks[0]
			published := ComponentCatalog{Key: key, Revision: 1, Complete: true, Releases: chunk.Releases, Latest: chunk.Latest, Refresh: CatalogRefresh{Phase: CatalogIdle}}
			latest, _, err := ResolveComponentSelector(published, environment.Selector{Kind: environment.SelectLatest}, now)
			if err != nil || latest.Version != "2.1.319" {
				t.Fatalf("Latest = %+v, %v; want the gated 2.1.319", latest, err)
			}
			exact, _, err := ResolveComponentSelector(published, environment.Selector{Kind: environment.SelectExact, Version: "2.1.322"}, now)
			if tc.young && (err != nil || exact.Version != "2.1.322" || exact.SourceIdentity != tc.backend+"@2.1.322") {
				t.Fatalf("exact 2.1.322 = %+v, %v; the young release is missing from the published list %+v", exact, err, published.Releases)
			}
			if !tc.young && !errors.Is(err, ErrCatalogPending) {
				t.Fatalf("gated backend published the young release: %+v, %v", exact, err)
			}

			worker.discoverComponent(t.Context(), ComponentCatalog{Key: key, Refresh: CatalogRefresh{Phase: CatalogRunning, Generation: 2, Fence: 1, Continuation: CatalogContinuation{Exact: "2.1.322"}}})
			if target := repo.chunks[1]; (target.Failure == nil) != tc.young {
				t.Fatalf("exact discovery of 2.1.322 = %+v", target)
			}
		})
	}
}

func TestMissingPythonBashPublishesTerminalFailureWithoutBlockingOtherTools(t *testing.T) {
	// The isolated path models a worker image missing Bash without mutating the
	// test image. The real production mise binary is selected, and the adapter's
	// prerequisite check must publish its typed failure through the worker.
	command := LocalMiseCommand{Binary: "/usr/local/bin/mise", SearchPath: t.TempDir()}
	config := ServiceConfig{Platform: "linux/amd64"}
	repo := &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "python", Backend: "core:python"}, {ID: "go", Backend: "core:go"}}}}}
	worker := &Worker{repository: repo, config: WorkerConfig{Service: config, Mise: &MiseAdapter{Command: command}}, now: func() time.Time { return time.Now().UTC() }}
	claim := ComponentCatalog{Key: config.ComponentKey("tools", "python"), Refresh: CatalogRefresh{Phase: CatalogRunning, Generation: 9, Fence: 3, Attempts: 1}}
	worker.discoverComponent(t.Context(), claim)
	if len(repo.chunks) != 1 || repo.chunks[0].Failure == nil {
		t.Fatalf("worker did not publish a terminal failure: %+v", repo.chunks)
	}
	failure := repo.chunks[0].Failure
	if failure.Code != "executor_dependency_missing" || failure.Stage != "versions" || failure.Retryable || !strings.Contains(failure.Message, "Python versions are unavailable") || strings.Contains(failure.Message, "Saved versions remain available") {
		t.Fatalf("unsafe or retryable Python failure: %+v", failure)
	}
	versions, err := (MiseAdapter{Command: targetMiseCommand{}}).Versions(t.Context(), MiseRegistryEntry{ID: "go", Backend: "core:go"})
	if err != nil || versions.Latest != "1.0.0" || len(versions.Versions) != 1 {
		t.Fatalf("missing Python dependency blocked another backend: %+v, %v", versions, err)
	}
}

func TestProfilePreparationFailureCarriesSafeMiseFacts(t *testing.T) {
	exit := 1
	err := &ClassifiedError{Class: FailureInfrastructure, Code: "tool_freeze_failed", Stage: "freezing_inputs", Message: "The selected tool versions could not be frozen.", Err: &MiseCommandError{Stage: "lock", Backend: "core:python", Kind: miseFailureLaunch, Dependency: "python-build", ExitCode: &exit, Err: errors.New("raw-provider-output-secret")}}
	attrs := profilePreparationFailureLogAttrs(err)
	facts := map[string]any{}
	for i := 0; i+1 < len(attrs); i += 2 {
		key, ok := attrs[i].(string)
		if ok {
			facts[key] = attrs[i+1]
		}
	}
	for key, want := range map[string]any{"error_code": "tool_freeze_failed", "failure_class": FailureInfrastructure, "stage": "freezing_inputs", "mise_stage": "lock", "backend": "core:python", "dependency": "python-build", "exit_code": 1} {
		if facts[key] != want {
			t.Fatalf("safe profile preparation fact %q = %v, want %v; all=%v", key, facts[key], want, facts)
		}
	}
	if strings.Contains(fmt.Sprint(attrs), "raw-provider-output-secret") {
		t.Fatalf("profile preparation diagnostics included raw command output: %v", attrs)
	}
}

func TestProfileLockFailureLogsHTTPStatusWithoutCommandOutput(t *testing.T) {
	command := LocalMiseCommand{Binary: writeMiseFixture(t, t.TempDir(),
		"#!/bin/sh\nprintf 'HTTP status 429 https://example.invalid/?token=raw-stderr-sentinel\n' >&2\nexit 1\n", 0o700)}
	_, err := command.Lock(t.Context(), []byte("[tools]\n\"core:python\" = \"3.15.2\"\n"), "linux/arm64")
	attrs := profilePreparationFailureLogAttrs(err)
	facts := map[string]any{}
	for i := 0; i+1 < len(attrs); i += 2 {
		facts[attrs[i].(string)] = attrs[i+1]
	}
	for key, want := range map[string]any{"mise_stage": "lock", "mise_failure_kind": miseFailureUpstream, "http_status": 429, "exit_code": 1} {
		if facts[key] != want {
			t.Fatalf("lock failure fact %q = %v, want %v", key, facts[key], want)
		}
	}
	if logged := fmt.Sprint(err, attrs); strings.Contains(logged, "raw-stderr-sentinel") || strings.Contains(logged, "example.invalid") {
		t.Fatalf("profile failure diagnostics included command output: %s", logged)
	}
}

func TestUnsupportedPythonProfileFailureLogsOnlySelectionFacts(t *testing.T) {
	err := &ClassifiedError{Class: FailureConfiguration, Code: "tool_version_unsupported", Stage: "freezing_inputs", Message: "The selected Python version is not available for this workspace platform.", Err: &MiseCommandError{Stage: "lock", Backend: "core:python", Kind: miseFailureUnsupported, Version: "3.13.0", TargetPlatform: "linux/amd64", LockIssue: "checksum_missing", Err: errors.New("raw upstream response")}}
	attrs := profilePreparationFailureLogAttrs(err)
	facts := map[string]any{}
	for i := 0; i+1 < len(attrs); i += 2 {
		key, ok := attrs[i].(string)
		if ok {
			facts[key] = attrs[i+1]
		}
	}
	for key, want := range map[string]any{"error_code": "tool_version_unsupported", "backend": "core:python", "mise_stage": "lock", "selected_version": "3.13.0", "target_platform": "linux/amd64", "mise_failure_kind": miseFailureUnsupported, "mise_lock_issue": "checksum_missing"} {
		if facts[key] != want {
			t.Fatalf("safe selection fact %q = %v, want %v; all=%v", key, facts[key], want, facts)
		}
	}
	if strings.Contains(fmt.Sprint(attrs), "raw upstream response") {
		t.Fatalf("profile preparation diagnostics included raw command output: %v", attrs)
	}
}
