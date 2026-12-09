package integrations

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/github"
)

type fakeGitHubValidator struct {
	kind github.TokenKind
	err  error
}

func (v fakeGitHubValidator) ValidateToken(context.Context, string) (github.TokenKind, error) {
	return v.kind, v.err
}

func TestGitHubConnectStatusAndDisconnectLikeGitLab(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ConnectGitHub(context.Background(), "owner", "github_pat_x"); err == nil {
		t.Fatal("GitHub connected without a configured validator")
	}
	service.SetGitHub(fakeGitHubValidator{err: github.ErrTokenScope})
	if _, err := service.ConnectGitHub(context.Background(), "owner", "ghp_noscope"); !errors.Is(err, github.ErrTokenScope) {
		t.Fatalf("rejected token err = %v", err)
	}
	if status, _ := service.Status(context.Background(), "owner"); status.GitHub {
		t.Fatal("a rejected token was stored")
	}
	service.SetGitHub(fakeGitHubValidator{kind: github.TokenFineGrained})
	kind, err := service.ConnectGitHub(context.Background(), "owner", "  github_pat_x  ")
	if err != nil || kind != github.TokenFineGrained {
		t.Fatalf("connect = %q, %v", kind, err)
	}
	stored, err := credentialService.Get(context.Background(), "owner", "github", "default")
	if err != nil || string(stored) != "github_pat_x" {
		t.Fatalf("stored = %q, %v", stored, err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || !status.GitHub || status.GitLab {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if err := service.Disconnect(context.Background(), "owner", "github"); err != nil {
		t.Fatal(err)
	}
	if status, _ := service.Status(context.Background(), "owner"); status.GitHub {
		t.Fatal("GitHub still connected after disconnect")
	}
}
