package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/httpapi"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/storage"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestRunServesWithAnUnavailableConfirmationSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var logs bytes.Buffer
	store := &fakePersistenceStore{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	result := make(chan error, 1)
	socket := t.TempDir() // An occupied path the Manager must leave alone.
	go func() {
		result <- runWithDependencies(ctx, func(key string) string {
			switch key {
			case "PANDBOX_ENCRYPTION_KEY":
				return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
			case "PANDBOX_ENVIRONMENT_PROBE_SOCKET":
				return socket
			default:
				return ""
			}
		}, slog.New(slog.NewTextHandler(&logs, nil)), func(string, string) (net.Listener, error) {
			return listener, nil
		}, func(context.Context, string) (persistenceStore, error) { return store, nil },
			func(context.Context, string, *slog.Logger) (sandboxRuntime, error) { return &fakeSandboxRuntime{}, nil })
	}()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/ready", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(request)
	cancel()
	runErr := <-result
	if err != nil {
		t.Fatalf("request failed with unavailable confirmation RPC: %v (manager: %v)", err, runErr)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || runErr != nil {
		t.Fatalf("readiness = %d, manager error = %v", resp.StatusCode, runErr)
	}
	if !strings.Contains(logs.String(), "sandbox_confirmation_unavailable") {
		t.Fatal("the confirmation listener failure was not logged")
	}
}

func TestRunReportsSynchronousBindErrorAndClosesStore(t *testing.T) {
	bindErr := errors.New("address unavailable")
	getenv := func(name string) string {
		if name == "PANDBOX_ENCRYPTION_KEY" {
			return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		}
		return ""
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := &fakePersistenceStore{}
	openStore := func(_ context.Context, uri string) (persistenceStore, error) {
		if uri != "mongodb://127.0.0.1:27017/pandbox" {
			t.Fatalf("MongoDB URI = %q, want default", uri)
		}
		return store, nil
	}

	err := runWithDependencies(context.Background(), getenv, logger, func(network, address string) (net.Listener, error) {
		if network != "tcp" || address != "127.0.0.1:8080" {
			t.Fatalf("listen(%q, %q), want tcp and default address", network, address)
		}
		return nil, bindErr
	}, openStore, func(context.Context, string, *slog.Logger) (sandboxRuntime, error) { return &fakeSandboxRuntime{}, nil })
	if !errors.Is(err, bindErr) || !strings.Contains(err.Error(), "listen on 127.0.0.1:8080") {
		t.Fatalf("runWithListen() error = %v, want wrapped bind error", err)
	}

	if store.closeCalls.Load() != 1 {
		t.Fatalf("store Close() calls = %d, want 1", store.closeCalls.Load())
	}
}

func TestRunAuditsSandboxDeletionWithoutRequestingStorageMeasurement(t *testing.T) {
	now := time.Now().UTC()
	lifecycle := session.NewLifecycle("sandbox", now)
	lifecycle.OwnerGeneration = 1
	lifecycle.Delete = &session.DeleteLifecycle{OperationID: "delete", Step: session.StepConfirmDeleted, RequestedAt: now}
	store := &pendingDeletionStore{record: session.Record{ID: "sandbox", OwnerID: auth.OwnerID, Status: session.StateDeleting, Lifecycle: lifecycle}}
	deleted := make(chan struct{}, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
		if attr.Key == "action" && attr.Value.String() == "delete_completed" {
			deleted <- struct{}{}
		}
		return attr
	}}))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bindErr := errors.New("test listener closed")
	err := runWithDependencies(ctx,
		func(name string) string {
			if name == "PANDBOX_ENCRYPTION_KEY" {
				return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
			}
			return ""
		}, logger,
		func(string, string) (net.Listener, error) {
			select {
			case <-deleted:
				return nil, bindErr
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		func(context.Context, string) (persistenceStore, error) { return store, nil },
		func(context.Context, string, *slog.Logger) (sandboxRuntime, error) { return &fakeSandboxRuntime{}, nil },
	)
	if !errors.Is(err, bindErr) {
		t.Fatalf("manager did not audit the completed deletion: %v", err)
	}
	if requests := store.storageRequests.Load(); requests != 0 {
		t.Fatalf("deletion requested %d storage measurements", requests)
	}
}

type pendingDeletionStore struct {
	fakePersistenceStore
	storage.Repository
	record          session.Record
	storageRequests atomic.Int32
}

func (s *pendingDeletionStore) ListRecoverableSessions(context.Context) ([]session.Record, error) {
	return []session.Record{s.record}, nil
}

func (s *pendingDeletionStore) SessionByID(context.Context, string) (session.Record, error) {
	return s.record, nil
}

func (s *pendingDeletionStore) CommitSessionLifecycle(_ context.Context, _ string, _, _ int64, _ string, patch session.LifecyclePatch, _ time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	if patch.Status == nil || *patch.Status != session.StateDeleted {
		return session.Record{}, session.LifecycleConflict, nil
	}
	deleted := s.record
	deleted.Status, deleted.Lifecycle = *patch.Status, patch.Lifecycle
	return deleted, session.LifecycleApplied, nil
}

func (s *pendingDeletionStore) RequestStorageMeasurement(context.Context) error {
	s.storageRequests.Add(1)
	return nil
}

func TestRunRejectsSecondManagerBeforeOpeningDocker(t *testing.T) {
	getenv := func(name string) string {
		if name == "PANDBOX_ENCRYPTION_KEY" {
			return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		}
		return ""
	}
	store := &fakePersistenceStore{lockDenied: true}
	runtimeOpened := false
	err := runWithDependencies(context.Background(), getenv, slog.New(slog.NewTextHandler(io.Discard, nil)), net.Listen,
		func(context.Context, string) (persistenceStore, error) { return store, nil },
		func(context.Context, string, *slog.Logger) (sandboxRuntime, error) {
			runtimeOpened = true
			return &fakeSandboxRuntime{}, nil
		},
	)
	if !errors.Is(err, installation.ErrAlreadyRunning) {
		t.Fatalf("run error = %v, want ErrAlreadyRunning", err)
	}
	if runtimeOpened {
		t.Fatal("Docker runtime opened before exclusive manager lock")
	}
	if store.initializeCalls.Load() != 0 {
		t.Fatal("MongoDB schema initialized before exclusive manager lock")
	}
}

func TestResourceCollectorFinishesBeforeManagerReleasesItsLease(t *testing.T) {
	for _, graceful := range []bool{true, false} {
		process, cancel := context.WithCancel(t.Context())
		manager, err := installation.Acquire(process, &fakePersistenceStore{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		collector := &recordingResourceCollector{}
		stop := startResourceCollector(process, manager, collector)
		if graceful {
			cancel()
		} else if err := manager.Close(); err != nil {
			cancel()
			stop()
			t.Fatal(err)
		}
		stop()
		if graceful && (collector.finalCtx != manager.MutationContext() || collector.finalCtx.Err() != nil || !collector.finalAfterRun) {
			t.Error("the last point must run after the collector drains and under the Manager's live mutation context")
		}
		if !graceful && collector.finalCtx != nil {
			t.Error("a fenced collector attempted a final snapshot")
		}
		if graceful {
			if err := manager.Close(); err != nil {
				t.Error(err)
			}
		}
		cancel()
	}
}

type recordingResourceCollector struct {
	stopped, finalAfterRun bool
	finalCtx               context.Context
}

func (c *recordingResourceCollector) RunCollector(ctx context.Context, _ time.Duration, _ uint64) {
	<-ctx.Done()
	c.stopped = true
}

func (c *recordingResourceCollector) CollectFinal(ctx context.Context, _ uint64) {
	c.finalAfterRun = c.stopped
	c.finalCtx = ctx
}

func TestRunRejectsMissingOwnerBeforeOpeningDockerOrListener(t *testing.T) {
	getenv := func(name string) string {
		if name == "PANDBOX_ENCRYPTION_KEY" {
			return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		}
		return ""
	}
	store := &fakePersistenceStore{ownerMissing: true}
	runtimeOpened, listenerOpened := false, false
	err := runWithDependencies(context.Background(), getenv, slog.New(slog.NewTextHandler(io.Discard, nil)),
		func(string, string) (net.Listener, error) {
			listenerOpened = true
			return nil, errors.New("unexpected listen")
		},
		func(context.Context, string) (persistenceStore, error) { return store, nil },
		func(context.Context, string, *slog.Logger) (sandboxRuntime, error) {
			runtimeOpened = true
			return &fakeSandboxRuntime{}, nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), "auth bootstrap") {
		t.Fatalf("run error = %v, want bootstrap instruction", err)
	}
	if runtimeOpened || listenerOpened {
		t.Fatalf("runtimeOpened=%t listenerOpened=%t before owner bootstrap", runtimeOpened, listenerOpened)
	}
}

func TestServeAlwaysStopsExecutionsAfterForcedHTTPShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	forcedClosed := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(requestStarted)
		<-request.Context().Done()
		close(forcedClosed)
		<-releaseRequest
	})}
	ctx, cancel := context.WithCancel(context.Background())
	shutdown := &recordingExecutionShutdown{called: make(chan struct{})}
	readiness := httpapi.NewReadiness()
	result := make(chan error, 1)
	go func() {
		result <- serveAndShutdownExecutions(ctx, context.Background(), server, listener, readiness, 20*time.Millisecond, shutdown)
	}()
	responseDone := make(chan struct{})
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if requestErr == nil {
			response.Body.Close()
		}
		close(responseDone)
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("HTTP request did not start")
	}
	cancel()
	select {
	case <-shutdown.called:
	case <-time.After(time.Second):
		t.Fatal("execution shutdown was skipped")
	}
	shutdownStarted := time.Now().Add(time.Second)
	for readiness.Ready() && time.Now().Before(shutdownStarted) {
		time.Sleep(time.Millisecond)
	}
	if readiness.Ready() {
		t.Fatal("HTTP shutdown did not start")
	}
	// Wait for the actual force-close. Scheduling delays can postpone the
	// shutdown timer; elapsed wall time is not proof that it has fired.
	select {
	case <-forcedClosed:
	case <-time.After(time.Second):
		t.Fatal("HTTP connection was not force-closed")
	}
	close(releaseRequest)
	<-responseDone
	if err := <-result; err == nil || !strings.Contains(err.Error(), "shutdown HTTP server") {
		t.Fatalf("serve error = %v, want forced shutdown error", err)
	}
}

