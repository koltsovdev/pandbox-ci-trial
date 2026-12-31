package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type profileRepositoryFixture struct{ profile environment.Profile }

func TestServiceRetryRequiresOwnerAndDegradedHealth(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, err := NewService(repository, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := Record{ID: "service-retry", OwnerID: "owner", Status: StateReady, Lifecycle: NewLifecycle("service-retry", now)}
	record.Lifecycle.OwnerGeneration = 1
	record.Lifecycle.Provision.Spec.ServiceSteps = []FrozenServiceStep{{ID: "mongo", Ready: true, Health: "degraded", HealthFailures: 3}}
	repository.records[record.ID] = record
	if _, err := service.RetryService(context.Background(), "other", record.ID, "mongo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-owner service retry = %v", err)
	}
	retried, err := service.RetryService(context.Background(), "owner", record.ID, "mongo")
	if err != nil || retried.Lifecycle.Provision.Spec.ServiceSteps[0].Health != "recovering" || retried.Lifecycle.Provision.Spec.ServiceSteps[0].HealthFailures != 0 {
		t.Fatalf("service retry = %+v, %v", retried, err)
	}
	if _, err := service.RetryService(context.Background(), "owner", record.ID, "mongo"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate service retry = %v", err)
	}
}

func (p *profileRepositoryFixture) EnvironmentProfile(_ context.Context, owner, id string) (environment.Profile, error) {
	if id != p.profile.ID || (id != environment.DefaultProfileID && owner != p.profile.OwnerID) {
		return environment.Profile{}, environment.ErrProfileNotFound
	}
	return p.profile, nil
}

func TestProfileCreateFreezesReadyEnvironmentBeforeIdempotentAdmission(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("legacy-image"))
	resolution := environment.Resolution{Platform: "linux/amd64", BaseImage: "sha256:base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "lock", Tools: []environment.Tool{{ID: "go", Version: "1.19.13", Backend: "core:go", SourceIdentity: "core:go@1.19.13"}}, Services: []environment.Service{}, WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: sessionTestLocalImage()}
	resolution.ValidUntil = time.Now().Add(time.Hour)
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, _ = resolution.Identity()
	profiles := &profileRepositoryFixture{profile: environment.Profile{ID: "profile-1", OwnerID: "owner", Revision: 3, Status: "ready", Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}}, Services: []environment.ServiceChoice{}}, Desired: &resolution, Ready: &resolution}}
	profiles.profile.PublishedDefinition = profiles.profile.Definition.PublicationDefinition()
	service.SetEnvironmentProfiles(profiles)
	request := CreateRequest{OwnerID: "owner", IdempotencyKey: "profile-operation", ProfileID: "profile-1", ProfileRevision: 3}
	first, err := service.Create(context.Background(), request)
	if err != nil || first.Environment == nil || first.Environment.WorkspaceImage != resolution.WorkspaceImage || first.Tools[0].Version != "1.19.13" || first.Tools[0].RequestedVersion != "latest" || first.ProfileRevision != 3 {
		t.Fatalf("frozen profile create = %+v, %v", first, err)
	}
	service.now = func() time.Time { return resolution.ValidUntil.Add(time.Second) }
	if retry, err := service.Create(context.Background(), request); err != nil || retry.ID != first.ID || retry.Tools[0].Version != "1.19.13" {
		t.Fatalf("accepted retry lost frozen binding after Latest expiry: %+v, %v", retry, err)
	}
	request.IdempotencyKey = "profile-operation"
	profiles.profile.Status = "preparing"
	profiles.profile.Ready = nil
	second, err := service.Create(context.Background(), request)
	if err != nil || second.ID != first.ID || second.Environment.WorkspaceImage != resolution.WorkspaceImage || runtime.creates != 1 {
		t.Fatalf("accepted retry changed binding = %+v, %v", second, err)
	}
	request.IdempotencyKey = "new-operation"
	if _, err := service.Create(context.Background(), request); err == nil {
		t.Fatal("new operation used stale Latest while profile was preparing")
	}
}

func TestProfileCodexPermissionAndObserverBindingAreFrozen(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("legacy-image"))
	resolution := environment.Resolution{Platform: "linux/amd64", BaseImage: "sha256:base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "lock", Tools: []environment.Tool{{ID: "codex", Version: "0.157.1", Backend: "aqua:codex", SourceIdentity: "aqua:codex@0.157.1"}}, Services: []environment.Service{}, WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: sessionTestLocalImage(), CodexCapabilityEvidence: "codex-managed-auth-v3", CodexAdapterContract: "codex-app-server-v1", CodexMetadataProvider: "proxy-v1"}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, _ = resolution.Identity()
	profiles := &profileRepositoryFixture{profile: environment.Profile{ID: "profile-codex", OwnerID: "owner", Revision: 2, Status: "ready", Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.157.1"}}}, Services: []environment.ServiceChoice{}}, Desired: &resolution, Ready: &resolution}}
	profiles.profile.PublishedDefinition = profiles.profile.Definition.PublicationDefinition()
	service.SetEnvironmentProfiles(profiles)
	request := CreateRequest{OwnerID: "owner", IdempotencyKey: "codex-profile", ProfileID: profiles.profile.ID, ProfileRevision: 2, AgentFullAccess: true, InitialTerminal: &InitialTerminalIntent{OperationID: "permissions", Title: "Codex", LaunchKind: "codex", Argv: []string{"codex"}, WorkingDir: "/workspace/repo"}}
	accepted, err := service.Create(context.Background(), request)
	if err != nil || len(accepted.Tools) != 1 || !accepted.Tools[0].FullAccess || accepted.Tools[0].RequestedVersion != "0.157.1" || accepted.Tools[0].AdapterContract != "codex-app-server-v1" || accepted.Tools[0].MetadataProvider != "proxy-v1" || accepted.Tools[0].CapabilityEvidence != "codex-managed-auth-v3" {
		t.Fatalf("Codex profile binding = %+v, %v", accepted.Tools, err)
	}
	request.AgentFullAccess = false
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("permission change reused accepted operation: %v", err)
	}
}

func completedTestLifecycle(id string) Lifecycle {
	lifecycle := NewLifecycle(id, time.Now().UTC())
	lifecycle.Provision.Step = StepComplete
	return lifecycle
}

func TestInitialTerminalTitleUsesUnicodeCodePointLimit(t *testing.T) {
	request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "unicode-title", InitialTerminal: &InitialTerminalIntent{
		OperationID: "initial-title", LaunchKind: "terminal", Argv: []string{"/bin/bash"}, WorkingDir: "/workspace/repo", Columns: 120, Rows: 32,
	}}
	for _, unit := range []string{"a", "ø", "界", "🚀"} {
		request.InitialTerminal.Title = strings.Repeat(unit, 80)
		if err := validateCreate(request); err != nil {
			t.Fatalf("80 %q code points rejected: %v", unit, err)
		}
		request.InitialTerminal.Title = strings.Repeat(unit, 81)
		if err := validateCreate(request); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("81 %q code points: got %v, want invalid input", unit, err)
		}
	}
}

func TestCreatePersistsBeforeRuntimeAndIsIdempotent(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repository, environment.Tool{ID: "codex", Version: "0.154.0"})
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("pandbox-sandbox:1"))
	request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab", "codex"}, IdempotencyKey: "request-1"}

	first, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != StateReady || first.ContainerID != "container-1" || len(first.Capabilities) != 2 {
		t.Fatalf("unexpected session: %+v", first)
	}
	if runtime.creates != 1 || repository.statusAtRuntime != StateProvisioning {
		t.Fatalf("ordering mismatch: creates=%d status=%s", runtime.creates, repository.statusAtRuntime)
	}
	second, err := service.Create(context.Background(), request)
	if err != nil || second.ID != first.ID || runtime.creates != 1 {
		t.Fatalf("idempotent create = %+v, %v; creates=%d", second, err, runtime.creates)
	}
	request.RepositoryID = "different/project"
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("mismatched idempotent request error = %v", err)
	}
}

func TestCreateAllowsEmptySandboxWithoutRepositoryOrCapabilities(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("base-image"))
	record, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "empty-sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != StateReady || record.RepositoryID != "" || len(record.Capabilities) != 0 || runtime.creates != 1 {
		t.Fatalf("empty sandbox = %+v creates=%d", record, runtime.creates)
	}
}

func TestCreateReturnsThePersistedDisplayIdentity(t *testing.T) {
	base := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	repository := &identitySessionRepo{sessionRepo: base}
	runtime := &fakeRuntime{repository: base}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("base-image"))
	record, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "display-identity"})
	if err != nil {
		t.Fatal(err)
	}
	if record.DisplayIdentity == nil || record.DisplayIdentity.Name != "io" || record.DisplayIdentity.Background != "#d60000" || record.NamespaceSlot == nil || *record.NamespaceSlot != 0 {
		t.Fatalf("public persisted identity = %+v", record)
	}
}

func TestCreatePersistsInitialTerminalIntentInIdempotencyFingerprint(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, _ := NewService(repository, &fakeRuntime{repository: repository}, passProvisioner{}, fixedImages("base-image"))
	request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "sandbox-with-tab", InitialTerminal: &InitialTerminalIntent{OperationID: "initial-tab", Title: "Codex", Argv: []string{"codex"}, WorkingDir: "/workspace/repo", Environment: []string{"MODE=test"}}}
	created, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if created.InitialTerminal == nil || created.InitialTerminal.OperationID != "initial-tab" || created.RequestFingerprint == "" {
		t.Fatalf("created=%+v", created)
	}
	if created.InitialTerminal.Columns != 120 || created.InitialTerminal.Rows != 32 {
		t.Fatalf("initial terminal dimensions = %dx%d, want 120x32", created.InitialTerminal.Columns, created.InitialTerminal.Rows)
	}
	retried, err := service.Create(context.Background(), request)
	if err != nil || retried.ID != created.ID {
		t.Fatalf("retry=%+v err=%v", retried, err)
	}
	request.InitialTerminal.Title = "Terminal"
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("changed initial intent error=%v", err)
	}
}

type testCodexReadiness struct{ err error }

func (r *testCodexReadiness) CheckLaunch(context.Context, string, string) error { return r.err }

type lostCreateReplyRepository struct {
	*sessionRepo
	err error
}

func (r *lostCreateReplyRepository) InsertSessionIntent(ctx context.Context, record Record, revision int) (LifecycleWriteOutcome, error) {
	outcome, err := r.sessionRepo.InsertSessionIntent(ctx, record, revision)
	if err != nil {
		return outcome, err
	}
	return outcome, r.err
}

