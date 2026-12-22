package integrations

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func timePointer(value time.Time) *time.Time { return &value }

func TestGitLabConnectAndCodexDeviceLogin(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &fakeRuntime{}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetCodexLoginBoundary(testCodexLoginEnvironmentBoundary{}); err != nil {
		t.Fatal(err)
	}
	if err := service.ConnectGitLab(context.Background(), "owner", "glpat-token"); err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		flow, err = service.LoginFlow("owner", flow.ID)
		if err != nil {
			t.Fatal(err)
		}
		if flow.Status == "connected" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Codex login did not complete: %+v", flow)
		}
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(flow.Output, "https://example.test/device") || strings.Contains(flow.Output, "access_token") {
		t.Fatalf("unsafe login output %q", flow.Output)
	}
	for runtime.deleted.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || !status.GitLab || status.Codex.State != "connected" || runtime.deleted.Load() != 0 || runtime.statusChecks.Load() != 1 {
		t.Fatalf("status=%+v deleted=%d status_checks=%d err=%v", status, runtime.deleted.Load(), runtime.statusChecks.Load(), err)
	}
	createdSpec := runtime.lastCreateSpec()
	if createdSpec.Image != "sha256:"+strings.Repeat("a", 64) || createdSpec.Role != appRuntime.RoleLogin || !createdSpec.AgentRuntime || len(createdSpec.ToolBundles) != 0 {
		t.Fatalf("Codex login sandbox spec=%+v", createdSpec)
	}
	if !slices.Contains(createdSpec.AgentEnvironment, "PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY=127.0.0.1,localhost") || slices.Contains(createdSpec.AgentEnvironment, "PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=untrusted") {
		t.Fatalf("Codex login agent environment=%q", createdSpec.AgentEnvironment)
	}
}

type testCodexLoginEnvironmentBoundary struct{ managedCodexLoginBoundary }

func (testCodexLoginEnvironmentBoundary) CodexLoginAgentEnvironment() []string {
	return []string{
		"PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY=127.0.0.1,localhost",
		"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=untrusted",
	}
}

func TestCodexLoginRejectsRuntimeWithoutPreparedAuthOwnerContext(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &fakeRuntime{withoutAuthBootstrap: true}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
	if flow.Status != "failed" || flow.Stage != "preparing_runtime" || flow.Reason != "runtime_upgrade_required" || !strings.Contains(flow.Error, "newer runtime image") {
		t.Fatalf("flow=%+v", flow)
	}
	if got := runtime.deleted.Load(); got != 1 {
		t.Fatalf("runtime deletes=%d, want only the mounted login owner cleaned up", got)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("connection after failed bootstrap=%v", err)
	}
}

func TestCodexLaunchReadinessFailsClosedByConnectionState(t *testing.T) {
	for _, test := range []struct{ state, reason, code string }{
		{state: "checking", reason: "awaiting_verification", code: "codex_connection_unavailable"},
		{state: "unavailable", reason: "network", code: "codex_connection_unavailable"},
		{state: "reconnect_required", reason: "migration_required", code: "codex_connection_required"},
	} {
		t.Run(test.state+"/"+test.reason, func(t *testing.T) {
			repository := &credentialRepository{records: map[string]credentials.Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			credentialService, _ := credentials.NewService(repository, vault)
			metadata, _ := json.Marshal(codexConnectionMetadata{SchemaVersion: 1, Revision: 1, Phase: connectionActive, Step: stepVerifyAndAccept, Generation: "generation-1", SessionID: "login-1", ContainerID: "container-1", Acceptance: codexAcceptanceAccepted, Health: &codexConnectionHealth{Status: CodexConnectionStatus{State: test.state, Reason: test.reason}}})
			_, _ = credentialService.Put(context.Background(), "owner", "codex", "connection", metadata)
			runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"status": map[string]any{"state": test.state, "reason": test.reason, "generation": "generation-1"}}}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			err = service.CheckCodexLaunch(context.Background(), "owner")
			var readiness *appRuntime.AgentLaunchError
			if !errors.As(err, &readiness) || readiness.Code != test.code || readiness.Reason != test.reason {
				t.Fatalf("readiness=%v", err)
			}
		})
	}
}

func TestCodexStatusRequiresFreshOwnerVerification(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	now := time.Now().UTC()
	metadataValue := codexConnectionMetadata{SchemaVersion: 1, Revision: 1, Phase: connectionActive, Step: stepVerifyAndAccept, Generation: "generation-1", SessionID: "login-1", ContainerID: "container-1", Acceptance: codexAcceptanceAccepted, Health: &codexConnectionHealth{Status: CodexConnectionStatus{State: "connected", Generation: "generation-1", CredentialRevision: 7, FreshUntil: timePointer(now.Add(time.Minute)), AccessExpiresAt: timePointer(now.Add(time.Hour))}}}
	metadata, _ := json.Marshal(metadataValue)
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire("generation-1", now.Add(time.Minute), now.Add(time.Hour))}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "connected" || status.Codex.CredentialRevision != 7 {
		t.Fatalf("fresh status=%+v err=%v", status, err)
	}
	metadataValue.Health.Status.FreshUntil = timePointer(now.Add(-time.Second))
	metadata, _ = json.Marshal(metadataValue)
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	status, err = service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "unavailable" || status.Codex.Reason != "verification_stale" {
		t.Fatalf("stale status=%+v err=%v", status, err)
	}
}

func TestCodexStatusDoesNotRecoverUnreadyOwner(t *testing.T) {
	tests := []struct {
		name     string
		metadata codexConnectionMetadata
		runtime  appRuntime.SandboxRuntime
	}{
		{
			name:     "orphaned reservation after backend restart",
			metadata: codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1"},
			runtime:  &inventoryRuntime{fakeRuntime: &fakeRuntime{}},
		},
		{
			name:     "stopped owner",
			metadata: codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1", ContainerID: "container-1"},
			runtime:  &stoppedOwnerRuntime{agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := &credentialRepository{records: map[string]credentials.Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			credentialService, _ := credentials.NewService(repository, vault)
			encoded, _ := json.Marshal(test.metadata)
			if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded); err != nil {
				t.Fatal(err)
			}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), test.runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(context.Background(), "owner")
			wantState := "checking"
			if test.metadata.ContainerID == "" {
				wantState = "reconnect_required"
			}
			if err != nil || status.Codex.State != wantState {
				t.Fatalf("status=%+v err=%v", status.Codex, err)
			}
			flow, err := service.CurrentLoginFlow("owner")
			if err != nil || flow.ID != test.metadata.Generation {
				t.Fatalf("durable login read model = %+v, %v", flow, err)
			}
		})
	}
}

func TestCurrentLoginFlowDistinguishesAbsentFromUnavailable(t *testing.T) {
	tests := []struct {
		name     string
		getErr   error
		notFound bool
	}{
		{name: "connection absent", notFound: true},
		{name: "repository unavailable", getErr: errors.New("temporary repository failure")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := &credentialRepository{
				records: map[string]credentials.Record{},
				getErr:  test.getErr,
			}
			vault, err := cryptoutil.NewAEAD(make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			credentialService, err := credentials.NewService(repository, vault)
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.CurrentLoginFlow("owner")
			if errors.Is(err, ErrLoginFlowNotFound) != test.notFound {
				t.Fatalf("CurrentLoginFlow error = %v, want not-found=%t", err, test.notFound)
			}
			if err == nil {
				t.Fatal("CurrentLoginFlow unexpectedly succeeded")
			}
		})
	}
}

func TestCodexStatusDoesNotCallTransientInventoryFailureResumable(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1"})
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &inventoryRuntime{fakeRuntime: &fakeRuntime{}, err: errors.New("temporary Docker failure")}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "reconnect_required" {
		t.Fatalf("status=%+v err=%v", status.Codex, err)
	}
}

func TestLateCodexStatusCannotRestoreDisconnectedGeneration(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "old-generation", SessionID: "login-old", ContainerID: "container-old"})
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire("old-generation", now.Add(time.Minute), now.Add(time.Hour))}
	runtime.onReceive = func() { _ = credentialService.Delete(context.Background(), "owner", "codex:connection") }
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "checking" || runtime.lastRequestType != "" {
		t.Fatalf("read path contacted runtime or changed durable status: %+v request=%q err=%v", status, runtime.lastRequestType, err)
	}
}

func TestCodexDisconnectRevokesProjectionBeforeDeletingOwner(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1", ContainerID: "container-1"})
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"revoked": true}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Disconnect(context.Background(), "owner", "codex"); err != nil {
		t.Fatal(err)
	}
	if runtime.lastRequestType != "codex.auth.revoke" || runtime.deleted.Load() != 1 {
		t.Fatalf("request=%q deleted=%d", runtime.lastRequestType, runtime.deleted.Load())
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("connection metadata remains after revoke: %v", err)
	}
}

type missingOwnerRuntime struct{ *agentStatusRuntime }

func (r *missingOwnerRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, appRuntime.ErrSandboxContainerMissing
}

type stoppedOwnerRuntime struct{ *agentStatusRuntime }

func (r *stoppedOwnerRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, appRuntime.ErrSandboxContainerStopped
}

type inventoryRuntime struct {
	*fakeRuntime
	inventory []appRuntime.Sandbox
	err       error
}

func (r *inventoryRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return append([]appRuntime.Sandbox(nil), r.inventory...), r.err
}

type inFlightCodexOwnerCreateRuntime struct {
	*agentStatusRuntime
	mu       sync.Mutex
	entered  chan struct{}
	release  chan struct{}
	resource appRuntime.Sandbox
}

type failedCodexOwnerCreateCleanupRuntime struct {
	*inFlightCodexOwnerCreateRuntime
	failDelete atomic.Bool
}

type successfulInFlightCodexOwnerCreateRuntime struct {
	*inFlightCodexOwnerCreateRuntime
}

type visibleStoppedCodexOwnerCreateRuntime struct {
	*fakeRuntime
	mu       sync.Mutex
	entered  chan struct{}
	release  chan struct{}
	resource appRuntime.Sandbox
	started  bool
}

func (r *visibleStoppedCodexOwnerCreateRuntime) Create(_ context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	r.specMu.Lock()
	r.createdSpec = spec
	r.specMu.Unlock()
	r.mu.Lock()
	r.resource = appRuntime.Sandbox{ContainerID: "visible-stopped-owner", SessionID: spec.SessionID, Role: appRuntime.RoleLogin}
	r.mu.Unlock()
	close(r.entered)
	<-r.release
	r.mu.Lock()
	r.started = true
	resource := r.resource
	r.mu.Unlock()
	return resource, nil
}

func (r *visibleStoppedCodexOwnerCreateRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	sandbox, err := r.Create(ctx, spec.SandboxSpec)
	sandbox.OperationID, sandbox.SpecFingerprint, sandbox.ImageID = spec.OperationID, spec.SpecFingerprint, spec.Image
	r.mu.Lock()
	r.resource = sandbox
	r.mu.Unlock()
	outcome := appRuntime.OutcomeConfirmed
	if err != nil {
		outcome = appRuntime.OutcomeUnknown
	}
	return appRuntime.ProvisioningResult{Outcome: outcome, Sandbox: sandbox}, err
}

func (r *visibleStoppedCodexOwnerCreateRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resource.ContainerID == "" {
		return nil, nil
	}
	return []appRuntime.Sandbox{r.resource}, nil
}

func (r *visibleStoppedCodexOwnerCreateRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.mu.Lock()
	started := r.started
	r.mu.Unlock()
	if !started {
		return nil, appRuntime.ErrSandboxContainerStopped
	}
	return r.fakeRuntime.OpenAgent(ctx, sandbox)
}

func (r *visibleStoppedCodexOwnerCreateRuntime) Delete(ctx context.Context, sandbox appRuntime.Sandbox) error {
	r.mu.Lock()
	if r.resource.ContainerID == sandbox.ContainerID {
		r.resource = appRuntime.Sandbox{}
	}
	r.mu.Unlock()
	return r.fakeRuntime.Delete(ctx, sandbox)
}

func (r *successfulInFlightCodexOwnerCreateRuntime) Create(_ context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	close(r.entered)
	<-r.release
	r.mu.Lock()
	r.resource = appRuntime.Sandbox{ContainerID: "created-auth-owner", SessionID: spec.SessionID, Role: appRuntime.RoleLogin}
	resource := r.resource
	r.mu.Unlock()
	return resource, nil
}

