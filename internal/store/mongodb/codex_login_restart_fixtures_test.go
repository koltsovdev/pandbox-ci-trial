//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/integrations"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type codexRestartCatalog struct {
	requested chan struct{}
	once      sync.Once
}

func (c *codexRestartCatalog) ReadyMountedCodex(ctx context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	c.once.Do(func() { close(c.requested) })
	<-ctx.Done()
	return artifact.LocalImage{}, nil, ctx.Err()
}

type codexRestartRuntime struct {
	appRuntime.SandboxRuntime
	appRuntime.RoleProvisioningRuntime
	appRuntime.RoleProvisioningSpecFreezer
	appRuntime.CodexOwnerStorageRuntime
	owner                                                     appRuntime.Sandbox
	generation                                                string
	allowRemove, removed, disposed, terminated, openRequested atomic.Bool
	removeAttempted                                           chan struct{}
	removeOnce                                                sync.Once
}

func (*codexRestartRuntime) SessionVersion(context.Context, string) (int64, error) { return 1, nil }
func (*codexRestartRuntime) ValidateToken(context.Context, string) error           { return nil }

func (r *codexRestartRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	if r.owner.ContainerID == "" || r.removed.Load() {
		return nil, nil
	}
	return []appRuntime.Sandbox{r.owner}, nil
}

func (r *codexRestartRuntime) Inspect(_ context.Context, id string) (appRuntime.Sandbox, error) {
	if id != r.owner.ContainerID || r.removed.Load() {
		return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
	}
	return r.owner, nil
}

func (r *codexRestartRuntime) Delete(_ context.Context, expected appRuntime.Sandbox) error {
	if expected.ContainerID != r.owner.ContainerID || expected.SessionID != r.owner.SessionID ||
		expected.Role != r.owner.Role || expected.OperationID != r.owner.OperationID ||
		expected.SpecFingerprint != r.owner.SpecFingerprint || expected.ImageID != r.owner.ImageID || !r.terminated.Load() {
		return errors.New("unexpected owner deletion")
	}
	// Model a successful remove reply with a still-visible owner until the
	// test allows absence to be observed.
	if r.allowRemove.Load() {
		r.removed.Store(true)
	}
	r.removeOnce.Do(func() { close(r.removeAttempted) })
	return nil
}

func (r *codexRestartRuntime) DisposeCodexOwnerHome(_ context.Context, home appRuntime.CodexOwnerHome) error {
	if !r.removed.Load() || home.Volume != "login-home" || home.Generation != r.generation {
		return errors.New("home cleanup before removal or for another generation")
	}
	r.disposed.Store(true)
	return nil
}

func (r *codexRestartRuntime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if _, err := r.Inspect(ctx, expected.ContainerID); err != nil {
		return nil, err
	}
	return &codexRestartBridge{runtime: r}, nil
}

type codexRestartBridge struct {
	runtime *codexRestartRuntime
	reply   map[string]any
}

func (*codexRestartBridge) Close() error { return nil }

func (b *codexRestartBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: b.runtime.owner.RuntimeContract,
		Role: appRuntime.RoleLogin, SessionID: b.runtime.owner.SessionID, Incarnation: b.runtime.owner.RuntimeIncarnation,
		CodexAuthOwner: &appRuntime.CodexAuthOwnerContext{Version: 1, Generation: b.runtime.generation,
			PrivateHome: "/home/sandbox/.codex-owner", AuthFile: "/home/sandbox/.codex-owner/auth.json"},
	}
}

func (b *codexRestartBridge) Send(_ context.Context, value any) error {
	request := value.(map[string]any)
	kind := request["type"].(string)
	b.reply = map[string]any{"type": kind + ".result", "request_id": request["request_id"]}
	switch kind {
	case "terminal.terminate":
		if request["terminal_id"] != "codex-login-"+b.runtime.generation || request["generation"] != int64(1) {
			return errors.New("unexpected login terminal identity")
		}
		b.runtime.terminated.Store(true)
		b.reply["terminal"] = map[string]any{
			"id": request["terminal_id"], "generation": 1, "status": "stopping", "runtime_incarnation": b.runtime.owner.RuntimeIncarnation,
			"display_state":      terminal.DisplayLive,
			"process_profile_id": request["process_profile_id"], "process_profile_digest": request["process_profile_digest"], "process_spec_digest": request["process_spec_digest"],
		}
	case "codex.auth.revoke":
		b.reply["revoked"] = true
	case "terminal.open":
		b.runtime.openRequested.Store(true)
		return errors.New("new login terminal was requested")
	default:
		return errors.New("unexpected runtime call: " + kind)
	}
	return nil
}