func TestCreateDistinguishesPreWriteFailureFromLostIntentAcknowledgement(t *testing.T) {
	transport := errors.New("connection closed")
	repository := &lostCreateReplyRepository{
		sessionRepo: &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}},
		err:         transport,
	}
	setTestReadyProfile(repository.sessionRepo, environment.Tool{ID: "codex", Version: "0.154.0"})
	runtime := &fakeRuntime{repository: repository.sessionRepo}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("base-image"))
	if err != nil {
		t.Fatal(err)
	}
	readiness := &testCodexReadiness{err: transport}
	service.SetAgentLaunchReadiness(readiness)
	request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "create-write-fence",
		LaunchMode: LaunchHeadless, AgentSelection: &AgentSelection{Kind: "codex", Model: "gpt-6-sol", Effort: "high"}, ReportPreWriteFailure: true}
	var preWrite *CreateNotStartedError
	if _, err := service.Create(t.Context(), request); !errors.As(err, &preWrite) || !errors.Is(err, transport) || len(repository.records) != 0 {
		t.Fatalf("launch transport error was not classified before the write: %v, %d records", err, len(repository.records))
	}
	readiness.err = nil
	if _, err := service.Create(t.Context(), request); errors.As(err, &preWrite) || !errors.Is(err, transport) || len(repository.records) != 1 {
		t.Fatalf("lost intent acknowledgement was misclassified: %v, %d records", err, len(repository.records))
	}
	request.IdempotencyKey, repository.err = "create-over-limit", &SandboxLimitError{Limit: 3}
	var full *SandboxLimitError
	if _, err := service.Create(t.Context(), request); !errors.As(err, &preWrite) || !errors.As(err, &full) {
		t.Fatalf("a full installation was not classified before the write: %v", err)
	}
}

func TestCreateGatesNewCodexLaunchButAllowsAcceptedRetry(t *testing.T) {
	for _, headless := range []bool{false, true} {
		t.Run(fmt.Sprint("headless=", headless), func(t *testing.T) {
			repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
			setTestReadyProfile(repository, environment.Tool{ID: "codex", Version: "0.154.0"})
			runtime := &fakeRuntime{repository: repository}
			service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("base-image"))
			readiness := &testCodexReadiness{}
			service.SetAgentLaunchReadiness(readiness)
			request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "codex-gate", InitialTerminal: &InitialTerminalIntent{OperationID: "initial", Title: "Codex", LaunchKind: "codex", Argv: []string{"codex"}, WorkingDir: "/workspace/repo"}}
			if headless {
				request.InitialTerminal = nil
				request.LaunchMode = LaunchHeadless
				request.AgentSelection = &AgentSelection{Kind: "codex", Model: "gpt-6-sol", Effort: "high"}
			}

			created, err := service.Create(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			readiness.err = &appRuntime.AgentLaunchError{Kind: agents.Codex, Code: "codex_connection_required", Reason: "not_connected"}
			retried, err := service.Create(context.Background(), request)
			if err != nil || retried.ID != created.ID {
				t.Fatalf("accepted retry=%+v err=%v", retried, err)
			}
			request.IdempotencyKey = "codex-rejected"
			if request.InitialTerminal != nil {
				request.InitialTerminal.OperationID = "other"
			}
			if _, err := service.Create(context.Background(), request); err == nil {
				t.Fatal("new Codex launch bypassed readiness")
			}
			if runtime.creates != 1 || len(repository.records) != 1 {
				t.Fatalf("rejected launch had side effects: creates=%d records=%d", runtime.creates, len(repository.records))
			}

		})
	}
}
func TestInitialTerminalFingerprintCanonicalizesEmptyEnvironment(t *testing.T) {
	base := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, RepositoryID: "42", Capabilities: []string{"gitlab"}, InitialTerminal: &InitialTerminalIntent{OperationID: "initial-tab", Title: "Terminal", Argv: []string{"/bin/bash"}, WorkingDir: "/workspace/repo"}}
	withEmpty := base
	withEmpty.InitialTerminal = cloneInitialTerminal(base.InitialTerminal)
	withEmpty.InitialTerminal.Environment = []string{}

	first, err := createRequestFingerprint(base)
	if err != nil {
		t.Fatal(err)
	}
	second, err := createRequestFingerprint(withEmpty)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("nil and empty initial terminal environments produced different fingerprints: %q != %q", first, second)
	}
	if cloned := cloneInitialTerminal(base.InitialTerminal); cloned.Environment == nil {
		t.Fatal("initial terminal environment must remain a canonical empty array")
	}
}

func TestInitialTerminalDimensionsParticipateInFingerprint(t *testing.T) {
	base := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, RepositoryID: "42", Capabilities: []string{"gitlab"}, InitialTerminal: &InitialTerminalIntent{OperationID: "initial-tab", Title: "Terminal", Argv: []string{"/bin/bash"}, WorkingDir: "/workspace/repo", Columns: 120, Rows: 32}}
	changed := base
	changed.InitialTerminal = cloneInitialTerminal(base.InitialTerminal)
	changed.InitialTerminal.Columns = 121
	first, err := createRequestFingerprint(base)
	if err != nil {
		t.Fatal(err)
	}
	second, err := createRequestFingerprint(changed)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("initial terminal dimensions did not change request fingerprint")
	}
}

func TestCreateRequiresGitLabOnlyWhenRepositoryIsSelected(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, _ := NewService(repository, &fakeRuntime{repository: repository}, passProvisioner{}, fixedImages("base-image"))
	_, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: "42", IdempotencyKey: "repository-without-provider"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("repository without GitLab error = %v", err)
	}
}

func TestConcurrentIdempotentCreateProvisionsOnce(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab"}, IdempotencyKey: "same-request"}
	var wait sync.WaitGroup
	errorsFound := make(chan error, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, err := service.Create(context.Background(), request)
			errorsFound <- err
		}()
	}
	wait.Wait()
	close(errorsFound)
	for err := range errorsFound {
		if err != nil {
			t.Fatal(err)
		}
	}
	if runtime.creates != 1 {
		t.Fatalf("runtime creates = %d, want 1", runtime.creates)
	}
}

func TestCreateUnknownDockerOutcomeRemainsRecoverable(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{createErr: errors.New("secret daemon detail")}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	_, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: "7", Capabilities: []string{"gitlab"}, IdempotencyKey: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	record, _ := repository.SessionByIdempotencyKey(context.Background(), "failed")
	if record.Status != StateProvisioning || record.Lifecycle.Retry.Step != StepEnsureWorkspace || record.Lifecycle.Retry.Reason != "dependency_unavailable" {
		t.Fatalf("failure record = %+v", record)
	}
}

type createWaitFailureRepo struct {
	*sessionRepo
	err error
}

func (r *createWaitFailureRepo) SessionByID(context.Context, string) (Record, error) {
	return Record{}, r.err
}

func TestCreateResponseWait(t *testing.T) {
	unavailable := errors.New("read unavailable")
	for _, tc := range []struct {
		name             string
		async            bool
		readErr, wantErr error
	}{
		{"wait deadline returns accepted record", false, fmt.Errorf("bounded MongoDB read: %w", context.DeadlineExceeded), nil},
		{"wait reports a read error", false, unavailable, unavailable},
		{"async skips the wait", true, unavailable, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
			repository := &createWaitFailureRepo{sessionRepo: base, err: tc.readErr}
			service, err := NewService(repository, &fakeRuntime{repository: base}, passProvisioner{}, fixedImages("image"))
			if err != nil {
				t.Fatal(err)
			}
			service.controller.Start()
			defer service.controller.Close()
			req := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "accepted", RespondAsync: tc.async}
			record, err := service.Create(t.Context(), req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Create() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if record.ID == "" || record.Status != StateProvisioning {
				t.Fatalf("Create() = %+v; want durable provisioning record", record)
			}
			req.RespondAsync = !req.RespondAsync
			if again, err := service.Create(t.Context(), req); err != nil || again.ID != record.ID {
				t.Fatalf("replay = %s, %v", again.ID, err)
			}
		})
	}
}

func TestCreatePreservesWorkspaceAfterProvisioningFailure(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{deleteErr: errors.New("Docker delete failed")}
	service, _ := NewService(repository, runtime, failingProvisioner{}, fixedImages("image"))
	_, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: "1", Capabilities: []string{"gitlab"}, IdempotencyKey: "cleanup"})
	if err == nil {
		t.Fatal("Create succeeded")
	}
	record, _ := repository.SessionByIdempotencyKey(context.Background(), "cleanup")
	if record.Status != StateFailed || !record.CleanupPending || runtime.deletes != 0 {
		t.Fatalf("record=%+v deletes=%d", record, runtime.deletes)
	}
}

func TestCreatePersistsPartialWorkspaceIdentityForObservation(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{createErr: errors.New("tool installation failed"), createSandbox: appRuntime.Sandbox{ContainerID: "partial-container", SessionID: "ignored", Role: appRuntime.RoleWorkspace}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	_, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "partial"})
	if err != nil {
		t.Fatal(err)
	}
	record, _ := repository.SessionByIdempotencyKey(context.Background(), "partial")
	if record.Status != StateProvisioning || record.ContainerID != "partial-container" || record.CleanupPending || runtime.deletes != 0 {
		t.Fatalf("partial workspace was not preserved: record=%+v deletes=%d", record, runtime.deletes)
	}
}

func TestCreateRejectsUnknownCapability(t *testing.T) {
	invalid := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", RepositoryID: "1", Capabilities: []string{"gitlab", "unknown"}, IdempotencyKey: "invalid"}
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, _ := NewService(repository, &fakeRuntime{repository: repository}, passProvisioner{}, fixedImages("image"))
	if _, err := service.Create(context.Background(), invalid); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown capability error = %v", err)
	}
}

