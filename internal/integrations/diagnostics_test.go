package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type diagnosticWriteRepository struct {
	*credentialRepository
	failure       error
	beforeReplace func()
	loseNextReply bool
}

func (r *diagnosticWriteRepository) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previous []byte) (bool, error) {
	if r.beforeReplace != nil {
		r.beforeReplace()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r.failure != nil {
		return false, r.failure
	}
	applied, err := r.credentialRepository.ReplaceCredentialVersion(ctx, record, previous)
	if applied && r.loseNextReply {
		r.loseNextReply = false
		return false, io.ErrUnexpectedEOF
	}
	return applied, err
}

type diagnosticReadRuntime struct {
	*agentStatusRuntime
	failure error
}

func (r *diagnosticReadRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.failure != nil {
		return nil, r.failure
	}
	return r.agentStatusRuntime.OpenAgent(ctx, sandbox)
}
func diagnosticService(t *testing.T, runtime appRuntime.SandboxRuntime) (*Service, *diagnosticWriteRepository, *bytes.Buffer) {
	t.Helper()
	repository := &diagnosticWriteRepository{credentialRepository: &credentialRepository{records: map[string]credentials.Record{}}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	store, _ := credentials.NewService(repository, vault)
	logs := new(bytes.Buffer)
	service, err := NewService(context.Background(), store, acceptingGitLab{}, fixedOwnerVersions(1), runtime, "base", "codex", slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return service, repository, logs
}

func TestConnectionDiagnosticsKeepReadAndPersistenceDecisions(t *testing.T) {
	for _, test := range []struct {
		name, state, reason string
		generation          string
		fresh               time.Duration
		failure             error
	}{
		{"connected", "connected", "", "regression-generation", time.Minute, nil},
		{"read_failure", "unavailable", "owner_unavailable", "regression-generation", time.Minute, errors.New("PRIVATE_AUTH_TOKEN")},
		{"generation_mismatch", "unavailable", "owner_generation_mismatch", "PRIVATE_AUTH_TOKEN", time.Minute, nil},
		{"expired", "unavailable", "verification_stale", "regression-generation", -time.Second, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC()
			wire := codexConnectionStatusWire(test.generation, now.Add(test.fresh), now.Add(time.Hour))
			runtime := &diagnosticReadRuntime{agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: wire}, failure: test.failure}
			service, repository, logs := diagnosticService(t, runtime)
			metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
			metadata.Acceptance = codexAcceptanceAccepted
			stored, outcome, err := service.connections.create(t.Context(), "owner", metadata)
			if err != nil || outcome != credentials.WriteApplied {
				t.Fatal(err)
			}
			status := service.requestCodexOwnerStatus(t.Context(), metadata, false)
			if status.State != test.state || status.Reason != test.reason {
				t.Fatalf("changed status %+v", status)
			}
			next := metadata
			next.Health = &codexConnectionHealth{Status: status}
			applied, outcome, err := service.replaceCodexConnection(t.Context(), "owner", stored, next)
			if err != nil || outcome != credentials.WriteApplied {
				t.Fatal("normal persistence changed")
			}
			projection, err := service.Status(t.Context(), "owner")
			if err != nil || projection.Codex.State != status.State || projection.Codex.Revision != applied.Metadata.Revision {
				t.Fatal("read projection changed")
			}
			_, outcome, err = service.replaceCodexConnection(t.Context(), "owner", stored, next)
			if err != nil || outcome != credentials.WriteConflict {
				t.Fatal("conflict changed")
			}
			repository.failure = errors.New("PRIVATE_AUTH_TOKEN")
			_, _, err = service.replaceCodexConnection(t.Context(), "owner", applied, next)
			if err == nil {
				t.Fatal("write failure hidden")
			}
			output := logs.String()
			for _, field := range []string{"bridge_open", "codex_owner_read", "codex_connection_persistence", "codex_connection_projection", "\"outcome\":\"applied\"", "\"outcome\":\"conflict\"", "\"outcome\":\"error\"", "runtime_auth_revision", "persisted_connection_revision", "started_at", "completed_at", "duration_ms"} {
				if !strings.Contains(output, field) {
					t.Fatalf("missing %s", field)
				}
			}
			if strings.Contains(output, "PRIVATE_AUTH_TOKEN") {
				t.Fatal("raw error/provider value leaked")
			}
			// GET remains a persisted projection read, never another runtime verification.
			before := runtime.lastRequestID
			_, _ = service.Status(t.Context(), "owner")
			if before != runtime.lastRequestID {
				t.Fatal("status read performed verification")
			}
		})
	}
}
func TestLaunchRejectionDiagnosticRetainsOriginalOutcome(t *testing.T) {
	service, _, logs := diagnosticService(t, &fakeRuntime{})
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	metadata.Acceptance = codexAcceptanceAccepted
	metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "unavailable", Reason: "owner_unavailable", Revision: 42}}
	encoded, _ := json.Marshal(metadata)
	_, _ = service.credentials.Put(t.Context(), "owner", "codex", "connection", encoded)
	err := service.CheckCodexLaunch(t.Context(), "owner")
	var rejected *appRuntime.AgentLaunchError
	if !errors.As(err, &rejected) || rejected.Reason != "owner_unavailable" {
		t.Fatal("launch policy changed")
	}
	if !strings.Contains(logs.String(), "codex_launch_decision") || !strings.Contains(logs.String(), "owner_unavailable") {
		t.Fatal("launch rejection not observable")
	}
}

