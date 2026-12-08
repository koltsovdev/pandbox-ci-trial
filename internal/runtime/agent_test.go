package runtime

import (
	"reflect"
	"strings"
	"testing"
)

func TestCodexAuthOwnerContextRequiresExactPreparedGenerationAndPaths(t *testing.T) {
	valid := CodexAuthOwnerContext{Version: 1, Generation: "generation-1", PrivateHome: "/home/sandbox/.codex-owner", AuthFile: "/home/sandbox/.codex-owner/auth.json"}
	if !valid.Valid("generation-1") {
		t.Fatal("valid auth owner context was rejected")
	}
	for _, mutate := range []func(*CodexAuthOwnerContext){
		func(value *CodexAuthOwnerContext) { value.Version = 0 },
		func(value *CodexAuthOwnerContext) { value.Generation = "other" },
		func(value *CodexAuthOwnerContext) { value.PrivateHome = "/home/sandbox/.codex" },
		func(value *CodexAuthOwnerContext) { value.AuthFile = "/home/sandbox/.codex-owner/other.json" },
	} {
		candidate := valid
		mutate(&candidate)
		if candidate.Valid("generation-1") {
			t.Fatalf("invalid auth owner context was accepted: %+v", candidate)
		}
	}
}

func TestCodexAuthArgvPinsFileCredentialStore(t *testing.T) {
	want := []string{"codex", "-c", `cli_auth_credentials_store="file"`, "login", "status"}
	if got := CodexAuthArgv("login", "status"); !reflect.DeepEqual(got, want) {
		t.Fatalf("argv=%q, want %q", got, want)
	}
}

func TestAgentIdentityRequiresCompleteSandboxIdentity(t *testing.T) {
	sandbox := Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace}
	valid := AgentIdentity{Protocol: AgentProtocolV1, Contract: CurrentContractDigest(), InstallationID: "installation", SessionID: "session", Role: RoleWorkspace, Incarnation: "incarnation"}
	if !valid.Matches(sandbox, "installation") {
		t.Fatal("complete matching identity was rejected")
	}
	tests := []struct {
		name   string
		mutate func(*AgentIdentity)
	}{
		{name: "protocol", mutate: func(identity *AgentIdentity) { identity.Protocol = "old" }},
		{name: "build", mutate: func(identity *AgentIdentity) { identity.Contract = "old" }},
		{name: "installation", mutate: func(identity *AgentIdentity) { identity.InstallationID = "other" }},
		{name: "session", mutate: func(identity *AgentIdentity) { identity.SessionID = "other" }},
		{name: "role", mutate: func(identity *AgentIdentity) { identity.Role = RoleLogin }},
		{name: "incarnation", mutate: func(identity *AgentIdentity) { identity.Incarnation = "" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			identity := valid
			test.mutate(&identity)
			if identity.Matches(sandbox, "installation") {
				t.Fatal("incomplete or mismatched identity was accepted")
			}
		})
	}
}

func TestProcessSpecCapabilityRequiresTheCanonicalSandboxProfile(t *testing.T) {
	profile := &ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}
	valid := AgentIdentity{Protocol: AgentProtocolV1, Contract: CurrentContractDigest(), Capabilities: CurrentCapabilities(), ProcessProfile: profile, VTProfile: VTProfileV1}
	if !valid.SupportsCurrentContract() {
		t.Fatal("canonical process profile was rejected")
	}
	tests := []struct {
		name   string
		mutate func(*ProcessProfile)
	}{
		{name: "root uid", mutate: func(value *ProcessProfile) { value.UID = 0 }},
		{name: "supplementary group", mutate: func(value *ProcessProfile) { value.Groups = []uint32{1000} }},
		{name: "root home", mutate: func(value *ProcessProfile) { value.Home = "/root" }},
		{name: "missing tools path", mutate: func(value *ProcessProfile) { value.Path = "/usr/bin:/bin" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			copyProfile := *profile
			copyProfile.Groups = append([]uint32(nil), profile.Groups...)
			test.mutate(&copyProfile)
			identity := valid
			identity.ProcessProfile = &copyProfile
			if identity.SupportsCurrentContract() {
				t.Fatal("non-canonical process profile was accepted")
			}
		})
	}
}

func TestOnlyCurrentRuntimeContractIsAccepted(t *testing.T) {
	profile := &ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}
	valid := AgentIdentity{Protocol: AgentProtocolV1, Contract: CurrentContractDigest(), Capabilities: CurrentCapabilities(), ProcessProfile: profile, VTProfile: VTProfileV1}
	if !valid.SupportsCurrentContract() || CurrentContractDigest() == "" {
		t.Fatal("current runtime contract was rejected")
	}
	for _, mutate := range []func(*AgentIdentity){
		func(value *AgentIdentity) { value.Contract = "obsolete-contract" },
		func(value *AgentIdentity) { value.VTProfile = "" },
		func(value *AgentIdentity) { value.Capabilities = value.Capabilities[:2] },
		func(value *AgentIdentity) {
			value.Capabilities = []string{"execution_output_segments", "owner_output_allocations", "bounded_operation_snapshots", CapabilityProcessSpecV1, CapabilityTerminalProtocolOwnerV1, CapabilityMultiTerminalV1}
		},
	} {
		candidate := valid
		mutate(&candidate)
		if candidate.SupportsCurrentContract() {
			t.Fatal("incomplete or obsolete runtime contract was accepted")
		}
	}
}
