package terminal

import (
	"bytes"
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

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestTerminalIDsAreIndependentAndIdempotent(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	first, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-1", Columns: 90, Rows: 25})
	if err != nil || first.State != StateRunning {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	if first.Environment == nil {
		t.Fatal("empty terminal environment must remain a canonical empty array")
	}
	repeated, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-1", Columns: 90, Rows: 25})
	if err != nil || repeated.ID != first.ID || runtime.opens.Load() != 1 {
		t.Fatalf("repeat=%+v opens=%d err=%v", repeated, runtime.opens.Load(), err)
	}
	_, err = service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-1", Title: "Different request", Columns: 90, Rows: 25})
	if !errors.Is(err, ErrConflict) || IsOpenRejectedBeforeAcceptance(err) {
		t.Fatalf("fingerprint conflict = %v, want ambiguous conflict", err)
	}
	ended, err := service.Terminate(context.Background(), "owner", first.ID, "stop-1")
	if err != nil || ended.State != StateEnded {
		t.Fatalf("ended=%+v err=%v", ended, err)
	}
	second, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-2"})
	if err != nil || second.Generation != 1 || second.ID == first.ID || runtime.opens.Load() != 2 {
		t.Fatalf("second=%+v opens=%d err=%v", second, runtime.opens.Load(), err)
	}
	listed, err := repository.ListTerminals(context.Background(), "session")
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed=%+v err=%v", listed, err)
	}
}

type delayedOpenLookupRepository struct {
	Repository
	reads   atomic.Int32
	read    chan struct{}
	release chan struct{}
}

func (r *delayedOpenLookupRepository) TerminalByOperation(ctx context.Context, sessionID, operationID string) (Record, error) {
	record, err := r.Repository.TerminalByOperation(ctx, sessionID, operationID)
	if r.reads.Add(1) == 1 {
		close(r.read)
		select {
		case <-r.release:
		case <-ctx.Done():
			return Record{}, ctx.Err()
		}
	}
	return record, err
}

func TestConcurrentOpenCannotRejectWhileSameOperationCanStillCommit(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true}}
	sessions, err := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &terminalRepository{records: map[string]Record{}}
	delayed := &delayedOpenLookupRepository{Repository: repository, read: make(chan struct{}), release: make(chan struct{})}
	service, err := NewService(t.Context(), delayed, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "one-operation", Title: "Terminal", LaunchKind: "terminal"}
	type result struct {
		record Record
		err    error
	}
	firstResult := make(chan result, 1)
	go func() {
		record, err := service.Open(t.Context(), request)
		firstResult <- result{record: record, err: err}
	}()
	<-delayed.read

	// A retry observes a less favorable inventory snapshot, but it must resolve
	// through the operation already in flight instead of publishing a definite
	// rejection which would let the browser discard the idempotency key.
	sessionRepository.mu.Lock()
	sessionRepository.record.RuntimeReachable = false
	sessionRepository.mu.Unlock()
	retryResult := make(chan result, 1)
	go func() {
		record, err := service.Open(t.Context(), request)
		retryResult <- result{record: record, err: err}
	}()
	select {
	case retry := <-retryResult:
		t.Fatalf("retry escaped the operation owner before its durable outcome: %+v", retry)
	case <-time.After(25 * time.Millisecond):
	}
	close(delayed.release)
	first := <-firstResult
	retry := <-retryResult
	if first.err != nil || retry.err != nil || first.record.ID != retry.record.ID {
		t.Fatalf("first=%+v retry=%+v", first, retry)
	}
	listed, err := repository.ListTerminals(t.Context(), "session")
	if err != nil || len(listed) != 1 || runtime.opens.Load() != 1 {
		t.Fatalf("terminals=%+v opens=%d err=%v", listed, runtime.opens.Load(), err)
	}
}

type unknownOpenInsertRepository struct {
	Repository
	mu       sync.Mutex
	captured *Record
	unknown  bool
}

type lostOpenInsertResponseRepository struct {
	Repository
	once sync.Once
}

type lateOpenRejectionRepository struct {
	Repository
	pending *Record
	first   bool
}

type unavailableDuplicateOpenReadRepository struct{ Repository }

func (*unavailableDuplicateOpenReadRepository) TerminalByOperation(context.Context, string, string) (Record, error) {
	return Record{}, ErrNotFound
}

func (*unavailableDuplicateOpenReadRepository) InsertTerminal(context.Context, Record) (bool, error) {
	return false, nil
}

func (r *lostOpenInsertResponseRepository) InsertTerminal(ctx context.Context, record Record) (inserted bool, err error) {
	lost := false
	r.once.Do(func() { lost = true })
	inserted, err = r.Repository.InsertTerminal(ctx, record)
	if lost && err == nil {
		return false, context.DeadlineExceeded
	}
	return inserted, err
}

func (r *lateOpenRejectionRepository) InsertTerminal(ctx context.Context, record Record) (bool, error) {
	if !r.first {
		r.first = true
		copy := record
		r.pending = &copy
		return false, context.DeadlineExceeded
	}
	if r.pending != nil {
		if _, err := r.Repository.InsertTerminal(ctx, *r.pending); err != nil {
			return false, err
		}
		r.pending = nil
	}
	return r.Repository.InsertTerminal(ctx, record)
}

func (r *unknownOpenInsertRepository) InsertTerminal(ctx context.Context, record Record) (bool, error) {
	r.mu.Lock()
	if !r.unknown {
		r.unknown = true
		copy := record
		r.captured = &copy
		r.mu.Unlock()
		return false, context.DeadlineExceeded
	}
	r.mu.Unlock()
	return r.Repository.InsertTerminal(ctx, record)
}

func (r *unknownOpenInsertRepository) lateAcceptance(ctx context.Context) (bool, error) {
	r.mu.Lock()
	record := *r.captured
	r.mu.Unlock()
	return r.Repository.InsertTerminal(ctx, record)
}

func TestUnknownOpenInsertAndRetryShareDurableOutcomeBoundary(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true}}
	sessions, err := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	base := &terminalRepository{records: map[string]Record{}}
	repository := &unknownOpenInsertRepository{Repository: base}
	service, err := NewService(t.Context(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()

	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "unknown-insert", Title: "Terminal", LaunchKind: "terminal"}
	if _, err := service.Open(t.Context(), request); !errors.Is(err, context.DeadlineExceeded) || IsOpenRejectedBeforeAcceptance(err) {
		t.Fatalf("first open error = %v, want unknown deadline", err)
	}
	sessionRepository.mu.Lock()
	sessionRepository.record.RuntimeReachable = false
	sessionRepository.mu.Unlock()
	rejected, err := service.Open(t.Context(), request)
	if !IsOpenRejectedBeforeAcceptance(err) || !rejected.RejectedBeforeAcceptance() {
		t.Fatalf("retry = %+v err=%v, want durable rejection", rejected, err)
	}
	if inserted, err := repository.lateAcceptance(t.Context()); err != nil || inserted {
		t.Fatalf("late acceptance inserted=%t err=%v, want unique-boundary rejection", inserted, err)
	}
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	visible, err := service.List(t.Context(), "owner", "session")
	if err != nil || len(visible) != 0 || runtime.opens.Load() != 0 {
		t.Fatalf("visible=%+v opens=%d err=%v", visible, runtime.opens.Load(), err)
	}

	sessionRepository.mu.Lock()
	sessionRepository.record.RuntimeReachable = true
	sessionRepository.mu.Unlock()
	created, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "replacement", Title: "Terminal", LaunchKind: "terminal"})
	if err != nil || created.State != StateRunning || runtime.opens.Load() != 1 {
		t.Fatalf("replacement=%+v opens=%d err=%v", created, runtime.opens.Load(), err)
	}
}

func TestUnknownOpenInsertSurvivesTransientSandboxRead(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true}}
	sessions, err := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	base := &terminalRepository{records: map[string]Record{}}
	repository := &unknownOpenInsertRepository{Repository: base}
	service, err := NewService(t.Context(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()

	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "unknown-before-read-error", Title: "Terminal", LaunchKind: "terminal"}
	if _, err := service.Open(t.Context(), request); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first open error = %v, want unknown deadline", err)
	}
	storageErr := errors.New("temporary session storage failure")
	sessionRepository.mu.Lock()
	sessionRepository.err = storageErr
	sessionRepository.mu.Unlock()
	if _, err := service.Open(t.Context(), request); !errors.Is(err, storageErr) || errors.Is(err, ErrNotFound) || IsOpenRejectedBeforeAcceptance(err) {
		t.Fatalf("retry error = %v, want retryable storage error", err)
	}
	if inserted, err := repository.lateAcceptance(t.Context()); err != nil || !inserted {
		t.Fatalf("late acceptance inserted=%t err=%v", inserted, err)
	}
	sessionRepository.mu.Lock()
	sessionRepository.err = nil
	sessionRepository.mu.Unlock()
	recovered, err := service.Open(t.Context(), request)
	if err != nil || recovered.OperationID != request.OperationID || recovered.RejectedBeforeAcceptance() {
		t.Fatalf("recovered=%+v err=%v", recovered, err)
	}
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if runtime.opens.Load() != 1 {
		t.Fatalf("runtime opens=%d, want one", runtime.opens.Load())
	}
}

func TestLostOpenRejectionResponseResolvesFromDurableReceipt(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: false}}
	sessions, err := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	base := &terminalRepository{records: map[string]Record{}}
	repository := &lostOpenInsertResponseRepository{Repository: base}
	service, err := NewService(t.Context(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "lost-rejection-response", Title: "Terminal", LaunchKind: "terminal"}
	if _, err := service.Open(t.Context(), request); !errors.Is(err, context.DeadlineExceeded) || IsOpenRejectedBeforeAcceptance(err) {
		t.Fatalf("first error = %v, want unknown deadline", err)
	}
	rejected, err := service.Open(t.Context(), request)
	if !IsOpenRejectedBeforeAcceptance(err) || !rejected.RejectedBeforeAcceptance() || rejected.OpenErrorCode != "terminal_conflict" {
		t.Fatalf("recovered receipt=%+v err=%v", rejected, err)
	}
	if runtime.opens.Load() != 0 {
		t.Fatalf("runtime opens=%d", runtime.opens.Load())
	}
}

func TestLateOpenRejectionWinsDuplicateAcceptedInsert(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: false}}
	sessions, err := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	base := &terminalRepository{records: map[string]Record{}}
	repository := &lateOpenRejectionRepository{Repository: base}
	service, err := NewService(t.Context(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()

	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "late-rejection", Title: "Terminal", LaunchKind: "terminal"}
	if _, err := service.Open(t.Context(), request); !errors.Is(err, context.DeadlineExceeded) || repository.pending == nil || !repository.pending.RejectedBeforeAcceptance() {
		t.Fatalf("initial error=%v pending=%+v, want unknown durable rejection insert", err, repository.pending)
	}
	sessionRepository.mu.Lock()
	sessionRepository.record.RuntimeReachable = true
	sessionRepository.mu.Unlock()
	rejected, err := service.Open(t.Context(), request)
	if !IsOpenRejectedBeforeAcceptance(err) || !rejected.RejectedBeforeAcceptance() || rejected.OpenErrorCode != "terminal_conflict" || runtime.opens.Load() != 0 {
		t.Fatalf("duplicate insert result=%+v opens=%d err=%v, want persisted rejection", rejected, runtime.opens.Load(), err)
	}
	replayed, err := service.Open(t.Context(), request)
	if !IsOpenRejectedBeforeAcceptance(err) || replayed.ID != rejected.ID || replayed.OpenErrorCode != rejected.OpenErrorCode {
		t.Fatalf("replayed result=%+v err=%v, want same persisted rejection", replayed, err)
	}
}