type recordingExecutionShutdown struct {
	called chan struct{}
}

func (shutdown *recordingExecutionShutdown) Shutdown(context.Context) error {
	close(shutdown.called)
	return nil
}

type fakePersistenceStore struct {
	apiconnections.Repository
	closeCalls      atomic.Int32
	initializeCalls atomic.Int32
	lockDenied      bool
	ownerMissing    bool
}

func (s *fakePersistenceStore) SetMutationContext(context.Context) error { return nil }

func (*fakePersistenceStore) InstallationID(context.Context) (string, error) {
	return "0123456789abcdef0123456789abcdef", nil
}
func (s *fakePersistenceStore) AcquireManagerLock(_ context.Context, _ string, ttl time.Duration) (installation.LeaseGrant, bool, error) {
	return installation.LeaseGrant{Generation: 1, Revision: 1, ValidFor: ttl}, !s.lockDenied, nil
}
func (*fakePersistenceStore) RenewManagerLock(_ context.Context, _ string, ttl time.Duration) (installation.LeaseGrant, bool, error) {
	return installation.LeaseGrant{Generation: 1, Revision: 2, ValidFor: ttl}, true, nil
}
func (*fakePersistenceStore) ReleaseManagerLock(context.Context, string) error { return nil }

func (s *fakePersistenceStore) Initialize(context.Context) error {
	s.initializeCalls.Add(1)
	return nil
}