func (r *failedCodexOwnerCreateCleanupRuntime) Create(ctx context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	_, err := r.inFlightCodexOwnerCreateRuntime.Create(ctx, spec)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resource, err
}

func (r *failedCodexOwnerCreateCleanupRuntime) Delete(ctx context.Context, sandbox appRuntime.Sandbox) error {
	if r.failDelete.Load() {
		return errors.New("synthetic Docker unavailable during cleanup")
	}
	return r.inFlightCodexOwnerCreateRuntime.Delete(ctx, sandbox)
}

func (r *inFlightCodexOwnerCreateRuntime) Create(ctx context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	close(r.entered)
	<-r.release
	r.mu.Lock()
	r.resource = appRuntime.Sandbox{ContainerID: "late-created-auth-owner", SessionID: spec.SessionID, Role: appRuntime.RoleLogin}
	r.mu.Unlock()
	return appRuntime.Sandbox{}, ctx.Err()
}

func (r *inFlightCodexOwnerCreateRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	sandbox, err := r.Create(ctx, spec.SandboxSpec)
	sandbox.OperationID, sandbox.SpecFingerprint, sandbox.ImageID = spec.OperationID, spec.SpecFingerprint, spec.Image
	r.mu.Lock()
	r.resource.OperationID, r.resource.SpecFingerprint, r.resource.ImageID = spec.OperationID, spec.SpecFingerprint, spec.Image
	r.mu.Unlock()
	outcome := appRuntime.OutcomeConfirmed
	if err != nil {
		outcome = appRuntime.OutcomeUnknown
	}
	return appRuntime.ProvisioningResult{Outcome: outcome, Sandbox: sandbox}, err
}

func (r *successfulInFlightCodexOwnerCreateRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	sandbox, err := r.Create(ctx, spec.SandboxSpec)
	sandbox.OperationID, sandbox.SpecFingerprint, sandbox.ImageID = spec.OperationID, spec.SpecFingerprint, spec.Image
	r.mu.Lock()
	r.resource = sandbox
	r.mu.Unlock()
	outcome := appRuntime.OutcomeConfirmed
	if err != nil {
		outcome = appRuntime.OutcomeUnknown
	}
	return appRuntime.ProvisioningResult{Outcome: outcome, Sandbox: sandbox}, err
}

func (r *failedCodexOwnerCreateCleanupRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	sandbox, err := r.Create(ctx, spec.SandboxSpec)
	sandbox.OperationID, sandbox.SpecFingerprint, sandbox.ImageID = spec.OperationID, spec.SpecFingerprint, spec.Image
	r.mu.Lock()
	r.resource = sandbox
	r.mu.Unlock()
	outcome := appRuntime.OutcomeConfirmed
	if err != nil {
		outcome = appRuntime.OutcomeUnknown
	}
	return appRuntime.ProvisioningResult{Outcome: outcome, Sandbox: sandbox}, err
}

func (r *inFlightCodexOwnerCreateRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resource.ContainerID == "" {
		return nil, nil
	}
	return []appRuntime.Sandbox{r.resource}, nil
}

func (r *inFlightCodexOwnerCreateRuntime) Delete(_ context.Context, sandbox appRuntime.Sandbox) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resource.ContainerID == sandbox.ContainerID && r.resource.SessionID == sandbox.SessionID && sandbox.Role == appRuntime.RoleLogin {
		r.resource = appRuntime.Sandbox{}
	}
	return nil
}

func TestStatusKeepsDisconnectIntentWhileCodexOwnerCreateIsInFlight(t *testing.T) {
	for _, pollStatus := range []bool{false, true} {
		name := "without_status_poll"
		if pollStatus {
			name = "with_status_poll"
		}
		t.Run(name, func(t *testing.T) {
			repository := &credentialRepository{records: map[string]credentials.Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			credentialService, _ := credentials.NewService(repository, vault)
			runtime := &inFlightCodexOwnerCreateRuntime{
				agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"revoked": true}},
				entered:            make(chan struct{}), release: make(chan struct{}),
			}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			// Match production: late Create cleanup is owned by the persistent
			// coordinator, even when no browser polls Status.
			service.StartCoordinator()
			released := false
			t.Cleanup(func() {
				if !released {
					close(runtime.release)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = service.Shutdown(ctx)
			})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			flow, err := service.StartCodexLogin("owner", 1)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-runtime.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if pollStatus {
				status, err := service.Status(ctx, "owner")
				if err != nil || status.Codex.State != "checking" || status.Codex.Reason != "owner_starting" {
					t.Fatalf("status while owner Create is active = %+v, err=%v", status.Codex, err)
				}
			}
			if err := service.Disconnect(ctx, "owner", "codex"); err != nil {
				t.Fatal(err)
			}
			if pollStatus {
				status, err := service.Status(ctx, "owner")
				if err != nil || status.Codex.State != "unavailable" || status.Codex.Reason != "disconnecting" {
					t.Fatalf("status while Create is in flight = %+v, err=%v", status.Codex, err)
				}
				if _, err := credentialService.Get(ctx, "owner", "codex", "connection"); err != nil {
					t.Fatalf("Status removed the durable close intent: %v", err)
				}
			}

			close(runtime.release)
			released = true
			for {
				current, err := service.LoginFlow("owner", flow.ID)
				if err != nil {
					t.Fatal(err)
				}
				if current.Status == "canceled" || current.Status == "failed" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
			status, err := service.Status(ctx, "owner")
			if err != nil || status.Codex.State != "not_connected" {
				t.Fatalf("final status = %+v, err=%v", status.Codex, err)
			}
			inventory, err := runtime.ListManaged(ctx)
			if err != nil || len(inventory) != 0 {
				t.Fatalf("late Docker commit was not cleaned: inventory=%+v err=%v", inventory, err)
			}
		})
	}
}

func TestStatusCannotRejectVisibleStoppedCodexOwnerDuringCreate(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &visibleStoppedCodexOwnerCreateRuntime{
		fakeRuntime: &fakeRuntime{},
		entered:     make(chan struct{}), release: make(chan struct{}),
	}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			close(runtime.release)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = service.Shutdown(ctx)
	})
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.entered:
	case <-time.After(time.Second):
		t.Fatal("login did not expose the stopped Docker resource")
	}

	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "checking" || runtime.deleted.Load() != 0 {
		t.Fatalf("read path changed owner lifecycle: status=%+v deletes=%d err=%v", status.Codex, runtime.deleted.Load(), err)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
		t.Fatalf("read path removed durable connection: %v", err)
	}

	close(runtime.release)
	released = true
	terminal := waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
	if terminal.Status != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("same owner did not finish after read: flow=%+v deletes=%d", terminal, runtime.deleted.Load())
	}
}

func TestCancelLoginRetainsCleanupForAmbiguousCreate(t *testing.T) {
	for range 10 {
		repository := &credentialRepository{records: map[string]credentials.Record{}}
		vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
		credentialService, _ := credentials.NewService(repository, vault)
		runtime := &inFlightCodexOwnerCreateRuntime{
			agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"revoked": true}},
			entered:            make(chan struct{}), release: make(chan struct{}),
		}
		service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		// Production starts the periodic coordinator after configuring boundaries.
		// Cancellation must recover a late, ambiguous Create without reader-driven
		// cleanup or relying on a one-shot wake racing the executor's handoff.
		service.StartCoordinator()
		// The cancellation proof is deliberately exercised while the owner create
		// is in flight. Give the coordinator enough wall-clock budget when the
		// full shuffled suite is competing for a small CI runner; the assertions
		// below, rather than scheduler latency, define the contract.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		flow, err := service.StartCodexLogin("owner", 1)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		select {
		case <-runtime.entered:
		case <-ctx.Done():
			cancel()
			t.Fatal(ctx.Err())
		}
		if err := service.CancelLogin("owner", flow.ID); err != nil {
			cancel()
			t.Fatal(err)
		}
		close(runtime.release)
		waitForLoginFlowTerminal(t, ctx, service, flow.ID)
		for range 2 {
			if _, err := service.Status(ctx, "owner"); err != nil {
				cancel()
				t.Fatal(err)
			}
		}
		inventory, err := runtime.ListManaged(ctx)
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
		_ = service.Shutdown(shutdownCtx)
		shutdownCancel()
		if err != nil || len(inventory) != 0 {
			t.Fatalf("canceled login leaked committed owner: inventory=%+v err=%v", inventory, err)
		}
	}
}

func TestCancelLoginSerializesSuccessfulCreateIdentity(t *testing.T) {
	for range 50 {
		repository := &credentialRepository{records: map[string]credentials.Record{}}
		vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
		credentialService, _ := credentials.NewService(repository, vault)
		baseRuntime := &inFlightCodexOwnerCreateRuntime{
			agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"revoked": true}},
			entered:            make(chan struct{}), release: make(chan struct{}),
		}
		runtime := &successfulInFlightCodexOwnerCreateRuntime{inFlightCodexOwnerCreateRuntime: baseRuntime}
		service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		flow, err := service.StartCodexLogin("owner", 1)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		select {
		case <-runtime.entered:
		case <-ctx.Done():
			cancel()
			t.Fatal(ctx.Err())
		}

		start := make(chan struct{})
		cancelDone := make(chan error, 1)
		go func() {
			<-start
			cancelDone <- service.CancelLogin("owner", flow.ID)
		}()
		go func() {
			<-start
			close(runtime.release)
		}()
		close(start)
		if err := <-cancelDone; err != nil {
			cancel()
			t.Fatal(err)
		}
		waitForLoginFlowTerminal(t, ctx, service, flow.ID)
		status, statusErr := service.Status(ctx, "owner")
		inventory, inventoryErr := runtime.ListManaged(ctx)
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
		_ = service.Shutdown(shutdownCtx)
		shutdownCancel()
		if statusErr != nil || status.Codex.State != "not_connected" {
			t.Fatalf("canceled successful Create left status %+v: %v", status.Codex, statusErr)
		}
		if inventoryErr != nil || len(inventory) != 0 {
			t.Fatalf("canceled successful Create leaked owner: inventory=%+v err=%v", inventory, inventoryErr)
		}
	}
}

func TestCancelLoginKeepsDurableIdentityWhenCreateCleanupFails(t *testing.T) {
	for range 10 {
		repository := &credentialRepository{records: map[string]credentials.Record{}}
		vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
		credentialService, _ := credentials.NewService(repository, vault)
		runtime := &failedCodexOwnerCreateCleanupRuntime{inFlightCodexOwnerCreateRuntime: &inFlightCodexOwnerCreateRuntime{
			agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"revoked": true}},
			entered:            make(chan struct{}), release: make(chan struct{}),
		}}
		runtime.failDelete.Store(true)
		service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		// Match production: late Create cleanup belongs to the persistent
		// coordinator, including retries after a failed deletion.
		service.StartCoordinator()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		flow, err := service.StartCodexLogin("owner", 1)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		select {
		case <-runtime.entered:
		case <-ctx.Done():
			cancel()
			t.Fatal(ctx.Err())
		}
		if err := service.CancelLogin("owner", flow.ID); err != nil {
			cancel()
			t.Fatal(err)
		}
		close(runtime.release)
		var recordErr error
		for {
			var raw []byte
			raw, recordErr = credentialService.Get(ctx, "owner", "codex", "connection")
			var metadata codexConnectionMetadata
			if recordErr == nil && json.Unmarshal(raw, &metadata) == nil && normalizeCodexConnection(metadata).Phase == connectionClosing && metadata.ContainerID != "" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("cleanup identity was not persisted: %v", ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
		current, flowErr := service.LoginFlow("owner", flow.ID)
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
		_ = service.Shutdown(shutdownCtx)
		shutdownCancel()
		if errors.Is(recordErr, credentials.ErrNotFound) {
			t.Fatal("known owner cleanup failed but its durable recovery identity was removed")
		}
		if flowErr != nil || current.Status == "canceled" {
			t.Fatalf("cleanup failure was published as complete: flow=%+v err=%v", current, flowErr)
		}
	}
}

