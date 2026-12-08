package integrations

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"io"
	"log/slog"
	"testing"
)

func TestClaudeContextSettingsSurviveTokenLifecycleAndDeliveryRetry(t *testing.T) {
	ctx := context.Background()
	repo := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	store, _ := credentials.NewService(repo, vault)
	runtime := &claudePublisherFixture{fakeRuntime: &fakeRuntime{}}
	service, err := NewService(ctx, store, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.ConfigureClaude("base", nil)
	status, err := service.Status(ctx, "owner")
	if err != nil || status.Claude.ContextSettings != appRuntime.DefaultClaudeContextSettings() {
		t.Fatal(status, err)
	}
	settings := appRuntime.ClaudeContextSettings{Threshold: 100000, PercentageBase: "window", AutoCompact: false}
	if err := service.SetClaudeContextSettings(ctx, "owner", settings); err != nil {
		t.Fatal(err)
	}
	if runtime.settings != settings || runtime.token != "" {
		t.Fatal("disconnected settings not published")
	}
	for _, threshold := range []int{99999, 1000001} {
		invalid := settings
		invalid.Threshold = threshold
		if err := service.SetClaudeContextSettings(ctx, "owner", invalid); err == nil {
			t.Fatal("invalid threshold accepted")
		}
	}
	if err := service.ConnectClaude(ctx, "owner", "secret"); err != nil {
		t.Fatal(err)
	}
	if runtime.settings != settings {
		t.Fatal("token save discarded settings")
	}
	runtime.fail = true
	settings.Threshold = 1000000
	settings.AutoCompact = true
	if err := service.SetClaudeContextSettings(ctx, "owner", settings); !errors.Is(err, ErrClaudeContextDeliveryPending) {
		t.Fatal("delivery failure hidden", err)
	}
	status, err = service.Status(ctx, "owner")
	if err != nil || status.Claude.ContextSettings != settings || status.Claude.State != "publication_failed" {
		t.Fatal(status, err)
	}
	runtime.fail = false
	if err := service.CheckClaudeLaunch(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	if runtime.settings != settings {
		t.Fatal("retry lost desired settings")
	}
	if err := service.Disconnect(ctx, "owner", "claude"); err != nil {
		t.Fatal(err)
	}
	if err := service.ConnectClaude(ctx, "owner", "replacement"); err != nil {
		t.Fatal(err)
	}
	if runtime.settings != settings {
		t.Fatal("reconnect lost settings")
	}
}

func TestExistingPublishedClaudeConnectionReceivesDefaultSettingsGeneration(t *testing.T) {
	c := claudeConnection{Revision: 7, PublishedRevision: 7, RejectedRevision: 7, Token: "existing"}
	runtime := &claudePublisherFixture{fakeRuntime: &fakeRuntime{}}
	service := &Service{runtime: runtime, claudeImage: "base", logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := service.publishClaudeRevision(t.Context(), "owner", &c); err != nil {
		t.Fatal(err)
	}
	if c.Revision != 8 || c.PublishedRevision != 8 || c.RejectedRevision != 8 || runtime.settings != appRuntime.DefaultClaudeContextSettings() || runtime.token != "existing" {
		t.Fatal(c, runtime.settings)
	}
	if err := service.publishClaudeRevision(t.Context(), "owner", &c); err != nil || c.Revision != 8 {
		t.Fatal("unchanged defaults were republished", c, err)
	}
}
