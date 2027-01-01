// Package conversation is the one V1 conversation engine: a
// conversation has one participant (primary) or two (primary and a
// read-only peer), each a live agent process in one headless sandbox on its
// provider's live protocol (Claude stream-json input, Codex app-server). With
// two, the agents talk to each other through the send_to_peer tool. V1 owns
// the whole protocol: it starts, resumes and stops the processes, delivers
// and limits input, and publishes client-neutral events. Clients only render
// events and send commands. The contract is docs/conversation-contract.md.
package conversation

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

type Role string

const (
	Primary Role = "primary"
	Peer    Role = "peer"
)

func (r Role) Valid() bool { return r == Primary || r == Peer }

func (r Role) Other() Role {
	if r == Primary {
		return Peer
	}
	return Primary
}

func (r Role) index() int {
	if r == Peer {
		return 1
	}
	return 0
}

type Status string

const (
	StatusProvisioning Status = "provisioning"
	StatusActive       Status = "active"
	StatusStopped      Status = "stopped"
	StatusFailed       Status = "failed"
)

func (s Status) Terminal() bool { return s == StatusStopped || s == StatusFailed }

// AgentState is V1's view of one live process.
type AgentState string

const (
	AgentPending     AgentState = "pending"     // sandbox not ready yet
	AgentStarting    AgentState = "starting"    // process starting (fresh or resume)
	AgentReady       AgentState = "ready"       // accepts input, no turn running
	AgentWorking     AgentState = "working"     // a turn is running
	AgentIdle        AgentState = "idle"        // stopped after inactivity; next input resumes it
	AgentRestarting  AgentState = "restarting"  // process ended unexpectedly or its Codex handshake failed; resume in progress
	AgentUnavailable AgentState = "unavailable" // restart budget exhausted or start failed
	AgentStopped     AgentState = "stopped"     // pair stopped
)

func (a Participant) running() bool {
	return a.State == AgentStarting || a.State == AgentReady || a.State == AgentWorking || a.State == AgentRestarting
}

// Accepting reports whether the process can take input right now.
func (s AgentState) Accepting() bool { return s == AgentReady || s == AgentWorking }

type AgentSpec struct {
	Kind   string `bson:"kind" json:"kind"`
	Model  string `bson:"model" json:"model"`
	Effort string `bson:"effort" json:"effort"`
	// ServiceTier is Codex only ("fast" or empty); Claude has none.
	ServiceTier string `bson:"service_tier,omitempty" json:"service_tier,omitempty"`
}

