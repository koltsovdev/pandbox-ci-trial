package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func lifecycleRegressionService(t *testing.T, runtime appRuntime.SandboxRuntime, versions OwnerSessionVersions) *Service {
	t.Helper()
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, versions, runtime, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetManagerGeneration(1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	return service
}

func lifecycleRegressionMetadata(phase codexConnectionPhase, step codexConnectionStep) codexConnectionMetadata {
	return codexConnectionMetadata{
		SchemaVersion: codexConnectionSchemaVersion, Revision: 1, ManagerGeneration: 1,
		Phase: phase, Step: step, OperationID: "regression-operation",
		SpecFingerprint: strings.Repeat("a", 64), Generation: "regression-generation",
		SessionID: "login-regression-generation", ContainerID: "owner-container",
		Image: "sha256:base", ToolImage: "sha256:tool", Acceptance: codexAcceptancePending,
		OwnerVersion: 1, CreatedAt: time.Now().UTC(), LoginDeadline: time.Now().Add(15 * time.Minute),
	}
}

func reserveLifecycleRegression(t *testing.T, service *Service, metadata codexConnectionMetadata) *flowState {
	t.Helper()
	stored, outcome, err := service.connections.create(context.Background(), "owner", metadata)
	if err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("reserve outcome=%v err=%v", outcome, err)
	}
	return &flowState{ownerID: "owner", ownerVersion: 1, authGeneration: metadata.Generation, sandboxID: metadata.SessionID, containerID: metadata.ContainerID, connection: &stored.Record, cancel: func() {}, flow: codexLoginFlowReadModel(metadata)}
}

func TestRestartClosesPendingCodexRecoveryAndFencesLateOwner(t *testing.T) {
	runtime := &fakeRuntime{}
	old := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	pending := lifecycleRegressionMetadata(connectionRecovering, stepResolveSpec)
	pending.ContainerID = ""
	pending.ContainerDispatch = dispatchNotStarted
	pending.Recovery = &codexOwnerRecovery{Step: recoveryAdopt}
	oldFlow := reserveLifecycleRegression(t, old, pending)
	if err := old.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	current := restartedLifecycleRegressionService(t, old, runtime)
	if err := current.drainCodexConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := current.LoginFlow("owner", pending.Generation); !errors.Is(err, ErrLoginFlowNotFound) {
		t.Fatalf("old login still present: %v", err)
	}
	next := lifecycleRegressionMetadata(connectionProvisioning, stepResolveSpec)
	next.ManagerGeneration, next.Generation, next.SessionID = 2, "new-login", "login-new"
	reserveLifecycleRegression(t, current, next)
	if err := old.recordLateCodexOwner(t.Context(), oldFlow, codexOwnerIdentity(pending)); !errors.Is(err, errCodexLifecycleChanged) {
		t.Fatalf("old callback was not fenced: %v", err)
	}
	stored, err := current.connections.load(t.Context(), "owner")
	if err != nil || stored.Metadata.Generation != next.Generation || stored.Metadata.Revision != next.Revision {
		t.Fatalf("replacement changed: %+v, %v", stored.Metadata, err)
	}
}

type interruptedCodexCreateRuntime struct {
	*fakeRuntime
	requests chan appRuntime.ProvisioningSpec
}

func (r *interruptedCodexCreateRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	select {
	case r.requests <- spec:
	case <-ctx.Done():
		return appRuntime.ProvisioningResult{}, ctx.Err()
	}
	return r.fakeRuntime.EnsureSandbox(ctx, spec)
}