func TestDuplicateOpenReadBackFailureRemainsRetryable(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true}}
	sessions, err := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &unavailableDuplicateOpenReadRepository{}
	service, err := NewService(t.Context(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()

	_, err = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "unobservable-duplicate", Title: "Terminal", LaunchKind: "terminal"})
	if !errors.Is(err, errOpenOutcomeUnavailable) || errors.Is(err, ErrNotFound) || IsOpenRejectedBeforeAcceptance(err) {
		t.Fatalf("duplicate read-back error = %v, want retryable unknown outcome", err)
	}
	if runtime.opens.Load() != 0 {
		t.Fatalf("runtime opens=%d, want no dispatch", runtime.opens.Load())
	}
}

func TestMutableOpenPreflightRejectionsPersistBusinessReason(t *testing.T) {
	t.Run("Codex readiness", func(t *testing.T) {
		service, repository, runtime := newTerminalService(t)
		defer service.Shutdown()
		readiness := &terminalCodexReadiness{err: &appRuntime.AgentLaunchError{Kind: agents.Codex, Code: "codex_connection_required", Reason: "login_required"}}
		service.SetAgentLaunchReadiness(readiness)
		request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "codex-rejected", LaunchKind: "codex", Argv: []string{"codex"}, WorkingDir: "/workspace/repo"}
		rejected, err := service.Open(t.Context(), request)
		if !IsOpenRejectedBeforeAcceptance(err) || rejected.OpenErrorCode != "codex_connection_required" || rejected.OpenErrorReason != "login_required" {
			t.Fatalf("rejected=%+v err=%v", rejected, err)
		}
		readiness.err = nil
		repeated, err := service.Open(t.Context(), request)
		if !IsOpenRejectedBeforeAcceptance(err) || repeated.ID != rejected.ID || runtime.opens.Load() != 0 {
			t.Fatalf("repeated=%+v opens=%d err=%v", repeated, runtime.opens.Load(), err)
		}
		stored, loadErr := repository.TerminalByOperation(t.Context(), "session", request.OperationID)
		if loadErr != nil || !stored.RejectedBeforeAcceptance() {
			t.Fatalf("stored=%+v err=%v", stored, loadErr)
		}
	})

	t.Run("runtime contract", func(t *testing.T) {
		service, repository, runtime := newTerminalService(t)
		defer service.Shutdown()
		// A valid but different pinned profile makes the live runtime
		// definitively incompatible without turning the receipt itself invalid.
		serviceRecord, _ := service.sessions.Get(t.Context(), "owner", "session")
		mismatched := *serviceRecord.RuntimeProfile
		mismatched.Digest = strings.Repeat("c", 64)
		// newTerminalService owns the concrete repository used by session.Service;
		// replace the service with an equivalent fixture carrying the mismatch.
		sessionRepo := &terminalSessionRepository{record: serviceRecord}
		sessionRepo.record.RuntimeProfile = &mismatched
		sessions, createErr := session.NewService(sessionRepo, runtime, terminalProvisioner{}, terminalImages{})
		if createErr != nil {
			t.Fatal(createErr)
		}
		service.sessions = sessions
		request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "runtime-rejected", LaunchKind: "terminal"}
		rejected, err := service.Open(t.Context(), request)
		if !IsOpenRejectedBeforeAcceptance(err) || rejected.OpenErrorCode != "runtime_contract_mismatch" {
			t.Fatalf("rejected=%+v err=%v", rejected, err)
		}
		stored, loadErr := repository.TerminalByOperation(t.Context(), "session", request.OperationID)
		if loadErr != nil || !stored.RejectedBeforeAcceptance() || runtime.opens.Load() != 0 {
			t.Fatalf("stored=%+v opens=%d err=%v", stored, runtime.opens.Load(), loadErr)
		}
	})
}

type fixedLoginTarget struct{ target RuntimeTarget }

func (r fixedLoginTarget) ResolveLoginTerminalTarget(context.Context, string, string) (RuntimeTarget, error) {
	return r.target, nil
}

type transientReadTerminalRepository struct {
	Repository
	reads atomic.Int32
	err   error
}

func (r *transientReadTerminalRepository) TerminalByID(ctx context.Context, id string) (Record, error) {
	if r.reads.Add(1) == 1 {
		return Record{}, r.err
	}
	return r.Repository.TerminalByID(ctx, id)
}