type Participant struct {
	Role Role      `bson:"role" json:"role"`
	Spec AgentSpec `bson:"spec" json:"agent"`
	// ConversationID is the Claude session ID or the Codex thread ID; resume
	// always continues this conversation.
	ConversationID string     `bson:"conversation_id,omitempty" json:"conversation_id,omitempty"`
	State          AgentState `bson:"state" json:"state"`
	StateReason    string     `bson:"state_reason,omitempty" json:"state_reason,omitempty"`
	StatePhase     string     `bson:"state_phase,omitempty" json:"-"` // the handshake step of a failed Codex start StateReason names (startPhase)
	Generation     int        `bson:"generation" json:"generation"`
	ExecutionID    string     `bson:"execution_id,omitempty" json:"execution_id,omitempty"`
	// ProcessEnded: the end of ExecutionID's process is applied (its output
	// read to the terminal frame, or its loss accounted). Saved with that
	// end, so no later Manager reads the process again or takes it for a
	// running one while what it left (Retiring) or an owed start is pending.
	ProcessEnded bool `bson:"process_ended,omitempty" json:"-"`
	// PendingLinks are the subagent links observed and saved with the
	// cursor that covers them, not yet confirmed stored (links.go). A save
	// that fails keeps them; only a confirmed insert removes one.
	PendingLinks []SubagentLink `bson:"pending_links,omitempty" json:"-"`
	// PendingStart is the start record of the current generation until the
	// runtime confirms its process ran (process.go).
	PendingStart *PendingStart `bson:"pending_start,omitempty" json:"-"`
	// RPCNext is the last JSON-RPC ID reserved for this participant's Codex
	// processes. An ID is reserved by a save before its request is written,
	// so a late answer read after a Manager restart names one request only.
	RPCNext int64 `bson:"rpc_next,omitempty" json:"-"`
	// InputNext is the last input sequence reserved for this participant's
	// message writes (SendDescriptor.InputSeq), reserved by the save before
	// the write like RPCNext.
	InputNext int64 `bson:"input_next,omitempty" json:"-"`
	// PeerSends are when this participant's partner messages were handed
	// to the partner within the rate window (messages_per_minute).
	PeerSends []time.Time `bson:"peer_sends,omitempty" json:"-"`
	// ProcessKey binds send_to_peer calls to this exact process generation.
	ProcessKey string `bson:"process_key,omitempty" json:"-"`
	// Cursor is the last execution output cursor fully applied by V1.
	Cursor uint64 `bson:"cursor" json:"-"`
	// CursorSkip is how many bytes of output event Cursor+1 are applied
	// already (whole lines), so a restart never applies a row twice.
	CursorSkip int `bson:"cursor_skip,omitempty" json:"-"`
	// MetaCursor is the last Claude metadata event applied: the cursor can
	// wait before an unfinished stdout row while metadata after it is
	// applied, and a replay must not apply that metadata again.
	MetaCursor uint64 `bson:"meta_cursor,omitempty" json:"-"`
	// TurnID is the running turn: the Codex turn (the steer target) or the
	// uuid of the Claude turn's system/init row. TurnKind and TurnStartedAt
	// describe it; TurnStartedAt is the provider's time when it reports one.
	TurnID        string     `bson:"turn_id,omitempty" json:"-"`
	TurnKind      string     `bson:"turn_kind,omitempty" json:"-"`
	TurnStartedAt *time.Time `bson:"turn_started_at,omitempty" json:"-"`
	TurnMessages  []string   `bson:"turn_messages,omitempty" json:"-"`
	// ReasoningItems are the open turn's recent completed items, saved
	// with the output cursor and outbox so a repeated item is not emitted.
	ReasoningItems []string `bson:"reasoning_items,omitempty" json:"-"`
	// InterruptNames are the messages a Claude interrupt names for the turn
	// that runs: those of the latest turn of the current process
	// that a message of V1's opened, at most claudeInterruptNamesLimit. A
	// turn the CLI starts on its own keeps them: the CLI's interrupt stops
	// it by the same names (probe cancel_turn_of_its_own).
	InterruptNames []string `bson:"interrupt_names,omitempty" json:"-"`
	// TurnSelection is what the open turn runs with, frozen at its start.
	TurnSelection *Selection `bson:"turn_selection,omitempty" json:"-"`
	// TurnGap: output of the open turn was lost (agent.output_gap), so its
	// end may be reported for a later turn.
	TurnGap bool `bson:"turn_gap,omitempty" json:"-"`
	// PendingTurn is a Codex turn the provider named active (a turn/start or
	// turn/steer answer, a refusal naming the active turn) while another
	// turn is observed open: until a native boundary settles it (a turn's
	// start, a steer into it refused as no active turn, the process's end)
	// V1 does not know which turn runs. Saved with the answer that named it;
	// the observed turn's end makes it the answered turn.
	PendingTurn string      `bson:"pending_turn,omitempty" json:"-"`
	Restarts    []time.Time `bson:"restarts,omitempty" json:"-"`
	// Confirmed is what the provider reported the current process runs
	// with (Codex thread/start|resume answer, Claude init row).
	Confirmed Confirmation `bson:"confirmed,omitempty" json:"-"`
	// ConversationStarted: the provider has created the conversation, so a
	// restart may resume it. Claude creates it only on the first input.
	ConversationStarted bool `bson:"conversation_started,omitempty" json:"-"`
	// ResumeFailed: the current process reported that the native
	// conversation it was to resume does not exist; its end makes the
	// participant unavailable (resume_failed) instead of a restart.
	ResumeFailed bool `bson:"resume_failed,omitempty" json:"-"`
	// WakeupAt: a Claude background task of the current process ended at
	// that time, and the CLI owes the turn it starts on its own for it
	// (claudeWakeupWait). Saved with the output that ended the task, so a
	// Manager restart in between keeps waiting; a turn start clears it.
	WakeupAt *time.Time `bson:"wakeup_at,omitempty" json:"-"`
	// Gapped: output of the current process was not applied (a gap, a row
	// that did not fit), so what V1 observed of it is incomplete until the
	// process ends (backgroundUnknown, codexTerminalsBusy).
	Gapped bool `bson:"gapped,omitempty" json:"-"`
	// TurnHidden: lost output of the current Codex process may have hidden
	// a turn's start (turnUnknown); TurnHiddenUntil is the turn that ran
	// through the gap, whose end read after it settles that.
	TurnHidden      bool   `bson:"turn_hidden,omitempty" json:"-"`
	TurnHiddenUntil string `bson:"turn_hidden_until,omitempty" json:"-"`
	// StartUnknown: a Codex turn/start of the current process may still
	// start a turn V1 cannot name (its answer unreadable, or a handed
	// notice's start whose answer can no longer be matched); work until the
	// process ends.
	StartUnknown bool `bson:"start_unknown,omitempty" json:"-"`
	// EndedTurns are the last turns of the current Codex process whose
	// native end V1 read (at most endedTurnsLimit): a start or steer answer
	// read after its turn ended names no running turn.
	EndedTurns []string `bson:"ended_turns,omitempty" json:"-"`
	// Context is the latest context usage, published as agent.context. A
	// client that restarts reads it here instead of waiting for the next event.
	Context *execution.ClaudeContext `bson:"context,omitempty" json:"context,omitempty"`
	// Observation is the activity evidence of the running process, read from
	// its execution when the pair is read; it is never stored with the pair.
	Observation *execution.Observation `bson:"-" json:"observation,omitempty"`
	// ActiveTools are the tools of the current generation that started and
	// have not ended (bounded), for the snapshot and to complete a tool's end
	// event with its name and input.
	ActiveTools []ActiveTool `bson:"active_tools,omitempty" json:"-"`
	// ToolsOverflow and BackgroundOverflow: more were running than V1
	// remembers, so the lists are incomplete until the process ends.
	ToolsOverflow      bool `bson:"tools_overflow,omitempty" json:"-"`
	BackgroundOverflow bool `bson:"background_overflow,omitempty" json:"-"`
	// Stream is V1's connection to the runtime journal of the current
	// process, read from the runner; never stored.
	Stream *StreamHealth `bson:"-" json:"-"`
	// Background are the provider's background tasks that outlived their
	// turn and have not ended yet (Claude task IDs).
	Background []string `bson:"background,omitempty" json:"background_tasks,omitempty"`
	// Compacts are the last compaction occurrence IDs already published, so a
	// replayed provider event is not announced twice.
	Compacts []string `bson:"compacts,omitempty" json:"-"`
	// PeerOutcomes are the decisions already taken on this generation's
	// send_to_peer requests, so a request replayed from the journal after a
	// Manager restart gets the same answer instead of being applied again.
	PeerOutcomes []PeerOutcome `bson:"peer_outcomes,omitempty" json:"-"`
	// StartTools is the tool selection frozen for the current process key.
	StartTools *processTools `bson:"start_tools,omitempty" json:"-"`
	// StartArgv is the start intent of this generation, saved before its
	// execution is created and cleared once ExecutionID is known: recovery
	// replays the same idempotent Create to find a process accepted meanwhile.
	StartArgv []string `bson:"start_argv,omitempty" json:"-"`
	// Retiring are executions of earlier attempts that V1 still has to see
	// canceled; housekeeping and Stop retry until each one is confirmed.
	Retiring []string `bson:"retiring,omitempty" json:"-"`
	// Wait: the participant's start waits: the sandbox
	// cannot take it now, or whether its last Create was accepted is not
	// known yet. What it is owed stays accepted meanwhile. Shown only (the
	// snapshot's waiting, agent.status): never evidence that no execution
	// exists. Cleared once the start is created, fails or the participant
	// stops.
	Wait *StartWait `bson:"wait,omitempty" json:"-"`
	// Ending is the saved intent to end the current generation's process
	// It is saved before cancellation and holds the generation
	// until V1 read that process's output to its terminal frame.
	Ending *Ending `bson:"ending,omitempty" json:"-"`
	// Notices are the V1 system notices owed to this agent until its
	// provider confirms them; saved, so a Manager restart does not lose them.
	Notices []OpenNotice `bson:"notices,omitempty" json:"-"`
	// Totals are the participant's usage over the life of the conversation. When absent in
	// an older record, every metric is incomplete. A new conversation starts
	// with an empty, exact total.
	Totals *UsageTotals `bson:"usage_totals,omitempty" json:"-"`
	// LastTurn is the last turn V1 published the end of (agent.turn
	// completed), as it published it.
	LastTurn *LastTurn `bson:"last_turn,omitempty" json:"-"`
	// UsageMark is the running sum of the Codex thread V1 applied last
	// (usage_codex.go), for Claude the running cost of the process's last
	// result (usage_claude.go); TurnUsage what the open Codex turn advanced
	// the running sum by.
	UsageMark *UsageMark `bson:"usage_mark,omitempty" json:"-"`
	TurnUsage *TurnUsage `bson:"turn_usage,omitempty" json:"-"`
	// Process is the current process's start time and CLI version, read
	// from its execution and sandbox when the conversation is read; never
	// stored.
	Process *ProcessInfo `bson:"-" json:"-"`
}

