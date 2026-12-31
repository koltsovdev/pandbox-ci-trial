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
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type claudeWorkspaceFixture struct {
	mu               sync.Mutex
	records          map[string]session.Record
	profile          environment.Profile
	created, deleted int
	createErr        error
	lookupErr        error
	lastCreate       session.CreateRequest
}

func (f *claudeWorkspaceFixture) EnvironmentProfileForAdmission(context.Context, string, string) (environment.Profile, error) {
	return f.profile, nil
}
func (f *claudeWorkspaceFixture) SessionByIdempotencyKey(_ context.Context, key string) (session.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return session.Record{}, f.lookupErr
	}
	r, ok := f.records[key]
	if !ok {
		return r, session.ErrNotFound
	}
	return r, nil
}
func (f *claudeWorkspaceFixture) Create(_ context.Context, r session.CreateRequest) (session.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return session.Record{}, f.createErr
	}
	if r.AgentSelection != nil || r.InitialTerminal != nil || r.RepositoryID != "" {
		panic("check must use empty ordinary sandbox")
	}
	f.created++
	f.lastCreate = r
	record := session.Record{ID: r.IdempotencyKey, OwnerID: r.OwnerID, TaskDescription: r.TaskDescription, Status: session.StateReady, RuntimeReachable: true, RuntimeIncarnation: "owner-incarnation", Tools: []session.Tool{{Name: "claude"}}}
	f.records[r.IdempotencyKey] = record
	return record, nil
}

