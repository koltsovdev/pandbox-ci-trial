package installation

import (
	"context"
	"errors"
)

// Why Ensure refused a sandbox, as its reason code in the log.
const (
	outputSpaceUnavailable = "output_space_unavailable" // neither free space nor a neighbor gave the smallest grant
	outputStateUnread      = "output_state_unread"      // the sandbox's own output storage could not be confirmed
)

// outputRefusal is the error of an Ensure that got no grant.
type outputRefusal struct {
	code  string
	cause error
}

func refuseOutput(ctx context.Context, code string, cause error) error {
	if cause == nil {
		cause = errors.New("the sandbox has no output storage")
	}
	if ctx.Err() == nil && (errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled)) {
		// Only a command to a sandbox ran out of its own time. The cause
		// must not pass for the end of the request.
		cause = errors.New(cause.Error())
	}
	return &outputRefusal{code: code, cause: cause}
}

func (e *outputRefusal) Error() string {
	return "execution output allocation unavailable: " + e.cause.Error()
}
func (e *outputRefusal) Unwrap() error                { return e.cause }
func (e *outputRefusal) DiagnosticReasonCode() string { return e.code }