// StartWait is why a participant's start waits and since when (one
// continuous wait: a change of cause keeps Since).
type StartWait struct {
	Cause string    `bson:"cause" json:"cause"` // waitSandbox | waitCapacity | waitUnresolved
	Since time.Time `bson:"since" json:"since"`
}

// OpenNotice is one V1 system notice owed to an agent.
type OpenNotice struct {
	ID     string `bson:"id"`
	Reason string `bson:"reason"`
	Text   string `bson:"text"`
	// SentTo is the process generation it was last handed to (0: none yet).
	SentTo int `bson:"sent_to,omitempty"`
	// SentRPC and SentMethod are the Codex request that last carried it, so
	// its answer confirms it also after a Manager restart.
	SentRPC    int64  `bson:"sent_rpc,omitempty"`
	SentMethod string `bson:"sent_method,omitempty"`
	// SentTarget is the turn that request steered into; SentAttempts the
	// turn/start ↔ turn/steer fallbacks it spent (one budget per process).
	SentTarget   string `bson:"sent_target,omitempty"`
	SentAttempts int    `bson:"sent_attempts,omitempty"`
	// Retries counts definite refusals of its input.
	Retries int `bson:"retries,omitempty"`
	// HandedAt is when it was last handed to a process, saved before the
	// write: until it is confirmed, it keeps that process from being
	// stopped as quiet for inputStallLimit (noticesUnsettled).
	HandedAt *time.Time `bson:"handed_at,omitempty"`
}

