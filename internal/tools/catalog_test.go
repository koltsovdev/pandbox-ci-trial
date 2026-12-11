package tools

import (
	"context"

	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestCatalogKeepsStaleExactVersionsButWithdrawsLatestAlias(t *testing.T) {
	now := time.Now().UTC()
	repo := &catalogRepository{states: map[string]CatalogState{
		"codex":      {Tool: "codex", LatestVersion: "0.154.0", Stable: []string{"0.154.0"}, CheckedAt: now.Add(-3 * time.Hour), ValidUntil: now.Add(-2 * time.Hour)},
		"gitlab-cli": {Tool: "gitlab-cli", LatestVersion: "1.117.0", Stable: []string{"1.117.0"}, CheckedAt: now, ValidUntil: now.Add(time.Hour)},
	}, releases: map[string]Release{
		"codex:0.154.0":      {Tool: "codex", Version: "0.154.0"},
		"gitlab-cli:1.117.0": {Tool: "gitlab-cli", Version: "1.117.0"},
	}}
	service, _ := NewCatalogService(repo, ServiceConfig{BaseImage: "base"})
	service.now = func() time.Time { return now }
	catalog, err := service.Catalog(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if !catalog[0].Cached || catalog[0].LatestVersion != "" || len(catalog[0].Latest) != 1 {
		t.Fatalf("stale catalog = %+v", catalog[0])
	}
	for _, broken := range []CatalogState{
		{ValidUntil: now.Add(time.Hour)},
		{CheckedAt: now.Add(time.Second), ValidUntil: now.Add(time.Hour)},
		{CheckedAt: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour)},
	} {
		broken.Tool = "codex"
		broken.LatestVersion = "0.154.0"
		repo.states["codex"] = broken
		catalog, err := service.Catalog(t.Context(), "owner")
		if err != nil || !catalog[0].Cached || catalog[0].LatestVersion != "" {
			t.Fatalf("malformed observation offered a latest alias: %v, %v", catalog, err)
		}
	}

}

type catalogRepository struct {
	states      map[string]CatalogState
	releases    map[string]Release
	artifacts   map[string]Artifact
	ensureCalls int
}

func (r *catalogRepository) CatalogState(_ context.Context, tool string, _ ServiceConfig) (CatalogState, error) {
	value, ok := r.states[tool]
	if !ok {
		return CatalogState{}, ErrCatalogUnavailable
	}
	return value, nil
}
func (r *catalogRepository) Release(_ context.Context, tool, version string) (Release, error) {
	value, ok := r.releases[tool+":"+version]
	if !ok {
		return Release{}, session.ErrToolUnavailable
	}
	return value, nil
}
func (r *catalogRepository) SearchReleases(_ context.Context, tool, _ string, page, perPage int) ([]Release, bool, error) {
	all := make([]Release, 0)
	byVersion := map[string]Release{}
	for _, release := range r.releases {
		if release.Tool == tool {
			all = append(all, release)
			byVersion[release.Version] = release
		}
	}
	versions := StableVersions(all)
	all = all[:0]
	for _, version := range versions {
		all = append(all, byVersion[version])
	}
	start := (page - 1) * perPage
	if start >= len(all) {
		return nil, false, nil
	}
	end := start + perPage
	more := end < len(all)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], more, nil
}
func (r *catalogRepository) RecentToolVersions(context.Context, string, string, []string, int) ([]string, error) {
	return nil, nil
}
func (r *catalogRepository) EnsureArtifact(_ context.Context, value Artifact, _ int) (Artifact, bool, error) {
	r.ensureCalls++
	if existing, ok := r.artifacts[value.BuildKey]; ok {
		return existing, false, nil
	}
	if r.artifacts == nil {
		r.artifacts = map[string]Artifact{}
	}
	value.Status = ArtifactQueued
	r.artifacts[value.BuildKey] = value
	return value, true, nil
}
func (r *catalogRepository) ActivateArtifact(_ context.Context, key string) (Artifact, error) {
	return r.Artifact(context.Background(), key)
}
func (r *catalogRepository) Artifact(_ context.Context, key string) (Artifact, error) {
	value, ok := r.artifacts[key]
	if !ok {
		return Artifact{}, session.ErrToolUnavailable
	}
	return value, nil
}
