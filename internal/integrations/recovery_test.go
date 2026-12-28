package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type recoveringOwnerRuntime struct {
	startBoundary func()

	*fakeRuntime
	mu                    sync.Mutex
	containers            map[string]appRuntime.Sandbox
	home                  appRuntime.CodexOwnerHome
	stopped               bool
	stopUnknown           bool
	lostCreate, lostStart bool
	disposed              bool
}

func (r *recoveringOwnerRuntime) Inspect(_ context.Context, id string) (appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.containers[id]
	if !ok {
		return v, appRuntime.ErrSandboxContainerMissing
	}
	return v, nil
}
func (r *recoveringOwnerRuntime) AdoptCodexOwnerHome(_ context.Context, expected appRuntime.Sandbox, gen string) (appRuntime.CodexOwnerHome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	actual, ok := r.containers[expected.ContainerID]
	if !ok || actual.OperationID != expected.OperationID || actual.SpecFingerprint != expected.SpecFingerprint || actual.ImageID != expected.ImageID {
		return r.home, appRuntime.ErrSandboxIdentityMismatch
	}
	home := r.home
	home.AdoptedFrom = actual
	return home, nil
}
func (r *recoveringOwnerRuntime) VerifyCodexOwnerHome(_ context.Context, home appRuntime.CodexOwnerHome) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if home.Volume != r.home.Volume || home.Generation != r.home.Generation || r.disposed {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}
func (r *recoveringOwnerRuntime) StopCodexOwner(_ context.Context, expected appRuntime.Sandbox) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopUnknown {
		return appRuntime.ErrTerminationUnconfirmed
	}
	v, ok := r.containers[expected.ContainerID]
	if ok {
		v.Running = false
		r.containers[expected.ContainerID] = v
	}
	r.stopped = true
	return nil
}
func (r *recoveringOwnerRuntime) EnsureSandbox(ctx context.Context, spec appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopped || spec.PrivateHome == nil || spec.PrivateHome.Volume != r.home.Volume {
		return appRuntime.ProvisioningResult{}, errors.New("candidate created without protected home and stop proof")
	}
	if old, ok := r.containers[spec.SessionID]; ok {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: old}, nil
	}
	value, err := r.fakeRuntime.EnsureSandbox(ctx, spec)
	value.Sandbox.OperationID = spec.OperationID
	value.Sandbox.SpecFingerprint = spec.SpecFingerprint
	value.Sandbox.ImageID = spec.Image
	value.Sandbox.RuntimeProtocol = appRuntime.AgentProtocolV1
	value.Sandbox.RuntimeContract = appRuntime.ContractDigestForRole(appRuntime.RoleLogin)
	r.containers[value.Sandbox.ContainerID] = value.Sandbox
	if r.lostCreate {
		r.lostCreate = false
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, context.DeadlineExceeded
	}
	return value, err
}
func (r *recoveringOwnerRuntime) EnsureInitialStart(_ context.Context, expected appRuntime.Sandbox, _ appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	if r.startBoundary != nil {
		r.startBoundary()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopped {
		return appRuntime.ProvisioningResult{}, appRuntime.ErrTerminationUnconfirmed
	}
	v, ok := r.containers[expected.ContainerID]
	if !ok {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, appRuntime.ErrSandboxContainerMissing
	}
	v.Running = true
	r.containers[expected.ContainerID] = v
	if r.lostStart {
		r.lostStart = false
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, io.ErrUnexpectedEOF
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: v}, nil
}
func (r *recoveringOwnerRuntime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	v, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		return nil, err
	}
	if !v.Running {
		return nil, appRuntime.ErrSandboxContainerStopped
	}
	if incompatible := appRuntime.ObserveRuntimeCompatibility(v.Role, v.RuntimeProtocol, v.RuntimeContract, nil).Incompatibility; incompatible != nil {
		return nil, incompatible
	}
	return r.fakeRuntime.OpenAgent(ctx, expected)
}
func (r *recoveringOwnerRuntime) Delete(_ context.Context, expected appRuntime.Sandbox) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.containers[expected.ContainerID]; ok && (v.OperationID != expected.OperationID || v.SpecFingerprint != expected.SpecFingerprint || v.ImageID != expected.ImageID) {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	delete(r.containers, expected.ContainerID)
	return nil
}
func (r *recoveringOwnerRuntime) DisposeCodexOwnerHome(_ context.Context, home appRuntime.CodexOwnerHome) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.containers) != 0 {
		return errors.New("writers remain")
	}
	if home.Volume != r.home.Volume {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	r.disposed = true
	return nil
}

