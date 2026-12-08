package docker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// OpenAgent attaches a logical channel over the sandbox's shared physical
// transport, or opens a dedicated bridge where sharing does not apply.
func (r *Runtime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if !r.sharingApplies(ctx, expected) {
		return r.openAgent(ctx, expected)
	}
	mux, err := r.negotiateShared(ctx, expected)
	if err != nil {
		return nil, err
	}
	if !muxIdentityMatches(mux, expected) {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	return r.admitLogical(ctx, expected.ContainerID, mux)
}

// sharingApplies keeps login infrastructure, incomplete identities and
// stopping runtimes on their unchanged dedicated bridge contract.
func (r *Runtime) sharingApplies(ctx context.Context, expected appRuntime.Sandbox) bool {
	r.sharedMu.Lock()
	enabled := r.sharedCtx != nil
	r.sharedMu.Unlock()
	if !enabled || expected.Role == appRuntime.RoleLogin || ctx == nil || ctx.Err() != nil || r.mutationCtx.Err() != nil {
		return false
	}
	return expected.ContainerID != "" && expected.SessionID != "" && expected.Role != ""
}

// negotiateShared waits for the sandbox's physical transport, restarting a
// lost or failed one once its jittered retry time has passed.
func (r *Runtime) negotiateShared(ctx context.Context, expected appRuntime.Sandbox) (*appRuntime.Multiplexer, error) {
	for {
		entry := r.sharedEntry(expected)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-entry.ready:
		}
		mux, restarted, err := r.settleShared(entry, expected)
		if !restarted {
			return mux, err
		}
	}
}

func (r *Runtime) sharedEntry(expected appRuntime.Sandbox) *sharedChannel {
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	entry := r.shared[expected.ContainerID]
	if entry == nil {
		entry = r.startSharedLocked(expected.ContainerID, expected, 0)
	}
	return entry
}

// settleShared inspects a ready slot. An incompatible runtime or a failure
// still inside its retry delay is returned; an expired failure is restarted.
func (r *Runtime) settleShared(entry *sharedChannel, expected appRuntime.Sandbox) (*appRuntime.Multiplexer, bool, error) {
	r.sharedMu.Lock()
	defer r.sharedMu.Unlock()
	entry.observeLossLocked()
	if entry.err != nil {
		var incompatible *appRuntime.RuntimeIncompatibility
		if errors.As(entry.err, &incompatible) || time.Now().Before(entry.retryAt) {
			return nil, false, entry.err
		}
		r.startSharedLocked(expected.ContainerID, expected, entry.attempts)
		return nil, true, nil
	}
	if entry.mux == nil {
		return nil, false, errors.New("runtime shared channel unavailable")
	}
	return entry.mux, false, nil
}

func muxIdentityMatches(m *appRuntime.Multiplexer, s appRuntime.Sandbox) bool {
	// Open's identity is immutable for the physical channel; checking never sends
	// another Docker request or mutates a runtime.
	identity := m.Identity()
	return identity.SessionID == s.SessionID && identity.Role == s.Role && (s.RuntimeIncarnation == "" || identity.Incarnation == s.RuntimeIncarnation)
}

// admitLogical holds one slot of the attachment's logical class for as long
// as the logical channel stays open.
func (r *Runtime) admitLogical(ctx context.Context, key string, mux *appRuntime.Multiplexer) (appRuntime.AgentBridge, error) {
	slot, limit := logicalSlot(ctx, key)
	release, err := r.acquireBridgeSlot(ctx, slot, limit, appRuntime.IsControlContext(ctx))
	if err != nil {
		return nil, err
	}
	bridge, err := mux.Open(ctx)
	if err != nil {
		release()
		return nil, err
	}
	if appRuntime.IsMetadataContext(ctx) {
		diagnostics.CountTraffic("runtime_bridge_stats", "metadata_subscriptions", 1)
	}
	class, _ := logicalClass(ctx)
	diagnostics.CountTraffic("runtime_bridge_stats", "logical_"+class, 1)
	return &sharedLogical{AgentBridge: bridge, release: release}, nil
}

func logicalSlot(ctx context.Context, key string) (string, int) {
	class, limit := logicalClass(ctx)
	return key + ":" + class, limit
}

// logicalClass names the bounded logical destination of one attachment; the
// name is both its admission slot suffix and its runtime_bridge_stats label.
func logicalClass(ctx context.Context) (string, int) {
	if appRuntime.IsRelayContext(ctx) {
		return "relay", 1
	}
	if appRuntime.IsMetadataContext(ctx) {
		return "metadata", 1
	}
	if appRuntime.IsControlContext(ctx) {
		return "control", 2
	}
	return "observation", 6
}

// physicalDestination tells a shared sandbox transport from a dedicated
// (login, fallback or disabled-sharing) bridge in runtime_bridge_stats.
func physicalDestination(ctx context.Context) string {
	if shared, _ := ctx.Value(sharedPhysicalKey{}).(bool); shared {
		return "shared"
	}
	return "direct"
}

type sharedLogical struct {
	appRuntime.AgentBridge
	release func()
	once    sync.Once
}

func (b *sharedLogical) Close() error { err := b.AgentBridge.Close(); b.once.Do(b.release); return err }