func TestManagerRestartContinuesAmbiguousCodexOwnerCreate(t *testing.T) {
	for _, phase := range []codexConnectionPhase{connectionProvisioning, connectionRecovering} {
		t.Run(string(phase), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			runtime := &interruptedCodexCreateRuntime{fakeRuntime: &fakeRuntime{}, requests: make(chan appRuntime.ProvisioningSpec, 1)}
			old := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
			pending := lifecycleRegressionMetadata(phase, stepEnsureContainer)
			base, tool := fixtureLegacyCodexBinding()
			pending.Image, pending.LocalImage = base.ImageID, base
			pending.ToolImage, pending.ToolLocalImage, pending.ToolArtifact = tool.LocalImage.ImageID, tool.LocalImage, &tool
			pending.AgentEnvironment = []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + pending.Generation}
			if phase == connectionRecovering {
				predecessor := codexOwnerIdentity(pending)
				predecessor.SessionID = "previous-login-owner"
				pending.Recovery = &codexOwnerRecovery{Step: "provision_candidate", StopConfirmed: true, Predecessor: predecessor}
				home, err := runtime.AdoptCodexOwnerHome(ctx, predecessor, pending.Generation)
				if err != nil {
					t.Fatal(err)
				}
				pending.PrivateHome = &home
			}
			// The old manager persisted the dispatch marker and died before Create.
			pending.ContainerDispatch, pending.ContainerID = dispatchStarted, ""
			reserveLifecycleRegression(t, old, pending)
			if err := old.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			current := restartedLifecycleRegressionService(t, old, runtime)
			if err := current.reconcileCodexConnection(ctx); err != nil {
				t.Fatal(err)
			}
			current.StartCoordinator()
			select {
			case spec := <-runtime.requests:
				if spec.OperationID != pending.OperationID || spec.SpecFingerprint != pending.SpecFingerprint || spec.SessionID != pending.SessionID {
					t.Fatalf("replacement changed the frozen owner operation: %+v", spec)
				}
			case <-ctx.Done():
				stored, _ := current.connections.load(t.Context(), "owner")
				t.Fatalf("replacement never continued the owner Create: phase=%s step=%s", stored.Metadata.Phase, stored.Metadata.Step)
			}
			if flow := waitForLoginFlowTerminal(t, ctx, current, pending.Generation); flow.Status != "connected" {
				t.Fatalf("resumed login did not connect: %+v", flow)
			}
		})
	}
}

func TestManagerRestartClosesCodexLoginOutsideAmbiguousCreate(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		phase     codexConnectionPhase
		step      codexConnectionStep
		dispatch  codexDispatchState
		container string
	}{
		{name: "before dispatch marker", phase: connectionProvisioning, step: stepEnsureContainer, dispatch: dispatchNotStarted},
		{name: "known owner", phase: connectionProvisioning, step: stepEnsureContainer, dispatch: dispatchStarted, container: "owner-container"},
		{name: "authorizing before PTY", phase: connectionAuthorizing, step: stepEnsureDeviceLogin, dispatch: dispatchStarted, container: "owner-container"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runtime := &lifecycleCountingCreateRuntime{fakeRuntime: &fakeRuntime{}}
			old := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
			pending := lifecycleRegressionMetadata(scenario.phase, scenario.step)
			pending.ContainerDispatch, pending.ContainerID = scenario.dispatch, scenario.container
			reserveLifecycleRegression(t, old, pending)
			if err := old.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			current := restartedLifecycleRegressionService(t, old, runtime)
			if err := current.drainCodexConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := current.LoginFlow("owner", pending.Generation); !errors.Is(err, ErrLoginFlowNotFound) || runtime.ensures.Load() != 0 {
				t.Fatalf("interrupted login remained or attempted Create: ensures=%d err=%v", runtime.ensures.Load(), err)
			}
		})
	}
}

