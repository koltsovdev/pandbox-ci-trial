package observability

import (
	_ "embed"
	"fmt"
	"os"

	"github.com/koltsovdev/pandbox/gelftransport"
)

//go:embed v1-gelf-schema.json
var gelfRegistry []byte

var gelfFields = gelftransport.NewFieldGuard(gelfRegistry, func(key string, dropped uint64) {
	fmt.Fprintf(os.Stderr, "[GELF] dropped field: key=%q dropped_fields=%d\n", key, dropped)
})

type httpOutbox = gelftransport.Outbox

const installationOutboxBytes = gelftransport.InstallationOutboxBytes

var ErrDiagnosticCapacity = gelftransport.ErrDiagnosticCapacity
var newHTTPOutbox = gelftransport.NewHTTPOutbox