func TestLoginCommandUsesSharedTerminalAndObserverCancellationDoesNotStopProcess(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	profile := terminalTestProfile()
	target := RuntimeTarget{Sandbox: appRuntime.Sandbox{ContainerID: "login-container", SessionID: "login-flow", Role: appRuntime.RoleLogin, RuntimeIncarnation: "incarnation"}, Protocol: appRuntime.AgentProtocolV1, Reachable: true, ProcessProfile: &profile}
	service.SetLoginTargetResolver(fixedLoginTarget{target: target})
	request := OpenRequest{ID: "codex-login-generation", OwnerID: "owner", SessionID: "login-flow", OperationID: "codex-login-generation", Purpose: PurposeCodexLogin, TargetGeneration: "generation", Title: "Connect Codex", Argv: []string{"codex", "login", "--device-auth"}, WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=/home/sandbox/.codex-owner"}, Columns: 80, Rows: 24}
	first, err := service.EnsureCommand(t.Context(), request, target)
	if err != nil || first.State != StateRunning || first.EffectivePurpose() != PurposeCodexLogin {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	repeated, err := service.EnsureCommand(t.Context(), request, target)
	if err != nil || repeated.ID != first.ID || runtime.opens.Load() != 1 {
		t.Fatalf("repeat=%+v opens=%d err=%v", repeated, runtime.opens.Load(), err)
	}
	observeCtx, cancelObserve := context.WithCancel(t.Context())
	cancelObserve()
	if _, err := service.ObserveCommand(observeCtx, "owner", first.ID, "generation"); !errors.Is(err, context.Canceled) {
		t.Fatalf("observe cancellation=%v", err)
	}
	runtime.mu.Lock()
	state := runtime.terminals[first.ID].Status
	runtime.mu.Unlock()
	if state != StateRunning {
		t.Fatalf("observer cancellation stopped command: %s", state)
	}
	if err := service.TerminateCommand(t.Context(), "owner", first.ID, "generation", "cancel-login"); err != nil {
		t.Fatal(err)
	}
}

func TestLoginCommandObserverRetriesTransientRepositoryRead(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	profile := terminalTestProfile()
	target := RuntimeTarget{Sandbox: appRuntime.Sandbox{ContainerID: "login-container", SessionID: "login-flow", Role: appRuntime.RoleLogin, RuntimeIncarnation: "incarnation"}, Protocol: appRuntime.AgentProtocolV1, Reachable: true, ProcessProfile: &profile}
	service.SetLoginTargetResolver(fixedLoginTarget{target: target})
	request := OpenRequest{ID: "codex-login-transient-read", OwnerID: "owner", SessionID: "login-flow", OperationID: "codex-login-transient-read", Purpose: PurposeCodexLogin, TargetGeneration: "generation", Title: "Connect Codex", Argv: []string{"codex", "login", "--device-auth"}, WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=/home/sandbox/.codex-owner"}, Columns: 80, Rows: 24}
	record, err := service.EnsureCommand(t.Context(), request, target)
	if err != nil {
		t.Fatal(err)
	}
	service.repository = &transientReadTerminalRepository{Repository: repository, err: io.ErrUnexpectedEOF}
	observed := make(chan error, 1)
	go func() {
		_, observeErr := service.ObserveCommand(t.Context(), "owner", record.ID, "generation")
		observed <- observeErr
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case observeErr := <-observed:
		t.Fatalf("transient repository read ended observation: %v", observeErr)
	default:
	}
	if err := service.TerminateCommand(t.Context(), "owner", record.ID, "generation", "finish-login"); err != nil {
		t.Fatal(err)
	}
	select {
	case observeErr := <-observed:
		if observeErr != nil {
			t.Fatalf("observe recovered with error: %v", observeErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("observer did not recover after repository read resumed")
	}
}

type terminalCodexReadiness struct{ err error }

func (r *terminalCodexReadiness) CheckLaunch(context.Context, string, string) error { return r.err }

func TestOpenGatesNewCodexTabButAllowsAcceptedRetry(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	readiness := &terminalCodexReadiness{}
	service.SetAgentLaunchReadiness(readiness)
	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "codex-open", LaunchKind: "codex", Argv: []string{"codex"}, WorkingDir: "/workspace/repo"}
	opened, err := service.Open(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	readiness.err = &appRuntime.AgentLaunchError{Kind: agents.Codex, Code: "codex_connection_unavailable", Reason: "verification_stale"}
	retried, err := service.Open(context.Background(), request)
	if err != nil || retried.ID != opened.ID {
		t.Fatalf("accepted retry=%+v err=%v", retried, err)
	}
	request.OperationID = "rejected-open"
	if _, err := service.Open(context.Background(), request); err == nil {
		t.Fatal("new Codex tab bypassed readiness")
	}
	records, _ := repository.ListTerminals(context.Background(), "session")
	if runtime.opens.Load() != 1 || len(records) != 1 {
		t.Fatalf("rejected open had side effects: opens=%d records=%d", runtime.opens.Load(), len(records))
	}
}

func TestCodexLaunchCarriesPinnedAdapterVersion(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	opened, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-codex", LaunchKind: "codex"})
	if err != nil || opened.LaunchKind != "codex" {
		t.Fatalf("opened=%+v err=%v", opened, err)
	}
	if runtime.lastAgentVersion != "0.153.1" || runtime.lastAgentAdapter != "codex-app-server-v1" || runtime.lastMetadataProvider != "proxy-v1" || runtime.lastLaunchKind != "codex" {
		t.Fatalf("runtime launch binding kind=%q version=%q adapter=%q provider=%q", runtime.lastLaunchKind, runtime.lastAgentVersion, runtime.lastAgentAdapter, runtime.lastMetadataProvider)
	}
}

func TestTwoRunningTerminalsHaveIndependentRuntimeOwners(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	first, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-a", Title: "Codex"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-b", Title: "Terminal"})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID || first.State != StateRunning || second.State != StateRunning || runtime.opens.Load() != 2 {
		t.Fatalf("first=%+v second=%+v opens=%d", first, second, runtime.opens.Load())
	}
	closed, err := service.Close(context.Background(), "owner", first.ID, "close-a", false)
	if err != nil || closed.State != StateEnded || closed.ClosedAt == nil {
		t.Fatalf("close first=%+v err=%v", closed, err)
	}
	if !runtime.closeAfterEnd.Load() {
		t.Fatal("Close did not ask the runtime to release terminal state after process exit")
	}
	current, err := service.Get(context.Background(), "owner", second.ID)
	if err != nil || current.State != StateRunning {
		t.Fatalf("sibling=%+v err=%v", current, err)
	}
}

func TestTerminalPagesAlwaysIncludeActiveTabsAndBoundEndedHistory(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	now := time.Now().UTC()
	repository.mu.Lock()
	repository.records["ended-a"] = Record{ID: "ended-a", OwnerID: "owner", SessionID: "session", State: StateEnded, CreatedAt: now}
	repository.records["active"] = Record{ID: "active", OwnerID: "owner", SessionID: "session", State: StateRunning, CreatedAt: now.Add(time.Second)}
	repository.records["ended-b"] = Record{ID: "ended-b", OwnerID: "owner", SessionID: "session", State: StateEnded, CreatedAt: now.Add(2 * time.Second)}
	repository.mu.Unlock()
	first, cursor, err := service.ListPage(t.Context(), "owner", "session", "", 1, false)
	if err != nil || len(first) != 2 || first[0].ID != "active" || first[1].ID != "ended-a" || cursor != "ended-a" {
		t.Fatalf("first page=%+v cursor=%q err=%v", first, cursor, err)
	}
	second, cursor, err := service.ListPage(t.Context(), "owner", "session", cursor, 1, false)
	if err != nil || len(second) != 1 || second[0].ID != "ended-b" || cursor != "" {
		t.Fatalf("second page=%+v cursor=%q err=%v", second, cursor, err)
	}
}

func TestConcurrentCloseOfOneTabIsIdempotent(t *testing.T) {
	service, _, _ := newTerminalService(t)
	defer service.Shutdown()
	opened, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-close-race"})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, closeErr := service.Close(context.Background(), "owner", opened.ID, "close-race", false)
			results <- closeErr
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("concurrent close: %v", err)
		}
	}
}

func TestRecoverSessionAcceptsDurableInitialTabBeforeReadyPublication(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	stored := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateProvisioning, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true}
	sessionRepo := &terminalSessionRepository{record: stored}
	sessions, err := session.NewService(sessionRepo, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &terminalRepository{records: map[string]Record{}}
	service, err := NewService(context.Background(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	candidate := stored
	candidate.Status = session.StateReady
	candidate.InitialTerminal = &session.InitialTerminalIntent{OperationID: "initial-tab", Title: "Terminal", Argv: []string{"/bin/bash", "-i"}, WorkingDir: "/workspace/repo"}
	if err := service.RecoverSession(context.Background(), candidate); err != nil {
		t.Fatal(err)
	}
	listed, err := repository.ListTerminals(context.Background(), candidate.ID)
	if err != nil || len(listed) != 1 || listed[0].OperationID != "initial-tab" || listed[0].State != StateRunning || runtime.opens.Load() != 1 {
		t.Fatalf("initial tabs=%+v opens=%d err=%v", listed, runtime.opens.Load(), err)
	}
}

func TestLostTerminalOpenAcknowledgementReconcilesWithoutSecondShell(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	runtime.loseAck.Store(true)
	record, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "lost", Columns: 80, Rows: 24})
	if err != nil || record.State != StateStarting {
		t.Fatalf("open=%+v err=%v", record, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		current, _ := service.Get(context.Background(), "owner", record.ID)
		if current.State == StateRunning {
			if runtime.opens.Load() != 1 {
				t.Fatalf("shell opens=%d", runtime.opens.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("lost acknowledgement was not reconciled")
}

func TestRecoverSessionResumesInitialTerminalInsertedBeforeManagerRestart(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	request := pendingTerminalRequest("initial-tab", "terminal")
	record := seedPendingTerminal(t, repository, request)
	sandbox, err := service.sessions.Get(t.Context(), request.OwnerID, request.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	sandbox.InitialTerminal = &session.InitialTerminalIntent{
		OperationID: request.OperationID, Title: request.Title, LaunchKind: request.LaunchKind,
		Argv: request.Argv, WorkingDir: request.WorkingDir, Columns: request.Columns, Rows: request.Rows,
	}
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	current, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || current.State != StateRunning || runtime.opens.Load() != 1 || runtime.terminations.Load() != 0 {
		t.Fatalf("terminal=%+v opens=%d terminations=%d err=%v", current, runtime.opens.Load(), runtime.terminations.Load(), err)
	}
}

func TestReconcilePreservesOpenInFlightInThisManager(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	entered := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var attempts atomic.Int32
	runtime.beforeOpen = func(ctx context.Context) error {
		if attempts.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	request := pendingTerminalRequest("open-in-flight", "terminal")
	results := make(chan error, 1)
	go func() {
		_, err := service.Open(t.Context(), request)
		results <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("terminal open did not reach runtime")
	}
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := repository.TerminalByOperation(t.Context(), request.SessionID, request.OperationID)
	if err != nil || current.State != StateRunning || runtime.terminations.Load() != 0 || runtime.opens.Load() != 1 {
		t.Fatalf("terminal=%+v opens=%d terminations=%d err=%v", current, runtime.opens.Load(), runtime.terminations.Load(), err)
	}
	unblock()
	if err := <-results; err != nil {
		t.Fatal(err)
	}
}

func TestTerminalMonitorResumesMissingOpenInThisManager(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	var failed atomic.Bool
	runtime.beforeOpen = func(context.Context) error {
		if failed.CompareAndSwap(false, true) {
			return io.ErrClosedPipe
		}
		return nil
	}
	record, err := service.Open(t.Context(), pendingTerminalRequest("monitor-missing-open", "terminal"))
	if err != nil || record.State != StateStarting {
		t.Fatalf("open=%+v err=%v", record, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		current, err := service.Get(t.Context(), "owner", record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == StateRunning {
			if runtime.opens.Load() != 1 || runtime.terminations.Load() != 0 {
				t.Fatalf("opens=%d terminations=%d", runtime.opens.Load(), runtime.terminations.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the current Manager's monitor did not resume the missing open")
}

func TestExactTerminalRetryPrecedesChangedSandboxAdmission(t *testing.T) {
	service, _, _ := newTerminalService(t)
	defer service.Shutdown()
	request := OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "exact-before-delete"}
	original, err := service.Open(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, _ := service.sessions.Get(t.Context(), "owner", "session")
	sandbox.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "delete-later", RequestedAt: time.Now().UTC()}
	repeated, err := service.open(t.Context(), request, false, &sandbox)
	if err != nil || repeated.ID != original.ID {
		t.Fatalf("exact retry=%+v err=%v", repeated, err)
	}
}

func TestDeleteIntentImmediatelyClosesNewTerminalAdmission(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	now := time.Now().UTC()
	lifecycle := session.NewLifecycle("session", now)
	lifecycle.OwnerGeneration = 1
	lifecycle.ResourcesRecoveredGeneration = 1
	lifecycle.Provision.Step = session.StepComplete
	lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "delete-session", RequestedAt: now}
	sessionRepo := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true, Lifecycle: lifecycle}}
	sessions, err := session.NewService(sessionRepo, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &terminalRepository{records: map[string]Record{}}
	service, err := NewService(context.Background(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()

	if _, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "blocked"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal open after durable delete intent error = %v", err)
	}
	if runtime.opens.Load() != 0 {
		t.Fatalf("runtime terminal opened after delete intent: %d", runtime.opens.Load())
	}
}

func TestTerminalReconcileMarksPreviousIncarnationLost(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	audit := observability.NewRecorder(slog.New(slog.NewTextHandler(io.Discard, nil)), "installation")
	service.SetAuditRecorder(audit)
	now := time.Now().UTC()
	record := Record{ID: "old", OwnerID: "owner", SessionID: "session", Generation: 1, OperationID: "old-open", Columns: 80, Rows: 24, RuntimeIncarnation: "previous", State: StateRunning, DisplayState: DisplayLive, CreatedAt: now}
	repository.records[record.ID] = record
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	lost, _ := repository.TerminalByID(context.Background(), record.ID)
	if lost.State != StateEnded || lost.EndReason != EndRuntimeLost || lost.DetectedAt == nil {
		t.Fatalf("lost=%+v", lost)
	}
	if got := audit.Snapshot().AuditEventsTotal; got != 1 {
		t.Fatalf("loss audit events=%d, want 1", got)
	}
}

func TestTerminalReconcileFencesMissingWorkspaceOpenAfterManagerRestart(t *testing.T) {
	for _, launchKind := range []string{"terminal", "codex", "claude"} {
		t.Run(launchKind, func(t *testing.T) {
			service, repository, runtime := newTerminalService(t)
			defer service.Shutdown()
			request := pendingTerminalRequest("previous-open", launchKind)
			record := seedPendingTerminal(t, repository, request)

			if err := service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			retry, err := service.Open(t.Context(), request)
			if err != nil || retry.ID != record.ID {
				t.Fatalf("exact retry=%+v err=%v", retry, err)
			}
			assertInterruptedOpen(t, retry)
			if runtime.opens.Load() != 0 || runtime.terminations.Load() != 1 || !runtime.closeAfterEnd.Load() {
				t.Fatalf("opens=%d terminations=%d close_after_end=%t", runtime.opens.Load(), runtime.terminations.Load(), runtime.closeAfterEnd.Load())
			}
			runtime.mu.Lock()
			fence := runtime.terminals[record.ID]
			runtime.mu.Unlock()
			if fence.ID != record.ID || fence.Generation != record.Generation || fence.RuntimeIncarnation != record.RuntimeIncarnation ||
				fence.OperationID != record.OperationID || fence.SpecFingerprint != record.RequestFingerprint || !fence.Closed {
				t.Fatalf("runtime fence=%+v", fence)
			}
			listed, err := service.List(t.Context(), request.OwnerID, request.SessionID)
			if err != nil || len(listed) != 1 || listed[0].ID != record.ID {
				t.Fatalf("visible terminals=%+v err=%v", listed, err)
			}
		})
	}
}

func TestRecoverSessionResolvesPersistedOperationOutsideRuntimeGrammar(t *testing.T) {
	for name, operation := range map[string]string{"spaces": "open tab 1", "129 bytes": strings.Repeat("a", 129)} {
		t.Run(name, func(t *testing.T) {
			service, repository, runtime := newTerminalService(t)
			defer service.Shutdown()
			runtime.terminationError = func(message map[string]any) string {
				if message["open_operation_id"] == operation {
					return "invalid_terminal"
				}
				return ""
			}
			request := pendingTerminalRequest(operation, "terminal")
			interrupted := seedPendingTerminal(t, repository, request)
			sibling := seedPendingTerminal(t, repository, pendingTerminalRequest("other-open", "terminal"))
			sandbox, err := service.sessions.Get(t.Context(), "owner", "session")
			if err != nil {
				t.Fatal(err)
			}

			if err := service.RecoverSession(t.Context(), sandbox); err != nil {
				t.Fatal(err)
			}
			retry, err := service.Open(t.Context(), request)
			if err != nil || retry.ID != interrupted.ID {
				t.Fatalf("exact retry=%+v err=%v", retry, err)
			}
			assertInterruptedOpen(t, retry)
			other, err := service.Get(t.Context(), "owner", sibling.ID)
			if err != nil {
				t.Fatal(err)
			}
			assertInterruptedOpen(t, other)
			if runtime.opens.Load() != 0 || runtime.terminations.Load() != 2 {
				t.Fatalf("opens=%d terminations=%d", runtime.opens.Load(), runtime.terminations.Load())
			}
			runtime.mu.Lock()
			_, hadRejectedFence := runtime.terminals[interrupted.ID]
			siblingFence := runtime.terminals[sibling.ID]
			runtime.mu.Unlock()
			if hadRejectedFence || !siblingFence.Closed {
				t.Fatalf("rejected fence exists=%t sibling fence=%+v", hadRejectedFence, siblingFence)
			}
		})
	}
}

func TestRecoverSessionLeavesUnconfirmedRestartFenceStarting(t *testing.T) {
	for _, scenario := range []string{"valid operation rejected", "wrong reply operation", "wrong reply fingerprint", "wrong reply profile", "mutation authority lost", "transport failed on invalid key"} {
		t.Run(scenario, func(t *testing.T) {
			service, repository, runtime := newTerminalService(t)
			defer service.Shutdown()
			mutationCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			service.mutationCtx = mutationCtx
			operation := "previous-open"
			switch scenario {
			case "valid operation rejected":
				runtime.terminationError = func(map[string]any) string { return "invalid_terminal" }
			case "wrong reply operation":
				runtime.terminationReply = func(reply runtimeTerminal) runtimeTerminal {
					reply.OperationID = "different-open"
					return reply
				}
			case "wrong reply fingerprint":
				runtime.terminationReply = func(reply runtimeTerminal) runtimeTerminal {
					reply.SpecFingerprint = strings.Repeat("f", 64)
					return reply
				}
			case "wrong reply profile":
				runtime.terminationReply = func(reply runtimeTerminal) runtimeTerminal {
					reply.ProcessProfileID = "different-profile"
					return reply
				}
			case "mutation authority lost":
				runtime.beforeInspect = cancel
			case "transport failed on invalid key":
				operation = "open tab 1"
				runtime.failTerminate.Store(true)
			}
			record := seedPendingTerminal(t, repository, pendingTerminalRequest(operation, "terminal"))
			sandbox, err := service.sessions.Get(t.Context(), "owner", "session")
			if err != nil {
				t.Fatal(err)
			}
			if err := service.RecoverSession(t.Context(), sandbox); err == nil ||
				(scenario == "mutation authority lost" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("unconfirmed fence error=%v", err)
			}
			pending, err := service.Get(t.Context(), "owner", record.ID)
			if err != nil || pending.State != StateStarting || pending.EndReason != "" || pending.StartFailureStage != "" ||
				runtime.opens.Load() != 0 || service.audit.Snapshot().AuditEventsTotal != 0 {
				t.Fatalf("pending=%+v opens=%d err=%v", pending, runtime.opens.Load(), err)
			}
			if scenario == "mutation authority lost" && runtime.terminations.Load() != 0 {
				t.Fatalf("terminate sent after authority loss: %d", runtime.terminations.Load())
			}
		})
	}
}

func TestTerminalMonitorRecoversPreviousStartingOwnerAndConcurrentClose(t *testing.T) {
	for _, scenario := range []string{"owner disappears", "close during inspect", "close wins projection CAS"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service, repository, runtime := newTerminalService(t)
				defer service.Shutdown()
				record := seedPendingTerminal(t, repository, pendingTerminalRequest("previous-starting-owner", "terminal"))
				runtime.terminals = map[string]runtimeTerminal{
					record.ID: {ID: record.ID, OperationID: record.OperationID, SpecFingerprint: record.RequestFingerprint,
						Generation: record.Generation, RuntimeIncarnation: record.RuntimeIncarnation,
						Status: StateStarting, DisplayState: DisplayRestoring, ProcessProfileID: record.ProcessProfileID,
						ProcessProfileDigest: record.ProcessProfileDigest, ProcessSpecDigest: strings.Repeat("b", 64)},
				}
				var inspections atomic.Int32
				var closeErr error
				closeAttempted := make(chan struct{})
				const closeOperation = "user-close"
				runtime.beforeInspect = func() {
					if inspections.Add(1) != 2 {
						return
					}
					runtime.mu.Lock()
					delete(runtime.terminals, record.ID)
					runtime.mu.Unlock()
					if scenario == "close during inspect" {
						runtime.failTerminate.Store(true)
						_, closeErr = service.Close(t.Context(), "owner", record.ID, closeOperation, false)
						runtime.failTerminate.Store(false)
						close(closeAttempted)
					}
				}
				if scenario == "close wins projection CAS" {
					var closeOnce sync.Once
					runtime.terminationReply = func(reply runtimeTerminal) runtimeTerminal {
						closeOnce.Do(func() {
							var updated bool
							updated, closeErr = repository.TransitionTerminal(t.Context(), record.ID, StateStarting, StateStopping,
								map[string]any{"close_operation_id": closeOperation, "stop_requested_at": time.Now().UTC()})
							if closeErr == nil && !updated {
								closeErr = ErrConflict
							}
							close(closeAttempted)
						})
						return reply
					}
				}

				if err := service.Reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					current, err := service.Get(t.Context(), "owner", record.ID)
					if err != nil {
						t.Fatal(err)
					}
					service.mu.Lock()
					_, monitoring := service.monitors[record.ID]
					service.mu.Unlock()
					if monitoring || current.State != StateEnded {
						time.Sleep(10 * time.Millisecond)
						continue
					}
					if runtime.opens.Load() != 0 {
						t.Fatalf("monitor redispatched %d opens", runtime.opens.Load())
					}
					if scenario == "owner disappears" {
						assertInterruptedOpen(t, current)
						if runtime.terminations.Load() != 1 || service.audit.Snapshot().AuditEventsTotal != 1 {
							t.Fatalf("terminations=%d audit=%d", runtime.terminations.Load(), service.audit.Snapshot().AuditEventsTotal)
						}
					} else {
						select {
						case <-closeAttempted:
						default:
							t.Fatal("expected a concurrent close")
						}
						if (scenario == "close during inspect" && !errors.Is(closeErr, io.ErrClosedPipe)) ||
							(scenario == "close wins projection CAS" && closeErr != nil) {
							t.Fatalf("concurrent close error=%v", closeErr)
						}
						if current.ClosedAt == nil || current.CloseOperationID != closeOperation ||
							current.EndReason != EndUserTerminated || current.StartFailureStage != "" ||
							service.audit.Snapshot().AuditEventsTotal != 0 {
							t.Fatalf("user close did not converge: %+v", current)
						}
					}
					return
				}
				current, _ := service.Get(t.Context(), "owner", record.ID)
				t.Fatalf("monitor did not settle terminal: %+v", current)
			})
		})
	}
}

func TestInterruptedOpenSkipsInventoryOfCurrentManagerWithoutDispatch(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	record := seedPendingTerminal(t, repository, pendingTerminalRequest("local-open", "terminal"))
	service.localOpenStarts.Store(record.ID, struct{}{})
	sandbox, err := service.sessions.Get(t.Context(), "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := service.finishInterruptedOpen(t.Context(), workspaceRuntimeTarget(sandbox), record, runtimeTerminal{})
	if err != nil || outcome != interruptedOpenRetry || runtime.terminations.Load() != 0 || runtime.opens.Load() != 0 {
		t.Fatalf("outcome=%v err=%v terminations=%d opens=%d", outcome, err, runtime.terminations.Load(), runtime.opens.Load())
	}
}

func TestReconcileSkipsStaleStartingRowAfterConcurrentClose(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	record := seedPendingTerminal(t, repository, pendingTerminalRequest("stale-starting", "terminal"))
	runtime.beforeInspect = func() {
		updated, err := repository.TransitionTerminal(t.Context(), record.ID, StateStarting, StateStopping,
			map[string]any{"close_operation_id": "user-close"})
		if err != nil || !updated {
			t.Fatalf("record close intent: updated=%t err=%v", updated, err)
		}
	}
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || current.State != StateStopping || current.CloseOperationID != "user-close" ||
		runtime.terminations.Load() != 0 || runtime.opens.Load() != 0 {
		t.Fatalf("terminal=%+v err=%v terminations=%d opens=%d", current, err, runtime.terminations.Load(), runtime.opens.Load())
	}
}

func TestRecoverSessionConfirmsInterruptedOpenAfterLostTerminateAcknowledgement(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	record := seedPendingTerminal(t, repository, pendingTerminalRequest("lost-fence-ack", "terminal"))
	sandbox, err := service.sessions.Get(t.Context(), "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	runtime.loseTerminateAck.Store(true)
	if err := service.RecoverSession(t.Context(), sandbox); !errors.Is(err, io.EOF) {
		t.Fatalf("recover after lost acknowledgement: %v", err)
	}
	pending, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || pending.State != StateStarting || pending.EndReason != "" {
		t.Fatalf("published an unconfirmed fence: %+v err=%v", pending, err)
	}
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	current, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertInterruptedOpen(t, current)
	if runtime.terminations.Load() != 1 || runtime.opens.Load() != 0 {
		t.Fatalf("opens=%d terminations=%d", runtime.opens.Load(), runtime.terminations.Load())
	}
}

func TestTerminalReconcileAdoptsPreviousManagerLiveOwner(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	record := seedPendingTerminal(t, repository, pendingTerminalRequest("previous-live", "terminal"))
	started := time.Now().UTC()
	runtime.terminals = map[string]runtimeTerminal{
		record.ID: {ID: record.ID, OperationID: record.OperationID, SpecFingerprint: record.RequestFingerprint,
			Generation: record.Generation, RuntimeIncarnation: record.RuntimeIncarnation,
			Status: StateRunning, StartedAt: &started, DisplayState: DisplayLive,
			ProcessProfileID: record.ProcessProfileID, ProcessProfileDigest: record.ProcessProfileDigest, ProcessSpecDigest: strings.Repeat("b", 64)},
	}
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || current.State != StateRunning || current.StartedAt == nil || !current.StartedAt.Equal(started) ||
		runtime.opens.Load() != 0 || runtime.terminations.Load() != 0 {
		t.Fatalf("terminal=%+v opens=%d terminations=%d err=%v", current, runtime.opens.Load(), runtime.terminations.Load(), err)
	}
}

func TestWorkspaceRecoveryDoesNotReconcileCodexLogin(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	record := Record{ID: "codex-login", Purpose: PurposeCodexLogin, TargetGeneration: "login-generation",
		OwnerID: "owner", SessionID: "session", OperationID: "login-open", Generation: 1,
		State: StateStarting, RuntimeIncarnation: "incarnation"}
	if inserted, err := repository.InsertTerminal(t.Context(), record); err != nil || !inserted {
		t.Fatalf("insert login terminal=%t err=%v", inserted, err)
	}
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	sandbox, err := service.sessions.Get(t.Context(), "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	current, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || current.State != StateStarting || runtime.opens.Load() != 0 || runtime.terminations.Load() != 0 {
		t.Fatalf("login terminal=%+v opens=%d terminations=%d err=%v", current, runtime.opens.Load(), runtime.terminations.Load(), err)
	}
}

func pendingTerminalRequest(operationID, launchKind string) OpenRequest {
	return OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: operationID, Title: "Terminal",
		Argv: []string{"/bin/bash", "-i"}, WorkingDir: "/workspace/repo", Columns: 80, Rows: 24, LaunchKind: launchKind}
}

func seedPendingTerminal(t *testing.T, repository *terminalRepository, request OpenRequest) Record {
	t.Helper()
	fingerprint, err := openFingerprint(request)
	if err != nil {
		t.Fatal(err)
	}
	profile := terminalTestProfile()
	id, err := terminalID()
	if err != nil {
		t.Fatal(err)
	}
	record := Record{ID: id, OwnerID: request.OwnerID, SessionID: request.SessionID,
		Generation: 1, OperationID: request.OperationID, RequestFingerprint: fingerprint, Title: request.Title,
		LaunchKind: request.LaunchKind, Argv: request.Argv, WorkingDir: request.WorkingDir, Environment: request.Environment,
		Columns: request.Columns, Rows: request.Rows, RuntimeIncarnation: "incarnation",
		ProcessProfileID: profile.ID, ProcessProfileDigest: profile.Digest,
		State: StateStarting, DisplayState: DisplayRestoring, CreatedAt: time.Now().UTC()}
	if inserted, err := repository.InsertTerminal(t.Context(), record); err != nil || !inserted {
		t.Fatalf("insert pending terminal=%t err=%v", inserted, err)
	}
	return record
}

func assertInterruptedOpen(t *testing.T, record Record) {
	t.Helper()
	if record.State != StateEnded || record.EndReason != EndStartFailed || record.StartFailureStage != "manager_restart" ||
		record.ClosedAt != nil || record.CloseOperationID != "" || record.RejectedBeforeAcceptance() ||
		record.EndedAt == nil || record.DisplayState != DisplayRestoring {
		t.Fatalf("interrupted terminal=%+v", record)
	}
}

func TestTerminalReconcileRetriesDurableTerminationAfterManagerRestart(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	record := Record{ID: "stopping", OwnerID: "owner", SessionID: "session", Generation: 1, OperationID: "open-stopping", Columns: 80, Rows: 24, RuntimeIncarnation: "incarnation", State: StateStopping, DisplayState: DisplayLive, CreatedAt: time.Now().UTC()}
	repository.records[record.ID] = record
	runtime.terminals = map[string]runtimeTerminal{record.ID: {ID: record.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: "incarnation", DisplayState: DisplayLive}}
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, _ := repository.TerminalByID(context.Background(), record.ID)
	if current.State != StateEnded || current.EndReason != EndUserTerminated {
		t.Fatalf("terminal=%+v", current)
	}
}

func newTerminalService(t *testing.T, options ...Option) (*Service, *terminalRepository, *terminalAgentRuntime) {
	t.Helper()
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	sessionRepo := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true, Tools: []session.Tool{{Name: "codex", Version: "0.153.1", AdapterContract: "codex-app-server-v1", MetadataProvider: "proxy-v1"}}}}
	sessions, err := session.NewService(sessionRepo, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &terminalRepository{records: map[string]Record{}}
	service, err := NewService(context.Background(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)), options...)
	if err != nil {
		t.Fatal(err)
	}
	return service, repository, runtime
}

func TestHeadlessSandboxRejectsTerminalBeforePersistenceOrDispatch(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	store := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true}}
	sessions, err := session.NewService(store, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	repository := &terminalRepository{records: map[string]Record{}}
	service, err := NewService(context.Background(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "headless-tab", Argv: []string{"/bin/bash"}, WorkingDir: "/workspace"})
	if !errors.Is(err, ErrHeadlessSandbox) || len(repository.records) != 0 || runtime.opens.Load() != 0 {
		t.Fatalf("headless open=%v records=%v", err, repository.records)
	}
}

func terminalTestProfile() appRuntime.ProcessProfile {
	return appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}
}

type terminalRepository struct {
	mu                sync.Mutex
	records           map[string]Record
	beforeAgentUpdate func(AgentMetadata)
}

func (r *terminalRepository) InsertTerminal(_ context.Context, record Record) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.records {
		if existing.SessionID == record.SessionID && existing.OperationID == record.OperationID {
			return false, nil
		}
	}
	r.records[record.ID] = record
	return true, nil
}
func (r *terminalRepository) TerminalByID(_ context.Context, id string) (Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	return record, nil
}
func (r *terminalRepository) TerminalByOperation(_ context.Context, sessionID, operationID string) (Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, record := range r.records {
		if record.SessionID == sessionID && record.OperationID == operationID {
			return record, nil
		}
	}
	return Record{}, ErrNotFound
}
func (r *terminalRepository) ListTerminals(_ context.Context, sessionID string) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var records []Record
	for _, record := range r.records {
		if record.SessionID == sessionID && !record.RejectedBeforeAcceptance() {
			records = append(records, record)
		}
	}
	return records, nil
}
func (r *terminalRepository) TransitionTerminal(_ context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.records[id]
	if record.State != from {
		return false, nil
	}
	record.State = to
	if err := applyTerminalFields(&record, fields); err != nil {
		return false, err
	}
	r.records[id] = record
	return true, nil
}
func (r *terminalRepository) UpdateTerminal(_ context.Context, id string, state State, fields map[string]any) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.records[id]
	if record.State != state {
		return false, nil
	}
	if err := applyTerminalFields(&record, fields); err != nil {
		return false, err
	}
	r.records[id] = record
	return true, nil
}
func (r *terminalRepository) RenameTerminal(_ context.Context, expected Record, title string, changedAt time.Time) (Record, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[expected.ID]
	if !ok || record.OwnerID != expected.OwnerID || record.State != expected.State || record.Generation != expected.Generation || record.RuntimeIncarnation != expected.RuntimeIncarnation {
		return Record{}, false, nil
	}
	record.Title = title
	record.TitleRevision++
	record.TitleUpdatedAt = &changedAt
	r.records[record.ID] = record
	return record, true, nil
}
func (r *terminalRepository) UpdateTerminalAgent(_ context.Context, id string, state State, generation int64, runtimeIncarnation string, metadata AgentMetadata) (bool, error) {
	if r.beforeAgentUpdate != nil {
		r.beforeAgentUpdate(metadata)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.records[id]
	if record.State != state || record.Generation != generation || record.RuntimeIncarnation != runtimeIncarnation {
		return false, nil
	}
	if !agentMetadataNewer(record.Agent, metadata) {
		return false, nil
	}
	copy := metadata
	record.Agent = &copy
	if record.FirstAgentBoundAt == nil && state == StateRunning && metadata.ConfirmedBinding() {
		record.FirstAgentBoundAt = metadata.ObservedAt
	}
	r.records[id] = record
	return true, nil
}

func agentMetadataNewer(current *AgentMetadata, incoming AgentMetadata) bool {
	if current == nil || incoming.Revision > current.Revision {
		return true
	}
	if incoming.Revision != current.Revision || incoming.Binding != current.Binding {
		return false
	}
	return current.ObservedAt == nil || (incoming.ObservedAt != nil && !incoming.ObservedAt.Before(*current.ObservedAt))
}
func (r *terminalRepository) ListIncompleteTerminals(context.Context) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []Record
	for _, record := range r.records {
		if record.State != StateEnded {
			result = append(result, record)
		}
	}
	return result, nil
}
func applyTerminalFields(record *Record, fields map[string]any) error {
	if value, ok := fields["cleanup_status"].(string); ok {
		record.CleanupStatus = value
	}
	if value, ok := fields["cleanup_reason"].(string); ok {
		record.CleanupReason = value
	}
	if value, ok := fields["force_close_requested"].(bool); ok {
		record.ForceCloseRequested = value
	}
	if value, ok := fields["stop_requested_at"].(time.Time); ok {
		record.StopRequestedAt = &value
	}
	if value, ok := fields["open_outcome"].(string); ok {
		record.OpenOutcome = value
	}
	if value, ok := fields["open_error_code"].(string); ok {
		record.OpenErrorCode = value
	}
	if value, ok := fields["open_error_message"].(string); ok {
		record.OpenErrorMessage = value
	}
	if value, ok := fields["start_failure_stage"].(string); ok {
		record.StartFailureStage = value
	}
	if value, ok := fields["open_error_reason"].(string); ok {
		record.OpenErrorReason = value
	}
	if value, ok := fields["title"].(string); ok {
		record.Title = value
	}
	if value, ok := fields["close_operation_id"].(string); ok {
		record.CloseOperationID = value
	}
	if value, ok := fields["closed_at"].(time.Time); ok {
		record.ClosedAt = &value
	}
	if value, ok := fields["ended_at"].(time.Time); ok {
		record.EndedAt = &value
	}
	if value, exists := fields["end_reason"]; exists {
		reason, ok := value.(EndReason)
		if !ok || !reason.Valid() {
			return errors.New("invalid terminal end reason")
		}
		record.EndReason = reason
	}
	if value, ok := fields["detected_at"].(time.Time); ok {
		record.DetectedAt = &value
	}
	if value, ok := fields["started_at"].(time.Time); ok {
		record.StartedAt = &value
	}
	if value, ok := fields["initial_model_recorded"].(bool); ok {
		record.InitialModelRecorded = value
	}
	if value, ok := fields["runtime_incarnation"].(string); ok {
		record.RuntimeIncarnation = value
	}
	if value, ok := fields["launch_kind"].(string); ok {
		record.LaunchKind = value
	}
	if value, ok := fields["agent"].(*AgentMetadata); ok {
		copy := *value
		record.Agent = &copy
	}
	if value, exists := fields["controller_id"]; exists {
		if value == nil {
			record.ControllerID = ""
		} else if controllerID, ok := value.(string); ok {
			record.ControllerID = controllerID
		}
	}
	if value, exists := fields["supervisor_pid"]; exists {
		if value == nil {
			record.SupervisorPID = 0
		} else if pid, ok := value.(int); ok {
			record.SupervisorPID = pid
		}
	}
	if value, exists := fields["payload_pid"]; exists {
		if value == nil {
			record.PayloadPID = 0
		} else if pid, ok := value.(int); ok {
			record.PayloadPID = pid
		}
	}
	if value, ok := fields["display_state"].(DisplayState); ok {
		record.DisplayState = value
	}

	return nil
}

type terminalSessionRepository struct {
	mu     sync.Mutex
	record session.Record
	err    error
}

func (*terminalSessionRepository) InsertSession(context.Context, session.Record) (bool, error) {
	return false, nil
}
func (r *terminalSessionRepository) SessionByID(context.Context, string) (session.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return session.Record{}, r.err
	}
	return r.record, nil
}
func (*terminalSessionRepository) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}
func (*terminalSessionRepository) ListSessions(context.Context, string) ([]session.Record, error) {
	return nil, nil
}
func (*terminalSessionRepository) TransitionSession(context.Context, string, session.State, session.State, map[string]any, time.Time) (bool, error) {
	return false, nil
}
func (r *terminalSessionRepository) UpdateSession(_ context.Context, _ string, _ session.State, fields map[string]any, _ time.Time) (bool, error) {
	return true, nil
}
func (r *terminalSessionRepository) SetActiveExecutionsProjection(context.Context, string, int, time.Time) (bool, error) {
	return true, nil
}
func (*terminalSessionRepository) ListRecoverableSessions(context.Context) ([]session.Record, error) {
	return nil, nil
}

