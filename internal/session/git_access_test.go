package session

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestRepositoryRequiresTheCapabilityOfItsOwnSource(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, _ := NewService(repository, &fakeRuntime{repository: repository}, passProvisioner{}, fixedImages("base-image"))
	for _, test := range []struct {
		id           string
		capabilities []string
		ok           bool
	}{
		{"github:7", []string{"github"}, true},
		{"github:7", []string{"gitlab"}, false},
		{"7", []string{"github"}, false},
		{"7", []string{"gitlab", "github"}, true},
		{"group/project", []string{"gitlab", "github"}, false},
	} {
		_, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: test.id, Capabilities: test.capabilities, IdempotencyKey: test.id + "-" + test.capabilities[0]})
		if test.ok == errors.Is(err, ErrInvalidInput) {
			t.Fatalf("repository %q with %v: err = %v", test.id, test.capabilities, err)
		}
	}
	if toolCapability("github-cli") != "github" || toolCapability("gitlab-cli") != "gitlab" {
		t.Fatal("CLI tools do not imply their source capability")
	}
	if got := normalizedCapabilities([]string{"github", "GitLab", "unknown"}); !reflect.DeepEqual(got, []string{"github", "gitlab"}) {
		t.Fatalf("normalized = %v", got)
	}
}

func TestEnvironmentContextStatesTheMaterializedGitAccess(t *testing.T) {
	record := Record{ID: "sandbox", RepositoryID: "github:7", Environment: &environment.Resolution{Tools: []environment.Tool{{ID: "github-cli", Version: "2.83.0"}, {ID: "gitlab-cli", Version: "1.116.0"}}}}
	record.Lifecycle.Provision.Spec.Preparation.GitAccess = []GitAccess{{Source: "github", Host: "github.com", CLI: "gh"}}
	dto := projectContext(record, projectsetup.Preparation{ContextRevision: 1}, "installation")
	if want := []appRuntime.ContextGitAccess{{Source: "github", Host: "github.com", CLI: "gh"}}; !reflect.DeepEqual(dto.GitAccess, want) {
		t.Fatalf("git access = %+v", dto.GitAccess)
	}
	if len(dto.Tools) != 2 || dto.Tools[0].Command != "gh" || dto.Tools[1].Command != "glab" {
		t.Fatalf("tools = %+v", dto.Tools)
	}
	// Nothing materialized, nothing stated; the field stays absent on the wire.
	record.Lifecycle.Provision.Spec.Preparation.GitAccess = nil
	if dto := projectContext(record, projectsetup.Preparation{ContextRevision: 1}, "installation"); dto.GitAccess != nil {
		t.Fatalf("git access = %+v", dto.GitAccess)
	}
	cloned := Lifecycle{}
	cloned.Provision.Spec.Preparation.GitAccess = []GitAccess{{Source: "gitlab", Host: "gitlab.example"}}
	copy := cloned.Clone()
	copy.Provision.Spec.Preparation.GitAccess[0].Host = "changed"
	if cloned.Provision.Spec.Preparation.GitAccess[0].Host != "gitlab.example" {
		t.Fatal("Clone shares the Git access slice")
	}
}

func TestEnvironmentContextStatesTheWrittenGitIdentity(t *testing.T) {
	record := Record{ID: "sandbox"}
	if dto := projectContext(record, projectsetup.Preparation{ContextRevision: 1}, "installation"); dto.GitIdentity != nil {
		t.Fatalf("a record from before Git identities states one: %+v", dto.GitIdentity)
	}
	record.Lifecycle.Provision.Spec.Preparation.GitIdentity = &GitIdentity{Name: "Pandbox Agent", Email: "agent@pandbox.invalid"}
	dto := projectContext(record, projectsetup.Preparation{ContextRevision: 1}, "installation")
	if dto.GitIdentity == nil || *dto.GitIdentity != (appRuntime.ContextGitIdentity{Name: "Pandbox Agent", Email: "agent@pandbox.invalid"}) {
		t.Fatalf("git identity = %+v", dto.GitIdentity)
	}
	copy := record.Lifecycle.Clone()
	copy.Provision.Spec.Preparation.GitIdentity.Name = "changed"
	if record.Lifecycle.Provision.Spec.Preparation.GitIdentity.Name != "Pandbox Agent" {
		t.Fatal("Clone shares the Git identity")
	}
}
