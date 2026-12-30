//go:build e2e

package httpapi

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/provisioning"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	terminalDomain "github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
	"github.com/koltsovdev/pandbox/internal/tools"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	networktypes "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type e2eResourceRecovery struct {
	terminals  *terminalDomain.Service
	executions *execution.Service
}

// e2eAuthProvisioningBarrier exposes the production boundary after Docker has
// published the stopped auth-owner container and before its first start.
// Readers exercised while this call is blocked must remain observational.
type e2eAuthProvisioningBarrier struct {
	*dockerRuntime.Runtime
	reached     chan struct{}
	release     chan struct{}
	reachedOnce sync.Once
	releaseOnce sync.Once
}

func newE2EAuthProvisioningBarrier(runtime *dockerRuntime.Runtime) *e2eAuthProvisioningBarrier {
	return &e2eAuthProvisioningBarrier{Runtime: runtime, reached: make(chan struct{}), release: make(chan struct{})}
}

func (b *e2eAuthProvisioningBarrier) EnsureInitialStart(ctx context.Context, sandbox appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	if sandbox.Role == appRuntime.RoleLogin && !strings.HasPrefix(sandbox.SessionID, "login-recovery-") {
		b.reachedOnce.Do(func() { close(b.reached) })
		select {
		case <-ctx.Done():
			return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, ctx.Err()
		case <-b.release:
		}
	}
	return b.Runtime.EnsureInitialStart(ctx, sandbox, identity)
}

func (b *e2eAuthProvisioningBarrier) unblock() { b.releaseOnce.Do(func() { close(b.release) }) }

func (r e2eResourceRecovery) EnsureRecovered(ctx context.Context, record session.Record, _ int64) error {
	if err := r.terminals.RecoverSession(ctx, record); err != nil {
		return err
	}
	return r.executions.RecoverSession(ctx, record)
}

// Count the real Docker diagnostics work separately from the workload under test.
type e2eDiagnosticsRuntime struct {
	observability.Runtime
	inventories atomic.Uint64
	bridges     atomic.Uint64
}

type e2eWorkerRepository struct {
	*mongodb.Store
	profileScans atomic.Uint64
}

func (r *e2eWorkerRepository) ListDesiredEnvironmentProfiles(ctx context.Context) ([]environment.Profile, error) {
	r.profileScans.Add(1)
	profiles, err := r.Store.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		return nil, err
	}
	// This family builds explicitly requested custom profiles. The incidental
	// Default uses the API fixture's synthetic Codex/CLI catalog and cannot be
	// resolved by mise. Real Default preparation belongs to installer acceptance.
	selected := profiles[:0]
	for _, profile := range profiles {
		if profile.ID != environment.DefaultProfileID {
			selected = append(selected, profile)
		}
	}
	return selected, nil
}

func (r *e2eDiagnosticsRuntime) ListManaged(ctx context.Context) ([]appRuntime.Sandbox, error) {
	r.inventories.Add(1)
	return r.Runtime.ListManaged(ctx)
}

func (r *e2eDiagnosticsRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.bridges.Add(1)
	return r.Runtime.OpenAgent(ctx, sandbox)
}

func executionRootCompletionTargetE2E(t *testing.T, ctx context.Context, baseURL, token string, sessions *session.Service, runtime appRuntime.SandboxRuntime, profile environment.Profile) {
	t.Helper()
	create := apiRequestOneOf(t, baseURL, token, http.MethodPost, "/v1/sessions", "execution-root-target-session", map[string]any{
		"profile_id": profile.ID, "profile_revision": profile.Revision, "capabilities": []string{},
	}, http.StatusCreated, http.StatusAccepted)
	var created struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, create, &created)
	readyDeadline := time.Now().Add(90 * time.Second)
	for !created.Session.ReadyForWork {
		if time.Now().After(readyDeadline) || (created.Session.Status != session.StateProvisioning && created.Session.Status != session.StateReady) {
			t.Fatalf("execution-root target Sandbox did not become ready: %+v", created.Session)
		}
		time.Sleep(100 * time.Millisecond)
		decodeResponse(t, apiRequest(t, baseURL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID, "", nil, http.StatusOK), &created)
	}
	durable, err := sessions.Get(ctx, "owner", created.Session.ID)
	if err != nil || durable.ContainerID == "" {
		t.Fatalf("load execution-root target Sandbox identity: session=%+v error=%v", durable, err)
	}
	executionRootCompletionBackgroundServerE2E(t, ctx, baseURL, token, created.Session.ID)

	deletion := apiRequestOneOf(t, baseURL, token, http.MethodDelete, "/v1/sessions/"+created.Session.ID+"?force=true", "execution-root-target-delete", nil, http.StatusAccepted, http.StatusNoContent)
	deletion.Body.Close()
	deleteDeadline := time.Now().Add(30 * time.Second)
	for {
		decodeResponse(t, apiRequest(t, baseURL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID, "", nil, http.StatusOK), &created)
		if created.Session.Status == session.StateDeleted && !created.Session.CleanupPending {
			break
		}
		if time.Now().After(deleteDeadline) {
			t.Fatalf("execution-root target Sandbox deletion did not confirm cleanup: %+v", created.Session)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, sandbox := range mustManaged(t, ctx, runtime) {
		if sandbox.SessionID == created.Session.ID {
			t.Fatalf("execution-root target Sandbox remains managed after deletion: %+v", sandbox)
		}
	}
	if _, err := runtime.Inspect(ctx, durable.ContainerID); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		t.Fatalf("execution-root target container remains after Sandbox deletion: container=%s error=%v", durable.ContainerID, err)
	}
	t.Log("PANDBOX_EXECUTION_SANDBOX_DELETE_RETAINED_OWNER_PASS deleted=true cleanup_confirmed=true container_removed=true resource=drained_by_sandbox_removal")
}

