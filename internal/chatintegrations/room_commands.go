package chatintegrations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func StateLabel(state string) string {
	switch state {
	case conversation.OperationNoop:
		return "No running turn"
	case string(conversation.StatusProvisioning):
		return "Preparing sandbox"
	case "":
		return "Unknown"
	}
	label := strings.NewReplacer("_", " ", "-", " ").Replace(state)
	first, width := utf8.DecodeRuneInString(label)
	return string(unicode.ToUpper(first)) + label[width:]
}

type CancelTurn struct {
	Role   conversation.Role
	TurnID string
}

func (target CancelTurn) Request(owner, room, key string) conversation.OperationRequestInput {
	return conversation.OperationRequestInput{
		OwnerID: owner, ConversationID: room, IdempotencyKey: key,
		Role: target.Role, Kind: conversation.OperationCancel, ExpectedTurnID: target.TurnID,
	}
}

type HeadlessCloser interface {
	CloseHeadless(context.Context, string, string, string) (terminal.CloseOperation, error)
	AnswerClose(context.Context, string, string, string, string) (terminal.CloseOperation, error)
}

type AuthorizedHeadlessCloser interface {
	HeadlessCloser
	CloseHeadlessAuthorized(context.Context, string, string, string, func(context.Context) error) (terminal.CloseOperation, error)
}

type CloseOperations interface {
	LoadTabClose(context.Context, string) (terminal.CloseOperation, error)
	PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error)
}

type RoomClose struct {
	OwnerID    string
	Closer     HeadlessCloser
	Operations CloseOperations
	Changed    func(string)
}

// Begin presents an existing headless close after a restart and starts a new
// one only if there is no outstanding close for that sandbox.
func (c RoomClose) Begin(ctx context.Context, sessionID, key string) (terminal.CloseOperation, error) {
	return c.BeginAuthorized(ctx, sessionID, key, nil)
}

func (c RoomClose) BeginAuthorized(ctx context.Context, sessionID, key string, authorize func(context.Context) error) (terminal.CloseOperation, error) {
	pending, err := c.Operations.PendingTabCloses(ctx, terminal.CloseFilter{
		OwnerID: c.OwnerID, SessionID: sessionID, Fencing: true,
	})
	if err != nil {
		return terminal.CloseOperation{}, err
	}
	for _, op := range pending {
		if op.TerminalID == "" {
			return op, nil
		}
	}
	var op terminal.CloseOperation
	if authorize != nil {
		closer, ok := c.Closer.(AuthorizedHeadlessCloser)
		if !ok {
			return terminal.CloseOperation{}, terminal.ErrClosePolicyUnavailable
		}
		op, err = closer.CloseHeadlessAuthorized(ctx, c.OwnerID, sessionID, key, authorize)
	} else {
		op, err = c.Closer.CloseHeadless(ctx, c.OwnerID, sessionID, key)
	}
	if c.Changed != nil {
		c.Changed(c.OwnerID)
	}
	return op, err
}

var ErrCloseTargetChanged = errors.New("the room no longer owns the close question")

// Answer verifies the effect still applies to the linked sandbox before using
// the terminal service's durable close question and revision check.
func (c RoomClose) Answer(ctx context.Context, sessionID string, op terminal.CloseOperation, answer terminal.CloseAnswer) (terminal.CloseOperation, error) {
	if sessionID != op.SessionID || op.OwnerID != c.OwnerID || op.TerminalID != "" {
		return terminal.CloseOperation{}, ErrCloseTargetChanged
	}
	result, err := c.Closer.AnswerClose(ctx, c.OwnerID, sessionID, op.ID, string(answer))
	if c.Changed != nil {
		c.Changed(c.OwnerID)
	}
	return result, err
}

type CloseChoice struct {
	Answer terminal.CloseAnswer
	Label  string
}

func CloseQuestion(op terminal.CloseOperation) (string, []CloseChoice) {
	text := "The room has stopped. Keep the sandbox or delete it?"
	if op.InspectionUnavailable || op.Report == nil {
		text += "\n\nPandbox could not inspect the sandbox for local work."
	} else if !op.Report.Clean {
		report := op.Report
		text += fmt.Sprintf("\n\nPandbox found local work or activity. Modified files %d, untracked %d, ignored %d, local commits %d, stashes %d, active executions %d, active file writes %d.",
			len(report.ModifiedFiles), len(report.UntrackedFiles), len(report.IgnoredFiles), len(report.LocalCommits),
			len(report.Stashes), report.ActiveExecutions, report.ActiveFileWrites)
	}
	var offered []CloseChoice
	for _, choice := range []CloseChoice{{terminal.AnswerKeep, "Keep"}, {terminal.AnswerDelete, "Delete"}, {terminal.AnswerDeleteAndRemember, "Delete and remember"}} {
		if slices.Contains(op.Answers, choice.Answer) {
			offered = append(offered, choice)
		}
	}
	return text, offered
}

func FinishRoomClose(ctx context.Context, state terminal.CloseState, unlink func(context.Context) error, stop func()) (string, error) {
	if err := unlink(ctx); err != nil {
		return "", err
	}
	stop()
	if state == terminal.CloseDeleted {
		return "Room closed. The sandbox was deleted.", nil
	}
	return "Room closed. The sandbox was kept.", nil
}

