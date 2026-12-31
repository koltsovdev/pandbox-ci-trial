package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type publicationRuntime interface {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
	appRuntime.RoleProvisioningRuntime
	appRuntime.RoleProvisioningSpecFreezer
}
type credentialPublisher struct{ publicationRuntime }

type publicationCatalog struct{}

func (publicationCatalog) ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	return artifact.LocalImage{}, nil, errors.New("fixture must not provision a login owner")
}

func (credentialPublisher) PublishClaudeAuth(context.Context, string, string, int64, []byte, appRuntime.ClaudeContextSettings) error {
	return nil
}

type publicationOwner struct{}

func (publicationOwner) ValidateToken(context.Context, string) error           { return nil }
func (publicationOwner) SessionVersion(context.Context, string) (int64, error) { return 1, nil }

type preparingClaudeProfile struct{}

func (preparingClaudeProfile) EnvironmentProfile(context.Context, string, string) (environment.Profile, error) {
	return environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Status: "preparing"}, nil
}
func (p preparingClaudeProfile) EnvironmentProfileForAdmission(ctx context.Context, owner, id string) (environment.Profile, error) {
	return p.EnvironmentProfile(ctx, owner, id)
}
func (preparingClaudeProfile) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}
func (preparingClaudeProfile) Create(context.Context, session.CreateRequest) (session.Record, error) {
	return session.Record{}, errors.New("unready profile must not create a sandbox")
}
func (preparingClaudeProfile) Get(context.Context, string, string) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}
func (preparingClaudeProfile) Delete(context.Context, string, string, bool) (session.CloseReport, error) {
	return session.CloseReport{}, session.ErrNotFound
}

type credentialProjectionSource struct {
	Source
	IntegrationSource
}

func TestCredentialMutationsReachLiveWorkspaceWithoutCodexOrRefresh(t *testing.T) {
	repo := &projectionCredentials{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repo, vault)
	service, err := integrations.NewServiceWithCatalog(t.Context(), t.Context(), credentialService, publicationOwner{}, publicationOwner{}, credentialPublisher{}, publicationCatalog{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	service.ConfigureClaude("base", nil)
	service.ConfigureClaudeChecks(preparingClaudeProfile{}, preparingClaudeProfile{})
	source := credentialProjectionSource{Source: &inventorySource{source: &memorySource{}}, IntegrationSource: ServiceSource{Integrations: service}}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.ActivityEvery, cfg.HeartbeatEvery = time.Hour, time.Hour, time.Hour
	m, err := NewManager(t.Context(), source, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	credentialService.SetChangeNotifier(m.InvalidateIntegrations)
	service.SetChangeNotifier(m.InvalidateIntegrations)
	sub, err := m.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	for nextMessage(t, sub).Type != "snapshot.end" {
	}
	if err := service.ConnectClaude(t.Context(), "owner", "subscription-token"); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool { return s.Claude.State == "saved" && s.Claude.Published })
	if err := service.CheckClaudeConnection(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool {
		return s.Claude.Reason == "default_preparing" && !s.Claude.CheckRunning
	})
	if err := service.Disconnect(t.Context(), "owner", "claude"); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool { return s.Claude.State == "not_connected" })
	if err := service.ConnectGitLab(t.Context(), "owner", "gitlab-token"); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool { return s.GitLab })
	if err := service.Disconnect(t.Context(), "owner", "gitlab"); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool { return !s.GitLab })
	if _, err := credentialService.Put(t.Context(), "owner", "openai", "default", []byte("sk-openai-key")); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool { return s.OpenAI && s.VoiceMaxSeconds == 900 })
	if err := service.Disconnect(t.Context(), "owner", "openai"); err != nil {
		t.Fatal(err)
	}
	awaitPublishedIntegration(t, sub, func(s IntegrationStatus) bool { return !s.OpenAI })
}

func awaitPublishedIntegration(t *testing.T, sub *Subscription, accept func(IntegrationStatus) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		payload, err := sub.Next(ctx)
		if err != nil {
			t.Fatal("integration was not published without full refresh:", err)
		}
		var frame struct {
			Type string          `json:"type"`
			Kind string          `json:"kind"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(payload, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Kind != "integrations" || (frame.Type != "resource.upsert" && frame.Type != "snapshot.chunk") {
			continue
		}
		var status IntegrationStatus
		if err := json.Unmarshal(frame.Data, &status); err != nil {
			t.Fatal(err)
		}
		if status.Codex.State != "not_connected" {
			t.Fatal("fixture unexpectedly connected Codex", status.Codex.State)
		}
		if accept(status) {
			return
		}
	}
}

type projectionCredentials struct {
	mu      sync.Mutex
	records map[string]credentials.Record
}

func (r *projectionCredentials) UpsertCredential(_ context.Context, v credentials.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[v.ID] = v
	return nil
}
func (r *projectionCredentials) InsertCredential(_ context.Context, v credentials.Record) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.records[v.ID]; ok {
		return false, nil
	}
	r.records[v.ID] = v
	return true, nil
}
func (r *projectionCredentials) ReplaceCredentialVersion(_ context.Context, v credentials.Record, old []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.records[v.ID]
	if !ok || current.OwnerID != v.OwnerID || !bytes.Equal(current.Ciphertext, old) {
		return false, nil
	}
	r.records[v.ID] = v
	return true, nil
}
func (r *projectionCredentials) CredentialByID(_ context.Context, id string) (credentials.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.records[id]
	if !ok {
		return v, credentials.ErrNotFound
	}
	return v, nil
}
func (r *projectionCredentials) ListCredentials(_ context.Context, owner string) ([]credentials.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []credentials.Record
	for _, v := range r.records {
		if v.OwnerID == owner {
			result = append(result, v)
		}
	}
	return result, nil
}
func (r *projectionCredentials) DeleteCredential(_ context.Context, owner, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.records[id].OwnerID == owner {
		delete(r.records, id)
	}
	return nil
}
func (r *projectionCredentials) DeleteCredentialVersion(_ context.Context, owner, id string, old []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.records[id]
	if !ok || v.OwnerID != owner || !bytes.Equal(v.Ciphertext, old) {
		return false, nil
	}
	delete(r.records, id)
	return true, nil
}