// PeerOutcome is V1's decision on one send_to_peer request of a process
// generation; Sequence is the journal cursor of the request event.
type PeerOutcome struct {
	RequestID string                 `bson:"request_id"`
	Sequence  uint64                 `bson:"sequence"`
	Decision  execution.PeerDecision `bson:"decision"`
}

// Pending is an accepted message that has not been confirmed as delivered.
// It survives a Manager restart only as evidence: the in-memory queue does not,
// and such messages are reported as dropped.
type Pending struct {
	ID         string    `bson:"id" json:"id"`
	To         Role      `bson:"to" json:"to"`
	FromPeer   bool      `bson:"from_peer" json:"from_peer"`
	AcceptedAt time.Time `bson:"accepted_at" json:"accepted_at"`
}

type Conversation struct {
	ID                string          `bson:"_id" json:"id"`
	OwnerID           string          `bson:"owner_id" json:"-"`
	IdempotencyKey    string          `bson:"idempotency_key" json:"-"`
	Fingerprint       string          `bson:"fingerprint" json:"-"`
	ServiceControlled bool            `bson:"service_controlled,omitempty" json:"-"`
	ControlledTurn    *ControlledTurn `bson:"controlled_turn,omitempty" json:"-"`
	LaunchSession     string          `bson:"launch_session,omitempty" json:"-"`
	SessionID         string          `bson:"session_id" json:"session_id"`
	// OpenSession is SessionID while the conversation is open, absent once
	// it ended: unique among stored conversations, it is the atomic claim of
	// one open conversation per sandbox (claim).
	OpenSession  string `bson:"open_session,omitempty" json:"-"`
	Status       Status `bson:"status" json:"status"`
	StatusReason string `bson:"status_reason,omitempty" json:"status_reason,omitempty"`
	// LegacyPaused is only read. Older releases saved it when the pair
	// paused at its per-task message limit. Pairs no longer pause;
	// adoption clears it and publishes pair.resumed, so the pair goes on.
	LegacyPaused bool `bson:"paused,omitempty" json:"-"`
	// Participants holds primary and, in a pair, the peer, in that order.
	Participants []Participant `bson:"agents" json:"agents"`
	// Pending is only read: a release before the durable inbox kept accepted
	// messages there; recovery drops them once (manager_restart).
	Pending []Pending `bson:"pending,omitempty" json:"-"`
	// Inbox are the messages without an outcome, in acceptance order
	// (MessageSeq numbers them); Finished are outcomes whose archived copy
	// (MessageRepository) is not confirmed stored yet.
	Inbox      []InboxEntry `bson:"inbox,omitempty" json:"-"`
	Finished   []Message    `bson:"finished,omitempty" json:"-"`
	MessageSeq uint64       `bson:"message_seq,omitempty" json:"-"`
	// Operations are the open cancels (step 3);
	// FinishedOperations are finished ones whose archived copy
	// (OperationRepository) is not confirmed stored yet.
	Operations         []Operation `bson:"operations,omitempty" json:"-"`
	FinishedOperations []Operation `bson:"finished_operations,omitempty" json:"-"`
	// MessagesRemovedAt marks a settled conversation whose message set
	// (payloads, outcomes, operation commands and outcomes) the history
	// limit removes: set once by a guarded write of the store, before the
	// first deletion, so no read assembles a partial set after it.
	MessagesRemovedAt *time.Time `bson:"messages_removed_at,omitempty" json:"-"`
	EventSeq          uint64     `bson:"event_seq" json:"event_seq"`
	// Outbox are the events this state already reflects that are not known
	// stored yet: the state is written first, then its events.
	// EventsOrder is eventsStateFirst for a document written that way; a
	// document of an earlier release (events first) has none.
	Outbox      []Event `bson:"outbox,omitempty" json:"-"`
	EventsOrder string  `bson:"events_order,omitempty" json:"-"`
	// SaveID names the write that stored this revision, so a write whose
	// acknowledgement was lost is told from another owner's write of the
	// same revision.
	SaveID     string     `bson:"save_id,omitempty" json:"-"`
	Revision   int64      `bson:"revision" json:"revision"`
	CreatedAt  time.Time  `bson:"created_at" json:"created_at"`
	UpdatedAt  time.Time  `bson:"updated_at" json:"updated_at"`
	ActivityAt time.Time  `bson:"activity_at" json:"activity_at"`
	StoppedAt  *time.Time `bson:"stopped_at,omitempty" json:"stopped_at,omitempty"`
	// StopStatus and StopReason are a saved stop intent: the terminal status
	// the pair takes once both processes are confirmed canceled. Until then
	// the pair keeps owning them and refuses new work.
	StopStatus Status `bson:"stop_status,omitempty" json:"-"`
	StopReason string `bson:"stop_reason,omitempty" json:"-"`
	// Configuration is what its create asked for that a quick start
	// repeats; absent in an adopted conversation and in one
	// created by an earlier release. SucceededAt is when it became active
	// through sandbox_ready, saved by that transition; ConfigurationRecorded:
	// the owner's recent configurations hold that success.
	Configuration         *Configuration `bson:"configuration,omitempty" json:"-"`
	SucceededAt           *time.Time     `bson:"succeeded_at,omitempty" json:"-"`
	ConfigurationRecorded bool           `bson:"configuration_recorded,omitempty" json:"-"`
	// A provider link can be recovered from this verified create origin.
	MattermostOrigin *MattermostOrigin `bson:"mattermost_origin,omitempty" json:"-"`
	// Unpublished counts the newest events that the state already reflects
	// but the store does not serve yet (they wait for their insert); set when
	// a running conversation is read. Zero: every event up to EventSeq is
	// served.
	Unpublished uint64 `bson:"-" json:"-"`
	// IdleSeconds describes the idle timeout in an open runner's snapshot.
	IdleSeconds *int `bson:"-" json:"-"`

	// The messenger projection follows the sandbox's position and runtime
	// capability. The legacy field is on for All and unsupported when the
	// runtime lacks the capability.
	Messenger      string `bson:"messenger,omitempty" json:"-"`
	MessengerScope string `bson:"messenger_scope,omitempty" json:"-"`
	// OutsideSends are the primary's sends to other sandboxes whose
	// destination is bound and whose outcome is not saved yet, at most
	// outsideSendsLimit: a Manager restart hands each over again, to the
	// stored destination (messenger.go).
	OutsideSends []OutsideSend `bson:"outside_sends,omitempty" json:"-"`
	// Questions are the primary's open questions to the user and the
	// newest closed ones (questions.go). The history limit removes them with
	// the message set.
	Questions []Question `bson:"questions,omitempty" json:"-"`
	// MergeRequests are those the primary asked the user to accept and V1
	// still watches (merge_requests.go).
	MergeRequests []MergeRequest `bson:"merge_requests,omitempty" json:"-"`
	// OutsideRate holds, per outside source (the sending sandbox's session
	// ID), the times its messages were handed to a process within the rate
	// window: messages_per_minute counts each source on its own.
	OutsideRate map[string][]time.Time `bson:"outside_rate,omitempty" json:"-"`
}

