package docker

import (
	"context"
	"log/slog"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// The Docker client exposes errdefs classes; it does not preserve raw HTTP
// status on its internal httpError. Do not infer a status or export its text.
func dockerErrorAttrs(err error) []slog.Attr {
	class := "unclassified"
	switch {
	case errdefs.IsNotFound(err):
		class = "not_found"
	case errdefs.IsPermissionDenied(err):
		class = "permission_denied"
	case errdefs.IsUnauthorized(err):
		class = "unauthenticated"
	case errdefs.IsUnavailable(err):
		class = "unavailable"
	case errdefs.IsConflict(err):
		class = "conflict"
	case errdefs.IsInvalidArgument(err):
		class = "invalid_argument"
	case errdefs.IsInternal(err):
		class = "internal"
	case errdefs.IsDeadlineExceeded(err):
		class = "deadline_exceeded"
	case errdefs.IsCanceled(err):
		class = "canceled"
	}
	return []slog.Attr{slog.String("docker_error_class", class)}
}
func sandboxMismatchAttrs(actual, expected appRuntime.Sandbox) []slog.Attr {
	return []slog.Attr{slog.Bool("image_mismatch", expected.ImageID != "" && actual.ImageID != expected.ImageID), slog.Bool("session_mismatch", actual.SessionID != expected.SessionID), slog.Bool("role_mismatch", normalizedRole(actual.Role) != normalizedRole(expected.Role)), slog.Bool("operation_mismatch", expected.OperationID != "" && actual.OperationID != expected.OperationID), slog.Bool("step_mismatch", expected.StepID != "" && actual.StepID != expected.StepID), slog.Bool("spec_mismatch", expected.SpecFingerprint != "" && actual.SpecFingerprint != expected.SpecFingerprint)}
}
func helloMismatchAttrs(actual appRuntime.AgentIdentity, expected appRuntime.Sandbox, installation string) []slog.Attr {
	return []slog.Attr{slog.Bool("hello_installation_mismatch", actual.InstallationID != installation), slog.Bool("hello_session_mismatch", actual.SessionID != expected.SessionID), slog.Bool("hello_role_mismatch", actual.Role != expected.Role), slog.Bool("hello_incarnation_missing", actual.Incarnation == ""), slog.Bool("hello_incarnation_mismatch", expected.RuntimeIncarnation != "" && actual.Incarnation != expected.RuntimeIncarnation), slog.Bool("hello_protocol_mismatch", actual.Protocol != appRuntime.AgentProtocolV1), slog.Bool("hello_contract_mismatch", actual.Contract != appRuntime.ContractDigestForRole(actual.Role))}
}
func safeAuthorityCode(code string) string {
	switch code {
	case "invalid_authority", "stale_manager", "stale_generation", "stale_runtime", "stale_runtime_incarnation", "runtime_identity_mismatch", "invalid_request", "unauthorized", "runtime_stopping", "internal_error":
		return code
	default:
		return "unrecognized_code"
	}
}

type dockerObservationKey struct{}
type dockerObservation struct {
	status    int
	coalesced bool
}

func observeDocker(ctx context.Context) (context.Context, *dockerObservation) {
	observation := &dockerObservation{}
	if ctx == nil {
		return nil, observation
	}
	observation.coalesced = diagnostics.HasFailureObserver(ctx)
	if parent, ok := ctx.Value(dockerObservationKey{}).(*dockerObservation); ok {
		observation.coalesced = observation.coalesced || parent.coalesced
	}
	return context.WithValue(ctx, dockerObservationKey{}, observation), observation
}
func (o *dockerObservation) attrs() []slog.Attr {
	if o.status == 0 {
		return nil
	}
	return []slog.Attr{slog.Int("docker_http_status", o.status)}
}
