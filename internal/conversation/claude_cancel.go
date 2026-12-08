package conversation

import (
	"encoding/json"
	"regexp"
)

// The Claude side of a cancel: the interrupt control request,
// the messages it names and its answer. The operation's lifecycle is the
// providers' common one (cancel.go).

// claudeCancelRequestPrefix starts the request ID of a cancel's interrupt;
// the operation's ID follows, so the answer finds its operation.
const claudeCancelRequestPrefix = "cancel-"

// claudeInterruptNamesLimit is how many messages an interrupt may name: the
// CLI reads one to eight valid UUIDs as its selector and anything else as
// none, which stops whatever turn runs (probe interrupt_selector_validity).
const claudeInterruptNamesLimit = 8

// claudeInterrupt is the control request of a cancel: an
// interrupt for the turn that answers to names, the messages of the latest
// turn a message of V1's opened in the process (for_user_message_uuids).
// The CLI stops the turn under way when it is that turn or one the CLI
// started on its own since, spares the turn of a later message and answers
// idle with none (probes cancel_turn_of_its_own, late_interrupt).
func claudeInterrupt(requestID string, names []string) []byte {
	data, _ := json.Marshal(map[string]any{"type": "control_request", "request_id": requestID,
		"request": map[string]any{"subtype": "interrupt", "for_user_message_uuids": names}})
	return append(data, '\n')
}

// interruptNames are the first messages of a turn that an interrupt can
// name: valid UUIDs only, at most claudeInterruptNamesLimit. The CLI reads
// any other selector as none and stops the turn that runs, whatever it is
// (probe interrupt_selector_validity).
func interruptNames(messages []string) []string {
	var names []string
	for _, id := range messages {
		if len(names) < claudeInterruptNamesLimit && uuidPattern.MatchString(id) {
			names = append(names, id)
		}
	}
	return names
}

// uuidPattern is the form of a message ID the Claude CLI takes as a UUID.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// claudeNames are the messages an interrupt of the running Claude turn
// names (InterruptNames): those of the latest turn of the current process
// that a message of V1's opened, which the turns the CLI started on its
// own since answer to as well. Older saved turns have only their own messages. None: nothing names the turn (a
// turn the CLI started on its own in a process that has run no turn for a
// message of V1's).
func (a *Participant) claudeNames() []string {
	if len(a.InterruptNames) > 0 {
		return a.InterruptNames
	}
	return interruptNames(a.TurnMessages)
}

// claudeOperationAnswered applies a Claude control response to a cancel's
// interrupt (matched by generation, execution and request ID, also after a
// Manager restart): what the CLI did with the turn (stopped, spared, idle),
// a success that does not say (accepted: a CLI that does not read the
// selector), an error, whose effect is not known (answerError); anything
// else is unreadable.
func (r *runner) claudeOperationAnswered(role Role, control *controlObservation) {
	o := r.sentOperation(role, func(request OperationRequest) bool {
		return request.RequestID != "" && request.RequestID == control.RequestID
	})
	if o == nil {
		return
	}
	answer := &OperationAnswer{Outcome: answerUnreadable, At: r.now()}
	switch {
	case control.Subtype == "error":
		answer.Outcome, answer.Message = answerError, control.Error
	case control.Subtype != "success":
	case control.Turn == "":
		answer.Outcome = answerAccepted
	case control.Turn == answerStopped || control.Turn == answerSpared || control.Turn == answerIdle:
		answer.Outcome = control.Turn
	}
	r.operationAnswered(o, answer)
}
