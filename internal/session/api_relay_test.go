package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type ownedRelayRuntime struct {
	fakeRuntime
	opens  atomic.Int32
	ready  chan struct{}
	closed chan struct{}
}

func (r *ownedRelayRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if !appRuntime.IsRelayContext(ctx) {
		return nil, errors.New("relay used another logical slot")
	}
	r.opens.Add(1)
	return &ownedRelayBridge{runtime: r, sandbox: sandbox}, nil
}

type ownedRelayBridge struct {
	runtime      *ownedRelayRuntime
	sandbox      appRuntime.Sandbox
	subscription appRuntime.RelayEnvelope
	received     bool
	once         sync.Once
}

func (b *ownedRelayBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{SessionID: b.sandbox.SessionID, Incarnation: b.sandbox.RuntimeIncarnation}
}
func (b *ownedRelayBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	_ = json.Unmarshal(raw, &b.subscription)
	return nil
}
func (b *ownedRelayBridge) Receive(ctx context.Context, value any) error {
	if !b.received {
		b.received = true
		b.subscription.Type = "api.ready"
		raw, _ := json.Marshal(b.subscription)
		close(b.runtime.ready)
		return json.Unmarshal(raw, value)
	}
	<-ctx.Done()
	return ctx.Err()
}
func (b *ownedRelayBridge) Close() error { b.once.Do(func() { close(b.runtime.closed) }); return nil }
func TestLifecycleOwnsOneRelayAndCancelsItBeforeDeletion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime := &ownedRelayRuntime{ready: make(chan struct{}), closed: make(chan struct{})}
	c := &Controller{ctx: ctx, sandbox: runtime, logger: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	c.SetAPIConnections(nil, &apiconnections.HTTP{Authority: func() bool { return true }})
	record := Record{ID: "sandbox", ContainerID: "container", RuntimeIncarnation: "runtime", RuntimeReachable: true, Status: StateReady, APIConnectionIDs: []string{"api"}}
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() { c.ensureAPIRelay(record) })
	}
	group.Wait()
	select {
	case <-runtime.ready:
	case <-time.After(time.Second):
		t.Fatal("relay did not connect")
	}
	if runtime.opens.Load() != 1 {
		t.Fatal("multiple relay owners", runtime.opens.Load())
	}
	record.Status = StateDeleting
	c.stopUnavailableAPIRelay(record)
	select {
	case <-runtime.closed:
	case <-time.After(time.Second):
		t.Fatal("deletion retained relay")
	}
	c.closeAPIRelays()
	record.Status = StateReady
	c.ensureAPIRelay(record)
	if runtime.opens.Load() != 1 {
		t.Fatal("closed lifecycle admitted another relay")
	}
}

func TestLifecycleStartsRelayEvenWhenObservationIsUnavailable(t *testing.T) {
	runtime := &ownedRelayRuntime{ready: make(chan struct{}), closed: make(chan struct{}), fakeRuntime: fakeRuntime{inspectErr: errors.New("observation capacity unavailable")}}
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	record := Record{ID: "sandbox", ContainerID: "container", RuntimeIncarnation: "runtime", RuntimeReachable: true, Status: StateReady, APIConnectionIDs: []string{"api"}, Lifecycle: NewLifecycle("sandbox", time.Now())}
	record.Lifecycle.OwnerGeneration = 1
	repository.records[record.ID] = record
	controller, err := NewController(t.Context(), 1, repository, runtime, runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	controller.SetAPIConnections(nil, &apiconnections.HTTP{Authority: func() bool { return true }})
	_ = controller.advance(record.ID)
	select {
	case <-runtime.ready:
	case <-time.After(time.Second):
		t.Fatal("observation admission blocked independent relay startup")
	}
	if runtime.opens.Load() != 1 {
		t.Fatal("relay owner was duplicated")
	}
}
