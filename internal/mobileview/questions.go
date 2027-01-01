package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// QuestionList preserves the service's order. Each group is always an array.
type QuestionList struct {
	AnswerMaxChars int        `json:"answer_max_chars"`
	ServerTime     string     `json:"server_time"`
	Pending        []Question `json:"pending"`
	Open           []Question `json:"open"`
	Closed         []Question `json:"closed"`
	Merges         []Question `json:"merges"`
}

// Question is the device allowlist for a form, an outcome or a merge card.
// In particular, the answer's internal message id is not a navigation target.
type Question struct {
	Action         *QuestionAction  `json:"action,omitempty"`
	LastAction     *QuestionAction  `json:"last_action,omitempty"`
	Number         int64            `json:"number"`
	Question       string           `json:"question"`
	Context        string           `json:"context,omitempty"`
	Problem        string           `json:"problem,omitempty"`
	Options        []QuestionOption `json:"options,omitempty"`
	Recommended    int              `json:"recommended,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	BlocksTask     bool             `json:"blocks_task"`
	Details        string           `json:"details,omitempty"`
	Images         []QuestionImage  `json:"images,omitempty"`
	State          string           `json:"state"`
	AskedAt        time.Time        `json:"asked_at"`
	ClosedAt       *time.Time       `json:"closed_at,omitempty"`
	Choice         int              `json:"choice,omitempty"`
	ChoiceLabel    string           `json:"choice_label,omitempty"`
	Answer         string           `json:"answer,omitempty"`
	CloseReason    string           `json:"close_reason,omitempty"`
	MessageState   string           `json:"message_state,omitempty"`
	ConversationID string           `json:"conversation_id"`
	SessionID      string           `json:"session_id"`
	Sandbox        *QuestionSandbox `json:"sandbox,omitempty"`
	Repository     string           `json:"repository,omitempty"`
	Merge          *MergeRequest    `json:"merge,omitempty"`
}

type QuestionAction struct {
	Decision       string `json:"action,omitempty"`
	SHA            string `json:"sha,omitempty"`
	TargetBranch   string `json:"target_branch,omitempty"`
	ID             string `json:"action_id,omitempty"`
	Kind           string `json:"kind"`
	ConversationID string `json:"conversation_id"`
	Number         int64  `json:"number"`
	State          string `json:"state"`
	Choice         int    `json:"choice,omitempty"`
	ChoiceLabel    string `json:"choice_label,omitempty"`
	Text           string `json:"text,omitempty"`
	ReasonCode     string `json:"reason_code,omitempty"`
	Reason         string `json:"reason,omitempty"`
	WaitingSince   string `json:"waiting_since,omitempty"`
	UndoUntil      string `json:"undo_until,omitempty"`
	CanUndo        bool   `json:"can_undo"`
}

func FromQuestionAction(a *conversation.QuestionAction) *QuestionAction {
	if a == nil {
		return nil
	}
	return &QuestionAction{Decision: a.Decision, SHA: a.SHA, TargetBranch: a.TargetBranch, ID: a.ID, Kind: a.Kind, ConversationID: a.ConversationID, Number: a.Number, State: a.State,
		Choice: a.Choice, ChoiceLabel: a.ChoiceLabel, Text: a.Text, ReasonCode: a.ReasonCode, Reason: a.Reason, WaitingSince: a.WaitingSince, UndoUntil: a.UndoUntil, CanUndo: a.CanUndo}
}

type QuestionOption struct {
	Label       string  `json:"label"`
	Pros        string  `json:"pros"`
	Cons        string  `json:"cons"`
	EffortHours float64 `json:"effort_hours"`
}

type QuestionImage struct {
	Caption string `json:"caption"`
	Type    string `json:"type"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Size    int64  `json:"size"`
}

type QuestionSandbox struct {
	Name           string `json:"name"`
	ColorKey       string `json:"color_key"`
	PaletteVersion int    `json:"palette_version"`
	Background     string `json:"background"`
	Foreground     string `json:"foreground"`
}

type MergeRequest struct {
	Host         string `json:"host,omitempty"`
	MergeMethod  string `json:"merge_method,omitempty"`
	Project      string `json:"project"`
	IID          int    `json:"iid"`
	URL          string `json:"url"`
	Done         string `json:"done"`
	Checked      string `json:"checked"`
	Attention    string `json:"attention"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	SHA          string `json:"sha"`
	Files        int    `json:"files"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	CanDecide    bool   `json:"can_decide"`
	// The checkbox of the card: whether it has one, and whether it is on.
	CanDeleteBranch bool           `json:"can_delete_branch"`
	DeleteBranch    bool           `json:"delete_branch"`
	Pipeline        *MergePipeline `json:"pipeline,omitempty"`
}

type MergePipeline struct {
	ID             int64      `json:"id"`
	URL            string     `json:"url"`
	Status         string     `json:"status"`
	Seconds        int        `json:"seconds"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	OptionalFailed int        `json:"optional_failed,omitempty"`
}

func FromQuestions(list conversation.QuestionList) QuestionList {
	return QuestionList{AnswerMaxChars: list.AnswerMaxChars, ServerTime: list.ServerTime,
		Pending: questions(list.Pending), Open: questions(list.Open), Closed: questions(list.Closed), Merges: questions(list.Merges)}
}

func questions(values []conversation.QuestionView) []Question {
	out := make([]Question, len(values))
	for i, v := range values {
		q := v.Question
		card := Question{Action: FromQuestionAction(v.Action), LastAction: FromQuestionAction(v.LastAction), Number: q.Number, Question: q.Question, Context: q.Context, Problem: q.Problem, Recommended: q.Recommended,
			Reason: q.Reason, BlocksTask: q.BlocksTask, Details: q.Details, State: q.State, AskedAt: q.AskedAt, ClosedAt: q.ClosedAt,
			Choice: q.Choice, ChoiceLabel: q.ChoiceLabel, Answer: q.Answer, CloseReason: q.CloseReason, MessageState: v.MessageState,
			ConversationID: v.ConversationID, SessionID: v.SessionID, Repository: v.Repository}
		for _, o := range q.Options {
			card.Options = append(card.Options, QuestionOption{Label: o.Label, Pros: o.Pros, Cons: o.Cons, EffortHours: o.EffortHours})
		}
		for _, image := range q.Images {
			card.Images = append(card.Images, QuestionImage{Caption: image.Caption, Type: image.Type, Width: image.Width, Height: image.Height, Size: image.Size})
		}
		if s := v.Sandbox; s != nil {
			card.Sandbox = &QuestionSandbox{Name: s.Name, ColorKey: s.ColorKey, PaletteVersion: s.PaletteVersion, Background: s.Background, Foreground: s.Foreground}
		}
		if m := v.Merge; m != nil {
			card.Merge = &MergeRequest{Host: m.Host, MergeMethod: m.MergeMethod, IID: m.IID, URL: m.URL, Done: m.Done, Checked: m.Checked, Attention: m.Attention,
				SourceBranch: m.SourceBranch, TargetBranch: m.TargetBranch, SHA: m.SHA, Files: m.Files, Additions: m.Additions, Deletions: m.Deletions, CanDecide: m.CanDecide,
				Project: m.Project, CanDeleteBranch: m.CanDeleteBranch, DeleteBranch: m.DeleteBranch}
			if p := m.Pipeline; p != nil {
				card.Merge.Pipeline = &MergePipeline{ID: p.ID, URL: p.URL, Status: p.Status, Seconds: p.Seconds, FinishedAt: p.FinishedAt, OptionalFailed: p.OptionalFailed}
			}
		}
		out[i] = card
	}
	return out
}
