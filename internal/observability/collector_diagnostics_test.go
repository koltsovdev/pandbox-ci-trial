package observability

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestCollectorFailureChangeAndRecoveryRetainAffectedEntity(t *testing.T) {
	var raw bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Component: "manager"}, &raw)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	sandbox := appRuntime.Sandbox{ImageID: "sha256:" + strings.Repeat("a", 64), ContainerID: "container", SessionID: "sandbox", Role: appRuntime.RoleWorkspace, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), Running: true}
	fail := true
	runtime := collectorDynamicRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, open: func(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
		if fail {
			return nil, errors.Join(errors.New("PRIVATE_CANARY"), context.DeadlineExceeded)
		}
		return &collectorBridge{identity: collectorIdentity(sandbox)}, nil
	}}
	c, err := NewCollector(runtime, NewRecorder(logger, "installation"), logger)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if c.Collect(context.Background()) == nil {
			t.Fatal("collection failure lost")
		}
	}
	fail = false
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"image_id":"` + sandbox.ImageID + `"`, `"runtime_contract":"` + sandbox.RuntimeContract + `"`, `"sandbox_id":"sandbox"`, `"container_id":"container"`, `"collection_type":"runtime_diagnostics"`, `"failure_operation":"agent_connect"`, `"outcome":"recovered"`, `"suppressed_count":1`, `"cancellation_source":"collection_deadline"`} {
		if !strings.Contains(raw.String(), want) {
			t.Fatalf("missing %s: %s", want, raw.String())
		}
	}
	if strings.Contains(raw.String(), "PRIVATE_CANARY") {
		t.Fatal("raw cause escaped production sanitizer")
	}
}
