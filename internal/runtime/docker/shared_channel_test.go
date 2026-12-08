package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
	"github.com/moby/moby/client"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type sharedTestEngine struct {
	*retentionEngine
	opens        atomic.Int32
	claims       atomic.Int32
	omit         string
	fail         atomic.Bool
	readGate     <-chan struct{}
	writeEntered chan struct{}
	// identity, when set, changes the identity the runtime agent announces.
	identity     func(*appRuntime.AgentIdentity)
	channelReply func(map[string]any) map[string]any
}

func (e *sharedTestEngine) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	e.opens.Add(1)
	if e.fail.Load() {
		return client.ExecCreateResult{}, errors.New("opening unavailable")
	}
	return client.ExecCreateResult{ID: "exec"}, nil
}
func (e *sharedTestEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	left, right := net.Pipe()
	go func() {
		defer right.Close()
		hello := diagnosticHello()
		if e.identity != nil {
			e.identity(&hello)
		}
		if e.omit != "" {
			caps := []string{}
			for _, c := range hello.Capabilities {
				if c != e.omit {
					caps = append(caps, c)
				}
			}
			hello.Capabilities = caps
		}
		if _, err := right.Write(muxFrame(struct {
			Type string `json:"type"`
			appRuntime.AgentIdentity
		}{"agent_hello", hello})); err != nil {
			return
		}
		if e.readGate != nil {
			<-e.readGate
		}
		for {
			var wire map[string]any
			if err := runtimewire.ReadFrame(right, &wire); err != nil {
				return
			}
			var reply map[string]any
			switch wire["type"] {
			case "authority.claim":
				e.claims.Add(1)
				reply = map[string]any{"type": "authority.claim.result", "request_id": wire["request_id"]}
			case "authority.heartbeat":
				continue
			case "channel.close":
				reply = map[string]any{"type": "channel.closed", "channel_id": wire["channel_id"]}
			case "channel.message":
				payload := wire["payload"]
				if e.channelReply != nil {
					payload = e.channelReply(payload.(map[string]any))
				}
				reply = map[string]any{"type": "channel.message", "channel_id": wire["channel_id"], "payload": payload}
			default:
				reply = wire
			}
			if _, err := right.Write(muxFrame(reply)); err != nil {
				return
			}
		}
	}()
	return client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: &observedWriteConn{Conn: left, entered: e.writeEntered}, Reader: bufio.NewReader(left)}}, nil
}
func TestSharedChannelReusesPhysicalBridgeAndOneAuthorityOwner(t *testing.T) {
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
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		bridge, err := r.OpenAgent(ctx, expected)
		if err != nil {
			t.Fatal(err)
		}
		if err := bridge.Send(ctx, map[string]any{"type": "runtime.inspect", "request_id": "test"}); err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		if err := bridge.Receive(ctx, &reply); err != nil || reply["request_id"] != "test" {
			t.Fatal(reply, err)
		}
		if err := bridge.Close(); err != nil {
			t.Fatal(err)
		}
		cancel()
	}
	if engine.opens.Load() != 1 || engine.claims.Load() != 1 {
		t.Fatal("physical ownership multiplied", engine.opens.Load(), engine.claims.Load())
	}
	foreign := expected
	foreign.SessionID = "neighbor"
	if _, err := r.OpenAgent(t.Context(), foreign); err == nil {
		t.Fatal("cached transport crossed sandbox ownership")
	}
	r.retireContainerBridges(expected.ContainerID)
}
func TestSharedChannelRejectsEveryMissingRequiredCapability(t *testing.T) {
	for _, capability := range appRuntime.CurrentCapabilities() {
		t.Run(capability, func(t *testing.T) {
			base, expected := ownedRetentionEngine()
			base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
			engine := &sharedTestEngine{retentionEngine: base, omit: capability}
			r := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: t.Context()}
			r.EnableSharedChannels()
			defer r.closeSharedChannels()
			if _, err := r.OpenAgent(t.Context(), expected); !errors.Is(err, appRuntime.ErrUnsupportedRuntime) {
				t.Fatalf("missing capability accepted: %v", err)
			}
			_, _ = r.OpenAgent(t.Context(), expected)
			if engine.opens.Load() != 1 {
				t.Fatal("incompatible runtime caused fallback open", engine.opens.Load())
			}
		})
	}
}

func TestSharedMetadataAttachmentsCountSeparatelyFromPhysicalOpen(t *testing.T) {
	diagnostics.FlushTraffic(nil)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	base, expected := ownedRetentionEngine()
	base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
	engine := &sharedTestEngine{retentionEngine: base}
	r := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: t.Context()}
	r.EnableSharedChannels()
	defer r.closeSharedChannels()
	for range 3 {
		b, err := r.OpenAgent(appRuntime.MetadataContext(t.Context()), expected)
		if err != nil {
			t.Fatal(err)
		}
		if err = b.Close(); err != nil {
			t.Fatal(err)
		}
	}
	diagnostics.FlushTraffic(nil)
	var fields map[string]any
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		var m map[string]any
		if json.Unmarshal(line, &m) == nil && m["event"] == "runtime_bridge_stats" {
			fields = m
		}
	}
	if engine.opens.Load() != 1 || fields["metadata_subscriptions"] != float64(3) {
		t.Fatalf("physical=%d metrics=%v", engine.opens.Load(), fields)
	}
	// Channel destinations: one shared physical transport carried three
	// logical metadata attachments and no dedicated bridge.
	if fields["opened_shared"] != float64(1) || fields["opened_direct"] != nil || fields["logical_metadata"] != float64(3) || fields["logical_observation"] != nil {
		t.Fatalf("channel destinations=%v", fields)
	}
}

func TestSharedOpenFailuresResetAfterEachSuccessfulReconnect(t *testing.T) {
	base, expected := ownedRetentionEngine()
	base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
	engine := &sharedTestEngine{retentionEngine: base}
	r := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: t.Context()}
	r.EnableSharedChannels()
	defer r.closeSharedChannels()
	for range 4 {
		b, err := r.OpenAgent(t.Context(), expected)
		if err != nil {
			t.Fatal(err)
		}
		_ = b.Close()
		r.sharedMu.Lock()
		e := r.shared[expected.ContainerID]
		m := e.mux
		r.sharedMu.Unlock()
		_ = m.Close()
		_, _ = r.OpenAgent(t.Context(), expected)
		r.sharedMu.Lock()
		e.retryAt = time.Now().Add(-time.Second)
		r.sharedMu.Unlock()
	}
	engine.fail.Store(true)
	if _, err := r.OpenAgent(t.Context(), expected); err == nil {
		t.Fatal("missing opening failure")
	}
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	e := r.shared[expected.ContainerID]
	if e.attempts != 1 || time.Until(e.retryAt) > time.Second {
		t.Fatalf("failures=%d delay=%v", e.attempts, time.Until(e.retryAt))
	}
}