func (s *fakePersistenceStore) Check(context.Context) error {
	return nil
}

func (s *fakePersistenceStore) Close(ctx context.Context) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	s.closeCalls.Add(1)
	return nil
}

func (s *fakePersistenceStore) OwnerCount(context.Context) (int64, error) {
	if s.ownerMissing {
		return 0, nil
	}
	return 1, nil
}
func (*fakePersistenceStore) CreateOwner(context.Context, auth.Owner) error { return nil }
func (*fakePersistenceStore) OwnerByUsername(context.Context, string) (auth.Owner, error) {
	return auth.Owner{}, errors.New("not found")
}
func (s *fakePersistenceStore) OwnerByID(context.Context, string) (auth.Owner, error) {
	if s.ownerMissing {
		return auth.Owner{}, errors.New("not found")
	}
	return auth.Owner{ID: auth.OwnerID, Username: "owner", SetupState: auth.SetupActive, SessionVersion: 1}, nil
}
func (*fakePersistenceStore) ResetOwnerPassword(context.Context, string, string, time.Time) error {
	return nil
}
func (*fakePersistenceStore) CreateWebSession(context.Context, auth.WebSession) error { return nil }
func (*fakePersistenceStore) WebSessionByTokenHash(context.Context, string, time.Time) (auth.WebSession, error) {
	return auth.WebSession{}, errors.New("not found")
}
func (*fakePersistenceStore) DeleteWebSession(context.Context, string) error              { return nil }
func (*fakePersistenceStore) DeleteWebSessionsForOwner(context.Context, string) error     { return nil }
func (*fakePersistenceStore) CreateServiceToken(context.Context, auth.ServiceToken) error { return nil }
func (*fakePersistenceStore) ServiceTokenByHash(context.Context, string) (auth.ServiceToken, error) {
	return auth.ServiceToken{}, errors.New("not found")
}
func (*fakePersistenceStore) TouchServiceToken(context.Context, string, time.Time) error { return nil }
func (*fakePersistenceStore) ListServiceTokens(context.Context) ([]auth.ServiceToken, error) {
	return nil, nil
}
func (*fakePersistenceStore) RevokeServiceToken(context.Context, string, time.Time) error { return nil }
func (*fakePersistenceStore) InsertResourceSample(context.Context, appRuntime.ResourceSnapshot, time.Time) error {
	return nil
}
func (*fakePersistenceStore) ListResourceSamples(context.Context, time.Time) ([]appRuntime.ResourceSnapshot, error) {
	return nil, nil
}
func (*fakePersistenceStore) InsertCoarseResourceSample(context.Context, appRuntime.ResourceSnapshot) error {
	return nil
}
func (*fakePersistenceStore) InsertStatisticsCompute(context.Context, resources.ComputeSample, bool) error {
	return nil
}
func (*fakePersistenceStore) StatisticsCompute(context.Context, resources.SeriesWindow, bool, string) ([]resources.ComputePoint, error) {
	return nil, nil
}
func (*fakePersistenceStore) LatestResourceSample(context.Context, time.Time, time.Time) (appRuntime.ResourceSnapshot, error) {
	return appRuntime.ResourceSnapshot{}, nil
}
func (*fakePersistenceStore) LatestStatisticsCompute(context.Context, time.Time, time.Time) (resources.ComputeSample, error) {
	return resources.ComputeSample{}, nil
}
func (*fakePersistenceStore) StatisticsDisk(context.Context, resources.SeriesWindow, resources.DiskStream, string) ([]resources.DiskPoint, error) {
	return nil, nil
}
func (*fakePersistenceStore) LatestStatisticsDisk(context.Context, resources.DiskStream, time.Time, time.Time) (resources.DiskObservation, time.Time, error) {
	return resources.DiskObservation{}, time.Time{}, nil
}
func (*fakePersistenceStore) StatisticsSandboxIDs(context.Context, string) ([]string, error) {
	return nil, nil
}
func (*fakePersistenceStore) StatisticsDiskVersion(context.Context) ([2]time.Time, error) {
	return [2]time.Time{}, nil
}
func (*fakePersistenceStore) StatisticsIncarnations(context.Context, []string) (map[string]string, error) {
	return nil, nil
}
func (*fakePersistenceStore) UpsertCredential(context.Context, credentials.Record) error { return nil }
func (*fakePersistenceStore) InsertCredential(context.Context, credentials.Record) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) ReplaceCredentialVersion(context.Context, credentials.Record, []byte) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) CredentialByID(context.Context, string) (credentials.Record, error) {
	return credentials.Record{}, errors.New("not found")
}
func (*fakePersistenceStore) ListCredentials(context.Context, string) ([]credentials.Record, error) {
	return nil, nil
}
func (*fakePersistenceStore) DeleteCredential(context.Context, string, string) error { return nil }
func (*fakePersistenceStore) DeleteCredentialVersion(context.Context, string, string, []byte) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) InsertSession(context.Context, session.Record) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{}, errors.New("not found")
}
func (*fakePersistenceStore) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	return session.Record{}, errors.New("not found")
}
func (*fakePersistenceStore) ListSessions(context.Context, string) ([]session.Record, error) {
	return nil, nil
}
func (*fakePersistenceStore) UpsertSandboxPIDSample(context.Context, observability.PIDSample) error {
	return nil
}
func (*fakePersistenceStore) ListSandboxPIDSamples(context.Context, string, time.Time, int) ([]observability.PIDSample, error) {
	return nil, nil
}
func (*fakePersistenceStore) LatestSandboxPIDSample(context.Context, string) (observability.PIDSample, bool, error) {
	return observability.PIDSample{}, false, nil
}
func (*fakePersistenceStore) TransitionSession(context.Context, string, session.State, session.State, map[string]any, time.Time) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) UpdateSession(context.Context, string, session.State, map[string]any, time.Time) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) ListRecoverableSessions(context.Context) ([]session.Record, error) {
	return nil, nil
}
func (*fakePersistenceStore) CatalogState(context.Context, string, tools.ServiceConfig) (tools.CatalogState, error) {
	return tools.CatalogState{}, tools.ErrCatalogUnavailable
}
func (*fakePersistenceStore) Release(context.Context, string, string) (tools.Release, error) {
	return tools.Release{}, session.ErrToolUnavailable
}
func (*fakePersistenceStore) SearchReleases(context.Context, string, string, int, int) ([]tools.Release, bool, error) {
	return nil, false, nil
}
func (*fakePersistenceStore) RecentToolVersions(context.Context, string, string, []string, int) ([]string, error) {
	return nil, nil
}
func (*fakePersistenceStore) EnsureArtifact(context.Context, tools.Artifact, int) (tools.Artifact, bool, error) {
	return tools.Artifact{}, false, nil
}
func (*fakePersistenceStore) Artifact(context.Context, string) (tools.Artifact, error) {
	return tools.Artifact{}, session.ErrToolUnavailable
}
func (*fakePersistenceStore) ActivateArtifact(context.Context, string) (tools.Artifact, error) {
	return tools.Artifact{}, session.ErrToolUnavailable
}
func (*fakePersistenceStore) InsertSessionIntent(context.Context, session.Record, int) (session.LifecycleWriteOutcome, error) {
	return session.LifecycleApplied, nil
}
func (*fakePersistenceStore) RequestSessionDeletion(context.Context, string, string, session.DeleteOptions, time.Time) (session.LifecycleWriteOutcome, error) {
	return session.LifecycleApplied, nil
}
func (*fakePersistenceStore) RequestServiceRetry(context.Context, string, string, string, int64, time.Time) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}
func (*fakePersistenceStore) ClaimSessionLifecycle(context.Context, string, int64, int64, time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	return session.Record{}, session.LifecycleNotFound, nil
}
func (*fakePersistenceStore) CommitSessionLifecycle(context.Context, string, int64, int64, string, session.LifecyclePatch, time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	return session.Record{}, session.LifecycleNotFound, nil
}
func (*fakePersistenceStore) ListDueSessionIDs(context.Context, time.Time, session.LifecycleCursor, int) ([]session.DueSession, error) {
	return nil, nil
}
func (*fakePersistenceStore) InsertExecution(context.Context, execution.Record) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) ExecutionByID(context.Context, string) (execution.Record, error) {
	return execution.Record{}, nil
}
func (*fakePersistenceStore) ExecutionByIdempotencyKey(context.Context, string, string) (execution.Record, error) {
	return execution.Record{}, nil
}
func (*fakePersistenceStore) UpdateExecution(context.Context, string, execution.State, execution.State, map[string]any) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) ListIncompleteExecutions(context.Context) ([]execution.Record, error) {
	return nil, nil
}
func (*fakePersistenceStore) ListSessionExecutions(context.Context, string, string, time.Time, string, int) ([]execution.Record, error) {
	return nil, nil
}
func (*fakePersistenceStore) InsertTerminal(context.Context, terminal.Record) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) TerminalByID(context.Context, string) (terminal.Record, error) {
	return terminal.Record{}, terminal.ErrNotFound
}
func (*fakePersistenceStore) TerminalByOperation(context.Context, string, string) (terminal.Record, error) {
	return terminal.Record{}, terminal.ErrNotFound
}
func (*fakePersistenceStore) ListTerminals(context.Context, string) ([]terminal.Record, error) {
	return nil, nil
}
func (*fakePersistenceStore) TransitionTerminal(context.Context, string, terminal.State, terminal.State, map[string]any) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) UpdateTerminal(context.Context, string, terminal.State, map[string]any) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) RenameTerminal(_ context.Context, record terminal.Record, title string, changedAt time.Time) (terminal.Record, bool, error) {
	record.Title = title
	record.TitleRevision++
	record.TitleUpdatedAt = &changedAt
	return record, true, nil
}
func (*fakePersistenceStore) UpdateTerminalAgent(context.Context, string, terminal.State, int64, string, terminal.AgentMetadata) (bool, error) {
	return true, nil
}
func (*fakePersistenceStore) ListIncompleteTerminals(context.Context) ([]terminal.Record, error) {
	return nil, nil
}