func restartedLifecycleRegressionService(t *testing.T, previous *Service, runtime appRuntime.SandboxRuntime) *Service {
	t.Helper()
	current, err := NewService(t.Context(), previous.credentials, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base-image", "codex-image", previous.logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Shutdown(context.Background()) })
	if err := current.SetManagerGeneration(2); err != nil {
		t.Fatal(err)
	}
	return current
}

type lifecycleTransientTerminalRepository struct {
	terminal.Repository
	record         terminal.Record
	fail           atomic.Bool
	read           chan struct{}
	once           sync.Once
	commandStarted chan struct{}
	commandRelease chan struct{}
	commandOnce    sync.Once
}

func (r *lifecycleTransientTerminalRepository) TerminalByOperation(ctx context.Context, _, _ string) (terminal.Record, error) {
	if r.commandStarted != nil {
		r.commandOnce.Do(func() { close(r.commandStarted) })
		select {
		case <-ctx.Done():
			return terminal.Record{}, ctx.Err()
		case <-r.commandRelease:
		}
	}
	return r.record, nil
}

func (r *lifecycleTransientTerminalRepository) TerminalByID(context.Context, string) (terminal.Record, error) {
	if r.fail.CompareAndSwap(true, false) {
		r.once.Do(func() { close(r.read) })
		return terminal.Record{}, io.ErrUnexpectedEOF
	}
	return r.record, nil
}

func TestCodexLifecycleRetainsLoginOwnerAcrossTransientTerminalRead(t *testing.T) {
	runtime := &fakeRuntime{}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	metadata := lifecycleRegressionMetadata(connectionAuthorizing, stepEnsureDeviceLogin)
	metadata.RuntimeIncarnation = "owner-incarnation"
	metadata.LoginTransport = codexLoginTransportTerminalV1
	metadata.LoginExecutionID = "codex-login-" + metadata.Generation
	request := terminal.OpenRequest{ID: metadata.LoginExecutionID, OwnerID: "owner", SessionID: metadata.SessionID, OperationID: metadata.LoginExecutionID, Purpose: terminal.PurposeCodexLogin, TargetGeneration: metadata.Generation, Title: "Connect Codex", Argv: appRuntime.CodexAuthArgv("login", "--device-auth"), WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=/home/sandbox/.codex-owner"}, Columns: 120, Rows: 32}
	metadata.LoginFingerprint, _ = terminal.CommandFingerprint(request)
	repository := &lifecycleTransientTerminalRepository{read: make(chan struct{}), record: terminal.Record{ID: request.ID, OwnerID: "owner", SessionID: metadata.SessionID, OperationID: request.OperationID, Purpose: terminal.PurposeCodexLogin, TargetGeneration: metadata.Generation, Generation: 1, RequestFingerprint: metadata.LoginFingerprint, State: terminal.StateRunning, RuntimeIncarnation: metadata.RuntimeIncarnation}}
	repository.fail.Store(true)
	terminalService, err := terminal.NewService(context.Background(), repository, &session.Service{}, runtime, service.logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(terminalService.Shutdown)
	terminalService.SetLoginTargetResolver(service)
	if err := service.SetLoginTerminalService(terminalService); err != nil {
		t.Fatal(err)
	}
	runtime.createdSpec = appRuntime.SandboxSpec{SessionID: metadata.SessionID, AgentEnvironment: []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + metadata.Generation}}
	state := reserveLifecycleRegression(t, service, metadata)
	repository.commandStarted, repository.commandRelease = make(chan struct{}), make(chan struct{})
	published := make(chan struct{}, 1)
	service.SetChangeNotifier(func(string) {
		service.mu.Lock()
		ready := state.flow.Terminal != nil
		service.mu.Unlock()
		if ready {
			select {
			case published <- struct{}{}:
			default:
			}
		}
	})
	ctx, cancel := context.WithCancel(service.ctx)
	defer cancel()
	state.cancel = cancel
	service.mu.Lock()
	service.flows[metadata.Generation] = state
	service.wg.Add(1)
	service.mu.Unlock()
	go func() {
		defer service.wg.Done()
		service.runCodexLogin(ctx, state)
	}()
	select {
	case <-repository.commandStarted:
	case <-time.After(time.Second):
		t.Fatal("login command was not requested")
	}
	// The initial stage notification has already passed the production300ms
	// coalescing window before EnsureCommand can publish its terminal.
	time.Sleep(350 * time.Millisecond)
	close(repository.commandRelease)
	select {
	case <-published:
	case <-time.After(time.Second):
		t.Fatal("delayed login terminal was not published")
	}
	select {
	case <-repository.read:
	case <-time.After(time.Second):
		t.Fatal("observer did not consume injected read fault")
	}
	time.Sleep(400 * time.Millisecond)
	stored, err := service.connections.load(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Metadata.Phase != connectionAuthorizing || stored.Metadata.Closing {
		t.Fatalf("transient read acquired destructive lifecycle authority: %+v", stored.Metadata)
	}
	cancel()
}

type lifecycleInstallerRetryRuntime struct {
	*fakeRuntime
	ensures atomic.Int32
	second  chan struct{}
	once    sync.Once
}

func (runtime *lifecycleInstallerRetryRuntime) EnsureToolInstaller(ctx context.Context, spec appRuntime.ToolInstallerSpec) (appRuntime.ProvisioningResult, error) {
	result, _ := runtime.fakeRuntime.EnsureToolInstaller(ctx, spec)
	if runtime.ensures.Add(1) == 1 {
		result.Outcome = appRuntime.OutcomeUnknown
		return result, errors.New("transient start failure")
	}
	runtime.once.Do(func() { close(runtime.second) })
	<-ctx.Done()
	return appRuntime.ProvisioningResult{}, ctx.Err()
}

func TestCodexLifecycleReensuresInstallerAfterUnknownStart(t *testing.T) {
	runtime := &lifecycleInstallerRetryRuntime{fakeRuntime: &fakeRuntime{}, second: make(chan struct{})}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	metadata := lifecycleRegressionMetadata(connectionProvisioning, stepEnsureTools)
	state := reserveLifecycleRegression(t, service, metadata)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, _, err := service.provisionCodexOwner(ctx, state); done <- err }()
	select {
	case <-runtime.second:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("installer start was not retried")
	}
	<-done
	if runtime.ensures.Load() < 2 {
		t.Fatalf("EnsureToolInstaller calls=%d, want at least 2", runtime.ensures.Load())
	}
}

func TestCodexLifecycleResumesAtVerification(t *testing.T) {
	runtime := &fakeRuntime{}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	metadata := lifecycleRegressionMetadata(connectionVerifying, stepVerifyAndAccept)
	metadata.LoginExecutionID = "codex-login-regression-generation"
	metadata.LoginFingerprint = strings.Repeat("b", 64)
	metadata.RuntimeIncarnation = "owner-incarnation"
	runtime.createdSpec = appRuntime.SandboxSpec{SessionID: metadata.SessionID, AgentEnvironment: []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + metadata.Generation}}
	state := reserveLifecycleRegression(t, service, metadata)
	service.flows[state.flow.ID] = state
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	service.runCodexLogin(ctx, state)
	stored, err := service.connections.load(context.Background(), "owner")
	if err != nil || stored.Metadata.Phase != connectionActive || state.flow.Status != "connected" {
		t.Fatalf("phase=%s flow=%s err=%v", stored.Metadata.Phase, state.flow.Status, err)
	}
}

type lifecycleBlockedResolveRuntime struct {
	*fakeRuntime
	entered chan struct{}
	exited  chan struct{}
	creates atomic.Int32
}

func (runtime *lifecycleBlockedResolveRuntime) VerifyLocalImage(ctx context.Context, _ artifact.LocalImage) error {
	close(runtime.entered)
	<-ctx.Done()
	close(runtime.exited)
	return ctx.Err()
}

func (runtime *lifecycleBlockedResolveRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	runtime.creates.Add(1)
	return runtime.fakeRuntime.EnsureSandbox(ctx, spec)
}

func TestCodexLifecycleCancelBeforeCreateReleasesReservation(t *testing.T) {
	runtime := &lifecycleBlockedResolveRuntime{fakeRuntime: &fakeRuntime{}, entered: make(chan struct{}), exited: make(chan struct{})}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	service.StartCoordinator()
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	<-runtime.entered
	if err := service.CancelLogin("owner", flow.ID); err != nil {
		t.Fatal(err)
	}
	<-runtime.exited
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err = service.connections.load(context.Background(), "owner")
		if errors.Is(err, credentials.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reservation remains after cancel: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if runtime.creates.Load() != 0 {
		t.Fatalf("container creates=%d, want 0", runtime.creates.Load())
	}
}

type lifecycleDispatchMarkerRepository struct {
	*credentialRepository
	service                  *credentials.Service
	marked                   chan struct{}
	release                  chan struct{}
	once                     sync.Once
	failProofOnce            bool
	proofFailures            atomic.Int32
	loseAppliedProofResponse bool
	proofResponseLost        atomic.Bool
	readFailuresAfterProof   atomic.Int32
}

func (repository *lifecycleDispatchMarkerRepository) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	if repository.proofResponseLost.Load() {
		for {
			remaining := repository.readFailuresAfterProof.Load()
			if remaining <= 0 || repository.readFailuresAfterProof.CompareAndSwap(remaining, remaining-1) {
				if remaining > 0 {
					return credentials.Record{}, errors.New("transient Mongo failover during proof read-back")
				}
				break
			}
		}
	}
	return repository.credentialRepository.CredentialByID(ctx, id)
}

func (repository *lifecycleDispatchMarkerRepository) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	if repository.failProofOnce && repository.proofFailures.Load() == 0 {
		raw, readErr := repository.service.Get(context.Background(), record.OwnerID, "codex", "connection")
		if readErr == nil {
			var metadata codexConnectionMetadata
			if json.Unmarshal(raw, &metadata) == nil && metadata.Phase == connectionClosing && metadata.ContainerDispatch == dispatchStarted && repository.proofFailures.CompareAndSwap(0, 1) {
				return false, errors.New("transient Mongo failover while saving non-dispatch proof")
			}
		}
	}
	applied, err := repository.credentialRepository.ReplaceCredentialVersion(ctx, record, previous)
	if !applied || err != nil {
		return applied, err
	}
	if repository.loseAppliedProofResponse && repository.proofFailures.Load() > 0 && repository.proofResponseLost.CompareAndSwap(false, true) {
		return false, errors.New("Mongo applied proof but response was lost")
	}
	raw, readErr := repository.service.Get(context.Background(), record.OwnerID, "codex", "connection")
	if readErr == nil {
		var metadata codexConnectionMetadata
		if json.Unmarshal(raw, &metadata) == nil && metadata.Phase == connectionProvisioning && metadata.Step == stepEnsureContainer && metadata.ContainerDispatch == dispatchStarted {
			repository.once.Do(func() {
				close(repository.marked)
				<-repository.release
			})
		}
	}
	return applied, err
}