func (b *codexRestartBridge) Receive(_ context.Context, target any) error {
	reply, err := json.Marshal(b.reply)
	if err != nil {
		return err
	}
	return json.Unmarshal(reply, target)
}

func codexRestartManager(t *testing.T, store *Store, runtime *codexRestartRuntime, generation int64) (*integrations.Service, *credentials.Service, <-chan struct{}) {
	t.Helper()
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	creds, err := credentials.NewService(store, vault)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(t.Output(), nil))
	catalog := &codexRestartCatalog{requested: make(chan struct{})}
	service, err := integrations.NewServiceWithCatalog(t.Context(), t.Context(), creds, runtime, runtime, runtime, catalog, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Shutdown(context.Background()) })
	if err := service.SetManagerGeneration(generation); err != nil {
		t.Fatal(err)
	}
	terminals, err := terminal.NewService(t.Context(), store, &session.Service{}, runtime, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(terminals.Shutdown)
	terminals.SetLoginTargetResolver(service)
	if err := service.SetLoginTerminalService(terminals); err != nil {
		t.Fatal(err)
	}
	return service, creds, catalog.requested
}

func seedRunningCodexLogin(t *testing.T, store *Store, creds *credentials.Service, r *codexRestartRuntime, login integrations.LoginFlow) {
	t.Helper()
	ctx := t.Context()
	raw, err := creds.Get(ctx, codexRestartOwner, "codex", "connection")
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	r.generation = login.ID
	r.owner = appRuntime.Sandbox{
		ContainerID: "login-container", SessionID: metadata["session_id"].(string),
		Role: appRuntime.RoleLogin, OperationID: metadata["operation_id"].(string), SpecFingerprint: strings.Repeat("a", 64), ImageID: "sha256:base",
		RuntimeIncarnation: "login-runtime", RuntimeProtocol: appRuntime.AgentProtocolV1,
		RuntimeContract: appRuntime.ContractDigestForRole(appRuntime.RoleLogin), Running: true,
	}
	id := "codex-login-" + login.ID
	metadata["phase"], metadata["step"] = "awaiting_authorization", "ensure_device_login"
	metadata["container_id"], metadata["container_dispatch"] = r.owner.ContainerID, "started"
	metadata["spec_fingerprint"], metadata["image"], metadata["runtime_incarnation"] = r.owner.SpecFingerprint, r.owner.ImageID, r.owner.RuntimeIncarnation
	metadata["login_transport"], metadata["login_execution_id"], metadata["login_fingerprint"] = "terminal_v1", id, strings.Repeat("b", 64)
	metadata["private_home"] = appRuntime.CodexOwnerHome{Generation: login.ID, Volume: "login-home"}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creds.Put(ctx, codexRestartOwner, "codex", "connection", encoded); err != nil {
		t.Fatal(err)
	}
	if inserted, err := store.InsertTerminal(ctx, terminal.Record{ID: id, OwnerID: codexRestartOwner, SessionID: r.owner.SessionID, OperationID: id,
		RequestFingerprint: metadata["login_fingerprint"].(string), Purpose: terminal.PurposeCodexLogin, TargetGeneration: login.ID,
		Generation: 1, State: terminal.StateRunning, RuntimeIncarnation: r.owner.RuntimeIncarnation, CreatedAt: login.CreatedAt, Columns: 120, Rows: 32,
		Title: "Connect Codex", Argv: appRuntime.CodexAuthArgv("login", "--device-auth"), WorkingDir: "/home/sandbox", Environment: []string{"CODEX_HOME=/home/sandbox/.codex-owner"},
		ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("c", 64), ProcessSpecDigest: strings.Repeat("d", 64),
	}); err != nil || !inserted {
		t.Fatalf("seed login terminal: inserted=%v err=%v", inserted, err)
	}
}
