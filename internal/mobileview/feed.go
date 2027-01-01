package mobileview

import (
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// The conversation feed as a mobile device reads it: flat elements built on
// request from the one event journal (GET /v1/conversations/{id}/feed and
// /feed/changes) and tool details on demand. See docs/mobile-feed.md.
// Fields may be added, never repurposed. A client ignores
// kinds, states, codes and fields it does not know, and shows fallback_text
// for an element of an unknown kind. The names group, parent and slot are
// reserved for a later optional grouping.
//
// The feed carries no state of the conversation itself (status,
// participants, actions): the client reads GET /v1/conversations/{id} for
// it, on the stream's signal like the feed.
//
// The client's rules:
//   - elements are ordered by (origin_seq, id);
//   - an element of a larger rev replaces the one it has. For a retained
//     origin an equal id and rev give the same element apart from liveness.
//   - liveness of an open tool is replaced by one checked through a larger
//     or equal seq: of two checked through the same seq, the one received
//     later wins, running replaced by unknown included; it never overrides
//     a durable state;
//   - every answer raises the client's floor (never lowers it): elements
//     with origin_seq <= floor are dropped, with or without a reset;
//   - only a page removes elements within its range: one it does not list,
//     whose origin_seq lies in the page's range and whose rev is at most
//     the page's through; an element of a larger rev (from changes) is
//     neither removed nor lowered by the page, whose own element of a
//     smaller rev is dropped. changes only add and replace, and may bring a
//     new id whose origin_seq is below the edge already covered (a plan
//     whose first snapshot came later); an id missing from an answer means
//     nothing;
//   - the live cursor comes from the tail and from changes. A jump to a
//     question keeps a separate covered interval until it meets the tail.
//
// A rising floor can make two clients differ, and the feed does not
// promise otherwise. When the floor removes a tool's start while its
// result survives, or a turn's start while a later plan snapshot of it
// survives, a client that held t:<start> (or p:<start>) drops it with the
// floor, and changes never bring it e:<result> (unpaired_result) or
// e:<snapshot> (turn_start_missing): no event after its cursor made them.
// A fresh page sends them. The two clients differ until the first one
// reads that page again.
//
// Every answer (page, changes, reset) is at most FeedAnswerBytes of encoded
// JSON, envelope and escaping included. One element is at most
// FeedItemBytes in any answer, so the same retained revision is cut the same
// way wherever it is sent, and one element always fits.
//
// A read stops at a boundary it can prove, never past it: a page's range
// is narrowed to the origins it covered, and changes' next never passes a
// change it did not serve; an element whose pairing is not decided within
// the budget is not sent and its origin is not covered. The budget always
// covers at least one origin or source event, so each answer moves on.
// An element whose origin is proven but whose liveness is not is sent with
// its id and liveness unknown, not left out.

const (
	// FeedAnswerBytes bounds one answer's encoded JSON.
	FeedAnswerBytes = 4 << 20
	// FeedItemBytes bounds one element's encoded JSON: a text past it is
	// cut, with truncated.
	FeedItemBytes = 3 << 20
	// FeedOpenMax bounds the open tools one changes read rechecks; more
	// are refused with 400 invalid_request.
	FeedOpenMax = 64
)

// FeedSchema is the version of the feed's wire form; a valid cursor of
// another schema is answered by a FeedReset (schema_changed).
const FeedSchema = 1

// FeedPage answers a read of the tail (no cursor) or of older elements
// (?before=). The server alone sizes a page (no limit parameter). It holds
// the elements that BEGAN in the covered range, each with every later event
// of it up to through.
type FeedPage struct {
	Schema int `json:"schema"`
	// Floor: events at or below it were removed by retention; nothing
	// originating there is sent or brought back by a later event. It is
	// read again before the answer is sent.
	Floor uint64 `json:"floor"`
	// Through is the one fact boundary of this answer: every element is
	// built from stored events with seq <= through.
	Through uint64 `json:"through"`
	// Range is the origin_seq range this page covers, both ends included:
	// the client replaces what it holds in this range by the page.
	Range FeedRange  `json:"range"`
	Items []FeedItem `json:"items"`
	// Before reads the elements that began before this page; absent once
	// the page reached the floor.
	Before string `json:"before,omitempty"`
	// After continues from a question jump toward newer origins. It is
	// independent of Changes and never advances the live cursor.
	After string `json:"after,omitempty"`
	// Changes is where /feed/changes continues. Every tail has it, an
	// empty one and one that reached the floor included; a tail without it
	// is not readable. An older page never has it.
	Changes string `json:"changes,omitempty"`
}

// FeedRange is a covered range of origin seqs, both ends included; empty
// (from_seq > through_seq) when nothing is stored past the floor.
type FeedRange struct {
	FromSeq    uint64 `json:"from_seq"`
	ThroughSeq uint64 `json:"through_seq"`
}

// FeedChanges answers /feed/changes?after=<cursor>&open=<id,...>: every
// element an event after the cursor changed or began, whole and current,
// and the liveness of each listed open tool (a bounded number). A cursor
// equal to the floor is valid (the bound is exclusive).
type FeedChanges struct {
	Schema int    `json:"schema"`
	Floor  uint64 `json:"floor"`
	// Through bounds the facts of this answer; with more it may lie past
	// the source events served.
	Through uint64     `json:"through"`
	Items   []FeedItem `json:"items"`
	// Liveness answers the open tools the request listed that are still
	// open through this answer: an id and its fresh liveness, never the
	// element. A listed tool whose durable state changed comes whole in
	// items instead; one that is not an open tool of this conversation is
	// left out. At most FeedOpenMax small entries, so they never compete
	// with items for the answer's size.
	Liveness []FeedLivenessUpdate `json:"liveness"`
	// Next continues after the last source event fully served; it moves on
	// an empty answer too, and within one event that changes more elements
	// than one answer holds.
	Next string `json:"next"`
	// More: the size or work budget cut the answer; read again at once
	// from next. Every such answer moves next.
	More bool `json:"more"`
}

// FeedLivenessUpdate is the liveness of one open tool, by its id.
type FeedLivenessUpdate struct {
	ID       string       `json:"id"`
	Liveness FeedLiveness `json:"liveness"`
}

// FeedReset answers a valid cursor that cannot continue: below the floor,
// or of an older schema. It answers before, after and changes cursors only,
// never a read of the tail (which has no cursor): a client takes a reset
// there for an unreadable answer and stops, so reset and tail never loop.
// The client drops its cache of the conversation and reads the tail once. A cursor that is not valid (garbled, of another
// conversation or read) is 400 invalid_cursor and resets nothing.
type FeedReset struct {
	Schema int     `json:"schema"`
	Floor  uint64  `json:"floor"`
	Reset  FeedGap `json:"reset"`
}

// FeedGap names why a cursor cannot continue.
type FeedGap struct {
	ReasonCode string `json:"reason_code"`
}

const (
	FeedResetBelowFloor = "below_floor"
	FeedResetSchema     = "schema_changed"
)

// FeedItem is one flat element. Its id and origin_seq stay fixed until
// retention removes that origin. rev is the largest seq of a durable
// fact of the journal (<= through) that
// determined it: its start, a confirmed edit, its result, the event that
// closed it. A retained question can survive loss of its first event.
// Drop the old origin before merging its next retained phase by ID.
type FeedItem struct {
	// ID: m:<message_id> for a message; t:<seq of its start> for a tool
	// whose start is in the journal; q:<number> for a question or merge
	// request; p:<seq of its turn's start> for a plan
	// whose turn began past the floor; e:<seq> for every other element.
	ID         string         `json:"id"`
	OriginSeq  uint64         `json:"origin_seq"`
	Rev        uint64         `json:"rev"`
	Kind       string         `json:"kind"`
	Role       string         `json:"role,omitempty"`
	Agent      string         `json:"agent,omitempty"`
	Generation int            `json:"generation,omitempty"`
	TurnID     string         `json:"turn_id,omitempty"`
	At         time.Time      `json:"at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Visibility FeedVisibility `json:"visibility"`
	// State is the kind's durable state: a message's delivery state (as
	// data.state), a tool's, a turn's status, a cancel's outcome; absent
	// for kinds without one.
	State string `json:"state,omitempty"`
	// Data has the kind's own shape (Feed*Data below).
	Data any `json:"data"`
	// Liveness: an open tool only, the server's latest check of the live
	// conversation; not part of rev.
	Liveness *FeedLiveness `json:"liveness,omitempty"`
	// FallbackText is a short plain line from a template, for a client that
	// does not know the kind: never an error, a path or an argument.
	FallbackText string `json:"fallback_text"`
	// Incomplete says the journal cannot prove the element whole (a durable
	// reason); a message's text has its own mark in data.
	Incomplete *Incomplete `json:"incomplete,omitempty"`
}

// FeedVisibility: the element is shown only while every listed category is
// (the web's message filters). The list is never empty and has no
// duplicates.
type FeedVisibility struct {
	AllOf []string `json:"all_of"`
}

// Kinds of the first slice.
const (
	FeedUserMessage    = "user_message"
	FeedAgentMessage   = "agent_message"
	FeedSandboxMessage = "sandbox_message"
	FeedAgentText      = "agent_text"
	FeedThinking       = "thinking"
	FeedTool           = "tool"
	FeedPlan           = "plan"
	FeedTurnOutcome    = "turn_outcome"
	FeedFileExport     = "file_export"
	FeedNotice         = "notice"
	FeedQuestion       = "question"
)

// Visibility categories, as the web's message filters: an element's
// author role (primary, peer); input, the user's messages; tools, every
// tool call (with its role, or system without one); peers, messages
// between the agents and between sandboxes; system, everything without an
// author. A collapsed update (a delivery, an edit, a result) is classified
// by the element it belongs to.
const (
	FeedShowPrimary = "primary"
	FeedShowPeer    = "peer"
	FeedShowInput   = "input"
	FeedShowTools   = "tools"
	FeedShowPeers   = "peers"
	FeedShowSystem  = "system"
)

// Tool pairing. A tool id's series is its agent.tool starts (phase
// started) and results (phase completed, failed ones included) of one
// role, process generation and execution, in seq order, whatever their
// turn. An agent.tool event of another phase is in no series: neighbours
// see through it and the feed does not show it. An event with an empty
// tool id, role or execution, or no generation, is in no series and is
// sent alone (legacy_scope). Above the floor, a start is decided by the
// next event of its series, a result by the one before it:
//   - a start, then a result: one element t:<start>, completed or failed;
//     cross_turn when the two are not proven in one turn;
//   - a start, then another start: t:<start> ended, tool_id_reused; an
//     answer that brings the later start brings the earlier one too, with
//     rev the later start's seq, even when it had ended already;
//   - a start with nothing after it: open, or ended by a closing event;
//   - a result after a result or after nothing: alone, e:<seq>,
//     unpaired_result.
//
// One event decides each, and no later event changes it. The journal can
// hold the same id more than once (a start stored twice); the rule does
// not assume ids are unique.
//
// Durable tool states, from the journal alone. open: started, with no
// result or closing event through the answer's boundary. ended: a closing
// event proves it gets no result (its turn ended in the same scope, its
// process ended, the conversation ended (a terminal conversation.status,
// or pair.status of older releases), a newer generation); a later
// proven result replaces ended with a larger rev. A turn's end does not
// end a call that outlives turns (a Codex background terminal).
const (
	FeedToolOpen      = "open"
	FeedToolCompleted = "completed"
	FeedToolFailed    = "failed"
	FeedToolEnded     = "ended"
)

// Why a tool ended without a result.
const (
	FeedToolEndedTurn         = "turn_completed"
	FeedToolEndedProcess      = "process_ended"
	FeedToolEndedConversation = "conversation_ended"
	FeedToolEndedGeneration   = "generation_replaced"
)

// FeedLiveness is the server's latest check of an open tool against the
// live conversation, checked through a seq. running: the participant's
// current state lists the call and a live runner of this server holds the
// participant's stream in the call's exact scope; reconnecting: it does,
// while the server restores its connection to the participant's process
// (so every open tool of the participant has it); unknown: the check
// proves neither, with a reason. checked_through is at most the answer's
// through: a state of the conversation newer than the answer's boundary
// proves nothing at that boundary and gives unknown. Of two checks through
// the same seq the later received replaces the earlier, whatever their
// states. A client lets it fade when its own connection is lost.
type FeedLiveness struct {
	State            string     `json:"state"`
	ReasonCode       string     `json:"reason_code,omitempty"`
	ConnectionLostAt *time.Time `json:"connection_lost_at,omitempty"`
	CheckedThrough   uint64     `json:"checked_through"`
}

const (
	FeedLiveRunning      = "running"
	FeedLiveReconnecting = "reconnecting"
	FeedLiveUnknown      = "unknown"
	// Unknown reasons: the participant's live state does not list the
	// call; or lists too many calls to tell.
	FeedLiveNotListed    = "not_listed"
	FeedLiveStateCrowded = "state_crowded"
	// The conversation's state already reflects events not yet published
	// past the answer's boundary: it proves nothing at the boundary.
	FeedLiveStateAhead = "state_ahead"
	// The stored state lists the call, but no runner of the conversation
	// is live in this server (after a restart, before it is adopted): a
	// stored list proves no running call.
	FeedLiveRunnerAbsent = "runner_absent"
)

// Incomplete reasons of an element: each is a durable fact of the journal.
// An element whose pairing is not decided yet (a read budget ran out) is
// not sent until it is, never as a temporary e:.
const (
	// A result whose previous event in its series is a result or nothing
	// above the floor (its start removed by retention, never stored, or
	// paired already): sent alone, as e:<seq>. One code whatever came
	// before, so a rising floor never changes it.
	IncompleteUnpairedResult = "unpaired_result"
	// An event in no series (an empty tool id, role or execution, or no
	// generation; older releases): sent alone, never paired by a guess.
	IncompleteLegacyScope = "legacy_scope"
	// A start followed in its series by another start: ended, as it gets
	// no result by the rule.
	IncompleteToolIDReused = "tool_id_reused"
	// A start and its result, neighbours in their series, that are not
	// proven in one turn (their turn ids differ, or one is missing): the
	// pair follows the rule, but the attribution is not proven. A client
	// labels it as a result matched across turns.
	IncompleteCrossTurn = "cross_turn"
	// The participant's output was lost (agent.output_gap) while the tool
	// was open: a result may be missing.
	IncompleteOutputGap = "output_gap"
	// A plan snapshot whose turn began at or below the floor (or in a scope
	// without the turn's start): sent alone, as e:<seq>.
	IncompleteTurnStartMissing = "turn_start_missing"
)

// FeedTextData: agent_text and thinking. A text is sent whole; only an
// element past FeedItemBytes is cut, the same way in every answer, with
// truncated.
type FeedTextData struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
	// ShortenedInStorage: the server stored only part of it.
	ShortenedInStorage bool `json:"shortened_in_storage,omitempty"`
}

// Tool previews are cut at fixed byte bounds (on a UTF-8 boundary),
// whatever the page: the same id and rev always have the same preview.
const (
	FeedToolSummaryBytes       = 256
	FeedToolInputPreviewBytes  = 4 << 10
	FeedToolDescriptionBytes   = conversation.ToolDescriptionBytes
	FeedToolActionNameBytes    = conversation.ToolActionNameBytes
	FeedToolOutputPreviewBytes = 16 << 10
	FeedToolChunkBytes         = 512 << 10
)

// FeedToolData contains previews of the same display fields as web history.
// The summary is a single line for a collapsed row. The description is the
// agent's own line about a command or a subagent, absent when it wrote none.
// The action is what Codex says its command does, absent in any doubt.
type FeedToolData struct {
	Name            string          `json:"name"`
	Summary         string          `json:"summary"`
	Description     string          `json:"description,omitempty"`
	Action          *FeedToolAction `json:"action,omitempty"`
	InputPreview    string          `json:"input_preview,omitempty"`
	InputTruncated  bool            `json:"input_truncated,omitempty"`
	OutputPreview   string          `json:"output_preview,omitempty"`
	OutputTruncated bool            `json:"output_truncated,omitempty"`
	IsError         bool            `json:"is_error,omitempty"`
	ExitCode        *int            `json:"exit_code,omitempty"`
	DurationMS      *int64          `json:"duration_ms,omitempty"`
	StartedAt       *time.Time      `json:"started_at,omitempty"`
	CompletedAt     *time.Time      `json:"completed_at,omitempty"`
	// EndedReason: ended, why.
	EndedReason string `json:"ended_reason,omitempty"`
}

// FeedToolAction is the one thing a command does: the file it reads.
type FeedToolAction = conversation.ToolAction

// FeedActionRead is the only kind so far.
const FeedActionRead = conversation.ToolActionRead

// FeedToolDetail is one part of the stored input followed by the output.
// A pointer distinguishes a recorded empty string from an absent field.
type FeedToolDetail struct {
	Schema         int     `json:"schema"`
	ID             string  `json:"id"`
	OriginSeq      uint64  `json:"origin_seq"`
	Rev            uint64  `json:"rev"`
	Input          *string `json:"input,omitempty"`
	Output         *string `json:"output,omitempty"`
	InputRecovered bool    `json:"input_recovered,omitempty"`
	// Absent for old output with unknown completeness.
	OutputShortenedInStorage *bool  `json:"output_shortened_in_storage,omitempty"`
	Next                     string `json:"next,omitempty"`
}

const (
	FeedQuestionTextBytes = 512
	FeedCardQuestion      = "question"
	FeedCardMergeRequest  = "merge_request"
)

// FeedQuestionData links a journal card to Questions by conversation and
// number. The item state is the latest recorded phase through this read.
type FeedQuestionData struct {
	Number      int64  `json:"number"`
	CardKind    string `json:"card_kind"`
	URL         string `json:"url,omitempty"`
	Text        string `json:"text"`
	Truncated   bool   `json:"truncated,omitempty"`
	Choice      int    `json:"choice,omitempty"`
	ChoiceLabel string `json:"choice_label,omitempty"`
	Answer      string `json:"answer,omitempty"`
	CloseReason string `json:"close_reason,omitempty"`
}

// FeedPlanData: a plan. As p:<seq of its turn's start> it is one element
// per turn (role, generation and turn, the server also matching the
// execution): rev is the seq of the turn's latest snapshot, data that
// snapshot (items empty: the plan was cleared). A turn without a snapshot
// has no plan element. A plan that began before the loaded range shows
// once the page of its turn's start is loaded.
type FeedPlanData struct {
	PlanKey FeedPlanKey    `json:"plan_key"`
	Items   []FeedPlanStep `json:"items"`
	// Truncated: the snapshot had more than FeedPlanSteps steps, or a
	// step's text was cut at FeedPlanStepBytes; the same in every answer.
	// An empty items without it is a cleared plan.
	Truncated bool `json:"truncated,omitempty"`
}

// A plan's bounds, so that one element stays below FeedItemBytes even
// escaped at worst (a control byte is six in JSON): 200 steps of 2 KiB
// stay under 2.5 MiB.
const (
	FeedPlanSteps     = 200
	FeedPlanStepBytes = 2 << 10
)

// FeedPlanFrom bounds a stored plan snapshot: the first FeedPlanSteps
// steps, each text cut on a UTF-8 boundary at FeedPlanStepBytes.
func FeedPlanFrom(key FeedPlanKey, steps []FeedPlanStep) FeedPlanData {
	plan := FeedPlanData{PlanKey: key, Items: []FeedPlanStep{}}
	for index, step := range steps {
		if index == FeedPlanSteps {
			plan.Truncated = true
			break
		}
		text, cut := cutUTF8(step.Text, FeedPlanStepBytes)
		plan.Truncated = plan.Truncated || cut
		plan.Items = append(plan.Items, FeedPlanStep{Text: text, Status: step.Status})
	}
	return plan
}

// cutUTF8 is text's longest prefix of at most limit bytes that ends on a
// rune boundary, and whether it is shorter than text.
func cutUTF8(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}

type FeedPlanKey struct {
	Role       string `json:"role"`
	Generation int    `json:"generation"`
	TurnID     string `json:"turn_id,omitempty"`
}

type FeedPlanStep struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

// FeedMessageData: a message (user_message, agent_message), in the keys of
// GET of a message but with only what the journal proves through the
// answer's boundary: no received_at; delivery only when the event names it
// (absent between the agents); client_ref only for the owner's messages
// stored with one. revision is the message's edit revision; its state is
// also the element's state.
type FeedMessageData struct {
	ID          string       `json:"id"`
	To          string       `json:"to"`
	From        string       `json:"from,omitempty"`
	State       string       `json:"state"`
	StateReason string       `json:"state_reason,omitempty"`
	Delivery    string       `json:"delivery,omitempty"`
	Revision    int          `json:"revision"`
	Text        string       `json:"text"`
	Truncated   bool         `json:"truncated,omitempty"`
	Attachments []Attachment `json:"attachments"`
	AcceptedAt  time.Time    `json:"accepted_at"`
	SentAt      *time.Time   `json:"sent_at,omitempty"`
	DeliveredAt *time.Time   `json:"delivered_at,omitempty"`
	TurnID      string       `json:"turn_id,omitempty"`
	Outside     *Outside     `json:"outside,omitempty"`
	// A Questions reply or an automatic report about a merge request.
	QuestionNumber int64 `json:"question_number,omitempty"`
	// What that reply or report says: card with one of decision and update.
	// Absent on messages stored before and after an edit of the text.
	*conversation.MessageAbout
	// For text_composed, Text holds only reliably separated user text.
	Incomplete *Incomplete `json:"incomplete,omitempty"`
	ClientRef  string      `json:"client_ref,omitempty"`
}

// FeedTurnOutcomeData: the end of a turn. Usage and the provider's failure
// text are not sent; the reason is a code.
type FeedTurnOutcomeData struct {
	Status      string     `json:"status"`
	ReasonCode  string     `json:"reason_code,omitempty"`
	DurationMS  *int64     `json:"duration_ms,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	Model       string     `json:"model,omitempty"`
	Effort      string     `json:"effort,omitempty"`
	ServiceTier string     `json:"service_tier,omitempty"`
	// LocalCommandResult is the stored display text, when present.
	// Truncated covers both storage and the feed item's byte limit.
	LocalCommandResult *string `json:"local_command_result,omitempty"`
	Truncated          bool    `json:"truncated,omitempty"`
	// OutputGap: some output of this turn was lost.
	OutputGap bool `json:"output_gap,omitempty"`
}

// FeedFileExportData: a file the agent exported; it is downloaded from
// GET /v1/conversations/{id}/history/{origin_seq}/file.
type FeedFileExportData struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Width  int64  `json:"width,omitempty"`
	Height int64  `json:"height,omitempty"`
}

