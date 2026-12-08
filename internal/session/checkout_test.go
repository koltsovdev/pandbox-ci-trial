package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type checkoutTestPlanner struct{ passProvisioner }

func (checkoutTestPlanner) BuildPreparationPlan(_ context.Context, record Record) (PreparationPlan, error) {
	return PreparationPlan{RepositoryID: record.RepositoryID, RepositoryPath: "team/repo"}, nil
}

func (checkoutTestPlanner) MaterializeWorkspace(context.Context, Record, PreparationPlan) (MaterializedWorkspace, error) {
	return MaterializedWorkspace{GitAccess: []GitAccess{{Source: "gitlab", Host: "gitlab.example", CLI: "glab"}}, GitIdentity: &GitIdentity{Name: "Pandbox Agent", Email: "agent@pandbox.invalid"}}, nil
}

func TestCreateWithoutCheckoutPublishesContextAndReplays(t *testing.T) {
	ctx := t.Context()
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &projectRuntime{contexts: map[int64]string{}, executions: map[string]map[string]any{}}
	service, err := NewService(repo, runtime, checkoutTestPlanner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.controller.Close() })
	request := CreateRequest{OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab"}, ProfileID: environment.DefaultProfileID, ProfileRevision: 1, LaunchMode: LaunchHeadless}
	// An accepted request from before checkout mode existed.
	request.IdempotencyKey = "previous"
	repo.byKey["previous"] = "previous"
	repo.records["previous"] = Record{ID: "previous", OwnerID: request.OwnerID, Status: StateReady, RequestFingerprint: "75a7bfab48576e1fe1d322de6024f3e29d1ffbc9e01fe59db8ca1f75245518f0"}
	if old, err := service.Create(ctx, request); err != nil || old.ID != "previous" || runtime.creates != 0 {
		t.Fatalf("old request replayed incorrectly: id=%s creates=%d err=%v", old.ID, runtime.creates, err)
	}

	request.IdempotencyKey = "new"
	request.Checkout = &Checkout{Mode: CheckoutNone}
	request.RepositoryOrigin = "https://gitlab.example"
	request.ExcludeFromRecentRepositories = true
	request.MessengerScope = string(MessengerProject)
	created, err := service.Create(ctx, request)
	if err != nil || created.RepositoryID != "42" || created.RepositoryPath != "team/repo" || created.Status != StateReady {
		t.Fatalf("identity-only create: id=%s repository=%s path=%s state=%s err=%v", created.ID, created.RepositoryID, created.RepositoryPath, created.Status, err)
	}
	stored, _ := repo.SessionByID(ctx, created.ID)
	if stored.Lifecycle.ProjectPreparation.Spec.Mode != "none" || !stored.ExcludeFromRecentRepositories || stored.MessengerScope != string(MessengerProject) {
		t.Fatalf("wrong saved setup, recent history, or Messenger scope: %+v", stored.Lifecycle.ProjectPreparation)
	}
	for range 4 {
		if err = service.controller.advanceProject(stored); err != nil {
			t.Fatal(err)
		}
		stored, _ = repo.SessionByID(ctx, created.ID)
		if stored.IsReadyForWork() {
			break
		}
	}
	var data appRuntime.EnvironmentContext
	if err = json.Unmarshal([]byte(runtime.contexts[runtime.contextRevision]), &data); err != nil || !stored.IsReadyForWork() ||
		data.Workspace != "/workspace" || data.SetupMode != "not_applicable" || len(data.GitAccess) != 1 || data.GitAccess[0].Host != "gitlab.example" ||
		data.GitIdentity == nil || *data.GitIdentity != (appRuntime.ContextGitIdentity{Name: "Pandbox Agent", Email: "agent@pandbox.invalid"}) {
		t.Fatalf("identity-only workspace context: %+v ready=%t err=%v", data, stored.IsReadyForWork(), err)
	}
	if runtime.starts != 0 {
		t.Fatal("creation started repository or project setup execution")
	}
	replayed, err := service.Create(ctx, request)
	if err != nil || replayed.ID != created.ID || !replayed.ReadyForWork || runtime.creates != 1 {
		t.Fatalf("new request replayed incorrectly: id=%s creates=%d err=%v", replayed.ID, runtime.creates, err)
	}
	for _, change := range []func(*CreateRequest){
		func(r *CreateRequest) { r.Checkout, r.RepositoryOrigin = nil, "" },
		func(r *CreateRequest) { r.RepositoryOrigin = "https://other.example" },
		func(r *CreateRequest) { r.ExcludeFromRecentRepositories = false },
	} {
		different := request
		change(&different)
		if _, err = service.Create(ctx, different); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("a changed request reused an accepted key: %v", err)
		}
	}
}