func newRecoveryFixture(t *testing.T, contract string) (*Service, *recoveringOwnerRuntime, codexConnectionMetadata) {
	t.Helper()
	m := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	m.ContainerID = "old-owner"
	m.Acceptance = codexAcceptanceAccepted
	m.RuntimeIncarnation = "old-instance"
	old := codexOwnerIdentity(m)
	old.Running = true
	old.RuntimeProtocol = appRuntime.AgentProtocolV1
	old.RuntimeContract = contract
	r := &recoveringOwnerRuntime{fakeRuntime: &fakeRuntime{}, containers: map[string]appRuntime.Sandbox{"old-owner": old}, home: appRuntime.CodexOwnerHome{EngineID: "engine", Volume: "anonymous-private-home", Generation: m.Generation, InstallationID: "installation", CreatedAt: "2026-10-16T00:00:00Z", AdoptedFrom: old}}
	s := lifecycleRegressionService(t, r, fixedOwnerVersions(1))
	reserveLifecycleRegression(t, s, m)
	return s, r, m
}
func advanceRecovery(t *testing.T, s *Service) codexConnectionMetadata {
	t.Helper()
	for range 12 {
		if err := s.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
		stored, err := s.connections.load(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		if stored.Metadata.Phase == connectionActive && stored.Metadata.Recovery == nil {
			return stored.Metadata
		}
	}
	stored, _ := s.connections.load(t.Context(), "owner")
	t.Fatalf("recovery did not converge: %+v", stored.Metadata)
	return stored.Metadata
}
func TestRecoveryRetainsLogicalConnectionAndHomeAcrossLostRepliesAndRestart(t *testing.T) {
	for _, contract := range []string{"", "explicit-old-contract"} {
		for _, loss := range []string{"none", "create", "start"} {
			t.Run(contract+"/"+loss, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, r, old := newRecoveryFixture(t, contract)
					r.lostCreate = loss == "create"
					r.lostStart = loss == "start"
					// Durable adoption and immutable spec precede physical stop.
					for range 3 {
						if err := s.reconcileCodexConnection(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
					stored, _ := s.connections.load(t.Context(), "owner")
					if stored.Metadata.PrivateHome == nil || r.stopped || stored.Metadata.Step != stepEnsureContainer {
						t.Fatalf("preparation order=%+v", stored.Metadata)
					}
					// A new manager replays the same stored operation, without another login.
					s.managerGeneration = 2
					got := advanceRecovery(t, s)
					if got.Generation != old.Generation || got.ContainerID == old.ContainerID || got.Acceptance != codexAcceptanceAccepted || got.PrivateHome.Volume != r.home.Volume || got.Health == nil || got.Health.Status.State != "connected" || r.disposed {
						t.Fatalf("recovery=%+v", got)
					}
					r.mu.Lock()
					writers := 0
					for _, v := range r.containers {
						if v.Running {
							writers++
						}
					}
					r.mu.Unlock()
					if writers != 1 {
						t.Fatal("writer count", writers)
					}
					// Old CAS, generation-only revocation and stale close work have no authority.
					stale := stored
					stale.Metadata.Phase = connectionClosing
					stale.Metadata.Step = stepClearProjection
					if err := s.reconcileCodexClosing(t.Context(), "owner", stale); !errors.Is(err, errCodexLifecycleChanged) {
						t.Fatal("stale cleanup accepted", err)
					}
				})
			})
		}
	}
}
func TestRecoveryUnconfirmedStopBlocksCandidateAndDisconnectWins(t *testing.T) {
	s, r, _ := newRecoveryFixture(t, "")
	r.stopUnknown = true
	for range 4 {
		if err := s.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	stored, _ := s.connections.load(t.Context(), "owner")
	if stored.Metadata.ContainerID != "" || stored.Metadata.Step != stepEnsureContainer || stored.Metadata.Retry.Reason != "predecessor_stop_unconfirmed" {
		t.Fatalf("uncertain stop=%+v", stored.Metadata)
	}
	r.mu.Lock()
	if len(r.containers) != 1 {
		t.Fatal("candidate created without stop proof")
	}
	r.stopUnknown = false
	r.mu.Unlock()
	next := closingCodexMetadata(stored.Metadata, "user_disconnect")
	next.CloseOperationID = "explicit-disconnect"
	if _, outcome, err := s.connections.replace(t.Context(), "owner", stored, next); err != nil || outcome != credentials.WriteApplied {
		t.Fatal(err)
	}
	for range 10 {
		if err := s.reconcileCodexConnection(t.Context()); errors.Is(err, credentials.ErrNotFound) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.connections.load(t.Context(), "owner"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatal("Disconnect did not finish", err)
	}
	if !r.disposed {
		t.Fatal("explicit Disconnect retained its private store")
	}
}
func TestRecoveryForeignHomeIsBlockedAndRetryResumesSameOperation(t *testing.T) {
	s, r, _ := newRecoveryFixture(t, "")
	if err := s.reconcileCodexConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.home.InstallationID = "foreign" // Return a mount rejected by the production storage boundary.
	stored, _ := s.connections.load(t.Context(), "owner")
	if err := s.recoveryFailure(t.Context(), "owner", stored, "private_home_adoption_failed", appRuntime.ErrSandboxIdentityMismatch); err != nil {
		t.Fatal(err)
	}
	blocked, _ := s.connections.load(t.Context(), "owner")
	status := codexConnectionReadStatus(blocked.Metadata, time.Now())
	if status.State != "unavailable" || status.Reason != "owner_recovery_blocked" || status.RecoveryReason != "private_home_adoption_failed" {
		t.Fatal(status)
	}
	op := blocked.Metadata.OperationID
	// Retry only clears the block; adoption later assigns a candidate operation.
	// Hold the coordinator while checking Retry's persisted authority.
	s.coordinatorRunMu.Lock()
	defer s.coordinatorRunMu.Unlock()
	if err := s.RetryCodexConnection(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	resumed, _ := s.connections.load(t.Context(), "owner")
	if resumed.Metadata.OperationID != op || resumed.Metadata.Recovery.BlockedReason != "" {
		t.Fatal("retry replaced recovery authority")
	}
}

type recoveryBlockReplyBoundary struct {
	credentials.Repository
	beforeReply func(context.Context, credentials.Record, []byte) error
	afterRead   func()
	attempted   bool
	readBacks   int
}

func (r *recoveryBlockReplyBoundary) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	r.attempted = true
	return false, r.beforeReply(ctx, record, previous)
}

func (r *recoveryBlockReplyBoundary) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	record, err := r.Repository.CredentialByID(ctx, id)
	if r.attempted {
		r.readBacks++
		if r.afterRead != nil {
			r.afterRead()
		}
	}
	return record, err
}

// Err can observe an expired Manager lease before a child context receives
// the cancellation. Keep Done open until the test ends to model that window.
type recoveryReadLease struct {
	context.Context
	revoked atomic.Bool
}

func (c *recoveryReadLease) Err() error {
	if c.revoked.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

func TestRecoveryBlockConfirmsOnlyItsExactWriteAfterLostReply(t *testing.T) {
	for _, mode := range []string{"applied", "unapplied", "competing change", "competing block", "lease lost at read-back", "definite rejection"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, _, _ := newRecoveryFixture(t, "")
			if err := s.reconcileCodexConnection(ctx); err != nil {
				t.Fatal(err)
			}
			stored, err := s.connections.load(ctx, "owner")
			if err != nil || stored.Metadata.Phase != connectionRecovering {
				t.Fatalf("recovery fixture = %s, %v", stored.Metadata.Phase, err)
			}
			vault, err := cryptoutil.NewAEAD(make([]byte, 32))
			if err != nil {
				t.Fatal(err)
			}
			repo := &credentialRepository{records: map[string]credentials.Record{stored.Record.ID: stored.Record}}
			plain, err := credentials.NewService(repo, vault)
			if err != nil {
				t.Fatal(err)
			}
			boundary := &recoveryBlockReplyBoundary{Repository: repo}
			writeErr := io.ErrUnexpectedEOF
			expectedReads := 1
			if mode == "definite rejection" {
				writeErr = fmt.Errorf("PRIVATE_CANARY: %w", credentials.ErrWriteRejected)
				expectedReads = 0
			}
			if mode == "lease lost at read-back" {
				lease := &recoveryReadLease{Context: ctx}
				s.mutationCtx = lease
				boundary.afterRead = func() { lease.revoked.Store(true) }
			}
			boundary.beforeReply = func(ctx context.Context, record credentials.Record, previous []byte) error {
				switch mode {
				case "applied", "lease lost at read-back":
					if applied, err := repo.ReplaceCredentialVersion(ctx, record, previous); err != nil || !applied {
						t.Fatalf("fixture did not apply the block: %v, %v", applied, err)
					}
				case "competing change":
					next := closingCodexMetadata(stored.Metadata, "user_disconnect")
					next.CloseOperationID = "explicit-disconnect"
					if _, outcome, err := (codexConnectionRepository{credentials: plain}).replace(ctx, "owner", stored, next); err != nil || outcome != credentials.WriteApplied {
						t.Fatalf("competing write did not win: %v, %v", outcome, err)
					}
				case "competing block":
					raw, err := vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
					if err != nil {
						t.Fatal(err)
					}
					var next codexConnectionMetadata
					if err := json.Unmarshal(raw, &next); err != nil {
						t.Fatal(err)
					}
					next.Recovery.BlockedReason = "predecessor_stop_unconfirmed"
					if _, outcome, err := (codexConnectionRepository{credentials: plain}).replace(ctx, "owner", stored, next); err != nil || outcome != credentials.WriteApplied {
						t.Fatalf("competing block did not win: %v, %v", outcome, err)
					}
				}
				return writeErr
			}
			s.connections.credentials, err = credentials.NewService(boundary, vault)
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			s.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			var notified []string
			s.SetChangeNotifier(func(owner string) { notified = append(notified, owner) })
			failure := fmt.Errorf("PRIVATE_CANARY: %w", appRuntime.ErrSandboxIdentityMismatch)
			err = s.recoveryFailure(ctx, "owner", stored, "private_home_identity_mismatch", failure)
			if mode == "applied" && err != nil || mode != "applied" && !errors.Is(err, writeErr) {
				t.Errorf("recovery failure result = %v", err)
			}
			if boundary.readBacks != expectedReads {
				t.Errorf("read-backs = %d, want %d", boundary.readBacks, expectedReads)
			}
			if mode == "competing block" {
				current, err := (codexConnectionRepository{credentials: plain}).load(ctx, "owner")
				if err != nil || current.Metadata.Recovery == nil ||
					current.Metadata.Recovery.BlockedReason != "predecessor_stop_unconfirmed" ||
					current.Metadata.Revision != stored.Metadata.Revision+1 || current.Metadata.Phase != stored.Metadata.Phase ||
					current.Metadata.Generation != stored.Metadata.Generation ||
					current.Metadata.ManagerGeneration != stored.Metadata.ManagerGeneration || current.Metadata.OperationID != stored.Metadata.OperationID {
					t.Fatalf("competing block was not preserved: %+v, %v", current.Metadata.Recovery, err)
				}
			}
			if mode == "applied" {
				current, err := (codexConnectionRepository{credentials: plain}).load(ctx, "owner")
				if err != nil || current.Metadata.Recovery == nil || current.Metadata.Recovery.BlockedReason != "private_home_identity_mismatch" {
					t.Fatalf("durable block = %+v, %v", current.Metadata.Recovery, err)
				}
				if err := s.reconcileCodexRecovery(ctx, "owner", current); err != nil {
					t.Fatal(err)
				}
				if len(notified) != 1 || notified[0] != "owner" {
					t.Errorf("workspace notifications = %v, want one confirmed notification", notified)
				}
				entries := healthLogEntries(t, &logs)
				if len(entries) != 1 || entries[0].Reason != "owner_recovery_blocked" || entries[0].Revision != stored.Metadata.Revision+1 {
					t.Errorf("confirmed health transition = %+v", entries)
				}
			} else if len(notified) != 0 || len(healthLogEntries(t, &logs)) != 0 {
				t.Errorf("unconfirmed write announced a health change:\n%s", logs.String())
			}
			var events []string
			decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
			for decoder.More() {
				var entry struct{ Event, Outcome string }
				if err := decoder.Decode(&entry); err != nil {
					t.Fatal(err)
				}
				switch entry.Event {
				case "codex_owner_recovery", codexHealthTransitionEvent:
					events = append(events, entry.Event)
				case "codex_connection_persistence":
					events = append(events, entry.Event+"/"+entry.Outcome)
				}
			}
			want := []string{"codex_owner_recovery", "codex_connection_persistence/error"}
			if mode == "applied" {
				want = append(want, codexHealthTransitionEvent, "codex_connection_persistence/applied")
			}
			if !slices.Equal(events, want) || bytes.Contains(logs.Bytes(), []byte("PRIVATE_CANARY")) {
				t.Errorf("logs = %v, want %v with private data excluded", events, want)
			}
		})
	}
}