func TestAPISandboxLifecycle(t *testing.T) {
	phaseStarted := time.Now()
	phase := func(name string) {
		t.Logf("PANDBOX_API_PHASE name=%s elapsed=%s", name, time.Since(phaseStarted).Round(time.Millisecond))
		phaseStarted = time.Now()
	}

	baseURI, image := os.Getenv("MONGO_TEST_URI"), os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	codexImage, gitLabCLIImage := os.Getenv("PANDBOX_TEST_CODEX_IMAGE"), os.Getenv("PANDBOX_TEST_GITLAB_CLI_IMAGE")
	codexAuthImage := os.Getenv("PANDBOX_TEST_CODEX_AUTH_IMAGE")
	codexLatestImage := os.Getenv("PANDBOX_TEST_CODEX_LATEST_IMAGE")
	if codexAuthImage == "" {
		codexAuthImage = codexImage
	}
	webDir, browserImage := os.Getenv("PANDBOX_TEST_WEB_DIR"), os.Getenv("PANDBOX_TEST_BROWSER_IMAGE")
	ingressImage, ingressConfig := os.Getenv("PANDBOX_TEST_INGRESS_IMAGE"), os.Getenv("PANDBOX_TEST_INGRESS_CONFIG")
	if baseURI == "" || image == "" || codexImage == "" || gitLabCLIImage == "" || webDir == "" || (browserImage == "" && os.Getenv("PANDBOX_E2E_COLD_TOOLS") != "1") || ingressImage == "" || ingressConfig == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("required lifecycle E2E environment is incomplete: MongoDB, sandbox/tool/Chromium/ingress images, built web assets, and the ingress config must all be configured")
		}
		t.Skip("MongoDB, sandbox/tool images, built web assets, and the Chromium E2E image are required")
	}
	parsed, err := url.Parse(baseURI)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_e2e_%d", time.Now().UnixNano())
	budget := 20 * time.Minute
	if os.Getenv("PANDBOX_E2E_COLD_TOOLS") == "1" {
		budget = 10*time.Minute + 30*time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	store, err := mongodb.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = store.Close(closeCtx)
	})
	installationID, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	coldTools := os.Getenv("PANDBOX_E2E_COLD_TOOLS") == "1"
	prepareCIAuthVolume(t, installationID)
	var imageOutage *serviceImageOutageProxy
	var runtime *dockerRuntime.Runtime
	if coldTools {
		// The environment family's one runtime, shared by the controller and
		// the Worker, reaches the Engine through a forwarding proxy that can
		// refuse one service image digest (environment_service_image_outage).
		imageOutage = newServiceImageOutageProxy(t)
		runtime, err = imageOutage.openRuntime(installationID)
	} else {
		runtime, err = dockerRuntime.Open(installationID, slog.Default())
	}
	if err != nil {
		t.Fatal(err)
	}
	retainedfiles.Register(t, store, installationID)
	runtime.EnableSharedChannels()
	defer runtime.Close()
	gitFixture := startPrivateGitFixture(t, ctx, image)
	credentialSource := &e2eGitCredentials{token: gitFixture.token}
	workspaceProvisioner := provisioning.Workspace{
		GitLab:      e2eGitProvider{cloneURL: gitFixture.cloneURL, blockedCloneURL: gitFixture.blockedCloneURL, host: gitFixture.host, ca: gitFixture.ca},
		Credentials: credentialSource, Runtime: runtime,
	}
	authService, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	credentialService, err := credentials.NewService(store, vault)
	if err != nil {
		t.Fatal(err)
	}
	loginBoundary := prepareProductionCodexLoginE2E(t, ctx, installationID)
	baseImageID, err := runtime.ResolveImage(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	toolConfig := tools.ServiceConfig{BaseImage: baseImageID, Platform: "linux/amd64", RecipeRevision: tools.CurrentRecipeRevision, MaxQueued: 8}
	toolCatalog, err := tools.NewCatalogService(store, toolConfig)
	if err != nil {
		t.Fatal(err)
	}
	codexRelease, glabRelease := e2eToolReleases()
	codexLatestRelease := tools.Release{ID: "codex:0.157.0", Tool: "codex", Version: "0.157.0", PublishedAt: time.Now().UTC().Add(time.Minute), SourceIdentity: "https://registry.npmjs.org/@openai/codex/-/codex-0.157.0.tgz", SourceURL: "https://registry.npmjs.org/@openai/codex/-/codex-0.157.0.tgz", Integrity: "sha512-st1R2MhP3ndngOqj2SVh1qk6ED1lpgtlDxipDUyxlKfbsna0imwU2FdTnCjohFQpVh4bR5D5m1hA05AuW2v8Xg==", CreatedAt: time.Now().UTC()}
	codexReleases := []tools.Release{codexRelease}
	codexLatest := codexRelease.Version
	if codexLatestImage != "" {
		codexReleases = append(codexReleases, codexLatestRelease)
		codexLatest = codexLatestRelease.Version
	}
	seedCoreCatalogE2E(t, ctx, store, toolConfig, "codex", codexReleases, codexLatest)
	seedCoreCatalogE2E(t, ctx, store, toolConfig, "gitlab-cli", []tools.Release{glabRelease}, glabRelease.Version)

	imageLabels := ciResourceLabels(t)
	var toolWorker *tools.Worker
	if coldTools {
		mise := tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: "/usr/local/bin/mise", CacheRoot: "/opt/pandbox/mise-cache"}}
		workerRepository := &e2eWorkerRepository{Store: store}
		workerStarted := time.Now()
		defer func() {
			t.Logf("PANDBOX_WORKER_PHASE elapsed=%s profile_scans=%d", time.Since(workerStarted).Round(time.Millisecond), workerRepository.profileScans.Load())
		}()
		// Production polls once per second. Each profile pass reads the full
		// selected catalogs; a 20 ms fixture loop adds database contention while
		// unrelated Docker workflows run, without proving another behavior.
		toolWorker, err = tools.NewWorker(workerRepository, nil, tools.BuildxBuilder{OwnerScope: installationID, ImageLabels: imageLabels}, tools.WorkerConfig{PollEvery: time.Second, BuildTimeout: 8 * time.Minute, Lease: 9 * time.Minute, MaxQueued: toolConfig.MaxQueued, Service: toolConfig, UnitVolumes: true, Mise: mise, ServiceImages: tools.ServiceImageResolver{EnsureImage: runtime.EnsureImage, EnsureCachedImage: runtime.EnsureCachedImage}, Browser: tools.PlaywrightBrowserAdapter{}})
		if err != nil {
			t.Fatal(err)
		}
	}
	var defaultProfile environment.Profile
	var loginCatalog e2eLocalToolCatalog
	if !coldTools {
		defaultProfile = seedReadyDefaultE2E(t, ctx, store, baseImageID, os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE"))
		loginCatalog = seedMountedCodexE2E(t, ctx, installationID, image, codexAuthImage)
	}
	authProvisioning := newE2EAuthProvisioningBarrier(runtime)
	defer authProvisioning.unblock()
	integrationService, err := integrations.NewServiceWithCatalog(ctx, ctx, credentialService, e2eGitProvider{}, authService, authProvisioning, loginCatalog, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := integrationService.SetCodexLoginBoundary(loginBoundary); err != nil {
		t.Fatal(err)
	}
	if err := integrationService.SetManagerGeneration(1); err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = integrationService.Shutdown(shutdownCtx)
	}()
	bootstrap, err := authService.Bootstrap(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	limited, err := authService.Login(ctx, "owner", bootstrap.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	login, err := authService.SetInitialPassword(ctx, limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := authService.CreateServiceToken(ctx, "e2e", []string{"sessions:read", "sessions:write", "executions:read", "executions:write", "terminals:read", "terminals:write", "resources:read", "repositories:read"})
	if err != nil {
		t.Fatal(err)
	}
	sessionService, err := session.NewService(store, runtime, workspaceProvisioner, toolCatalog)
	if err != nil {
		t.Fatal(err)
	}
	lifecycleController, err := session.NewController(context.Background(), 1, store, runtime, runtime, workspaceProvisioner, toolCatalog, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := sessionService.SetController(lifecycleController); err != nil {
		t.Fatal(err)
	}
	sessionService.SetEnvironmentProfiles(store)
	sessionService.SetAgentLaunchReadiness(integrationService)
	quotaManager, outputBudget := outputBudgetE2E(t, ctx, store, sessionService, runtime)
	defer quotaManager.Close()
	executionService, err := execution.NewService(store, sessionService, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	executionService.SetOutputBudget(outputBudget)
	stopProviderRecovery := startProviderRecoveryE2E(ctx, executionService)
	defer func() { stopProviderRecovery() }()
	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = executionService.Shutdown(shutdownCtx)
	}()
	conversationService := e2eConversationEngine(t, store, sessionService, executionService)
	closeConversations := &e2eCloseConversations{current: conversationService}
	terminalService, err := terminalDomain.NewService(context.Background(), store, sessionService, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)), terminalDomain.WithClosePolicy(authService), terminalDomain.WithCloseConversations(closeConversations))
	if err != nil {
		t.Fatal(err)
	}
	bindE2EConversationEngine(t, ctx, conversationService, terminalService)
	terminalService.SetAgentLaunchReadiness(integrationService)
	terminalService.SetLoginTargetResolver(integrationService)
	if err := integrationService.SetLoginTerminalService(terminalService); err != nil {
		t.Fatal(err)
	}
	integrationService.ConfigureClaude(baseImageID, store)
	integrationService.StartCoordinator()
	defer terminalService.Shutdown()
	pidHistory, err := observability.NewPIDHistory(ctx, store, "e2e-installation", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer pidHistory.Close()
	workspaceManager, err := workspaceDomain.NewManager(ctx, workspaceDomain.ServiceSource{Sessions: sessionService, Terminals: terminalService, Integrations: integrationService, PIDHistory: pidHistory}, workspaceDomain.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer workspaceManager.Close()
	terminalService.SetChangeNotifier(workspaceManager.Invalidate)
	terminalService.SetSessionChangeNotifier(workspaceManager.InvalidateSession)
	integrationService.SetChangeNotifier(workspaceManager.InvalidateIntegrations)
	credentialService.SetChangeNotifier(workspaceManager.InvalidateIntegrations)
	lifecycleController.SetChangeNotifier(func(owner string) { workspaceManager.Invalidate(owner); integrationService.NotifySessionChange(owner) })
	lifecycleController.SetResourceRecovery(e2eResourceRecovery{terminals: terminalService, executions: executionService})
	probeScope := session.EnvironmentProbeScope{InstallationID: installationID, Generation: int64(quotaManager.Generation())}
	lifecycleController.SetEnvironmentProbeScope(probeScope)
	fullAPI := os.Getenv("PANDBOX_E2E_FAMILY") == "api" && os.Getenv("PANDBOX_E2E_TARGET") == ""
	var limitCollector *resources.Service
	if coldTools || fullAPI {
		limitCollector, err = resources.NewService(store, runtime, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		runtime.ConfigureWorkspaceLimits(store, limitCollector.EngineCapacity)
	}
	lifecycleController.Start()
	defer lifecycleController.Close()
	// A second Pandbox installation can share the Docker Engine but must never
	// discover or delete this installation's containers during reconciliation.
	foreignRuntime, err := dockerRuntime.Open("ffffffffffffffffffffffffffffffff", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer foreignRuntime.Close()
	foreignLocal := e2eLocalImage(t, ctx, image)
	foreign, err := foreignRuntime.Create(ctx, appRuntime.SandboxSpec{SessionID: appRuntime.NewRequestID("foreign-e2e"), Image: foreignLocal.ImageID, LocalImage: foreignLocal, Role: appRuntime.RoleLogin})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		_ = foreignRuntime.Delete(cleanupCtx, foreign)
	}()
	if err := sessionService.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := foreignRuntime.Inspect(ctx, foreign.ContainerID); err != nil {
		t.Fatalf("foreign installation sandbox was touched by reconciliation: %v", err)
	}
	ready := NewReadiness()
	ready.SetReady(true)
	diagnostics := observability.NewRecorder(slog.New(slog.NewTextHandler(io.Discard, nil)), "e2e-installation")
	diagnosticsRuntime := &e2eDiagnosticsRuntime{Runtime: runtime}
	diagnosticCollector, err := observability.NewCollector(diagnosticsRuntime, diagnostics, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	diagnosticCollector.SetPIDHistory(pidHistory)
	// Collect at asserted boundaries, including the browser process card below.
	// Continuous sampling opens extra
	// authenticated bridges without another assertion; periodic scheduling and
	// cancellation have focused collector tests. Lifecycle observation remains
	// active independently throughout the real execution/recovery scenarios.
	if err := diagnosticCollector.Collect(ctx); err != nil {
		t.Fatalf("collect initial runtime diagnostics: %v", err)
	}
	defer func() {
		t.Logf("PANDBOX_DIAGNOSTICS_PHASE inventories=%d bridges=%d failures=%d", diagnosticsRuntime.inventories.Load(), diagnosticsRuntime.bridges.Load(), diagnostics.Snapshot().RuntimeCollectionFailures)
	}()
	handlerConfig := HandlerConfig{OutputStorage: outputBudget, Readiness: ready, Dependencies: runtime, DependencyCheckTimeout: 2 * time.Second, WebDir: webDir, Auth: authService, Repositories: repositories.NewService(e2eGitProvider{cloneURL: gitFixture.cloneURL, blockedCloneURL: gitFixture.blockedCloneURL, host: gitFixture.host, ca: gitFixture.ca}, nil), Integrations: integrationService, Tools: toolCatalog, Profiles: store, Sessions: sessionService, Executions: executionService, Terminals: terminalService, Workspace: workspaceManager, Diagnostics: diagnostics, PIDHistory: pidHistory, Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	handlerConfig.RecapDefaults = store
	if limitCollector != nil {
		handlerConfig.WorkspaceLimits = runtime
	}
	handler, err := NewHandler(handlerConfig)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := &e2eSwappableHandler{handler: handler}
	server := newSharedNetworkTestServer(t, dispatch)
	defer server.Close()
	ingressURL := startNginxIngressE2E(t, ctx, ingressImage, ingressConfig, server.URL)
	if toolWorker != nil && !coldTools {
		workerCtx, stopWorker := context.WithCancel(ctx)
		var workerWait sync.WaitGroup
		workerWait.Add(1)
		go func() {
			defer workerWait.Done()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				if err := toolWorker.BuildOne(workerCtx); err != nil && !errors.Is(err, context.Canceled) {
					t.Logf("tool worker attempt: %v", err)
				}
				select {
				case <-workerCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		defer func() { stopWorker(); workerWait.Wait() }()
	}
	if coldTools {
		definition := environment.Definition{
			Tools: []environment.ToolChoice{
				{ID: "github-cli", Selector: environment.Selector{Kind: environment.SelectExact, Version: "2.105.0"}},
				{ID: "go", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1.19.13"}},
				{ID: "node", Selector: environment.Selector{Kind: environment.SelectExact, Version: "22.23.3"}},
				{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.172.0"}},
			},
			Services: []environment.ServiceChoice{
				{ID: "mongo", Selector: environment.Selector{Kind: environment.SelectExact, Version: "4.4.29"}, MongoMode: "standalone"},
				{ID: "postgres", Selector: environment.Selector{Kind: environment.SelectExact, Version: "14.24"}},
				{ID: "redis", Selector: environment.Selector{Kind: environment.SelectExact, Version: "7.4.6"}},
			},
			Browser: &environment.BrowserChoice{ID: "playwright-chromium", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1.63.0"}},
		}
		runEnvironmentProfileDockerE2E(t, ctx, server.URL, token, login.Token, store, sessionService, runtime, toolWorker, definition, gitFixture, quotaManager, limitCollector, imageOutage)
		return
	}
	phase("fixture_setup")
	if os.Getenv("PANDBOX_E2E_TARGET") == "execution-root" {
		t.Run("execution_root_completion_background_server", func(t *testing.T) {
			executionRootCompletionTargetE2E(t, ctx, server.URL, token, sessionService, runtime, defaultProfile)
		})
		return
	}

	diagnosticsResponse := apiRequest(t, server.URL, token, http.MethodGet, "/v1/diagnostics", "", nil, http.StatusOK)
	var diagnosticsPayload struct {
		Diagnostics observability.Snapshot `json:"diagnostics"`
	}
	decodeResponse(t, diagnosticsResponse, &diagnosticsPayload)
	if diagnosticsPayload.Diagnostics.CapturedAt.IsZero() {
		t.Fatal("diagnostics response has no capture time")
	}
	t.Run("codex_disposable_cleanup_recovery", func(t *testing.T) {
		runCodexDisposableCleanupE2E(t, ctx, runtime, installationID, image, store)
	})
	t.Run("incompatible_codex_owner_recovery", func(t *testing.T) {
		runIncompatibleCodexOwnerRecoveryE2E(t, ctx, store, runtime, credentialService, integrationService, installationID, login.Owner.ID, image)
	})
	phase("owner_recovery")
	loginResponse := ownerAPIRequest(t, server.URL, login.Token, http.MethodPost, "/api/v1/integrations/codex/login", http.StatusAccepted)
	var codexLogin struct {
		Login integrations.LoginFlow `json:"login"`
	}
	decodeResponse(t, loginResponse, &codexLogin)
	select {
	case <-authProvisioning.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("Codex auth owner did not reach the stopped-container provisioning boundary")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if err := integrationService.Disconnect(cleanup, login.Owner.ID, "codex"); err != nil {
			t.Errorf("disconnect the fixture login before removing its unit: %v", err)
		}
	}()
	var stoppedOwner appRuntime.Sandbox
	managedAtBoundary, err := runtime.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range managedAtBoundary {
		if candidate.SessionID == "login-"+codexLogin.Login.ID && candidate.Role == appRuntime.RoleLogin {
			stoppedOwner = candidate
		}
	}
	if stoppedOwner.ContainerID == "" || stoppedOwner.Running {
		t.Fatalf("auth owner is not visible and stopped at provisioning boundary: %+v", stoppedOwner)
	}
	boundaryStatus := ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations", http.StatusOK)
	var boundaryIntegrations struct {
		Integrations integrations.Status `json:"integrations"`
	}
	decodeResponse(t, boundaryStatus, &boundaryIntegrations)
	if boundaryIntegrations.Integrations.Codex.State != "checking" {
		t.Fatalf("integration read mutated or misreported provisioning: %+v", boundaryIntegrations.Integrations.Codex)
	}
	boundaryFlow := ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations/codex/login/"+codexLogin.Login.ID, http.StatusOK)
	decodeResponse(t, boundaryFlow, &codexLogin)
	workspaceSubscription, err := workspaceManager.Subscribe(ctx, "owner")
	if err != nil {
		t.Fatalf("subscribe to Workspace at auth-owner boundary: %v", err)
	}
	if _, err := workspaceSubscription.Next(ctx); err != nil {
		workspaceSubscription.Close()
		t.Fatalf("read Workspace snapshot at auth-owner boundary: %v", err)
	}
	workspaceSubscription.Close()
	stillStopped, err := runtime.Inspect(ctx, stoppedOwner.ContainerID)
	if err != nil || stillStopped.ContainerID != stoppedOwner.ContainerID || stillStopped.Running {
		t.Fatalf("read path changed stopped auth owner: before=%+v after=%+v err=%v", stoppedOwner, stillStopped, err)
	}
	authProvisioning.unblock()
	runBrowserCodexLoginE2E(t, ctx, browserImage, ingressURL, login.Token)
	t.Run("browser_mfa_recovery", func(t *testing.T) { runMFABrowserRecovery(t, ctx, webDir, browserImage) })
	currentLogin := ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations/codex/login/current", http.StatusOK)
	decodeResponse(t, currentLogin, &codexLogin)
	loginDeadline := time.Now().Add(90 * time.Second)
	for codexLogin.Login.Status != "connected" {
		if codexLogin.Login.Status == "failed" || codexLogin.Login.Status == "canceled" || time.Now().After(loginDeadline) {
			t.Fatalf("production Codex first login did not connect: %+v", codexLogin.Login)
		}
		time.Sleep(100 * time.Millisecond)
		response := ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations/codex/login/"+codexLogin.Login.ID, http.StatusOK)
		decodeResponse(t, response, &codexLogin)
	}
	loginBoundary.mu.Lock()
	startedOwnerID := loginBoundary.containerID
	startedOwners := append([]string(nil), loginBoundary.containerIDs...)
	loginBoundary.mu.Unlock()
	if startedOwnerID == "" || !slices.Contains(startedOwners, stoppedOwner.ContainerID) {
		t.Fatalf("provisioning did not preserve the first auth-owner identity: stopped=%s started=%v", stoppedOwner.ContainerID, startedOwners)
	}
	var connectedIntegration struct {
		Integrations integrations.Status `json:"integrations"`
	}
	readinessDeadline := time.Now().Add(30 * time.Second)
	for {
		integrationResponse := ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations", http.StatusOK)
		decodeResponse(t, integrationResponse, &connectedIntegration)
		if connectedIntegration.Integrations.Codex.State == "connected" {
			break
		}
		if connectedIntegration.Integrations.Codex.State == "reconnect_required" || time.Now().After(readinessDeadline) {
			t.Fatalf("production Codex first login readiness = %+v", connectedIntegration.Integrations.Codex)
		}
		time.Sleep(100 * time.Millisecond)
	}

	phase("codex_login")
	if family := os.Getenv("PANDBOX_E2E_FAMILY"); (family == "" || family == "api") && os.Getenv("PANDBOX_E2E_TARGET") == "" {
		t.Run("mattermost_room", func(t *testing.T) {
			runMattermostSandboxE2E(t, ctx, handlerConfig, mattermost.Dependencies{
				Credentials: credentialService, Links: store, Conversations: conversationService,
				Closer: terminalService, CloseOps: store, Profiles: store, Repositories: handlerConfig.Repositories,
				RepositoryHistory: sessionService,
				Integrations:      integrationService.Status, Changed: workspaceManager.Invalidate,
			}, store, sessionService, runtime, defaultProfile)
			t.Run("stock_messenger", runMattermostStockMessenger)
		})
	}
	createRequest := map[string]any{
		"repository_id": "42", "profile_id": defaultProfile.ID, "profile_revision": defaultProfile.Revision, "capabilities": []string{"codex", "gitlab"},
		"initial_terminal": map[string]any{"operation_id": "initial-terminal-e2e", "title": "Terminal", "argv": []string{"/bin/bash", "--noprofile", "--norc", "-i"}, "working_dir": "/workspace/repo", "environment": []string{}},
	}
	sessionResponse := apiRequestOneOf(t, server.URL, token, http.MethodPost, "/v1/sessions", "session-create", createRequest, http.StatusCreated, http.StatusAccepted)
	var created struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, sessionResponse, &created)
	// Codex 0.157+ performs workspace-routing discovery during TUI bootstrap.
	// The external authorization fixture used by the owner lives in a different
	// container/network namespace, so expose the same simulated external API in
	// this consumer before Chromium starts the real Codex binary. Credentials
	// still arrive exclusively through the production read-only projection.
	//
	// A cold worker may still be publishing the exact Codex artifact after the
	// accepted Session has acquired a container. Wait for the durable Ready
	// boundary before installing the routing fixture: production provisioning
	// owns config.toml until then and may otherwise overwrite this test-owned
	// endpoint after the readiness probe has already succeeded.
	consumerReadyBudget := 90 * time.Second
	if coldTools {
		// The cold family intentionally builds and behaviorally verifies both
		// exact tool artifacts before production provisioning may publish Ready.
		// Keep that work bounded without applying the warm-artifact latency budget.
		consumerReadyBudget = 4 * time.Minute
	}
	consumerDeadline := time.Now().Add(consumerReadyBudget)
	var lastConsumerRoutingErr error
	for {
		durable, durableErr := sessionService.Get(ctx, "owner", created.Session.ID)
		if durableErr == nil && durable.Status == session.StateReady && durable.ContainerID != "" {
			if prepareErr := loginBoundary.PrepareConsumerRouting(ctx, runtime, runtime, appRuntime.Sandbox{
				ContainerID:        durable.ContainerID,
				SessionID:          durable.ID,
				Role:               appRuntime.RoleWorkspace,
				RuntimeIncarnation: durable.RuntimeIncarnation,
			}); prepareErr == nil {
				break
			} else {
				lastConsumerRoutingErr = prepareErr
			}
		}
		if time.Now().After(consumerDeadline) {
			t.Fatalf("consumer routing fixture did not become ready: durable=%+v read_err=%v prepare_err=%v", durable, durableErr, lastConsumerRoutingErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The browser process card needs a real sample after the Sandbox exists.
	// The initial collection above precedes creation and cannot populate it.
	if err := diagnosticCollector.Collect(ctx); err != nil {
		t.Fatalf("collect browser Sandbox diagnostics: %v", err)
	}
	// The browser restores the accepted operation through controller pin,
	// initial Tab and Chromium display-ready. The extended suite additionally
	// starts with no artifacts and covers Worker publication in this same flow.
	// The browser uses Terminal while the external consumer owns a different
	// headless Sandbox and managed executions. Overlap their existing work in
	// this fixture, including the browser's real 60-second reconnect grace.
	// Join both before mutating credentials or opening subsequent Go clients.
	// The addressed consumer target omits this unrelated Chromium journey.
	targetedHeadlessConsumer := os.Getenv("PANDBOX_E2E_TARGET") == "headless-consumer"
	browserSessionID := created.Session.ID
	var browserDone chan struct{}
	var stopBrowser context.CancelFunc
	if !targetedHeadlessConsumer {
		browserCtx, stop := context.WithCancel(ctx)
		stopBrowser = stop
		browserDone = make(chan struct{})
		go func() {
			defer close(browserDone)
			t.Run("browser_terminal", func(t *testing.T) {
				runBrowserTerminalE2E(t, browserCtx, browserImage, ingressURL, login.Token, browserSessionID, "session-create", "initial-terminal-e2e")
			})
		}()
		defer func() { stopBrowser(); <-browserDone }()
	}
	if created.Session.Status == session.StateProvisioning {
		deadline := time.Now().Add(90 * time.Second)
		for created.Session.Status == session.StateProvisioning {
			if time.Now().After(deadline) {
				t.Fatalf("accepted session did not become ready: %+v", created.Session)
			}
			time.Sleep(100 * time.Millisecond)
			response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID, "", nil, http.StatusOK)
			decodeResponse(t, response, &created)
		}
	}
	if created.Session.Status != session.StateReady {
		t.Fatalf("created session = %+v", created.Session)
	}
	if os.Getenv("PANDBOX_TEST_EXTERNAL_API_CONSUMER") != "" {
		t.Run("external_headless_consumer", func(t *testing.T) {
			// The consumer also proves a read-only control execution beside a live
			// reviewer. Keep earlier/later capacity-one acceptance unchanged.
			// Its execution service log (provider monitor, stream and fanout) is
			// kept as a CI artifact when this subtest fails (1255 B10).
			executionLog := newFailureLog(t, "core-execution")
			// The consumer's conversation runs on an engine of the current
			// execution service, wired as in the Manager: the engine's close
			// fence is the terminal service, a sandbox close stops the
			// engine's conversation, and the API serves the engine.
			var consumerConversations *conversation.Service
			serveConversations := true
			reconfigure := func(limit int) error {
				stopProviderRecovery()
				shutdown, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				if err := executionService.Shutdown(shutdown); err != nil {
					return err
				}
				replacement, err := execution.NewService(store, sessionService, runtime, limit, executionLog)
				if err != nil {
					return err
				}
				replacement.SetOutputBudget(outputBudget)
				executionService = replacement
				stopProviderRecovery = startProviderRecoveryE2E(ctx, replacement)
				lifecycleController.SetResourceRecovery(e2eResourceRecovery{terminals: terminalService, executions: replacement})
				if err := replacement.Reconcile(ctx); err != nil {
					return err
				}
				if consumerConversations != nil {
					consumerConversations.Close()
					consumerConversations = nil
				}
				closeConversations.replace(conversationService)
				handlerConfig.Conversations = nil
				if serveConversations {
					engine := conversation.NewService(store, sessionService, replacement, slog.New(slog.NewTextHandler(io.Discard, nil)))
					engine.SetSessionFence(terminalService)
					recovery, stopRecovery := context.WithTimeout(ctx, 30*time.Second)
					err := engine.Recover(recovery)
					stopRecovery()
					if err != nil {
						engine.Close()
						return err
					}
					consumerConversations = engine
					closeConversations.replace(engine)
					handlerConfig.Conversations = engine
				}
				handlerConfig.Executions = replacement
				next, err := NewHandler(handlerConfig)
				if err == nil {
					dispatch.replace(next)
				}
				return err
			}
			if err := reconfigure(2); err != nil {
				t.Fatal(err)
			}
			defer func() {
				// The later phases run as before: no conversation API, and the
				// terminal service closes through the first engine.
				serveConversations = false
				if err := reconfigure(1); err != nil {
					t.Error(err)
				}
				if consumerConversations != nil { // the reconfiguration failed before it
					consumerConversations.Close()
				}
			}()
			// The unified gate requires the Manager's saved connection as well as
			// the native credential projection used by the real consumer CLI.
			if err := integrationService.ConnectClaude(ctx, "owner", "pandbox-consumer-fixture"); err != nil {
				t.Fatal(err)
			}
			runExternalAPIConsumer(t, ctx, server.URL, token, store, sessionService, runtime, loginBoundary, reconfigure)
		})
		if _, err := foreignRuntime.Inspect(ctx, foreign.ContainerID); err != nil {
			t.Fatalf("external consumer touched foreign installation: %v", err)
		}
	}
	if targetedHeadlessConsumer {
		phase("headless_consumer_complete")
		return
	}
	<-browserDone
	stopBrowser()
	if t.Failed() {
		t.FailNow()
	}
	afterIngress, err := store.TerminalByOperation(ctx, created.Session.ID, "initial-terminal-e2e")
	if err != nil || afterIngress.PayloadPID < 1 {
		t.Fatalf("terminal process identity was not preserved after rejected ingress preparation: terminal=%+v err=%v", afterIngress, err)
	}
	phase("browser_and_external_consumer")
	t.Run("claude_check_connection_lifecycle", func(t *testing.T) {
		workspaces := &checkLifecycleFixture{Service: sessionService, runtime: runtime, docker: loginBoundary.docker, created: make(chan session.Record, 1)}
		check := checkConnectionScenario{origin: server.URL, ownerToken: login.Token, integrations: integrationService, workspaces: workspaces}
		check.configure(store, baseImageID)
		check.run(t, ctx)
	})
	if t.Failed() {
		t.FailNow()
	}
	// The public API deliberately redacts container and provisioning identity.
	// Load the durable server-side record before exercising the internal runtime
	// bridge so this E2E follows the same full-identity contract as production.
	durableSession, err := sessionService.Get(ctx, "owner", created.Session.ID)
	if err != nil {
		t.Fatalf("load durable session identity: %v", err)
	}
	if durableSession.ProfileID != defaultProfile.ID || durableSession.Environment == nil || durableSession.Environment.EnvironmentFingerprint != defaultProfile.Ready.EnvironmentFingerprint || len(durableSession.Tools) != 3 {
		t.Fatalf("profile environment was not frozen: session=%+v profile=%+v", durableSession, defaultProfile)
	}
	for _, selected := range durableSession.Tools {
		if selected.Name == "codex" && (selected.RequestedVersion != tools.Latest || selected.Version != "0.157.0") {
			t.Fatalf("Codex Latest was not frozen: %+v", selected)
		}
	}
	retryResponse := apiRequestOneOf(t, server.URL, token, http.MethodPost, "/v1/sessions", "session-create", createRequest, http.StatusOK, http.StatusCreated, http.StatusAccepted)
	var retried struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, retryResponse, &retried)
	if retried.Session.ID != created.Session.ID || retried.Session.Environment == nil || retried.Session.Environment.EnvironmentFingerprint != durableSession.Environment.EnvironmentFingerprint {
		t.Fatalf("idempotent Create changed frozen profile: first=%+v retry=%+v", durableSession, retried.Session)
	}
	expectedCodexVersion := ""
	for _, selected := range durableSession.Tools {
		if selected.Name == "codex" {
			expectedCodexVersion = selected.Version
			break
		}
	}
	if expectedCodexVersion == "" {
		t.Fatal("durable Sandbox is missing its frozen Codex selection")
	}
	cloned, err := appRuntime.RunManaged(ctx, runtime, durableSession.RuntimeIdentity(), appRuntime.RunRequest{
		Argv: []string{"/bin/sh", "-ceux", `test "$HOME" = /home/sandbox
test "$USER" = sandbox
test "$XDG_CONFIG_HOME" = /home/sandbox/.config
test -z "${PANDBOX_INSTALLATION_ID:-}"
test "$(cat README.md)" = private-clone-ok
test "$(git rev-parse --is-inside-work-tree)" = true
test -n "$(git rev-parse HEAD)"
command -v glab >/dev/null
codex --version | grep -F "$E2E_EXPECTED_CODEX_VERSION" >/dev/null
glab --version | grep -F '1.116.0' >/dev/null
test "$(bash -lc 'command -v glab')" = /opt/pandbox/tools/bin/glab
test "$(bash -lc 'bash -lc '\''command -v glab'\''')" = /opt/pandbox/tools/bin/glab
test "$(bash -lc 'case ":$PATH:" in *:/opt/pandbox/tools/bin:*) printf yes;; esac')" = yes
test "$(bash -lc '. /etc/profile.d/pandbox-tools.sh; . /etc/profile.d/pandbox-tools.sh; printf %s "$PATH"' | tr : '\n' | grep -cx /opt/pandbox/tools/bin)" = 1
test "$(id -u):$(id -g)" = 1000:1000
for credential in "$HOME/.netrc" "$HOME/.gitconfig" "$HOME/.config/glab-cli/config.yml"; do
  test "$(stat -c %u:%g "$credential")" = 1000:1000
  test "$(stat -c %a "$credential")" = 600
done
author=$(git var GIT_AUTHOR_IDENT)
test "${author% * *}" = 'Pandbox Agent <agent@pandbox.invalid>'
committer=$(git var GIT_COMMITTER_IDENT)
test "${committer% * *}" = 'Pandbox Agent <agent@pandbox.invalid>'
git config user.email repo@example.invalid
test "$(git var GIT_AUTHOR_IDENT | cut -d '>' -f 1)" = 'Pandbox Agent <repo@example.invalid'
git config --unset user.email
test "$(git config --get-all remote.origin.fetch)" = '+refs/heads/*:refs/remotes/origin/*'
git rev-parse --verify -q refs/remotes/origin/handoff/e2e >/dev/null
printf authenticated-clone-ok`},
		WorkingDir: "/workspace/repo", Environment: []string{"E2E_EXPECTED_CODEX_VERSION=" + expectedCodexVersion}, Timeout: 15 * time.Second,
	})
	if err != nil || cloned.ExitCode != 0 || string(cloned.Stdout) != "authenticated-clone-ok" {
		t.Fatalf("authenticated private clone context = %+v, %v; stderr=%s", cloned, err, cloned.Stderr)
	}
	t.Run("identity_only_repository", func(t *testing.T) {
		checkIdentityOnlyRepository(t, ctx, server.URL, token, gitFixture.cloneURL, defaultProfile, sessionService, runtime)
	})
	credentialSource.set("wrong-token")
	rejectedResponse := apiRequestOneOf(t, server.URL, token, http.MethodPost, "/v1/sessions", "private-auth-rejected", map[string]any{
		"repository_id": "42", "profile_id": defaultProfile.ID, "profile_revision": defaultProfile.Revision, "capabilities": []string{"gitlab"},
	}, http.StatusCreated, http.StatusAccepted, http.StatusServiceUnavailable)
	var rejected struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, rejectedResponse, &rejected)
	authDeadline := time.Now().Add(30 * time.Second)
	for rejected.Session.Status == session.StateProvisioning && time.Now().Before(authDeadline) {
		time.Sleep(100 * time.Millisecond)
		response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+rejected.Session.ID, "", nil, http.StatusOK)
		decodeResponse(t, response, &rejected)
	}
	credentialSource.set(gitFixture.token)
	if rejected.Session.Status != session.StateFailed || strings.Contains(rejected.Session.Failure, gitFixture.token) || strings.Contains(rejected.Session.Failure, "wrong-token") {
		t.Fatalf("invalid private Git credential result = %+v", rejected.Session)
	}
	rejectedDurableSession, err := sessionService.Get(ctx, "owner", rejected.Session.ID)
	if err != nil {
		t.Fatalf("load rejected durable session identity: %v", err)
	}
	t.Cleanup(func() {
		if rejectedDurableSession.ContainerID == "" {
			return
		}
		cleanupCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		_ = runtime.Delete(cleanupCtx, rejectedDurableSession.RuntimeIdentity())
	})
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		managed, listErr := runtime.ListManaged(cleanupCtx)
		if listErr != nil {
			t.Errorf("list managed sandboxes during cleanup: %v", listErr)
			return
		}
		for _, sandbox := range managed {
			if sandbox.SessionID == created.Session.ID {
				if deleteErr := runtime.Delete(cleanupCtx, sandbox); deleteErr != nil {
					t.Errorf("delete E2E sandbox during cleanup: %v", deleteErr)
				}
			}
		}
	})
	terminalResponse := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID+"/terminals?include_closed=false", "", nil, http.StatusOK)
	var opened struct {
		Terminals []terminalDomain.Record `json:"terminals"`
	}
	decodeResponse(t, terminalResponse, &opened)
	if len(opened.Terminals) != 1 {
		t.Fatalf("durable initial terminal was not created exactly once: %+v", opened.Terminals)
	}
	initialTerminal := opened.Terminals[0]
	durableInitial, err := store.TerminalByOperation(ctx, created.Session.ID, "initial-terminal-e2e")
	if err != nil || durableInitial.ID != initialTerminal.ID {
		t.Fatalf("initial terminal operation does not resolve to the public terminal: durable=%+v public=%+v err=%v", durableInitial, initialTerminal, err)
	}
	goTerminalClientID := "e2e-go-controller"
	terminalURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/" + initialTerminal.ID + "/attach?client_id=" + goTerminalClientID + "&intent=attach&access=control"
	terminalSocket, _, err := websocket.Dial(ctx, terminalURL, &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{auth.SessionCookieName + "=" + login.Token}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	waitTerminalReady(t, ctx, terminalSocket, "terminal-armed")
	runningTerminal := waitTerminalStatus(t, ctx, server.URL, token, initialTerminal.ID, terminalDomain.StateRunning)
	secondResponse := apiRequest(t, server.URL, token, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/terminals", "terminal-open-second", map[string]any{"title": "Terminal 2", "columns": 90, "rows": 28}, http.StatusCreated)
	var second struct {
		Terminal terminalDomain.Record `json:"terminal"`
	}
	decodeResponse(t, secondResponse, &second)
	if second.Terminal.ID == initialTerminal.ID {
		t.Fatal("two tab creation returned the same terminal resource")
	}
	secondURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/" + second.Terminal.ID + "/attach?client_id=e2e-second-controller&intent=attach&access=control"
	secondSocket, _, err := websocket.Dial(ctx, secondURL, &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{auth.SessionCookieName + "=" + login.Token}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	waitTerminalReady(t, ctx, secondSocket, "")
	if err := secondSocket.Write(ctx, websocket.MessageBinary, []byte("export PANDBOX_SECOND_TAB=isolated\nprintf 'second-tab-ok\\n'\n")); err != nil {
		t.Fatal(err)
	}
	waitTerminalText(t, ctx, secondSocket, "second-tab-ok")
	runningSecond := waitTerminalStatus(t, ctx, server.URL, token, second.Terminal.ID, terminalDomain.StateRunning)
	// The credential rejection is already asserted above. Explicit user
	// deletion wins over either retention or provisioning cleanup; collect
	// only after the production lifecycle confirms the complete deletion.
	rejectedDelete := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+rejected.Session.ID+"?force=true", "rejected-workspace-cleanup", nil, http.StatusAccepted, http.StatusNoContent)
	rejectedDelete.Body.Close()
	cleanupDeadline := time.Now().Add(30 * time.Second)
	for {
		current, loadErr := sessionService.Get(ctx, "owner", rejected.Session.ID)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if current.Status == session.StateDeleted && !current.CleanupPending {
			break
		}
		if time.Now().After(cleanupDeadline) {
			t.Fatalf("rejected workspace deletion unconfirmed: state=%s cleanup_pending=%t", current.Status, current.CleanupPending)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if rejectedDurableSession.ContainerID != "" {
		if _, inspectErr := runtime.Inspect(ctx, rejectedDurableSession.ContainerID); !errors.Is(inspectErr, appRuntime.ErrSandboxContainerMissing) {
			t.Fatal("failed workspace runtime survived confirmed cleanup", inspectErr)
		}
	}
	inventory, inventoryErr := runtime.ListManaged(ctx)
	if inventoryErr != nil {
		t.Fatal(inventoryErr)
	}
	authOwners, workspaces := 0, 0
	for _, sandbox := range inventory {
		if sandbox.SessionID == rejected.Session.ID {
			t.Fatal("failed workspace remains in runtime inventory")
		}
		if sandbox.Running && sandbox.Role == appRuntime.RoleLogin {
			authOwners++
		}
		if sandbox.Running && sandbox.ContainerID == durableSession.ContainerID {
			workspaces++
		}
	}
	if authOwners != 1 || workspaces != 1 {
		t.Fatalf("surviving runtimes: auth owners=%d ready workspaces=%d", authOwners, workspaces)
	}
	t.Run("statistics_docker_counters", func(t *testing.T) {
		discoverCtx, stopDiscovery := context.WithTimeout(ctx, 3*time.Second)
		inventory, err := runtime.DiscoverResources(discoverCtx)
		stopDiscovery()
		if err != nil || inventory.CPUs <= 0 || inventory.MemoryBytes <= 0 {
			t.Fatalf("discover Engine capacity: CPUs=%d RAM=%d error=%v", inventory.CPUs, inventory.MemoryBytes, err)
		}
		if !slices.ContainsFunc(inventory.Containers, func(container appRuntime.ResourceContainer) bool {
			return container.ID == durableSession.ContainerID && container.SessionID == durableSession.ID
		}) {
			t.Fatal("expected the running workspace in the Engine inventory")
		}
		var previous appRuntime.ResourceCounters
		for range 2 {
			statsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			started := time.Now()
			counters, err := runtime.ReadResourceCounters(statsCtx, durableSession.ContainerID)
			cancel()
			if err != nil || !counters.HasCPU || counters.MemoryBytes == nil || !counters.ReadAt.After(previous.ReadAt) || counters.CPUTime < previous.CPUTime {
				t.Fatalf("Docker one-shot CPU/RAM counters: value=%+v previous=%+v error=%v", counters, previous, err)
			}
			t.Logf("Docker one-shot stats returned in %s", time.Since(started))
			previous = counters
		}
	})
	if err := diagnosticCollector.Collect(ctx); err != nil {
		t.Fatalf("collect live runtime diagnostics: %v", err)
	}
	liveDiagnostics := diagnostics.Snapshot()
	// Only the confirmed surviving auth owner and ready workspace are sampled.
	if liveDiagnostics.RuntimeIncarnations != 2 || liveDiagnostics.Runtime.ActiveTerminals != 2 || liveDiagnostics.AuditEventsTotal == 0 {
		if inventory, inventoryErr := runtime.ListManaged(ctx); inventoryErr == nil {
			for _, sandbox := range inventory {
				t.Logf("diagnostics inventory: session=%s role=%s running=%t contract=%s", sandbox.SessionID, sandbox.Role, sandbox.Running, sandbox.RuntimeContract)
			}
		}
		t.Fatalf("live runtime diagnostics were not collected: %+v", liveDiagnostics)
	}
	encodedDiagnostics, err := json.Marshal(liveDiagnostics)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encodedDiagnostics, []byte(gitFixture.token)) || bytes.Contains(encodedDiagnostics, []byte("wrong-token")) {
		t.Fatalf("runtime diagnostics exposed Git credentials: %s", encodedDiagnostics)
	}
	phase("clone_credentials_and_terminals")
	restartAcceptedAt := time.Now().UTC().Truncate(time.Millisecond)
	restartDeadlineAt := restartAcceptedAt.Add(10 * time.Minute)
	restartExecutionResponse := apiRequest(t, server.URL, token, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/executions", "survive-manager-restart", map[string]any{
		"accepted_at": restartAcceptedAt, "deadline_at": restartDeadlineAt, "policy_revision": "interactive-v1",
		"argv": []string{"sh", "-c", "printf 'started\\n' >> /workspace/attachments/restart-starts; while [ ! -f /workspace/repo/release-recovered-execution ]; do printf 'restart-live\\n'; sleep 0.02; done; printf restart-ok"}, "working_dir": "/workspace/repo", "environment": []string{},
	}, http.StatusAccepted)
	var restartExecution struct {
		Execution execution.Record `json:"execution"`
	}
	decodeResponse(t, restartExecutionResponse, &restartExecution)
	restartCursor := readOneOutputCursorE2E(t, ctx, server.URL, token, restartExecution.Execution.ID)
	terminalSocket.CloseNow()
	secondSocket.CloseNow()
	stopProviderRecovery()
	shutdownCtx, stopOldServices := context.WithTimeout(ctx, 10*time.Second)
	if err := executionService.Shutdown(shutdownCtx); err != nil {
		stopOldServices()
		t.Fatalf("detach execution subscriptions for manager restart: %v", err)
	}
	stopOldServices()
	conversationService.Close()
	terminalService.Shutdown()
	server.Close()

	// The shared-quota/stalled-reader case keeps one execution active in each
	// of two Sandboxes. Earlier and dedicated capacity-one proofs remain intact.
	recoveredExecutionService, err := execution.NewService(store, sessionService, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	outputBudget, err = quotaManager.OutputBudget(store, sessionService, runtime, installation.DefaultExecutionOutputStorageLimit)
	if err != nil {
		t.Fatal(err)
	}
	recoveredExecutionService.SetOutputBudget(outputBudget)
	stopProviderRecovery = startProviderRecoveryE2E(ctx, recoveredExecutionService)

	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		stopProviderRecovery()
		_ = recoveredExecutionService.Shutdown(shutdownCtx)
	}()
	recoveredConversationService := e2eConversationEngine(t, store, sessionService, recoveredExecutionService)
	recoveredTerminalService, err := terminalDomain.NewService(context.Background(), store, sessionService, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)), terminalDomain.WithClosePolicy(authService), terminalDomain.WithCloseConversations(recoveredConversationService))
	if err != nil {
		t.Fatal(err)
	}
	bindE2EConversationEngine(t, ctx, recoveredConversationService, recoveredTerminalService)
	defer recoveredTerminalService.Shutdown()
	lifecycleController.SetResourceRecovery(e2eResourceRecovery{terminals: recoveredTerminalService, executions: recoveredExecutionService})
	if err := recoveredTerminalService.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile terminal after manager restart: %v", err)
	}
	if err := recoveredExecutionService.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile execution after manager restart: %v", err)
	}
	recoveredHandler, err := NewHandler(HandlerConfig{OutputStorage: outputBudget, Readiness: ready, Dependencies: runtime, DependencyCheckTimeout: 2 * time.Second, Auth: authService, Sessions: sessionService, Executions: recoveredExecutionService, Terminals: recoveredTerminalService, WorkspaceLimits: handlerConfig.WorkspaceLimits, Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))})
	if err != nil {
		t.Fatal(err)
	}
	stalledAttachmentDone := make(chan struct{}, 1)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Pandbox-Test-Stalled") == "1" {
			defer func() {
				select {
				case stalledAttachmentDone <- struct{}{}:
				default:
				}
			}()
		}
		recoveredHandler.ServeHTTP(w, r)
	}))
	defer server.Close()
	persistedSession, err := sessionService.Get(ctx, "owner", created.Session.ID)
	if err != nil {
		t.Fatalf("load session after terminal disconnect: %v", err)
	}
	if persistedSession.Status != session.StateReady {
		t.Fatalf("persistent terminal changed session lifecycle: %+v", persistedSession)
	}
	currentTerminalResponse := apiRequest(t, server.URL, token, http.MethodGet, "/v1/terminals/"+initialTerminal.ID, "", nil, http.StatusOK)
	var recoveredTerminal struct {
		Terminal terminalDomain.Record `json:"terminal"`
	}
	decodeResponse(t, currentTerminalResponse, &recoveredTerminal)
	if recoveredTerminal.Terminal.ID != runningTerminal.ID || recoveredTerminal.Terminal.PayloadPID != runningTerminal.PayloadPID || recoveredTerminal.Terminal.RuntimeIncarnation != runningTerminal.RuntimeIncarnation {
		t.Fatalf("terminal identity changed across manager restart: before=%+v after=%+v", runningTerminal, recoveredTerminal.Terminal)
	}
	secondTerminalResponse := apiRequest(t, server.URL, token, http.MethodGet, "/v1/terminals/"+second.Terminal.ID, "", nil, http.StatusOK)
	var recoveredSecond struct {
		Terminal terminalDomain.Record `json:"terminal"`
	}
	decodeResponse(t, secondTerminalResponse, &recoveredSecond)
	if recoveredSecond.Terminal.ID != runningSecond.ID || recoveredSecond.Terminal.PayloadPID != runningSecond.PayloadPID || recoveredSecond.Terminal.RuntimeIncarnation != runningSecond.RuntimeIncarnation {
		t.Fatalf("second terminal identity changed across manager restart: before=%+v after=%+v", runningSecond, recoveredSecond.Terminal)
	}
	terminalURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/" + initialTerminal.ID + "/attach?client_id=" + goTerminalClientID + "&intent=resume&access=control"
	terminalSocket, _, err = websocket.Dial(ctx, terminalURL, &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{auth.SessionCookieName + "=" + login.Token}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	waitTerminalReady(t, ctx, terminalSocket, "terminal-armed")
	secondURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/" + second.Terminal.ID + "/attach?client_id=e2e-second-controller&intent=resume&access=control"
	secondSocket, _, err = websocket.Dial(ctx, secondURL, &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": []string{auth.SessionCookieName + "=" + login.Token}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	waitTerminalReady(t, ctx, secondSocket, "")
	if err := secondSocket.Write(ctx, websocket.MessageBinary, []byte("test \"$PANDBOX_SECOND_TAB\" = isolated && printf 'second-tab-survived\\n'\n")); err != nil {
		t.Fatal(err)
	}
	waitTerminalText(t, ctx, secondSocket, "second-tab-survived")
	secondSocket.CloseNow()
	closeSecond := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/terminals/"+second.Terminal.ID, "terminal-close-second", nil, http.StatusAccepted, http.StatusOK)
	closeSecond.Body.Close()
	waitTerminalClosed(t, ctx, server.URL, token, second.Terminal.ID)
	if firstAfterSecondClose := waitTerminalStatus(t, ctx, server.URL, token, initialTerminal.ID, terminalDomain.StateRunning); firstAfterSecondClose.ID != initialTerminal.ID {
		t.Fatalf("closing one tab changed its sibling: %+v", firstAfterSecondClose)
	}
	runningExecution := waitExecutionStatus(t, ctx, server.URL, token, restartExecution.Execution.ID, execution.StateRunning)
	if runningExecution.ID != restartExecution.Execution.ID {
		t.Fatalf("headless execution changed identity after sibling Tab close: %+v", runningExecution)
	}
	if runningExecution.AcceptedAt == nil || !runningExecution.AcceptedAt.Equal(restartAcceptedAt) || runningExecution.DeadlineAt == nil || !runningExecution.DeadlineAt.Equal(restartDeadlineAt) || runningExecution.PolicyRevision != "interactive-v1" {
		t.Fatal("manager recovery changed the accepted execution budget", runningExecution)
	}
	t.Logf("PANDBOX_MANAGER_DEADLINE_RECOVERY_RECEIPT execution_id=%s runtime_incarnation=%s accepted_at=%s deadline_at=%s operation=survive-manager-restart outcome=same_running_process", runningExecution.ID, runningExecution.RuntimeIncarnation, restartAcceptedAt.Format(time.RFC3339Nano), restartDeadlineAt.Format(time.RFC3339Nano))
	if err := terminalSocket.Write(ctx, websocket.MessageBinary, []byte("touch /workspace/repo/release-recovered-execution\n")); err != nil {
		t.Fatal(err)
	}
	waitExecutionStatus(t, ctx, server.URL, token, restartExecution.Execution.ID, execution.StateSucceeded)
	restartStream := executionStreamResponseE2E(t, ctx, server.URL, token, restartExecution.Execution.ID, restartCursor)
	restartOutput, readErr := io.ReadAll(restartStream.Body)
	restartStream.Body.Close()
	assertRecoveredExecutionCursorsE2E(t, restartOutput, restartExecution.Execution.ID, restartCursor)
	decodedRestartOutput, decodeErr := decodeExecutionOutput(restartOutput)
	if readErr != nil || decodeErr != nil || !bytes.Contains(decodedRestartOutput, []byte("restart-ok")) {
		t.Fatalf("recovered execution output=%q decoded=%q read_err=%v decode_err=%v", restartOutput, decodedRestartOutput, readErr, decodeErr)
	}
	restartStarts := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID+"/files/restart-starts", "", nil, http.StatusOK)
	restartSideEffects, restartReadErr := io.ReadAll(restartStarts.Body)
	restartStarts.Body.Close()
	if restartReadErr != nil || string(restartSideEffects) != "started\n" {
		t.Fatalf("restart producer side effects: %q %v", restartSideEffects, restartReadErr)
	}
	t.Log("PANDBOX_EXECUTION_RESTART_PASS active_output=true identity=preserved starts=1 terminal=succeeded")
	if err := terminalSocket.Write(ctx, websocket.MessageBinary, []byte("test -e /workspace/repo/terminal-delayed-sentinel && printf '\\144\\145\\164\\141\\143\\150\\055\\157\\153\\n'\n")); err != nil {
		t.Fatal(err)
	}
	waitTerminalText(t, ctx, terminalSocket, "detach-ok")
	readOnlyTokenRecord, readOnlyToken, err := authService.CreateServiceToken(ctx, "e2e-terminal-observer", []string{"terminals:read"})
	if err != nil {
		t.Fatal(err)
	}
	observerURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/terminals/" + initialTerminal.ID + "/attach?client_id=e2e-observer&intent=attach&access=observe"
	observer, _, err := websocket.Dial(ctx, observerURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + readOnlyToken}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	waitTerminalAttached(t, ctx, observer)
	if err := observer.Write(ctx, websocket.MessageBinary, []byte("not-authorized")); err != nil {
		t.Fatal(err)
	}
	observerCloseCtx, cancelObserverClose := context.WithTimeout(ctx, 5*time.Second)
	defer cancelObserverClose()
	for {
		_, _, readErr := observer.Read(observerCloseCtx)
		if readErr == nil {
			continue
		}
		if websocket.CloseStatus(readErr) != websocket.StatusNormalClosure {
			t.Fatalf("read-only terminal mutation close status=%d err=%v", websocket.CloseStatus(readErr), readErr)
		}
		break
	}
	if err := authService.RevokeServiceToken(ctx, readOnlyTokenRecord.ID); err != nil {
		t.Fatal(err)
	}
	revokedTokenRecord, revokedToken, err := authService.CreateServiceToken(ctx, "e2e-terminal-revocation", []string{"terminals:read"})
	if err != nil {
		t.Fatal(err)
	}
	revokedSocket, _, err := websocket.Dial(ctx, observerURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + revokedToken}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	waitTerminalAttached(t, ctx, revokedSocket)
	if err := authService.RevokeServiceToken(ctx, revokedTokenRecord.ID); err != nil {
		t.Fatal(err)
	}
	revocationCtx, cancelRevocation := context.WithTimeout(ctx, 5*time.Second)
	defer cancelRevocation()
	for {
		_, _, readErr := revokedSocket.Read(revocationCtx)
		if readErr == nil {
			continue
		}
		if websocket.CloseStatus(readErr) != websocket.StatusPolicyViolation {
			t.Fatalf("revoked terminal token close status=%d err=%v", websocket.CloseStatus(readErr), readErr)
		}
		break
	}
	uploadRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/v1/sessions/"+created.Session.ID+"/files/e2e.txt", strings.NewReader("api-lifecycle"))
	if err != nil {
		t.Fatal(err)
	}
	uploadRequest.Header.Set("Authorization", "Bearer "+token)
	uploadRequest.Header.Set("Content-Type", "application/octet-stream")
	uploadResponse, err := http.DefaultClient.Do(uploadRequest)
	if err != nil {
		t.Fatal(err)
	}
	if uploadResponse.StatusCode != http.StatusCreated {
		value, _ := io.ReadAll(uploadResponse.Body)
		uploadResponse.Body.Close()
		t.Fatalf("upload status=%d body=%s", uploadResponse.StatusCode, strings.TrimSpace(string(value)))
	}
	uploadResponse.Body.Close()
	readRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/sessions/"+created.Session.ID+"/files/e2e.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	readRequest.Header.Set("Authorization", "Bearer "+token)
	readResponse, err := http.DefaultClient.Do(readRequest)
	if err != nil {
		t.Fatal(err)
	}
	readContent, readErr := io.ReadAll(readResponse.Body)
	readResponse.Body.Close()
	if readErr != nil || readResponse.StatusCode != http.StatusOK || string(readContent) != "api-lifecycle" {
		t.Fatalf("read attachment status=%d content=%q error=%v", readResponse.StatusCode, readContent, readErr)
	}

	executionResponse := apiRequest(t, server.URL, token, http.MethodPost, "/v1/sessions/"+created.Session.ID+"/executions", "execution-create", map[string]any{
		"argv": []string{"cat", "/workspace/attachments/e2e.txt"}, "working_dir": "/workspace/repo", "environment": []string{},
	}, http.StatusAccepted)
	var started struct {
		Execution execution.Record `json:"execution"`
	}
	decodeResponse(t, executionResponse, &started)
	deadline := time.Now().Add(20 * time.Second)
	for {
		response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/executions/"+started.Execution.ID, "", nil, http.StatusOK)
		var status struct {
			Execution execution.Record `json:"execution"`
		}
		decodeResponse(t, response, &status)
		if status.Execution.Status == execution.StateSucceeded {
			break
		}
		if status.Execution.Status.Terminal() {
			failedStream := apiRequest(t, server.URL, token, http.MethodGet, "/v1/executions/"+started.Execution.ID+"/stream", "", nil, http.StatusOK)
			failedOutput, failedReadErr := io.ReadAll(failedStream.Body)
			failedStream.Body.Close()
			t.Fatalf("execution finished as %s: %+v output=%q read_error=%v", status.Execution.Status, status.Execution, failedOutput, failedReadErr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("execution did not finish: %+v", status.Execution)
		}
		time.Sleep(100 * time.Millisecond)
	}
	streamResponse := apiRequest(t, server.URL, token, http.MethodGet, "/v1/executions/"+started.Execution.ID+"/stream", "", nil, http.StatusOK)
	streamBody, err := io.ReadAll(streamResponse.Body)
	streamResponse.Body.Close()
	decodedOutput, decodeErr := decodeExecutionOutput(streamBody)
	if err != nil || decodeErr != nil || !bytes.Contains(decodedOutput, []byte("api-lifecycle")) {
		t.Fatalf("execution stream = %q decoded=%q read_error=%v decode_error=%v", streamBody, decodedOutput, err, decodeErr)
	}
	streamNeighbor := executionStreamNeighbor{}
	if os.Getenv("PANDBOX_E2E_FAMILY") == "api" {
		phase("before_stream")
		rootCompletionExecutionID := ""
		t.Run("execution_root_completion_background_server", func(t *testing.T) {
			rootCompletionExecutionID = executionRootCompletionBackgroundServerE2E(t, ctx, server.URL, token, created.Session.ID)
		})
		if os.Getenv("PANDBOX_E2E_TARGET") == "" {
			if !t.Run("execution_stream_recovery", func(t *testing.T) {
				streamNeighbor = executionStreamRecoveryE2E(t, ctx, server.URL, token, login.Token, created.Session.ID, defaultProfile.ID, defaultProfile.Revision, outputBudget, stalledAttachmentDone)
			}) {
				t.Fatal("execution stream recovery failed; no verified neighbor fixture is available")
			}
			t.Run("execution_root_completion_after_output_eviction", func(t *testing.T) {
				executionRootCompletionAfterOutputEvictionE2E(t, ctx, server.URL, token, created.Session.ID, rootCompletionExecutionID)
			})
		}
	}
	if err := runtime.PutFile(ctx, appRuntime.Sandbox{ContainerID: persistedSession.ContainerID, SessionID: persistedSession.ID, Role: appRuntime.RoleWorkspace}, "/workspace/repo/user-work.txt", []byte("must require confirmation"), 0o600); err != nil {
		t.Fatalf("create repository-less sandbox work: %v", err)
	}
	closeResponse := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID+"/close-check", "", nil, http.StatusOK)
	var closeResult struct {
		CloseCheck session.CloseReport `json:"close_check"`
	}
	decodeResponse(t, closeResponse, &closeResult)
	if closeResult.CloseCheck.Clean || !closeResult.CloseCheck.ActiveTerminal || !containsString(closeResult.CloseCheck.UntrackedFiles, "user-work.txt") {
		t.Fatalf("repository-less close report = %+v", closeResult.CloseCheck)
	}
	deleteResponse := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+created.Session.ID+"?force=false", "", nil, http.StatusAccepted, http.StatusConflict)
	deleteResponse.Body.Close()
	deleteDeadline := time.Now().Add(30 * time.Second)
	for {
		response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID, "", nil, http.StatusOK)
		var status struct {
			Session session.Record `json:"session"`
		}
		decodeResponse(t, response, &status)
		if status.Session.Status == session.StateReady && status.Session.LastDeleteOutcome == "rejected" && status.Session.DeletionPhase == "" {
			break
		}
		if time.Now().After(deleteDeadline) {
			t.Fatalf("non-force deletion did not reopen after rejection: %+v", status.Session)
		}
		time.Sleep(100 * time.Millisecond)
	}
	forceResponse := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+created.Session.ID+"?force=true", "", nil, http.StatusAccepted, http.StatusNoContent)
	forceResponse.Body.Close()
	deleteDeadline = time.Now().Add(30 * time.Second)
	for {
		response := apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+created.Session.ID, "", nil, http.StatusOK)
		var status struct {
			Session session.Record `json:"session"`
		}
		decodeResponse(t, response, &status)
		if status.Session.Status == session.StateDeleted && !status.Session.CleanupPending {
			break
		}
		if time.Now().After(deleteDeadline) {
			t.Fatalf("force deletion did not complete: %+v", status.Session)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, sandbox := range mustManaged(t, ctx, runtime) {
		if sandbox.SessionID == created.Session.ID {
			t.Fatalf("deleted sandbox remains managed: %+v", sandbox)
		}
	}
	if _, err := runtime.Inspect(ctx, persistedSession.ContainerID); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		t.Fatalf("deleted sandbox container remains inspectable: container=%s error=%v", persistedSession.ContainerID, err)
	}
	if fullAPI {
		var neighborStatus struct {
			Session session.Record `json:"session"`
		}
		decodeResponse(t, apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+streamNeighbor.SessionID, "", nil, http.StatusOK), &neighborStatus)
		if neighborStatus.Session.Status != session.StateReady || neighborStatus.Session.CleanupPending {
			t.Fatalf("deleting retained execution owner affected its unrelated Sandbox: %+v", neighborStatus.Session)
		}
		var terminalStatus struct {
			Terminal struct {
				State string `json:"state"`
			} `json:"terminal"`
		}
		decodeResponse(t, apiRequest(t, server.URL, token, http.MethodGet, "/v1/terminals/"+streamNeighbor.TerminalID, "", nil, http.StatusOK), &terminalStatus)
		if terminalStatus.Terminal.State != "running" {
			t.Fatalf("deleting retained execution owner stopped an unrelated terminal: %+v", terminalStatus.Terminal)
		}
		t.Log("PANDBOX_EXECUTION_SANDBOX_DELETE_RETAINED_OWNER_PASS deleted=true cleanup_confirmed=true resource=drained_by_sandbox_removal neighbor_sandbox=ready neighbor_terminal=running")
		closeNeighbor := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/terminals/"+streamNeighbor.TerminalID, "stream-quota-neighbor-terminal-close", nil, http.StatusAccepted, http.StatusOK, http.StatusNoContent)
		closeNeighbor.Body.Close()
		neighborDelete := apiRequestOneOf(t, server.URL, token, http.MethodDelete, "/v1/sessions/"+streamNeighbor.SessionID+"?force=true", "stream-quota-cleanup", nil, http.StatusAccepted, http.StatusNoContent)
		neighborDelete.Body.Close()
		neighborDeadline := time.Now().Add(30 * time.Second)
		for {
			decodeResponse(t, apiRequest(t, server.URL, token, http.MethodGet, "/v1/sessions/"+streamNeighbor.SessionID, "", nil, http.StatusOK), &neighborStatus)
			if neighborStatus.Session.Status == session.StateDeleted && !neighborStatus.Session.CleanupPending {
				break
			}
			if time.Now().After(neighborDeadline) {
				t.Fatalf("unrelated Sandbox cleanup failed after isolation proof: %+v", neighborStatus.Session)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Run("workspace_limits_low_cap_codex", func(t *testing.T) {
			startWorkspaceLimitInventoryE2E(t, ctx, limitCollector)
			saved := saveLowWorkspaceLimitsE2E(t, server.URL, login.Token)
			runLowCodexE2E(t, ctx, server.URL, token, sessionService, runtime, defaultProfile, saved)
		})
	}
	if os.Getenv("PANDBOX_E2E_FAMILY") == "api" && os.Getenv("PANDBOX_E2E_TARGET") == "execution-root" {
		t.Log("PANDBOX_EXECUTION_SANDBOX_DELETE_RETAINED_OWNER_PASS deleted=true cleanup_confirmed=true container_removed=true resource=drained_by_sandbox_removal")
	}
}

