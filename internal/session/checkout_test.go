package session

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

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

// receiptRuntime finished the workspace initializer and serves its receipt.
type receiptRuntime struct {
	admissionTestRuntime
	receipt string
}

func (r *receiptRuntime) ReadFile(_ context.Context, _ appRuntime.Sandbox, name string, _ int64) ([]byte, error) {
	if name != "/workspace/repo/.git/pandbox-provisioning.json" {
		return nil, errors.New("unexpected file " + name)
	}
	return []byte(r.receipt), nil
}

func TestRecordShowsRepositoryPageAndCheckoutFromPreparation(t *testing.T) {
	commit := "3f9c2a1b7e0d4c5a6b8f9e0d1c2b3a4f5e6d7c8b"
	lifecycle := NewLifecycle("checkout", time.Now().UTC())
	lifecycle.Provision.Step = StepVerifyPreparation
	lifecycle.Provision.Spec.Preparation = PreparationPlan{
		RepositoryID: "42", RepositoryPath: "team/repo", RepositoryWebURL: "https://gitlab.example/team/repo",
		CloneURL: "https://gitlab.example/team/repo.git", DefaultBranch: "main",
		OperationID: "prepare-checkout", ExecutionID: "pandbox-init-checkout", SpecFingerprint: "spec", TargetIncarnation: "incarnation",
	}
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	repository.records["checkout"] = Record{ID: "checkout", OwnerID: "owner", ContainerID: "workspace", RepositoryID: "42", Status: StateProvisioning, Lifecycle: lifecycle}
	// Sandboxes without a repository, or prepared without a recorded clone,
	// show none of the three.
	repository.records["empty"] = Record{ID: "empty", OwnerID: "owner", Status: StateReady, Lifecycle: NewLifecycle("empty", time.Now().UTC())}
	unrecorded := NewLifecycle("unrecorded", time.Now().UTC())
	unrecorded.Provision.Spec.Preparation = PreparationPlan{RepositoryID: "42", ResultConfirmed: true}
	repository.records["unrecorded"] = Record{ID: "unrecorded", OwnerID: "owner", RepositoryID: "42", Status: StateReady, Lifecycle: unrecorded}
	runtime := &receiptRuntime{receipt: `{"version":1,"operation_id":"prepare-checkout","spec_fingerprint":"spec","clone_url":"https://gitlab.example/team/repo.git","branch":"main","commit":"` + commit + `"}`}
	runtime.reply = map[string]any{"type": "execution.subscribe.result", "execution": map[string]any{"id": "pandbox-init-checkout", "status": "succeeded", "exit_code": 0}}
	runtime.onSend = func(value any) { runtime.reply["request_id"] = value.(map[string]any)["request_id"] }
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	defer controller.Close()
	preparing := repository.records["checkout"]
	preparing.Lifecycle.OwnerGeneration = controller.generation
	repository.records["checkout"] = preparing

	shown := func(id string) map[string]any {
		t.Helper()
		record, err := service.Get(t.Context(), "owner", id)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(record)
		var fields map[string]any
		_ = json.Unmarshal(encoded, &fields)
		return map[string]any{"repository_web_url": fields["repository_web_url"], "checkout_branch": fields["checkout_branch"], "checkout_commit": fields["checkout_commit"]}
	}
	// Before the clone is confirmed the branch is known, the commit is not.
	if got, want := shown("checkout"), map[string]any{"repository_web_url": "https://gitlab.example/team/repo", "checkout_branch": "main", "checkout_commit": nil}; !reflect.DeepEqual(got, want) {
		t.Fatalf("preparing record = %v, want %v", got, want)
	}
	if err := controller.verifyPreparation(repository.records["checkout"]); err != nil {
		t.Fatal(err)
	}
	if got, want := shown("checkout"), map[string]any{"repository_web_url": "https://gitlab.example/team/repo", "checkout_branch": "main", "checkout_commit": commit}; !reflect.DeepEqual(got, want) {
		t.Fatalf("prepared record = %v, want %v", got, want)
	}
	for _, id := range []string{"empty", "unrecorded"} {
		if got, want := shown(id), map[string]any{"repository_web_url": nil, "checkout_branch": nil, "checkout_commit": nil}; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s record = %v, want %v", id, got, want)
		}
	}
}

