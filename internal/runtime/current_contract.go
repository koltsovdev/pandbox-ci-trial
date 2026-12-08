package runtime

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
)

// The digest is generated from the current behavioral contract, never assigned
// by hand. Resource incarnation, image identity and operation fences are separate.
//
//go:embed current-contract.json
var currentContractJSON []byte

//go:embed process-contract.json
var processContractJSON []byte

var safeProcessContract = func() ProcessProfile {
	var p ProcessProfile
	if err := json.Unmarshal(processContractJSON, &p); err != nil {
		panic(err)
	}
	return p
}()
var currentContractDigest = func() string {
	sum := sha256.Sum256(currentContractJSON)
	return hex.EncodeToString(sum[:])
}()

func CurrentContractDigest() string { return currentContractDigest }
func CurrentCapabilities() []string {
	var c struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(currentContractJSON, &c); err != nil {
		panic(err)
	}
	return c.Capabilities
}
func (i AgentIdentity) hasCurrentCapabilities() bool {
	for _, capability := range CapabilitiesForRole(i.Role) {
		if !i.HasCapability(capability) {
			return false
		}
	}
	return true
}