func TestDeleteRequiresForceForDirtyOrUnpushedWork(t *testing.T) {
	record := Record{ID: "session", OwnerID: "owner", RepositoryID: "1", ContainerID: "container", Status: StateReady, Lifecycle: completedTestLifecycle("session")}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{runResults: []appRuntime.RunResult{{ExitCode: 0, Stdout: []byte(" M file.go\x00?? notes.txt\x00")}, {ExitCode: 0}, {ExitCode: 0, Stdout: []byte("2\n")}, {ExitCode: 0, Stdout: []byte("abc first\ndef second\n")}}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	report, err := service.Delete(context.Background(), "owner", "session", false)
	if !errors.Is(err, ErrUnsafeClose) || report.Clean || runtime.deletes != 0 || repository.records["session"].Status != StateReady || repository.records["session"].Lifecycle.NextAttemptAt == nil {
		t.Fatalf("Delete report=%+v err=%v deletes=%d", report, err, runtime.deletes)
	}
	runtime.runIndex = 0
	if _, err := service.Delete(context.Background(), "owner", "session", true); err != nil {
		t.Fatal(err)
	}
	if runtime.deletes != 1 || repository.records["session"].Status != StateDeleted {
		t.Fatalf("deletes=%d record=%+v", runtime.deletes, repository.records["session"])
	}
}

// DeleteOperation names the deletion each request was admitted into: the
// one whose stored result refused it, and a new one for the next request.
func TestDeleteOperationNamesTheAdmittedDeletion(t *testing.T) {
	record := Record{ID: "session", OwnerID: "owner", RepositoryID: "1", ContainerID: "container", Status: StateReady, Lifecycle: completedTestLifecycle("session")}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{runResults: []appRuntime.RunResult{{ExitCode: 0, Stdout: []byte(" M file.go\x00")}, {ExitCode: 0}, {ExitCode: 0, Stdout: []byte("0\n")}, {ExitCode: 0}}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	_, refused, err := service.DeleteOperation(context.Background(), "owner", "session", DeleteOptions{Force: false})
	result := repository.records["session"].Lifecycle.LastDeleteResult
	if !errors.Is(err, ErrUnsafeClose) || refused == "" || result == nil || result.OperationID != refused || result.Outcome != "rejected" {
		t.Fatalf("refused operation %q err %v, stored result %+v", refused, err, result)
	}
	runtime.runIndex = 0
	_, accepted, err := service.DeleteOperation(context.Background(), "owner", "session", DeleteOptions{Force: true})
	result = repository.records["session"].Lifecycle.LastDeleteResult
	if err != nil || accepted == "" || accepted == refused || result == nil || result.OperationID != accepted || repository.records["session"].Status != StateDeleted {
		t.Fatalf("accepted operation %q (refused %q) err %v, stored result %+v", accepted, refused, err, result)
	}
	if _, again, err := service.DeleteOperation(context.Background(), "owner", "session", DeleteOptions{Force: true}); err != nil || again != "" {
		t.Fatalf("a deleted session's operation = %q, %v", again, err)
	}
}

type readyDuringUpgradeRepo struct {
	*sessionRepo
	attempts int
}

func (r *readyDuringUpgradeRepo) RequestSessionDeletion(ctx context.Context, id, operation string, opts DeleteOptions, now time.Time) (LifecycleWriteOutcome, error) {
	r.attempts++
	record := r.records[id]
	if r.attempts == 1 {
		// A normal close wins admission before the cancellation write.
		record.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "close", RequestedAt: now}
	} else {
		// Readiness wins before cancellation can upgrade that close.
		record.FirstWorkReadyAt = &now
	}
	r.records[id] = record
	return r.sessionRepo.RequestSessionDeletion(ctx, id, operation, opts, now)
}

func TestCancelCreationRefusesUpgradeAfterFirstWorkReady(t *testing.T) {
	record := Record{ID: "session", OwnerID: "owner", Status: StateReady, Lifecycle: completedTestLifecycle("session")}
	record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "running"}
	repo := &readyDuringUpgradeRepo{sessionRepo: &sessionRepo{records: map[string]Record{record.ID: record}}}
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	_, operation, err := service.DeleteOperation(t.Context(), record.OwnerID, record.ID, DeleteOptions{CancelCreation: true})
	if repo.attempts != 2 || operation != "" || !errors.Is(err, ErrCreationAlreadyReady) || errors.Is(err, ErrOperationPending) {
		t.Fatalf("attempts %d, operation %q, error %v", repo.attempts, operation, err)
	}
	if pending := repo.records[record.ID].Lifecycle.PendingDelete; pending == nil || pending.OperationID != "close" || pending.Force {
		t.Fatalf("normal close changed: %+v", pending)
	}
}

// admissionContextRepo admits a deletion only in a live context, as the
// store does, and calls admitted once a deletion intent is written.
type admissionContextRepo struct {
	*sessionRepo
	admitted func()
}

func (r *admissionContextRepo) RequestSessionDeletion(ctx context.Context, id, operationID string, opts DeleteOptions, now time.Time) (LifecycleWriteOutcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	outcome, err := r.sessionRepo.RequestSessionDeletion(ctx, id, operationID, opts, now)
	if err == nil && outcome == LifecycleApplied && r.admitted != nil {
		r.admitted()
	}
	return outcome, err
}

// A deletion requested by a client already gone admits nothing; one whose
// client goes away right after admission runs to its end in the lifecycle
// controller, and its request still names the operation.
func TestDeleteOperationIsBoundToTheRequestOnlyUntilAdmission(t *testing.T) {
	newService := func() (*Service, *admissionContextRepo, *fakeRuntime) {
		record := Record{ID: "session", OwnerID: "owner", RepositoryID: "1", ContainerID: "container", Status: StateReady, Lifecycle: completedTestLifecycle("session")}
		repository := &admissionContextRepo{sessionRepo: &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}}
		runtime := &fakeRuntime{repository: repository.sessionRepo}
		service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
		if err != nil {
			t.Fatal(err)
		}
		return service, repository, runtime
	}
	service, repository, _ := newService()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, operation, err := service.DeleteOperation(gone, "owner", "session", DeleteOptions{Force: true}); err == nil || operation != "" {
		t.Fatalf("a canceled request: operation %q, err %v", operation, err)
	}
	if current := repository.records["session"]; current.Lifecycle.PendingDelete != nil || current.Lifecycle.Delete != nil || current.Status != StateReady {
		t.Fatalf("a canceled request wrote a deletion: %+v", current.Lifecycle)
	}

	service, repository, runtime := newService()
	controller, err := service.lifecycleController()
	if err != nil {
		t.Fatal(err)
	}
	controller.Start()
	closeController := sync.OnceValue(controller.Close)
	t.Cleanup(func() { closeController() })
	request, drop := context.WithCancel(context.Background())
	repository.admitted = drop
	_, operation, err := service.DeleteOperation(request, "owner", "session", DeleteOptions{Force: true})
	if operation == "" || err == nil {
		t.Fatalf("a request dropped after admission: operation %q, err %v", operation, err)
	}
	wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	current, completed, err := controller.Wait(wait, "session", func(record Record) bool { return record.Status == StateDeleted })
	// Closing waits for the workers: the runtime is read after them.
	closeController()
	if err != nil || !completed || runtime.deletes != 1 {
		t.Fatalf("the admitted deletion did not finish: %+v completed %v err %v deletes %d", current.Status, completed, err, runtime.deletes)
	}
	if result := current.Lifecycle.LastDeleteResult; result == nil || result.OperationID != operation {
		t.Fatalf("the finished deletion is not the admitted one: %+v, want %q", result, operation)
	}
}

