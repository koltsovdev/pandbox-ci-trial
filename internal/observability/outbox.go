package observability

import "github.com/koltsovdev/pandbox/gelftransport"

type httpOutbox = gelftransport.Outbox

const installationOutboxBytes = gelftransport.InstallationOutboxBytes

var ErrDiagnosticCapacity = gelftransport.ErrDiagnosticCapacity
var newHTTPOutbox = gelftransport.NewHTTPOutbox
