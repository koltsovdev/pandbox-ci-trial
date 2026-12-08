package runtime

import (
	"errors"
	"testing"
)

func TestRuntimeCompatibilityRequiresPositiveContractEvidence(t *testing.T) {
	for _, tc := range []struct {
		protocol, build string
		reject          bool
	}{
		{AgentProtocolV1, "8", true}, {"old-protocol", CurrentContractDigest(), true},
		{AgentProtocolV1, CurrentContractDigest(), false}, {AgentProtocolV1, "7", true}, {AgentProtocolV1, "6", true},
		{"", "8", true}, {AgentProtocolV1, "", true},
	} {
		t.Run(tc.protocol+"/"+tc.build, func(t *testing.T) {
			got := RuntimeCompatibility(tc.protocol, tc.build)
			if (got != nil) != tc.reject {
				t.Fatalf("compatibility=%+v", got)
			}
			if got != nil && !errors.Is(got, ErrUnsupportedRuntime) {
				t.Fatal("typed reason lost sentinel")
			}
		})
	}
	identity := AgentIdentity{Protocol: AgentProtocolV1, Contract: CurrentContractDigest()}
	got := ContractIncompatibility(identity)
	if got.ReasonCode != "runtime_capabilities_incompatible" || !errors.Is(got, ErrUnsupportedRuntime) {
		t.Fatalf("contract=%+v", got)
	}
}

func TestRoleCompatibilitySeparatesObservationAndSecurity(t *testing.T) {
	current := ContractDigestForRole(RoleLogin)
	if current == CurrentContractDigest() {
		t.Fatal("auth contract depends on workspace stream/storage")
	}
	for _, role := range []string{RoleWorkspace, RoleLogin} {
		if got := ObserveRuntimeCompatibility(role, AgentProtocolV1, ContractDigestForRole(role), nil); got.State != CompatibilityCompatible {
			t.Fatal(got)
		}
		if got := ObserveRuntimeCompatibility(role, AgentProtocolV1, "", nil); got.State != CompatibilityUnsupported || got.Incompatibility.ReasonCode != "runtime_contract_missing" {
			t.Fatal(got)
		}
	}
	cause := errors.New("inspect unavailable")
	if got := ObserveRuntimeCompatibility(RoleLogin, "", "", cause); got.State != CompatibilityUnknown || !errors.Is(got.Cause, cause) || got.Incompatibility != nil {
		t.Fatal(got)
	}
	profile := &ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: "verified", User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin", Locale: "C.UTF-8"}
	identity := AgentIdentity{Role: RoleLogin, Protocol: AgentProtocolV1, Contract: current, Capabilities: CapabilitiesForRole(RoleLogin), VTProfile: VTProfileV1, ProcessProfile: profile}
	if !identity.SupportsCurrentContract() {
		t.Fatal("auth role requires unrelated workspace output capabilities")
	}
	profile.UID = 0
	if identity.SupportsCurrentContract() {
		t.Fatal("role contract waived common process security")
	}
}
