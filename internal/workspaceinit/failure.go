package workspaceinit

import (
	"errors"
	"regexp"
)

// The initializer crosses a process boundary. Only these stable exit codes
// carry failure information to the manager. Older versions use exit 1.
const (
	cloneFailed    = 40
	checkoutFailed = 41
	receiptFailed  = 42
	publishFailed  = 43
	// Why the clone failed, when Git says it; otherwise cloneFailed.
	serverUnreachable   = 44
	downloadInterrupted = 45
	accessDenied        = 46
	branchMissing       = 47
)

// cloneReasons recognize Git's messages in the C locale. The first match wins:
// a request refused during the download is a refusal, not an interruption.
var cloneReasons = []struct {
	code    int
	message *regexp.Regexp
}{
	{accessDenied, regexp.MustCompile(`returned error: 40[134]\b|Authentication failed|Access denied|could not read (Username|Password)|repository '.*' not found`)},
	{branchMissing, regexp.MustCompile(`Remote branch .* not found`)},
	{downloadInterrupted, regexp.MustCompile(`RPC failed|early EOF|unexpected disconnect|hung up unexpectedly`)},
	{serverUnreachable, regexp.MustCompile(`Could not resolve|Failed to connect|timed out|Connection (refused|reset)|Empty reply from server|gnutls_handshake\(\) failed|returned error: 5\d\d\b`)},
}

func cloneExitCode(stderr []byte) int {
	for _, reason := range cloneReasons {
		if reason.message.Match(stderr) {
			return reason.code
		}
	}
	return cloneFailed
}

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
	cloneFailed:    {"repository_clone_failed", "Git could not clone the repository. Create the sandbox again. If it fails again, check access to the repository and its default branch."},
	checkoutFailed: {"repository_checkout_failed", "Could not verify the checked-out commit or repository origin."},
	receiptFailed:  {"repository_receipt_failed", "Could not save the repository initialization record."},
	publishFailed:  {"repository_publish_failed", "Could not move the prepared repository into the workspace."},

	serverUnreachable:   {"repository_server_unreachable", "The Git server could not be reached or returned an error. Create the sandbox again."},
	downloadInterrupted: {"repository_download_interrupted", "The repository download was interrupted. Create the sandbox again."},
	accessDenied:        {"repository_access_denied", "The repository was not found or access to it was denied. Check that the connected account can open it."},
	branchMissing:       {"repository_branch_missing", "The repository is empty or its default branch does not exist. Push a commit to the default branch."},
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
