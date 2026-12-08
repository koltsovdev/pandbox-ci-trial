package tools

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func TestGitHubCLIComponentNeedsNoRegistryRename(t *testing.T) {
	s := &Service{now: time.Now, repository: &demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "github-cli", Backend: "aqua:cli/cli", Aliases: []string{"gh"}}}}}}
	for _, query := range []string{"gh", "github", "GitHub CLI", "github-cli"} {
		result, err := s.SearchComponents(context.Background(), query, 1, 5)
		if err != nil || len(result.Components) == 0 {
			t.Fatalf("search %q = %+v, %v", query, result, err)
		}
		component := result.Components[0]
		if component.ID != "github-cli" || component.Name != "GitHub CLI" || component.Symbol != "GH" || !component.Featured || component.Backend != "aqua:cli/cli" || !slices.Contains(component.Aliases, "gh") {
			t.Fatalf("search %q = %+v", query, component)
		}
	}
	if (ServiceConfig{}).ComponentKey("tools", "github-cli").ID != "github-cli" {
		t.Fatal("github-cli must keep its registry ID")
	}
}

func TestGitHubCLIGetsALaunchCheckLikeGlab(t *testing.T) {
	checks := workspaceChecks(&environment.Resolution{Tools: []environment.Tool{{ID: "gitlab-cli", Version: "1.116.0"}, {ID: "github-cli", Version: "2.83.0", Backend: "aqua:cli/cli"}}})
	if len(checks) != 3 || checks[1].Command != "glab" || checks[2].ID != "installed:github-cli" || checks[2].Command != "gh" || checks[2].Version != "2.83.0" {
		t.Fatalf("checks = %+v", checks)
	}
}