// Participant returns the participant with the role, or nil when the
// conversation has none (a peer in a one-participant conversation).
func (p *Conversation) Participant(role Role) *Participant {
	for index := range p.Participants {
		if p.Participants[index].Role == role {
			return &p.Participants[index]
		}
	}
	return nil
}

// Roles lists the participants' roles, primary first.
func (p Conversation) Roles() []Role {
	roles := make([]Role, 0, len(p.Participants))
	for _, participant := range p.Participants {
		roles = append(roles, participant.Role)
	}
	return roles
}

// Paired reports a conversation of two agents talking to each other.
func (p Conversation) Paired() bool { return len(p.Participants) == 2 }

// FileExportRef is the private reference of a file export. The delivery
// adapter verifies the exact destination and the source bytes before sending.
type FileExportRef struct {
	Provider           string `bson:"provider"`
	Instance           string `bson:"instance"`
	ChannelID          string `bson:"channel_id"`
	LinkGeneration     string `bson:"link_generation"`
	SessionID          string `bson:"session_id"`
	RuntimeIncarnation string `bson:"runtime_incarnation"`
	RelativePath       string `bson:"relative_path"`
	SHA256             string `bson:"sha256"`
}

// HasDestination reports a reference that names one exact chat.
func (r FileExportRef) HasDestination() bool {
	return r.Provider != "" && r.Instance != "" && r.ChannelID != "" && r.LinkGeneration != ""
}

// WebOnly reports an export admitted without a chat: it names the source
// file and no part of a destination. Only the web conversation offers it,
// from a copy that later changes of the source do not affect.
func (r FileExportRef) WebOnly() bool {
	return r.SessionID != "" && r.Provider == "" && r.Instance == "" && r.ChannelID == "" && r.LinkGeneration == ""
}

// copyName names the copy of a web-only export among the sandbox's
// attachments. Equal content shares one copy.
func (r FileExportRef) copyName() string { return "export-" + r.SHA256 }