func TestCanceledLoginCleanupResumesAfterServiceReplacement(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &failedCodexOwnerCreateCleanupRuntime{inFlightCodexOwnerCreateRuntime: &inFlightCodexOwnerCreateRuntime{
		agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"revoked": true}},
		entered:            make(chan struct{}), release: make(chan struct{}),
	}}
	runtime.failDelete.Store(true)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := service.CancelLogin("owner", flow.ID); err != nil {
		t.Fatal(err)
	}
	close(runtime.release)
	for {
		raw, loadErr := credentialService.Get(ctx, "owner", "codex", "connection")
		var metadata codexConnectionMetadata
		if loadErr == nil && json.Unmarshal(raw, &metadata) == nil && normalizeCodexConnection(metadata).Phase == connectionClosing && metadata.ContainerID != "" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("cleanup identity was not persisted before replacement: %v", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
	if err := service.Shutdown(shutdownCtx); err != nil {
		shutdownCancel()
		t.Fatal(err)
	}
	shutdownCancel()

	runtime.failDelete.Store(false)
	replacement, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	replacement.StartCoordinator()
	defer replacement.Shutdown(context.Background())
	var status Status
	for {
		status, err = replacement.Status(ctx, "owner")
		if err == nil && status.Codex.State == "not_connected" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("replacement did not finish durable cleanup: status=%+v err=%v", status.Codex, err)
		case <-time.After(time.Millisecond):
		}
	}
	if err != nil || status.Codex.State != "not_connected" {
		t.Fatalf("replacement did not finish durable cleanup: status=%+v err=%v", status.Codex, err)
	}
	inventory, err := runtime.ListManaged(ctx)
	if err != nil || len(inventory) != 0 {
		t.Fatalf("replacement left owner inventory: %+v err=%v", inventory, err)
	}
}

func waitForLoginFlowTerminal(t *testing.T, ctx context.Context, service *Service, flowID string) LoginFlow {
	t.Helper()
	for {
		flow, err := service.LoginFlow("owner", flowID)
		if err != nil {
			t.Fatal(err)
		}
		if flow.Status == "canceled" || flow.Status == "failed" || flow.Status == "connected" {
			return flow
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%v; last flow=%+v", ctx.Err(), flow)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestMissingCodexOwnerCanBeDisconnectedAndReplaced(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1", ContainerID: "missing"})
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &missingOwnerRuntime{agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.StartCoordinator()
	defer service.Shutdown(context.Background())
	var status Status
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, err = service.Status(context.Background(), "owner")
		if err == nil && status.Codex.State == "unavailable" {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil || status.Codex.State != "unavailable" || status.Codex.Reason != "owner_missing" {
		t.Fatalf("missing owner status=%+v err=%v", status.Codex, err)
	}
	if err := service.Disconnect(context.Background(), "owner", "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("connection metadata remains after confirmed owner loss: %v", err)
	}
}

func TestStatusResumesDurableCodexDisconnectAfterBackendRestart(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1", ContainerID: "missing", Closing: true})
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &missingOwnerRuntime{agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.StartCoordinator()
	defer service.Shutdown(context.Background())
	var status Status
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, err = service.Status(context.Background(), "owner")
		if err == nil && status.Codex.State == "not_connected" {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil || status.Codex.State != "not_connected" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("durable closing intent was not completed: %v", err)
	}
}

func TestDisconnectResumesReservedCodexLoginAfterBackendRestart(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	reserved := codexConnectionMetadata{Generation: "generation-1", SessionID: "login-reserved", Image: "sha256:base"}
	metadata, _ := json.Marshal(reserved)
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Disconnect(context.Background(), "owner", "codex"); err != nil {
		raw, _ := credentialService.Get(context.Background(), "owner", "codex", "connection")
		t.Fatalf("%v: %s", err, raw)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("reserved connection remains after confirmed missing owner: %v", err)
	}
	if _, err := service.StartCodexLogin("owner", 1); err != nil {
		t.Fatalf("replacement login remains blocked: %v", err)
	}
}

func TestDisconnectRecoversReservedCodexContainerAfterBackendRestart(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	reserved := codexConnectionMetadata{Generation: "generation-1", SessionID: "login-reserved", Image: "sha256:base"}
	metadata, _ := json.Marshal(reserved)
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &inventoryRuntime{fakeRuntime: &fakeRuntime{}, inventory: []appRuntime.Sandbox{{ContainerID: "container-1", SessionID: reserved.SessionID, Role: appRuntime.RoleLogin, OperationID: reserved.Generation, ImageID: reserved.Image}}}
	service, _ := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.Disconnect(context.Background(), "owner", "codex"); err != nil {
		t.Fatal(err)
	}
	if runtime.deleted.Load() != 1 {
		t.Fatalf("recovered owner deletes = %d, want 1", runtime.deleted.Load())
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("recovered connection remains: %v", err)
	}
}

type missingOwnerCleanerRuntime struct {
	*missingOwnerRuntime
	clears atomic.Int32
}

func (r *missingOwnerCleanerRuntime) ClearCodexAuthProjection(context.Context, string, string) error {
	r.clears.Add(1)
	return nil
}

func TestStaleClosingStatusCannotDeleteReplacementGeneration(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	repository.afterGet = func(record credentials.Record) {
		if record.ID == "codex:connection" {
			once.Do(func() { close(started); <-release })
		}
	}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	old := codexConnectionMetadata{Generation: "generation-a", SessionID: "login-a", ContainerID: "container-a", Image: "sha256:base", Closing: true, CloseOperationID: "close-a"}
	encoded, _ := json.Marshal(old)
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "default", []byte(`{"tokens":{"access_token":"a"}}`)); err != nil {
		t.Fatal(err)
	}
	runtime := &missingOwnerCleanerRuntime{missingOwnerRuntime: &missingOwnerRuntime{agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}}}}
	service, _ := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	statusDone := make(chan error, 1)
	go func() { _, err := service.Status(context.Background(), "owner"); statusDone <- err }()
	<-started
	repository.afterGet = nil
	if err := service.Disconnect(context.Background(), "owner", "codex"); err != nil {
		t.Fatal(err)
	}
	replacement := codexConnectionMetadata{Generation: "generation-b", SessionID: "login-b", ContainerID: "container-b", Image: "sha256:base"}
	encoded, _ = json.Marshal(replacement)
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "default", []byte(`{"tokens":{"access_token":"b"}}`)); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-statusDone; err != nil {
		t.Fatal(err)
	}
	value, err := credentialService.Get(context.Background(), "owner", "codex", "connection")
	if err != nil || !bytes.Contains(value, []byte("generation-b")) {
		t.Fatalf("replacement connection was removed: %s err=%v", value, err)
	}
	if value, err = credentialService.Get(context.Background(), "owner", "codex", "default"); err != nil || !bytes.Contains(value, []byte(`"b"`)) {
		t.Fatalf("replacement credential was removed: %s err=%v", value, err)
	}
	if runtime.clears.Load() != 1 {
		t.Fatalf("stale cleanup touched shared projection: calls=%d", runtime.clears.Load())
	}
}

type hangingRevokeRuntime struct {
	*fakeRuntime
	deleteCanceled atomic.Bool
}

func (r *hangingRevokeRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &hangingRevokeBridge{}, nil
}

func (r *hangingRevokeRuntime) Delete(ctx context.Context, _ appRuntime.Sandbox) error {
	if ctx.Err() != nil {
		r.deleteCanceled.Store(true)
		return ctx.Err()
	}
	r.deleted.Add(1)
	return nil
}

func (*hangingRevokeRuntime) ClearCodexAuthProjection(context.Context, string, string) error {
	return nil
}

type hangingRevokeBridge struct{}

func (*hangingRevokeBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), Incarnation: "owner-incarnation", Capabilities: []string{appRuntime.CapabilityCodexAuthProjectionV1}}
}
func (*hangingRevokeBridge) Send(context.Context, any) error          { return nil }
func (*hangingRevokeBridge) Receive(ctx context.Context, _ any) error { <-ctx.Done(); return ctx.Err() }
func (*hangingRevokeBridge) Close() error                             { return nil }

func TestHangingRevokeCannotConsumeOwnedDockerCleanupBudget(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1", ContainerID: "container-1", Image: "sha256:base"})
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	runtime := &hangingRevokeRuntime{fakeRuntime: &fakeRuntime{}}
	service, _ := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.revokeTimeout = 20 * time.Millisecond
	service.disconnectTimeout = 200 * time.Millisecond
	requestCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := service.Disconnect(requestCtx, "owner", "codex"); err != nil {
		t.Fatal(err)
	}
	if runtime.deleted.Load() != 1 || runtime.deleteCanceled.Load() {
		t.Fatalf("Docker cleanup inherited exhausted revoke context: deleted=%d canceled=%v", runtime.deleted.Load(), runtime.deleteCanceled.Load())
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("durable close did not finish: %v", err)
	}
}

func codexConnectionStatusWire(generation string, freshUntil, accessExpires time.Time) map[string]any {
	return map[string]any{"status": map[string]any{
		"state": "connected", "generation": generation, "revision": 9, "credential_revision": 7,
		"checked_at": time.Now().UTC(), "last_success_at": time.Now().UTC(),
		"fresh_until": freshUntil, "access_expires_at": accessExpires,
	}}
}

func TestCodexLoginDoesNotPersistCredentialsAfterOwnerSessionsAreRevoked(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	runtime := &fakeRuntime{onRunStream: func() { versions.value.Store(2) }}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		flow, err = service.LoginFlow("owner", flow.ID)
		if err != nil {
			t.Fatal(err)
		}
		if flow.Status == "canceled" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Codex login was not canceled after session revocation: %+v", flow)
		}
		time.Sleep(time.Millisecond)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "not_connected" {
		t.Fatalf("revoked login persisted Codex credentials: status=%+v err=%v", status, err)
	}
}

func TestAcceptedCodexLoginIgnoresLateBrowserRevocationDuringCheckpoint(t *testing.T) {
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	repository.afterUpsert = func(record credentials.Record) {
		if record.Kind == "codex" && record.Name == "default" {
			versions.value.Store(2)
		}
	}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		flow, err = service.LoginFlow("owner", flow.ID)
		if err != nil {
			t.Fatal(err)
		}
		if flow.Status == "connected" {
			break
		}
		if flow.Status == "canceled" || time.Now().After(deadline) {
			t.Fatalf("accepted Codex login was changed by late revocation: %+v", flow)
		}
		time.Sleep(time.Millisecond)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "connected" {
		t.Fatalf("late revocation changed accepted connection: status=%+v err=%v", status, err)
	}
}

func TestAcceptedCodexLoginCancellationCannotFinishConnected(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	versions := &cancelingOwnerVersions{version: 1, ready: make(chan struct{})}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	versions.service = service
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	versions.flowID = flow.ID
	close(versions.ready)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		flow, err = service.LoginFlow("owner", flow.ID)
		if err != nil {
			t.Fatal(err)
		}
		if flow.Status == "canceled" {
			status, statusErr := service.Status(context.Background(), "owner")
			if statusErr != nil || status.Codex.State != "not_connected" {
				t.Fatalf("accepted cancellation persisted credentials: status=%+v err=%v", status, statusErr)
			}
			return
		}
		if flow.Status == "connected" {
			t.Fatalf("accepted cancellation finished connected: %+v", flow)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("accepted cancellation did not finish: %+v", flow)
}

func TestAcceptedCodexLoginCancellationWinsRuntimeFailure(t *testing.T) {
	for _, phase := range []string{"create", "status", "auth_file"} {
		t.Run(phase, func(t *testing.T) {
			// The bubble clock bounds the wait: a loaded runner cannot
			// expire the deadline while the flow is still runnable.
			synctest.Test(t, func(t *testing.T) {
				repository := &credentialRepository{records: map[string]credentials.Record{}}
				vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
				credentialService, _ := credentials.NewService(repository, vault)
				ready := make(chan struct{})
				var service *Service
				var flowID string
				cancelFlow := func() {
					<-ready
					if err := service.CancelLogin("owner", flowID); err != nil {
						panic(err)
					}
				}
				runtime := &fakeRuntime{failurePhase: phase}
				switch phase {
				case "create":
					runtime.onCreate = cancelFlow
				case "status":
					runtime.onStatus = cancelFlow
				case "auth_file":
					runtime.onAuthFile = cancelFlow
				}
				var err error
				service, err = NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					t.Fatal(err)
				}
				defer service.Shutdown(context.Background())
				flow, err := service.StartCodexLogin("owner", 1)
				if err != nil {
					t.Fatal(err)
				}
				flowID = flow.ID
				close(ready)

				deadline := time.Now().Add(time.Second)
				for time.Now().Before(deadline) {
					flow, err = service.LoginFlow("owner", flow.ID)
					if err != nil {
						t.Fatal(err)
					}
					wantStatus := "canceled"
					if phase == "auth_file" {
						wantStatus = "connected"
					}
					if flow.Status == wantStatus {
						return
					}
					if flow.Status == "failed" || (flow.Status == "connected" && wantStatus != "connected") || (flow.Status == "canceled" && wantStatus != "canceled") {
						t.Fatalf("accepted cancellation ended as %q", flow.Status)
					}
					time.Sleep(time.Millisecond)
				}
				t.Fatalf("cancellation did not finish: %+v", flow)
			})
		})
	}
}