type recoveryWriteBoundary struct {
	credentials.Repository
	vault  *cryptoutil.AEAD
	step   codexConnectionStep
	fired  atomic.Bool
	cancel context.CancelFunc
}

func (r *recoveryWriteBoundary) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	applied, err := r.Repository.ReplaceCredentialVersion(ctx, record, previous)
	if !applied || err != nil {
		return applied, err
	}
	raw, err := r.vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
	if err != nil {
		return applied, err
	}
	var m codexConnectionMetadata
	if json.Unmarshal(raw, &m) == nil && m.Phase == connectionRecovering && m.Step == r.step && m.Recovery.Step != recoveryAdopt && r.fired.CompareAndSwap(false, true) {
		r.cancel()
		return false, io.ErrUnexpectedEOF
	}
	return applied, nil
}
func TestRecoveryReplaysEveryProvisioningCheckpointAfterLostWriteAndManagerRestart(t *testing.T) {
	for _, step := range []codexConnectionStep{stepResolveSpec, stepEnsureContainer, stepEnsureTools, stepObserveTools, stepRecordTools, stepCleanupTools, stepEnsureStart, stepVerifyRuntime, stepVerifyAndAccept} {
		t.Run(string(step), func(t *testing.T) {
			s, _, old := newRecoveryFixture(t, "")
			legacyInstaller := slices.Contains([]codexConnectionStep{stepEnsureTools, stepObserveTools, stepRecordTools, stepCleanupTools}, step)
			if legacyInstaller {
				// An earlier Manager can have frozen an image-bound candidate.
				// New candidates use mounted units and skip these steps.
				for range 2 {
					if err := s.reconcileCodexConnection(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				previous, err := s.connections.load(t.Context(), "owner")
				if err != nil || previous.Metadata.Step != stepResolveSpec {
					t.Fatalf("prepare the legacy recovery candidate: %+v, %v", previous.Metadata, err)
				}
				next := previous.Metadata
				base, ref := fixtureLegacyCodexBinding()
				next.Image, next.LocalImage = base.ImageID, base
				next.ToolImage, next.ToolLocalImage, next.ToolArtifact = ref.LocalImage.ImageID, ref.LocalImage, &ref
				next.SpecFingerprint, next.Step = strings.Repeat("e", 64), stepEnsureContainer
				next.AgentEnvironment = []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + next.Generation}
				if _, outcome, err := s.connections.replace(t.Context(), "owner", previous, next); outcome != credentials.WriteApplied || err != nil {
					t.Fatalf("freeze the legacy recovery binding: %v, %v", outcome, err)
				}
			}
			stored, err := s.connections.load(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			attempt, cancel := context.WithCancel(t.Context())
			defer cancel()
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			boundary := &recoveryWriteBoundary{Repository: &credentialRepository{records: map[string]credentials.Record{"codex:connection": stored.Record}}, vault: vault, step: step, cancel: cancel}
			protected, err := credentials.NewService(boundary, vault)
			if err != nil {
				t.Fatal(err)
			}
			s.credentials = protected
			s.connections.credentials = protected
			for range 8 {
				_ = s.reconcileCodexConnection(attempt)
				if boundary.fired.Load() {
					break
				}
			}
			if !boundary.fired.Load() {
				t.Fatal("checkpoint was not exercised")
			}
			s.managerGeneration = 2
			got := advanceRecovery(t, s)
			if got.Generation != old.Generation || got.Acceptance != codexAcceptanceAccepted || got.Health.Status.State != "connected" {
				t.Fatalf("restart lost authorization: %+v", got)
			}
		})
	}
}
func TestStaleIncompatibilityCannotUndoExplicitDisconnect(t *testing.T) {
	s, _, _ := newRecoveryFixture(t, "")
	stale, _ := s.connections.load(t.Context(), "owner")
	closing := closingCodexMetadata(stale.Metadata, "user_disconnect")
	if _, _, err := s.connections.replace(t.Context(), "owner", stale, closing); err != nil {
		t.Fatal(err)
	}
	reason := appRuntime.RuntimeIncompatibility{ReasonCode: "runtime_contract_missing"}
	if err := s.recoverIncompatibleCodexOwner(t.Context(), "owner", stale, reason); !errors.Is(err, errCodexLifecycleChanged) {
		t.Fatal("stale recovery won over Disconnect", err)
	}
	current, _ := s.connections.load(t.Context(), "owner")
	if current.Metadata.Phase != connectionClosing {
		t.Fatal("Disconnect was undone")
	}
}

func TestConcurrentDisconnectWinsAtReplacementStartBoundary(t *testing.T) {
	s, r, _ := newRecoveryFixture(t, "")
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.startBoundary = func() {
		once.Do(func() { close(reached) })
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}
	s.StartCoordinator()
	select {
	case <-reached:
	case <-time.After(8 * time.Second):
		t.Fatal("candidate did not reach start boundary")
	}
	done := make(chan error, 1)
	go func() { done <- s.Disconnect(t.Context(), "owner", "codex") }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		stored, err := s.connections.load(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		if stored.Metadata.Phase == connectionClosing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Disconnect did not commit")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Disconnect did not finish")
	}
	if _, err := s.connections.load(t.Context(), "owner"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatal("late replacement reactivated disconnected connection", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.containers) != 0 || !r.disposed {
		t.Fatal("Disconnect left a writer or private data")
	}
}

func TestIncompatibleOwnerWithIncompleteFrozenIdentityReportsBlockedWithoutMutation(t *testing.T) {
	s, r, _ := newRecoveryFixture(t, "")
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	stored, _ := s.connections.load(t.Context(), "owner")
	next := stored.Metadata
	next.SpecFingerprint = ""
	next.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "connected"}}
	if _, _, err := s.connections.replace(t.Context(), "owner", stored, next); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	status, err := s.Status(t.Context(), "owner")
	if err != nil || status.Codex.State != "unavailable" || status.Codex.Reason != "owner_recovery_blocked" || status.Codex.RecoveryReason != "owner_identity_unconfirmed" {
		t.Fatalf("status=%+v %v", status, err)
	}
	events := healthLogEntries(t, &logs)
	if len(events) != 1 || events[0].Level != "WARN" || events[0].Reason != "owner_recovery_blocked" || events[0].Class != "owner_identity_mismatch" {
		t.Fatalf("blocked owner health transitions = %+v", events)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.disposed || !r.containers["old-owner"].Running {
		t.Fatal("incomplete ownership authorized replacement")
	}
}

func TestRecoveredCodexOwnerClosesPreviouslyConfirmedOutage(t *testing.T) {
	s, _, _ := newRecoveryFixture(t, "")
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	stored, err := s.connections.load(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	next := stored.Metadata
	next.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "unavailable", Reason: "owner_unavailable"}}
	// The outage was confirmed before this manager started. The durable
	// unavailable state can seed the diagnostic as recovery starts.
	if _, outcome, err := s.connections.replace(t.Context(), "owner", stored, next); err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("seed outage: outcome=%v err=%v", outcome, err)
	}
	active := advanceRecovery(t, s)
	events := healthLogEntries(t, &logs)
	if len(events) != 1 || events[0].Level != "INFO" || events[0].State != "connected" || events[0].Generation != active.Generation || events[0].PreviousReason != "owner_unavailable" {
		t.Fatalf("activated owner health transitions = %+v", events)
	}
}

