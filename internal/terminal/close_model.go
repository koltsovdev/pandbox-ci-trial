package terminal

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

type CloseState string
type CloseAnswer string

const (
	// CloseStopping: the sandbox's open conversation is being stopped; the
	// close goes on (closing) once its end is confirmed.
	CloseStopping           CloseState  = "stopping"
	CloseClosing            CloseState  = "closing"
	CloseClosed             CloseState  = "closed"
	CloseQuestion           CloseState  = "question"
	CloseKept               CloseState  = "kept"
	CloseDeleting           CloseState  = "deleting"
	CloseDeleted            CloseState  = "deleted"
	CloseFailed             CloseState  = "failed"
	AnswerDelete            CloseAnswer = "delete"
	AnswerKeep              CloseAnswer = "keep"
	AnswerDeleteAndRemember CloseAnswer = "delete_and_remember"
	CloseKeyLimit                       = 256
	closeInspectionTimeout              = 10 * time.Second
	closeRecoveryTimeout                = 15 * time.Second
	closeRecoveryInterval               = 5 * time.Second
)

var (
	ErrInvalidCloseRequest    = errors.New("invalid close request")
	ErrHeadlessCloseRequired  = errors.New("session close requires a headless sandbox")
	ErrClosePolicyUnavailable = errors.New("close policy is unavailable")
)

type CloseOperation struct {
	PreferenceRevision    int64                `bson:"preference_revision" json:"-"`
	ID                    string               `bson:"_id" json:"operation_id"`
	OwnerID               string               `bson:"owner_id" json:"-"`
	SessionID             string               `bson:"session_id" json:"session_id"`
	TerminalID            string               `bson:"terminal_id" json:"terminal_id,omitempty"`
	Key                   string               `bson:"key" json:"-"`
	Force                 bool                 `bson:"force" json:"-"`
	Last                  bool                 `bson:"last" json:"-"`
	State                 CloseState           `bson:"state" json:"state"`
	Question              string               `bson:"question,omitempty" json:"question,omitempty"`
	Answers               []CloseAnswer        `bson:"answers,omitempty" json:"answers,omitempty"`
	Report                *session.CloseReport `bson:"close_check,omitempty" json:"close_check,omitempty"`
	InspectionUnavailable bool                 `bson:"inspection_unavailable" json:"inspection_unavailable"`
	Answer                CloseAnswer          `bson:"answer,omitempty" json:"answer,omitempty"`
	CreatedAt             time.Time            `bson:"created_at" json:"-"`
}

// CloseFilter selects pending closes; Fencing adds those that fence new
// conversations without being pending (the close admission fence):
// one waiting for its answer and one whose sandbox is deleted.
type CloseFilter struct {
	OwnerID, SessionID string
	Fencing            bool
}

type CloseRepository interface {
	LoadTabClose(context.Context, string) (CloseOperation, error)
	SaveTabClose(context.Context, CloseOperation) error
}

type PendingCloseRepository interface {
	PendingTabCloses(context.Context, CloseFilter) ([]CloseOperation, error)
}

type ClosePreferences interface {
	DeleteOnLastTab(context.Context, string) (bool, error)
	ClosePreferenceRevision(context.Context, string) (int64, error)
	RememberClose(context.Context, string, int64) error
}

func (a CloseAnswer) valid() bool {
	return a == AnswerKeep || a == AnswerDelete || a == AnswerDeleteAndRemember
}

func (s CloseState) Pending() bool {
	return s == CloseStopping || s == CloseClosing || s == CloseDeleting
}

// fencesConversations: while a close is in this state, no new conversation
// claims its sandbox; kept, closed and failed lift the fence.
// Deleted keeps it: a create that read its sandbox before the deletion
// finished must not claim it afterwards.
func (s CloseState) fencesConversations() bool {
	return s.Pending() || s == CloseQuestion || s == CloseDeleted
}

// WithClosePolicy binds the immutable policy dependency before recovery starts.
func WithClosePolicy(preferences ClosePreferences) Option {
	return func(service *Service) { service.closePolicy = preferences }
}