// Event is one client-neutral conversation observation. Seq is dense per
// conversation and is the SSE event ID. At is when V1 recorded it; operation
// times are in Data. A participant event also names the process generation
// and execution it comes from and, inside a turn, the turn.
type Event struct {
	ConversationID string         `bson:"conversation_id" json:"-"`
	Seq            uint64         `bson:"seq" json:"seq"`
	Type           string         `bson:"type" json:"type"`
	Role           Role           `bson:"role,omitempty" json:"role,omitempty"`
	Agent          string         `bson:"agent,omitempty" json:"agent,omitempty"`
	Generation     int            `bson:"generation,omitempty" json:"generation,omitempty"`
	ExecutionID    string         `bson:"execution_id,omitempty" json:"execution_id,omitempty"`
	TurnID         string         `bson:"turn_id,omitempty" json:"turn_id,omitempty"`
	At             time.Time      `bson:"at" json:"at"`
	Data           map[string]any `bson:"data,omitempty" json:"data,omitempty"`
	// Full marks an event of the full representation: its Data
	// keep what the CLI sent, and the stream serves its short view
	// (ShortView). Events stored before have no mark and are served as
	// stored.
	Full       bool           `bson:"full,omitempty" json:"-"`
	FileExport *FileExportRef `bson:"file_export,omitempty" json:"-"`
	// About a card: of user.input. Only the browser's history and the feed
	// of a device show it, never the event stream.
	About *MessageAbout `bson:"about,omitempty" json:"-"`
}

// Event types. Every message between the agents and every user input is
// published with its full text.
const (
	EventConversationStatus   = "conversation.status"    // data: status, reason; sandbox_ready, for the history: instructions_follow, asks_questions, environment_guide
	EventAgentFileExport      = "agent.file.export"      // reserved for a required outgoing file export
	EventAgentOutputGap       = "agent.output_gap"       // data: from_cursor, through_cursor, reason: output V1 could not read
	EventAgentBackground      = "agent.background"       // data: task_id, phase (started|completed), description
	EventAgentStream          = "agent.stream"           // data: state (attached|reconnecting), runtime_incarnation: V1\'s connection to the process journal
	EventConversationResumed  = "pair.resumed"           // data: reason (pause_removed: an older saved paused conversation)
	EventAgentStatus          = "agent.status"           // data: state, reason, generation
	EventAgentText            = "agent.text"             // data: text
	EventAgentTodo            = "agent.todo"             // data: ordered items (text and status), complete replacement
	EventAgentReasoning       = "agent.reasoning"        // data: item_id, text, optional truncated_for_storage
	EventAgentTool            = "agent.tool"             // data: tool_id, name, phase, input, output, is_error
	EventAgentTurn            = "agent.turn"             // data: phase (started|completed), ...
	EventAgentContext         = "agent.context"          // data: model, used, window, threshold, percentage_base, limit, percentage
	EventAgentCompact         = "agent.compact"          // data: occurrence_id, trigger, threshold, before_tokens, after_tokens
	EventMessage              = "message"                // data: message_id, from, to, from_agent, to_agent, text
	EventMessageRefused       = "message.refused"        // data: from, to, code, reason
	EventMessageDelivered     = "message.delivered"      // data: message_id, to, turn_id (when proven)
	EventMessageDropped       = "message.dropped"        // data: message_id, to, reason
	EventMessageSending       = "message.sending"        // data: message_id, to, generation: the stored intent to write it
	EventMessageUnknown       = "message.unknown"        // data: message_id, to, reason: it may have reached the process that ended
	EventMessageRequeued      = "message.requeued"       // data: message_id, to, reason: definitely not written; accepted again
	EventMessageEdited        = "message.edited"         // data: message_id, revision, text
	EventUserInput            = "user.input"             // data: message_id, to, text, delivery, client_ref (when the send had one)
	EventAgentNotice          = "agent.notice"           // data: message_id, to, reason, text: a V1 system notice owed to the agent
	EventAgentNoticeDelivered = "agent.notice.delivered" // data: message_id, to: the provider confirmed the notice
	EventOperationState       = "operation.state"        // data: operation_id, kind, state, state_reason, target_turn_id (step 3)
	EventAgentProcess         = "agent.process"          // data: reason, instructions, settings: one confirmed process start; the stream serves reason, the history also instructions
	EventAgentMessenger       = "agent.messenger"        // data: state (on|off): a resumed Codex thread took the notice of the messenger's new position; for the history also its text
	EventAgentSubagent        = "agent.subagent"         // data: kind, the subagent's identifiers and content
	// a message between two sandboxes, in both conversations.
	EventSandboxMessage        = "sandbox.message"         // data: message_id, direction (sent|received), from, to, text; sent: admission (admitted|unconfirmed)
	EventSandboxMessageRefused = "sandbox.message.refused" // data: sandbox, code, reason, message_id; to once the destination was bound
	// a question of the primary to the user (questions.go).
	EventUserQuestion = "user.question" // data: question_id, phase (asked|answered|withdrawn|room_closed), question; asked: the form; answered: choice, choice_label, answer, message_id; withdrawn: close_reason; of a merge request: phase (checks|open|merged|closed|returned|failed|draft|lost|withdrawn|room_closed), merge_url; open: done, checked, attention; a decision: answer
)

var (
	ErrNotFound     = errors.New("pair not found")
	ErrInvalidInput = errors.New("invalid pair input")
	ErrConflict     = errors.New("pair state changed concurrently")
	ErrStopped      = errors.New("pair is stopped")
	ErrUnavailable  = errors.New("pair agent is unavailable")
	// ErrRecovering: startup recovery has not adopted the open pairs yet.
	ErrRecovering = errors.New("pair recovery is not finished")
	// ErrBacklog: the conversation's events wait for storage beyond the
	// outbox bound; new input is refused until they are stored.
	ErrBacklog = errors.New("conversation events wait for storage")
	// ErrIdempotencyConflict: the key was used for a different request.
	ErrIdempotencyConflict = errors.New("pair idempotency key reused with different input")
)