func TestCodexLifecycleNotDispatchedProofRetriesTransientStoreFailure(t *testing.T) {
	repository := &lifecycleDispatchMarkerRepository{
		credentialRepository:     &credentialRepository{records: map[string]credentials.Record{}},
		marked:                   make(chan struct{}),
		release:                  make(chan struct{}),
		failProofOnce:            true,
		loseAppliedProofResponse: true,
	}
	repository.readFailuresAfterProof.Store(1)
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	repository.service = credentialService
	runtime := &lifecycleCountingCreateRuntime{fakeRuntime: &fakeRuntime{}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetManagerGeneration(1); err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	t.Cleanup(func() {
		release.Do(func() { close(repository.release) })
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	service.StartCoordinator()
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-repository.marked:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch marker was not persisted")
	}
	if err := service.CancelLogin("owner", flow.ID); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(repository.release) })

	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err = service.connections.load(context.Background(), "owner")
		if errors.Is(err, credentials.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			stored, _ := service.connections.load(context.Background(), "owner")
			t.Fatalf("reservation remains after transient proof failure: phase=%s step=%s dispatch=%s reason=%s err=%v", stored.Metadata.Phase, stored.Metadata.Step, stored.Metadata.ContainerDispatch, stored.Metadata.CloseReason, err)
		}
		time.Sleep(time.Millisecond)
	}
	if failures := repository.proofFailures.Load(); failures != 1 {
		t.Fatalf("injected proof failures=%d, want 1", failures)
	}
	if !repository.proofResponseLost.Load() || repository.readFailuresAfterProof.Load() != 0 {
		t.Fatalf("lost response/read-back faults were not exercised: lost=%t remaining_reads=%d", repository.proofResponseLost.Load(), repository.readFailuresAfterProof.Load())
	}
	if calls := runtime.ensures.Load(); calls != 0 {
		t.Fatalf("EnsureSandbox calls=%d, want 0", calls)
	}
}

