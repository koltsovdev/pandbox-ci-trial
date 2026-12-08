package tools

import (
	"context"
	"testing"
	"time"
)

func TestComponentCatalogCanonicalGitLabIdentity(t *testing.T) {
	for _, entries := range [][]MiseRegistryEntry{
		{{ID: "glab", Backend: "gitlab:gitlab-org/cli", Description: "A GitLab CLI tool"}},
		{{ID: "gitlab-cli", Backend: "legacy", Unavailable: "unsupported", Aliases: []string{"old-glab-alias"}}, {ID: "glab", Backend: "gitlab:gitlab-org/cli"}},
		{{ID: "glab", Backend: "gitlab:gitlab-org/cli"}, {ID: "gitlab-cli", Backend: "legacy", Unavailable: "unsupported"}},
	} {
		s := &Service{now: time.Now, repository: &demandCatalogFixture{
			registry: MiseRegistryState{Entries: entries},
			versions: map[string]testVersionSnapshot{"gitlab-cli": {
				Latest: "1.116.0", Versions: []MiseVersion{{Version: "1.116.0"}},
			}},
		}}
		suggested, err := s.SearchComponents(context.Background(), "", 1, 100)
		if err != nil {
			t.Fatal(err)
		}
		gitlabCount := 0
		for _, component := range suggested.Components {
			if component.ID == "glab" {
				t.Fatalf("registry ID leaked into suggestions: %+v", component)
			}
			if component.ID == "gitlab-cli" {
				gitlabCount++
			}
		}
		if gitlabCount != 1 {
			t.Fatalf("GitLab CLI suggestion count = %d", gitlabCount)
		}
		for _, query := range []string{"glab", "gitlab-cli", "GitLab CLI", "gitlab"} {
			result, err := s.SearchComponents(context.Background(), query, 1, 1)
			if err != nil || len(result.Components) != 1 || result.Total != 1 || result.NextPage != nil {
				t.Fatalf("catalog(%q) = %+v, %v", query, result, err)
			}
			component := result.Components[0]
			if component.ID != "gitlab-cli" || component.Name != "GitLab CLI" || component.Unavailable != "" || component.Backend != "gitlab:gitlab-org/cli" {
				t.Fatalf("canonical identity lost: %+v", component)
			}
			versions, err := s.SearchComponentVersions(context.Background(), component.Kind, component.ID, "", 1, 20)
			if err != nil || (versions.LatestVersion == nil || *versions.LatestVersion != "1.116.0") {
				t.Fatalf("canonical version lookup = %+v, %v", versions, err)
			}
			result, err = s.SearchComponents(context.Background(), query, 1, 1, "tools:gitlab-cli")
			if err != nil || len(result.Components) != 0 || result.Total != 0 || result.NextPage != nil {
				t.Fatalf("already selected GitLab CLI offered again: %+v, %v", result, err)
			}
		}
	}
}