type Repository interface {
	HistoryRepository
	ReadRepository
	MessageRepository
	OperationRepository
	ConfigurationRepository
	LinkRepository
	InsertConversation(context.Context, Conversation) (bool, error)
	ConversationByID(context.Context, string) (Conversation, error)
	ChatFileDeliveryOpen(ctx context.Context, ownerID, id string) (bool, error)
	ConversationByIdempotencyKey(context.Context, string, string) (Conversation, error)
	// ReplaceConversation stores p when the stored revision equals p.Revision-1.
	ReplaceConversation(context.Context, Conversation) (bool, error)
	ListOpenConversations(context.Context) ([]Conversation, error)
	// OpenConversationOn reports an open conversation on the sandbox, also
	// one stored before OpenSession.
	OpenConversationOn(ctx context.Context, sessionID string) (bool, error)
	// OpenConversationIDOn returns the ID of one open conversation of the
	// owner's sandbox, found by its status like OpenConversationOn, "" when
	// there is none.
	OpenConversationIDOn(ctx context.Context, ownerID, sessionID string) (string, error)
	// InsertConversationEvent stores an event; ErrEventEvicted when the
	// history limit removed its sequence already (it was stored before).
	InsertConversationEvent(context.Context, Event) error
	// ConversationEventsAfter reads events after a sequence in order, up to
	// a count and a byte bound, at least one when any is left.
	ConversationEventsAfter(context.Context, string, uint64, int) ([]Event, error)
	// ConversationEventsEnd is the last sequence the conversation's events
	// used, removed ones included.
	ConversationEventsEnd(context.Context, string) (uint64, error)
}

// ErrEventEvicted: the history limit removed the event's sequence; the
// event was stored before, so it is not stored again.
var ErrEventEvicted = errors.New("conversation event was removed by the history limit")

// Settled reports an ended conversation with nothing left to store: its
// events, its message and operation outcomes, its recent configuration and
// its subagent links. A Manager runs every conversation that is not
// settled; only a settled one's message set may be removed.
func (p Conversation) Settled() bool {
	return p.Status.Terminal() && len(p.Outbox) == 0 && len(p.Finished) == 0 && len(p.FinishedOperations) == 0 &&
		!p.configurationOwed() && !p.linksOwed()
}

// linksOwed reports subagent links not stored yet (links.go).
func (p Conversation) linksOwed() bool {
	for _, role := range p.Roles() {
		if a := p.Participant(role); a != nil && len(a.PendingLinks) > 0 {
			return true
		}
	}
	return false
}

// View returns a copy of one participant for read-only use (zero when absent).
func (p Conversation) View(role Role) Participant {
	if participant := p.Participant(role); participant != nil {
		return *participant
	}
	return Participant{}
}

// Selection is the model, effort and service tier a process or turn runs
// with; an empty value is unknown or not set.
type Selection struct {
	Model       string `bson:"model,omitempty" json:"model,omitempty"`
	Effort      string `bson:"effort,omitempty" json:"effort,omitempty"`
	ServiceTier string `bson:"service_tier,omitempty" json:"service_tier,omitempty"`
}

// Confirmation is what a provider reported: nil is not reported, "" is
// reported as none (an explicit null).
type Confirmation struct {
	Model       *string `bson:"model,omitempty"`
	Effort      *string `bson:"effort,omitempty"`
	ServiceTier *string `bson:"service_tier,omitempty"`
}

func (c Confirmation) clone() Confirmation {
	copied := func(value *string) *string {
		if value == nil {
			return nil
		}
		v := *value
		return &v
	}
	return Confirmation{Model: copied(c.Model), Effort: copied(c.Effort), ServiceTier: copied(c.ServiceTier)}
}

// runningSelection is what the current process runs with: the provider's
// confirmation where it gave one, otherwise what V1 started it with.
func (a *Participant) runningSelection() Selection {
	selection := Selection{Model: a.Spec.Model, Effort: a.Spec.Effort, ServiceTier: a.Spec.ServiceTier}
	for _, field := range []struct {
		confirmed *string
		value     *string
	}{{a.Confirmed.Model, &selection.Model}, {a.Confirmed.Effort, &selection.Effort}, {a.Confirmed.ServiceTier, &selection.ServiceTier}} {
		if field.confirmed != nil {
			*field.value = *field.confirmed
		}
	}
	return selection
}

