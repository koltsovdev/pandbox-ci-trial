package terminal

import (
	"encoding/json"
	"testing"
)

func TestTerminalStateTransitions(t *testing.T) {
	tests := []struct {
		name     string
		from, to State
		allowed  bool
	}{
		{name: "start", from: StateStarting, to: StateRunning, allowed: true},
		{name: "stop while starting", from: StateStarting, to: StateStopping, allowed: true},
		{name: "request stop", from: StateRunning, to: StateStopping, allowed: true},
		{name: "confirm stop", from: StateStopping, to: StateEnded, allowed: true},
		{name: "unexpected exit", from: StateRunning, to: StateEnded, allowed: true},
		{name: "cannot reopen generation", from: StateEnded, to: StateRunning, allowed: false},
		{name: "cannot report unconfirmed stop as running", from: StateStopping, to: StateRunning, allowed: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := CanTransition(test.from, test.to); got != test.allowed {
				t.Fatalf("CanTransition(%q, %q) = %v, want %v", test.from, test.to, got, test.allowed)
			}
		})
	}
}

func TestEndReasonsAreExplicit(t *testing.T) {
	for _, reason := range []EndReason{EndShellExited, EndStartFailed, EndOutputLimitExceeded, EndUserTerminated, EndRuntimeLost, EndContainerStopped, EndContainerRestarted, EndTerminationUnconfirmed, EndUnknown} {
		if !reason.Valid() {
			t.Fatalf("reason %q is invalid", reason)
		}
	}
	if EndReason("transport_disconnected").Valid() {
		t.Fatal("transport loss must not be treated as a terminal end reason")
	}
}

func TestDisplayStatesAreIndependentFromProcessState(t *testing.T) {
	for _, state := range []DisplayState{DisplayLive, DisplayRestoring, DisplayPaused} {
		if !state.Valid() {
			t.Fatalf("display state %q is invalid", state)
		}
	}
	if DisplayState("unknown").Valid() {
		t.Fatal("unknown display state is valid")
	}
}

func TestRecordPublishesOpenOperationIdentity(t *testing.T) {
	data, err := json.Marshal(Record{ID: "tab", SessionID: "sandbox", OperationID: "initial-tab", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["operation_id"] != "initial-tab" {
		t.Fatalf("terminal operation identity = %v, want initial-tab", payload["operation_id"])
	}
}

func TestAgentMetadataKeepsRuntimeThreadBindingPrivate(t *testing.T) {
	data, err := json.Marshal(AgentMetadata{Kind: "codex", Activity: "working", Binding: "private-thread", Revision: 2})
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if _, exposed := payload["binding"]; exposed {
		t.Fatalf("public agent metadata exposed runtime binding: %s", data)
	}
	var internal AgentMetadata
	if err := json.Unmarshal([]byte(`{"kind":"codex","activity":"idle","binding":"root-thread","revision":1,"pending_input_count":0}`), &internal); err != nil || internal.Binding != "root-thread" {
		t.Fatalf("runtime agent binding was not decoded: metadata=%+v err=%v", internal, err)
	}
}
