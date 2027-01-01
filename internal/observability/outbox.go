package observability

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"

	"github.com/koltsovdev/pandbox/gelftransport"
)

//go:embed v1-gelf-schema.json
var gelfRegistry []byte

// GELFFieldTypes returns a copy of the compiled registry: each accepted
// "_field" and its JSON type. Tests check log records against it without
// reading the source tree, so compiled test binaries run anywhere.
func GELFFieldTypes() (map[string]string, error) {
	var registry map[string]string
	err := json.Unmarshal(gelfRegistry, &registry)
	return registry, err
}

// GELFValueMatches reports whether a value decoded by encoding/json has the
// registered JSON type of its field. An empty type (an unknown field), null
// and objects never match.
func GELFValueMatches(kind string, value any) bool {
	switch value.(type) {
	case string:
		return kind == "string"
	case float64:
		return kind == "number"
	case bool:
		return kind == "boolean"
	case []any:
		return kind == "array"
	}
	return false
}

var gelfFields = gelftransport.NewFieldGuard(gelfRegistry, func(key string, dropped uint64) {
	fmt.Fprintf(os.Stderr, "[GELF] dropped field: key=%q dropped_fields=%d\n", key, dropped)
})

type httpOutbox = gelftransport.Outbox

const installationOutboxBytes = gelftransport.InstallationOutboxBytes

var ErrDiagnosticCapacity = gelftransport.ErrDiagnosticCapacity
var newHTTPOutbox = gelftransport.NewHTTPOutbox