type diagnosticFaultRuntime struct {
	*agentStatusRuntime
	stage string
}

func (r *diagnosticFaultRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.agentStatusRuntime.OpenAgent(ctx, sandbox)
	return &diagnosticFaultBridge{AgentBridge: bridge, stage: r.stage}, err
}

type diagnosticFaultBridge struct {
	appRuntime.AgentBridge
	stage string
}

func (b *diagnosticFaultBridge) Identity() appRuntime.AgentIdentity {
	identity := b.AgentBridge.Identity()
	if b.stage == "capability_identity" {
		identity.Capabilities = nil
	}
	return identity
}
func (b *diagnosticFaultBridge) Send(ctx context.Context, request any) error {
	if b.stage == "request_send" {
		return context.DeadlineExceeded
	}
	return b.AgentBridge.Send(ctx, request)
}
func (b *diagnosticFaultBridge) Receive(ctx context.Context, target any) error {
	if b.stage == "response_receive_decode" {
		return errors.New("PRIVATE_PROVIDER_RESPONSE")
	}
	return b.AgentBridge.Receive(ctx, target)
}
func TestOwnerReadDiagnosticsClassifyFailedBoundaries(t *testing.T) {
	for _, stage := range []string{"capability_identity", "request_send", "response_receive_decode", "response_identity"} {
		t.Run(stage, func(t *testing.T) {
			runtime := &diagnosticFaultRuntime{agentStatusRuntime: &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire("regression-generation", time.Now().Add(time.Minute), time.Now().Add(time.Hour))}, stage: stage}
			if stage == "response_identity" {
				runtime.status["request_id"] = "PRIVATE_PROVIDER_RESPONSE"
			}
			service, _, logs := diagnosticService(t, runtime)
			metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
			status := service.requestCodexOwnerStatus(t.Context(), metadata, false)
			expected := "owner_unavailable"
			if stage == "capability_identity" {
				expected = "owner_status_unsupported"
			}
			if status.State != "unavailable" || status.Reason != expected {
				t.Fatalf("decision changed %+v", status)
			}
			if !strings.Contains(logs.String(), `"stage":"`+stage+`"`) || !strings.Contains(logs.String(), `"outcome":"failed"`) {
				t.Fatalf("failure stage missing: %s", stage)
			}
			if strings.Contains(logs.String(), "PRIVATE_PROVIDER_RESPONSE") {
				t.Fatal("response content leaked")
			}
		})
	}
}

func TestOwnerReadClassifiesProtocolRejectionWithoutProviderText(t *testing.T) {
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: map[string]any{"type": "error", "code": "unsupported_operation", "message": "PRIVATE_PROVIDER_PAYLOAD"}}
	service, _, logs := diagnosticService(t, runtime)
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	status := service.requestCodexOwnerStatus(t.Context(), metadata, false)
	if status.State != "unavailable" || status.Reason != "owner_unavailable" {
		t.Fatal("runtime rejection changed")
	}
	if !strings.Contains(logs.String(), "unsupported_operation") || strings.Contains(logs.String(), "PRIVATE_PROVIDER_PAYLOAD") {
		t.Fatal("missing safe protocol rejection")
	}
}