func decodeExecutionOutput(stream []byte) ([]byte, error) {
	var output []byte
	for _, line := range bytes.Split(stream, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		var event execution.Event
		if err := json.Unmarshal(bytes.TrimPrefix(line, []byte("data: ")), &event); err != nil || event.Encoding != "base64" {
			continue
		}
		chunk, err := base64.StdEncoding.DecodeString(event.Data)
		if err != nil {
			return nil, err
		}
		output = append(output, chunk...)
	}
	return output, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func waitTerminalAttached(t *testing.T, parent context.Context, socket *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	for {
		_, payload, err := socket.Read(ctx)
		if err != nil {
			t.Fatalf("wait for terminal attachment: %v", err)
		}
		var message struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(payload, &message) == nil && message.Type == "terminal.attach.result" {
			return
		}
	}
}

func waitTerminalText(t *testing.T, parent context.Context, socket *websocket.Conn, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	var output []byte
	for !bytes.Contains(output, []byte(want)) {
		_, payload, err := socket.Read(ctx)
		if err != nil {
			t.Fatalf("wait for terminal text %q: %v; output=%q", want, err, output)
		}
		var message struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if json.Unmarshal(payload, &message) != nil || (message.Type != "terminal.snapshot.chunk" && message.Type != "terminal.output") {
			continue
		}
		chunk, decodeErr := base64.StdEncoding.DecodeString(message.Data)
		if decodeErr != nil {
			t.Fatalf("decode terminal output: %v", decodeErr)
		}
		output = append(output, chunk...)
	}
}

func waitTerminalReady(t *testing.T, parent context.Context, socket *websocket.Conn, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	var output []byte
	attached := false
	for !attached || !bytes.Contains(output, []byte(want)) {
		_, payload, err := socket.Read(ctx)
		if err != nil {
			t.Fatalf("wait for terminal readiness and text %q: %v; attached=%v output=%q", want, err, attached, output)
		}
		var message struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if json.Unmarshal(payload, &message) != nil {
			continue
		}
		if message.Type == "terminal.attach.result" {
			attached = true
			continue
		}
		if message.Type != "terminal.snapshot.chunk" && message.Type != "terminal.output" {
			continue
		}
		chunk, decodeErr := base64.StdEncoding.DecodeString(message.Data)
		if decodeErr != nil {
			t.Fatalf("decode terminal output: %v", decodeErr)
		}
		output = append(output, chunk...)
	}
}

func waitExecutionStatus(t *testing.T, parent context.Context, baseURL, token, id string, want execution.State) execution.Record {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response := apiRequest(t, baseURL, token, http.MethodGet, "/v1/executions/"+id, "", nil, http.StatusOK)
		var status struct {
			Execution execution.Record `json:"execution"`
		}
		decodeResponse(t, response, &status)
		if status.Execution.Status == want {
			return status.Execution
		}
		if status.Execution.Status.Terminal() || time.Now().After(deadline) {
			t.Fatalf("execution %s status=%s, want %s", id, status.Execution.Status, want)
		}
		select {
		case <-parent.Done():
			t.Fatal(parent.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func waitTerminalStatus(t *testing.T, parent context.Context, baseURL, token, terminalID string, want terminalDomain.State) terminalDomain.Record {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response := apiRequest(t, baseURL, token, http.MethodGet, "/v1/terminals/"+terminalID, "", nil, http.StatusOK)
		var status struct {
			Terminal terminalDomain.Record `json:"terminal"`
		}
		decodeResponse(t, response, &status)
		if status.Terminal.State == want && (want != terminalDomain.StateRunning || status.Terminal.PayloadPID != 0) {
			return status.Terminal
		}
		if status.Terminal.State == terminalDomain.StateEnded || time.Now().After(deadline) {
			t.Fatalf("terminal %s status=%s payload_pid=%d, want %s", status.Terminal.ID, status.Terminal.State, status.Terminal.PayloadPID, want)
		}
		select {
		case <-parent.Done():
			t.Fatal(parent.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func waitTerminalClosed(t *testing.T, parent context.Context, baseURL, token, terminalID string) terminalDomain.Record {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		response := apiRequest(t, baseURL, token, http.MethodGet, "/v1/terminals/"+terminalID, "", nil, http.StatusOK)
		var status struct {
			Terminal terminalDomain.Record `json:"terminal"`
		}
		decodeResponse(t, response, &status)
		if status.Terminal.State == terminalDomain.StateEnded && status.Terminal.ClosedAt != nil {
			return status.Terminal
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s did not close: %+v", terminalID, status.Terminal)
		}
		select {
		case <-parent.Done():
			t.Fatal(parent.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func newSharedNetworkTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen for shared-network E2E server: %v", err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	port := listener.Addr().(*net.TCPAddr).Port
	server.URL = fmt.Sprintf("http://127.0.0.1:%d", port)
	return server
}

func startNginxIngressE2E(t *testing.T, ctx context.Context, image, configPath, upstream string) string {
	t.Helper()
	configured, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read versioned nginx ingress config: %v", err)
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("reserve nginx ingress port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	rendered := strings.ReplaceAll(string(configured), "listen 8080;", fmt.Sprintf("listen %d;", port))
	rendered = strings.ReplaceAll(rendered, "http://127.0.0.1:8081", upstream)
	rendered = strings.Replace(rendered, "limit_req_zone $binary_remote_addr zone=pandbox_background:10m rate=30r/m;", "limit_req_zone $binary_remote_addr zone=pandbox_background:10m rate=30r/m;\nlimit_req_zone $binary_remote_addr zone=pandbox_e2e_attachment:1m rate=60r/m;", 1)
	rendered = strings.Replace(rendered, "    location /v1/ {", `    # E2E adds one independent limiter for attachment preparation. The browser
    # primes it with an invalid resource, so its first real request is rejected
    # by nginx before the manager can dispatch control to the runtime.
    location ~ ^/v1/terminals/[^/]+/attachments$ {
        limit_req zone=pandbox_e2e_attachment;
        proxy_set_header Host $http_host;
        proxy_set_header X-Request-ID $request_id;
        proxy_pass `+upstream+`;
    }

    location /v1/ {`, 1)

	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-nginx-runtime-e2e"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	labels := ciResourceLabels(t)
	name := fmt.Sprintf("pandbox-nginx-runtime-%d", time.Now().UnixNano())
	created, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &containertypes.Config{
			Image:      image,
			Entrypoint: []string{"/bin/sh", "-ceu"},
			Cmd:        []string{`printf '%s' "$PANDBOX_NGINX_CONFIG" | base64 -d > /etc/nginx/conf.d/default.conf; exec nginx -g 'daemon off;'`},
			Env:        []string{"PANDBOX_NGINX_CONFIG=" + base64.StdEncoding.EncodeToString([]byte(rendered))},
			Labels:     labels,
		},
		HostConfig: &containertypes.HostConfig{AutoRemove: false, NetworkMode: containertypes.NetworkMode("container:" + hostname)},
	})
	if err != nil {
		t.Fatalf("create nginx ingress E2E: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = docker.ContainerRemove(cleanupCtx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start nginx ingress E2E: %v", err)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(15 * time.Second)
	for {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
		response, requestErr := http.DefaultClient.Do(request)
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode < 500 {
				return baseURL
			}
		}
		if time.Now().After(deadline) {
			logs, _ := docker.ContainerLogs(context.Background(), created.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
			if logs != nil {
				defer logs.Close()
				body, _ := io.ReadAll(logs)
				t.Fatalf("nginx ingress did not become ready: %v: %s", requestErr, body)
			}
			t.Fatalf("nginx ingress did not become ready: %v", requestErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func runBrowserTerminalE2E(t *testing.T, parent context.Context, image, baseURL, cookie, sessionID, creationKey, initialOperation string) {
	t.Helper()
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-browser-runtime-e2e"))
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	labels := ciResourceLabels(t)
	name := fmt.Sprintf("pandbox-browser-runtime-%d", time.Now().UnixNano())
	created, err := docker.ContainerCreate(parent, client.ContainerCreateOptions{
		Name: name,
		Config: &containertypes.Config{
			Image: image,
			Env: []string{
				"PANDBOX_E2E_BASE_URL=" + baseURL,
				"PANDBOX_CI_EXTENDED=" + os.Getenv("PANDBOX_CI_EXTENDED"),
				"PANDBOX_E2E_COOKIE_NAME=" + auth.SessionCookieName,
				"PANDBOX_E2E_COOKIE_VALUE=" + cookie,
				"PANDBOX_E2E_GLAB_VERSION=1.116.0",
				"PANDBOX_E2E_SESSION_ID=" + sessionID,
				"PANDBOX_E2E_CREATION_KEY=" + creationKey,
				"PANDBOX_E2E_INITIAL_OPERATION=" + initialOperation,
			},
			Labels: labels,
		},
		HostConfig: &containertypes.HostConfig{
			AutoRemove:  false,
			NetworkMode: containertypes.NetworkMode("container:" + hostname),
			ShmSize:     256 << 20,
		},
	})
	if err != nil {
		t.Fatalf("create Chromium runtime E2E: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = docker.ContainerRemove(cleanupCtx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := docker.ContainerStart(parent, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start Chromium runtime E2E: %v", err)
	}
	// The browser owns the 14 minute cold-build deadline. Give it enough time
	// to emit its API/UI diagnostics and exit before this outer container
	// watchdog fires.
	waitCtx, cancel := context.WithTimeout(parent, 17*time.Minute)
	defer cancel()
	wait := docker.ContainerWait(waitCtx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	var status int64
	select {
	case err := <-wait.Error:
		t.Fatalf("wait for Chromium runtime E2E: %v", err)
	case result := <-wait.Result:
		status = result.StatusCode
	case <-waitCtx.Done():
		t.Fatalf("Chromium runtime E2E timed out: %v", waitCtx.Err())
	}
	logsCtx, stopLogs := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopLogs()
	logs, err := docker.ContainerLogs(logsCtx, created.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatalf("read Chromium runtime E2E logs: %v", err)
	}
	defer logs.Close()
	var output bytes.Buffer
	if _, err := stdcopy.StdCopy(&output, &output, logs); err != nil {
		t.Fatalf("decode Chromium runtime E2E logs: %v", err)
	}
	if status != 0 || !strings.Contains(output.String(), "chromium-runtime-terminal-e2e-ok") {
		t.Fatalf("Chromium runtime E2E exited with %d:\n%s", status, output.String())
	}
	t.Log(strings.TrimSpace(output.String()))
}

type browserScenario struct{ image, baseURL, cookie, script, marker string }

func runBrowserCodexLoginE2E(t *testing.T, parent context.Context, image, baseURL, cookie string) {
	runBrowserScenario(t, parent, browserScenario{image, baseURL, cookie, "codex-login-terminal.mjs", "chromium-codex-login-terminal-e2e-ok"})
}

func runBrowserScenario(t *testing.T, parent context.Context, scenario browserScenario) {
	image, baseURL, cookie := scenario.image, scenario.baseURL, scenario.cookie
	t.Helper()
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-browser-scenario-e2e"))
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	created, err := docker.ContainerCreate(parent, client.ContainerCreateOptions{
		Name: fmt.Sprintf("pandbox-browser-scenario-%d", time.Now().UnixNano()),
		Config: &containertypes.Config{
			Image:      image,
			Entrypoint: []string{"node", "/runner/" + scenario.script},
			Env: []string{
				"PANDBOX_E2E_BASE_URL=" + baseURL,
				"PANDBOX_CI_EXTENDED=" + os.Getenv("PANDBOX_CI_EXTENDED"),
				"PANDBOX_E2E_COOKIE_NAME=" + auth.SessionCookieName,
				"PANDBOX_E2E_COOKIE_VALUE=" + cookie,
				"PANDBOX_E2E_ARTIFACT_DIR=/artifacts",
			},
			Labels: ciResourceLabels(t),
		},
		HostConfig: &containertypes.HostConfig{AutoRemove: false, NetworkMode: containertypes.NetworkMode("container:" + hostname), ShmSize: 256 << 20},
	})
	if err != nil {
		t.Fatalf("create Chromium browser scenario %s: %v", scenario.script, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = docker.ContainerRemove(cleanupCtx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := docker.ContainerStart(parent, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start Chromium browser scenario %s: %v", scenario.script, err)
	}
	waitCtx, cancel := context.WithTimeout(parent, 4*time.Minute)
	defer cancel()
	wait := docker.ContainerWait(waitCtx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	var status int64
	select {
	case err := <-wait.Error:
		t.Fatalf("wait for Chromium browser scenario %s: %v", scenario.script, err)
	case result := <-wait.Result:
		status = result.StatusCode
	case <-waitCtx.Done():
		t.Fatalf("Chromium browser scenario %s timed out: %v", scenario.script, waitCtx.Err())
	}
	logs, err := docker.ContainerLogs(parent, created.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	_, _ = stdcopy.StdCopy(&output, &output, logs)
	_ = logs.Close()
	browserFailed := status != 0 || !strings.Contains(output.String(), scenario.marker)
	if browserFailed {
		// Retain the primary failure while copying the already-created screenshot below.
		t.Errorf("Chromium browser scenario %s exited with %d:\n%s", scenario.script, status, output.String())
	}
	if scenario.script != "codex-login-terminal.mjs" {
		t.Log(strings.TrimSpace(output.String()))
		return
	}
	const settingsEvidence = "PANDBOX_EXECUTION_SETTINGS_PASS desktop=save,reload mobile=lowering owner_api=durable"
	if !browserFailed && !strings.Contains(output.String(), settingsEvidence) {
		t.Fatal("Chromium owner settings evidence is missing")
	}
	if !browserFailed {
		t.Log(settingsEvidence)
	}
	copyCtx, copyCancel := context.WithTimeout(parent, 15*time.Second)
	defer copyCancel()
	copyResult, err := docker.CopyFromContainer(copyCtx, created.ID, client.CopyFromContainerOptions{SourcePath: "/artifacts"})
	if err != nil {
		t.Fatalf("copy Codex login screenshots: %v", err)
	}
	archive := copyResult.Content
	defer archive.Close()
	destination := strings.TrimSpace(os.Getenv("PANDBOX_E2E_SCREENSHOT_DIR"))
	if destination == "" {
		destination = filepath.Join(os.TempDir(), "pandbox-e2e-screenshots")
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		t.Fatal(err)
	}
	artifactUID, artifactGID, artifactOwnerSet, err := e2eArtifactOwner()
	if err != nil {
		t.Fatal(err)
	}
	if artifactOwnerSet {
		if err := os.Chown(destination, artifactUID, artifactGID); err != nil {
			t.Fatalf("set screenshot directory owner: %v", err)
		}
	}
	reader := tar.NewReader(archive)
	for {
		header, nextErr := reader.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		name := filepath.Base(header.Name)
		if filepath.Ext(name) != ".png" {
			continue
		}
		path := filepath.Join(destination, name)
		file, createErr := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if createErr != nil {
			t.Fatal(createErr)
		}
		_, copyErr := io.Copy(file, reader)
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil {
			t.Fatal(errors.Join(copyErr, closeErr))
		}
		if artifactOwnerSet {
			if err := os.Chown(path, artifactUID, artifactGID); err != nil {
				t.Fatalf("set screenshot owner: %v", err)
			}
		}
	}
	if browserFailed {
		t.FailNow()
	}
	t.Log(strings.TrimSpace(output.String()))
}

func e2eArtifactOwner() (int, int, bool, error) {
	uidValue := strings.TrimSpace(os.Getenv("PANDBOX_E2E_ARTIFACT_UID"))
	gidValue := strings.TrimSpace(os.Getenv("PANDBOX_E2E_ARTIFACT_GID"))
	if uidValue == "" && gidValue == "" {
		return 0, 0, false, nil
	}
	if uidValue == "" || gidValue == "" {
		return 0, 0, false, errors.New("both PANDBOX_E2E_ARTIFACT_UID and PANDBOX_E2E_ARTIFACT_GID are required")
	}
	uid, err := strconv.Atoi(uidValue)
	if err != nil || uid < 0 {
		return 0, 0, false, fmt.Errorf("invalid PANDBOX_E2E_ARTIFACT_UID %q", uidValue)
	}
	gid, err := strconv.Atoi(gidValue)
	if err != nil || gid < 0 {
		return 0, 0, false, fmt.Errorf("invalid PANDBOX_E2E_ARTIFACT_GID %q", gidValue)
	}
	return uid, gid, true, nil
}

func e2eToolReleases() (tools.Release, tools.Release) {
	now := time.Now().UTC()
	codex := tools.Release{ID: "codex:0.153.1", Tool: "codex", Version: "0.153.1", PublishedAt: now, SourceIdentity: "https://registry.npmjs.org/@openai/codex/-/codex-0.153.1.tgz", SourceURL: "https://registry.npmjs.org/@openai/codex/-/codex-0.153.1.tgz", Integrity: "sha512-d5txIVzNIkZnAmCiqxksAACqm+xUvq83YGKd3YYAF9ISXWkC7hsiPXpSD24ypKOqpvbZiScMSq0e0p4TycczNw==", CreatedAt: now}
	checksum := "173cc61ea94c562f2ccd831f320d25b73982192e82810064552282482e3713ea"
	glab := tools.Release{ID: "gitlab-cli:1.116.0", Tool: "gitlab-cli", Version: "1.116.0", PublishedAt: now, SourceIdentity: "gitlab-cli:v1.116.0", SourceURL: "https://gitlab.com/gitlab-org/cli/-/releases/v1.116.0/downloads/glab_1.116.0_linux_amd64.tar.gz", Integrity: checksum, CreatedAt: now}
	return codex, glab
}

type privateGitFixture struct {
	cloneURL        string
	blockedCloneURL string
	host            string
	token           string
	ca              []byte
	npmURL          string
}

type e2eGitProvider struct {
	cloneURL        string
	blockedCloneURL string
	host            string
	ca              []byte
}

func (p e2eGitProvider) SearchProjects(ctx context.Context, owner, search string, page, perPage int) ([]gitlab.Project, *int, error) {
	project, err := p.Project(ctx, owner, 42)
	return []gitlab.Project{project}, nil, err
}

func (p e2eGitProvider) Project(_ context.Context, _ string, id int64) (gitlab.Project, error) {
	cloneURL := p.cloneURL
	if id == 43 {
		cloneURL = p.blockedCloneURL
	}
	return gitlab.Project{ID: id, Name: "project", PathWithNamespace: "fixture/project", DefaultBranch: "main", HTTPURLToRepo: cloneURL}, nil
}
func (p e2eGitProvider) CredentialHost() string { return p.host }

// HTTPSAuthority scopes the fixture CA to the fixture's HTTPS host and port.
func (p e2eGitProvider) HTTPSAuthority() string {
	parsed, err := url.Parse(p.cloneURL)
	if err != nil {
		return p.host
	}
	return parsed.Host
}
func (p e2eGitProvider) ValidateToken(context.Context, string) error { return nil }
func (p e2eGitProvider) TrustedCACertificate(context.Context, string) ([]byte, error) {
	return append([]byte(nil), p.ca...), nil
}

type e2eGitCredentials struct {
	mu    sync.Mutex
	token string
}

func (c *e2eGitCredentials) set(token string) {
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
}
func (c *e2eGitCredentials) Get(_ context.Context, _, provider, name string) ([]byte, error) {
	if provider != "gitlab" || name != "default" {
		// Like the vault: another source (GitHub from Default's gh) is not connected.
		return nil, credentials.ErrNotFound
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return []byte(c.token), nil
}

type e2eCodexLoginBoundary struct {
	docker       *client.Client
	access       string
	mu           sync.Mutex
	containerID  string
	containerIDs []string
}

const codexE2EProviderSource = `const http=require('node:http');http.createServer(async(req,res)=>{for await(const _ of req){};const value=req.url.endsWith('/accounts/check')?{accounts:[{id:'account',workspace_backend_origin:'https://chatgpt.com',account_routing_override:'NO_CONSTRAINT'}]}:req.url==='/oauth/token'?{access_token:process.env.E2E_ACCESS,id_token:process.env.E2E_ACCESS,refresh_token:'lifecycle-refresh',token_type:'Bearer',expires_in:3600}:req.url.endsWith('/usage')?{account_id:'account',plan_type:'pro',rate_limit:{allowed:true,limit_reached:false,primary_window:{used_percent:0,limit_window_seconds:3600,reset_after_seconds:3600,reset_at:2000000000}},rate_limit_reset_credits:{available_count:0}}:req.url.endsWith('/rate-limit-reset-credits')?{credits:[],available_count:0,total_earned_count:0}:{};const body=JSON.stringify(value);res.writeHead(200,{'content-type':'application/json','content-length':Buffer.byteLength(body)});res.end(body)}).listen(18082,'127.0.0.1')`

func (*e2eCodexLoginBoundary) CodexLoginAgentEnvironment() []string {
	return []string{
		"PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY=127.0.0.1,localhost",
		"PANDBOX_RUNTIME_CODEX_REFRESH_TOKEN_URL_OVERRIDE=http://127.0.0.1:18082/oauth/token",
	}
}

func (b *e2eCodexLoginBoundary) PrepareConsumerRouting(ctx context.Context, sandboxRuntime appRuntime.SandboxRuntime, agentRuntime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox) error {
	config := "cli_auth_credentials_store=\"file\"\nchatgpt_base_url=\"http://127.0.0.1:18082\"\ncheck_for_update_on_startup=false\n"
	if err := sandboxRuntime.PutFile(ctx, sandbox, "/home/sandbox/.codex/config.toml", []byte(config), 0o600); err != nil {
		return errors.Join(err, errors.New("consumer Codex routing config was not installed"))
	}
	execID, err := b.docker.ExecCreate(ctx, sandbox.ContainerID, client.ExecCreateOptions{User: "root", Env: []string{"E2E_ACCESS=" + b.access}, Cmd: []string{"node", "-e", codexE2EProviderSource}})
	if err != nil {
		return err
	}
	if _, err := b.docker.ExecStart(ctx, execID.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return err
	}
	ready, err := appRuntime.RunManaged(ctx, agentRuntime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID,
		Argv:        []string{"node", "-e", `const http=require('node:http');let attempts=0;const retry=()=>{if(++attempts>=100)process.exit(1);setTimeout(check,50)};const check=()=>{const request=http.get('http://127.0.0.1:18082/backend-api/wham/accounts/check',response=>{response.resume();response.statusCode===200?process.exit(0):retry()});request.once('error',retry)};check()`},
		WorkingDir:  "/home/sandbox", Timeout: 10 * time.Second,
	})
	if err != nil || ready.ExitCode != 0 {
		return errors.Join(err, errors.New("consumer Codex routing fixture did not become ready"))
	}
	return nil
}

// prepareProductionCodexLoginE2E creates only the empty shared volume. The
// HTTP login endpoint remains responsible for creating the auth owner and its
// durable connection. The injected boundary models the external device OAuth
// result; it neither prepares CODEX_HOME nor fabricates runtime identity.
func prepareProductionCodexLoginE2E(t *testing.T, ctx context.Context, installationID string) *e2eCodexLoginBoundary {
	t.Helper()
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-codex-projection-e2e"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	labels := ciResourceLabels(t)
	volumeName := "pandbox-" + installationID + "-codex-auth"
	if _, err := docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volumeName, Labels: labels}); err != nil {
		t.Fatalf("create Codex projection fixture volume: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = docker.VolumeRemove(cleanupCtx, volumeName, client.VolumeRemoveOptions{Force: true})
	})
	boundary := &e2eCodexLoginBoundary{docker: docker, access: codexAuthE2EJWT("lifecycle")}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		boundary.mu.Lock()
		containerID := boundary.containerID
		boundary.mu.Unlock()
		if containerID == "" {
			return
		}
		logsCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		logs, logsErr := docker.ContainerLogs(logsCtx, containerID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "100"})
		if logsErr != nil {
			t.Logf("Codex auth owner logs unavailable: %v", logsErr)
			return
		}
		defer logs.Close()
		var stdout, stderr bytes.Buffer
		_, _ = stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(logs, 64<<10))
		t.Logf("Codex auth owner logs:\n%s%s", stdout.String(), stderr.String())
	})
	return boundary
}

func (b *e2eCodexLoginBoundary) DeviceLogin(ctx context.Context, _ appRuntime.SandboxRuntime, agentRuntime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home string, stdout, _ io.Writer) (appRuntime.RunResult, error) {
	b.mu.Lock()
	b.containerID = sandbox.ContainerID
	b.containerIDs = append(b.containerIDs, sandbox.ContainerID)
	b.mu.Unlock()
	prepared, err := appRuntime.RunManaged(ctx, agentRuntime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID,
		Argv:        []string{"/bin/sh", "-ceu", `test "$(stat -c '%u:%g:%a' "$CODEX_HOME")" = "1000:1000:700" && test ! -e "$CODEX_HOME/auth.json"`},
		WorkingDir:  "/home/sandbox", Environment: []string{"CODEX_HOME=" + home}, Timeout: 10 * time.Second,
	})
	if err != nil || prepared.ExitCode != 0 {
		return prepared, errors.Join(err, errors.New("production bootstrap did not provide an empty owner home"))
	}
	const providerPort = 18082
	execID, err := b.docker.ExecCreate(ctx, sandbox.ContainerID, client.ExecCreateOptions{User: "root", Env: []string{"E2E_ACCESS=" + b.access}, Cmd: []string{"node", "-e", codexE2EProviderSource}})
	if err != nil {
		return appRuntime.RunResult{}, err
	}
	if _, err := b.docker.ExecStart(ctx, execID.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return appRuntime.RunResult{}, err
	}
	providerURL := fmt.Sprintf("http://127.0.0.1:%d", providerPort)
	providerReady, err := appRuntime.RunManaged(ctx, agentRuntime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID,
		Argv:        []string{"node", "-e", `const http=require('node:http');let attempts=0;const retry=()=>{if(++attempts>=100)process.exit(1);setTimeout(check,50)};const check=()=>{const request=http.get('http://127.0.0.1:18082/usage',response=>{response.resume();response.statusCode===200?process.exit(0):retry()});request.once('error',retry)};check()`},
		WorkingDir:  "/home/sandbox", Timeout: 10 * time.Second,
	})
	if err != nil || providerReady.ExitCode != 0 {
		return providerReady, errors.Join(err, errors.New("external authorization fixture did not become ready"))
	}
	config := fmt.Sprintf("cli_auth_credentials_store=\"file\"\nchatgpt_base_url=%q\ncheck_for_update_on_startup=false\n", providerURL)
	privateAuth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"lifecycle-refresh","account_id":"account"},"last_refresh":%q}`+"\n", b.access, b.access, time.Now().UTC().Format(time.RFC3339))
	accepted, err := appRuntime.RunManaged(ctx, agentRuntime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID,
		Argv: []string{"/bin/sh", "-ceu", `umask 077
printf '%s' "$E2E_CODEX_CONFIG" > "$CODEX_HOME/config.toml"
chmod 600 "$CODEX_HOME/config.toml"
printf '%s' "$E2E_CODEX_AUTH" > "$CODEX_HOME/auth.json"
chmod 600 "$CODEX_HOME/auth.json"`},
		WorkingDir: "/home/sandbox",
		Environment: []string{
			"CODEX_HOME=" + home,
			"E2E_CODEX_CONFIG=" + config,
			"E2E_CODEX_AUTH=" + privateAuth,
		},
		Timeout: 10 * time.Second,
	})
	if err != nil || accepted.ExitCode != 0 {
		return accepted, errors.Join(err, errors.New("external authorization fixture did not publish a payload-owned credential"))
	}
	_, _ = stdout.Write([]byte("Open the synthetic device authorization boundary\n"))
	return appRuntime.RunResult{ExitCode: 0}, nil
}

func (b *e2eCodexLoginBoundary) PrepareLoginTerminal(ctx context.Context, agentRuntime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home string) ([]string, []string, error) {
	b.mu.Lock()
	b.containerID = sandbox.ContainerID
	b.containerIDs = append(b.containerIDs, sandbox.ContainerID)
	b.mu.Unlock()
	prepared, err := appRuntime.RunManaged(ctx, agentRuntime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID,
		Argv:        []string{"/bin/sh", "-ceu", `test "$(stat -c '%u:%g:%a' "$CODEX_HOME")" = "1000:1000:700" && test ! -e "$CODEX_HOME/auth.json"`},
		WorkingDir:  "/home/sandbox", Environment: []string{"CODEX_HOME=" + home}, Timeout: 10 * time.Second,
	})
	if err != nil || prepared.ExitCode != 0 {
		return nil, nil, errors.Join(err, errors.New("production bootstrap did not provide an empty owner home"))
	}
	execID, err := b.docker.ExecCreate(ctx, sandbox.ContainerID, client.ExecCreateOptions{User: "root", Env: []string{"E2E_ACCESS=" + b.access}, Cmd: []string{"node", "-e", codexE2EProviderSource}})
	if err != nil {
		return nil, nil, err
	}
	if _, err := b.docker.ExecStart(ctx, execID.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return nil, nil, err
	}
	config := "cli_auth_credentials_store=\"file\"\nchatgpt_base_url=\"http://127.0.0.1:18082\"\ncheck_for_update_on_startup=false\n"
	privateAuth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"lifecycle-refresh","account_id":"account"},"last_refresh":%q}`+"\n", b.access, b.access, time.Now().UTC().Format(time.RFC3339))
	script := `printf '\033[1;36mCodex device authorization\033[0m\r\n'
printf 'Open https://auth.openai.example/device/authorize?client=pandbox-e2e&scope=openid%%20profile%%20offline_access\r\n'
printf 'Verification code: TEST-CODE\r\nType continue to confirm: '
while IFS= read -r answer; do
  test "$answer" = continue && break
  printf '\r\nreceived:%s\r\nType continue to confirm: ' "$answer"
done
umask 077
printf '%s' "$E2E_CODEX_CONFIG" > "$CODEX_HOME/config.toml"
printf '%s' "$E2E_CODEX_AUTH" > "$CODEX_HOME/auth.json"
chmod 600 "$CODEX_HOME/config.toml" "$CODEX_HOME/auth.json"
printf '\r\n\033[32mAuthorization complete\033[0m\r\n'`
	return []string{"/bin/sh", "-ceu", script}, []string{"CODEX_HOME=" + home, "E2E_CODEX_CONFIG=" + config, "E2E_CODEX_AUTH=" + privateAuth}, nil
}

func (*e2eCodexLoginBoundary) VerifyLogin(ctx context.Context, _ appRuntime.SandboxRuntime, agentRuntime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox, home string) (appRuntime.RunResult, error) {
	return appRuntime.RunManaged(ctx, agentRuntime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID, Argv: []string{"/bin/sh", "-ceu", `test -s "$CODEX_HOME/auth.json"`},
		WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=" + home}, Timeout: 10 * time.Second,
	})
}

func startPrivateGitFixture(t *testing.T, ctx context.Context, image string) privateGitFixture {
	t.Helper()
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-private-git-e2e"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	name := fmt.Sprintf("pandbox-private-git-%d", time.Now().UnixNano())
	labels := ciResourceLabels(t)
	config := &containertypes.Config{Image: image, User: "root", Cmd: []string{"sleep", "infinity"}, Labels: labels}
	hostConfig := &containertypes.HostConfig{AutoRemove: false}
	httpsPort, npmPort := networktypes.MustParsePort("8443/tcp"), networktypes.MustParsePort("8444/tcp")
	// The API runner and service-backed workspaces use separate bridges.
	// Publish the owned fixture instead of relying on inter-bridge routing.
	config.ExposedPorts = networktypes.PortSet{httpsPort: {}, npmPort: {}}
	hostConfig.PublishAllPorts = true
	created, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: config, HostConfig: hostConfig})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = docker.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	inspection, err := docker.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
	if err != nil || inspection.Container.NetworkSettings == nil {
		t.Fatalf("inspect private Git fixture: %v", err)
	}
	endpoint := inspection.Container.NetworkSettings.Networks["bridge"]
	if endpoint == nil || !endpoint.IPAddress.IsValid() {
		t.Fatalf("private Git fixture has no bridge address: %+v", inspection.Container.NetworkSettings.Networks)
	}
	host := endpoint.Gateway.String()
	httpsHostPort, npmHostPort := "", ""
	if !endpoint.Gateway.IsValid() {
		t.Fatal("private Git fixture has no Engine gateway")
	}
	for port, destination := range map[networktypes.Port]*string{httpsPort: &httpsHostPort, npmPort: &npmHostPort} {
		bindings := inspection.Container.NetworkSettings.Ports[port]
		if len(bindings) == 0 || bindings[0].HostPort == "" {
			t.Fatalf("private Git fixture has no published endpoint for %s", port)
		}
		*destination = bindings[0].HostPort
	}
	caPEM, certificatePEM, keyPEM := privateGitCertificate(t, net.ParseIP(host))
	token := "pandbox-private-token"
	serverSource := `
import https from 'node:https'; import http from 'node:http'; import { createReadStream, statSync } from 'node:fs'; import { resolve } from 'node:path';
let tarballs=0;http.createServer((req,res)=>{if(req.url==='/counts'){res.setHeader('Content-Type','application/json');return res.end(JSON.stringify({tarballs}))}if(req.url!=='/fixture.tgz'){res.writeHead(404);return res.end()}tarballs++;createReadStream('/srv/fixture.tgz').pipe(res)}).listen(8444,'0.0.0.0');
const auth='Basic '+Buffer.from('oauth2:'+process.env.TOKEN).toString('base64');
https.createServer({cert:Buffer.from(process.env.CERT,'base64'),key:Buffer.from(process.env.KEY,'base64')},(req,res)=>{
 if(req.headers.authorization!==auth){res.writeHead(401,{'WWW-Authenticate':'Basic realm="private-git"'}); return res.end('authentication required');}
 const requestPath=decodeURIComponent(new URL(req.url,'https://fixture').pathname);
 const root=requestPath.startsWith('/blocked.git/')?'/srv/blocked.git':'/srv/repo.git';
 const relative=requestPath.replace(/^\/(?:repo|blocked)\.git\/?/,'');
 const file=resolve(root,relative); if(file!==root&&!file.startsWith(root+'/')){res.writeHead(404);return res.end();}
 try{const info=statSync(file);if(!info.isFile())throw new Error();res.writeHead(200,{'Content-Length':info.size,'Content-Type':'application/octet-stream'});if(req.method==='HEAD')return res.end();createReadStream(file).pipe(res);}catch{res.writeHead(404);res.end();}
}).listen(8443,'0.0.0.0');`
	setup := `set -eu
printf repository_init > /srv/setup-stage
mkdir -p /srv/source
git init -q -b main /srv/source
git -C /srv/source config user.email e2e@pandbox.local
git -C /srv/source config user.name 'Pandbox E2E'
printf private-clone-ok > /srv/source/README.md
if [ "$PREPARE_PROJECT" = 1 ]; then
 mkdir -p /srv/package
 printf '%s' '{"name":"pandbox-download-fixture","version":"1.0.0","main":"index.js","scripts":{"install":"node install.cjs"}}' > /srv/package/package.json
 printf '%s' 'require("fs").writeFileSync("installed-uid",String(process.getuid()))' > /srv/package/install.cjs
 printf '%s' 'module.exports="download-fixture-ok"' > /srv/package/index.js
 tar -czf /srv/fixture.tgz -C /srv package
 PROJECT_URL="$PROJECT_URL" node -e 'const fs=require("fs");fs.writeFileSync("/srv/source/package.json",JSON.stringify({name:"pandbox-project-e2e",version:"1.0.0",dependencies:{"pandbox-download-fixture":"http://127.0.0.1:8444/fixture.tgz","playwright":"1.63.0","mongodb":"6.18.0"}}))'
 # The fixture lockfile is generated once before accepting any Sandbox.
 cd /srv/source
 node -e 'require("http").createServer((q,s)=>require("fs").createReadStream("/srv/fixture.tgz").pipe(s)).listen(8444,"0.0.0.0")' &
 fixture_pid=$!
 trap 'kill "$fixture_pid" 2>/dev/null || true' EXIT
 printf package_lock > /srv/setup-stage
 npm install --package-lock-only --ignore-scripts --no-audit --no-fund > /srv/npm-setup.log 2>&1
 # Generation uses loopback; accepted projects use the published endpoint.
 node -e 'const fs=require("fs");for(const name of ["package.json","package-lock.json"]){const p="/srv/source/"+name;fs.writeFileSync(p,fs.readFileSync(p,"utf8").replaceAll("http://127.0.0.1:8444",process.env.PROJECT_URL))}'
 kill "$fixture_pid"; wait "$fixture_pid" || true
 trap - EXIT
 printf '%s\n' 'Repository instruction sentinel: pandbox-project-instruction-sentinel.' > AGENTS.md
fi
printf repository_publish > /srv/setup-stage
git -C /srv/source add .
git -C /srv/source commit -qm initial
git -C /srv/source branch handoff/e2e
git clone -q --bare /srv/source /srv/repo.git
git --git-dir=/srv/repo.git update-server-info
if [ "$PREPARE_PROJECT" = 1 ]; then
 mkdir -p /srv/blocked
 git init -q -b main /srv/blocked
 git -C /srv/blocked config user.email e2e@pandbox.local
 git -C /srv/blocked config user.name 'Pandbox E2E'
 printf '%s' '{"name":"pandbox-blocked-install","version":"1.0.0","scripts":{"postinstall":"node block.cjs"}}' > /srv/blocked/package.json
 printf '%s' '{"name":"pandbox-blocked-install","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"pandbox-blocked-install","version":"1.0.0","hasInstallScript":true}}}' > /srv/blocked/package-lock.json
 printf '%s' 'require("fs").writeFileSync(".installation-running",String(process.getuid()));setInterval(()=>{},1000)' > /srv/blocked/block.cjs
 git -C /srv/blocked add .
 git -C /srv/blocked commit -qm blocked-install
 git clone -q --bare /srv/blocked /srv/blocked.git
 git --git-dir=/srv/blocked.git update-server-info
fi
printf fixture_listener > /srv/setup-stage
exec node -e "$(printf %s "$SERVER_B64" | base64 -d)"`
	execID, err := docker.ExecCreate(ctx, created.ID, client.ExecCreateOptions{User: "root", Env: []string{
		"PREPARE_PROJECT=" + map[bool]string{true: "1", false: "0"}[os.Getenv("PANDBOX_E2E_COLD_TOOLS") == "1"], "PROJECT_URL=http://" + net.JoinHostPort(host, npmHostPort), "TOKEN=" + token, "CERT=" + base64.StdEncoding.EncodeToString(certificatePEM), "KEY=" + base64.StdEncoding.EncodeToString(keyPEM), "SERVER_B64=" + base64.StdEncoding.EncodeToString([]byte(serverSource)),
	}, Cmd: []string{"/bin/bash", "-ceu", setup}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := docker.ExecStart(ctx, execID.ID, client.ExecStartOptions{Detach: true}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	fixtureClient := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	defer fixtureClient.CloseIdleConnections()
	cloneURL := "https://" + net.JoinHostPort(host, httpsHostPort) + "/repo.git"
	var lastProbeError error
	var lastHTTPStatus int
	for {
		check, checkErr := docker.ExecInspect(ctx, execID.ID, client.ExecInspectOptions{})
		if checkErr == nil && check.Running {
			request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, cloneURL+"/HEAD", nil)
			if requestErr != nil {
				t.Fatal(requestErr)
			}
			request.SetBasicAuth("oauth2", token)
			response, probeErr := fixtureClient.Do(request)
			lastProbeError = probeErr
			if probeErr == nil {
				lastHTTPStatus = response.StatusCode
				body, readErr := io.ReadAll(io.LimitReader(response.Body, 1024))
				response.Body.Close()
				if readErr == nil && response.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ref: refs/heads/main" {
					break
				}
			}
		}
		if checkErr != nil || !check.Running && check.ExitCode != 0 || time.Now().After(deadline) {
			stage := "unavailable"
			diagnosticCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			copied, copyErr := docker.CopyFromContainer(diagnosticCtx, created.ID, client.CopyFromContainerOptions{SourcePath: "/srv/setup-stage"})
			if copyErr == nil {
				reader := tar.NewReader(copied.Content)
				if _, readErr := reader.Next(); readErr == nil {
					value, readErr := io.ReadAll(io.LimitReader(reader, 64))
					if readErr == nil {
						switch string(value) {
						case "repository_init", "package_lock", "repository_publish", "fixture_listener":
							stage = string(value)
						}
					}
				}
				copied.Content.Close()
			}
			cancel()
			t.Fatalf("private Git fixture endpoint is not ready: stage=%s running=%v exit=%d inspect_error=%v http_status=%d probe_error=%v", stage, check.Running, check.ExitCode, checkErr, lastHTTPStatus, lastProbeError)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return privateGitFixture{cloneURL: cloneURL, blockedCloneURL: "https://" + net.JoinHostPort(host, httpsHostPort) + "/blocked.git", host: host, token: token, ca: caPEM, npmURL: "http://" + net.JoinHostPort(host, npmHostPort)}
}

func privateGitCertificate(t *testing.T, ip net.IP) ([]byte, []byte, []byte) {
	t.Helper()
	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Pandbox E2E CA"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: ip.String()}, IPAddresses: []net.IP{ip}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caTemplate, serverKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// e2eProvisioner remains the minimal fixture used by the runtime-loss suite.
// The primary lifecycle E2E above uses the production Workspace planner and
// authenticated HTTPS Git fixture.
type e2eProvisioner struct{ runtime appRuntime.SandboxRuntime }

func (p e2eProvisioner) Prepare(ctx context.Context, record session.Record) error {
	if record.RepositoryID == "" {
		return nil
	}
	for _, argv := range [][]string{{"git", "init", "/workspace/repo"}, {"git", "-C", "/workspace/repo", "config", "user.email", "e2e@pandbox.local"}, {"git", "-C", "/workspace/repo", "config", "user.name", "Pandbox E2E"}} {
		result, err := p.runtime.Run(ctx, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: argv, WorkingDir: "/workspace", Timeout: 10 * time.Second})
		if err != nil {
			return fmt.Errorf("prepare E2E repository with %q: %w", argv, err)
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("prepare E2E repository with %q: exit=%d stdout=%q stderr=%q", argv, result.ExitCode, result.Stdout, result.Stderr)
		}
	}
	return nil
}

// e2eImages is limited to tool-free runtime-loss fixtures. The primary
// lifecycle path above deliberately uses the production catalog contract.
type e2eImages struct{ image string }

func (i e2eImages) Resolve(_ []string, selected []session.Tool) (string, []session.Tool, error) {
	if len(selected) != 0 {
		return "", nil, errors.New("tool selections require the production catalog fixture")
	}
	return i.image, nil, nil
}

func checkIdentityOnlyRepository(t *testing.T, ctx context.Context, origin, token, cloneURL string, profile environment.Profile, sessions *session.Service, runtime *dockerRuntime.Runtime) {
	t.Helper()
	remote, err := url.Parse(cloneURL)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{
		"repository_id": "42", "repository_origin": remote.Scheme + "://" + remote.Host,
		"checkout": map[string]string{"mode": "none"}, "exclude_from_recent_repositories": true,
		"profile_id": profile.ID, "profile_revision": profile.Revision, "capabilities": []string{"gitlab"}, "launch_mode": "headless",
	}
	response := apiRequestOneOf(t, origin, token, http.MethodPost, "/v1/sessions", "identity-only-repository", body, http.StatusAccepted, http.StatusCreated)
	var created struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, response, &created)
	id := created.Session.ID
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := sessions.Delete(cleanup, "owner", id, true); err != nil {
			t.Error(err)
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for !created.Session.ReadyForWork && created.Session.Status != session.StateFailed && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		response := apiRequest(t, origin, token, http.MethodGet, "/v1/sessions/"+id, "", nil, http.StatusOK)
		decodeResponse(t, response, &created)
	}
	preparation := created.Session.ProjectPreparation
	if !created.Session.ReadyForWork || created.Session.RepositoryID != "42" || created.Session.RepositoryPath != "fixture/project" ||
		preparation == nil || preparation.State != "not_configured" {
		t.Fatalf("identity-only Sandbox: ready=%t repository=%q path=%q preparation=%+v",
			created.Session.ReadyForWork, created.Session.RepositoryID, created.Session.RepositoryPath, preparation)
	}
	durable, err := sessions.Get(ctx, "owner", id)
	if err != nil {
		t.Fatal(err)
	}
	if preparation := durable.Lifecycle.ProjectPreparation; preparation == nil || preparation.Spec.Mode != "none" {
		t.Fatalf("identity-only Sandbox saved the wrong preparation: %+v", preparation)
	}
	output, err := appRuntime.RunManaged(ctx, runtime, durable.RuntimeIdentity(), appRuntime.RunRequest{
		Argv:       []string{"/bin/sh", "-ec", `test ! -e /workspace/repo/.git && test ! -e /workspace/repo/README.md && test -s "$HOME/.netrc"`},
		WorkingDir: "/workspace", Timeout: 5 * time.Second,
	})
	if err != nil || output.ExitCode != 0 {
		t.Fatalf("identity-only runtime must have credentials and no default branch files: %+v, %v", output, err)
	}
}

func apiRequest(t *testing.T, base, token, method, path, idempotency string, body any, want int) *http.Response {
	t.Helper()
	return apiRequestOneOf(t, base, token, method, path, idempotency, body, want)
}

func ownerAPIRequest(t *testing.T, base, sessionToken, method, path string, want int) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sessionToken})
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != want {
		value, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("%s %s status=%d want=%d body=%s", method, path, response.StatusCode, want, strings.TrimSpace(string(value)))
	}
	return response
}

func apiRequestOneOf(t *testing.T, base, token, method, path, idempotency string, body any, wants ...int) *http.Response {
	t.Helper()
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, base+path, payload)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if idempotency != "" {
		request.Header.Set("Idempotency-Key", idempotency)
	}
	// Fail at the HTTP boundary before the outer Docker workload deadline.
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("%s %s request: %v", method, path, err)
	}
	accepted := false
	for _, want := range wants {
		accepted = accepted || response.StatusCode == want
	}
	if !accepted {
		value, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("%s %s status=%d want one of %v body=%s", method, path, response.StatusCode, wants, strings.TrimSpace(string(value)))
	}
	return response
}

func decodeResponse(t *testing.T, response *http.Response, destination any) {
	t.Helper()
	defer response.Body.Close()
	if err := json.NewDecoder(response.Body).Decode(destination); err != nil {
		t.Fatal(err)
	}
}

func mustManaged(t *testing.T, ctx context.Context, runtime appRuntime.SandboxRuntime) []appRuntime.Sandbox {
	t.Helper()
	items, err := runtime.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func seedCoreCatalogE2E(t *testing.T, ctx context.Context, s *mongodb.Store, config tools.ServiceConfig, id string, releases []tools.Release, latest string) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.PublishCoreMetadata(ctx, id, releases); err != nil {
		t.Fatal(err)
	}
	key := config.ComponentKey("tools", id)
	if _, err := s.RequestComponentCatalog(ctx, key, tools.CatalogRequest{Action: "ensure"}, now); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := s.ClaimComponentCatalog(ctx, "fixture", key.Source, now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("fixture claim=%v,%v", ok, err)
	}
	chunk := tools.CatalogChunk{Complete: true}
	for _, r := range releases {
		record := tools.ComponentRelease{Version: r.Version, Backend: "fixture", SourceIdentity: r.SourceIdentity}
		chunk.Releases = append(chunk.Releases, record)
		if r.Version == latest {
			chunk.Latest = &tools.ComponentLatest{Release: record, ObservedAt: now, ValidUntil: now.Add(time.Hour)}
		}
	}
	chunk.Continuation.Releases = chunk.Releases
	if ok, err := s.PublishComponentCatalogChunk(ctx, claim, chunk, now); err != nil || !ok {
		t.Fatalf("fixture publication=%v,%v", ok, err)
	}
}

// e2eConversationEngine is the conversation engine on the store, bound to
// the terminal service at construction as the Manager binds it:
// a sandbox close stops its open conversation first; without the engine it
// would stay stopping.
func e2eConversationEngine(t *testing.T, store *mongodb.Store, sessions *session.Service, executions *execution.Service) *conversation.Service {
	t.Helper()
	engine := conversation.NewService(store, sessions, executions, slog.New(slog.NewTextHandler(io.Discard, nil)))
	engine.SetQuestionStore(store)
	t.Cleanup(engine.Close)
	return engine
}

// e2eCloseConversations is the engine a sandbox close stops conversations
// through. The Manager has one engine for its lifetime; the external consumer
// replaces the execution service, and its conversation engine with it.
type e2eCloseConversations struct {
	mu      sync.RWMutex
	current terminalDomain.CloseConversations
}

func (c *e2eCloseConversations) replace(next terminalDomain.CloseConversations) {
	c.mu.Lock()
	c.current = next
	c.mu.Unlock()
}

func (c *e2eCloseConversations) engine() terminalDomain.CloseConversations {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.current
}

func (c *e2eCloseConversations) OpenConversationID(ctx context.Context, ownerID, sessionID string) (string, error) {
	return c.engine().OpenConversationID(ctx, ownerID, sessionID)
}

func (c *e2eCloseConversations) StopConversation(ctx context.Context, ownerID, id string) (bool, error) {
	return c.engine().StopConversation(ctx, ownerID, id)
}

// bindE2EConversationEngine makes the terminal service the engine's close
// fence and recovers the engine, as the Manager does after construction.
func bindE2EConversationEngine(t *testing.T, ctx context.Context, engine *conversation.Service, terminals *terminalDomain.Service) {
	t.Helper()
	engine.SetSessionFence(terminals)
	recoveryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := engine.Recover(recoveryCtx); err != nil {
		t.Fatalf("recover conversations: %v", err)
	}
}
