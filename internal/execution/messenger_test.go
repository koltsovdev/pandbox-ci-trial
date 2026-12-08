package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// A runtime agent announces the messenger as an optional
// capability. "No" is only the answer of a runtime that was asked: a failed
// question is an error, so a conversation never decides "unsupported" from
// a sandbox it could not reach.
func TestRuntimeHasAnswersOnlyFromARuntimeThatWasAsked(t *testing.T) {
	service, runtime := liveInputService(t)
	ctx := context.Background()
	has := func() (bool, error) {
		return service.RuntimeHas(ctx, "owner", "session", appRuntime.CapabilitySandboxMessengerV1)
	}
	if ok, err := has(); err != nil || ok {
		t.Fatalf("a runtime of the required contract alone = %v, %v", ok, err)
	}
	runtime.identify = func(identity *appRuntime.AgentIdentity) {
		identity.Capabilities = append(identity.Capabilities, appRuntime.CapabilitySandboxMessengerV1)
	}
	if ok, err := has(); err != nil || !ok {
		t.Fatalf("a runtime that announces the messenger = %v, %v", ok, err)
	}
	// The required contract is the same with and without the capability.
	identity := processSpecExecutionIdentity()
	runtime.identify(&identity)
	if !identity.SupportsCurrentContract() {
		t.Fatal("the optional capability changed the required contract")
	}
	runtime.identify = func(identity *appRuntime.AgentIdentity) { identity.Contract = "previous" }
	if ok, err := has(); err != nil || ok {
		t.Fatalf("a runtime of another contract = %v, %v", ok, err)
	}
	runtime.identify = nil
	runtime.failOpen.Store(true)
	if ok, err := has(); err == nil || ok {
		t.Fatalf("an unreachable runtime = %v, %v", ok, err)
	}
	runtime.failOpen.Store(false)
	if _, err := service.RuntimeHas(ctx, "other", "session", appRuntime.CapabilitySandboxMessengerV1); err == nil {
		t.Fatal("another owner's sandbox was asked")
	}
}

// The answer to a list request carries the sandboxes, also an empty list;
// every other answer is what send_to_peer always got.
func TestReplyPeerCarriesTheSandboxListOnlyForAList(t *testing.T) {
	service, runtime := liveInputService(t)
	ctx := context.Background()
	if _, err := service.ReplyPeer(ctx, "owner", "live", "request", PeerDecision{OK: true}); !errors.Is(err, ErrInputUnsupported) {
		t.Fatalf("an execution without the channel = %v", err)
	}
	repository := service.repository.(*executionRepo)
	record := repository.records["live"]
	record.PeerKey = "key"
	repository.records["live"] = record

	sent := func(decision PeerDecision) map[string]any {
		t.Helper()
		accepted, err := service.ReplyPeer(ctx, "owner", "live", "request", decision)
		if err != nil || !accepted {
			t.Fatalf("reply = %v, %v", accepted, err)
		}
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		return runtime.peerReplies[len(runtime.peerReplies)-1]
	}
	plain := sent(PeerDecision{OK: true, MessageID: "message"})
	if _, ok := plain["sandboxes"]; ok || plain["message_id"] != "message" || plain["ok"] != true || plain["peer_request_id"] != "request" {
		t.Fatalf("a send answer = %v", plain)
	}
	refused := sent(PeerDecision{Code: "unknown_sandbox", Message: "no such sandbox"})
	if _, ok := refused["sandboxes"]; ok || refused["ok"] != false || refused["code"] != "unknown_sandbox" {
		t.Fatalf("a refusal = %v", refused)
	}
	empty := sent(PeerDecision{OK: true, Sandboxes: []PeerSandbox{}})
	if list, ok := empty["sandboxes"].([]any); !ok || len(list) != 0 {
		t.Fatalf("an empty list = %v", empty)
	}
	room := PeerSandbox{Sandbox: "studio", Agent: "claude", CLIVersion: "2.1.325", Model: "opus", Repository: "group/project"}
	list := sent(PeerDecision{OK: true, Sandboxes: []PeerSandbox{room}})
	encoded, _ := json.Marshal(list["sandboxes"])
	const legacy = `[{"agent":"claude","cli_version":"2.1.325","model":"opus","repository":"group/project","sandbox":"studio"}]`
	if string(encoded) != legacy {
		t.Fatalf("a list = %s", encoded)
	}
	room.Activity = "Turn running."
	withActivity := sent(PeerDecision{OK: true, Sandboxes: []PeerSandbox{room}})
	encoded, _ = json.Marshal(withActivity["sandboxes"])
	if string(encoded) != `[{"activity":"Turn running.","agent":"claude","cli_version":"2.1.325","model":"opus","repository":"group/project","sandbox":"studio"}]` {
		t.Fatalf("populated list sent to runtime = %s", encoded)
	}
}