type terminalProvisioner struct{}

func (terminalProvisioner) Prepare(context.Context, session.Record) error { return nil }

type terminalImages struct{}

func (terminalImages) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "image", nil, nil
}

type terminalAgentRuntime struct {
	earlyFailure            bool
	hangTerminate           bool
	mu                      sync.Mutex
	terminals               map[string]runtimeTerminal
	lastInspectIncarnation  string
	opens                   atomic.Int32
	loseAck                 atomic.Bool
	loseTerminateAck        atomic.Bool
	terminations            atomic.Int32
	beforeOpen              func(context.Context) error
	beforeInspect           func()
	terminationError        func(map[string]any) string
	terminationReply        func(runtimeTerminal) runtimeTerminal
	closeAfterEnd           atomic.Bool
	failTerminate           atomic.Bool
	lastTerminateForce      atomic.Bool
	failAttach              atomic.Bool
	rejectOpen              atomic.Bool
	failInspect             atomic.Bool
	lastLaunchKind          string
	lastAgentVersion        string
	lastAgentAdapter        string
	lastMetadataProvider    string
	lastArgv                []string
	lastAttachIntent        string
	attachIntents           []string
	lastAttachExpectedEpoch int64
}

func (*terminalAgentRuntime) ResolveImage(_ context.Context, image string) (string, error) {
	return image, nil
}
func (*terminalAgentRuntime) Create(context.Context, appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*terminalAgentRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*terminalAgentRuntime) Delete(context.Context, appRuntime.Sandbox) error { return nil }
func (*terminalAgentRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return nil, nil
}
func (*terminalAgentRuntime) PutFile(context.Context, appRuntime.Sandbox, string, []byte, int64) error {
	return nil
}
func (*terminalAgentRuntime) Run(context.Context, appRuntime.RunRequest) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*terminalAgentRuntime) RunStream(context.Context, appRuntime.RunRequest, io.Writer, io.Writer) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*terminalAgentRuntime) Check(context.Context) error { return nil }
func (r *terminalAgentRuntime) OpenAgent(_ context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	capabilities := appRuntime.CurrentCapabilities()
	role, sessionID := sandbox.Role, sandbox.SessionID
	if role == "" {
		role = appRuntime.RoleWorkspace
	}
	if sessionID == "" {
		sessionID = "session"
	}
	identity := appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.ContractDigestForRole(role), InstallationID: "installation", SessionID: sessionID, Role: role, Incarnation: "incarnation", Capabilities: capabilities, VTProfile: appRuntime.VTProfileV1, ProcessProfile: &appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}}
	if role == appRuntime.RoleLogin {
		identity.Capabilities = append(identity.Capabilities, appRuntime.CapabilityCodexAuthOwnerBootstrapV1, appRuntime.CapabilityCodexAuthProjectionV1)
		identity.CodexAuthOwner = &appRuntime.CodexAuthOwnerContext{Version: 1, Generation: "generation", PrivateHome: "/home/sandbox/.codex-owner", AuthFile: "/home/sandbox/.codex-owner/auth.json"}
	}
	return &terminalAgentBridge{runtime: r, queue: make(chan map[string]any, 4), identity: identity}, nil
}

