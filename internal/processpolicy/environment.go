// Package processpolicy owns launch policy shared by the JS builder and Go supervisor.
// This policy is deliberately independent of installed runtime identity digests.
package processpolicy

import (
	_ "embed"
	"encoding/json"
)

//go:embed trusted-environment.json
var environmentJSON []byte
var trustedEnvironment = func() map[string]string {
	var names map[string]string
	if err := json.Unmarshal(environmentJSON, &names); err != nil {
		panic(err)
	}
	return names
}()

func Allows(name, mode string) bool {
	scope := trustedEnvironment[name]
	return scope == "any" || scope == mode
}