type lifecycleSilentProofRepository struct {
	*credentialRepository
	block   string
	entered chan bool
	calls   atomic.Int32
}

func (repository *lifecycleSilentProofRepository) waitForRPC(ctx context.Context) error {
	if repository.calls.Add(1) != 1 {
		return nil
	}
	_, bounded := ctx.Deadline()
	repository.entered <- bounded
	<-ctx.Done()
	return ctx.Err()
}

func (repository *lifecycleSilentProofRepository) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	if repository.block == "read" {
		if err := repository.waitForRPC(ctx); err != nil {
			return credentials.Record{}, err
		}
	}
	return repository.credentialRepository.CredentialByID(ctx, id)
}

func (repository *lifecycleSilentProofRepository) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	if repository.block == "write" {
		if err := repository.waitForRPC(ctx); err != nil {
			return false, err
		}
	}
	return repository.credentialRepository.ReplaceCredentialVersion(ctx, record, previous)
}

func TestCodexLifecycleNotDispatchedProofBoundsEachRepositoryAttempt(t *testing.T) {
	for _, operation := range []string{"read", "write"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mutationCtx, cancelMutation := context.WithCancel(context.Background())
				repository := &lifecycleSilentProofRepository{
					credentialRepository: &credentialRepository{records: map[string]credentials.Record{}},
					block:                operation,
					entered:              make(chan bool, 1),
				}
				vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
				credentialService, _ := credentials.NewService(repository, vault)
				service, err := NewServiceWithMutationContext(context.Background(), mutationCtx, credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base", "tool", slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					t.Fatal(err)
				}
				if err := service.SetManagerGeneration(1); err != nil {
					t.Fatal(err)
				}
				metadata := lifecycleRegressionMetadata(connectionClosing, stepCleanupInstaller)
				metadata.ContainerID = ""
				metadata.ContainerDispatch = dispatchStarted
				state := reserveLifecycleRegression(t, service, metadata)
				done := make(chan error, 1)
				joined := false
				go func() {
					done <- service.recordCodexOwnerNotDispatched(service.mutationCtx, state, metadata.OperationID)
				}()
				defer func() {
					cancelMutation()
					if !joined {
						select {
						case <-done:
						case <-time.After(time.Second):
							t.Error("proof worker did not exit after manager cancellation")
						}
					}
					shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), time.Second)
					defer cancelShutdown()
					if err := service.Shutdown(shutdownCtx); err != nil {
						t.Error(err)
					}
				}()
				select {
				case bounded := <-repository.entered:
					if !bounded {
						t.Fatalf("%s proof RPC has no per-attempt deadline", operation)
					}
				case <-time.After(time.Second):
					t.Fatal("proof RPC was not reached")
				}
				time.Sleep(30 * time.Second)
				synctest.Wait()
				select {
				case err := <-done:
					joined = true
					if err != nil {
						t.Fatalf("proof failed instead of retrying: %v", err)
					}
					stored, err := service.connections.load(context.Background(), "owner")
					if err != nil || stored.Metadata.ContainerDispatch != dispatchNotStarted {
						t.Fatalf("proof not durable: %+v err=%v", stored.Metadata, err)
					}
				default:
					t.Fatalf("proof remained blocked after per-attempt timeout; %s calls=%d", operation, repository.calls.Load())
				}
			})
		})
	}
}