type fakeSandboxRuntime struct{}

func (*fakeSandboxRuntime) ResolveImage(_ context.Context, image string) (string, error) {
	return image, nil
}

func (*fakeSandboxRuntime) Create(context.Context, appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*fakeSandboxRuntime) EnsureWorkspace(context.Context, appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) EnsureSandbox(context.Context, appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) ObserveSandbox(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) ObserveWorkspace(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) EnsureToolInstaller(context.Context, appRuntime.ToolInstallerSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) ObserveToolInstaller(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) RemoveCompletedToolInstaller(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) EnsureInitialWorkspaceStart(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) EnsureInitialStart(context.Context, appRuntime.Sandbox, appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, nil
}
func (*fakeSandboxRuntime) FreezeProvisioningSpec(spec appRuntime.SandboxSpec) (appRuntime.SandboxSpec, error) {
	return spec, nil
}
func (*fakeSandboxRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*fakeSandboxRuntime) Delete(context.Context, appRuntime.Sandbox) error { return nil }
func (*fakeSandboxRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return nil, nil
}
func (*fakeSandboxRuntime) PutFile(context.Context, appRuntime.Sandbox, string, []byte, int64) error {
	return nil
}
func (*fakeSandboxRuntime) Run(context.Context, appRuntime.RunRequest) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*fakeSandboxRuntime) RunStream(context.Context, appRuntime.RunRequest, io.Writer, io.Writer) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*fakeSandboxRuntime) Check(context.Context) error { return nil }
func (*fakeSandboxRuntime) ResourceSnapshot(context.Context) (appRuntime.ResourceSnapshot, error) {
	return appRuntime.ResourceSnapshot{}, nil
}
func (*fakeSandboxRuntime) DiscoverResources(context.Context) (appRuntime.ResourceInventory, error) {
	return appRuntime.ResourceInventory{}, nil
}
func (*fakeSandboxRuntime) ReadResourceCounters(context.Context, string) (appRuntime.ResourceCounters, error) {
	return appRuntime.ResourceCounters{}, nil
}
func (*fakeSandboxRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, errors.New("not implemented")
}
func (*fakeSandboxRuntime) SetManagerAuthorityProvider(func() appRuntime.ManagerAuthority) {}
func (*fakeSandboxRuntime) Close() error                                                   { return nil }