func TestClaudeCheckUsesAdmittedToolComposition(t *testing.T) {
	for _, withLegacy := range []bool{false, true} {
		name := "unit only"
		if withLegacy {
			name = "different legacy release retained"
		}
		t.Run(name, func(t *testing.T) {
			service, _, workspaces := newClaudeCheckFixture(t)
			profile := &workspaces.profile
			base := profile.Ready.LocalImage
			base.ImageID = "sha256:" + strings.Repeat("b", 64)
			verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "fixture"}
			unit := artifact.ToolUnit{QueueKey: strings.Repeat("c", 64), InstallKey: strings.Repeat("d", 64), EngineID: base.EngineID,
				AttemptID: "claude-attempt", Volume: "pandbox-fixture-claude", ManifestSHA256: strings.Repeat("e", 64),
				Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"claude"}}}
			unit.Verification = verification.Key(unit.InstallKey)
			release := &environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform,
				Tools: []environment.Tool{{ID: "claude"}}, Composition: &environment.ToolComposition{
					Definition: profile.Definition.PublicationDefinition(), Verification: verification, Keys: []string{unit.QueueKey}, Units: []artifact.ToolUnit{unit}}}
			var err error
			release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
			if err != nil {
				t.Fatal(err)
			}
			profile.UnitReady = release
			if !withLegacy {
				profile.Ready, profile.Desired = nil, nil
			}
			if err := service.CheckClaudeConnection(t.Context(), "owner"); err != nil {
				t.Fatal(err)
			}
			if status := awaitClaudeCheck(t, service); status.State != "verified" {
				t.Fatalf("Claude check did not complete: %+v", status)
			}
			workspaces.mu.Lock()
			defer workspaces.mu.Unlock()
			if req := workspaces.lastCreate; workspaces.created != 1 || req.ProfileID != profile.ID ||
				req.ProfileRevision != profile.Revision || req.ReleaseID != release.ReleaseID() {
				t.Fatalf("Claude check submitted the wrong release: %+v", req)
			}
		})
	}
}
func (f *claudeWorkspaceFixture) Get(ctx context.Context, _ string, id string) (session.Record, error) {
	return f.SessionByIdempotencyKey(ctx, id)
}
func (f *claudeWorkspaceFixture) Delete(_ context.Context, owner, id string, force bool) (session.CloseReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !force || f.records[id].OwnerID != owner {
		panic("invalid cleanup")
	}
	f.deleted++
	delete(f.records, id)
	return session.CloseReport{}, session.ErrOperationPending
}
func newClaudeCheckFixture(t *testing.T) (*Service, *claudePublisherFixture, *claudeWorkspaceFixture) {
	t.Helper()
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	store, _ := credentials.NewService(&credentialRepository{records: map[string]credentials.Record{}}, vault)
	runtime := &claudePublisherFixture{fakeRuntime: &fakeRuntime{onClaudeCheck: func() string { return `{"outcome":"success"}` }}}
	service, err := NewService(context.Background(), store, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	image := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/arm64"}
	ready := &environment.Resolution{LocalImage: image, WorkspaceImage: image.ImageID, Platform: image.Platform, BuildContract: environment.LegacyWorkspaceBuildContract}
	ready.WorkspaceBuildKey, ready.EnvironmentFingerprint, _ = ready.Identity()
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Status: "ready", Ready: ready, Desired: ready}
	profile.PublishedDefinition = profile.Definition.PublicationDefinition()
	workspaces := &claudeWorkspaceFixture{records: map[string]session.Record{}, profile: profile}
	service.ConfigureClaude("base", nil)
	service.ConfigureClaudeChecks(workspaces, workspaces)
	if err := service.ConnectClaude(context.Background(), "owner", "subscription-secret"); err != nil {
		t.Fatal(err)
	}
	if err := service.reconcileClaude(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	return service, runtime, workspaces
}
func awaitClaudeCheck(t *testing.T, s *Service) ClaudeConnectionStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, _, err := s.loadClaude(context.Background(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		if c.Check == nil {
			status, err := s.claudeStatus(context.Background(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			return status
		}
		time.Sleep(5 * time.Millisecond)
	}
	c, _, _ := s.loadClaude(context.Background(), "owner")
	t.Fatalf("check did not finish: %+v", c.Check)
	return ClaudeConnectionStatus{}
}
func TestClaudeManualCheckOutcomesAndCleanup(t *testing.T) {
	for _, test := range []struct{ outcome, state, reason string }{{"success", "verified", "provider_accepted"}, {"authentication_failed", "reconnect_required", "provider_authentication_failed"}, {"rate_limited", "check_failed", "rate_limited"}, {"network_error", "check_failed", "network_error"}, {"check_timeout", "check_failed", "check_timeout"}, {"garbage", "check_failed", "invalid_check_response"}} {
		t.Run(test.outcome, func(t *testing.T) {
			s, r, w := newClaudeCheckFixture(t)
			r.onClaudeCheck = func() string { return `{"outcome":"` + test.outcome + `"}` }
			if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
				t.Fatal(err)
			}
			status := awaitClaudeCheck(t, s)
			if status.State != test.state || status.Reason != test.reason || status.CheckedAt == nil {
				t.Fatalf("unexpected status %+v", status)
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.created != 1 || w.deleted != 1 {
				t.Fatalf("lifecycle %d/%d", w.created, w.deleted)
			}
		})
	}
}
func TestClaudeManualCheckJoinsAndFencesRotation(t *testing.T) {
	s, r, w := newClaudeCheckFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	r.onClaudeCheck = func() string {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return `{"outcome":"success"}`
	}
	if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no request")
	}
	for range 5 {
		if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConnectClaude(context.Background(), "owner", "replacement"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileClaude(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	close(release)
	status := awaitClaudeCheck(t, s)
	if status.Revision != 2 || status.State != "saved" || status.CheckedAt != nil {
		t.Fatalf("stale result applied: %+v", status)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.created != 1 || w.deleted != 1 || calls.Load() != 1 {
		t.Fatal("duplicate check")
	}
}
func TestClaudeRejectedRevisionCanCheckButSuccessDoesNotEraseRejection(t *testing.T) {
	s, _, _ := newClaudeCheckFixture(t)
	c, r, _ := s.loadClaude(context.Background(), "owner")
	c.RejectedRevision = c.Revision
	c.Health = ClaudeConnectionStatus{State: "reconnect_required", Reason: "provider_authentication_failed"}
	if err := s.saveClaude(context.Background(), "owner", r, c); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckClaudeLaunch(context.Background(), "owner"); err == nil {
		t.Fatal("ordinary launch must be gated")
	}
	if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	if status := awaitClaudeCheck(t, s); status.State != "reconnect_required" {
		t.Fatalf("lost rejection %+v", status)
	}
}
func TestClaudeManualCheckDoesNotWaitForDefault(t *testing.T) {
	s, _, w := newClaudeCheckFixture(t)
	w.profile.Ready = nil
	if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	status := awaitClaudeCheck(t, s)
	if status.Reason != "default_preparing" || status.State != "check_failed" {
		t.Fatalf("unexpected %+v", status)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.created != 0 {
		t.Fatal("created before prepared")
	}
}
func TestClaudeCheckRestartRecoversSessionWithLostCreateResponse(t *testing.T) {
	s, _, w := newClaudeCheckFixture(t)
	ctx := context.Background()
	c, r, _ := s.loadClaude(ctx, "owner")
	c.Check = &claudeCheck{ID: "durable-check", Revision: 1, Phase: "prepare", StartedAt: time.Now()}
	if err := s.saveClaude(ctx, "owner", r, c); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Create(ctx, session.CreateRequest{OwnerID: "owner", IdempotencyKey: c.Check.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverClaudeCheck(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	status := awaitClaudeCheck(t, s)
	if status.Reason != "check_interrupted" {
		t.Fatalf("unexpected %+v", status)
	}
	if err := s.recoverClaudeCheck(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.deleted != 1 {
		t.Fatal("not cleaned exactly once")
	}
}
func TestClaudeSavedWithoutSandboxAndPublicationRetry(t *testing.T) {
	s, r, _ := newClaudeCheckFixture(t)
	ctx := context.Background()
	for range 2 {
		if err := s.reconcileClaude(ctx, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	status, _ := s.claudeStatus(ctx, "owner")
	if status.State != "saved" || !status.Published || status.CheckedAt != nil {
		t.Fatalf("unexpected status %+v", status)
	}
	r.fail = true
	if err := s.ConnectClaude(ctx, "owner", "new-token"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileClaude(ctx, "owner"); err == nil {
		t.Fatal("expected publication failure")
	}
	status, _ = s.claudeStatus(ctx, "owner")
	if status.State != "publication_failed" || status.Published {
		t.Fatal(status)
	}
	r.fail = false
	if err := s.reconcileClaude(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	status, _ = s.claudeStatus(ctx, "owner")
	if status.State != "saved" || !status.Published {
		t.Fatal(status)
	}
}
func TestClaudeSandboxCreationFailureDoesNotRejectToken(t *testing.T) {
	s, _, w := newClaudeCheckFixture(t)
	w.createErr = errors.New("no capacity")
	if err := s.CheckClaudeConnection(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	if status := awaitClaudeCheck(t, s); status.State != "check_failed" || status.Reason != "sandbox_creation_failed" {
		t.Fatal(status)
	}
}

var _ appRuntime.SandboxRuntime = (*claudePublisherFixture)(nil)

func TestClaudeCheckCleanupSkipsCreationReservation(t *testing.T) {
	s, _, w := newClaudeCheckFixture(t)
	ctx := t.Context()
	c, r, err := s.loadClaude(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	c.Check = &claudeCheck{ID: "reserved", Revision: 1, Phase: "prepare", StartedAt: time.Now()}
	if err := s.saveClaude(ctx, "owner", r, c); err != nil {
		t.Fatal(err)
	}
	w.lookupErr = &session.CreationReservation{OwnerID: "owner", RequestFingerprint: strings.Repeat("a", 64)}
	if err := s.recoverClaudeCheck(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	saved, _, err := s.loadClaude(ctx, "owner")
	if err != nil || saved.Check != nil || w.deleted != 0 || w.created != 0 {
		t.Fatalf("cleanup touched a reserved key: %v", err)
	}
}

// During the cleanup of a check a new one only joins it. A device is told so;
// the browser's answer has no check then, as before.
func TestClaudeCheckCleanupIsNamedForDevicesOnly(t *testing.T) {
	s, _, _ := newClaudeCheckFixture(t)
	set := func(check *claudeCheck) ClaudeConnectionStatus {
		t.Helper()
		c, record, err := s.loadClaude(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		c.Check = check
		if err := s.saveClaude(t.Context(), "owner", record, c); err != nil {
			t.Fatal(err)
		}
		status, err := s.claudeStatus(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	for _, phase := range []string{"prepare", "request", "cleanup"} {
		status := set(&claudeCheck{ID: "check", Revision: 1, Phase: phase})
		browser := phase != "cleanup"
		if status.CheckPhase != phase || status.CheckRunning != browser || (status.CheckStage == phase) != browser {
			t.Fatalf("%s = %+v", phase, status)
		}
		if raw, _ := json.Marshal(status); strings.Contains(string(raw), "cleanup") {
			t.Fatalf("the browser's answer changed: %s", raw)
		}
	}
	if status := set(nil); status.CheckPhase != "" || status.CheckRunning {
		t.Fatalf("no check = %+v", status)
	}
}

func TestSignInRunning(t *testing.T) {
	for phase, want := range map[codexConnectionPhase]bool{
		connectionProvisioning: true, connectionAuthorizing: true, connectionVerifying: true,
		connectionActive: false, connectionRecovering: false, connectionClosed: false, connectionFailed: false,
		// An old record without the phase it closes from.
		connectionClosing: false,
	} {
		s, _, _ := newClaudeCheckFixture(t)
		if running, err := s.SignInRunning(t.Context(), "owner"); running || err != nil {
			t.Fatalf("no sign-in = %t, %v", running, err)
		}
		if _, _, err := s.connections.create(t.Context(), "owner", codexConnectionMetadata{SchemaVersion: codexConnectionSchemaVersion, Revision: 1,
			Phase: phase, Generation: "sign-in", SessionID: "codex-owner"}); err != nil {
			t.Fatal(err)
		}
		if running, err := s.SignInRunning(t.Context(), "owner"); running != want || err != nil {
			t.Fatalf("%s = %t, %v", phase, running, err)
		}
		// A failed one without a container leaves no record at all.
		if phase == connectionClosed || phase == connectionClosing || phase == connectionFailed {
			continue
		}
		// The disconnect saves its intent and waits for a coordinator that does
		// not run here. Only a sign-in stays one while it is cleaned up.
		s.disconnectTimeout = 10 * time.Millisecond
		err := s.Disconnect(t.Context(), "owner", "codex")
		stored, loadErr := s.connections.load(t.Context(), "owner")
		if loadErr != nil || stored.Metadata.Phase != connectionClosing || stored.Metadata.CloseFromPhase != phase {
			t.Fatalf("disconnect from %s = %+v, %v, %v", phase, stored.Metadata, err, loadErr)
		}
		if running, err := s.SignInRunning(t.Context(), "owner"); running != want || err != nil {
			t.Fatalf("closing from %s = %t, %v", phase, running, err)
		}
		if flow, err := s.CurrentLoginFlow("owner"); err != nil || flow.Status != "canceling" {
			t.Fatalf("the browser's flow changed: %+v, %v", flow, err)
		}
	}
	// A sign-in in memory: every state the browser offers to continue.
	s, _, _ := newClaudeCheckFixture(t)
	for status, want := range map[string]bool{"starting": true, "waiting": true, "canceling": true, "cleanup_pending": true, "connected": false, "canceled": false, "failed": false} {
		s.mu.Lock()
		s.flows["flow"] = &flowState{ownerID: "owner", flow: LoginFlow{ID: "flow", Status: status}}
		s.mu.Unlock()
		if running, err := s.SignInRunning(t.Context(), "owner"); running != want || err != nil {
			t.Fatalf("%s = %t, %v", status, running, err)
		}
	}
	s.mu.Lock()
	delete(s.flows, "flow")
	s.mu.Unlock()
}
