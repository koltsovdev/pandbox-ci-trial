package runtime

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
)

//go:embed auth-owner-contract.json
var authOwnerContractJSON []byte

func ContractDigestForRole(role string) string {
	if role != RoleLogin {
		return CurrentContractDigest()
	}
	sum := sha256.Sum256(append(append([]byte(nil), processContractJSON...), authOwnerContractJSON...))
	return hex.EncodeToString(sum[:])
}
func CapabilitiesForRole(role string) []string {
	if role != RoleLogin {
		return CurrentCapabilities()
	}
	var c struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(authOwnerContractJSON, &c); err != nil {
		panic(err)
	}
	return c.Capabilities
}
