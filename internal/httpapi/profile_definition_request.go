package httpapi

import (
	"encoding/json"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// profileDefinitionRequest decodes a profile definition and accepts the
// retired admission_policy field (#1318) from older clients. Its value is
// discarded: admission has a single policy. Every other unknown field is still
// rejected by the strict request decoder.
type profileDefinitionRequest struct {
	environment.Definition
	RetiredAdmissionPolicy json.RawMessage `json:"admission_policy,omitempty"`
}