func TestCloseAndDeleteCleanEmptySandboxUsesFilesystemInspection(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("session", now)
	lifecycle.Provision.Step = StepComplete
	record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateReady, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{runResults: []appRuntime.RunResult{{ExitCode: 0}}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	report, err := service.CloseCheck(context.Background(), "owner", "session")
	if err != nil || !report.Clean || runtime.runIndex != 1 {
		t.Fatalf("empty close check report=%+v err=%v runs=%d", report, err, runtime.runIndex)
	}
	if _, err := service.Delete(context.Background(), "owner", "session", false); err != nil {
		t.Fatal(err)
	}
	if runtime.deletes != 1 || repository.records["session"].Status != StateDeleted {
		t.Fatalf("deletes=%d record=%+v", runtime.deletes, repository.records["session"])
	}
}

func TestEmptySandboxFilesRequireForceDelete(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("session", now)
	lifecycle.Provision.Step = StepComplete
	record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateReady, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{runResults: []appRuntime.RunResult{{ExitCode: 0, Stdout: []byte("/workspace/repo/notes.txt\x00/workspace/repo/dir\x00")}}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	report, err := service.Delete(context.Background(), "owner", "session", false)
	if !errors.Is(err, ErrUnsafeClose) || report.Clean || !reflect.DeepEqual(report.UntrackedFiles, []string{"notes.txt", "dir"}) || runtime.deletes != 0 {
		t.Fatalf("Delete report=%+v err=%v deletes=%d", report, err, runtime.deletes)
	}
	runtime.runIndex = 0
	if _, err := service.Delete(context.Background(), "owner", "session", true); err != nil {
		t.Fatal(err)
	}
	if runtime.deletes != 1 || repository.records["session"].Status != StateDeleted {
		t.Fatalf("deletes=%d record=%+v", runtime.deletes, repository.records["session"])
	}
}

func TestDeleteCleansFailedAndResumesDeletingSessionsIdempotently(t *testing.T) {
	for _, state := range []State{StateFailed, StateDeleting} {
		t.Run(string(state), func(t *testing.T) {
			lifecycle := completedTestLifecycle("session")
			if state == StateFailed {
				lifecycle.Provision.Step = StepFailed
			} else {
				lifecycle.Delete = &DeleteLifecycle{OperationID: "existing-delete", Force: true, Step: StepDeleteResources}
			}
			record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: state, CleanupPending: true, Lifecycle: lifecycle}
			repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
			runtime := &fakeRuntime{}
			service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
			if _, err := service.Delete(context.Background(), "owner", "session", true); err != nil {
				t.Fatal(err)
			}
			if runtime.deletes != 1 || repository.records["session"].Status != StateDeleted {
				t.Fatalf("deletes=%d record=%+v", runtime.deletes, repository.records["session"])
			}
			if _, err := service.Delete(context.Background(), "owner", "session", true); err != nil {
				t.Fatalf("idempotent deleted retry: %v", err)
			}
			if runtime.deletes != 1 {
				t.Fatalf("deleted retry called runtime again: %d", runtime.deletes)
			}
		})
	}
}

func TestFailedSessionRequiresExplicitForce(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("failed", now)
	lifecycle.Provision.Step = StepFailed
	record := Record{ID: "failed", OwnerID: "owner", ContainerID: "container", Status: StateFailed, CleanupPending: true, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if _, err := service.Delete(context.Background(), "owner", record.ID, false); !errors.Is(err, ErrExplicitForceRequired) {
		t.Fatalf("non-force failed delete error=%v", err)
	}
	current, _ := repository.SessionByID(context.Background(), record.ID)
	if current.Status != StateFailed || runtime.deletes != 0 || current.Lifecycle.PendingDelete != nil {
		t.Fatalf("failed workspace changed without force: record=%+v deletes=%d", current, runtime.deletes)
	}
}

func TestForceDeleteCancelsProvisioning(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("provisioning-delete", now)
	lifecycle.Provision.Step = StepEnsureWorkspace
	record := Record{ID: "provisioning-delete", OwnerID: "owner", Status: StateProvisioning, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if _, err := service.Delete(context.Background(), "owner", record.ID, true); err != nil {
		t.Fatal(err)
	}
	current, _ := repository.SessionByID(context.Background(), record.ID)
	if current.Status != StateDeleted {
		t.Fatalf("force delete during provisioning status=%s", current.Status)
	}
}

func TestExplicitForceDeleteDoesNotRequireAgentExecutionCapacity(t *testing.T) {
	record := Record{ID: "session", OwnerID: "owner", Status: StateReady, ContainerID: "container", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true, Lifecycle: completedTestLifecycle("session")}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	report, err := service.Delete(context.Background(), "owner", "session", true)
	if err != nil || runtime.deletes != 1 || repository.records["session"].Status != StateDeleted {
		t.Fatalf("report=%+v deletes=%d state=%s error=%v", report, runtime.deletes, repository.records["session"].Status, err)
	}
}

func TestForceDeleteUpgradesRejectedCloseWaitingForReopen(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("force-after-rejection", now)
	lifecycle.Provision.Step = StepComplete
	record := Record{ID: "force-after-rejection", OwnerID: "owner", RepositoryID: "42", Status: StateReady, ContainerID: "workspace", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}
	runtime := &admissionTestRuntime{}
	runtime.onSend = func(value any) {
		encoded, _ := json.Marshal(value)
		var message map[string]any
		_ = json.Unmarshal(encoded, &message)
		kind, _ := message["type"].(string)
		runtime.reply = map[string]any{"type": kind + ".result", "request_id": message["request_id"]}
		switch kind {
		case "runtime.close_admission":
			runtime.reply["admission_open"] = false
			runtime.reply["admission_revision"] = message["admission_revision"]
			runtime.reply["operation_id"] = message["operation_id"]
		case "runtime.open_admission":
			runtime.reply["type"] = "error"
			runtime.reply["message"] = "admission publication unavailable"
		case "execution.start", "execution.subscribe":
			runtime.reply["execution"] = map[string]any{"id": message["execution_id"], "status": "failed", "output_complete": true, "exit_code": 128, "runtime_incarnation": "incarnation"}
			runtime.reply["output"] = map[string]any{"chunks": []any{}, "has_more": false}
		}
	}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	defer controller.Close()

	if _, err := service.Delete(context.Background(), record.OwnerID, record.ID, false); !errors.Is(err, ErrUnsafeClose) && !errors.Is(err, ErrOperationPending) {
		t.Fatalf("safe delete error=%v", err)
	}
	intermediate, _ := repository.SessionByID(context.Background(), record.ID)
	if intermediate.Lifecycle.Delete == nil || intermediate.Lifecycle.Delete.Step != StepReopenAdmission {
		t.Fatalf("safe delete did not remain in reopen: %+v", intermediate.Lifecycle)
	}
	if _, err := service.Delete(context.Background(), record.OwnerID, record.ID, true); err != nil {
		t.Fatal(err)
	}
	result, _ := repository.SessionByID(context.Background(), record.ID)
	if result.Status != StateDeleted || runtime.deletes != 1 {
		t.Fatalf("force delete result=%+v deletes=%d", result, runtime.deletes)
	}
}

func TestDeleteRetriesFailedCleanupWithoutRestart(t *testing.T) {
	lifecycle := completedTestLifecycle("session")
	lifecycle.Provision.Step = StepFailed
	record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateFailed, CleanupPending: true, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{deleteErr: errors.New("Docker unavailable")}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	clock := time.Now().UTC()
	service.now = func() time.Time { return clock }
	service.controller.now = func() time.Time { return clock }
	if _, err := service.Delete(context.Background(), "owner", "session", true); !errors.Is(err, ErrOperationPending) || repository.records["session"].Status != StateDeleting {
		t.Fatalf("first Delete error=%v record=%+v", err, repository.records["session"])
	}
	runtime.deleteErr = nil
	clock = clock.Add(31 * time.Second)
	if _, err := service.Delete(context.Background(), "owner", "session", true); err != nil {
		t.Fatal(err)
	}
	if runtime.deletes != 2 || repository.records["session"].Status != StateDeleted {
		t.Fatalf("deletes=%d record=%+v", runtime.deletes, repository.records["session"])
	}
}

func TestConcurrentDeleteRunsRuntimeCleanupOnce(t *testing.T) {
	lifecycle := completedTestLifecycle("session")
	lifecycle.Delete = &DeleteLifecycle{OperationID: "existing-delete", Force: true, Step: StepDeleteResources}
	record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateDeleting, CleanupPending: true, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &blockingDeleteRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	service.controller.Start()
	defer service.controller.Close()
	errorsFound := make(chan error, 2)
	go func() {
		_, err := service.Delete(context.Background(), "owner", "session", true)
		errorsFound <- err
	}()
	<-runtime.entered
	go func() {
		_, err := service.Delete(context.Background(), "owner", "session", true)
		errorsFound <- err
	}()
	close(runtime.release)
	for range 2 {
		if err := <-errorsFound; err != nil {
			t.Fatalf("concurrent Delete: %v", err)
		}
	}
	if runtime.deleteCount() != 1 || repository.records["session"].Status != StateDeleted {
		t.Fatalf("runtime deletes=%d record=%+v", runtime.deleteCount(), repository.records["session"])
	}
}

func TestCloseCheckParsesRenameAndPreservesSpaces(t *testing.T) {
	record := Record{ID: "session", OwnerID: "owner", RepositoryID: "1", ContainerID: "container", Status: StateReady}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{runResults: []appRuntime.RunResult{
		{ExitCode: 0, Stdout: []byte("R  new name.txt\x00 old name.txt\x00??  padded name \x00")},
		{ExitCode: 0},
	}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	report, err := service.CloseCheck(context.Background(), "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.ModifiedFiles) != 1 || report.ModifiedFiles[0] != " old name.txt -> new name.txt" {
		t.Fatalf("modified files = %#v", report.ModifiedFiles)
	}
	if len(report.UntrackedFiles) != 1 || report.UntrackedFiles[0] != " padded name " {
		t.Fatalf("untracked files = %#v", report.UntrackedFiles)
	}
}

func TestCloseCheckProtectsIgnoredFilesStashesAndCommitsOnOtherBranches(t *testing.T) {
	tests := []struct {
		name       string
		results    []appRuntime.RunResult
		assertions func(*testing.T, CloseReport)
	}{
		{
			name:    "ignored file",
			results: []appRuntime.RunResult{{ExitCode: 0, Stdout: []byte("!! .env\x00")}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
			assertions: func(t *testing.T, report CloseReport) {
				if !reflect.DeepEqual(report.IgnoredFiles, []string{".env"}) {
					t.Fatalf("ignored files = %v", report.IgnoredFiles)
				}
			},
		},
		{
			name:    "stash",
			results: []appRuntime.RunResult{{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0, Stdout: []byte("stash@{0} WIP on main\n")}},
			assertions: func(t *testing.T, report CloseReport) {
				if len(report.Stashes) != 1 {
					t.Fatalf("stashes = %v", report.Stashes)
				}
			},
		},
		{
			name:    "commit on another local branch",
			results: []appRuntime.RunResult{{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0, Stdout: []byte("abc123 local work\n")}, {ExitCode: 0}},
			assertions: func(t *testing.T, report CloseReport) {
				if len(report.LocalCommits) != 1 {
					t.Fatalf("local commits = %v", report.LocalCommits)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record := Record{ID: "session", OwnerID: "owner", RepositoryID: "1", ContainerID: "container", Status: StateReady}
			repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
			runtime := &fakeRuntime{runResults: test.results}
			service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
			report, err := service.CloseCheck(context.Background(), "owner", "session")
			if err != nil {
				t.Fatal(err)
			}
			if report.Clean {
				t.Fatalf("report unexpectedly clean: %+v", report)
			}
			test.assertions(t, report)
		})
	}
}

func TestCloseCheckProtectsUniqueDetachedHEADCommit(t *testing.T) {
	repositoryPath := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repositoryPath, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@pandbox.invalid"},
		{"config", "user.name", "Pandbox Test"},
	} {
		runGit(t, repositoryPath, args...)
	}
	if err := os.WriteFile(filepath.Join(repositoryPath, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repositoryPath, "add", "base.txt")
	runGit(t, repositoryPath, "commit", "-m", "base")
	runGit(t, repositoryPath, "update-ref", "refs/remotes/origin/main", "HEAD")
	runGit(t, repositoryPath, "checkout", "--detach")
	if err := os.WriteFile(filepath.Join(repositoryPath, "detached.txt"), []byte("unique\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repositoryPath, "add", "detached.txt")
	runGit(t, repositoryPath, "commit", "-m", "unique detached work")

	record := Record{ID: "session", OwnerID: "owner", RepositoryID: "1", ContainerID: "container", Status: StateReady}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &localGitRuntime{repoPath: repositoryPath}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	report, err := service.CloseCheck(context.Background(), "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	if report.Clean || len(report.LocalCommits) != 1 || !strings.Contains(report.LocalCommits[0], "unique detached work") {
		t.Fatalf("detached HEAD report = %+v", report)
	}
}

func TestUploadFileIsBoundedAndConfinedToAttachmentDirectory(t *testing.T) {
	record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateReady}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))

	destination, err := service.UploadFile(context.Background(), "owner", "session", "specification.md", []byte("content"))
	if err != nil {
		t.Fatal(err)
	}
	if destination != "/workspace/attachments/specification.md" || runtime.uploadName != destination || string(runtime.uploadContent) != "content" || runtime.uploadMode != 0o600 {
		t.Fatalf("upload destination=%q runtime=%q content=%q mode=%o", destination, runtime.uploadName, runtime.uploadContent, runtime.uploadMode)
	}
	if runtime.uploadSandbox.ContainerID != "container" || runtime.uploadSandbox.SessionID != "session" || runtime.uploadSandbox.Role != appRuntime.RoleWorkspace {
		t.Fatalf("upload sandbox identity = %+v", runtime.uploadSandbox)
	}
	for _, name := range []string{"../secret", "nested/file", ".", "..", " .. ", "", "  ", "tab\tname", strings.Repeat("n", 256)} {
		if _, err := service.UploadFile(context.Background(), "owner", "session", name, nil); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("UploadFile(%q) error = %v", name, err)
		}
	}
	if _, err := service.UploadFile(context.Background(), "owner", "session", "large", make([]byte, MaxUploadBytes+1)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("oversized UploadFile error = %v", err)
	}
}

func TestAttachmentDisplayName(t *testing.T) {
	const compact = "1234567812344abc8def123456789abc-"
	const web = "web-12345678-1234-4abc-bdef-123456789abc-"
	const nonASCII = "résumé.pdf"
	for _, tc := range []struct{ file, want string }{
		{compact + "report.pdf", "report.pdf"},
		{web + "1-report.pdf", "report.pdf"},
		{web + "10-" + nonASCII, nonASCII},
		{"report.pdf", "report.pdf"},
		{compact, compact},
		{web + "1-", web + "1-"},
		{compact + web + "2-a", web + "2-a"},
		{"1234567812341abc8def123456789abc-a", "1234567812341abc8def123456789abc-a"},
		{"1234567812344abccdef123456789abc-a", "1234567812344abccdef123456789abc-a"},
		{strings.ToUpper(compact) + "a", strings.ToUpper(compact) + "a"},
		{"web-12345678-1234-5abc-bdef-123456789abc-1-a", "web-12345678-1234-5abc-bdef-123456789abc-1-a"},
		{web + "0-a", web + "0-a"},
		{web + "11-a", web + "11-a"},
	} {
		if got := AttachmentDisplayName(tc.file); got != tc.want {
			t.Errorf("AttachmentDisplayName(%q) = %q, want %q", tc.file, got, tc.want)
		}
	}
}

// The upload and a conversation message that names an
// uploaded file share one rule: spaces around the name are dropped, and
// the name is one path element inside the attachment directory.
func TestAttachmentNameIsOneElementOfTheAttachmentDirectory(t *testing.T) {
	for name, want := range map[string]string{"screen.png": "screen.png", "  log.txt ": "log.txt", "file résumé.pdf": "file résumé.pdf",
		"a..b": "a..b", ".hidden": ".hidden", strings.Repeat("n", 255): strings.Repeat("n", 255)} {
		normalized, valid := AttachmentName(name)
		if !valid || normalized != want || AttachmentPath(normalized) != "/workspace/attachments/"+want {
			t.Fatalf("AttachmentName(%q) = %q %v, path %q", name, normalized, valid, AttachmentPath(normalized))
		}
	}
	for _, name := range []string{"", " ", ".", "..", " .. ", "../x", "a/b", "/abs", "a\x00b", "line\nbreak", strings.Repeat("n", 256)} {
		if _, valid := AttachmentName(name); valid {
			t.Fatalf("AttachmentName(%q) is valid", name)
		}
	}
}

func TestDeleteIntentImmediatelyClosesNewFileWriteAdmission(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("session", now)
	lifecycle.OwnerGeneration = 1
	lifecycle.ResourcesRecoveredGeneration = 1
	lifecycle.Provision.Step = StepComplete
	lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete-session", RequestedAt: now}
	record := Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateReady, Lifecycle: lifecycle}
	repository := &sessionRepo{records: map[string]Record{"session": record}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))

	if _, err := service.UploadFile(context.Background(), "owner", "session", "blocked", []byte("content")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("upload after durable delete intent error = %v", err)
	}
	if runtime.uploadName != "" {
		t.Fatalf("runtime write started after delete intent: %q", runtime.uploadName)
	}
}

type sessionRepo struct {
	mu              sync.Mutex
	records         map[string]Record
	byKey           map[string]string
	statusAtRuntime State
	profile         *environment.Profile
}

func (r *sessionRepo) EnvironmentProfile(_ context.Context, owner, id string) (environment.Profile, error) {
	if id != environment.DefaultProfileID || owner == "" {
		return environment.Profile{}, environment.ErrProfileNotFound
	}
	if r.profile != nil {
		return *r.profile, nil
	}
	resolution := environment.Resolution{Platform: "linux/amd64", BaseImage: "sha256:test-base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "test", WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: sessionTestLocalImage(), Tools: []environment.Tool{}, Services: []environment.Service{}}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, _ = resolution.Identity()
	definition := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{}}
	return environment.Profile{ID: id, Revision: 1, Active: true, Status: "ready", Definition: definition, PublishedDefinition: definition.PublicationDefinition(), Desired: &resolution, Ready: &resolution}, nil
}

func setTestReadyProfile(r *sessionRepo, tools ...environment.Tool) {
	resolution := environment.Resolution{Platform: "linux/amd64", BaseImage: "sha256:test-base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "test", WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: sessionTestLocalImage(), Tools: tools, Services: []environment.Service{}}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, _ = resolution.Identity()
	definition := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{}}
	for _, tool := range tools {
		definition.Tools = append(definition.Tools, environment.ToolChoice{ID: tool.ID, Selector: environment.Selector{Kind: environment.SelectExact, Version: tool.Version}})
	}
	r.profile = &environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Active: true, Status: "ready", Definition: definition, PublishedDefinition: definition.PublicationDefinition(), Desired: &resolution, Ready: &resolution}
}

type admissionTestRuntime struct {
	fakeRuntime
	reply        map[string]any
	onSend       func(any)
	capabilities []string
}

func (r *admissionTestRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &admissionTestBridge{runtime: r}, nil
}

type admissionTestBridge struct {
	runtime *admissionTestRuntime
}

func (b *admissionTestBridge) Identity() appRuntime.AgentIdentity {
	capabilities := b.runtime.capabilities
	if capabilities == nil {
		capabilities = appRuntime.CurrentCapabilities()
	}
	return appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), Incarnation: "incarnation", Capabilities: capabilities, VTProfile: appRuntime.VTProfileV1, ProcessProfile: testProcessProfile()}
}
func (*admissionTestBridge) Close() error { return nil }
func (b *admissionTestBridge) Send(_ context.Context, value any) error {
	if b.runtime.onSend != nil {
		b.runtime.onSend(value)
	}
	return nil
}
func (b *admissionTestBridge) Receive(_ context.Context, destination any) error {
	encoded, _ := json.Marshal(b.runtime.reply)
	return json.Unmarshal(encoded, destination)
}