// FeedSandboxMessageData: a message between this sandbox and another. A
// received one is also a message of this conversation: the element's state
// is its delivery state. A sent one has only its admission, also the
// element's state.
type FeedSandboxMessageData struct {
	Direction string `json:"direction"`
	// Sandbox is the other sandbox's name, Agent its agent's kind.
	Sandbox   string `json:"sandbox"`
	Agent     string `json:"agent,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
	// Admission: sent, whether the other sandbox confirmed it took the
	// message (admitted | unconfirmed).
	Admission string `json:"admission,omitempty"`
}

const (
	FeedSandboxSent     = "sent"
	FeedSandboxReceived = "received"
)

// FeedNoticeData: every other element the web shows, as a code; reason_code
// details it; from and to name the participants of a refused message.
type FeedNoticeData struct {
	Code       string `json:"code"`
	ReasonCode string `json:"reason_code,omitempty"`
	Sandbox    string `json:"sandbox,omitempty"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
}

// Notice codes, from the events the web shows:
//
//	conversation.status active (sandbox_ready or no reason) conversation_ready
//	conversation.status stopped                             conversation_stopped
//	conversation.status failed                              conversation_failed
//	pair.resumed                                            conversation_resumed
//	agent.status reason start_failed or agent_error         agent_failed (first, whatever the state)
//	agent.status state exited                               agent_exited
//	agent.status state unavailable                          agent_unavailable
//	agent.process of a generation past the first            agent_restarted
//	operation.state of a cancel: completed, failed,         turn_cancel, the element's state
//	  unknown or noop                                         being the outcome
//	message.refused                                         message_refused
//	sandbox.message.refused                                 sandbox_message_refused
//	agent.compact                                           context_compacted
//	agent.output_gap                                        output_lost
//	agent.notice                                            agent_notice
const (
	FeedNoticeConversationReady   = "conversation_ready"
	FeedNoticeConversationStopped = "conversation_stopped"
	FeedNoticeConversationFailed  = "conversation_failed"
	FeedNoticeConversationResumed = "conversation_resumed"
	FeedNoticeAgentFailed         = "agent_failed"
	FeedNoticeAgentExited         = "agent_exited"
	FeedNoticeAgentUnavailable    = "agent_unavailable"
	FeedNoticeAgentRestarted      = "agent_restarted"
	FeedNoticeTurnCancel          = "turn_cancel"
	FeedNoticeMessageRefused      = "message_refused"
	FeedNoticeSandboxRefused      = "sandbox_message_refused"
	FeedNoticeContextCompacted    = "context_compacted"
	FeedNoticeOutputLost          = "output_lost"
	FeedNoticeAgentNotice         = "agent_notice"
)

// Outcomes of a turn's cancel (turn_cancel's state).
const (
	FeedCancelCompleted = "completed"
	FeedCancelFailed    = "failed"
	FeedCancelUnknown   = "unknown"
	FeedCancelNoop      = "noop"
)