type terminalAgentBridge struct {
	runtime     *terminalAgentRuntime
	queue       chan map[string]any
	identity    appRuntime.AgentIdentity
	loseReceive atomic.Bool
}

func (b *terminalAgentBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (b *terminalAgentBridge) Close() error                       { return nil }
func (b *terminalAgentBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	kind, _ := message["type"].(string)
	requestID, _ := message["request_id"].(string)
	if kind == "terminal.open" && b.runtime.beforeOpen != nil {
		if err := b.runtime.beforeOpen(ctx); err != nil {
			return err
		}
	}
	if kind == "terminal.inspect" && b.runtime.beforeInspect != nil {
		b.runtime.beforeInspect()
	}
	b.runtime.mu.Lock()
	defer b.runtime.mu.Unlock()
	if b.runtime.terminals == nil {
		b.runtime.terminals = map[string]runtimeTerminal{}
	}
	switch kind {
	case "terminal.open":
		b.runtime.lastLaunchKind, _ = message["launch_kind"].(string)
		b.runtime.lastAgentVersion, _ = message["agent_version"].(string)
		b.runtime.lastAgentAdapter, _ = message["agent_adapter"].(string)
		b.runtime.lastMetadataProvider, _ = message["metadata_provider"].(string)
		if values, ok := message["argv"].([]any); ok {
			b.runtime.lastArgv = b.runtime.lastArgv[:0]
			for _, value := range values {
				if text, ok := value.(string); ok {
					b.runtime.lastArgv = append(b.runtime.lastArgv, text)
				}
			}
		}
		if b.runtime.rejectOpen.Load() {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "terminal_capacity_exhausted", "message": "runtime terminal capacity is exhausted", "acceptance": appRuntime.AgentAcceptanceRejectedBeforeAcceptance}
			break
		}
		id, _ := message["terminal_id"].(string)
		terminalValue, exists := b.runtime.terminals[id]
		if !exists {
			b.runtime.opens.Add(1)
			now := time.Now().UTC()
			terminalValue = runtimeTerminal{ID: id, Generation: int64(message["generation"].(float64)), Status: StateRunning, RuntimeIncarnation: "incarnation", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("a", 64), ProcessSpecDigest: strings.Repeat("b", 64), DisplayState: DisplayLive, StartedAt: &now}
			if b.runtime.earlyFailure {
				terminalValue.Status = StateEnded
				terminalValue.EndReason = EndStartFailed
				terminalValue.StartFailureStage = "acceptance"
				terminalValue.EndedAt = &now
			}
			b.runtime.terminals[id] = terminalValue
		}
		if b.runtime.loseAck.CompareAndSwap(true, false) {
			b.loseReceive.Store(true)
			return nil
		}
		b.queue <- map[string]any{"type": "terminal.open.result", "request_id": requestID, "terminal": terminalValue}
	case "terminal.inspect":
		b.runtime.lastInspectIncarnation, _ = message["runtime_incarnation"].(string)
		if b.runtime.failInspect.Load() {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "runtime_unavailable", "message": "runtime inspection is unavailable"}
			break
		}
		requested, _ := message["terminal_id"].(string)
		terminalValue, exists := b.runtime.terminals[requested]
		if !exists {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "terminal_not_found", "message": "terminal was not found"}
			break
		}
		b.queue <- map[string]any{"type": "terminal.inspect.result", "request_id": requestID, "terminal": terminalValue}
	case "runtime.inspect":
		b.queue <- map[string]any{"type": "runtime.inspect.result", "request_id": requestID, "terminal_limit": 8}
	case "terminal.terminate":
		b.runtime.terminations.Add(1)
		force, _ := message["force"].(bool)
		b.runtime.lastTerminateForce.Store(force)
		if b.runtime.failTerminate.Load() {
			return io.ErrClosedPipe
		}
		if b.runtime.terminationError != nil {
			if code := b.runtime.terminationError(message); code != "" {
				b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": code, "message": "terminal close fence identity is invalid"}
				break
			}
		}
		closeAfterEnd, _ := message["close_after_end"].(bool)
		b.runtime.closeAfterEnd.Store(closeAfterEnd)
		now := time.Now().UTC()
		id, _ := message["terminal_id"].(string)
		terminalValue, exists := b.runtime.terminals[id]
		if !exists && closeAfterEnd {
			generation, _ := message["generation"].(float64)
			terminalValue = runtimeTerminal{ID: id, Generation: int64(generation), RuntimeIncarnation: testStringValue(message["runtime_incarnation"]),
				OperationID: testStringValue(message["open_operation_id"]), SpecFingerprint: testStringValue(message["spec_fingerprint"]), ProcessProfileID: testStringValue(message["process_profile_id"]), ProcessProfileDigest: testStringValue(message["process_profile_digest"]), ProcessSpecDigest: testStringValue(message["process_spec_digest"]), DisplayState: DisplayLive, Closed: true}
		}
		terminalValue.Status = StateEnded
		terminalValue.EndReason = EndUserTerminated
		terminalValue.EndedAt = &now
		if b.runtime.hangTerminate {
			terminalValue.Status = StateStopping
			terminalValue.EndedAt = nil
			terminalValue.StopRequestedAt = &now
		}
		b.runtime.terminals[id] = terminalValue
		if b.runtime.loseTerminateAck.CompareAndSwap(true, false) {
			b.loseReceive.Store(true)
			return nil
		}
		if b.runtime.terminationReply != nil {
			terminalValue = b.runtime.terminationReply(terminalValue)
		}
		b.queue <- map[string]any{"type": "terminal.terminate.result", "request_id": requestID, "terminal": terminalValue}
	case "terminal.attach":
		b.runtime.lastAttachIntent, _ = message["intent"].(string)
		b.runtime.attachIntents = append(b.runtime.attachIntents, b.runtime.lastAttachIntent)
		if b.runtime.failAttach.Load() {
			return io.ErrClosedPipe
		}
		if epoch, ok := message["expected_controller_epoch"].(float64); ok {
			b.runtime.lastAttachExpectedEpoch = int64(epoch)
		}
		b.queue <- map[string]any{"type": "terminal.attach.result", "request_id": requestID, "attached": true}
	case "terminal.control.prepare":
		b.queue <- map[string]any{"type": "terminal.control.prepare.result", "request_id": requestID, "status": "prepared"}
	}
	return nil
}

