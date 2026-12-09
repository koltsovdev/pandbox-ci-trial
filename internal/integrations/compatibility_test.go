package integrations

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type retainedAuthRuntime struct {
	*fakeRuntime
	owner      appRuntime.Sandbox
	observeErr error
	removed    bool
	clears     []string
}

func (r *retainedAuthRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	if r.observeErr != nil {
		return appRuntime.Sandbox{}, r.observeErr
	}
	if r.removed {
		return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
	}
	return r.owner, nil
}
func (r *retainedAuthRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.observeErr != nil {
		return nil, r.observeErr
	}
	return nil, appRuntime.RuntimeCompatibility(r.owner.RuntimeProtocol, r.owner.RuntimeContract)
}
func (r *retainedAuthRuntime) Delete(_ context.Context, expected appRuntime.Sandbox) error {
	if expected.ContainerID != r.owner.ContainerID || expected.OperationID != r.owner.OperationID || expected.SpecFingerprint != r.owner.SpecFingerprint || expected.ImageID != r.owner.ImageID {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	r.removed = true
	r.deleted.Add(1)
	return nil
}
func (r *retainedAuthRuntime) ClearCodexAuthProjection(_ context.Context, _ string, generation string) error {
	if !r.removed {
		return errors.New("projection cleanup before writer removal")
	}
	r.clears = append(r.clears, generation)
	return nil
}

func TestIncompatibleCodexOwnerPreservesAcceptedConnection(t *testing.T) {
	for _, contract := range []string{"", "8"} {
		t.Run(contract, func(t *testing.T) {
			metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
			metadata.Acceptance = codexAcceptanceAccepted
			rt := &retainedAuthRuntime{fakeRuntime: &fakeRuntime{}, owner: codexOwnerIdentity(metadata)}
			rt.owner.RuntimeProtocol = appRuntime.AgentProtocolV1
			rt.owner.RuntimeContract = contract
			rt.owner.Running = true
			s := lifecycleRegressionService(t, rt, fixedOwnerVersions(1))
			reserveLifecycleRegression(t, s, metadata)
			if err := s.reconcileCodexConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			current, err := s.connections.load(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			if current.Metadata.Phase != connectionRecovering || current.Metadata.Recovery == nil || current.Metadata.Recovery.Predecessor.ContainerID != metadata.ContainerID || current.Metadata.Generation != metadata.Generation || current.Metadata.Acceptance != codexAcceptanceAccepted || rt.removed || len(rt.clears) != 0 {
				t.Fatalf("destructive replacement: %+v", current.Metadata)
			}
			status := codexConnectionReadStatus(current.Metadata, time.Now())
			if status.State != "checking" || status.Reason != "owner_recovering" {
				t.Fatalf("status=%+v", status)
			}
		})
	}
}

func TestCodexTransientUnavailableCannotDisconnect(t *testing.T) {
	for _, phase := range []codexConnectionPhase{connectionActive, connectionAuthorizing} {
		t.Run(string(phase), func(t *testing.T) {
			metadata := lifecycleRegressionMetadata(phase, stepObserveLogin)
			rt := &retainedAuthRuntime{fakeRuntime: &fakeRuntime{}, owner: codexOwnerIdentity(metadata), observeErr: io.ErrUnexpectedEOF}
			s := lifecycleRegressionService(t, rt, fixedOwnerVersions(1))
			var logs bytes.Buffer
			s.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			reserveLifecycleRegression(t, s, metadata)
			for range 2 {
				err := s.reconcileCodexConnection(t.Context())
				if phase == connectionActive && err != nil || phase == connectionAuthorizing && !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("reconcile %s: %v", phase, err)
				}
			}
			current, err := s.connections.load(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			if current.Metadata.Phase != phase || current.Metadata.Incompatibility != nil || rt.deleted.Load() != 0 {
				t.Fatalf("transient cleanup=%+v", current.Metadata)
			}
			events := healthLogEntries(t, &logs)
			if phase == connectionAuthorizing {
				if len(events) != 0 {
					t.Fatalf("login preparation generated an outage: %+v", events)
				}
			} else if len(events) != 1 || events[0].Level != "WARN" || events[0].Reason != "owner_unavailable" || events[0].Class != "runtime_transport_closed" || current.Metadata.Revision != events[0].Revision+1 {
				t.Fatalf("compatibility health transitions = %+v", events)
			}
		})
	}
}

func TestInspectedCodexOwnerMismatchConfirmsOneOutage(t *testing.T) {
	metadata, _ := healthyCodexHealthFixture()
	metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "connected"}}
	runtime := &retainedAuthRuntime{fakeRuntime: &fakeRuntime{}, owner: codexOwnerIdentity(metadata)}
	runtime.owner.OperationID = "different-operation"
	service := lifecycleRegressionService(t, runtime, fixedOwnerVersions(1))
	var logs bytes.Buffer
	service.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	reserveLifecycleRegression(t, service, metadata)
	for range 2 {
		if err := service.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	status, err := service.Status(t.Context(), "owner")
	if err != nil || status.Codex.State != "unavailable" || status.Codex.Reason != "owner_recovery_blocked" || status.Codex.RecoveryReason != "owner_identity_unconfirmed" || runtime.deleted.Load() != 0 {
		t.Fatalf("mismatched owner status = %+v, err = %v", status.Codex, err)
	}
	events := healthLogEntries(t, &logs)
	if len(events) != 1 || events[0].Level != "WARN" || events[0].Class != "owner_identity_mismatch" || events[0].Reason != "owner_recovery_blocked" || status.Codex.Revision != events[0].Revision+1 {
		t.Fatalf("mismatched owner health transitions = %+v", events)
	}
}