func TestAdmissionRequiresExactDurableAcknowledgement(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := NewLifecycle("admission", now)
	lifecycle.Delete = &DeleteLifecycle{OperationID: "delete-admission", AdmissionRevision: 7}
	record := Record{ID: "admission", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", Lifecycle: lifecycle}
	runtime := &admissionTestRuntime{reply: map[string]any{"type": "runtime.close_admission.result", "admission_open": true, "admission_revision": int64(7), "operation_id": "delete-admission"}}
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	if _, _, err := service.setRuntimeAdmission(context.Background(), record, false); err == nil {
		t.Fatal("mismatched admission acknowledgement was accepted")
	}
	runtime.reply["admission_open"] = false
	if _, _, err := service.setRuntimeAdmission(context.Background(), record, false); err != nil {
		t.Fatalf("exact admission acknowledgement rejected: %v", err)
	}
}

func (r *sessionRepo) InsertSession(_ context.Context, record Record) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byKey[record.IdempotencyKey]; ok {
		return false, nil
	}
	r.records[record.ID] = record
	r.byKey[record.IdempotencyKey] = record.ID
	return true, nil
}
func (r *sessionRepo) InsertSessionIntent(ctx context.Context, record Record, _ int) (LifecycleWriteOutcome, error) {
	ok, err := r.InsertSession(ctx, record)
	if ok {
		return LifecycleApplied, err
	}
	return LifecycleConflict, err
}

type identitySessionRepo struct{ *sessionRepo }

func (r *identitySessionRepo) InsertSessionIntentRecord(ctx context.Context, record Record, _ int) (Record, LifecycleWriteOutcome, error) {
	identity := DisplayIdentity{Name: "io", ColorKey: "g01", PaletteVersion: DisplayPaletteVersion}
	slot := 0
	record.DisplayIdentity, record.NamespaceSlot = &identity, &slot
	outcome, err := r.InsertSessionIntent(ctx, record, 0)
	return record, outcome, err
}
func (r *sessionRepo) RequestSessionDeletion(_ context.Context, id, operationID string, opts DeleteOptions, now time.Time) (LifecycleWriteOutcome, error) {
	force := opts.Forced()
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok {
		return LifecycleNotFound, nil
	}
	if opts.CancelCreation && (record.FirstWorkReadyAt != nil || record.Lifecycle.ProjectPreparation == nil) {
		return "", ErrCreationAlreadyReady
	}
	if (record.Status == StateFailed || record.Status == StateIncompatible) && !force {
		return LifecycleForceRequired, nil
	}
	if record.Status == StateProvisioning && !force {
		return LifecycleConflict, nil
	}
	if record.Status == StateDeleted || record.Lifecycle.Delete != nil {
		if force && record.Lifecycle.Delete != nil && record.Lifecycle.Delete.OperationID == operationID &&
			record.Lifecycle.Delete.Force && record.Lifecycle.Delete.RequestedAt.IsZero() && record.failedProvisioningCleanup() {
			record.Lifecycle = record.Lifecycle.Clone()
			record.Lifecycle.Delete.RequestedAt = now
			record.Lifecycle.Revision++
			record.Lifecycle.NextAttemptAt = &now
			r.records[id] = record
			return LifecycleApplied, nil
		}
		if force && record.Lifecycle.Delete != nil && record.Lifecycle.Delete.OperationID == operationID && !record.Lifecycle.Delete.Force {
			record.Lifecycle = record.Lifecycle.Clone()
			record.Lifecycle.Delete.Force = true
			record.Lifecycle.Revision++
			record.Lifecycle.NextAttemptAt = &now
			r.records[id] = record
			return LifecycleApplied, nil
		}
		return LifecycleConflict, nil
	}
	if record.Lifecycle.SchemaVersion != LifecycleSchemaVersion {
		return LifecycleConflict, nil
	}
	if record.Lifecycle.PendingDelete != nil && record.Lifecycle.PendingDelete.OperationID != operationID {
		return LifecycleConflict, nil
	}
	if record.Lifecycle.PendingDelete != nil {
		if record.Lifecycle.PendingDelete.Force || !force {
			return LifecycleConflict, nil
		}
		force = true
	}
	if record.Status != StateReady && record.Status != StateFailed && record.Status != StateProvisioning && record.Status != StateIncompatible {
		return LifecycleConflict, nil
	}
	record.Lifecycle.PendingDelete = &DeleteIntent{OperationID: operationID, Force: force, RequestedAt: now, CheckID: opts.CheckID}
	record.Lifecycle.Revision++
	record.Lifecycle.NextAttemptAt = &now
	r.records[id] = record
	return LifecycleApplied, nil
}
func (r *sessionRepo) RequestServiceRetry(_ context.Context, ownerID, id, serviceID string, generation int64, now time.Time) (Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok || record.OwnerID != ownerID {
		return Record{}, ErrNotFound
	}
	if !serviceRetryOpen(record) || record.Lifecycle.OwnerGeneration != generation || record.Lifecycle.SchemaVersion != LifecycleSchemaVersion {
		return Record{}, ErrInvalidInput
	}
	lifecycle := record.Lifecycle.Clone()
	for index := range lifecycle.Provision.Spec.ServiceSteps {
		step := &lifecycle.Provision.Spec.ServiceSteps[index]
		if step.ID == serviceID && step.Health == "degraded" {
			step.Health, step.HealthFailures = "recovering", 0
			lifecycle.NextAttemptAt, lifecycle.Retry = &now, RetryState{}
			lifecycle.Revision++
			record.Lifecycle = lifecycle
			record.ViewRevision++
			record.UpdatedAt = now
			r.records[id] = record
			return record, nil
		}
	}
	return Record{}, ErrInvalidInput
}