func TestPrepareAttachmentPersistsIntentOnCurrentRuntime(t *testing.T) {
	service, _, _ := newTerminalService(t)
	defer service.Shutdown()
	opened, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-control"})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := service.PrepareAttachment(t.Context(), "owner", opened.ID, "browser", "control-operation", "acquire_or_resume", opened.Generation, opened.RuntimeIncarnation, opened.ControllerEpoch)
	if err != nil || prepared.ID != opened.ID {
		t.Fatalf("prepared=%+v error=%v", prepared, err)
	}
}

func TestCurrentResumeForwardsPreparedControllerEpoch(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	opened, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-resume-epoch"})
	if err != nil {
		t.Fatal(err)
	}
	bridge, _, err := service.AttachWithIntent(t.Context(), "owner", opened.ID, "new-attachment", "stable-browser", "resume", "resume-operation", "acquire_or_resume", 7)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	runtime.mu.Lock()
	epoch := runtime.lastAttachExpectedEpoch
	runtime.mu.Unlock()
	if epoch != 7 {
		t.Fatalf("resume expected controller epoch = %d, want 7", epoch)
	}
}

type delayedTerminalRuntime struct {
	appRuntime.AgentRuntime
	mu               sync.Mutex
	events           []string
	stage            string
	entered, release chan struct{}
}

func (r *delayedTerminalRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.AgentRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &delayedTerminalBridge{AgentBridge: bridge, runtime: r}, nil
}

type delayedTerminalBridge struct {
	appRuntime.AgentBridge
	runtime *delayedTerminalRuntime
}

func (b *delayedTerminalBridge) Send(ctx context.Context, value any) error {
	message, _ := value.(map[string]any)
	delayed := message["type"] == "terminal.attach" && message["attachment_id"] == "old-attachment"
	if delayed && b.runtime.stage == "before" {
		close(b.runtime.entered)
		select {
		case <-b.runtime.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if message["type"] == "terminal.attach" {
		b.runtime.mu.Lock()
		b.runtime.events = append(b.runtime.events, testStringValue(message["type"])+":"+testStringValue(message["intent"])+":"+testStringValue(message["attachment_id"]))
		b.runtime.mu.Unlock()
	}
	if err := b.AgentBridge.Send(ctx, value); err != nil {
		return err
	}
	if delayed && b.runtime.stage == "after" {
		close(b.runtime.entered)
		select {
		case <-b.runtime.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func testStringValue(value any) string {
	result, _ := value.(string)
	return result
}

func TestTerminalCloseIntentSurvivesLostSend(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	opened, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "open-close-recovery"})
	if err != nil {
		t.Fatal(err)
	}
	runtime.failTerminate.Store(true)
	if _, err := service.Close(t.Context(), "owner", opened.ID, "close-recovery", false); err == nil {
		t.Fatal("close send failure was not returned")
	}
	durable, _ := repository.TerminalByID(t.Context(), opened.ID)
	if durable.CloseOperationID != "close-recovery" || durable.State != StateStopping {
		t.Fatalf("durable close intent = %+v", durable)
	}
	runtime.failTerminate.Store(false)
	sandbox, _ := service.sessions.Get(t.Context(), "owner", "session")
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	closed, _ := repository.TerminalByID(t.Context(), opened.ID)
	if closed.State != StateEnded || closed.ClosedAt == nil {
		t.Fatalf("recovered close = %+v", closed)
	}
}

func TestEndedTerminalCloseIntentFinalizesWhenRuntimeReleaseIsUnavailable(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	now := time.Now().UTC()
	repository.records["ended-close"] = Record{ID: "ended-close", OwnerID: "owner", SessionID: "session", Generation: 1, OperationID: "open-ended", State: StateEnded, CloseOperationID: "close-ended", RuntimeIncarnation: "incarnation", CreatedAt: now, EndedAt: &now}
	runtime.failTerminate.Store(true)
	sandbox, _ := service.sessions.Get(t.Context(), "owner", "session")
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	closed, err := repository.TerminalByID(t.Context(), "ended-close")
	if err != nil || closed.ClosedAt == nil {
		t.Fatalf("closed terminal=%+v err=%v", closed, err)
	}
}

func TestTerminalOpenPersistsConfirmedRuntimeRejection(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	runtime.rejectOpen.Store(true)
	result, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "rejected-open"})
	if err == nil || result.State != StateEnded || result.EndReason != EndStartFailed || !result.RejectedBeforeAcceptance() || result.ClosedAt == nil {
		t.Fatalf("confirmed rejection result=%+v err=%v", result, err)
	}
	stored, loadErr := repository.TerminalByID(t.Context(), result.ID)
	if loadErr != nil || stored.State != StateEnded {
		t.Fatalf("stored rejection=%+v err=%v", stored, loadErr)
	}
	visible, listErr := service.List(t.Context(), "owner", "session")
	if listErr != nil || len(visible) != 0 {
		t.Fatalf("rejection receipt leaked into terminal inventory: %+v err=%v", visible, listErr)
	}
}

type rejectionWriteFailureRepository struct {
	*terminalRepository
	fail bool
}

func (r *rejectionWriteFailureRepository) TransitionTerminal(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if r.fail && from == StateStarting && to == StateEnded {
		return false, errors.New("injected rejection projection outage")
	}
	return r.terminalRepository.TransitionTerminal(ctx, id, from, to, fields)
}

func TestTerminalRejectionIsNotDefinitiveUntilProjectionIsDurable(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	faulty := &rejectionWriteFailureRepository{terminalRepository: repository, fail: true}
	service.repository = faulty
	runtime.rejectOpen.Store(true)
	_, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "rejection-storage-fault"})
	var agentErr *appRuntime.AgentError
	if err == nil || errors.As(err, &agentErr) {
		t.Fatalf("non-durable rejection must be unknown/retryable, got %v", err)
	}
	stored, loadErr := repository.TerminalByOperation(t.Context(), "session", "rejection-storage-fault")
	if loadErr != nil || stored.State != StateStarting {
		t.Fatalf("stored terminal=%+v err=%v", stored, loadErr)
	}
	faulty.fail = false
	runtime.rejectOpen.Store(false)
	sandbox, _ := service.sessions.Get(t.Context(), "owner", "session")
	if err := service.RecoverSession(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	if runtime.opens.Load() != 1 {
		t.Fatalf("reconciled opens=%d, want one", runtime.opens.Load())
	}
}

