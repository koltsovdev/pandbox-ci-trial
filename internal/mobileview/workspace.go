package mobileview

import (
	"crypto/sha256"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Bounds of the workspace stream cards. Every field of variable length is
// bounded, so a card, encoded with its frame envelope and with every byte
// escaped, stays well below the stream's frame limit.
const (
	// CardTitleBytes and CardRecapBytes cut free text at a rune boundary;
	// the card says it was cut, and the full text is read with the session.
	CardTitleBytes = 512
	CardRecapBytes = 2 << 10
	// CardNameBytes bounds a display or profile name, cut the same way.
	CardNameBytes = 256
	// CardLabelBytes bounds the display identity colours and the agent
	// selection, which are short catalog values. Like an identifier, such a
	// value is never cut: a longer one is left out.
	CardLabelBytes = 128
	// CardIDBytes bounds an identifier. An identifier is never cut: a
	// longer one is left out, and a resource whose own id is longer is not
	// sent at all.
	CardIDBytes = 256
	// A session lists one conversation. Increasing the domain limit beyond
	// the frame budget must fail compilation rather than hide invalidations.
	CardOpenQuestions      = 16
	_                 uint = CardOpenQuestions - conversation.MaxOpenCards
)

// VoiceStatus reports the recording limit even when no OpenAI key is saved.
type VoiceStatus struct {
	Available  bool `json:"available"`
	MaxSeconds int  `json:"max_seconds"`
}

// SessionCard is the form in which a session reaches a device in the
// workspace stream: the session list row. It is its own allowlist, smaller
// than Session; the details are read with GET /v1/sessions/{id}.
type SessionCard struct {
	ID             string `json:"id"`
	Title          string `json:"title,omitempty"`
	DisplayTitle   string `json:"display_title"`
	CanRename      bool   `json:"can_rename,omitempty"`
	TitleTruncated bool   `json:"title_truncated,omitempty"`
	Status         string `json:"status"`
	LaunchMode     string `json:"launch_mode"`
	SessionMode    string `json:"session_mode,omitempty"`
	// SessionIntegration says where the conversation is written from, for
	// example telegram. A terminal session has none.
	SessionIntegration string        `json:"session_integration,omitempty"`
	ViewRevision       int64         `json:"view_revision"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
	LastActivityAt     *time.Time    `json:"last_activity_at,omitempty"`
	DisplayIdentity    *CardIdentity `json:"display_identity,omitempty"`
	RepositoryPath     string        `json:"repository_path,omitempty"`
	ProfileID          string        `json:"profile_id,omitempty"`
	AgentSelection     *CardAgent    `json:"agent_selection,omitempty"`
	Recap              *CardRecap    `json:"recap,omitempty"`
	// ChatAvailable says the session has a chat (it is headless); whether
	// a message can be sent is the conversation's own answer.
	ChatAvailable     bool          `json:"chat_available"`
	ServiceControlled bool          `json:"service_controlled,omitempty"`
	Presentation      Presentation  `json:"presentation"`
	Provisioning      *Provisioning `json:"provisioning,omitempty"`
	Recovery          *StateReason  `json:"recovery,omitempty"`
	Incompatibility   *Reason       `json:"incompatibility,omitempty"`
	CurrentDeletion   *CardDeletion `json:"current_deletion,omitempty"`
	LastDeletion      *CardResult   `json:"last_deletion_result,omitempty"`
	OpenQuestions     []int64       `json:"open_questions,omitempty"`
	// Unread is the number of messages the owner has not read, 100 for more
	// than 99. Only the stream's card has it: a late answer of a read route
	// would put an older number over a newer one. FirstUnreadSeq is the
	// sequence of the first of these messages, present with Unread.
	Unread         int    `json:"unread,omitempty"`
	FirstUnreadSeq uint64 `json:"first_unread_seq,omitempty"`
}

// CardIdentity, CardAgent, CardDeletion and CardResult have the fields of
// their Session forms; a value over its bound is left out, never cut.
type CardIdentity struct {
	Name       string `json:"name"`
	ColorKey   string `json:"color_key,omitempty"`
	Background string `json:"background,omitempty"`
	Foreground string `json:"foreground,omitempty"`
}

type CardAgent struct {
	Kind   string `json:"kind,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type CardDeletion struct {
	Blocked     bool       `json:"blocked"`
	OperationID string     `json:"operation_id,omitempty"`
	Phase       string     `json:"phase"`
	RequestedAt *time.Time `json:"requested_at,omitempty"`
}

type CardResult struct {
	OperationID string    `json:"operation_id,omitempty"`
	Outcome     string    `json:"outcome"`
	ReasonCode  string    `json:"reason_code,omitempty"`
	CompletedAt time.Time `json:"completed_at"`
}

type CardRecap struct {
	Summary   string    `json:"summary"`
	Truncated bool      `json:"truncated,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Presentation is the server's meaning of a session's state. State and
// Code are closed sets that only grow; a client shows an unknown value as
// unknown. Live is true when the value depends on an observation of the
// running session, false when it is a fact of its lifecycle.
type Presentation struct {
	State    string    `json:"state"`
	Code     string    `json:"code"`
	Live     bool      `json:"live"`
	Activity *Activity `json:"activity,omitempty"`
}

// Activity is what a working session is doing, when that is known. Its
// times are observed facts: the card is not sent again for a clock.
type Activity struct {
	Code           string     `json:"code"`
	Since          *time.Time `json:"since,omitempty"`
	LastProgressAt *time.Time `json:"last_progress_at,omitempty"`
}

const (
	PresentationError    = "error"
	PresentationEnded    = "ended"
	PresentationStarting = "starting"
	PresentationUnknown  = "unknown"
	PresentationWorking  = "working"
	PresentationIdle     = "idle"
)

// SessionBase is the part of a card built from the stored record. The
// workspace keeps it, never the record, and adds what it observes live.
type SessionBase struct {
	card  SessionCard
	facts sessionFacts
	// details fingerprints what the device reads with the session but the
	// card does not carry.
	details [32]byte
}

// sessionFacts are the lifecycle facts the presentation reads.
type sessionFacts struct {
	status           session.State
	incompatible     bool
	ownerDeletion    bool
	runtimeReachable bool
	preparationReady bool
	setupFailed      bool
	headless         bool
	activeExecutions int
}

// SessionLive is what the workspace observes besides the record.
type SessionLive struct {
	ServiceControlled bool
	OpenQuestions     []int64
	Unread            int
	FirstUnreadSeq    uint64
	Mode              string
	Integration       string
	LastActivityAt    *time.Time
	// ActivityFailed: the conversation activity read failed.
	ActivityFailed bool
	// Working is the conversation's answer; nil when the read found no
	// conversation, and active executions decide.
	Working *bool
	// Background: no turn runs, only work that outlived one.
	Background  bool
	Observation *Observation
}

// Observation is the execution observation the workspace bound to the
// session's current execution.
type Observation struct {
	State           string
	PendingBoundary string
	PendingSince    *time.Time
	LastProgressAt  *time.Time
}

// NewSessionBase builds the stored part of a card with the same helpers as
// Session, so the two forms cannot drift apart.
func NewSessionBase(record session.Record) SessionBase {
	card := SessionCard{ID: identifier(record.ID), Status: Code(string(record.Status)), LaunchMode: launchMode(record.LaunchMode),
		CanRename: record.CanRename(), ViewRevision: record.ViewRevision, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
		RepositoryPath: session.SafeRepositoryPath(record.RepositoryPath), ProfileID: identifier(record.ProfileID),
		ChatAvailable: record.IsHeadless()}
	card.DisplayTitle = session.DisplayTitle(record)
	card.Title, card.TitleTruncated = cut(record.Title, CardTitleBytes)
	if identity := record.DisplayIdentity; identity != nil {
		name, _ := cut(identity.Name, CardNameBytes)
		card.DisplayIdentity = &CardIdentity{Name: name, ColorKey: label(identity.ColorKey), Background: label(identity.Background), Foreground: label(identity.Foreground)}
	}
	if agent := record.AgentSelection; agent != nil {
		card.AgentSelection = &CardAgent{Kind: label(agent.Kind), Model: label(agent.Model), Effort: label(agent.Effort)}
	}
	if recap := record.VisibleRecap(); recap != nil {
		card.Recap = &CardRecap{UpdatedAt: recap.UpdatedAt}
		card.Recap.Summary, card.Recap.Truncated = cut(recap.Summary, CardRecapBytes)
	}
	card.Provisioning = provisioning(record)
	if p := record.Recovery; p != nil {
		card.Recovery = &StateReason{State: Code(p.State), ReasonCode: Code(p.ReasonCode)}
	}
	if p := record.Incompatibility; p != nil {
		card.Incompatibility = &Reason{ReasonCode: Code(p.ReasonCode)}
	}
	current, last := deletions(record.Lifecycle, false)
	if current != nil {
		card.CurrentDeletion = &CardDeletion{Blocked: current.Blocked, OperationID: identifier(current.OperationID), Phase: current.Phase, RequestedAt: current.RequestedAt}
	}
	if last != nil {
		card.LastDeletion = &CardResult{OperationID: identifier(last.OperationID), Outcome: last.Outcome, ReasonCode: last.ReasonCode, CompletedAt: last.CompletedAt}
	}
	preparation := record.Lifecycle.ProjectPreparation
	return SessionBase{card: card, details: sessionDetails(record), facts: sessionFacts{
		status: record.Status, incompatible: record.Status == session.StateIncompatible || record.Incompatibility != nil,
		ownerDeletion:    ownerRequestedDeletion(record.Lifecycle),
		setupFailed:      preparation != nil && preparation.State == "failed",
		runtimeReachable: record.RuntimeReachable, preparationReady: record.ProjectPreparationReady(),
		headless: record.IsHeadless(), activeExecutions: record.ActiveExecutions,
	}}
}

// ID is the card's resource id; empty when the session id is too long to
// be sent.
func (b SessionBase) ID() string { return b.card.ID }

// Fingerprint decides whether a card is sent again. view_revision and
// updated_at move with every execution observation the store records,
// progress included, so they are left out; the card sent carries their
// current values. A change of the session's details that the card does
// not show still counts, so a device knows to reread an open session.
func (b SessionBase) Fingerprint(card SessionCard) [32]byte {
	card.ViewRevision, card.UpdatedAt = 0, time.Time{}
	payload, _ := json.Marshal(card)
	hash := sha256.New()
	hash.Write(payload)
	hash.Write(b.details[:])
	var sum [32]byte
	hash.Sum(sum[:0])
	return sum
}

// sessionDetails fingerprints the device's full form of the session
// without the revision, the update time and the execution count, which
// change with observations.
func sessionDetails(record session.Record) [32]byte {
	view := DetailedSession(record, false)
	view.ViewRevision, view.UpdatedAt, view.ActiveExecutions = 0, time.Time{}, 0
	payload, _ := json.Marshal(view)
	return sha256.Sum256(payload)
}

// launchMode reads a record without a mode as interactive, as the web
// does; a mode this server does not know is unknown.
func launchMode(value string) string {
	switch value {
	case "":
		return session.LaunchInteractive
	case session.LaunchInteractive, session.LaunchHeadless:
		return value
	}
	return UnknownCode
}

// Card completes the stored part with the live observation.
func (b SessionBase) Card(live SessionLive) SessionCard {
	card := b.card
	card.ServiceControlled = live.ServiceControlled
	card.OpenQuestions = append([]int64(nil), live.OpenQuestions[:min(len(live.OpenQuestions), CardOpenQuestions)]...)
	card.Unread, card.FirstUnreadSeq = live.Unread, live.FirstUnreadSeq
	card.SessionMode = Code(live.Mode)
	card.SessionIntegration = Code(live.Integration)
	card.LastActivityAt = live.LastActivityAt
	card.Presentation = b.facts.presentation(live)
	return card
}

// ownerRequestedDeletion: a deletion the owner asked for carries its
// request time. The server's own cleanup of a failed creation has none
// and does not make the session closing.
func ownerRequestedDeletion(lifecycle session.Lifecycle) bool {
	return lifecycle.Delete != nil && !lifecycle.Delete.RequestedAt.IsZero() ||
		lifecycle.PendingDelete != nil && !lifecycle.PendingDelete.RequestedAt.IsZero()
}

// presentation is decided in this order. A cleanup the owner requested
// comes before errors: removing a failed or incompatible session is an
// ordinary way out of it. No shared runtime health takes part: it reflects
// the terminal inventory of other sessions.
func (f sessionFacts) presentation(live SessionLive) Presentation {
	fact := func(state, code string) Presentation { return Presentation{State: state, Code: code} }
	observed := func(state, code string) Presentation { return Presentation{State: state, Code: code, Live: true} }
	switch {
	case f.status == session.StateDeleted:
		return fact(PresentationEnded, "deleted")
	case f.status == session.StateDeleting || f.status == session.StateCheckingClose || f.ownerDeletion:
		return fact(PresentationEnded, "closing")
	case f.incompatible:
		return fact(PresentationError, "unavailable_after_update")
	case f.status == session.StateFailed || f.setupFailed:
		return fact(PresentationError, "failed")
	case f.status == session.StateProvisioning:
		return fact(PresentationStarting, "preparing")
	// running is a ready session in the state machine; nothing stores it
	// today, and it is not a reason to show Preparing.
	case f.status != session.StateReady && f.status != session.StateRunning:
		return fact(PresentationUnknown, "status_unavailable")
	case !f.runtimeReachable:
		return Presentation{State: PresentationUnknown, Code: "status_unavailable", Live: f.headless}
	case !f.preparationReady:
		return fact(PresentationStarting, "preparing")
	case !f.headless:
		return fact(PresentationUnknown, "status_unavailable")
	case live.ActivityFailed:
		return observed(PresentationUnknown, "status_unavailable")
	}
	if o := live.Observation; o != nil {
		switch o.State {
		case "termination_unconfirmed":
			return observed(PresentationUnknown, "termination_unconfirmed")
		case "stopping":
			return observed(PresentationWorking, "stopping")
		}
	}
	if live.Background {
		return observed(PresentationWorking, "background")
	}
	working := f.activeExecutions > 0
	if live.Working != nil {
		working = *live.Working
	}
	if !working {
		return observed(PresentationIdle, "idle")
	}
	result := observed(PresentationWorking, "working")
	result.Activity = activity(live.Observation)
	return result
}

// pendingActivities name the operation a working session waits for.
var pendingActivities = map[string]string{
	"provider_tool_pending":          "running_command",
	"provider_model_request_pending": "waiting_for_model",
	"provider_outer_cell_pending":    "running_code",
}

// activity follows the web's precedence. A pending operation with its
// start wins; then no recent progress; then a pending operation without a
// start; then an unavailable observation. Ordinary progress has no
// activity: its time moves with every agent step.
func activity(o *Observation) *Activity {
	if o == nil {
		return nil
	}
	pending := pendingActivities[o.PendingBoundary]
	switch {
	case pending != "" && o.PendingSince != nil:
		return &Activity{Code: pending, Since: o.PendingSince}
	case o.State == "no_recent_progress":
		return &Activity{Code: "no_recent_progress", LastProgressAt: o.LastProgressAt}
	case pending != "":
		return &Activity{Code: pending}
	case o.State == "progress_unavailable":
		return &Activity{Code: "progress_unavailable", LastProgressAt: o.LastProgressAt}
	}
	return nil
}

// ProfileCard is the form in which an environment profile reaches a
// device in the workspace stream. The full form is read with
// GET /v1/environment-profiles/{id} when the profile is opened.
type ProfileCard struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	NameTruncated bool                    `json:"name_truncated,omitempty"`
	Revision      int64                   `json:"revision"`
	Status        string                  `json:"status"`
	UpdatedAt     time.Time               `json:"updated_at"`
	Admission     *StateReason            `json:"admission,omitempty"`
	Preparation   *ProfileCardPreparation `json:"preparation,omitempty"`
	Candidate     *StateReason            `json:"candidate,omitempty"`
	// These two tell a device to read the profile again.
	ServiceImagesRevision  string `json:"service_images_revision,omitempty"`
	APIConnectionsRevision int64  `json:"api_connections_revision"`
}

type ProfileCardPreparation struct {
	Identity   string `json:"identity,omitempty"`
	State      string `json:"state"`
	Stage      string `json:"stage"`
	Percentage *int   `json:"percentage"`
	ReasonCode string `json:"reason_code,omitempty"`
	CanRetry   bool   `json:"can_retry"`
	// FailedAt makes a repeated failure with the same code a new card.
	FailedAt    *time.Time `json:"failed_at,omitempty"`
	TargetBuild string     `json:"target_build,omitempty"`
}

// NewProfileCard builds the card from the device's full form, so codes and
// reasons are decided in one place.
func NewProfileCard(profile environment.Profile) ProfileCard {
	view := FromProfile(profile)
	card := ProfileCard{ID: identifier(view.ID), Revision: view.Revision, Status: view.Status, UpdatedAt: view.UpdatedAt,
		ServiceImagesRevision: serviceImagesRevision(view.ServiceImages), APIConnectionsRevision: view.APIConnectionsRevision}
	card.Name, card.NameTruncated = cut(view.Name, CardNameBytes)
	if a := view.Admission; a != nil {
		card.Admission = &StateReason{State: a.State, ReasonCode: a.ReasonCode}
	}
	if p := view.Preparation; p != nil {
		card.Preparation = &ProfileCardPreparation{Identity: identifier(p.Identity), State: p.State, Stage: p.Stage,
			Percentage: p.Percentage, ReasonCode: p.ReasonCode, CanRetry: p.CanRetry, FailedAt: p.FailedAt, TargetBuild: p.TargetBuild}
		// A retry names the preparation; without its identity there is none.
		if card.Preparation.Identity == "" {
			card.Preparation.CanRetry = false
		}
	}
	if c := view.Candidate; c != nil {
		card.Candidate = &StateReason{State: c.State, ReasonCode: c.ReasonCode}
	}
	return card
}

// cut shortens text to at most limit bytes at a rune boundary and says
// whether it did.
func cut(value string, limit int) (string, bool) {
	if len(value) <= limit {
		return value, false
	}
	end := limit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end], true
}

func label(value string) string {
	if len(value) > CardLabelBytes {
		return ""
	}
	return value
}

func identifier(value string) string {
	if len(value) > CardIDBytes {
		return ""
	}
	return value
}

// ResourceID is the id under which a resource may be sent: false for an
// empty id or one over CardIDBytes.
func ResourceID(value string) (string, bool) {
	return value, value != "" && len(value) <= CardIDBytes
}
