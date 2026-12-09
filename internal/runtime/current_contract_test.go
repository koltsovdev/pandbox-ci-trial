package runtime

import (
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestRuntimeImageCarriesDerivedCurrentContract(t *testing.T) {
	dockerfile, err := os.ReadFile("../../images/sandbox-base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerfile), `io.pandbox.runtime.contract="`+CurrentContractDigest()+`"`) {
		t.Fatal("runtime image contract label does not match canonical contract bytes")
	}
	if !strings.Contains(string(dockerfile), `io.pandbox.runtime.auth-owner-contract="`+ContractDigestForRole(RoleLogin)+`"`) {
		t.Fatal("auth role image label differs from canonical definitions")
	}
	identity := AgentIdentity{Protocol: AgentProtocolV1, Contract: "9"}
	if identity.SupportsCurrentContract() {
		t.Fatal("historical build alone accepted as current contract")
	}
}

func TestCommonProcessPolicyPreservesDeployedWorkspaceContract(t *testing.T) {
	if safeProcessContract.Version == 1 {
		if got := fmt.Sprintf("%x", sha256.Sum256(processContractJSON)); got != "f425ee0039bb7da69cb011548c1959c61b1833a7a80d3812e1cb6fe890e16e97" {
			t.Fatal("process_spec_v1 semantics are immutable; version the process contract before changing security policy")
		}
	}
	if !slices.Contains(CurrentCapabilities(), fmt.Sprintf("process_spec_v%d", safeProcessContract.Version)) {
		t.Fatal("workspace must reference the current process security version")
	}
}