type lifecycleCountingCreateRuntime struct {
	*fakeRuntime
	ensures atomic.Int32
}

func (runtime *lifecycleCountingCreateRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	runtime.ensures.Add(1)
	return runtime.fakeRuntime.EnsureSandbox(ctx, spec)
}

func TestCodexLifecycleCancelAfterDispatchMarkerPublishesNotDispatchedProof(t *testing.T) {
	repository := &lifecycleDispatchMarkerRepository{
		credentialRepository: &credentialRepository{records: map[string]credentials.Record{}},
		marked:               make(chan struct{}),
		release:              make(chan struct{}),
	}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	repository.service = credentialService
	runtime := &lifecycleCountingCreateRuntime{fakeRuntime: &fakeRuntime{}}
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetManagerGeneration(1); err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	t.Cleanup(func() {
		release.Do(func() { close(repository.release) })
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	service.StartCoordinator()
	flow, err := service.StartCodexLogin("owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-repository.marked:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch marker was not persisted")
	}
	if err := service.CancelLogin("owner", flow.ID); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(repository.release) })

	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err = service.connections.load(context.Background(), "owner")
		if errors.Is(err, credentials.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			stored, _ := service.connections.load(context.Background(), "owner")
			t.Fatalf("reservation remains after proven non-dispatch: phase=%s step=%s dispatch=%s reason=%s err=%v", stored.Metadata.Phase, stored.Metadata.Step, stored.Metadata.ContainerDispatch, stored.Metadata.CloseReason, err)
		}
		time.Sleep(time.Millisecond)
	}
	if calls := runtime.ensures.Load(); calls != 0 {
		t.Fatalf("EnsureSandbox calls=%d, want 0", calls)
	}
}

type lifecycleWaitingLoginRuntime struct {
	*fakeRuntime
	subscribed chan struct{}
	once       sync.Once
	mu         sync.Mutex
	loginID    string
	cancels    atomic.Int32
}

type lifecycleWaitingLoginBridge struct {
	appRuntime.AgentBridge
	runtime *lifecycleWaitingLoginRuntime
	waiting bool
}

func (runtime *lifecycleWaitingLoginRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.fakeRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &lifecycleWaitingLoginBridge{AgentBridge: bridge, runtime: runtime}, nil
}

func (bridge *lifecycleWaitingLoginBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	kind, _ := request["type"].(string)
	id, _ := request["execution_id"].(string)
	bridge.runtime.mu.Lock()
	if kind == "execution.start" && strings.Contains(string(raw), "--device-auth") {
		bridge.runtime.loginID = id
	}
	bridge.waiting = kind == "execution.subscribe" && id == bridge.runtime.loginID
	if kind == "execution.cancel" && id == bridge.runtime.loginID {
		bridge.runtime.cancels.Add(1)
	}
	bridge.runtime.mu.Unlock()
	return bridge.AgentBridge.Send(ctx, value)
}

func (bridge *lifecycleWaitingLoginBridge) Receive(ctx context.Context, value any) error {
	if bridge.waiting {
		bridge.runtime.once.Do(func() { close(bridge.runtime.subscribed) })
		<-ctx.Done()
		return ctx.Err()
	}
	return bridge.AgentBridge.Receive(ctx, value)
}

func TestCodexLifecycleShutdownDetachesDeviceLogin(t *testing.T) {
	runtime := &lifecycleWaitingLoginRuntime{fakeRuntime: &fakeRuntime{}, subscribed: make(chan struct{})}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	service.StartCoordinator()
	if _, err := service.StartCodexLogin("owner", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.subscribed:
	case <-time.After(3 * time.Second):
		t.Fatal("device login did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := service.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.connections.load(context.Background(), "owner"); err != nil || runtime.cancels.Load() != 0 || runtime.deleted.Load() != 0 {
		t.Fatalf("shutdown canceled durable login: cancels=%d deletes=%d err=%v", runtime.cancels.Load(), runtime.deleted.Load(), err)
	}
}

type lifecycleProjectionRuntime struct {
	*fakeRuntime
	calls        atomic.Int32
	firstEntered chan struct{}
	releaseFirst chan struct{}
}

func (runtime *lifecycleProjectionRuntime) ClearCodexAuthProjection(context.Context, string, string) error {
	if runtime.calls.Add(1) == 1 {
		close(runtime.firstEntered)
		<-runtime.releaseFirst
	}
	return nil
}

func TestCodexLifecycleCleanupHasSingleExternalOwner(t *testing.T) {
	runtime := &lifecycleProjectionRuntime{fakeRuntime: &fakeRuntime{}, firstEntered: make(chan struct{}), releaseFirst: make(chan struct{})}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	metadata := lifecycleRegressionMetadata(connectionClosing, stepClearProjection)
	metadata.Closing = true
	metadata.Retry.Reason = "projection_revoke_unconfirmed"
	reserveLifecycleRegression(t, service, metadata)
	service.StartCoordinator()
	<-runtime.firstEntered
	done := make(chan error, 1)
	go func() { done <- service.Disconnect(context.Background(), "owner", "codex") }()
	time.Sleep(50 * time.Millisecond)
	if runtime.calls.Load() != 1 {
		t.Fatalf("concurrent projection cleanup calls=%d", runtime.calls.Load())
	}
	close(runtime.releaseFirst)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if runtime.calls.Load() != 1 {
		t.Fatalf("projection cleanup calls=%d, want 1", runtime.calls.Load())
	}
}

func TestCodexLifecycleLegacyAcceptanceRechecksBrowserAuthority(t *testing.T) {
	versions := &mutableOwnerVersions{}
	versions.value.Store(1)
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire("regression-generation", time.Now().Add(time.Minute), time.Now().Add(time.Hour))}
	runtime.onReceive = func() { versions.value.Store(2) }
	service := lifecycleRegressionService(t, runtime, versions)
	metadata := lifecycleRegressionMetadata("", "")
	metadata.SchemaVersion, metadata.ManagerGeneration, metadata.Phase = 0, 0, ""
	reserveLifecycleRegression(t, service, metadata)
	if err := service.reconcileCodexConnection(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, err := service.connections.load(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Metadata.Acceptance == codexAcceptanceAccepted {
		t.Fatalf("revoked browser session accepted: %+v", stored.Metadata)
	}
}
