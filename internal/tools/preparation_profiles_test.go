package tools

import (
	"reflect"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func TestPreparationProfilesNameEveryActiveProfile(t *testing.T) {
	target := func(keys ...string) *environment.Resolution {
		return &environment.Resolution{Composition: &environment.ToolComposition{Definition: environment.Definition{}.PublicationDefinition(), Keys: keys}}
	}
	archived := time.Now()
	got := PreparationProfiles([]environment.Profile{
		{ID: "default", UnitDesired: target("codex", "node", "node"), Desired: &environment.Resolution{WorkspaceBuildKey: "image"}},
		{ID: "go", UnitDesired: target("codex")},
		{ID: "archived", UnitDesired: target("codex"), ArchivedAt: &archived},
		{ID: "unresolved"},
	})
	if want := map[string][]string{"codex": {"default", "go"}, "node": {"default"}, "image": {"default"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("waiting profiles = %v, want %v", got, want)
	}
}