func TestCodexLoginCommitExcludesConcurrentCancellation(t *testing.T) {
	putStarted := make(chan struct{})
	releasePut := make(chan struct{})
	repository := &credentialRepository{records: map[string]credentials.Record{}, beforeUpsert: func(record credentials.Record) {
		if record.Kind == "codex" && record.Name == "default" {
			close(putStarted)
			<-releasePut
		}
	}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	<-putStarted
	commitMu := service.ownerCommitLock("owner")
	if commitMu.TryLock() {
		commitMu.Unlock()
		t.Fatal("credential Put started outside the commit boundary")
	}
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- service.CancelLogin("owner", flow.ID) }()
	close(releasePut)
	if err := <-cancelDone; err != nil {
		t.Fatal(err)
	}

	flow, err = service.LoginFlow("owner", flow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if flow.Status != "connected" {
		t.Fatalf("commit-boundary cancellation changed terminal result: %+v", flow)
	}
}

func TestDisconnectCodexCannotBeUndoneByExecutingLoginCommit(t *testing.T) {
	putStarted := make(chan struct{})
	releasePut := make(chan struct{})
	repository := &credentialRepository{records: map[string]credentials.Record{}, beforeUpsert: func(record credentials.Record) {
		if record.Kind == "codex" && record.Name == "default" {
			close(putStarted)
			<-releasePut
		}
	}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.StartCodexLogin("owner", 1); err != nil {
		t.Fatal(err)
	}
	<-putStarted
	disconnected := make(chan error, 1)
	go func() { disconnected <- service.Disconnect(context.Background(), "owner", "codex") }()
	close(releasePut)
	if err := <-disconnected; err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "not_connected" {
		t.Fatalf("credential returned after disconnect: status=%+v err=%v", status, err)
	}
}

func TestFallbackDisconnectCannotDeleteLaterCodexLogin(t *testing.T) {
	base := &credentialRepository{records: map[string]credentials.Record{}}
	repository := &blockingCredentialDeleteRepository{
		credentialRepository: base,
		entered:              make(chan struct{}),
		release:              make(chan struct{}),
	}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "default", []byte(`{"legacy":true}`)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- service.Disconnect(context.Background(), "owner", "codex") }()
	select {
	case <-repository.entered:
	case <-time.After(time.Second):
		t.Fatal("fallback disconnect did not reach versioned cleanup")
	}

	commitMu := service.ownerCommitLock("owner")
	if commitMu.TryLock() {
		// This is the vulnerable interleaving: a replacement login commits after
		// the old delete was authorized but before it is applied.
		putReplacementCodexConnection(t, credentialService)
		commitMu.Unlock()
		close(repository.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	} else {
		// The production ordering keeps the commit boundary until exact-version
		// cleanup completes, then the new login can safely publish.
		close(repository.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		commitMu.Lock()
		putReplacementCodexConnection(t, credentialService)
		commitMu.Unlock()
	}
	for _, name := range []string{"connection", "default"} {
		if _, err := credentialService.Get(context.Background(), "owner", "codex", name); err != nil {
			t.Fatalf("late fallback deleted replacement %s: %v", name, err)
		}
	}
}

func TestFallbackDisconnectDeletesObservedLegacyCredential(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credentialService.Put(context.Background(), "owner", "codex", "default", []byte(`{"legacy":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := service.Disconnect(context.Background(), "owner", "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "default"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("observed legacy credential survived disconnect: %v", err)
	}
}

func putReplacementCodexConnection(t *testing.T, service *credentials.Service) {
	t.Helper()
	metadata, _ := json.Marshal(codexConnectionMetadata{Generation: "replacement", SessionID: "replacement-session", ContainerID: "replacement-owner"})
	if _, err := service.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Put(context.Background(), "owner", "codex", "default", []byte(`{"replacement":true}`)); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentCodexDisconnectsDoNotDeadlock(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	for _, id := range []string{"a", "b"} {
		service.flows[id] = &flowState{ownerID: "owner", flow: LoginFlow{ID: id, Status: "connected"}, cancel: func() {}}
	}
	service.mu.Unlock()
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- service.Disconnect(context.Background(), "owner", "codex") }()
	}
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent Codex disconnect deadlocked")
		}
	}
}

func TestPersistentCodexOwnerDoesNotDependOnContainerCleanup(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &fakeRuntime{}
	runtime.deleteFailures.Store(1)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		flow, err = service.LoginFlow("owner", flow.ID)
		if err != nil {
			t.Fatal(err)
		}
		if flow.Status == "connected" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if flow.Status != "connected" {
		t.Fatalf("persistent login status = %q", flow.Status)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("persistent owner was coupled to cleanup: status=%+v deletes=%d err=%v", status, runtime.deleted.Load(), err)
	}
	raw, err := credentialService.Get(context.Background(), "owner", "codex", "connection")
	if err != nil {
		t.Fatal(err)
	}
	var metadata codexConnectionMetadata
	if json.Unmarshal(raw, &metadata) != nil || metadata.Acceptance != codexAcceptanceAccepted || metadata.OwnerVersion != 1 {
		t.Fatalf("login acceptance was not committed durably: %s", raw)
	}
}

type unavailableOwnerVersions struct {
	version     atomic.Int64
	unavailable atomic.Bool
}

func (versions *unavailableOwnerVersions) SessionVersion(context.Context, string) (int64, error) {
	if versions.unavailable.Load() {
		return 0, context.DeadlineExceeded
	}
	return versions.version.Load(), nil
}

func TestPendingCodexAcceptanceBlocksReadinessAndRecoversAfterRestart(t *testing.T) {
	for _, test := range []struct {
		name         string
		current      int64
		wantState    string
		wantDeletes  int32
		wantAccepted bool
		transport    string
	}{
		{name: "same browser authority commits acceptance", current: 1, wantState: "connected", wantAccepted: true},
		{name: "revoked browser authority rejects generation", current: 2, wantState: "not_connected", wantDeletes: 1},
		{name: "completed terminal login is verified without relaunch", current: 1, wantState: "connected", wantAccepted: true, transport: codexLoginTransportTerminalV1},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &credentialRepository{records: map[string]credentials.Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			credentialService, _ := credentials.NewService(repository, vault)
			metadata := codexConnectionMetadata{Generation: "generation-1", SessionID: "login-1", ContainerID: "container-1", Acceptance: codexAcceptancePending, OwnerVersion: 1, ManagerGeneration: 1}
			if test.transport == codexLoginTransportTerminalV1 {
				metadata.SchemaVersion, metadata.Revision = codexConnectionSchemaVersion, 1
				metadata.Phase, metadata.Step = connectionVerifying, stepVerifyAndAccept
				metadata.LoginTransport, metadata.LoginExecutionID = test.transport, "old-login-terminal"
			}
			encoded, _ := json.Marshal(metadata)
			if _, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded); err != nil {
				t.Fatal(err)
			}
			versions := &unavailableOwnerVersions{}
			versions.version.Store(1)
			versions.unavailable.Store(true)
			var deviceLogins atomic.Int32
			runtime := &fakeRuntime{onRunStream: func() { deviceLogins.Add(1) }}
			runtime.createdSpec = appRuntime.SandboxSpec{SessionID: metadata.SessionID, AgentEnvironment: []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + metadata.Generation}}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			if err := service.SetManagerGeneration(1); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(context.Background(), "owner")
			if err != nil || status.Codex.State != "checking" || service.CheckCodexLaunch(context.Background(), "owner") == nil {
				t.Fatalf("pending acceptance became ready: status=%+v err=%v", status.Codex, err)
			}
			if err := service.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}

			versions.version.Store(test.current)
			versions.unavailable.Store(false)
			replacement, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer replacement.Shutdown(context.Background())
			if err := replacement.SetManagerGeneration(2); err != nil {
				t.Fatal(err)
			}
			replacement.StartCoordinator()
			deadline := time.Now().Add(3 * time.Second)
			for {
				status, err = replacement.Status(context.Background(), "owner")
				if err == nil && status.Codex.State == test.wantState {
					break
				}
				if time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if err != nil || status.Codex.State != test.wantState || runtime.deleted.Load() != test.wantDeletes {
				t.Fatalf("durable acceptance recovery: status=%+v deletes=%d err=%v", status.Codex, runtime.deleted.Load(), err)
			}
			if deviceLogins.Load() != 0 {
				t.Fatal("verification started a new Codex device login")
			}
			if test.wantAccepted {
				raw, err := credentialService.Get(context.Background(), "owner", "codex", "connection")
				if err != nil {
					t.Fatal(err)
				}
				var recovered codexConnectionMetadata
				if json.Unmarshal(raw, &recovered) != nil || recovered.Acceptance != codexAcceptanceAccepted {
					t.Fatalf("recovered connection was not accepted durably: %s", raw)
				}
			}
		})
	}
}

func TestAcceptedCodexConnectionIgnoresLateBrowserAuthorityChange(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	state := &flowState{ownerID: "owner", ownerVersion: 1, authGeneration: "generation-1", sandboxID: "login-1", flow: LoginFlow{ID: "flow-1", Status: "waiting"}, cancel: func() {}}
	service.flows[state.flow.ID] = state
	encoded, _ := json.Marshal(codexConnectionMetadata{Generation: state.authGeneration, SessionID: state.sandboxID, ContainerID: "container-1", Acceptance: codexAcceptancePending, OwnerVersion: 1})
	connection, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded)
	if err != nil {
		t.Fatal(err)
	}
	state.connection = &connection
	if outcome := service.finishAcceptedLogin(context.Background(), state); outcome != acceptedLoginConnected {
		t.Fatalf("initial acceptance outcome = %d", outcome)
	}
	versions.value.Store(2)
	if outcome := service.finishAcceptedLogin(context.Background(), state); outcome != acceptedLoginConnected {
		t.Fatalf("late finalizer reconsidered browser authority: outcome=%d", outcome)
	}
	if outcome := service.persistConnectedCodexCheckpoint(context.Background(), state, []byte(`{"checkpoint":true}`)); outcome != acceptedLoginConnected {
		t.Fatalf("accepted checkpoint outcome = %d", outcome)
	}
	if state.flow.Status != "connected" {
		t.Fatalf("accepted flow regressed to %q", state.flow.Status)
	}
}

func TestStatusAcceptanceIsAdoptedByActiveCodexLogin(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	checkpointStarted := make(chan struct{})
	releaseCheckpoint := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	runtime := &fakeRuntime{onAuthFile: func() {
		startedOnce.Do(func() { close(checkpointStarted) })
		<-releaseCheckpoint
	}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	defer releaseOnce.Do(func() { close(releaseCheckpoint) })
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-checkpointStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("login did not reach checkpoint read")
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "connected" {
		t.Fatalf("Status did not recover pending acceptance: status=%+v err=%v", status.Codex, err)
	}
	versions.value.Store(2)
	releaseOnce.Do(func() { close(releaseCheckpoint) })
	done := make(chan struct{})
	go func() { service.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("active login did not adopt recovered acceptance")
	}
	flow, err = service.LoginFlow("owner", flow.ID)
	if err != nil || flow.Status != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("old flow destroyed recovered connection: flow=%+v deletes=%d err=%v", flow, runtime.deleted.Load(), err)
	}
}

type acceptanceWriteFaultRepository struct {
	*credentialRepository
	vault    *cryptoutil.AEAD
	versions *mutableOwnerVersions
	commit   bool
	injected atomic.Bool
}

type acceptanceRetryRepository struct {
	*credentialRepository
	vault                 *cryptoutil.AEAD
	failWriteBeforeCommit bool
	rejectFirstWrites     int32
	acceptedWriteFault    atomic.Bool
	failReadBack          atomic.Bool
	readBackEntered       chan struct{}
	releaseReadBack       chan struct{}
	attempts              atomic.Int32
}

func (repository *acceptanceRetryRepository) UpsertCredential(ctx context.Context, record credentials.Record) error {
	accepted := false
	if record.Kind == "codex" && record.Name == "connection" {
		raw, err := repository.vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
		var metadata codexConnectionMetadata
		accepted = err == nil && json.Unmarshal(raw, &metadata) == nil && metadata.Acceptance == codexAcceptanceAccepted && !metadata.Closing
	}
	if accepted {
		attempt := repository.attempts.Add(1)
		if repository.rejectFirstWrites > 0 {
			if attempt <= repository.rejectFirstWrites {
				return io.ErrUnexpectedEOF
			}
			return repository.credentialRepository.UpsertCredential(ctx, record)
		}
		if repository.failWriteBeforeCommit {
			return io.ErrUnexpectedEOF
		}
		if repository.acceptedWriteFault.CompareAndSwap(false, true) {
			if err := repository.credentialRepository.UpsertCredential(ctx, record); err != nil {
				return err
			}
			repository.failReadBack.Store(true)
			return io.ErrUnexpectedEOF
		}
	}
	return repository.credentialRepository.UpsertCredential(ctx, record)
}

func (repository *acceptanceRetryRepository) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	accepted := false
	if record.Kind == "codex" && record.Name == "connection" {
		raw, err := repository.vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
		var metadata codexConnectionMetadata
		accepted = err == nil && json.Unmarshal(raw, &metadata) == nil && metadata.Acceptance == codexAcceptanceAccepted && metadata.Phase == connectionActive
	}
	if accepted {
		attempt := repository.attempts.Add(1)
		if repository.rejectFirstWrites > 0 && attempt <= repository.rejectFirstWrites {
			return false, io.ErrUnexpectedEOF
		}
		if repository.failWriteBeforeCommit {
			return false, io.ErrUnexpectedEOF
		}
		if repository.acceptedWriteFault.CompareAndSwap(false, true) {
			applied, err := repository.credentialRepository.ReplaceCredentialVersion(ctx, record, previous)
			if err != nil || !applied {
				return applied, err
			}
			repository.failReadBack.Store(true)
			return false, io.ErrUnexpectedEOF
		}
	}
	return repository.credentialRepository.ReplaceCredentialVersion(ctx, record, previous)
}

func (repository *acceptanceRetryRepository) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	if id == "codex:connection" && repository.failReadBack.CompareAndSwap(true, false) {
		if repository.readBackEntered != nil {
			close(repository.readBackEntered)
		}
		select {
		case <-repository.releaseReadBack:
		case <-ctx.Done():
			return credentials.Record{}, ctx.Err()
		default:
			if repository.releaseReadBack != nil {
				select {
				case <-repository.releaseReadBack:
				case <-ctx.Done():
					return credentials.Record{}, ctx.Err()
				}
			}
		}
		return credentials.Record{}, context.DeadlineExceeded
	}
	return repository.credentialRepository.CredentialByID(ctx, id)
}

func TestCancelLoginAdoptsAcceptanceAfterLostWriteResponse(t *testing.T) {
	base := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	repository := &acceptanceRetryRepository{
		credentialRepository: base,
		vault:                vault,
		readBackEntered:      make(chan struct{}),
		releaseReadBack:      make(chan struct{}),
	}
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &fakeRuntime{}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-repository.readBackEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("acceptance read-back was not reached")
	}
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- service.CancelLogin("owner", flow.ID) }()
	close(repository.releaseReadBack)
	if err := <-cancelDone; err != nil {
		t.Fatal(err)
	}
	service.wg.Wait()
	flow, err = service.LoginFlow("owner", flow.ID)
	if err != nil || flow.Status != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("Cancel did not adopt durable acceptance: flow=%+v deletes=%d err=%v", flow, runtime.deleted.Load(), err)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
		t.Fatalf("accepted connection was removed: %v", err)
	}
}

func TestCancelLoginDefersWhenAcceptanceIsUnknown(t *testing.T) {
	base := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	releaseReadBack := make(chan struct{})
	close(releaseReadBack)
	repository := &acceptanceRetryRepository{
		credentialRepository: base,
		vault:                vault,
		readBackEntered:      make(chan struct{}),
		releaseReadBack:      releaseReadBack,
	}
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	state := &flowState{
		ownerID:        "owner",
		ownerVersion:   1,
		generation:     1,
		authGeneration: "generation",
		sandboxID:      "login-flow",
		flow:           LoginFlow{ID: "flow", Status: "waiting"},
		cancel:         func() {},
	}
	encoded, _ := json.Marshal(codexConnectionMetadata{Generation: state.authGeneration, SessionID: state.sandboxID, ContainerID: "container", Acceptance: codexAcceptancePending, OwnerVersion: 1})
	record, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded)
	if err != nil {
		t.Fatal(err)
	}
	state.connection = &record
	service.mu.Lock()
	service.flows[state.flow.ID] = state
	service.codexGeneration[state.ownerID] = state.generation
	service.mu.Unlock()
	repository.failReadBack.Store(true)
	if err := service.CancelLogin("owner", state.flow.ID); err == nil {
		t.Fatal("Cancel succeeded while durable acceptance was unknown")
	}
	raw, err := credentialService.Get(context.Background(), "owner", "codex", "connection")
	if err != nil {
		t.Fatal(err)
	}
	var metadata codexConnectionMetadata
	if json.Unmarshal(raw, &metadata) != nil || metadata.Closing || state.cancelRequested {
		t.Fatalf("unknown acceptance was destructively canceled: metadata=%s cancel_requested=%v", raw, state.cancelRequested)
	}
}

func TestAcceptanceWriteFailureReturnsRetryableOutcome(t *testing.T) {
	base := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	repository := &acceptanceRetryRepository{credentialRepository: base, vault: vault, failWriteBeforeCommit: true}
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	state := &flowState{ownerID: "owner", ownerVersion: 1, authGeneration: "generation", sandboxID: "login-flow", flow: LoginFlow{ID: "flow", Status: "waiting"}}
	encoded, _ := json.Marshal(codexConnectionMetadata{Generation: state.authGeneration, SessionID: state.sandboxID, ContainerID: "container", Acceptance: codexAcceptancePending, OwnerVersion: 1})
	record, err := credentialService.Put(context.Background(), "owner", "codex", "connection", encoded)
	if err != nil {
		t.Fatal(err)
	}
	state.connection = &record
	if outcome := service.commitAcceptedCodexCredential(context.Background(), state, []byte(`{"checkpoint":true}`)); outcome != acceptedLoginPending {
		t.Fatalf("acceptance write failure outcome=%d, want retryable pending", outcome)
	}
}

func TestLoginAcceptanceRetriesUseBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := &credentialRepository{records: map[string]credentials.Record{}}
		vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
		repository := &acceptanceRetryRepository{credentialRepository: base, vault: vault, rejectFirstWrites: 4}
		credentialService, _ := credentials.NewService(repository, vault)
		service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		defer service.Shutdown(context.Background())
		started := time.Now()
		flow, err := service.StartCodexLogin("owner", 1)
		if err != nil {
			t.Fatal(err)
		}
		service.wg.Wait()
		flow, err = service.LoginFlow("owner", flow.ID)
		if err != nil || flow.Status != "connected" || repository.attempts.Load() != 5 {
			t.Fatalf("unexpected login result: flow=%+v attempts=%d err=%v", flow, repository.attempts.Load(), err)
		}
		if elapsed := time.Since(started); elapsed < 4*codexLoginFinalizeRetry {
			t.Fatalf("acceptance retries bypassed backoff: elapsed=%s want>=%s", elapsed, 4*codexLoginFinalizeRetry)
		}
	})
}

func (repository *acceptanceWriteFaultRepository) UpsertCredential(ctx context.Context, record credentials.Record) error {
	accepted := false
	if record.Kind == "codex" && record.Name == "connection" {
		raw, err := repository.vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
		var metadata codexConnectionMetadata
		accepted = err == nil && json.Unmarshal(raw, &metadata) == nil && metadata.Acceptance == codexAcceptanceAccepted && !metadata.Closing
	}
	if accepted && repository.injected.CompareAndSwap(false, true) {
		if repository.commit {
			if err := repository.credentialRepository.UpsertCredential(ctx, record); err != nil {
				return err
			}
		}
		repository.versions.value.Store(2)
		return io.ErrUnexpectedEOF
	}
	return repository.credentialRepository.UpsertCredential(ctx, record)
}

func (repository *acceptanceWriteFaultRepository) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	accepted := false
	if record.Kind == "codex" && record.Name == "connection" {
		raw, err := repository.vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
		var metadata codexConnectionMetadata
		accepted = err == nil && json.Unmarshal(raw, &metadata) == nil && metadata.Acceptance == codexAcceptanceAccepted && metadata.Phase == connectionActive
	}
	if accepted && repository.injected.CompareAndSwap(false, true) {
		if repository.commit {
			if applied, err := repository.credentialRepository.ReplaceCredentialVersion(ctx, record, previous); err != nil || !applied {
				return applied, err
			}
		}
		repository.versions.value.Store(2)
		return false, io.ErrUnexpectedEOF
	}
	return repository.credentialRepository.ReplaceCredentialVersion(ctx, record, previous)
}

func TestCodexAcceptanceWriteResolvesLostResponseByReadBack(t *testing.T) {
	for _, test := range []struct {
		name        string
		commit      bool
		wantStatus  string
		wantDeletes int32
	}{
		{name: "committed response lost is adopted", commit: true, wantStatus: "connected"},
		{name: "uncommitted response lost remains revocable", wantStatus: "canceled", wantDeletes: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := &credentialRepository{records: map[string]credentials.Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			versions := &mutableOwnerVersions{}
			versions.value.Store(1)
			repository := &acceptanceWriteFaultRepository{credentialRepository: base, vault: vault, versions: versions, commit: test.commit}
			credentialService, _ := credentials.NewService(repository, vault)
			runtime := &fakeRuntime{}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Shutdown(context.Background())
			flow, err := service.StartCodexLogin("owner", 1)
			if err != nil {
				t.Fatal(err)
			}
			flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
			if !repository.injected.Load() || flow.Status != test.wantStatus || runtime.deleted.Load() != test.wantDeletes {
				t.Fatalf("acceptance ambiguity resolved incorrectly: injected=%v flow=%+v deletes=%d", repository.injected.Load(), flow, runtime.deleted.Load())
			}
			if test.commit {
				raw, err := credentialService.Get(context.Background(), "owner", "codex", "connection")
				if err != nil {
					t.Fatal(err)
				}
				var metadata codexConnectionMetadata
				if json.Unmarshal(raw, &metadata) != nil || metadata.Acceptance != codexAcceptanceAccepted {
					t.Fatalf("committed acceptance was not retained: %s", raw)
				}
			}
		})
	}
}

func TestVerificationTimeoutPreservesSuccessfulCodexLogin(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &verificationTimeoutRuntime{fakeRuntime: &fakeRuntime{}}
	runtime.failCheck.Store(true)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
	if flow.Status != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("temporary verification failure destroyed login: flow=%+v deletes=%d", flow, runtime.deleted.Load())
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
		t.Fatalf("durable owner connection was removed: %v", err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || status.Codex.State != "connected" {
		t.Fatalf("next owner check did not recover: status=%+v err=%v", status.Codex, err)
	}
}

func TestPostDeviceLoginObservationFailuresPreserveOwner(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*testing.T, *Service, *fakeRuntime)
	}{
		{
			name: "login status timeout",
			configure: func(t *testing.T, service *Service, _ *fakeRuntime) {
				t.Helper()
				if err := service.SetCodexLoginBoundary(verifyFailureBoundary{err: context.DeadlineExceeded}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "login status EOF",
			configure: func(t *testing.T, service *Service, _ *fakeRuntime) {
				t.Helper()
				if err := service.SetCodexLoginBoundary(verifyFailureBoundary{err: io.ErrUnexpectedEOF}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "login status connection reset",
			configure: func(t *testing.T, service *Service, _ *fakeRuntime) {
				t.Helper()
				if err := service.SetCodexLoginBoundary(verifyFailureBoundary{err: syscall.ECONNRESET}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "credential checkpoint transport failure",
			configure: func(_ *testing.T, _ *Service, runtime *fakeRuntime) {
				runtime.failurePhase = "auth_file_transport"
				runtime.transientFailures.Store(1)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := &credentialRepository{records: map[string]credentials.Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			credentialService, _ := credentials.NewService(repository, vault)
			runtime := &fakeRuntime{}
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Shutdown(context.Background())
			test.configure(t, service, runtime)
			flow, err := service.StartCodexLogin("owner", 1)
			if err != nil {
				t.Fatal(err)
			}
			flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
			if flow.Status != "connected" || runtime.deleted.Load() != 0 {
				t.Fatalf("temporary post-login failure destroyed owner: flow=%+v deletes=%d", flow, runtime.deleted.Load())
			}
			if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
				t.Fatalf("durable owner connection was removed: %v", err)
			}
		})
	}
}

func TestAcceptedCodexLoginRetriesTransientPersistenceFailures(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*fakeRuntime, *transientOwnerVersions, *transientCheckpointRepository)
	}{
		{
			name: "session version read",
			configure: func(runtime *fakeRuntime, versions *transientOwnerVersions, _ *transientCheckpointRepository) {
				runtime.onStatus = func() { versions.fail.Store(true) }
			},
		},
		{
			name: "credential checkpoint write",
			configure: func(_ *fakeRuntime, _ *transientOwnerVersions, repository *transientCheckpointRepository) {
				repository.fail.Store(true)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := &credentialRepository{records: map[string]credentials.Record{}}
			repository := &transientCheckpointRepository{credentialRepository: base}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			credentialService, _ := credentials.NewService(repository, vault)
			versions := &transientOwnerVersions{version: 1}
			runtime := &fakeRuntime{}
			test.configure(runtime, versions, repository)
			service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Shutdown(context.Background())
			flow, err := service.StartCodexLogin("owner", 1)
			if err != nil {
				t.Fatal(err)
			}
			flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
			service.wg.Wait()
			if flow.Status != "connected" || runtime.deleted.Load() != 0 || versions.failures.Load()+repository.failures.Load() != 1 {
				t.Fatalf("transient persistence failure was not recovered: flow=%+v deletes=%d version_failures=%d write_failures=%d", flow, runtime.deleted.Load(), versions.failures.Load(), repository.failures.Load())
			}
			if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
				t.Fatalf("accepted owner was removed: %v", err)
			}
			if _, err := credentialService.Get(context.Background(), "owner", "codex", "default"); err != nil {
				t.Fatalf("checkpoint was not recovered: %v", err)
			}
		})
	}
}

type transientCheckpointRepository struct {
	*credentialRepository
	fail     atomic.Bool
	failures atomic.Int32
}

func (r *transientCheckpointRepository) UpsertCredential(ctx context.Context, record credentials.Record) error {
	if record.Kind == "codex" && record.Name == "default" && r.fail.CompareAndSwap(true, false) {
		r.failures.Add(1)
		return context.DeadlineExceeded
	}
	return r.credentialRepository.UpsertCredential(ctx, record)
}

type transientOwnerVersions struct {
	version  int64
	fail     atomic.Bool
	failures atomic.Int32
}

func (versions *transientOwnerVersions) SessionVersion(context.Context, string) (int64, error) {
	if versions.fail.CompareAndSwap(true, false) {
		versions.failures.Add(1)
		return 0, context.DeadlineExceeded
	}
	return versions.version, nil
}

type revokingVerifyBoundary struct {
	managedCodexLoginBoundary
	versions *mutableOwnerVersions
}

func (boundary revokingVerifyBoundary) VerifyLogin(context.Context, appRuntime.SandboxRuntime, appRuntime.AgentRuntime, appRuntime.Sandbox, string) (appRuntime.RunResult, error) {
	boundary.versions.value.Store(2)
	return appRuntime.RunResult{}, io.ErrUnexpectedEOF
}

func TestAcceptedCodexLoginRechecksBrowserAuthorityAfterTransientVerification(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	runtime := &fakeRuntime{}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	if err := service.SetCodexLoginBoundary(revokingVerifyBoundary{versions: versions}); err != nil {
		t.Fatal(err)
	}
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
	if flow.Status != "canceled" || runtime.deleted.Load() != 1 {
		t.Fatalf("revoked browser authority completed login: flow=%+v deletes=%d", flow, runtime.deleted.Load())
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("revoked login retained its owner: %v", err)
	}
}

type deadlineLoginStatusRuntime struct {
	*fakeRuntime
	mu                      sync.Mutex
	statusIDs               map[string]bool
	checkpointIDs           map[string]bool
	checkpointFailures      int32
	checkpointResponses     atomic.Int32
	secondCheckpoint        chan struct{}
	releaseSecondCheckpoint chan struct{}
}

func (runtime *deadlineLoginStatusRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.fakeRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &deadlineLoginStatusBridge{AgentBridge: bridge, runtime: runtime}, nil
}

type deadlineLoginStatusBridge struct {
	appRuntime.AgentBridge
	runtime *deadlineLoginStatusRuntime
}

func (bridge *deadlineLoginStatusBridge) Send(ctx context.Context, value any) error {
	if err := bridge.AgentBridge.Send(ctx, value); err != nil {
		return err
	}
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	id, _ := request["execution_id"].(string)
	if request["type"] == "execution.start" {
		argv, _ := request["argv"].([]any)
		words := make([]string, 0, len(argv))
		for _, arg := range argv {
			if word, ok := arg.(string); ok {
				words = append(words, word)
			}
		}
		if strings.Contains(strings.Join(words, " "), "login status") {
			bridge.runtime.mu.Lock()
			bridge.runtime.statusIDs[id] = true
			bridge.runtime.mu.Unlock()
		}
		if len(words) > 0 && words[0] == "cat" {
			bridge.runtime.mu.Lock()
			bridge.runtime.checkpointIDs[id] = true
			bridge.runtime.mu.Unlock()
		}
		return nil
	}
	if request["type"] != "execution.subscribe" {
		return nil
	}
	bridge.runtime.mu.Lock()
	statusTarget := bridge.runtime.statusIDs[id]
	checkpointTarget := bridge.runtime.checkpointIDs[id]
	bridge.runtime.mu.Unlock()
	if !statusTarget && !checkpointTarget {
		return nil
	}
	if checkpointTarget {
		response := bridge.runtime.checkpointResponses.Add(1)
		if response > bridge.runtime.checkpointFailures {
			return nil
		}
		if response == 2 && bridge.runtime.secondCheckpoint != nil {
			close(bridge.runtime.secondCheckpoint)
			select {
			case <-bridge.runtime.releaseSecondCheckpoint:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	inner := bridge.AgentBridge.(*fakeManagedBridge)
	inner.reply = map[string]any{"type": "execution.subscribe.result", "request_id": request["request_id"], "execution": map[string]any{"id": id, "status": "failed", "output_complete": true, "exit_code": 143, "reason": "deadline_exceeded"}, "output": map[string]any{"chunks": []any{}, "has_more": false, "next_cursor": 0}}
	return nil
}

func TestLoginStatusRuntimeDeadlineDoesNotRejectAcceptedCredentials(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	runtime := &deadlineLoginStatusRuntime{fakeRuntime: &fakeRuntime{}, statusIDs: map[string]bool{}, checkpointIDs: map[string]bool{}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	flow = waitForLoginFlowTerminal(t, context.Background(), service, flow.ID)
	if flow.Status != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("runtime deadline rejected accepted credentials: flow=%+v deletes=%d", flow, runtime.deleted.Load())
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
		t.Fatalf("accepted owner was removed: %v", err)
	}
}

func TestCheckpointDeadlineCannotRevokeAcceptedCodexConnection(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	runtime := &deadlineLoginStatusRuntime{
		fakeRuntime:             &fakeRuntime{},
		statusIDs:               map[string]bool{},
		checkpointIDs:           map[string]bool{},
		checkpointFailures:      2,
		secondCheckpoint:        make(chan struct{}),
		releaseSecondCheckpoint: make(chan struct{}),
	}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown(context.Background())
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.secondCheckpoint:
	case <-time.After(3 * time.Second):
		t.Fatal("second checkpoint attempt did not start")
	}
	current, err := service.LoginFlow("owner", flow.ID)
	if err != nil || current.Status != "connected" {
		t.Fatalf("first optional checkpoint timeout did not durably accept login: flow=%+v err=%v", current, err)
	}
	versions.value.Store(2)
	close(runtime.releaseSecondCheckpoint)
	done := make(chan struct{})
	go func() { service.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("checkpoint retry did not finish")
	}
	current, err = service.LoginFlow("owner", flow.ID)
	if err != nil || current.Status != "connected" || runtime.deleted.Load() != 0 {
		t.Fatalf("checkpoint retry revoked accepted login: flow=%+v deletes=%d err=%v", current, runtime.deleted.Load(), err)
	}
	if _, err := credentialService.Get(context.Background(), "owner", "codex", "connection"); err != nil {
		t.Fatalf("checkpoint retry removed accepted owner: %v", err)
	}
}

type verifyFailureBoundary struct{ err error }

func (verifyFailureBoundary) DeviceLogin(ctx context.Context, runtime appRuntime.SandboxRuntime, agent appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home string, stdout, stderr io.Writer) (appRuntime.RunResult, error) {
	return managedCodexLoginBoundary{}.DeviceLogin(ctx, runtime, agent, sandbox, home, stdout, stderr)
}

func (boundary verifyFailureBoundary) VerifyLogin(context.Context, appRuntime.SandboxRuntime, appRuntime.AgentRuntime, appRuntime.Sandbox, string) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, boundary.err
}

type verificationTimeoutRuntime struct {
	*fakeRuntime
	failCheck atomic.Bool
}

func (r *verificationTimeoutRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.fakeRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &verificationTimeoutBridge{AgentBridge: bridge, failCheck: &r.failCheck}, nil
}

type verificationTimeoutBridge struct {
	appRuntime.AgentBridge
	failCheck *atomic.Bool
	checking  bool
}

func (b *verificationTimeoutBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	b.checking = request["type"] == "codex.auth.check"
	return b.AgentBridge.Send(ctx, value)
}

func (b *verificationTimeoutBridge) Receive(ctx context.Context, target any) error {
	if b.checking && b.failCheck.CompareAndSwap(true, false) {
		return context.DeadlineExceeded
	}
	return b.AgentBridge.Receive(ctx, target)
}

func TestCancelLoginDoesNotRewriteTerminalOrCleanupState(t *testing.T) {
	service := &Service{flows: map[string]*flowState{}}
	for _, status := range []string{"cleanup_pending", "connected", "canceled"} {
		state := &flowState{ownerID: "owner", flow: LoginFlow{ID: status, Status: status}, cancel: func() {}}
		service.flows[status] = state
		if err := service.CancelLogin("owner", status); err != nil {
			t.Fatal(err)
		}
		if state.flow.Status != status {
			t.Fatalf("%s rewritten to %s", status, state.flow.Status)
		}
	}
}

func TestCancelLoginSynchronizesStatusClassification(t *testing.T) {
	state := &flowState{ownerID: "owner", flow: LoginFlow{ID: "flow", Status: "cleanup_pending"}, cancel: func() {}}
	service := &Service{flows: map[string]*flowState{"flow": state}, ownerCommitMu: map[string]*sync.Mutex{}}
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1_000; i++ {
			service.setCleanupPending(state)
			if i%16 == 0 {
				runtime.Gosched()
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1_000; i++ {
			if err := service.CancelLogin("owner", "flow"); err != nil {
				t.Errorf("cancel: %v", err)
				return
			}
			if i%16 == 0 {
				runtime.Gosched()
			}
		}
	}()
	close(start)
	wg.Wait()
}

func TestCancelLoginAdoptsDurableFailedGenerationAfterRestart(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	credentialService, err := credentials.NewService(repository, vault)
	if err != nil {
		t.Fatal(err)
	}
	// A supported pre-lifecycle reservation without an owner normalizes to a
	// durable failed generation. It intentionally has no in-memory executor.
	legacy := []byte(`{"generation":"failed-generation","session_id":"login-failed","acceptance":"pending","owner_version":1}`)
	if _, err := credentialService.Put(t.Context(), "owner", "codex", "connection", legacy); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(t.Context(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := service.flows["failed-generation"]; ok {
		t.Fatal("test requires a durable generation without an in-memory flow")
	}
	if err := service.CancelLogin("owner", "failed-generation"); err != nil {
		t.Fatal(err)
	}
	flow, err := service.LoginFlow("owner", "failed-generation")
	if err != nil || (flow.Status != "canceling" && flow.Status != "canceled") {
		t.Fatalf("durable cleanup was not accepted: flow=%+v err=%v", flow, err)
	}
	service.StartCoordinator()
	deadline := time.Now().Add(2 * time.Second)
	for {
		flow, err = service.LoginFlow("owner", "failed-generation")
		if err == nil && flow.Status == "canceled" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("durable cleanup did not complete: flow=%+v err=%v", flow, err)
		}
		time.Sleep(time.Millisecond)
	}
	replacement, err := service.StartCodexLogin("owner", 1)
	if err != nil || replacement.ID == "failed-generation" {
		t.Fatalf("replacement was not admitted after cleanup: flow=%+v err=%v", replacement, err)
	}
}

func TestCancelLoginFailedGenerationCannotCloseReplacement(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	metadata, _ := json.Marshal(codexConnectionMetadata{
		SchemaVersion: 1, Revision: 1, Phase: connectionActive, Step: stepVerifyAndAccept,
		Generation: "replacement", SessionID: "login-replacement", ContainerID: "replacement-owner",
		Acceptance: codexAcceptanceAccepted, OwnerVersion: 1,
	})
	if _, err := credentialService.Put(t.Context(), "owner", "codex", "connection", metadata); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(t.Context(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.CancelLogin("owner", "failed-generation"); !errors.Is(err, ErrLoginFlowNotFound) {
		t.Fatalf("stale cancel error=%v, want not found", err)
	}
	stored, err := service.connections.load(t.Context(), "owner")
	if err != nil || normalizeCodexConnection(stored.Metadata).Generation != "replacement" || stored.Metadata.Phase != connectionActive {
		t.Fatalf("stale cancel changed replacement: metadata=%+v err=%v", stored.Metadata, err)
	}
}

func TestFlowTTLStartsAtCompletion(t *testing.T) {
	now := time.Now().UTC()
	state := &flowState{ownerID: "owner", flow: LoginFlow{ID: "flow", Status: "connected", CreatedAt: now.Add(-2 * time.Hour)}, completedAt: now}
	service := &Service{flows: map[string]*flowState{"flow": state}}
	service.pruneFlowsLocked(now.Add(59 * time.Minute))
	if _, ok := service.flows["flow"]; !ok {
		t.Fatal("freshly completed old flow was pruned")
	}
	service.pruneFlowsLocked(now.Add(61 * time.Minute))
	if _, ok := service.flows["flow"]; ok {
		t.Fatal("expired completed flow was retained")
	}
}

type acceptingGitLab struct{}

func (acceptingGitLab) ValidateToken(context.Context, string) error { return nil }

type fixedOwnerVersions int64

func (version fixedOwnerVersions) SessionVersion(context.Context, string) (int64, error) {
	return int64(version), nil
}

type mutableOwnerVersions struct{ value atomic.Int64 }

func (versions *mutableOwnerVersions) SessionVersion(context.Context, string) (int64, error) {
	return versions.value.Load(), nil
}

type cancelingOwnerVersions struct {
	service *Service
	flowID  string
	version int64
	once    sync.Once
	ready   chan struct{}
}

func (versions *cancelingOwnerVersions) SessionVersion(context.Context, string) (int64, error) {
	<-versions.ready
	versions.once.Do(func() {
		if err := versions.service.CancelLogin("owner", versions.flowID); err != nil {
			panic(err)
		}
	})
	return versions.version, nil
}

type credentialRepository struct {
	mu           sync.Mutex
	records      map[string]credentials.Record
	getErr       error
	beforeUpsert func(credentials.Record)
	afterUpsert  func(credentials.Record)
	afterGet     func(credentials.Record)
}

type blockingCredentialDeleteRepository struct {
	*credentialRepository
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingCredentialDeleteRepository) block(id string) {
	if id != "codex:default" {
		return
	}
	r.once.Do(func() { close(r.entered) })
	<-r.release
}

func (r *blockingCredentialDeleteRepository) DeleteCredential(ctx context.Context, ownerID, id string) error {
	r.block(id)
	return r.credentialRepository.DeleteCredential(ctx, ownerID, id)
}

func (r *blockingCredentialDeleteRepository) DeleteCredentialVersion(ctx context.Context, ownerID, id string, ciphertext []byte) (bool, error) {
	r.block(id)
	return r.credentialRepository.DeleteCredentialVersion(ctx, ownerID, id, ciphertext)
}

func (r *credentialRepository) UpsertCredential(_ context.Context, record credentials.Record) error {
	if r.beforeUpsert != nil {
		r.beforeUpsert(record)
	}
	r.mu.Lock()
	r.records[record.ID] = record
	hook := r.afterUpsert
	r.mu.Unlock()
	if hook != nil {
		hook(record)
	}
	return nil
}

func (r *credentialRepository) InsertCredential(_ context.Context, record credentials.Record) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.records[record.ID]; exists {
		return false, nil
	}
	r.records[record.ID] = record
	return true, nil
}

func (r *credentialRepository) ReplaceCredentialVersion(_ context.Context, record credentials.Record, previous []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, exists := r.records[record.ID]
	if !exists || current.OwnerID != record.OwnerID || !bytes.Equal(current.Ciphertext, previous) {
		return false, nil
	}
	r.records[record.ID] = record
	return true, nil
}
func (r *credentialRepository) CredentialByID(_ context.Context, id string) (credentials.Record, error) {
	r.mu.Lock()
	if r.getErr != nil {
		err := r.getErr
		r.mu.Unlock()
		return credentials.Record{}, err
	}
	record, ok := r.records[id]
	hook := r.afterGet
	r.mu.Unlock()
	if !ok {
		return credentials.Record{}, credentials.ErrNotFound
	}
	if hook != nil {
		hook(record)
	}
	return record, nil
}
func (r *credentialRepository) ListCredentials(_ context.Context, ownerID string) ([]credentials.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var records []credentials.Record
	for _, record := range r.records {
		if record.OwnerID == ownerID {
			records = append(records, record)
		}
	}
	return records, nil
}
func (r *credentialRepository) DeleteCredential(_ context.Context, ownerID, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if record, ok := r.records[id]; ok && record.OwnerID == ownerID {
		delete(r.records, id)
	}
	return nil
}

func (r *credentialRepository) DeleteCredentialVersion(_ context.Context, ownerID, id string, ciphertext []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok || record.OwnerID != ownerID || !bytes.Equal(record.Ciphertext, ciphertext) {
		return false, nil
	}
	delete(r.records, id)
	return true, nil
}

type fakeRuntime struct {
	onClaudeCheck        func() string
	specMu               sync.Mutex
	createdSpec          appRuntime.SandboxSpec
	deleted              atomic.Int32
	statusChecks         atomic.Int32
	deleteFailures       atomic.Int32
	onRunStream          func()
	onCreate             func()
	onStatus             func()
	onAuthFile           func()
	failurePhase         string
	withoutAuthBootstrap bool
	executions           map[string]fakeManagedExecution
	transientFailures    atomic.Int32
}

type fakeManagedExecution struct {
	output       []byte
	exitCode     int
	transportErr bool
}

type agentStatusRuntime struct {
	*fakeRuntime
	status          map[string]any
	lastRequestType string
	lastRequestID   string
	onReceive       func()
}

func (r *agentStatusRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &agentStatusBridge{runtime: r}, nil
}

type agentStatusBridge struct{ runtime *agentStatusRuntime }

func (*agentStatusBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(),
		Incarnation: "owner-incarnation", Capabilities: []string{appRuntime.CapabilityCodexAuthProjectionV1, appRuntime.CapabilityCodexAuthOwnerBootstrapV1},
		Role: appRuntime.RoleLogin, SessionID: "login-flow", CodexAuthOwner: &appRuntime.CodexAuthOwnerContext{Version: 1, Generation: "generation", PrivateHome: "/home/sandbox/.codex-owner", AuthFile: "/home/sandbox/.codex-owner/auth.json"},
	}
}

func (b *agentStatusBridge) Send(_ context.Context, request any) error {
	encoded, _ := json.Marshal(request)
	var value map[string]any
	_ = json.Unmarshal(encoded, &value)
	b.runtime.lastRequestType, _ = value["type"].(string)
	b.runtime.lastRequestID, _ = value["request_id"].(string)
	return nil
}

func (b *agentStatusBridge) Receive(_ context.Context, target any) error {
	if b.runtime.onReceive != nil {
		b.runtime.onReceive()
	}
	value := map[string]any{"type": b.runtime.lastRequestType + ".result", "request_id": b.runtime.lastRequestID}
	for key, item := range b.runtime.status {
		value[key] = item
	}
	encoded, _ := json.Marshal(value)
	return json.Unmarshal(encoded, target)
}

func (*agentStatusBridge) Close() error { return nil }

func (*fakeRuntime) ResolveImage(_ context.Context, image string) (string, error) {
	return "sha256:" + image, nil
}

func (runtime *fakeRuntime) FreezeProvisioningSpec(spec appRuntime.SandboxSpec) (appRuntime.SandboxSpec, error) {
	spec.AgentRuntime = true
	return spec, spec.Validate()
}

func (runtime *fakeRuntime) EnsureSandbox(_ context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	runtime.specMu.Lock()
	runtime.createdSpec = spec.SandboxSpec
	runtime.specMu.Unlock()
	if runtime.onCreate != nil {
		runtime.onCreate()
	}
	if runtime.failurePhase == "create" {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePermanentFailure, Sandbox: appRuntime.Sandbox{SessionID: spec.SessionID, Role: spec.Role}}, errors.New("create rejected before acceptance")
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: spec.SessionID, SessionID: spec.SessionID, Role: spec.Role, OperationID: spec.OperationID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Image}}, nil
}

func (runtime *fakeRuntime) ObserveSandbox(_ context.Context, sandbox appRuntime.Sandbox, _ appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: sandbox}, nil
}

func (runtime *fakeRuntime) EnsureToolInstaller(_ context.Context, spec appRuntime.ToolInstallerSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: spec.Workspace.SessionID + "-tool", SessionID: spec.Workspace.SessionID, Role: "tool-installer"}}, nil
}

func (runtime *fakeRuntime) ObserveToolInstaller(_ context.Context, sandbox appRuntime.Sandbox, _ appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	exit := 0
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: sandbox, ExitCode: &exit}, nil
}

func (runtime *fakeRuntime) RemoveCompletedToolInstaller(_ context.Context, sandbox appRuntime.Sandbox, _ appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: sandbox}, nil
}

func (runtime *fakeRuntime) EnsureInitialStart(_ context.Context, sandbox appRuntime.Sandbox, _ appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	sandbox.Running, sandbox.EverStarted = true, true
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: sandbox}, nil
}

func (runtime *fakeRuntime) Create(_ context.Context, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	runtime.specMu.Lock()
	runtime.createdSpec = spec
	runtime.specMu.Unlock()
	if runtime.onCreate != nil {
		runtime.onCreate()
	}
	if runtime.failurePhase == "create" {
		return appRuntime.Sandbox{}, errors.New("create failed after cancellation")
	}
	return appRuntime.Sandbox{ContainerID: spec.SessionID}, nil
}

func (runtime *fakeRuntime) lastCreateSpec() appRuntime.SandboxSpec {
	runtime.specMu.Lock()
	defer runtime.specMu.Unlock()
	return runtime.createdSpec
}
func (*fakeRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
}
func (runtime *fakeRuntime) Delete(context.Context, appRuntime.Sandbox) error {
	if runtime.deleteFailures.CompareAndSwap(1, 0) {
		return errors.New("temporary Docker failure")
	}
	runtime.deleted.Add(1)
	return nil
}
func (*fakeRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return nil, nil
}
func (*fakeRuntime) PutFile(context.Context, appRuntime.Sandbox, string, []byte, int64) error {
	return nil
}
func (runtime *fakeRuntime) Run(_ context.Context, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	if len(request.Argv) == 3 && request.Argv[0] == "codex" && request.Argv[1] == "login" && request.Argv[2] == "status" {
		if runtime.onStatus != nil {
			runtime.onStatus()
		}
		if runtime.failurePhase == "status" {
			return appRuntime.RunResult{}, errors.New("status failed after cancellation")
		}
		runtime.statusChecks.Add(1)
		return appRuntime.RunResult{}, nil
	}
	if len(request.Argv) > 0 && request.Argv[0] == "cat" {
		if runtime.onAuthFile != nil {
			runtime.onAuthFile()
		}
		if runtime.failurePhase == "auth_file" {
			return appRuntime.RunResult{}, errors.New("auth file failed after cancellation")
		}
		return appRuntime.RunResult{Stdout: []byte(`{"tokens":{"access_token":"private"}}`)}, nil
	}
	return appRuntime.RunResult{}, nil
}
func (runtime *fakeRuntime) RunStream(_ context.Context, _ appRuntime.RunRequest, stdout, _ io.Writer) (appRuntime.RunResult, error) {
	_, _ = io.WriteString(stdout, "Open https://example.test/device and enter ABCD-EFGH")
	if runtime.onRunStream != nil {
		runtime.onRunStream()
	}
	return appRuntime.RunResult{}, nil
}
func (*fakeRuntime) Check(context.Context) error { return nil }

func (runtime *fakeRuntime) OpenAgent(_ context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &fakeManagedBridge{runtime: runtime, sandbox: sandbox}, nil
}

type fakeManagedBridge struct {
	runtime *fakeRuntime
	sandbox appRuntime.Sandbox
	reply   any
}

func (b *fakeManagedBridge) Identity() appRuntime.AgentIdentity {
	b.runtime.specMu.Lock()
	spec := b.runtime.createdSpec
	b.runtime.specMu.Unlock()
	generation := "generation"
	for _, entry := range spec.AgentEnvironment {
		if strings.HasPrefix(entry, "PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=") {
			generation = strings.TrimPrefix(entry, "PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=")
		}
	}
	sessionID := spec.SessionID
	if sessionID == "" {
		sessionID = b.sandbox.SessionID
	}
	identity := appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.ContractDigestForRole(appRuntime.RoleLogin), SessionID: sessionID, Role: appRuntime.RoleLogin, Incarnation: "owner-incarnation",
		Capabilities:   append(appRuntime.CurrentCapabilities(), appRuntime.CapabilityCodexAuthProjectionV1, appRuntime.CapabilityCodexAuthOwnerBootstrapV1),
		VTProfile:      appRuntime.VTProfileV1,
		ProcessProfile: &appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"},
		CodexAuthOwner: &appRuntime.CodexAuthOwnerContext{Version: 1, Generation: generation, PrivateHome: "/home/sandbox/.codex-owner", AuthFile: "/home/sandbox/.codex-owner/auth.json"},
	}
	if b.runtime.withoutAuthBootstrap {
		identity.Capabilities = identity.Capabilities[:len(identity.Capabilities)-1]
		identity.CodexAuthOwner = nil
	}
	if b.sandbox.Role == appRuntime.RoleWorkspace {
		identity.Role = appRuntime.RoleWorkspace
		identity.Contract = appRuntime.CurrentContractDigest()
		identity.CodexAuthOwner = nil
	}
	return identity
}

func (*fakeManagedBridge) Close() error { return nil }

func (b *fakeManagedBridge) Send(_ context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(encoded, &request)
	kind, _ := request["type"].(string)
	requestID, _ := request["request_id"].(string)
	id, _ := request["execution_id"].(string)
	switch kind {
	case "codex.auth.status", "codex.auth.check":
		identity := b.Identity()
		future := time.Now().UTC().Add(time.Hour)
		b.reply = map[string]any{"type": kind + ".result", "request_id": requestID, "status": map[string]any{"state": "connected", "generation": identity.CodexAuthOwner.Generation, "revision": 1, "credential_revision": 1, "checked_at": time.Now().UTC(), "last_success_at": time.Now().UTC(), "fresh_until": future, "access_expires_at": future}}
	case "codex.auth.revoke":
		b.reply = map[string]any{"type": kind + ".result", "request_id": requestID, "revoked": true}
	case "execution.start":
		argvAny, _ := request["argv"].([]any)
		argv := make([]string, 0, len(argvAny))
		for _, value := range argvAny {
			text, _ := value.(string)
			argv = append(argv, text)
		}
		execution := fakeManagedExecution{}
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "claude-connection-check.mjs") && b.runtime.onClaudeCheck != nil {
			execution.output = []byte(b.runtime.onClaudeCheck())
		} else if strings.Contains(joined, "login --device-auth") {
			execution.output = []byte("Open https://example.test/device and enter ABCD-EFGH")
			if b.runtime.onRunStream != nil {
				b.runtime.onRunStream()
			}
		} else if strings.Contains(joined, "login status") {
			b.runtime.statusChecks.Add(1)
			if b.runtime.onStatus != nil {
				b.runtime.onStatus()
			}
			if b.runtime.failurePhase == "status" {
				execution.exitCode = 1
			}
		} else if len(argv) > 0 && argv[0] == "cat" {
			execution.output = []byte(`{"tokens":{"access_token":"private"}}`)
			if b.runtime.onAuthFile != nil {
				b.runtime.onAuthFile()
			}
			if b.runtime.failurePhase == "auth_file" {
				execution.exitCode = 1
			}
			if b.runtime.failurePhase == "auth_file_transport" && b.runtime.transientFailures.CompareAndSwap(1, 0) {
				execution.transportErr = true
			}
		}
		b.runtime.specMu.Lock()
		if b.runtime.executions == nil {
			b.runtime.executions = map[string]fakeManagedExecution{}
		}
		b.runtime.executions[id] = execution
		b.runtime.specMu.Unlock()
		b.reply = map[string]any{"type": "execution.start.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "running"}}
	case "execution.subscribe":
		b.runtime.specMu.Lock()
		execution := b.runtime.executions[id]
		b.runtime.specMu.Unlock()
		if execution.transportErr {
			b.reply = map[string]any{"type": "error", "request_id": requestID, "code": "transport_eof", "message": "temporary transport failure", "retryable": false}
			break
		}
		chunks := []map[string]any{}
		if len(execution.output) > 0 {
			chunks = append(chunks, map[string]any{"cursor": 1, "stream": "stdout", "data": base64.StdEncoding.EncodeToString(execution.output)})
		}
		b.reply = map[string]any{"type": "execution.subscribe.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": map[bool]string{true: "failed", false: "succeeded"}[execution.exitCode != 0], "output_complete": true, "exit_code": execution.exitCode}, "output": map[string]any{"chunks": chunks, "has_more": false, "next_cursor": len(chunks)}}
	case "execution.cancel", "execution.inspect":
		exitCode := 130
		b.reply = map[string]any{"type": kind + ".result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "canceled", "exit_code": exitCode}}
	}
	return nil
}

func (b *fakeManagedBridge) Receive(_ context.Context, target any) error {
	encoded, _ := json.Marshal(b.reply)
	return json.Unmarshal(encoded, target)
}

// Unit fixture constructors preserve compact callers while production requires a typed catalog.
func NewService(ctx context.Context, credentialService *credentials.Service, gitlab GitLabValidator, owners OwnerSessionVersions, runtime appRuntime.SandboxRuntime, baseImage, toolImage string, logger *slog.Logger) (*Service, error) {
	return NewServiceWithMutationContext(ctx, context.Background(), credentialService, gitlab, owners, runtime, baseImage, toolImage, logger)
}
func NewServiceWithMutationContext(ctx, mutationCtx context.Context, credentialService *credentials.Service, gitlab GitLabValidator, owners OwnerSessionVersions, runtime appRuntime.SandboxRuntime, baseImage, toolImage string, logger *slog.Logger) (*Service, error) {
	return NewServiceWithCatalog(ctx, mutationCtx, credentialService, gitlab, owners, runtime, testIntegrationCatalog{}, logger)
}

type testIntegrationCatalog struct{}

func (testIntegrationCatalog) ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	base, _ := fixtureLegacyCodexBinding()
	return base, &artifact.ToolUnit{QueueKey: strings.Repeat("a", 64), InstallKey: strings.Repeat("b", 64),
		AttemptID: "fixture-codex-install", EngineID: base.EngineID, Volume: "pandbox-fixture-codex",
		ManifestSHA256: strings.Repeat("c", 64), Verification: strings.Repeat("d", 64), CodexAuthOwner: true,
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"codex"}}}, nil
}
func fixtureLegacyCodexBinding() (artifact.LocalImage, artifact.Ref) {
	return artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}, artifact.Ref{BuildKey: strings.Repeat("c", 64), Generation: 1, LocalImage: artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("b", 64), Platform: "linux/amd64"}}
}
func (testIntegrationCatalog) ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error) {
	return true, nil
}
func (testIntegrationCatalog) ConfirmArtifactUse(context.Context, artifact.Ref) (bool, error) {
	return true, nil
}
func (*fakeRuntime) VerifyLocalImage(context.Context, artifact.LocalImage) error { return nil }

type selectedCodexCatalog struct {
	testIntegrationCatalog
	unit atomic.Pointer[artifact.ToolUnit]
}

func (c *selectedCodexCatalog) ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	base, _ := fixtureLegacyCodexBinding()
	return base, c.unit.Load(), nil
}

// An older verified role image remains visible to this fixture. Fresh login
// must still wait for the selected unit and honor its own verdict.
func (*selectedCodexCatalog) ReadyForRole(context.Context, string, string) (artifact.LocalImage, artifact.Ref, error) {
	base, ref := fixtureLegacyCodexBinding()
	return base, ref, nil
}

func TestFreshCodexLoginRequiresSelectedUnit(t *testing.T) {
	for _, pending := range []bool{true, false} {
		name := "unsupported"
		if pending {
			name = "waits for selected unit"
		}
		t.Run(name, func(t *testing.T) {
			var creates atomic.Int32
			runtime := &fakeRuntime{onCreate: func() { creates.Add(1) }}
			service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
			catalog := &selectedCodexCatalog{}
			service.toolCatalog = catalog
			_, unit, _ := catalog.testIntegrationCatalog.ReadyMountedCodex(t.Context())
			if !pending {
				unit.CodexAuthOwner = false
				catalog.unit.Store(unit)
			}
			login, err := service.StartCodexLogin("owner", 1)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			if pending {
				for {
					stored, err := service.connections.load(ctx, "owner")
					if err != nil {
						t.Fatal(err)
					}
					if stored.Metadata.Retry.Reason == "codex_tool_preparing" {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatalf("login never waited for the selected unit: %+v", stored.Metadata.Retry)
					case <-time.After(time.Millisecond):
					}
				}
				if got := creates.Load(); got != 0 {
					t.Fatalf("created %d owner containers while waiting for the selected unit", got)
				}
				catalog.unit.Store(unit)
			}
			flow := waitForLoginFlowTerminal(t, ctx, service, login.ID)
			spec := runtime.lastCreateSpec()
			if pending {
				if got := creates.Load(); got != 1 {
					t.Fatalf("created %d owner containers after the selected unit arrived, want 1", got)
				}
				if flow.Status != "connected" || len(spec.ToolUnits) != 1 || !spec.ToolUnits[0].SameToolGeneration(*unit) {
					t.Fatalf("login did not mount the selected unit: %+v, %+v", flow, spec.ToolUnits)
				}
			} else if flow.Status != "failed" || flow.Reason != codexSignInUnsupported ||
				flow.Error != "The selected Codex version does not support sign-in" || creates.Load() != 0 {
				t.Fatalf("unsupported Codex did not refuse before allocation: %+v, creates=%d", flow, creates.Load())
			}
		})
	}
}

func (r *inventoryRuntime) Inspect(_ context.Context, id string) (appRuntime.Sandbox, error) {
	for _, v := range r.inventory {
		if v.ContainerID == id {
			return v, nil
		}
	}
	return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
}
func (r *inFlightCodexOwnerCreateRuntime) Inspect(_ context.Context, id string) (appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resource.ContainerID == id {
		return r.resource, nil
	}
	return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
}
func (r *visibleStoppedCodexOwnerCreateRuntime) Inspect(_ context.Context, id string) (appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resource.ContainerID == id {
		return r.resource, nil
	}
	return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
}