func (r *sessionRepo) ClaimSessionLifecycle(_ context.Context, id string, revision, generation int64, now time.Time) (Record, LifecycleWriteOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok {
		return Record{}, LifecycleNotFound, nil
	}
	if record.Lifecycle.Revision != revision || record.Lifecycle.OwnerGeneration > generation {
		return Record{}, LifecycleConflict, nil
	}
	record.Lifecycle.Revision++
	record.Lifecycle.OwnerGeneration = generation
	record.UpdatedAt = now
	r.records[id] = record
	return record, LifecycleApplied, nil
}
func (r *sessionRepo) CommitSessionLifecycle(_ context.Context, id string, revision, generation int64, operationID string, patch LifecyclePatch, now time.Time) (Record, LifecycleWriteOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok {
		return Record{}, LifecycleNotFound, nil
	}
	if record.Lifecycle.Revision != revision || record.Lifecycle.OwnerGeneration != generation {
		return Record{}, LifecycleConflict, nil
	}
	if operationID != "" && record.Lifecycle.Provision.OperationID != operationID && (record.Lifecycle.PendingDelete == nil || record.Lifecycle.PendingDelete.OperationID != operationID) && (record.Lifecycle.Delete == nil || record.Lifecycle.Delete.OperationID != operationID) {
		return Record{}, LifecycleConflict, nil
	}
	patch.Lifecycle.Revision = revision + 1
	patch.Lifecycle.OwnerGeneration = generation
	record.Lifecycle = patch.Lifecycle
	if patch.Status != nil {
		record.Status = *patch.Status
	}
	if patch.ContainerID != nil {
		record.ContainerID = *patch.ContainerID
	}
	if patch.Failure != nil {
		record.Failure = *patch.Failure
	}
	if patch.CleanupPending != nil {
		record.CleanupPending = *patch.CleanupPending
	}
	if patch.RuntimeProtocol != nil {
		record.RuntimeProtocol = *patch.RuntimeProtocol
	}
	if patch.RuntimeContract != nil {
		record.RuntimeContract = *patch.RuntimeContract
	}
	if patch.RuntimeIncarnation != nil {
		record.RuntimeIncarnation = *patch.RuntimeIncarnation
	}
	if patch.RuntimeProfile != nil {
		profile := cloneProcessProfile(*patch.RuntimeProfile)
		record.RuntimeProfile = &profile
	}
	if patch.RuntimeReachable != nil {
		record.RuntimeReachable = *patch.RuntimeReachable
	}
	if patch.SandboxImage != nil {
		record.SandboxImage = *patch.SandboxImage
	}
	if patch.Tools != nil {
		record.Tools = append([]Tool(nil), (*patch.Tools)...)
	}
	if patch.FirstWorkReadyAt != nil {
		value := *patch.FirstWorkReadyAt
		record.FirstWorkReadyAt = &value
	}
	if patch.RepositoryPath != nil {
		record.RepositoryPath = *patch.RepositoryPath
	}
	if patch.ReleaseNamespace {
		record.NamespaceSlot = nil
	}
	record.UpdatedAt = now
	r.records[id] = record
	return record, LifecycleApplied, nil
}
func (r *sessionRepo) ListDueSessionIDs(_ context.Context, due time.Time, after LifecycleCursor, limit int) ([]DueSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := make([]DueSession, 0)
	for id, record := range r.records {
		if record.Lifecycle.NextAttemptAt != nil && !record.Lifecycle.NextAttemptAt.After(due) &&
			(after.NextAttemptAt.IsZero() || record.Lifecycle.NextAttemptAt.After(after.NextAttemptAt) || (record.Lifecycle.NextAttemptAt.Equal(after.NextAttemptAt) && id > after.ID)) {
			rows = append(rows, DueSession{ID: id, NextAttemptAt: *record.Lifecycle.NextAttemptAt})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].NextAttemptAt.Equal(rows[j].NextAttemptAt) {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].NextAttemptAt.Before(rows[j].NextAttemptAt)
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}
func (r *sessionRepo) SessionByID(_ context.Context, id string) (Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	return record, nil
}
func (r *sessionRepo) SessionByIdempotencyKey(_ context.Context, key string) (Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[r.byKey[key]]
	if !ok {
		return Record{}, ErrNotFound
	}
	return record, nil
}
func (r *sessionRepo) ListSessions(context.Context, string) ([]Record, error) { return nil, nil }
func (r *sessionRepo) TransitionSession(_ context.Context, id string, from, to State, fields map[string]any, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !CanTransition(from, to) {
		return false, errors.New("invalid session state transition")
	}
	record := r.records[id]
	if record.Status != from {
		return false, nil
	}
	record.Status = to
	record.UpdatedAt = now
	if value, ok := fields["container_id"].(string); ok {
		record.ContainerID = value
	}
	if value, ok := fields["sandbox_image"].(string); ok {
		record.SandboxImage = value
	}
	if value, ok := fields["failure"].(string); ok {
		record.Failure = value
	}
	if value, ok := fields["cleanup_pending"].(bool); ok {
		record.CleanupPending = value
	}
	r.records[id] = record
	return true, nil
}
func (r *sessionRepo) UpdateSession(_ context.Context, id string, state State, fields map[string]any, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tools, ok := fields["tools"].([]Tool); ok && tools == nil {
		return false, errors.New("nil tools would be encoded as MongoDB null")
	}
	record := r.records[id]
	if record.Status != state {
		return false, nil
	}
	if value, ok := fields["container_id"].(string); ok {
		record.ContainerID = value
	}
	if value, ok := fields["sandbox_image"].(string); ok {
		record.SandboxImage = value
	}
	if value, ok := fields["tools"].([]Tool); ok {
		record.Tools = append([]Tool(nil), value...)
	}
	r.records[id] = record
	return true, nil
}
func (r *sessionRepo) SetActiveExecutionsProjection(_ context.Context, id string, value int, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok || record.Status == StateDeleted {
		return false, nil
	}
	record.ActiveExecutions = value
	r.records[id] = record
	return true, nil
}
func (r *sessionRepo) ListRecoverableSessions(context.Context) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]Record, 0, len(r.records))
	for _, record := range r.records {
		if record.Status != StateDeleted {
			result = append(result, record)
		}
	}
	return result, nil
}

type fakeRuntime struct {
	localImageErr    error
	creates          int
	createErr        error
	createSandbox    appRuntime.Sandbox
	deleteErr        error
	deletes          int
	deletedSandboxes []appRuntime.Sandbox
	repository       *sessionRepo
	specs            []appRuntime.SandboxSpec
	runResults       []appRuntime.RunResult
	runIndex         int
	uploadName       string
	uploadContent    []byte
	uploadMode       int64
	uploadSandbox    appRuntime.Sandbox
	pinImages        bool
	managed          []appRuntime.Sandbox
	inspectSandbox   *appRuntime.Sandbox
	inspectErr       error
}

func (r *fakeRuntime) ResolveImage(_ context.Context, image string) (string, error) {
	if !r.pinImages || strings.HasPrefix(image, "sha256:") {
		return image, nil
	}
	return "sha256:" + image, nil
}

type blockingDeleteRuntime struct {
	fakeRuntime
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	deletes int
}

func (r *blockingDeleteRuntime) Delete(context.Context, appRuntime.Sandbox) error {
	r.mu.Lock()
	r.deletes++
	r.mu.Unlock()
	r.once.Do(func() { close(r.entered) })
	<-r.release
	return nil
}

func (r *blockingDeleteRuntime) deleteCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deletes
}

func (r *fakeRuntime) Create(_ context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	r.creates++
	r.specs = append(r.specs, spec)
	if r.repository != nil {
		r.repository.statusAtRuntime = r.repository.records[spec.SessionID].Status
	}
	if r.createErr != nil {
		return r.createSandbox, r.createErr
	}
	return appRuntime.Sandbox{ContainerID: "container-1", SessionID: spec.SessionID, Running: true}, nil
}
func (r *fakeRuntime) EnsureWorkspace(ctx context.Context, spec appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	sandbox, err := r.Create(ctx, spec.SandboxSpec)
	sandbox.Role, sandbox.OperationID, sandbox.SpecFingerprint = appRuntime.RoleWorkspace, spec.OperationID, spec.SpecFingerprint
	sandbox.Running, sandbox.EverStarted = false, false
	outcome := appRuntime.OutcomeConfirmed
	if err != nil {
		outcome = appRuntime.OutcomeUnknown
	}
	return appRuntime.ProvisioningResult{Outcome: outcome, Sandbox: sandbox}, err
}
func (r *fakeRuntime) ObserveWorkspace(ctx context.Context, sandbox appRuntime.Sandbox, _ appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	observed, err := r.Inspect(ctx, sandbox.ContainerID)
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: observed}, err
}
func (*fakeRuntime) EnsureToolInstaller(context.Context, appRuntime.ToolInstallerSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: "installer", Role: "tool-installer", EverStarted: true}}, nil
}
func (*fakeRuntime) ObserveToolInstaller(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	exit := 0
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, ExitCode: &exit}, nil
}
func (*fakeRuntime) RemoveCompletedToolInstaller(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed}, nil
}
func (*fakeRuntime) EnsureInitialWorkspaceStart(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{Running: true, EverStarted: true}}, nil
}
func (r *fakeRuntime) Inspect(_ context.Context, containerID string) (appRuntime.Sandbox, error) {
	if r.inspectErr != nil {
		return appRuntime.Sandbox{}, r.inspectErr
	}
	if r.inspectSandbox != nil {
		return *r.inspectSandbox, nil
	}
	for _, sandbox := range r.managed {
		if sandbox.ContainerID == containerID {
			return sandbox, nil
		}
	}
	if len(r.specs) > 0 && containerID == "container-1" {
		return appRuntime.Sandbox{ContainerID: containerID, SessionID: r.specs[len(r.specs)-1].SessionID, Role: appRuntime.RoleWorkspace, Running: true}, nil
	}
	return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
}
func (r *fakeRuntime) Delete(_ context.Context, sandbox appRuntime.Sandbox) error {
	r.deletes++
	r.deletedSandboxes = append(r.deletedSandboxes, sandbox)
	return r.deleteErr
}
func (r *fakeRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return append([]appRuntime.Sandbox(nil), r.managed...), nil
}
func (r *fakeRuntime) PutFile(_ context.Context, sandbox appRuntime.Sandbox, name string, content []byte, mode int64) error {
	r.uploadSandbox = sandbox
	r.uploadName = name
	r.uploadContent = append([]byte(nil), content...)
	r.uploadMode = mode
	return nil
}
func (r *fakeRuntime) Run(context.Context, appRuntime.RunRequest) (appRuntime.RunResult, error) {
	if r.runIndex < len(r.runResults) {
		result := r.runResults[r.runIndex]
		r.runIndex++
		return result, nil
	}
	return appRuntime.RunResult{ExitCode: 0}, nil
}
func (*fakeRuntime) RunStream(context.Context, appRuntime.RunRequest, io.Writer, io.Writer) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*fakeRuntime) Check(context.Context) error { return nil }
func (*fakeRuntime) OpenAgent(_ context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	incarnation := expected.RuntimeIncarnation
	if incarnation == "" {
		incarnation = "incarnation"
	}
	return &fakeProcessSpecBridge{identity: appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(),
		SessionID: expected.SessionID, Role: expected.Role, Incarnation: incarnation,
		Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: testProcessProfile(),
	}}, nil
}

type fakeProcessSpecBridge struct {
	identity appRuntime.AgentIdentity
	response map[string]any
}

func (b *fakeProcessSpecBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (*fakeProcessSpecBridge) Close() error                         { return nil }
func (b *fakeProcessSpecBridge) Send(ctx context.Context, value any) error {
	m := value.(map[string]any)
	kind, _ := m["type"].(string)
	switch kind {
	case "runtime.close_admission", "runtime.open_admission":
		b.response = map[string]any{"type": kind + ".result", "request_id": m["request_id"], "admission_open": kind == "runtime.open_admission", "admission_revision": m["admission_revision"], "operation_id": m["operation_id"]}
	}
	return nil
}
func (b *fakeProcessSpecBridge) Receive(ctx context.Context, v any) error {
	if b.response == nil {
		return io.EOF
	}
	raw, _ := json.Marshal(b.response)
	return json.Unmarshal(raw, v)
}

func testProcessProfile() *appRuntime.ProcessProfile {
	return &appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}
}

type localGitRuntime struct {
	fakeRuntime
	repoPath string
}

