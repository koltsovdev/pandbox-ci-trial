package integrations

import (
	"bytes"
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/observability"
	"net"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"time"
)

type cleanupAuthorityRuntime struct {
	*recoveringOwnerRuntime
	calls int
	refs  []appRuntime.DisposableVolume
}

func (r *cleanupAuthorityRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []appRuntime.Sandbox{}
	for _, v := range r.containers {
		out = append(out, v)
	}
	return out, nil
}
func (r *cleanupAuthorityRuntime) Delete(_ context.Context, expected appRuntime.Sandbox) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(expected.DisposableVolumes) != 1 || expected.DisposableVolumes[0] != r.refs[0] {
		return errors.New("durable cleanup authority missing")
	}
	r.calls++
	delete(r.containers, expected.ContainerID)
	switch r.calls {
	case 1:
		return diagnostics.At("docker_container_remove", "container_remove_failed", time.Now(), errors.New("container removed; acknowledgement lost PRIVATE_CANARY"))
	case 2:
		return diagnostics.At("docker_owner_transient_volume_remove", "transient_volume_remove_failed", time.Now(), errors.New("volume removal unavailable PRIVATE_CANARY"))
	}
	return nil
}

func TestClosingRetainsTransientVolumeAuthorityAcrossLostRepliesAndRestart(t *testing.T) {
	for _, path := range []string{"disconnect-adoption", "late-create", "closing-inventory", "existing-home"} {
		t.Run(path, func(t *testing.T) {
			m := lifecycleRegressionMetadata(connectionClosing, stepDeleteOwner)
			m.CloseReason, m.CloseOperationID = "canceled", "close-operation"
			refs := []appRuntime.DisposableVolume{{Name: strings.Repeat("e", 64), CreatedAt: "2026-10-19T00:00:00Z"}}
			actual := codexOwnerIdentity(m)
			actual.DisposableVolumes = refs
			home := appRuntime.CodexOwnerHome{EngineID: "engine", InstallationID: "installation", Volume: "private-home", Generation: m.Generation, CreatedAt: "2026-10-19T00:00:00Z"}
			r := &cleanupAuthorityRuntime{recoveringOwnerRuntime: &recoveringOwnerRuntime{fakeRuntime: &fakeRuntime{}, home: home, containers: map[string]appRuntime.Sandbox{actual.ContainerID: actual}}, refs: refs}
			if path == "existing-home" {
				m.PrivateHome = &home
			}
			if path == "late-create" || path == "closing-inventory" {
				m.ContainerID = ""
			}
			s := lifecycleRegressionService(t, r, fixedOwnerVersions(1))
			receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			var local bytes.Buffer
			logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
			if err != nil {
				t.Fatal(err)
			}
			defer exporter.Close()
			s.logger = logger
			flow := reserveLifecycleRegression(t, s, m)
			if path == "late-create" {
				if err := s.recordLateCodexOwner(t.Context(), flow, actual); err != nil {
					t.Fatal(err)
				}
			}
			for range 5 {
				stored, err := s.connections.load(t.Context(), "owner")
				if err != nil {
					t.Fatal(err)
				}
				err = s.reconcileCodexClosing(t.Context(), "owner", stored)
				if r.calls > 0 {
					if err == nil {
						t.Fatal("lost removal reply was reported as confirmed")
					}
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			stored, err := s.connections.load(t.Context(), "owner")
			if err != nil || len(stored.Metadata.DisposableVolumes) != 1 || stored.Metadata.Step != stepDeleteOwner {
				t.Fatalf("cleanup intent lost: %+v %v", stored.Metadata, err)
			}
			intent := receiveDiagnosticEvent(t, receiver, "codex_connection_persistence", "persistence")
			if intent["_cleanup_outcome"] != "intent_retained" || intent["_disposable_volume_count"] != float64(1) {
				t.Fatal("cleanup intent lost in GELF", intent)
			}
			incomplete := receiveDiagnosticEvent(t, receiver, "codex_owner_cleanup", "")
			causes := diagnosticCauses(t, incomplete)
			if incomplete["_outcome"] != "incomplete" || incomplete["_container_id"] != actual.ContainerID || len(causes) == 0 || causes[0]["error_type"] == nil || incomplete["_failure_operation"] != "docker_container_remove" {
				t.Fatal("incomplete cleanup lost in GELF", incomplete)
			}
			if r.calls != 1 {
				t.Fatal("deletion was not reached", r.calls)
			}
			if err := s.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			restarted, err := NewService(context.Background(), s.credentials, acceptingGitLab{}, fixedOwnerVersions(1), r, "base-image", "codex-image", s.logger)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restarted.Shutdown(context.Background()) })
			if err := restarted.SetManagerGeneration(2); err != nil {
				t.Fatal(err)
			}
			for range 15 {
				err = restarted.reconcileCodexConnection(t.Context())
				if errors.Is(err, credentials.ErrNotFound) {
					break
				}
				if err != nil && r.calls != 2 {
					t.Fatal(err)
				}
			}
			if _, err := restarted.connections.load(t.Context(), "owner"); !errors.Is(err, credentials.ErrNotFound) {
				t.Fatal("cleanup did not complete", err)
			}
			incomplete = receiveDiagnosticEvent(t, receiver, "codex_owner_cleanup", "")
			if incomplete["_outcome"] != "incomplete" || incomplete["_failure_operation"] != "docker_owner_transient_volume_remove" {
				t.Fatal("volume failure not distinguished", incomplete)
			}
			confirmed := receiveDiagnosticEvent(t, receiver, "codex_owner_cleanup", "")
			if confirmed["_outcome"] != "confirmed" || confirmed["_disposable_volume_count"] != float64(1) {
				t.Fatal("confirmation lost in GELF", confirmed)
			}
			if r.calls != 3 || !r.disposed {
				t.Fatalf("cleanup calls=%d private home disposed=%v", r.calls, r.disposed)
			}
		})
	}
}

func TestCleanupCannotUseHistoricalHomeAncestryForAnotherWriter(t *testing.T) {
	m := lifecycleRegressionMetadata(connectionClosing, stepDeleteOwner)
	wrong := codexOwnerIdentity(m)
	wrong.ContainerID = "retired-predecessor"
	wrong.DisposableVolumes = []appRuntime.DisposableVolume{{Name: strings.Repeat("f", 64), CreatedAt: "old"}}
	if err := retainOwnerVolumes(&m, wrong); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || len(m.DisposableVolumes) != 0 {
		t.Fatal("historical authority accepted", err)
	}
}
