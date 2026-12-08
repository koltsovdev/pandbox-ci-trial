package integrations

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// restartedOwnerRuntime is a Codex owner whose runtime agent restarted in
// the same container: like the Docker runtime, it refuses an open pinned to
// another incarnation and answers one without the pin.
type restartedOwnerRuntime struct {
	*agentStatusRuntime
	incarnation, session string
	opened               []string // the incarnation each open pinned
	unpinned             error    // what an open without the pin fails with
}

func (r *restartedOwnerRuntime) OpenAgent(_ context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.opened = append(r.opened, expected.RuntimeIncarnation)
	if expected.RuntimeIncarnation != "" && expected.RuntimeIncarnation != r.incarnation {
		return nil, fmt.Errorf("read runtime agent identity: %w", appRuntime.ErrSandboxIdentityMismatch)
	}
	if expected.RuntimeIncarnation == "" && r.unpinned != nil {
		return nil, r.unpinned
	}
	return &restartedOwnerBridge{agentStatusBridge: &agentStatusBridge{runtime: r.agentStatusRuntime}, runtime: r}, nil
}

type restartedOwnerBridge struct {
	*agentStatusBridge
	runtime *restartedOwnerRuntime
}

func (b *restartedOwnerBridge) Identity() appRuntime.AgentIdentity {
	identity := b.agentStatusBridge.Identity()
	identity.Incarnation, identity.SessionID = b.runtime.incarnation, b.runtime.session
	return identity
}

// logOwnerReads makes service write its log into the returned buffer.
func logOwnerReads(service *Service) *bytes.Buffer {
	var buffer bytes.Buffer
	service.logger = slog.New(slog.NewTextHandler(&buffer, nil))
	return &buffer
}

func restartedOwnerFixture(t *testing.T, change func(*codexConnectionMetadata, *restartedOwnerRuntime)) (*Service, *restartedOwnerRuntime) {
	t.Helper()
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	metadata.Acceptance = codexAcceptanceAccepted
	metadata.RuntimeIncarnation = "before-restart"
	runtime := &restartedOwnerRuntime{
		agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire(metadata.Generation, time.Now().Add(time.Minute), time.Now().Add(time.Hour))},
		incarnation:        "after-restart", session: metadata.SessionID,
	}
	if change != nil {
		change(&metadata, runtime)
	}
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	reserveLifecycleRegression(t, service, metadata)
	return service, runtime
}

