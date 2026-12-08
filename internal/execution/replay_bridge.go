package execution

import (
	"context"
	"errors"
	"io"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// finiteReplayBridge changes a range request into a read without subscribing.
// Reusing the journal validator keeps gap and capture-integrity behavior equal
// for live owners and replay attachments.
type finiteReplayBridge struct {
	appRuntime.AgentBridge
	runtime  appRuntime.AgentRuntime
	sandbox  appRuntime.Sandbox
	identity appRuntime.AgentIdentity
}

func newFiniteReplayBridge(bridge appRuntime.AgentBridge, runtime appRuntime.AgentRuntime, sandbox appRuntime.Sandbox) *finiteReplayBridge {
	return &finiteReplayBridge{AgentBridge: bridge, runtime: runtime, sandbox: sandbox, identity: bridge.Identity()}
}
func (b *finiteReplayBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (b *finiteReplayBridge) Send(ctx context.Context, value any) error {
	if b.AgentBridge == nil {
		if b.runtime == nil {
			return io.ErrClosedPipe
		}
		bridge, err := b.runtime.OpenAgent(appRuntime.ControlContext(ctx), b.sandbox)
		if err != nil {
			return err
		}
		b.AgentBridge = bridge
	}
	request := value.(map[string]any)
	request["type"] = "execution.read"
	return b.AgentBridge.Send(ctx, request)
}

// Release finite control admission before invoking a downstream callback. A
// stalled history download must not hold the slots needed to cancel work.
func (b *finiteReplayBridge) Receive(ctx context.Context, target any) error {
	if b.AgentBridge == nil {
		return io.ErrClosedPipe
	}
	err := b.AgentBridge.Receive(ctx, target)
	return errors.Join(err, b.Close())
}
func (b *finiteReplayBridge) Close() error {
	if b.AgentBridge == nil {
		return nil
	}
	bridge := b.AgentBridge
	b.AgentBridge = nil
	return bridge.Close()
}
