package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestRestoreCodexKeepsOnlyTheVerifiedLiveHome(t *testing.T) {
	home := appRuntime.CodexOwnerHome{
		EngineID: "engine", Volume: "private-home", InstallationID: "installation", Generation: "generation",
		CreatedAt: "before-backup",
		AdoptedFrom: appRuntime.Sandbox{ContainerID: "adopted-owner", SpecFingerprint: "adopted-spec",
			Role: appRuntime.RoleLogin, OperationID: "adopted-operation", SessionID: "adopted-session", ImageID: "adopted-image"},
	}
	saved := storedCodexConnection{
		Record: credentials.Record{OwnerID: "owner"},
		Metadata: codexConnectionMetadata{
			Phase: connectionActive, Acceptance: codexAcceptanceAccepted, Generation: home.Generation,
			ContainerID: "container", SessionID: "session", PrivateHome: &home,
		},
	}
	for _, tc := range []struct {
		name       string
		modify     func(*storedCodexConnection)
		noLive     bool
		verifyErr  error
		wantKeep   bool
		wantVerify bool
	}{
		{name: "refresh uses existing files", wantKeep: true, wantVerify: true},
		{name: "later Disconnect", modify: func(c *storedCodexConnection) { c.Metadata.Closing = true }},
		{name: "later Disconnect followed by Login", modify: func(c *storedCodexConnection) { c.Metadata.Generation = "new" }},
		{name: "unknown live authority", noLive: true},
		{name: "missing HOME", verifyErr: appRuntime.ErrCodexOwnerHomeMissing, wantVerify: true},
		{name: "known revoked refresh", modify: func(c *storedCodexConnection) {
			c.Metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "reconnect_required"}}
		}},
		{name: "unavailable Engine", verifyErr: errors.New("inspect unavailable"), wantVerify: true},
		{name: "recreated volume under the old name", modify: func(c *storedCodexConnection) { c.Metadata.PrivateHome.CreatedAt = "after-backup" }},
		{name: "changed anonymous predecessor", modify: func(c *storedCodexConnection) { c.Metadata.PrivateHome.AdoptedFrom.ContainerID = "another" }},
		{name: "foreign owner", modify: func(c *storedCodexConnection) { c.Record.OwnerID = "foreign" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := saved
			liveHome := home
			live.Metadata.PrivateHome = &liveHome
			if tc.modify != nil {
				tc.modify(&live)
			}
			current := &live
			if tc.noLive {
				current = nil
			}
			called := false
			keep := keepCodexHomeOnRestore(t.Context(), saved, current, func(ctx context.Context, expected appRuntime.CodexOwnerHome) error {
				called = true
				if !sameRestoreHome(home, expected) {
					t.Fatal("readback selected the wrong HOME")
				}
				return tc.verifyErr
			})
			if keep != tc.wantKeep || called != tc.wantVerify {
				t.Fatalf("keep=%t, verify=%t", keep, called)
			}
		})
	}
}