// Production, 2026-11-07: the owner container restarted in a host overload;
// its runtime agent came back with a new incarnation, and the pin on the old
// one kept the connection unavailable, so no new Codex sandbox could start,
// while the login itself stayed valid. The active connection now continues
// with the restarted owner, and the next read pins its new incarnation.
func TestActiveCodexConnectionAdoptsItsRestartedOwner(t *testing.T) {
	service, runtime := restartedOwnerFixture(t, nil)
	if err := service.SetManagerGeneration(2); err != nil {
		t.Fatal(err)
	}
	logged := logOwnerReads(service)
	for range 2 {
		if err := service.reconcileCodexConnection(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := service.connections.load(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	status := stored.Metadata.Health.Status
	if stored.Metadata.ManagerGeneration != 2 || stored.Metadata.RuntimeIncarnation != "after-restart" || status.State != "connected" || status.InstanceID != "after-restart" {
		t.Fatalf("incarnation=%q status=%+v", stored.Metadata.RuntimeIncarnation, status)
	}
	if want := []string{"before-restart", "", "after-restart"}; !slices.Equal(runtime.opened, want) {
		t.Fatalf("opens pinned %q, want %q", runtime.opened, want)
	}
	for _, field := range []string{"owner_restart_check=restarted", "expected_runtime_incarnation=before-restart", "observed_runtime_incarnation=after-restart", "codex_owner_restart_adopted"} {
		if !strings.Contains(logged.String(), field) {
			t.Fatalf("the log does not say %s:\n%s", field, logged)
		}
	}
}

// What is not the same owner restarted keeps the connection unavailable and
// its stored incarnation: a different session, another generation, an
// incomplete frozen identity, or a connection that is not active.
func TestCodexConnectionAdoptsOnlyItsOwnRestartedOwner(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*codexConnectionMetadata, *restartedOwnerRuntime)
		logged string
	}{
		"other session": {func(_ *codexConnectionMetadata, r *restartedOwnerRuntime) { r.session = "login-other" }, "owner_restart_check=session_mismatch"},
		"other generation": {func(_ *codexConnectionMetadata, r *restartedOwnerRuntime) {
			r.status = codexConnectionStatusWire("other-generation", time.Now().Add(time.Minute), time.Now().Add(time.Hour))
		}, "owner_restart_check=restarted"},
		"incomplete identity": {func(m *codexConnectionMetadata, _ *restartedOwnerRuntime) { m.Image = "" }, "owner_restart_check=not_adoptable"},
	} {
		t.Run(name, func(t *testing.T) {
			service, _ := restartedOwnerFixture(t, c.change)
			logged := logOwnerReads(service)
			if err := service.reconcileCodexConnection(context.Background()); err != nil {
				t.Fatal(err)
			}
			stored, err := service.connections.load(context.Background(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			if stored.Metadata.RuntimeIncarnation != "before-restart" || stored.Metadata.Health == nil || stored.Metadata.Health.Status.State == "connected" {
				t.Fatalf("incarnation=%q health=%+v", stored.Metadata.RuntimeIncarnation, stored.Metadata.Health)
			}
			if !strings.Contains(logged.String(), c.logged) || strings.Contains(logged.String(), "codex_owner_restart_adopted") {
				t.Fatalf("the log does not say %s, or says adopted:\n%s", c.logged, logged)
			}
		})
	}
	t.Run("not active", func(t *testing.T) {
		service, runtime := restartedOwnerFixture(t, nil)
		metadata := lifecycleRegressionMetadata(connectionVerifying, stepVerifyAndAccept)
		metadata.RuntimeIncarnation = "before-restart"
		if status := service.requestCodexOwnerStatus(context.Background(), metadata, true); status.restartedIncarnation != "" || status.State == "connected" {
			t.Fatalf("status=%+v", status)
		}
		if !slices.Equal(runtime.opened, []string{"before-restart"}) {
			t.Fatalf("opens pinned %q", runtime.opened)
		}
	})
}

// When the open without the pin fails, its own error
// is classified like any owner read. A restarted owner whose runtime is
// incompatible goes to the incompatible-owner recovery, a missing container
// is owner_missing, and a transport failure stays owner_unavailable.
func TestRestartedOwnerOpenFailureIsClassified(t *testing.T) {
	incompatible := appRuntime.ContractIncompatibility(appRuntime.AgentIdentity{Role: appRuntime.RoleLogin, Protocol: appRuntime.AgentProtocolV1, Contract: "older-contract"})
	for name, c := range map[string]struct {
		unpinned error
		reason   string
		class    string
	}{
		"incompatible runtime": {incompatible, "owner_runtime_incompatible", "runtime_incompatible"},
		"container missing":    {appRuntime.ErrSandboxContainerMissing, "owner_missing", "owner_missing"},
		"transport failure":    {context.DeadlineExceeded, "owner_unavailable", "deadline_exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			service, runtime := restartedOwnerFixture(t, func(_ *codexConnectionMetadata, r *restartedOwnerRuntime) { r.unpinned = c.unpinned })
			logged := logOwnerReads(service)
			stored, err := service.connections.load(context.Background(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			status := service.requestCodexOwnerStatus(context.Background(), stored.Metadata, false)
			if status.Reason != c.reason || status.restartedIncarnation != "" || (status.runtimeIncompatibility != nil) != (c.unpinned == error(incompatible)) {
				t.Fatalf("status=%+v", status)
			}
			if !slices.Equal(runtime.opened, []string{"before-restart", ""}) {
				t.Fatalf("opens pinned %q", runtime.opened)
			}
			for _, line := range strings.Split(logged.String(), "\n") {
				if strings.Contains(line, "stage=complete ") {
					if !strings.Contains(line, "failure_class="+c.class) {
						t.Fatalf("wrong final failure class: %s", line)
					}
					return
				}
			}
			t.Fatal("final owner read diagnostic missing")
		})
	}
}

func TestReconcileKeepsIncarnationAfterRestartedOwnerOpenFailure(t *testing.T) {
	for name, c := range map[string]struct {
		unpinned error
		reason   string
	}{
		"container missing": {appRuntime.ErrSandboxContainerMissing, "owner_missing"},
		"transport failure": {context.DeadlineExceeded, "owner_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			service, _ := restartedOwnerFixture(t, func(_ *codexConnectionMetadata, r *restartedOwnerRuntime) { r.unpinned = c.unpinned })
			if err := service.reconcileCodexConnection(context.Background()); err != nil {
				t.Fatal(err)
			}
			stored, err := service.connections.load(context.Background(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			if stored.Metadata.RuntimeIncarnation != "before-restart" || stored.Metadata.Health == nil || stored.Metadata.Health.Status.Reason != c.reason {
				t.Fatalf("incarnation=%q health=%+v", stored.Metadata.RuntimeIncarnation, stored.Metadata.Health)
			}
		})
	}
}