// Ending names one process generation V1 ends on purpose and what follows
// once it has ended.
type Ending struct {
	Generation  int       `bson:"generation"`
	ExecutionID string    `bson:"execution_id"`
	Action      string    `bson:"action"` // endIdle | endStop | endUnavailable | endRestart
	Reason      string    `bson:"reason"`
	At          time.Time `bson:"at"`
	// Phase and Request name the step of a failed Codex start (startPhase)
	// and the JSON-RPC ID of its request; absent for any other ending.
	Phase   string `bson:"phase,omitempty"`
	Request int64  `bson:"request,omitempty"`
	// Retry marks the endRestart of a failed Codex start (retryableStart):
	// its restart was counted when the failure was saved, and the next
	// process starts with the failure's reason. An older release ignores Retry and reads a plain endRestart: the process
	// ends and restarts as after an exit (one more restart counted), never
	// an action it cannot finish.
	Retry bool `bson:"retry,omitempty"`
}

// Ending actions: the state the participant takes once the process ended.
const (
	endIdle        = "idle"
	endStop        = "stop"
	endUnavailable = "unavailable"
	// endRestart: V1 cannot read a running process's output; it is retired
	// and, once ended, restarted like a process that exited. With Retry, a
	// Codex start whose handshake failed: the next one starts with the same
	// reason, its restart already counted.
	endRestart = "restart"
)

// retry reports whether the ending restarts a failed Codex start (Retry
// counts only with endRestart).
func (e Ending) retry() bool { return e.Action == endRestart && e.Retry }

// accepting reports whether input can go to the participant's process now:
// it runs, takes input, and is not being ended.
func (a *Participant) accepting() bool { return a.State.Accepting() && a.Ending == nil }

// eventsStateFirst marks a conversation document whose events are stored
// only after the state that counts them (EventsOrder).
const eventsStateFirst = "state_first"

// Clone returns a copy that shares no slice with c: the runner owns its
// conversation, and readers, stores and callers get their own copy.
func (c Conversation) Clone() Conversation {
	if c.MattermostOrigin != nil {
		origin := *c.MattermostOrigin
		c.MattermostOrigin = &origin
	}
	c.ControlledTurn = c.ControlledTurn.clone()
	c.Outbox = slices.Clone(c.Outbox)
	c.Participants = slices.Clone(c.Participants)
	for index := range c.Participants {
		p := &c.Participants[index]
		p.TurnMessages = slices.Clone(p.TurnMessages)
		p.ReasoningItems = slices.Clone(p.ReasoningItems)
		p.InterruptNames = slices.Clone(p.InterruptNames)
		p.Restarts = slices.Clone(p.Restarts)
		p.PeerSends = slices.Clone(p.PeerSends)
		p.Background = slices.Clone(p.Background)
		p.ActiveTools = slices.Clone(p.ActiveTools)
		if p.Stream != nil {
			stream := *p.Stream
			p.Stream = &stream
		}
		p.Compacts = slices.Clone(p.Compacts)
		p.PeerOutcomes = slices.Clone(p.PeerOutcomes)
		p.StartArgv = slices.Clone(p.StartArgv)
		if p.StartTools != nil {
			tools := *p.StartTools
			p.StartTools = &tools
		}
		p.EndedTurns = slices.Clone(p.EndedTurns)
		p.Retiring = slices.Clone(p.Retiring)
		if p.Ending != nil {
			ending := *p.Ending
			p.Ending = &ending
		}
		if p.Wait != nil {
			wait := *p.Wait
			p.Wait = &wait
		}
		p.Notices = slices.Clone(p.Notices)
		if p.Context != nil {
			context := *p.Context
			p.Context = &context
		}
		if p.TurnSelection != nil {
			selection := *p.TurnSelection
			p.TurnSelection = &selection
		}
		p.Confirmed = p.Confirmed.clone()
		if p.TurnStartedAt != nil {
			at := *p.TurnStartedAt
			p.TurnStartedAt = &at
		}
		p.Totals, p.LastTurn, p.UsageMark, p.TurnUsage = p.Totals.clone(), p.LastTurn.clone(), p.UsageMark.clone(), p.TurnUsage.clone()
		if p.Process != nil {
			process := *p.Process
			process.StartedAt = cloneTime(process.StartedAt)
			p.Process = &process
		}
	}
	c.Pending = slices.Clone(c.Pending)
	c.Inbox, c.Finished = cloneEntries(c.Inbox), cloneMessages(c.Finished)
	c.Operations, c.FinishedOperations = cloneOperations(c.Operations), cloneOperations(c.FinishedOperations)
	c.MessagesRemovedAt = cloneTime(c.MessagesRemovedAt)
	c.Configuration, c.SucceededAt = c.Configuration.clone(), cloneTime(c.SucceededAt)
	c.OutsideSends = slices.Clone(c.OutsideSends)
	c.Questions = slices.Clone(c.Questions)
	c.MergeRequests = slices.Clone(c.MergeRequests) // their pipelines are replaced, never changed
	if c.OutsideRate != nil {
		rate := make(map[string][]time.Time, len(c.OutsideRate))
		for source, times := range c.OutsideRate {
			rate[source] = slices.Clone(times)
		}
		c.OutsideRate = rate
	}
	if c.StoppedAt != nil {
		at := *c.StoppedAt
		c.StoppedAt = &at
	}
	return c
}
