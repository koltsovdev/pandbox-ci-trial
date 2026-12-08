package docker

import (
	"context"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"testing"
	"time"
)

func TestRelayLogicalSlotDoesNotConsumeObservationControlOrMetadata(t *testing.T) {
	base, expected := ownedRetentionEngine()
	base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
	expected.RuntimeIncarnation = "incarnation"
	engine := &sharedTestEngine{retentionEngine: base}
	r := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: t.Context()}
	r.EnableSharedChannels()
	defer r.closeSharedChannels()
	r.SetManagerAuthorityProvider(func() appRuntime.ManagerAuthority {
		return appRuntime.ManagerAuthority{Generation: 1, Revision: 1, NotAfter: time.Now().Add(time.Minute)}
	})
	bridges := []appRuntime.AgentBridge{}
	defer func() {
		for _, bridge := range bridges {
			bridge.Close()
		}
	}()
	for _, kind := range []struct {
		count   int
		context func(context.Context) context.Context
	}{{6, func(ctx context.Context) context.Context { return ctx }}, {2, appRuntime.ControlContext}, {1, appRuntime.MetadataContext}, {1, appRuntime.RelayContext}} {
		for range kind.count {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			bridge, err := r.OpenAgent(kind.context(ctx), expected)
			cancel()
			if err != nil {
				t.Fatal("independent slot unavailable", err)
			}
			bridges = append(bridges, bridge)
		}
	}
	if engine.opens.Load() != 1 {
		t.Fatal("relay opened another physical bridge", engine.opens.Load())
	}
	if key, limit := logicalSlot(appRuntime.RelayContext(t.Context()), "sandbox"); key != "sandbox:relay" || limit != 1 {
		t.Fatal(key, limit)
	}
}