func TestRestoreClaudeDoesNotRepublishSupersededCredentials(t *testing.T) {
	settings := appRuntime.DefaultClaudeContextSettings()
	saved := claudeConnection{Token: "fixture-saved", TokenRevision: 5, Revision: 6, PublishedRevision: 6,
		ContextSettings: &settings, Check: &claudeCheck{}}
	current := saved
	tombstone := claudeConnection{Revision: 8, TokenRevision: 8}
	reconnected := claudeConnection{Token: saved.Token, Revision: 9, TokenRevision: 9}
	refreshed := claudeConnection{Token: "fixture-new", Revision: 7, TokenRevision: 7}
	mismatch := saved
	mismatch.Token = refreshed.Token
	rejected := saved
	rejected.RejectedRevision = saved.Revision
	for _, tc := range []struct {
		name      string
		live      *claudeConnection
		projected int64
		revision  int64
		keep      bool
		wantErr   bool
	}{
		{name: "exact current credential", live: &current, projected: 6, revision: 6, keep: true},
		{name: "lost derived projection", live: &current, projected: 0, revision: 6, keep: true},
		{name: "Disconnect after backup", live: &tombstone, projected: 8, revision: 9},
		{name: "Disconnect and same token Login", live: &reconnected, projected: 9, revision: 10},
		{name: "new token", live: &refreshed, projected: 7, revision: 8},
		{name: "unverified live record", projected: 12, revision: 13},
		{name: "unknown projection revision", live: &current, projected: -1, wantErr: true},
		{name: "newer projection", live: &current, projected: 12, revision: 13},
		{name: "token conflict at equal revision", live: &mismatch, projected: 6, revision: 7},
		{name: "provider rejected saved token", live: &rejected, projected: 6, revision: 7},
		{name: "projection cannot advance", projected: appRuntime.ClaudeMaxProjectionRevision, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, err := planClaudeAuthRestore(saved, tc.live, tc.projected)
			if tc.wantErr {
				if err == nil {
					t.Fatal("accepted unverifiable projection")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if next.Revision != tc.revision || (next.Token == saved.Token) != tc.keep ||
				next.PublishedRevision != 0 || next.Check != nil || next.contextSettings() != settings {
				t.Fatalf("unexpected restore decision: revision=%d, keep=%t, published=%d, check=%t",
					next.Revision, next.Token == saved.Token, next.PublishedRevision, next.Check != nil)
			}
			if !tc.keep && (next.Token != "" || next.TokenRevision != next.Revision) {
				t.Fatal("restore did not produce a new disconnected tombstone")
			}
		})
	}
}

type restoreCredentialRuntime struct {
	MaintenanceRuntime
	revision int64
	token    string
}

func (r *restoreCredentialRuntime) ReadClaudeProjectionRevision(context.Context, string, string) (int64, error) {
	return r.revision, nil
}

func (r *restoreCredentialRuntime) PublishRestoredClaudeAuth(_ context.Context, _, _ string, revision int64, token []byte, _ appRuntime.ClaudeContextSettings) error {
	if revision < r.revision || revision == r.revision && string(token) != r.token {
		return errors.New("projection did not agree")
	}
	r.revision, r.token = revision, string(token)
	return nil
}

func TestRestoredClaudeDisconnectReconcilesBothAuthorities(t *testing.T) {
	ctx := t.Context()
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := credentials.NewService(&credentialRepository{records: map[string]credentials.Record{}}, vault)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(claudeConnection{Revision: 2, Token: "fixture-old", TokenRevision: 2, PublishedRevision: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := svc.Create(ctx, "owner", "claude", "default", saved); err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("seed restored credential: %v %v", outcome, err)
	}
	projection := &restoreCredentialRuntime{revision: 8, token: "fixture-newer"}
	observation := MaintenanceAuthObservation{ClaudeVersion: "different-before-switch-version", ClaudeRevision: 9}
	for range 2 {
		if err := reconcileRestoredClaude(ctx, svc, projection, "owner", "image", observation); err != nil {
			t.Fatal(err)
		}
		got, _, err := loadMaintenanceClaude(ctx, svc, "owner")
		if err != nil || got.Revision != 10 || got.PublishedRevision != 10 || got.Token != "" ||
			projection.revision != got.Revision || projection.token != "" {
			t.Fatalf("restored record and projection did not stay disconnected at the same revision: %v", err)
		}
	}
}

func TestRestoreClaudeKeepsTheSameTokenAfterReconcileRetry(t *testing.T) {
	ctx := t.Context()
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := credentials.NewService(&credentialRepository{records: map[string]credentials.Record{}}, vault)
	if err != nil {
		t.Fatal(err)
	}
	const token = "fixture-kept"
	data, err := json.Marshal(claudeConnection{Revision: 4, Token: token, TokenRevision: 3})
	if err != nil {
		t.Fatal(err)
	}
	before, outcome, err := svc.Create(ctx, "owner", "claude", "default", data)
	if err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("seed restored credential: %v %v", outcome, err)
	}
	projection := &restoreCredentialRuntime{revision: 4, token: token}
	observed, err := ObserveMaintenanceAuth(ctx, svc, projection, "owner", true)
	if err != nil || observed.ClaudeRevision != 4 || observed.ClaudeVersion == "" {
		t.Fatalf("observe live authority: %+v %v", observed, err)
	}
	for range 2 {
		if err := reconcileRestoredClaude(ctx, svc, projection, "owner", "image", observed); err != nil {
			t.Fatal(err)
		}
		got, after, err := loadMaintenanceClaude(ctx, svc, "owner")
		if err != nil || got.Revision != 4 || got.PublishedRevision != 4 || got.Token != token ||
			string(after.Ciphertext) == string(before.Ciphertext) || projection.revision != 4 || projection.token != token {
			t.Fatalf("interrupted reconcile did not preserve the published authority: %v", err)
		}
	}
}

type restoreCodexRuntime struct {
	MaintenanceRuntime
	owner                               appRuntime.Sandbox
	home                                appRuntime.CodexOwnerHome
	cleared, stopped, deleted, disposed int
}

func (r *restoreCodexRuntime) Inspect(_ context.Context, id string) (appRuntime.Sandbox, error) {
	if id != r.owner.ContainerID {
		return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
	}
	return r.owner, nil
}

func (r *restoreCodexRuntime) ClearCodexAuthProjection(context.Context, string, string) error {
	r.cleared++
	return nil
}

func (r *restoreCodexRuntime) StopCodexOwner(_ context.Context, owner appRuntime.Sandbox) error {
	if owner.ContainerID != r.owner.ContainerID || !sameAdoptedHomeSource(owner, r.owner) {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	r.stopped++
	r.owner.Running = false
	return nil
}

func (r *restoreCodexRuntime) Delete(_ context.Context, owner appRuntime.Sandbox) error {
	if owner.ContainerID != r.owner.ContainerID || r.owner.Running {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	r.deleted++
	return nil
}

func (r *restoreCodexRuntime) DisposeCodexOwnerHome(_ context.Context, home appRuntime.CodexOwnerHome) error {
	if r.deleted == 0 || !sameRestoreHome(home, r.home) {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	r.disposed++
	return nil
}

func TestRestoreCodexFencesAndRetiresNonActiveOwner(t *testing.T) {
	ctx := t.Context()
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := credentials.NewService(&credentialRepository{records: map[string]credentials.Record{}}, vault)
	if err != nil {
		t.Fatal(err)
	}
	home := appRuntime.CodexOwnerHome{Generation: "live", EngineID: "engine", InstallationID: "install", CreatedAt: "created", Volume: "owner-home"}
	metadata := codexConnectionMetadata{Phase: connectionAuthorizing, Generation: "live",
		ContainerID: "owner-id", SessionID: "session", OperationID: "operation", SpecFingerprint: "spec", Image: "image", PrivateHome: &home}
	runtime := &restoreCodexRuntime{owner: codexOwnerIdentity(metadata), home: home}
	runtime.owner.Running = true
	data, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := svc.Create(ctx, "owner", "codex", "connection", data); err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("seed the Codex connection: %v %v", outcome, err)
	}
	if _, err := ObserveMaintenanceAuth(ctx, svc, runtime, "owner", false); err == nil {
		t.Fatal("backup accepted an owner undergoing authorization")
	}
	observed, err := ObserveMaintenanceAuth(ctx, svc, runtime, "owner", true)
	if err != nil || observed.Codex == nil || observed.Codex.Keep || !observed.Codex.Writer.Running {
		t.Fatalf("restore should fence the exact writer without granting authority: %+v %v", observed.Codex, err)
	}
	id, err := reconcileRestoredCodex(ctx, svc, runtime, "owner", "image", observed.Codex)
	if err != nil || id != "" {
		t.Fatalf("restore should require normal Login: %s %v", id, err)
	}
	if runtime.cleared != 1 || runtime.stopped != 1 || runtime.deleted != 1 || runtime.disposed != 1 {
		t.Fatal("restore left the previous OAuth writer, HOME or projection available")
	}
	if _, err := (codexConnectionRepository{credentials: svc}).load(ctx, "owner"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("stale Codex credential survived: %v", err)
	}
}