type delayedOpenRuntime struct {
	*terminalAgentRuntime
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *delayedOpenRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.terminalAgentRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &delayedOpenBridge{AgentBridge: bridge, owner: r}, nil
}

type delayedOpenBridge struct {
	appRuntime.AgentBridge
	owner *delayedOpenRuntime
}

func (b *delayedOpenBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	if message["type"] == "terminal.open" {
		b.owner.once.Do(func() { close(b.owner.entered) })
		select {
		case <-b.owner.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.AgentBridge.Send(ctx, value)
}

func TestTerminalCloseFencesDelayedInitialOpen(t *testing.T) {
	service, repository, runtime := newTerminalService(t)
	defer service.Shutdown()
	delayed := &delayedOpenRuntime{terminalAgentRuntime: runtime, entered: make(chan struct{}), release: make(chan struct{})}
	service.runtime = delayed
	done := make(chan error, 1)
	go func() {
		_, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "delayed-open"})
		done <- err
	}()
	<-delayed.entered
	persisted, err := repository.TerminalByOperation(t.Context(), "session", "delayed-open")
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(t.Context(), "owner", persisted.ID, "close-delayed-open", false)
	if err != nil || closed.ClosedAt == nil {
		t.Fatalf("close=%+v err=%v", closed, err)
	}
	close(delayed.release)
	<-done
	if runtime.opens.Load() != 0 {
		t.Fatalf("delayed closed terminal spawned %d processes", runtime.opens.Load())
	}
}

func TestTerminalLimitComesFromFrozenSandboxSpec(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	frozen, _ := service.sessions.Get(t.Context(), "owner", "session")
	frozen.Lifecycle.Provision.Spec.AgentEnvironment = []string{"PANDBOX_RUNTIME_MAX_TERMINALS=8"}
	sessions, err := session.NewService(&terminalSessionRepository{record: frozen}, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service.sessions = sessions
	service.SetTerminalLimit(2)
	limit, err := service.Limit(t.Context(), "owner", "session")
	if err != nil || limit != 8 {
		t.Fatalf("limit=%d err=%v, want frozen limit 8", limit, err)
	}
}

func TestTerminalInspectCarriesRuntimeIncarnation(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	sandbox := session.Record{ID: "session", ContainerID: "container", RuntimeIncarnation: "incarnation"}
	if _, err := service.inspectTerminalTarget(context.Background(), workspaceRuntimeTarget(sandbox), "missing"); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.lastInspectIncarnation != sandbox.RuntimeIncarnation {
		t.Fatalf("terminal.inspect runtime_incarnation = %q, want %q", runtime.lastInspectIncarnation, sandbox.RuntimeIncarnation)
	}
}

func TestTerminalProjectionClearsReleasedRuntimeOwners(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	current := Record{ID: "terminal", SessionID: "session", Generation: 1, State: StateRunning, RuntimeIncarnation: "incarnation", ControllerID: "old-controller", SupervisorPID: 12, PayloadPID: 13, CreatedAt: time.Now().UTC()}
	repository.records[current.ID] = current
	projected, err := service.apply(context.Background(), current, runtimeTerminal{ID: current.ID, Generation: current.Generation, Status: StateRunning, RuntimeIncarnation: current.RuntimeIncarnation, DisplayState: DisplayLive})
	if err != nil {
		t.Fatal(err)
	}
	if projected.ControllerID != "" || projected.SupervisorPID != 0 || projected.PayloadPID != 0 {
		t.Fatalf("released runtime owners remained projected: %+v", projected)
	}
}

type recentTerminalModels struct {
	*terminalRepository
	attempts int
	failures int
	models   []session.RecentAgentModel
}

func (r *recentTerminalModels) RecordRecentAgentModel(_ context.Context, owner string, model session.RecentAgentModel) error {
	r.attempts++
	if r.attempts <= r.failures || owner != "owner" {
		return errors.New("model history unavailable")
	}
	r.models = append(r.models, model)
	return nil
}

func TestInitialTerminalModelWaitsForTheAgentAndRetriesHistory(t *testing.T) {
	ctx := t.Context()
	started := time.Now().UTC()
	bound := started.Add(time.Minute)
	later := bound.Add(time.Second)
	selection := session.AgentSelection{Kind: agents.Codex, Model: "gpt-6.1-sol", Effort: "medium"}
	edited := session.AgentSelection{Kind: agents.Codex, Model: "gpt-6.2-sol", Effort: "high"}
	sandbox := session.Record{ID: "session", OwnerID: "owner", Status: session.StateReady,
		InitialTerminal: &session.InitialTerminalIntent{OperationID: "initial"},
		AgentSelection:  &edited, AgentSelectionRevision: 2}
	term := Record{ID: "tab", SessionID: sandbox.ID, OwnerID: sandbox.OwnerID, OperationID: "initial",
		State: StateStarting, Generation: 1, LaunchKind: agents.Codex, RuntimeIncarnation: "incarnation",
		Argv: []string{"/bin/bash", "-ic", `/opt/pandbox/runtime/bin/pandbox-codex-launch "$@" || exit "$?"; exec /bin/bash -i`,
			"/opt/pandbox/runtime/bin/pandbox-codex-launch", "--model", "gpt-6.1-sol", "-c", `model_reasoning_effort="medium"`}}
	sandbox.InitialTerminal.Argv = term.Argv
	repo := &recentTerminalModels{terminalRepository: &terminalRepository{records: map[string]Record{term.ID: term}}, failures: 2}
	runtime := &terminalAgentRuntime{}
	sessions, err := session.NewService(&terminalSessionRepository{record: sandbox}, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ctx, repo, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	remote := runtimeTerminal{ID: term.ID, Generation: term.Generation, RuntimeIncarnation: term.RuntimeIncarnation,
		Status: StateRunning, StartedAt: &started}
	apply := func() {
		t.Helper()
		term, err = service.apply(ctx, term, remote)
		if err != nil || term.State != remote.Status {
			t.Fatalf("state=%s err=%v", term.State, err)
		}
	}
	apply()
	if repo.attempts != 0 {
		t.Fatal("a running shell established an agent's success")
	}
	remote.Agent = &AgentMetadata{Kind: agents.Codex, Binding: "root", Activity: "idle", ObservedAt: &bound, Revision: 2}
	apply()
	if repo.attempts != 1 || len(repo.models) != 0 {
		t.Fatal("the first observed agent did not attempt to record its model")
	}
	remote.Agent, remote.Status, remote.EndedAt = nil, StateEnded, &later
	apply()
	if repo.attempts != 2 || len(repo.models) != 0 {
		t.Fatal("terminal closure did not retry its first confirmed launch")
	}
	for range 2 {
		if err := service.RecoverSession(ctx, sandbox); err != nil {
			t.Fatal(err)
		}
	}
	want := session.RecentAgentModel{AgentSelection: selection, SucceededAt: bound, SourceID: term.ID}
	if repo.attempts != 3 || len(repo.models) != 1 || repo.models[0] != want {
		t.Fatalf("attempts=%d written=%+v", repo.attempts, repo.models)
	}
}

func TestInitialAgentModelRequiresMatchingLaunchArguments(t *testing.T) {
	selection := session.AgentSelection{Kind: agents.Claude, Model: "claude-sonnet-5-5", Effort: "medium"}
	argv := []string{"/bin/bash", "-ic", `/opt/pandbox/runtime/bin/pandbox-claude-launch "$@" || exit "$?"; exec /bin/bash -i`,
		"/opt/pandbox/runtime/bin/pandbox-claude-launch", "--model", "claude-sonnet-5-5", "--effort", "medium"}
	if actual, ok := initialAgentSelection(agents.Claude, argv); !ok || actual != selection {
		t.Fatal("selected model and effort were present in the frozen launch")
	}
	argv[7] = "retired-effort"
	selection.Effort = argv[7]
	if actual, ok := initialAgentSelection(agents.Claude, argv); !ok || actual != selection {
		t.Fatal("a retired effort was discarded from an already accepted launch")
	}
	argv[7] = "bad\neffort"
	if _, ok := initialAgentSelection(agents.Claude, argv); ok {
		t.Fatal("a malformed effort was accepted")
	}
	if _, ok := initialAgentSelection(agents.Claude, argv[:4]); ok {
		t.Fatal("a launch without model arguments was accepted")
	}
}

func TestTerminalProjectionOrdersAgentSnapshotsWithinBinding(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	now := time.Now().UTC()
	current := Record{ID: "terminal", SessionID: "session", Generation: 1, LaunchKind: "codex", State: StateRunning, RuntimeIncarnation: "incarnation", Agent: &AgentMetadata{Kind: "codex", Activity: "working", Binding: "root-a", Revision: 4, ObservedAt: &now}, CreatedAt: now}
	repository.records[current.ID] = current
	stale := now.Add(time.Second)
	projected, err := service.apply(context.Background(), current, runtimeTerminal{ID: current.ID, Generation: current.Generation, Status: StateRunning, RuntimeIncarnation: current.RuntimeIncarnation, LaunchKind: "codex", DisplayState: DisplayLive, Agent: &AgentMetadata{Kind: "codex", Activity: "idle", Binding: "root-a", Revision: 3, ObservedAt: &stale}})
	if err != nil {
		t.Fatal(err)
	}
	if projected.Agent.Activity != "working" || projected.Agent.Revision != 4 {
		t.Fatalf("stale agent snapshot replaced current projection: %+v", projected.Agent)
	}
	projected, err = service.apply(context.Background(), projected, runtimeTerminal{ID: current.ID, Generation: current.Generation, Status: StateRunning, RuntimeIncarnation: current.RuntimeIncarnation, LaunchKind: "codex", DisplayState: DisplayLive, Agent: &AgentMetadata{Kind: "codex", Activity: "idle", Binding: "root-b", Revision: 1, ObservedAt: &stale}})
	if err != nil || projected.Agent.Binding != "root-a" || projected.Agent.Activity != "working" {
		t.Fatalf("lower revision from another binding replaced the current epoch: agent=%+v err=%v", projected.Agent, err)
	}
}

func TestTerminalProjectionDiagnosesBindingChangeAndRejectedRevision(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	var output bytes.Buffer
	service.logger = slog.New(slog.NewJSONHandler(&output, nil))
	now := time.Now().UTC()
	agent := AgentMetadata{Kind: "codex", Activity: "idle", Binding: "thread-a", Revision: 4, ObservedAt: &now}
	normalizeAgentMetadata(&agent)
	current := Record{ID: "terminal", SessionID: "session", Generation: 1, LaunchKind: "codex", State: StateRunning, RuntimeIncarnation: "incarnation", Agent: &agent, CreatedAt: now}
	repository.records[current.ID] = current
	for _, test := range []struct {
		revision         int64
		binding, outcome string
	}{{5, "thread-b", "accepted"}, {3, "thread-a", "stale_rejected"}} {
		incoming := agent
		incoming.Binding, incoming.Revision = test.binding, test.revision
		projected, err := service.apply(t.Context(), current, runtimeTerminal{ID: current.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: current.RuntimeIncarnation, LaunchKind: "codex", DisplayState: DisplayLive, Agent: &incoming})
		if err != nil {
			t.Fatal(err)
		}
		var event map[string]any
		if err := json.Unmarshal(output.Bytes(), &event); err != nil {
			t.Fatalf("binding-only transition missing: %v %s", err, output.String())
		}
		if event["event"] != "agent_metadata_projection" || event["outcome"] != test.outcome || event["thread_id"] != test.binding || event["agent_revision"] != float64(test.revision) {
			t.Fatalf("wrong diagnostic: %#v", event)
		}
		if projected.Agent.Binding != "thread-b" || projected.Agent.Revision != 5 {
			t.Fatalf("logging changed fencing: %+v", projected.Agent)
		}
		current = projected
		output.Reset()
	}
	incoming := *current.Agent
	incoming.Activity, incoming.PendingInputCount, incoming.Revision = "needs_input", 1, 6
	projected, err := service.apply(t.Context(), current, runtimeTerminal{ID: current.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: current.RuntimeIncarnation, LaunchKind: "codex", DisplayState: DisplayLive, Agent: &incoming})
	if err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := json.Unmarshal(output.Bytes(), &event); err != nil {
		t.Fatalf("activity-only transition missing: %v %s", err, output.String())
	}
	if event["activity"] != "needs_input" || event["pending_input_count"] != float64(1) || event["agent_revision"] != float64(6) || projected.Agent.Activity != "needs_input" {
		t.Fatalf("wrong activity diagnostic/projection: %#v %+v", event, projected.Agent)
	}
}

func TestTerminalProjectionAtomicallyRejectsStaleConcurrentAgentWriter(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	now := time.Now().UTC()
	staleRead := Record{ID: "terminal", SessionID: "session", Generation: 1, LaunchKind: "codex", State: StateRunning, RuntimeIncarnation: "incarnation", Agent: &AgentMetadata{Kind: "codex", Activity: "idle", Binding: "root", Revision: 1, ObservedAt: &now}, CreatedAt: now}
	stored := staleRead
	stored.Agent = &AgentMetadata{Kind: "codex", Activity: "needs_input", Binding: "root", Revision: 3, PendingInputCount: 1, ObservedAt: &now}
	repository.records[stored.ID] = stored
	projected, err := service.apply(context.Background(), staleRead, runtimeTerminal{ID: staleRead.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: "incarnation", LaunchKind: "codex", DisplayState: DisplayLive, Agent: &AgentMetadata{Kind: "codex", Activity: "working", Binding: "root", Revision: 2, ObservedAt: &now}})
	if err != nil {
		t.Fatal(err)
	}
	if projected.Agent.Revision != 3 || projected.Agent.Activity != "needs_input" {
		t.Fatalf("stale writer replaced stored revision 3: %+v", projected.Agent)
	}
}

func TestTerminalProjectionOrdersControlledConcurrentAgentWriters(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	now := time.Now().UTC()
	current := Record{ID: "terminal", SessionID: "session", Generation: 1, LaunchKind: "codex", State: StateRunning, RuntimeIncarnation: "incarnation", Agent: &AgentMetadata{Kind: "codex", Activity: "idle", Binding: "root", Revision: 1, ObservedAt: &now}, CreatedAt: now}
	repository.records[current.ID] = current
	staleAtCAS := make(chan struct{})
	releaseStale := make(chan struct{})
	repository.beforeAgentUpdate = func(metadata AgentMetadata) {
		if metadata.Revision == 2 {
			close(staleAtCAS)
			<-releaseStale
		}
	}
	staleDone := make(chan error, 1)
	go func() {
		_, err := service.apply(context.Background(), current, runtimeTerminal{ID: current.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: "incarnation", LaunchKind: "codex", DisplayState: DisplayLive, Agent: &AgentMetadata{Kind: "codex", Activity: "working", Binding: "root", Revision: 2, ObservedAt: &now}})
		staleDone <- err
	}()
	<-staleAtCAS
	if _, err := service.apply(context.Background(), current, runtimeTerminal{ID: current.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: "incarnation", LaunchKind: "codex", DisplayState: DisplayLive, Agent: &AgentMetadata{Kind: "codex", Activity: "needs_input", Binding: "root", Revision: 3, PendingInputCount: 1, ObservedAt: &now}}); err != nil {
		t.Fatal(err)
	}
	close(releaseStale)
	if err := <-staleDone; err != nil {
		t.Fatal(err)
	}
	stored := repository.records[current.ID]
	if stored.Agent.Revision != 3 || stored.Agent.Activity != "needs_input" {
		t.Fatalf("delayed concurrent writer replaced revision 3: %+v", stored.Agent)
	}
}

func (b *terminalAgentBridge) Receive(ctx context.Context, destination any) error {
	if b.loseReceive.CompareAndSwap(true, false) {
		return io.EOF
	}
	select {
	case value := <-b.queue:
		encoded, _ := json.Marshal(value)
		return json.Unmarshal(encoded, destination)
	case <-ctx.Done():
		return ctx.Err()
	}
}

type offlineTerminalRuntime struct{ terminalAgentRuntime }

func (*offlineTerminalRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, errors.New("sandbox temporarily unreachable")
}

func TestReconcileIsolatesAnUnavailableTerminal(t *testing.T) {
	runtime := &offlineTerminalRuntime{}
	sessionRepository := &terminalSessionRepository{record: session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeReachable: true}}
	sessions, _ := session.NewService(sessionRepository, runtime, terminalProvisioner{}, terminalImages{})
	record := Record{ID: "terminal", OwnerID: "owner", SessionID: "session", Generation: 1, State: StateRunning, RuntimeIncarnation: "incarnation", CreatedAt: time.Now()}
	repository := &terminalRepository{records: map[string]Record{record.ID: record}}
	service, err := NewService(context.Background(), repository, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatalf("one unavailable runtime made global startup recovery fatal: %v", err)
	}
}

func TestInitialSendHonorsRequestCancellation(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	managerCtx, stopManager := context.WithCancel(t.Context())
	service.mutationCtx = managerCtx
	defer stopManager()
	defer service.Shutdown()
	delayed := &delayedTerminalRuntime{AgentRuntime: runtime, stage: "before", entered: make(chan struct{}), release: make(chan struct{})}
	service.runtime = delayed
	tab, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "cancel-open"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.PrepareAttachment(t.Context(), "owner", tab.ID, "browser", "cancel-operation", "takeover", tab.Generation, tab.RuntimeIncarnation, 0); err != nil {
		t.Fatal(err)
	}
	requestCtx, cancelRequest := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		bridge, _, attachErr := service.AttachWithIntent(requestCtx, "owner", tab.ID, "old-attachment", "browser", "resume", "cancel-operation", "takeover", 0)
		if bridge != nil {
			_ = bridge.Close()
		}
		done <- attachErr
	}()
	<-delayed.entered
	cancelRequest()
	select {
	case attachErr := <-done:
		if !errors.Is(attachErr, context.Canceled) {
			t.Fatalf("canceled attach = %v, want context canceled", attachErr)
		}
	case <-time.After(time.Second):
		t.Fatal("request cancellation left legacy initial Send blocked")
	}
}

