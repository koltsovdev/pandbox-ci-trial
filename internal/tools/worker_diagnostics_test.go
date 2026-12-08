package tools_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type diagnosticWorkerRepo struct {
	tools.WorkerRepository
	fail    bool
	cleanup bool
	cleaned chan struct{}
}

func (r *diagnosticWorkerRepo) ArtifactVerificationCandidate(context.Context) (tools.Artifact, bool, error) {
	if r.fail {
		return tools.Artifact{}, false, errors.New("PRIVATE_CANARY")
	}
	return tools.Artifact{}, false, nil
}
func (r *diagnosticWorkerRepo) FinishArtifactVerification(context.Context, tools.Artifact, *tools.Failure) (bool, error) {
	return false, nil
}
func (r *diagnosticWorkerRepo) ArtifactCleanupCandidate(context.Context) (tools.Artifact, bool, error) {
	return tools.Artifact{BuildKey: strings.Repeat("a", 64), Tool: "python", Version: "3.12", Generation: 4}, r.cleanup, nil
}
func (r *diagnosticWorkerRepo) DeferArtifactCleanup(context.Context, string, int64, int64, time.Duration, string) (bool, error) {
	select {
	case r.cleaned <- struct{}{}:
	default:
	}
	return true, nil
}
func (r *diagnosticWorkerRepo) CompleteArtifactCleanup(context.Context, string, int64) (bool, error) {
	return true, nil
}
func (r *diagnosticWorkerRepo) BlockArtifactCleanup(context.Context, tools.Artifact, string) (bool, error) {
	return true, nil
}

type diagnosticBuilder struct{}

func (diagnosticBuilder) Build(context.Context, tools.Artifact) (string, string, error) {
	return "", "", errors.New("unexpected build")
}
func (diagnosticBuilder) VerifyArtifact(context.Context, tools.Artifact) error { return nil }
func (diagnosticBuilder) CleanupArtifactResources(context.Context, tools.Artifact) error {
	return &tools.ClassifiedError{Code: "workspace_python_ssl_unavailable", Err: io.ErrUnexpectedEOF}
}

type diagnosticProvider struct{}

func (diagnosticProvider) Tool() string { return "python" }
func (diagnosticProvider) Discover(context.Context) ([]tools.Release, string, error) {
	return nil, "", nil
}

func TestWorkerOperationsThroughProductionJSONAndGELF(t *testing.T) {
	receiver, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "tool_worker"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	repo := &diagnosticWorkerRepo{fail: true, cleanup: true, cleaned: make(chan struct{}, 1)}
	worker, err := tools.NewWorker(repo, []tools.ReleaseProvider{diagnosticProvider{}}, diagnosticBuilder{}, tools.WorkerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if worker.VerifyLegacyArtifacts(t.Context()) == nil {
		t.Fatal("failure lost")
	}
	if worker.VerifyLegacyArtifacts(t.Context()) == nil {
		t.Fatal("repeat failure lost")
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); _ = worker.Run(ctx) }()
	select {
	case <-repo.cleaned:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not attempt the independent cleanup")
	}
	stop()
	<-done
	repo.cleanup = false
	repo.fail = false
	if worker.VerifyLegacyArtifacts(t.Context()) != nil {
		t.Fatal("claim recovery failed")
	}
	_ = receiver.SetReadDeadline(time.Now().Add(2 * time.Second))
	operations := map[string]map[string]any{}
	for len(operations) < 3 {
		raw := make([]byte, 65536)
		n, _, err := receiver.ReadFrom(raw)
		if err != nil {
			t.Fatalf("receive: %v; seen=%+v local=%s", err, operations, local.String())
		}
		reader, err := gzip.NewReader(bytes.NewReader(raw[:n]))
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("PRIVATE_CANARY")) {
			t.Fatal("credential/error text leaked")
		}
		var event map[string]any
		if err = json.Unmarshal(data, &event); err != nil {
			t.Fatal(err)
		}
		operation, _ := event["_operation"].(string)
		outcome, _ := event["_outcome"].(string)
		key := operation + ":" + outcome
		if key == "verification_claim:failed" || key == "verification_claim:recovered" || key == "cleanup_resources:failed" {
			operations[key] = event
		}
	}
	cleanup := operations["cleanup_resources:failed"]
	if cleanup["_artifact_selected"] != true || cleanup["_artifact_generation"] != float64(4) || cleanup["_error_code"] != "workspace_python_ssl_unavailable" {
		t.Fatalf("cleanup identity/cause lost: %+v", cleanup)
	}
	claim := operations["verification_claim:failed"]
	if claim["_artifact_selected"] != false {
		t.Fatalf("invented preclaim identity: %+v", claim)
	}
	if suppressed, _ := operations["verification_claim:recovered"]["_suppressed_count"].(float64); suppressed < 1 {
		t.Fatalf("repeat/recovery lost: %+v", operations)
	}
	if strings.Contains(local.String(), "PRIVATE_CANARY") || !strings.Contains(local.String(), `"failure_operation":"cleanup_resources"`) {
		t.Fatal("unsafe or opaque JSON")
	}
}
