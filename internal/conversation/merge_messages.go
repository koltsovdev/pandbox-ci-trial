package conversation

import (
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

// mergeMessage is the owner's when it has a choice, and V1's otherwise: then
// update says what outcome tells the agent.
type mergeMessage struct {
	choice        *MergeChoice
	earlierCommit bool // the choice was about a previous commit
	update        *MessageUpdate
	outcome       string
	settle        func()
}

// tellMergeRequest admits a message to the agent and, in the same save, what
// settle changes. key names the outcome: repeating it after an unconfirmed
// save never tells it twice.
func (r *runner) tellMergeRequest(request MergeRequest, key string, message mergeMessage) error {
	key = mergeMessageKey(request.Number, key)
	if a := request.Action; a.Active() {
		// The watch confirmed the requested effect. Record the final action
		// together with the one message and the observed outcome.
		key = a.messageKey()
		settle := message.settle
		message.settle = func() {
			r.finishAction(*a, AnswerExecuted, "")
			settle()
		}
	} else if request.UnseenFailure {
		// The watch ended before the failed decision could reappear on
		// an open card. Keep its comment with the terminal observation.
		settle := message.settle
		message.settle = func() {
			r.closeDecision(request, QuestionWithdrawn, request.Action.ReasonCode)
			settle()
		}
	}
	return r.admitMergeMessage(request, key, mergeMessageFingerprint(key), message)
}

func mergeMessageKey(number int64, outcome string) string {
	return fmt.Sprintf("merge:%d:%s", number, outcome)
}

func mergeMessageFingerprint(key string) string {
	return messageFingerprint(Primary, "merge", key, nil)
}

// admitMergeMessage writes to the agent. The text does not quote the title of
// the merge request: anybody could have written it, and it would stand under
// the user's name.
func (r *runner) admitMergeMessage(request MergeRequest, key, fingerprint string, message mergeMessage) error {
	label := "Update from Pandbox, not from the user:"
	if message.choice != nil {
		label = questionAnswerLabel
	}
	_, err := r.sendWithAdmission(SendRequest{To: Primary, Text: fmt.Sprintf("%s\n#%d %s → %s", label, request.Number, request.reference(), message.outcome),
		Delivery: DeliverySteer, FromWeb: message.choice != nil, IdempotencyKey: key, question: request.Number, about: message.about(request)}, fingerprint,
		func(payload MessagePayload) (Message, error) {
			// As for an answer: the message would fail at once.
			if r.admissionRecoveryRequired(Primary) {
				return Message{}, ErrUnavailable
			}
			return r.admitWith(payload, message.settle)
		})
	return err
}

// pipelineReport is the result of a finished pipeline for the agent.
func (m MergeRequest) pipelineReport(pipeline mergerequest.Pipeline) string {
	name := "checks"
	if m.Host != githubHost {
		name = fmt.Sprintf("pipeline #%d", pipeline.ID)
		if m.Stage == MergeMerged {
			name = fmt.Sprintf("the pipeline of %s #%d", m.TargetBranch, pipeline.ID)
		}
	}
	text := name + " " + map[string]string{mergerequest.StatusSuccess: "passed", mergerequest.StatusFailed: "failed", mergerequest.StatusCanceled: "was canceled",
		mergerequest.StatusSkipped: "was skipped", mergerequest.StatusManual: "finished with manual jobs left"}[pipeline.Status]
	if pipeline.Duration > 0 {
		text += fmt.Sprintf(" after %d min", max(1, int(pipeline.Duration.Round(time.Minute)/time.Minute)))
	}
	text += "."
	list := func(title string, names []string) {
		if len(names) != 0 {
			text += " " + title + ": " + strings.Join(names, ", ") + "."
		}
	}
	for _, group := range []struct{ status, title string }{{mergerequest.StatusSuccess, "Stages passed"}, {mergerequest.StatusFailed, "Stages failed"},
		{mergerequest.StatusManual, "Manual stages"}, {mergerequest.StatusSkipped, "Stages not run"}} {
		var names []string
		for _, stage := range pipeline.Stages {
			if stage.Status == group.status {
				names = append(names, stage.Name)
			}
		}
		list(group.title, names)
	}
	list("Failed jobs", pipeline.FailedJobs)
	list("Failed optional jobs", pipeline.OptionalFailedJobs)
	return text + " " + pipeline.URL
}