func (r *localGitRuntime) Run(ctx context.Context, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	argv := append([]string(nil), request.Argv...)
	for index, value := range argv {
		if value == "/workspace/repo" {
			argv[index] = r.repoPath
		}
	}
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.Dir = r.repoPath
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := appRuntime.RunResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if exitErr, ok := err.(*exec.ExitError); ok {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return result, err
}

func runGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

type passProvisioner struct{}

func (passProvisioner) Prepare(context.Context, Record) error { return nil }

type failingProvisioner struct{}

func (failingProvisioner) Prepare(context.Context, Record) error { return errors.New("prepare failed") }

type fixedImages string

func (image fixedImages) Resolve(_ []string, selected []Tool) (string, []Tool, error) {
	return string(image), append([]Tool{}, selected...), nil
}

// A real Mongo bounded read can return a wrapped deadline before the parent
// HTTP context expires. The accepted intent must remain an accepted operation.
type deleteWaitFailureRepo struct {
	*sessionRepo
	accepted  atomic.Bool
	waitError error
}

func (r *deleteWaitFailureRepo) RequestSessionDeletion(ctx context.Context, id, operation string, opts DeleteOptions, now time.Time) (LifecycleWriteOutcome, error) {
	outcome, err := r.sessionRepo.RequestSessionDeletion(ctx, id, operation, opts, now)
	if err == nil && outcome == LifecycleApplied {
		r.accepted.Store(true)
	}
	return outcome, err
}
func (r *deleteWaitFailureRepo) SessionByID(ctx context.Context, id string) (Record, error) {
	if r.accepted.Load() {
		return Record{}, r.waitError
	}
	return r.sessionRepo.SessionByID(ctx, id)
}
func TestDeletePreservesAcceptedIntentWhenSynchronousReadExpires(t *testing.T) {
	unavailable := errors.New("Mongo unavailable")
	for _, test := range []struct {
		name        string
		cause, want error
	}{
		{"bounded-read", fmt.Errorf("calculated server-side timeout: %w", context.DeadlineExceeded), ErrOperationPending},
		{"unavailable-negative-control", unavailable, unavailable},
		{"cancelled-negative-control", context.Canceled, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := &sessionRepo{records: map[string]Record{"session": {ID: "session", OwnerID: "owner", ContainerID: "container", Status: StateReady, Lifecycle: completedTestLifecycle("session")}}, byKey: map[string]string{}}
			repo := &deleteWaitFailureRepo{sessionRepo: base, waitError: test.cause}
			// Keep cleanup in flight while checking the accepted intent. A fast
			// controller may otherwise replace it with a valid completed result.
			runtime := &blockingDeleteRuntime{fakeRuntime: fakeRuntime{repository: base}, entered: make(chan struct{}), release: make(chan struct{})}
			service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("image"))
			if err != nil {
				t.Fatal(err)
			}
			service.controller.Start()
			defer service.controller.Close()
			defer close(runtime.release)
			_, err = service.Delete(context.Background(), "owner", "session", true)
			if !errors.Is(err, test.want) {
				t.Fatalf("Delete()=%v want %v", err, test.want)
			}
			stored, err := base.SessionByID(context.Background(), "session")
			if err != nil || stored.Lifecycle.PendingDelete == nil && stored.Lifecycle.Delete == nil {
				t.Fatalf("accepted deletion lost: %+v %v", stored, err)
			}
		})
	}
}

func sessionTestLocalImage() artifact.LocalImage {
	return artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
}
func (r *fakeRuntime) VerifyLocalImage(context.Context, artifact.LocalImage) error {
	return r.localImageErr
}

type unavailableArtifactProfileRepo struct {
	*sessionRepo
	reported int
	target   artifact.LocalImage
	key      string
}

func (r *unavailableArtifactProfileRepo) ReportUnavailable(_ context.Context, key string, image artifact.LocalImage) error {
	r.reported++
	r.target = image
	r.key = key
	return nil
}
func TestCreateMissingLocalImageRequestsVerificationWithoutRebinding(t *testing.T) {
	repository := &unavailableArtifactProfileRepo{sessionRepo: &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}}
	runtime := &fakeRuntime{repository: repository.sessionRepo}
	service, err := NewService(repository, runtime, passProvisioner{}, fixedImages("base-image"))
	if err != nil {
		t.Fatal(err)
	}
	request := CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "frozen-local"}
	accepted, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	frozen := accepted.Environment.LocalImage
	runtime.localImageErr = &appRuntime.ProvisioningFault{Reason: "local_image_missing"}
	retried, err := service.Create(context.Background(), request)
	if err != nil || retried.ID != accepted.ID || retried.Environment.LocalImage != frozen || repository.reported != 0 {
		t.Fatalf("accepted retry rebound: %+v %v", retried, err)
	}
	request.IdempotencyKey = "new-local"
	if _, err := service.Create(context.Background(), request); appRuntime.ProvisioningReason(err) != "local_image_missing" {
		t.Fatalf("new admission=%v", err)
	}
	if repository.reported != 1 || repository.target != frozen || repository.key == "" || len(repository.records) != 1 || runtime.creates != 1 {
		t.Fatalf("intent=%+v creates=%d records=%d", repository, runtime.creates, len(repository.records))
	}
	runtime.localImageErr = nil
	prepared := sessionTestLocalImage()
	prepared.ImageID = "sha256:" + strings.Repeat("b", 64)
	profile, _ := repository.EnvironmentProfile(context.Background(), "owner", environment.DefaultProfileID)
	replacement := *profile.Ready
	replacement.LocalImage = prepared
	replacement.WorkspaceImage = prepared.ImageID
	profile.Desired, profile.Ready = &replacement, &replacement
	repository.profile = &profile
	created, err := service.Create(context.Background(), request)
	if err != nil || created.Environment.LocalImage != prepared {
		t.Fatalf("new prepared admission=%+v %v", created, err)
	}
	old, err := service.Create(context.Background(), CreateRequest{ProfileID: environment.DefaultProfileID, ProfileRevision: 1, OwnerID: "owner", IdempotencyKey: "frozen-local"})
	if err != nil || old.Environment.LocalImage != frozen {
		t.Fatal("new profile preparation rewrote an accepted binding")
	}
}

func (r *fakeRuntime) EnsureDownloadCache(context.Context, string) error { return nil }

func TestPublishedReleaseAdmissionPinsIdempotentCreationAcrossRefreshFailure(t *testing.T) {
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("unused"))
	r := environment.Resolution{Platform: "linux/amd64", BuildContract: environment.LegacyWorkspaceBuildContract, Tools: []environment.Tool{}, Services: []environment.Service{}, WorkspaceImage: sessionTestLocalImage().ImageID, LocalImage: sessionTestLocalImage(), ValidUntil: time.Now().Add(-time.Hour)}
	r.WorkspaceBuildKey, r.EnvironmentFingerprint, _ = r.Identity()
	p := environment.Profile{ID: "published", OwnerID: "owner", Revision: 1, Status: "failed", Ready: &r, Desired: &r, Definition: environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{}}}
	p.PublishedDefinition = p.Definition.PublicationDefinition()
	desired := r
	desired.InstallerIdentity = "replacement"
	desired.WorkspaceImage, desired.LocalImage = "", artifact.LocalImage{}
	desired.WorkspaceBuildKey, desired.EnvironmentFingerprint, _ = desired.Identity()
	p.Desired = &desired
	profiles := &profileRepositoryFixture{profile: p}
	service.SetEnvironmentProfiles(profiles)
	request := CreateRequest{OwnerID: "owner", ProfileID: p.ID, ProfileRevision: 1, ReleaseID: r.ReleaseID(), IdempotencyKey: "published-create"}
	first, err := service.Create(t.Context(), request)
	if err != nil || first.ReleaseID != request.ReleaseID {
		t.Fatalf("create=%+v err=%v", first, err)
	}
	next := desired
	next.LocalImage = r.LocalImage
	next.LocalImage.ImageID = "sha256:" + strings.Repeat("b", 64)
	next.WorkspaceImage = next.LocalImage.ImageID
	profiles.profile.Ready = &next
	again, err := service.Create(t.Context(), request)
	if err != nil || again.ID != first.ID || again.ReleaseID != first.ReleaseID || runtime.creates != 1 {
		t.Fatalf("duplicate or switched release: %+v %v", again, err)
	}
	request.IdempotencyKey = "not-yet-admitted"
	if _, err := service.Create(t.Context(), request); !errors.Is(err, environment.ErrReleaseConflict) {
		t.Fatalf("changed publication accepted: %v", err)
	}
	if runtime.creates != 1 {
		t.Fatal("conflicting release created a Sandbox")
	}
}

type resolutionRepo struct {
	*sessionRepo
	reservation *CreationReservation
	resolveErr  error
	afterLookup func()
}

func (r *resolutionRepo) SessionByIdempotencyKey(ctx context.Context, key string) (Record, error) {
	if r.reservation != nil {
		return Record{}, r.reservation
	}
	record, err := r.sessionRepo.SessionByIdempotencyKey(ctx, key)
	if r.afterLookup != nil {
		r.afterLookup()
	}
	return record, err
}

func (r *resolutionRepo) ResolveSessionCreation(ctx context.Context, owner, key, fp string) (Record, error) {
	if r.resolveErr != nil {
		return Record{}, r.resolveErr
	}
	if record, err := r.sessionRepo.SessionByIdempotencyKey(ctx, key); err == nil {
		return record, nil
	}
	if r.reservation == nil {
		r.reservation = &CreationReservation{OwnerID: owner, RequestFingerprint: fp}
	}
	return Record{}, r.reservation
}

func TestResolveCreationPreservesOriginalSessionWithoutProvisioning(t *testing.T) {
	repo := &resolutionRepo{sessionRepo: &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}}
	setTestReadyProfile(repo.sessionRepo, environment.Tool{ID: "codex", Version: "0.154.0"})
	runtime := &fakeRuntime{repository: repo.sessionRepo}
	service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	input := CreateRequest{OwnerID: "owner", IdempotencyKey: "first", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, RepositoryID: "42", Capabilities: []string{"gitlab", "codex"}}
	original, err := service.Create(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	input.LaunchMode = LaunchInteractive
	input.Capabilities = []string{"codex", "gitlab"}
	input.ProfileID = " " + input.ProfileID + " "
	for _, state := range []State{StateProvisioning, StateReady, StateFailed, StateDeleting, StateDeleted} {
		saved := repo.records[original.ID]
		saved.Status = state
		repo.records[original.ID] = saved
		record, err := service.ResolveCreation(t.Context(), input)
		if err != nil || record.ID != original.ID || record.Status != state || runtime.creates != 1 {
			t.Fatalf("resolution %s: %q, %s, %v", state, record.ID, record.Status, err)
		}
	}
	for _, field := range []string{"owner", "release", "profile", "task", "repository"} {
		other := input
		switch field {
		case "owner":
			other.OwnerID = "other"
		case "release":
			other.ReleaseID = "changed"
		case "profile":
			other.ProfileRevision++
		case "task":
			other.TaskDescription = "changed"
		case "repository":
			other.RepositoryID = "43"
		}
		if rec, err := service.ResolveCreation(t.Context(), other); !errors.Is(err, ErrInvalidInput) || rec.ID != "" {
			t.Fatalf("%s exposed %q: %v", field, rec.ID, err)
		}
	}
}