// CancelRefusal describes a confirmed refusal. Retryable outcomes have no notice.
func CancelRefusal(err error, name string, paired bool, closeCommand string) string {
	switch {
	case errors.Is(err, conversation.ErrTurnNotCancelable):
		return "This turn cannot be canceled separately by this Pandbox version. Wait for it to finish, or " + closeCommand + " to apply the Sandbox close policy."
	case errors.Is(err, conversation.ErrTurnChanged):
		return "Not canceled: " + name + " is on another turn now."
	case errors.Is(err, conversation.ErrOperationInProgress):
		return "A cancel of " + name + " is already in progress."
	case errors.Is(err, conversation.ErrTurnUnknown):
		return "Not canceled: Pandbox does not know " + name + "'s current turn yet."
	case errors.Is(err, conversation.ErrStopped):
		if paired {
			return "Not canceled: the pair is stopped."
		}
		return "Not canceled: the conversation is stopped."
	case errors.Is(err, conversation.ErrNotFound):
		if paired {
			return "Not canceled: the pair no longer exists in Pandbox."
		}
		return "Not canceled: the conversation no longer exists in Pandbox."
	case errors.Is(err, conversation.ErrIdempotencyConflict):
		return "Not canceled: this command was already used for a different turn."
	case errors.Is(err, conversation.ErrInvalidInput), errors.Is(err, conversation.ErrUnavailable):
		return "Not canceled: Pandbox refused the request."
	default:
		return "" // an unconfirmed or retryable outcome keeps the frozen request
	}
}

// CancelOutcome reports terminal states of a standalone cancel operation.
func CancelOutcome(state, agent string) string {
	switch state {
	case conversation.OperationCompleted:
		return agent + "'s target turn has ended."
	case conversation.OperationNoop:
		return "Nothing to cancel: " + agent + "'s turn had ended."
	case conversation.OperationFailed:
		return "Cancel failed: " + agent + " did not take it."
	case conversation.OperationUnknown:
		return "Could not confirm cancellation of " + agent + "'s turn."
	default:
		return ""
	}
}

// PreparedProfileStatus explains why a profile cannot be picked before checking integrations.
func PreparedProfileStatus(profile environment.Profile, now time.Time) string {
	admission, release := profile.Admit(now)
	hasPreparedAgent := release != nil &&
		slices.ContainsFunc(agents.All(), func(agent agents.Agent) bool {
			return slices.ContainsFunc(release.Tools, func(tool environment.Tool) bool { return tool.ID == agent.ToolID })
		})
	if hasPreparedAgent {
		return ""
	}
	var parts []string
	if p := profile.Preparation; p != nil {
		parts = append(parts, p.State, p.Stage)
		if p.Percentage != nil {
			parts = append(parts, fmt.Sprintf("%d%%", *p.Percentage))
		}
		if p.Reason != "" {
			parts = append(parts, p.Reason)
		} else {
			parts = append(parts, p.ReasonCode)
		}
		if p.NextAttemptAt != nil {
			parts = append(parts, "Next attempt: "+p.NextAttemptAt.UTC().Format("15:04:05 UTC"))
		}
	}
	parts = append(parts, string(admission.State), admission.ReasonCode, profile.Status, profile.Failure)
	if !slices.ContainsFunc(profile.Definition.Tools, func(t environment.ToolChoice) bool {
		return slices.ContainsFunc(agents.All(), func(agent agents.Agent) bool { return agent.ToolID == t.ID })
	}) {
		parts = append(parts, "Agent CLI missing")
	}
	seen := map[string]bool{"": true}
	var unique []string
	for _, part := range parts {
		if !seen[part] {
			unique = append(unique, part)
			seen[part] = true
		}
	}
	if len(unique) == 0 {
		return "Unavailable"
	}
	return strings.Join(unique, " · ")
}

// SelectionRefusalCode exposes the typed reason shared by chat settings forms.
func SelectionRefusalCode(err error) string {
	var refusal *conversation.SelectionChangeRefusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	if errors.Is(err, conversation.ErrNotFound) || errors.Is(err, conversation.ErrStopped) {
		return "conversation_stopped"
	}
	return ""
}

// ModelChangeRefusal renders the public refusal for a participant selection.
func ModelChangeRefusal(err error, command string) string {
	switch SelectionRefusalCode(err) {
	case "conversation_stopped":
		return "The conversation is no longer active."
	case "conversation_not_active":
		return "The conversation is not active. Send " + command + " when it is ready."
	case "participant_not_found":
		return "The participant is no longer in this conversation."
	case "selection_unsupported":
		return "Changing the model and reasoning effort is available for Codex participants only."
	case "invalid_model", "invalid_effort":
		return "Pandbox does not offer that model and reasoning effort. Send " + command + " to open the current catalog."
	case "selection_stale":
		return "The participant's model or reasoning effort changed after this choice opened. Send " + command + " to open a fresh choice."
	case "participant_turn_running":
		return "The participant is running a turn. Send " + command + " again after the turn ends."
	case "checking_background_work":
		return "Pandbox is checking for background work. Send " + command + " again in a moment."
	case "participant_work_pending", "participant_turn_unknown", "participant_stream_pending":
		return "Pandbox cannot yet confirm that the participant is free of background work. Send " + command + " again when it is ready."
	case "participant_ending", "participant_retiring", "participant_start_unsettled",
		"participant_not_ready", "participant_input_pending", "operation_in_progress":
		return "The participant still has work in progress. Send " + command + " again once it settles."
	default:
		return "Pandbox did not confirm the change. Send " + command + " to read the current selection."
	}
}

// CloseResultText reports the confirmed room close and whether the sandbox was kept.
func CloseResultText(state terminal.CloseState, paired bool) string {
	switch {
	case state == terminal.CloseKept && paired:
		return "Sandbox retained. The pair ended; its conversation stays stopped."
	case state == terminal.CloseKept:
		return "Sandbox retained. The conversation ended and stays stopped."
	case paired:
		return "Sandbox closed. The pair ended."
	default:
		return "Sandbox closed. The conversation ended."
	}
}