func TestSecondRecoveryStopsCurrentWriterInsteadOfStorageAdoptionAncestor(t *testing.T) {
	s, r, _ := newRecoveryFixture(t, "")
	first := advanceRecovery(t, s)
	if first.PrivateHome.AdoptedFrom.ContainerID != "old-owner" {
		t.Fatal("fixture did not retain original storage adoption proof")
	}
	r.mu.Lock()
	current := r.containers[first.ContainerID]
	current.RuntimeContract = "second-incompatibility"
	r.containers[first.ContainerID] = current
	r.stopped = false
	r.mu.Unlock()
	second := advanceRecovery(t, s)
	r.mu.Lock()
	defer r.mu.Unlock()
	if second.ContainerID == first.ContainerID || second.PrivateHome.Volume != first.PrivateHome.Volume || second.Generation != first.Generation {
		t.Fatal("second recovery changed logical connection or storage")
	}
	if _, ok := r.containers[first.ContainerID]; ok {
		t.Fatal("current predecessor was not retired")
	}
	writers := 0
	for _, v := range r.containers {
		if v.Running {
			writers++
		}
	}
	if writers != 1 {
		t.Fatal("storage adoption ancestry authorized duplicate writers", writers)
	}
}

func TestRecoveryPreservesImplicitAcceptanceOfLegacyActiveRecords(t *testing.T) {
	for _, schema := range []int{0, 1} {
		t.Run(fmt.Sprint(schema), func(t *testing.T) {
			s, r, _ := newRecoveryFixture(t, "")
			stored, _ := s.connections.load(t.Context(), "owner")
			next := stored.Metadata
			next.SchemaVersion = schema
			next.Acceptance = ""
			if schema == 0 {
				next.Phase = ""
				next.Step = ""
			}
			if _, _, err := s.connections.replace(t.Context(), "owner", stored, next); err != nil {
				t.Fatal(err)
			}
			if err := s.reconcileCodexConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			pending, _ := s.connections.load(t.Context(), "owner")
			if pending.Metadata.Phase != connectionRecovering || pending.Metadata.Acceptance != codexAcceptanceAccepted {
				t.Fatalf("legacy accepted connection was demoted: %+v", pending.Metadata)
			}
			r.onRunStream = func() { t.Error("legacy accepted recovery started device login") }
			got := advanceRecovery(t, s)
			if got.Health.Status.State != "connected" {
				t.Fatalf("legacy recovery=%+v", got)
			}
		})
	}
}