func TestProjectPreparationGatesTerminalAndCodex(t *testing.T) {
	runtime := &terminalAgentRuntime{}
	profile := terminalTestProfile()
	record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &profile, RuntimeReachable: true}
	record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "failed", Generation: 1, FeatureAvailable: true}
	sessions, err := session.NewService(&terminalSessionRepository{record: record}, runtime, terminalProvisioner{}, terminalImages{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(t.Context(), &terminalRepository{records: map[string]Record{}}, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	if _, err = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "too-early-terminal", LaunchKind: "terminal"}); !errors.Is(err, ErrConflict) {
		t.Fatal("Terminal started before project readiness", err)
	}
	if _, err = service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "too-early-codex", LaunchKind: "codex"}); !errors.Is(err, ErrConflict) {
		t.Fatal("Codex started before project readiness", err)
	}
}

func TestTerminalEarlyFailureProjectionIsNotLostAcknowledgement(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	var logs bytes.Buffer
	service.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	runtime.earlyFailure = true
	record, err := service.Open(context.Background(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "early-failure"})
	if err != nil || record.State != StateEnded || record.EndReason != EndStartFailed || record.StartFailureStage != "acceptance" {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	if strings.Contains(logs.String(), "acknowledgement was lost") || !strings.Contains(logs.String(), "terminal_start_failed") {
		t.Fatal(logs.String())
	}
	for range 2 {
		closed, err := service.Terminate(context.Background(), "owner", record.ID, "close-failure")
		if err != nil || closed.State != StateEnded {
			t.Fatalf("close %+v %v", closed, err)
		}
	}
	if runtime.opens.Load() != 1 {
		t.Fatal("failure launched again")
	}
}

func TestClaudeFailureNotificationAndRuntimeCleanupProjection(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	current := Record{ID: "claude-tab", OwnerID: "owner", SessionID: "session", Generation: 1, LaunchKind: "claude", State: StateRunning, RuntimeIncarnation: "incarnation", CreatedAt: time.Now()}
	repository.records[current.ID] = current
	var events []string
	service.SetAgentFailureNotifier(func(owner, sessionID, kind string) { events = append(events, owner+":"+sessionID+":"+kind) })
	remote := runtimeTerminal{ID: current.ID, Generation: 1, Status: StateRunning, RuntimeIncarnation: "incarnation", LaunchKind: "claude", DisplayState: DisplayLive,
		Agent: &AgentMetadata{Kind: "claude", Activity: "idle", Revision: 1, AuthError: "authentication_failed"}}
	projected, err := service.apply(t.Context(), current, remote)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0] != "owner:session:claude" {
		t.Fatalf("events=%v", events)
	}
	if _, err = service.apply(t.Context(), projected, remote); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatal("same observation emitted repeatedly")
	}
	remote.Agent.Revision = 0
	if _, err = service.apply(t.Context(), projected, remote); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatal("stale observation emitted")
	}
	remote.Agent = nil
	remote.Status = StateStopping
	remote.CleanupStatus, remote.CleanupReason = "unconfirmed", "process_group_busy"
	projected, err = service.apply(t.Context(), projected, remote)
	if err != nil || projected.CleanupStatus != "unconfirmed" || projected.CleanupReason != "process_group_busy" {
		t.Fatalf("projection=%+v err=%v", projected, err)
	}
	remote.Status, remote.EndReason = StateEnded, EndUserTerminated
	remote.CleanupStatus, remote.CleanupReason = "confirmed", "cgroup_empty"
	projected, err = service.apply(t.Context(), projected, remote)
	if err != nil || projected.CleanupStatus != "confirmed" || projected.CleanupReason != "cgroup_empty" {
		t.Fatalf("projection=%+v err=%v", projected, err)
	}
}
