package integrations

import (
	"context"
	"encoding/json"
	"errors"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type claudePublisherFixture struct {
	*fakeRuntime
	revision int64
	token    string
	settings appRuntime.ClaudeContextSettings
	fail     bool
}

func (r *claudePublisherFixture) PublishClaudeAuth(_ context.Context, _, _ string, revision int64, token []byte, settings appRuntime.ClaudeContextSettings) error {
	if r.fail {
		return errors.New("publication unavailable")
	}
	if revision > r.revision {
		r.revision = revision
		r.token = string(token)
		r.settings = settings
	}
	return nil
}
func TestClaudeDesiredStateSurvivesPublicationFailureAndDisconnect(t *testing.T) {
	ctx := context.Background()
	repo := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	store, _ := credentials.NewService(repo, vault)
	runtime := &claudePublisherFixture{fakeRuntime: &fakeRuntime{}, fail: true}
	service, err := NewService(ctx, store, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.ConfigureClaude("base", nil)
	if err = service.ConnectClaude(ctx, "owner", "subscription-secret"); err != nil {
		t.Fatal(err)
	}
	if err = service.CheckClaudeLaunch(ctx, "owner"); err == nil {
		t.Fatal("unpublished token launched")
	}
	status, err := service.Status(ctx, "owner")
	encoded, _ := json.Marshal(status)
	if err != nil || status.Claude.State != "publication_failed" || strings.Contains(string(encoded), "subscription-secret") {
		t.Fatalf("unsafe or misleading status %s %v", encoded, err)
	}
	runtime.fail = false
	if err = service.CheckClaudeLaunch(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	if runtime.revision != 1 || runtime.token != "subscription-secret" {
		t.Fatal("desired state not recovered")
	}
	if err = service.Disconnect(ctx, "owner", "claude"); err != nil {
		t.Fatal(err)
	}
	if err = service.reconcileClaude(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	if runtime.revision != 2 || runtime.token != "" {
		t.Fatal("disconnect did not publish tombstone")
	}
	if err = service.CheckClaudeLaunch(ctx, "owner"); err == nil {
		t.Fatal("disconnected launch accepted")
	}
	if err = service.ConnectClaude(ctx, "owner", "replacement"); err != nil {
		t.Fatal(err)
	}
	if err = service.CheckClaudeLaunch(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	if runtime.revision != 3 {
		t.Fatal("revision restarted after disconnect")
	}
}
