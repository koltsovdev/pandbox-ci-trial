package docker

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type observedWriteConn struct {
	net.Conn
	entered chan struct{}
	once    sync.Once
}

func (c *observedWriteConn) Write(p []byte) (int, error) {
	if c.entered != nil {
		c.once.Do(func() { close(c.entered) })
	}
	return c.Conn.Write(p)
}

func TestCanceledLogicalWritePreservesProductionPhysicalBridge(t *testing.T) {
	base, expected := ownedRetentionEngine()
	base.containerLabels[runtimeContractLabel] = appRuntime.CurrentContractDigest()
	gate := make(chan struct{})
	entered := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(gate) })
	engine := &sharedTestEngine{retentionEngine: base, readGate: gate, writeEntered: entered}
	r := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: t.Context()}
	r.EnableSharedChannels()
	defer r.closeSharedChannels()
	a, err := r.OpenAgent(t.Context(), expected)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := r.OpenAgent(t.Context(), expected)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Send(ctx, map[string]any{"type": "runtime.inspect", "request_id": "canceled"}) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("physical write did not start")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r.sharedMu.Lock()
	m := r.shared[expected.ContainerID].mux
	r.sharedMu.Unlock()
	select {
	case <-m.Done():
		t.Fatal("caller cancellation closed shared transport")
	default:
	}
	release.Do(func() { close(gate) })
	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err = peer.Send(ctx, map[string]any{"type": "runtime.inspect", "request_id": "peer"}); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err = peer.Receive(ctx, &reply); err != nil || reply["request_id"] != "peer" {
		t.Fatal(reply, err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	if err = peer.Close(); err != nil {
		t.Fatal(err)
	}
	if engine.opens.Load() != 1 {
		t.Fatal("physical connection replaced", engine.opens.Load())
	}
}
