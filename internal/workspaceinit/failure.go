package workspaceinit

import "errors"

// The initializer crosses a process boundary. Only these stable exit codes
// carry failure information to the manager. Older versions use exit 1.
const (
	cloneFailed    = 40
	checkoutFailed = 41
	receiptFailed  = 42
	publishFailed  = 43
)

type initError struct {
	code  int
	cause error
}

func (e *initError) Error() string { return e.cause.Error() }
func (e *initError) Unwrap() error { return e.cause }

func ExitCode(err error) int {
	var failure *initError
	if errors.As(err, &failure) {
		return failure.code
	}
	return 1
}

type Failure struct {
	Code    string
	Message string
}

const (
	payloadExited    = "payload_exited"
	deadlineExceeded = "deadline_exceeded"
)

// exitFailures maps each initializer exit code to its failure category and
// the message shown to the owner. Other codes are a generic failure.
var exitFailures = map[int]Failure{
	cloneFailed:    {"repository_clone_failed", "Git could not clone the repository. Check repository access and that its default branch exists."},
	checkoutFailed: {"repository_checkout_failed", "Could not verify the checked-out commit or repository origin."},
	receiptFailed:  {"repository_receipt_failed", "Could not save the repository initialization record."},
	publishFailed:  {"repository_publish_failed", "Could not move the prepared repository into the workspace."},
}

// ClassifyFailure trusts exit codes only for completed payloads.
func ClassifyFailure(reason string, exit *int) Failure {
	if reason == deadlineExceeded {
		return Failure{"repository_initialization_timeout", "Repository initialization timed out."}
	}
	if reason == payloadExited && exit != nil {
		if failure, ok := exitFailures[*exit]; ok {
			return failure
		}
	}
	return Failure{"repository_initialization_failed", "Repository initialization failed."}
}