func TestResolveCreationWinsBeforeStaleReleaseRefusal(t *testing.T) {
	repo := &resolutionRepo{sessionRepo: &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}}
	setTestReadyProfile(repo.sessionRepo)
	service, err := NewService(repo, &fakeRuntime{repository: repo.sessionRepo}, passProvisioner{}, fixedImages("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	request := CreateRequest{OwnerID: "owner", IdempotencyKey: "late", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, ReleaseID: "old"}
	repo.afterLookup = func() {
		if r, err := service.ResolveCreation(t.Context(), request); r.ID != "" || !errors.Is(err, ErrCreationNotAdmitted) {
			t.Fatal(r.ID, err)
		}
	}
	if r, err := service.Create(t.Context(), request); r.ID != "" || !errors.Is(err, environment.ErrReleaseConflict) {
		t.Fatal(r.ID, err)
	}
	if r, err := service.Create(t.Context(), request); r.ID != "" || !errors.Is(err, ErrCreationNotAdmitted) || len(repo.records) != 0 {
		t.Fatal("late create", r.ID, err)
	}
	for _, err := range []error{ErrNotFound, context.DeadlineExceeded} {
		repo.resolveErr = err
		if r, e := service.Create(t.Context(), request); r.ID != "" || e == nil || errors.Is(e, ErrNotFound) || errors.Is(e, ErrCreationNotAdmitted) || errors.Is(e, environment.ErrReleaseConflict) {
			t.Fatal("uncertain barrier allowed replay", r.ID, e)
		}
	}
}

type checkedDeleteStore struct {
	*sessionRepo
	activity    DeletionActivity
	activityErr error
	WorkspaceActivity
	err             error
	paused, resumed string
}

func (r *checkedDeleteStore) LatestWorkspaceActivity(context.Context, string, string) (WorkspaceActivity, error) {
	return r.WorkspaceActivity, r.err
}

func (r *checkedDeleteStore) DeletionActivity(context.Context, string, string) (DeletionActivity, error) {
	return r.activity, r.activityErr
}

func (r *checkedDeleteStore) PauseForDeletion(_ context.Context, _, _, op string) error {
	r.paused = op
	return nil
}

func (r *checkedDeleteStore) RestoreDeletion(_, op string)     { r.paused = op }
func (r *checkedDeleteStore) ConfirmDeletion(_, op string)     { r.paused = op }
func (r *checkedDeleteStore) ResumeAfterDeletion(_, op string) { r.resumed = op }

func TestCheckedDeletionConfirmsTheFullReportAndActivity(t *testing.T) {
	const notes = "/workspace/repo/notes/\x00"
	for _, tc := range []struct {
		name   string
		open   WorkspaceActivity
		change func(*checkedDeleteStore)
		files  string
		reason string
	}{
		{"same work", WorkspaceActivity{}, nil, notes, ""},
		{"clean after activity", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.activity.MessageSeq++ }, "", ""},
		{"new file", WorkspaceActivity{}, nil, notes + "/workspace/repo/added\x00", "workspace_not_clean"},
		{"message", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.activity.MessageSeq++ }, notes, "workspace_not_clean"},
		{"agent turn", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.activity.LastTurns[0] = "next" }, notes, "workspace_not_clean"},
		{"peer turn", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.activity.LastTurns[1] = "next" }, notes, "workspace_not_clean"},
		{"another conversation", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.activity.ConversationID = "another" }, notes, "workspace_not_clean"},
		{"completed command", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.Execution = "new" }, notes, "workspace_not_clean"},
		{"closed terminal", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.Terminal = "new" }, notes, "workspace_not_clean"},
		{"command monitor behind", WorkspaceActivity{OpenExecutions: []string{"old"}}, nil, notes, "sandbox_busy"},
		{"terminal monitor behind", WorkspaceActivity{OpenTerminals: []string{"old"}}, nil, notes, "sandbox_busy"},
		{"existing command finished", WorkspaceActivity{OpenExecutions: []string{"old"}}, func(r *checkedDeleteStore) { r.OpenExecutions = nil }, notes, "workspace_not_clean"},
		{"existing terminal ended", WorkspaceActivity{OpenTerminals: []string{"old"}}, func(r *checkedDeleteStore) { r.OpenTerminals = nil }, notes, "workspace_not_clean"},
		{"activity unavailable", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.err = errors.New("store offline") }, notes, "inspection_failed"},
		{"agent started", WorkspaceActivity{}, func(r *checkedDeleteStore) { r.activity.AgentWorking = true }, notes, "sandbox_busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := Record{ID: "s", OwnerID: "owner", ContainerID: "container", Status: StateReady, Lifecycle: completedTestLifecycle("s")}
			repo := &checkedDeleteStore{
				sessionRepo: &sessionRepo{records: map[string]Record{"s": record}},
				activity:    DeletionActivity{ConversationID: "chat"}, WorkspaceActivity: tc.open,
			}
			repo.Execution, repo.Terminal = "old", "old"
			rt := &fakeRuntime{runResults: []appRuntime.RunResult{{Stdout: []byte(notes)}, {Stdout: []byte(tc.files)}}}
			service, err := NewService(repo, rt, passProvisioner{}, fixedImages("image"))
			if err != nil {
				t.Fatal(err)
			}
			service.SetDeletionGuard(repo)
			report, confirmation, err := service.CheckedCloseReport(t.Context(), "owner", "s")
			if err != nil || report.Clean || confirmation.CheckID == "" {
				t.Fatalf("check = %+v, %+v, %v", report, confirmation, err)
			}
			if tc.change != nil {
				tc.change(repo)
			}
			report, op, err := service.DeleteOperation(t.Context(), "owner", "s", DeleteOptions{CheckID: confirmation.CheckID})
			result := repo.records["s"].Lifecycle.LastDeleteResult
			if op == "" || repo.paused != op || repo.resumed != op || result == nil || result.OperationID != op {
				t.Fatalf("operation = %q, paused %q, resumed %q, result %+v, err %v", op, repo.paused, repo.resumed, result, err)
			}
			if tc.reason == "" {
				if err != nil || rt.deletes != 1 || result.Outcome != "deleted" {
					t.Fatalf("deletes = %d, result = %+v, err %v", rt.deletes, result, err)
				}
			} else if !errors.Is(err, ErrUnsafeClose) || rt.deletes != 0 || result.Reason != tc.reason || report.ReasonCode != tc.reason || repo.records["s"].Status != StateReady {
				t.Fatalf("deletes = %d, result = %+v, report = %+v, err %v", rt.deletes, result, report, err)
			}
		})
	}
}

func TestCheckedDeletionRetryOnlyJoinsExistingOperation(t *testing.T) {
	// The controller has already finished reopening in the store, but the
	// retry read its session just before that transition.
	ready := Record{ID: "s", Status: StateReady, Lifecycle: completedTestLifecycle("s")}
	ready.Lifecycle.LastDeleteResult = &DeleteResult{OperationID: "prior", Outcome: "rejected"}
	repo := &sessionRepo{records: map[string]Record{"s": ready}}
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []Lifecycle{
		{Delete: &DeleteLifecycle{OperationID: "prior", CheckID: "check", Step: StepReopenAdmission}},
		{PendingDelete: &DeleteIntent{OperationID: "prior", CheckID: "check"}},
	} {
		op, err := service.requestDeletion(t.Context(), Record{ID: "s", Lifecycle: l}, DeleteOptions{CheckID: "check"})
		if err != nil || op != "prior" || repo.records["s"].Lifecycle.PendingDelete != nil {
			t.Fatalf("retry = %q, %v, pending = %+v", op, err, repo.records["s"].Lifecycle.PendingDelete)
		}
	}
}

func TestCheckedDeletionStampUsesUntruncatedSortedLists(t *testing.T) {
	stamp := deletionStamp{}
	report := CloseReport{ModifiedFiles: []string{"b", "a"}, UntrackedFiles: []string{"notes/"}, IgnoredFiles: []string{strings.Repeat("x", closeReportLimit), "old"}, LocalCommits: []string{"commit"}, Stashes: []string{"stash"}}
	id := stamp.checkID("s", report)
	if report.ModifiedFiles[0] != "b" {
		t.Fatal("hashing reordered the report")
	}
	report.ModifiedFiles = []string{"a", "b"}
	if id != stamp.checkID("s", report) || id == stamp.checkID("other", report) {
		t.Fatal("order or session binding")
	}
	for _, list := range [][]string{report.ModifiedFiles, report.UntrackedFiles, report.IgnoredFiles, report.LocalCommits, report.Stashes} {
		list[len(list)-1] += "x"
		if id == stamp.checkID("s", report) {
			t.Fatal("confirmation ignored changed work")
		}
		list[len(list)-1] = strings.TrimSuffix(list[len(list)-1], "x")
	}
}

func pendingDeletionInspection(t *testing.T) (*Controller, *checkedDeleteStore, *fakeRuntime) {
	t.Helper()
	record := Record{ID: "s", OwnerID: "owner", ContainerID: "container", Status: StateCheckingClose, Lifecycle: completedTestLifecycle("s")}
	record.Lifecycle.Delete = &DeleteLifecycle{OperationID: "op", Step: StepInspectClose, CheckID: "check"}
	// A previous step may already have exhausted this many retries.
	record.Lifecycle.Retry = RetryState{Step: StepCloseAdmission, Attempts: maxDeletionActivityRetries}
	repo := &checkedDeleteStore{
		sessionRepo: &sessionRepo{records: map[string]Record{"s": record}},
		activityErr: context.DeadlineExceeded,
	}
	rt := &fakeRuntime{}
	service, err := NewService(repo, rt, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	service.SetDeletionGuard(repo)
	c, err := service.lifecycleController()
	if err != nil {
		t.Fatal(err)
	}
	return c, repo, rt
}

func TestCheckedDeletionRetriesInspectionUntilConversationRecovery(t *testing.T) {
	c, repo, rt := pendingDeletionInspection(t)
	first, err := c.DriveAccepted(t.Context(), "s")
	l := first.Lifecycle
	if err != nil || l.Delete == nil || l.Delete.Step != StepInspectClose || l.Retry.Attempts != 1 || l.NextAttemptAt == nil || l.LastDeleteResult != nil || repo.paused != "op" || repo.resumed != "" || rt.deletes != 0 {
		t.Fatalf("first inspection = %+v, pause = %q, resume = %q, deletes = %d, err = %v", l, repo.paused, repo.resumed, rt.deletes, err)
	}
	repo.activityErr = nil
	c.now = func() time.Time { return l.NextAttemptAt.Add(time.Second) }
	last, err := c.DriveAccepted(t.Context(), "s")
	if err != nil || last.Status != StateDeleted || repo.resumed != "op" || rt.deletes != 1 {
		t.Fatalf("after recovery = %+v, resume = %q, deletes = %d, err = %v", last, repo.resumed, rt.deletes, err)
	}
}

func TestCheckedDeletionReopensAfterConversationRecoveryTimeouts(t *testing.T) {
	c, repo, rt := pendingDeletionInspection(t)
	for attempt := 1; attempt <= maxDeletionActivityRetries; attempt++ {
		record, err := c.DriveAccepted(t.Context(), "s")
		l := record.Lifecycle
		if err != nil || l.Delete == nil || l.Delete.Step != StepInspectClose || l.Retry.Step != StepInspectClose ||
			l.Retry.Attempts != attempt || l.NextAttemptAt == nil || l.LastDeleteResult != nil || repo.resumed != "" {
			t.Fatalf("retry %d = %+v, resume = %q, err = %v", attempt, l, repo.resumed, err)
		}
		c.now = func() time.Time { return l.NextAttemptAt.Add(time.Second) }
	}
	last, err := c.DriveAccepted(t.Context(), "s")
	result := last.Lifecycle.LastDeleteResult
	if err != nil || last.Status != StateReady || last.Lifecycle.Delete != nil || result == nil || result.Outcome != "rejected" ||
		result.Reason != "inspection_failed" || repo.resumed != "op" || rt.deletes != 0 {
		t.Fatalf("after retries = %+v, resume = %q, deletes = %d, err = %v", last, repo.resumed, rt.deletes, err)
	}
}