// preparationCheck is a sandbox at verify_preparation whose initializer
// ended as execution describes and left receipt in the workspace.
func preparationCheck(t *testing.T, execution map[string]any, receipt string, plan PreparationPlan) (*Controller, *sessionRepo, *lifecycleEvents) {
	t.Helper()
	r := &receiptRuntime{receipt: receipt}
	r.reply = map[string]any{"type": "execution.subscribe.result", "execution": execution}
	r.onSend = func(value any) { r.reply["request_id"] = value.(map[string]any)["request_id"] }
	repo := &sessionRepo{records: map[string]Record{}}
	service, err := NewService(repo, r, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := service.lifecycleController()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	events := &lifecycleEvents{}
	c.SetObserver(events)
	l := NewLifecycle("checkout", time.Now().UTC())
	l.OwnerGeneration = c.generation
	l.Provision.Step = StepVerifyPreparation
	l.Provision.Spec.Preparation = plan
	repo.records["checkout"] = Record{ID: "checkout", OwnerID: "owner", ContainerID: "workspace", Status: StateProvisioning, Lifecycle: l}
	return c, repo, events
}

func TestPreparationFailurePreservesSafeStage(t *testing.T) {
	for _, tc := range []struct {
		exit               int
		reason, code, text string
	}{
		{40, "payload_exited", "repository_clone_failed", "clone"},
		{41, "payload_exited", "repository_checkout_failed", "commit"},
		{42, "payload_exited", "repository_receipt_failed", "save"},
		{43, "payload_exited", "repository_publish_failed", "move"},
		{44, "payload_exited", "repository_server_unreachable", "could not be reached"},
		{45, "payload_exited", "repository_download_interrupted", "interrupted"},
		{46, "payload_exited", "repository_access_denied", "denied"},
		{47, "payload_exited", "repository_branch_missing", "default branch"},
		{1, "payload_exited", "repository_initialization_failed", "initialization failed"},
		{40, "deadline_exceeded", "repository_initialization_timeout", "timed out"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			c, repo, events := preparationCheck(t, map[string]any{
				"id": "pandbox-init-checkout", "status": "failed", "reason": tc.reason, "exit_code": tc.exit, "failure": "PRIVATE_URL"},
				"", PreparationPlan{ExecutionID: "pandbox-init-checkout", TargetIncarnation: "incarnation"})
			if err := c.verifyPreparation(repo.records["checkout"]); err != nil {
				t.Fatal(err)
			}
			event := events.action("provisioning_failed")
			message := repo.records["checkout"].Failure
			if event == nil || event.Reason != tc.code || !strings.Contains(message, tc.text) || strings.Contains(message, "PRIVATE_URL") {
				t.Fatalf("message %q, event %+v", message, event)
			}
		})
	}
}

// Even after the initializer exits successfully, the manager must reject a
// malformed receipt or one for another operation or specification.
func TestPreparationRejectsAForeignOrUnreadableReceipt(t *testing.T) {
	const message = "The repository initialization record does not match this sandbox."
	plan := PreparationPlan{ExecutionID: "pandbox-init-checkout", TargetIncarnation: "incarnation", OperationID: "prepare-checkout", SpecFingerprint: "spec"}
	receipt := func(operation, spec string) string {
		return `{"version":1,"operation_id":"` + operation + `","spec_fingerprint":"` + spec +
			`","clone_url":"https://PRIVATE_RECEIPT@gitlab.example/team/repo.git","branch":"main","commit":"PRIVATE_COMMIT"}`
	}
	for name, content := range map[string]string{
		"operation_id":     receipt("prepare-other", "spec"),
		"spec_fingerprint": receipt("prepare-checkout", "other-spec"),
		"invalid_json":     `{"operation_id":"prepare-checkout","spec_fingerprint":"spec","commit":"PRIVATE_COMMIT"`,
	} {
		t.Run(name, func(t *testing.T) {
			c, repo, events := preparationCheck(t, map[string]any{"id": "pandbox-init-checkout", "status": "succeeded", "exit_code": 0}, content, plan)
			if err := c.verifyPreparation(repo.records["checkout"]); err != nil {
				t.Fatal(err)
			}
			got := repo.records["checkout"]
			event := events.action("provisioning_failed")
			if got.Status != StateFailed || got.Failure != message || event == nil || event.Reason != "repository_receipt_mismatch" {
				t.Fatalf("status %s, failure %q, event %+v", got.Status, got.Failure, event)
			}
			observed, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			preparation := got.Lifecycle.Provision.Spec.Preparation
			if strings.Contains(got.Failure, "PRIVATE") || strings.Contains(string(observed), "PRIVATE") ||
				got.Lifecycle.Provision.FailedStep != StepVerifyPreparation || preparation.ResultConfirmed || preparation.Commit != "" {
				t.Fatalf("failed step %s, confirmed %v, commit %q, event %s", got.Lifecycle.Provision.FailedStep, preparation.ResultConfirmed, preparation.Commit, observed)
			}
		})
	}
}
