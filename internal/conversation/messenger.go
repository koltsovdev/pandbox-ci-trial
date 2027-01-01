package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/repositories"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// The messenger between sandboxes: the primary of one sandbox
// writes to the primary of another sandbox of the same owner. It is the
// path of send_to_peer with another destination: the request arrives in
// the execution's journal, the sending conversation binds its destination
// and hands it to the destination conversation, which admits it into its
// own inbox; the pump delivers it like any other message. Nothing here is
// a queue: a bound request holds one message until its outcome is saved.

// What a sandbox gives its conversation (Conversation.Messenger).
const (
	MessengerOn          = "on"
	MessengerUnsupported = "unsupported"
)

// The journal events of the messenger's two tools. They are types of their
// own: peerRequest reads only peer.request, so no release takes one of
// them for a send_to_peer.
const (
	sandboxListRequest = "sandbox.list"
	sandboxSendRequest = "sandbox.send"
)

const (
	// outsideSendsLimit bounds the bound requests of one conversation
	// whose outcome is not saved yet.
	outsideSendsLimit = 4
	// outsidePayloadRef is the reference of an outside message's first
	// content: its ID follows from the request, so a second reading of the
	// request finds the same one.
	outsidePayloadRef = "outside"
	// handOverTimeout bounds one hand-over to a destination conversation.
	handOverTimeout = 20 * time.Second
	// codeUnconfirmed answers a send whose admission V1 could not confirm.
	codeUnconfirmed = "unconfirmed"
)

// OutsideDestination is the bound destination of a send: the sandbox and
// its open conversation at the moment the request was taken, with the
// name the agent called.
type OutsideDestination struct {
	Sandbox        string `bson:"sandbox" json:"sandbox"`
	SessionID      string `bson:"session_id" json:"session_id"`
	ConversationID string `bson:"conversation_id" json:"conversation_id"`
}

// data is the destination as an event carries it.
func (d OutsideDestination) data() map[string]any {
	return map[string]any{"sandbox": d.Sandbox, "session_id": d.SessionID, "conversation_id": d.ConversationID}
}

// data is the origin as an event carries it.
func (o OutsideOrigin) data() map[string]any {
	return map[string]any{"sandbox": o.Sandbox, "session_id": o.SessionID, "conversation_id": o.ConversationID, "agent": o.Agent}
}

// OutsideSend is one send to another sandbox whose destination is bound
// and whose outcome is not saved yet. It is stored before anything is
// handed over, so a Manager restart hands the same message to the same
// destination, never to a name resolved anew.
type OutsideSend struct {
	RequestID string `bson:"request_id"`
	// Generation, ExecutionID and Sequence name the process and the
	// journal event the request came from: only that process is answered.
	Generation  int    `bson:"generation"`
	ExecutionID string `bson:"execution_id"`
	Sequence    uint64 `bson:"sequence"`
	// MessageID is the message's ID in both conversations.
	MessageID  string             `bson:"message_id"`
	From       OutsideOrigin      `bson:"from"`
	To         OutsideDestination `bson:"to"`
	Text       string             `bson:"text"`
	DeadlineAt time.Time          `bson:"deadline_at"`
}

// outsideOutcome is what became of a hand-over: admitted (the destination's
// inbox holds the message), refused (it does not and will not), or neither
// known (code and reason empty).
type outsideOutcome struct {
	admitted     bool
	code, reason string
}

func outsideRefused(code, reason string) outsideOutcome {
	return outsideOutcome{code: code, reason: reason}
}

func (o outsideOutcome) unconfirmed() bool { return !o.admitted && o.code == "" }

// decision is the tool's answer for the outcome of send.
func (o outsideOutcome) decision(send OutsideSend) execution.PeerDecision {
	switch {
	case o.admitted:
		return execution.PeerDecision{OK: true, MessageID: send.MessageID}
	case o.unconfirmed():
		return execution.PeerDecision{Code: codeUnconfirmed, Message: fmt.Sprintf(
			"V1 could not confirm whether sandbox %s admitted the message: it may arrive. Do not send it again unless a duplicate is acceptable.", send.To.Sandbox)}
	}
	return execution.PeerDecision{Code: o.code, Message: o.reason}
}

type sandboxRequestEvent struct {
	Type          string    `json:"type"`
	PeerRequestID string    `json:"peer_request_id"`
	DeadlineAt    time.Time `json:"deadline_at"`
	Sandbox       string    `json:"sandbox"`
	Text          string    `json:"text"`
}

// outsideMessageID is the stable ID of the message a request makes, in the
// sending and in the destination conversation.
func outsideMessageID(conversationID, executionID, requestID string) string {
	return peerMessageID(conversationID, executionID, "sandbox\x00"+requestID)
}

// outsideLabel is the first line of a message from another sandbox. V1
// makes it from the stored origin, never the sending agent; the wording
// follows the partner's label (instructions.go).
func outsideLabel(origin OutsideOrigin) string {
	return fmt.Sprintf("Message from %s in sandbox %s:", agentLabel(origin.Agent), origin.Sandbox)
}

// Older releases stored a six-word label in the payload. Check both
// source fields against the recorded origin before removing the line.
var legacyOutsideLabel = regexp.MustCompile(`^[^\x00-\x7F]+ [^\x00-\x7F]+ (\S+) [^\x00-\x7F]+ [^\x00-\x7F]+ (\S+):$`)

// SplitOutsideLabel removes only the first label, preserving any quoted one.
func SplitOutsideLabel(text string, origin OutsideOrigin) (string, bool) {
	if rest, found := strings.CutPrefix(text, outsideLabel(origin)+"\n"); found {
		return rest, true
	}
	if label, rest, found := strings.Cut(text, "\n"); found {
		match := legacyOutsideLabel.FindStringSubmatch(label)
		if match != nil && match[1] == agentLabel(origin.Agent) && match[2] == origin.Sandbox {
			return rest, true
		}
	}
	return text, false
}

// messengerTools reports whether role's process gets the messenger's
// tools: the primary of a conversation whose sandbox gives it the
// messenger. A live switch also retains the capability it had at entry.
func (r *runner) messengerTools(role Role) bool {
	return role == Primary && r.messengerCapable()
}

// sandboxMessenger reads what the sandbox gives the conversation that
// becomes active: nothing without the sandbox's stored option; with it,
// what the sandbox's runtime answers about the capability. known is false
// when the runtime could not be asked: nothing is guessed.
func (r *runner) sandboxMessenger(sandbox session.Record) (messengerProjection, bool) {
	mode := sandbox.MessengerMode()
	if !mode.Enabled() {
		return messengerProjection{}, true
	}
	has, err := r.runtimeHasMessenger()
	if err != nil {
		return messengerProjection{}, false
	}
	return projectMessenger(mode, has), true
}

// runtimeHasMessenger asks the sandbox's runtime whether it has the
// messenger's tools.
func (r *runner) runtimeHasMessenger() (bool, error) {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	has, err := r.service.executions.RuntimeHas(ctx, r.conv.OwnerID, r.conv.SessionID, appRuntime.CapabilitySandboxMessengerV1)
	if err != nil {
		r.service.logger.Warn("conversation could not ask the sandbox's runtime for the messenger", "conversation_id", r.conv.ID, "error", err)
	}
	return has, err
}

// messengerSender reports whether a request of role's current process is
// taken: only the primary of an active conversation whose sandbox has the
// messenger sends outside, whatever tool its process called.
func (r *runner) messengerSender(role Role) bool {
	return role == Primary && !r.messengerNeedsSync && r.confirmed.messengerEnabled() && r.conv.Status == StatusActive && !r.closing()
}

func (r *runner) messengerUnavailable(role Role) execution.PeerDecision {
	if role == Primary && r.messengerNeedsSync && !r.closing() {
		return execution.PeerDecision{Code: "store_unavailable", Message: "The messenger position could not be confirmed. Try again later."}
	}
	return execution.PeerDecision{Code: "messenger_unavailable", Message: "This agent cannot write to other sandboxes: only the primary agent of an active conversation whose sandbox has the messenger on can."}
}

// outsideSend returns the bound request of an ID, nil when there is none.
func (r *runner) outsideSend(requestID string) *OutsideSend {
	for index := range r.conv.OutsideSends {
		if r.conv.OutsideSends[index].RequestID == requestID {
			return &r.conv.OutsideSends[index]
		}
	}
	return nil
}

// sandboxRequest applies one request of the messenger's tools from role's
// current process: the list, or a send to another sandbox.
func (r *runner) sandboxRequest(from Role, sequence uint64, data []byte) {
	request, ok := r.readSandboxRequest(data)
	if !ok {
		return
	}
	a := r.conv.Participant(from)
	if request.Type == sandboxListRequest {
		r.listSandboxes(from, request)
		return
	}
	if r.outsideSend(request.PeerRequestID) != nil {
		return // bound already: its hand-over answers it
	}
	if decision, seen := a.peerOutcome(request.PeerRequestID); seen {
		// Read again after a Manager restart: the runtime may still wait.
		r.replyPeer(from, a.ExecutionID, request.PeerRequestID, decision)
		return
	}
	name := strings.TrimSpace(request.Sandbox)
	messageID := outsideMessageID(r.conv.ID, a.ExecutionID, request.PeerRequestID)
	recordRefusal := func(decision execution.PeerDecision) {
		r.emit(EventSandboxMessageRefused, from, map[string]any{"sandbox": bounded(name, nameLimit),
			"code": decision.Code, "reason": decision.Message, "message_id": messageID})
	}
	refuse := func(decision execution.PeerDecision) {
		a.rememberPeer(request.PeerRequestID, sequence, decision)
		executionID := a.ExecutionID
		r.afterSave(func() { r.replyPeer(from, executionID, request.PeerRequestID, decision) })
		recordRefusal(decision)
	}
	switch {
	case !r.messengerSender(from):
		refuse(r.messengerUnavailable(from))
		return
	case strings.TrimSpace(request.Text) == "":
		refuse(execution.PeerDecision{Code: "empty_message", Message: "The message is empty."})
		return
	case len(a.PeerOutcomes)+len(r.conv.OutsideSends) >= maxPeerOutcomes:
		// Not remembered, so the bound holds (as for send_to_peer).
		decision := execution.PeerDecision{Code: "peer_backlog", Message: "Too many messages wait behind unfinished output; try again later."}
		recordRefusal(decision)
		r.replyPeer(from, a.ExecutionID, request.PeerRequestID, decision)
		return
	case len(r.conv.OutsideSends) >= outsideSendsLimit:
		refuse(execution.PeerDecision{Code: "messenger_busy", Message: fmt.Sprintf("%d of your messages to other sandboxes still wait for V1's answer; send more once they are answered.", len(r.conv.OutsideSends))})
		return
	}
	r.touch()
	var writable []writableSandbox
	self, err := "", error(nil)
	if name != "" {
		ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
		writable, self, err = r.service.writableSandboxes(ctx, r.conv.OwnerID, r.conv.SessionID, name, r.confirmed.messengerProjection().mode())
		cancel()
	}
	switch {
	case name != "" && (err != nil || self == ""):
		r.service.logger.Warn("conversation could not read the sandboxes it can write to", "conversation_id", r.conv.ID, "error", err)
		refuse(execution.PeerDecision{Code: "store_unavailable", Message: "The sandboxes could not be read; nothing was sent. Try again later."})
		return
	case len(writable) == 0:
		refuse(execution.PeerDecision{Code: "unknown_sandbox", Message: fmt.Sprintf("No sandbox named %q can be written to now; list_sandboxes shows those that can.", bounded(name, nameLimit))})
		return
	}
	// Bound and stored first; handed over by the save that stores it.
	send := OutsideSend{RequestID: request.PeerRequestID, Generation: a.Generation, ExecutionID: a.ExecutionID, Sequence: sequence,
		MessageID: messageID,
		From:      OutsideOrigin{Sandbox: self, SessionID: r.conv.SessionID, ConversationID: r.conv.ID, Agent: a.Spec.Kind},
		To:        writable[0].to, Text: request.Text, DeadlineAt: request.DeadlineAt}
	r.conv.OutsideSends = append(slices.Clone(r.conv.OutsideSends), send)
	r.dirty = true
	r.afterSave(func() { r.handOver(send.RequestID) })
	r.save()
}

func (r *runner) readSandboxRequest(data []byte) (sandboxRequestEvent, bool) {
	var request sandboxRequestEvent
	if json.Unmarshal(data, &request) != nil || request.PeerRequestID == "" ||
		(request.Type != sandboxListRequest && request.Type != sandboxSendRequest) {
		return request, false
	}
	// The runtime already answered any expired request.
	return request, request.DeadlineAt.After(r.service.now())
}

// listSandboxes answers the list tool. Nothing is stored: the list is read
// outside the runner and answered to the process that asked.
func (r *runner) listSandboxes(from Role, request sandboxRequestEvent) {
	a := r.conv.Participant(from)
	if !r.messengerSender(from) {
		r.replyPeer(from, a.ExecutionID, request.PeerRequestID, r.messengerUnavailable(from))
		return
	}
	s, ownerID, sessionID, conversationID, executionID := r.service, r.conv.OwnerID, r.conv.SessionID, r.conv.ID, a.ExecutionID
	mode := r.confirmed.messengerProjection().mode()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithDeadline(r.ctx, request.DeadlineAt)
		defer cancel()
		decision := execution.PeerDecision{OK: true, Sandboxes: []execution.PeerSandbox{}}
		writable, _, err := s.writableSandboxes(ctx, ownerID, sessionID, "", mode)
		if err != nil {
			// Never an empty list: the agent would take it for "nobody".
			decision = execution.PeerDecision{Code: "store_unavailable", Message: "The sandboxes could not be read; try again later."}
		}
		for _, sandbox := range writable {
			decision.Sandboxes = append(decision.Sandboxes, sandbox.view)
		}
		if accepted, err := s.executions.ReplyPeer(ctx, ownerID, executionID, request.PeerRequestID, decision); err != nil || !accepted {
			s.logger.Warn("conversation list of sandboxes was not delivered", "conversation_id", conversationID, "accepted", accepted, "error", err)
		}
	}()
}

// writableSandbox is one sandbox a primary can write to now.
type writableSandbox struct {
	view execution.PeerSandbox
	to   OutsideDestination
}

// writableSandboxes reads the sandboxes the primary of the owner's sandbox
// selfSession can write to now, in the order of their names (at most
// session.MaxSandboxLimit exist), and that sandbox's own name; only: just the
// one of that name. They are found among the sandboxes and conversations
// that exist: the same owner, the messenger option, a name it holds, and
// an open conversation that takes an outside message (takesOutside). The
// result is a snapshot: the destination checks again when a message
// arrives. A failed read is an error, never fewer sandboxes.
func (s *Service) writableSandboxes(ctx context.Context, ownerID, selfSession, only string, projection session.MessengerMode) (list []writableSandbox, self string, err error) {
	sandboxes, err := s.sandboxes.List(ctx, ownerID)
	if err != nil {
		return nil, "", err
	}
	selfIndex := slices.IndexFunc(sandboxes, func(sandbox session.Record) bool { return sandbox.ID == selfSession })
	if selfIndex < 0 || !sandboxes[selfIndex].MessengerMode().Enabled() {
		return nil, "", errors.New("the caller's messenger position is unavailable")
	}
	caller := sandboxes[selfIndex]
	if caller.DisplayIdentity == nil || caller.DisplayIdentity.Name == "" {
		return nil, "", errors.New("the caller's sandbox has no name")
	}
	self = caller.DisplayIdentity.Name
	mode := narrowerMessenger(caller.MessengerMode(), projection)
	_, repositoryErr := repositories.ParseID(caller.RepositoryID)
	now := s.now()
	for _, sandbox := range sandboxes {
		name := ""
		if sandbox.DisplayIdentity != nil {
			name = sandbox.DisplayIdentity.Name
		}
		if sandbox.ID == selfSession || name == "" || (only != "" && name != only) || sandbox.NamespaceSlot == nil ||
			sandbox.Status == session.StateDeleted || sandbox.Lifecycle.PendingDelete != nil || sandbox.Lifecycle.Delete != nil {
			continue
		}
		destination := sandbox.MessengerMode()
		sameProject := repositoryErr == nil && caller.RepositoryID == sandbox.RepositoryID
		if !messengerMutual(mode, destination, sameProject) {
			continue
		}
		id, err := s.repository.OpenConversationIDOn(ctx, ownerID, sandbox.ID)
		if err != nil {
			return nil, "", err
		}
		if id == "" {
			continue
		}
		conv, err := s.repository.ConversationByID(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if !conv.takesOutside() || !messengerMutual(mode, narrowerMessenger(destination, conv.messengerProjection().mode()), sameProject) {
			continue
		}
		primary := conv.Participant(Primary)
		view := execution.PeerSandbox{Sandbox: name, Agent: primary.Spec.Kind, Model: primary.Spec.Model, Repository: sandbox.RepositoryPath}
		if only == "" {
			view.Activity = sandboxTurnActivity(primary, now)
		}
		if selection := primary.runningSelectionView(); selection != nil {
			view.Model = selection.Model
		}
		if view.Repository == "" {
			view.Repository = sandbox.RepositoryID
		}
		if agent, ok := agents.Lookup(primary.Spec.Kind); ok {
			for _, tool := range sandbox.Tools {
				if tool.Name == agent.ToolID {
					view.CLIVersion = bounded(tool.Version, nameLimit)
				}
			}
		}
		view.Model, view.Repository = bounded(view.Model, nameLimit), bounded(view.Repository, nameLimit)
		list = append(list, writableSandbox{view: view, to: OutsideDestination{Sandbox: name, SessionID: sandbox.ID, ConversationID: conv.ID}})
	}
	slices.SortFunc(list, func(a, b writableSandbox) int { return strings.Compare(a.view.Sandbox, b.view.Sandbox) })
	return list, self, nil
}

func sandboxTurnActivity(primary *Participant, now time.Time) string {
	switch primary.State {
	case AgentWorking:
		// A gap in this turn can hide a replacement. Process-wide
		// uncertainty still allows a timestamp for an identified turn.
		knownStart := primary.Spec.Kind != agents.Codex ||
			(!primary.TurnGap && (primary.TurnID != "" || !primary.turnUnknown()))
		if started := primary.TurnStartedAt; started != nil && primary.PendingTurn == "" && knownStart {
			stamp := sandboxActivityTime(*started, now)
			if primary.Spec.Kind == agents.Codex && primary.StartUnknown {
				return "Turn running. Last observed start " + stamp + "."
			}
			return "Turn running since " + stamp + "."
		}
		return "Turn running."
	case AgentReady, AgentIdle:
		activity := "No turn recorded yet."
		last := primary.LastTurn
		switch {
		case primary.answeredTurn():
			activity = "Turn running."
		case primary.turnUnknown():
			activity = "Turn state uncertain."
		case last != nil:
			activity = "No active turn recorded."
			if last.CompletedAt == nil {
				activity += " Last turn ended."
			}
		}
		if last != nil && last.CompletedAt != nil {
			activity += " Last turn ended " + sandboxActivityTime(*last.CompletedAt, now) + "."
		}
		if primary.State == AgentReady {
			switch {
			case len(primary.Background) > 0:
				activity += " Background work recorded."
			case primary.backgroundUnknown():
				activity += " Background activity is uncertain."
			case primary.Spec.Kind == agents.Codex && slices.ContainsFunc(primary.ActiveTools, func(tool ActiveTool) bool { return tool.Name == "shell" }):
				activity += " Command started. Completion not recorded."
			}
		}
		return activity
	case AgentPending, AgentStarting, AgentRestarting:
		return "Starting."
	default:
		return ""
	}
}

func sandboxActivityTime(at, now time.Time) string {
	utc := at.UTC().Format(time.RFC3339)
	if at.After(now) {
		return utc
	}
	return fmt.Sprintf("%s (%s ago)", utc, now.Sub(at).Truncate(time.Second))
}

func messengerMutual(from, to session.MessengerMode, sameProject bool) bool {
	return from.Enabled() && to.Enabled() && (sameProject || (from == session.MessengerAll && to == session.MessengerAll))
}

// A confirmed sandbox write can precede its conversation projection. Until
// both agree, only the intersection is eligible for a new binding.
func narrowerMessenger(a, b session.MessengerMode) session.MessengerMode {
	switch {
	case !a.Enabled() || !b.Enabled():
		return session.MessengerOff
	case a == session.MessengerProject || b == session.MessengerProject:
		return session.MessengerProject
	default:
		return session.MessengerAll
	}
}

// takesOutside reports a conversation whose primary can take a message
// from another sandbox now: active, not stopping, with the messenger, and
// a primary the messenger does not have to start against its restart
// budget or a recovery verdict.
func (c Conversation) takesOutside() bool {
	primary := c.Participant(Primary)
	return c.Status == StatusActive && c.StopStatus == "" && c.messengerEnabled() &&
		primary != nil && primary.State != AgentUnavailable && primary.State != AgentStopped
}

// handOver hands a bound request to its destination, outside the runner:
// no runner waits for another. Its outcome comes back as a command.
func (r *runner) handOver(requestID string) {
	send := r.outsideSend(requestID)
	if send == nil || r.fenced || r.handing[requestID] {
		return
	}
	if r.handing == nil {
		r.handing = map[string]bool{}
	}
	r.handing[requestID] = true
	s, ownerID, message := r.service, r.conv.OwnerID, *send
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(r.ctx, handOverTimeout)
		outcome := s.admitOutside(ctx, ownerID, message)
		cancel()
		r.post(r.ctx, func() { r.outsideOutcome(requestID, outcome) })
	}()
}

// replayOutside hands over again the bound requests a Manager restart
// left without an outcome, each to its stored destination.
func (r *runner) replayOutside() {
	for _, send := range slices.Clone(r.conv.OutsideSends) {
		r.handOver(send.RequestID)
	}
}

// outsideOutcome saves what became of a bound request, with its event,
// and answers the process that still waits for it.
func (r *runner) outsideOutcome(requestID string, outcome outsideOutcome) {
	delete(r.handing, requestID)
	found := r.outsideSend(requestID)
	if found == nil || r.fenced || r.conv.Status.Terminal() {
		// An ended conversation records nothing more: nobody waits there.
		return
	}
	send := *found
	r.batch(func() {
		r.conv.OutsideSends = slices.DeleteFunc(slices.Clone(r.conv.OutsideSends), func(s OutsideSend) bool { return s.RequestID == requestID })
		decision := outcome.decision(send)
		a := r.conv.Participant(Primary)
		current := a.Generation == send.Generation && a.ExecutionID == send.ExecutionID
		if current && send.Sequence > a.Cursor {
			// Its journal event can still be read again: the outcome answers it.
			a.rememberPeer(requestID, send.Sequence, decision)
		}
		if outcome.admitted || outcome.unconfirmed() {
			admission := "admitted"
			if !outcome.admitted {
				admission = codeUnconfirmed
			}
			r.record(EventSandboxMessage, Primary, map[string]any{"message_id": send.MessageID, "direction": "sent", "admission": admission,
				"from": send.From.data(), "to": send.To.data(), "text": send.Text})
		} else {
			r.record(EventSandboxMessageRefused, Primary, map[string]any{"sandbox": send.To.Sandbox, "code": outcome.code, "reason": outcome.reason,
				"message_id": send.MessageID, "to": send.To.data()})
		}
		if current {
			r.afterSave(func() { r.replyPeer(Primary, send.ExecutionID, requestID, decision) })
		}
	})
}

// admitOutside hands a bound send to its destination conversation and
// returns what became of it. It never runs on a runner: the destination's
// runner admits the message in its own state. An answer that did not come
// (a busy runner, a store that does not answer) is unconfirmed: the
// command may still run. A runner that ended without running it, and a
// conversation without a runner, are answered from the stored state.
func (s *Service) admitOutside(ctx context.Context, ownerID string, send OutsideSend) outsideOutcome {
	if r := s.runner(send.To.ConversationID); r != nil {
		// The answer comes as soon as the admission is stored: the wake of
		// the recipient (a process start) follows it on its runner and is
		// not waited for.
		result := make(chan outsideOutcome, 1)
		answer := func(outcome outsideOutcome) {
			select {
			case result <- outcome:
			default: // answered already
			}
		}
		if r.post(ctx, func() { r.takeOutside(ownerID, send, answer) }) {
			select {
			case outcome := <-result:
				return outcome
			case <-ctx.Done():
				return outsideOutcome{} // the command may still run
			case <-r.done:
				select {
				case outcome := <-result:
					return outcome
				default: // the runner ended without running it
				}
			}
		} else if ctx.Err() != nil {
			return outsideOutcome{}
		}
	} else if !s.recovered.Load() {
		return outsideOutcome{} // its runner is not adopted yet
	}
	notWritable := outsideRefused("sandbox_not_writable", fmt.Sprintf("The conversation of sandbox %s is not active; a message does not revive it.", send.To.Sandbox))
	p, err := s.repository.ConversationByID(ctx, send.To.ConversationID)
	switch {
	case errors.Is(err, ErrNotFound):
		return notWritable
	case err != nil:
		return outsideOutcome{}
	case p.OwnerID != ownerID || p.SessionID != send.To.SessionID:
		return notWritable
	case p.MessagesRemovedAt != nil:
		return outsideOutcome{} // its messages are gone: whether it was admitted is not known
	}
	_, found, err := s.storedMessage(ctx, p, send.MessageID)
	switch {
	case err != nil:
		return outsideOutcome{}
	case found:
		return outsideOutcome{admitted: true}
	case !p.Status.Terminal():
		return outsideOutcome{} // open, but nothing ran the admission
	}
	return notWritable
}

// takeOutside admits a message from another sandbox into the primary's
// inbox, on the destination's runner, and answers what became of it
// (answer keeps the first answer). A message ID is admitted once: a
// request handed over again finds its message. After the request's
// deadline nothing new is admitted. The content is stored first, then the
// entry and its event in one save; that save answers the sender and then
// wakes the primary, so the answer never waits for a process to start.
func (r *runner) takeOutside(ownerID string, send OutsideSend, answer func(outsideOutcome)) {
	if r.conv.OwnerID != ownerID || r.conv.SessionID != send.To.SessionID {
		answer(outsideRefused("sandbox_not_writable", "The destination is not a sandbox of this owner."))
		return
	}
	if r.confirmMemory() != nil {
		answer(outsideOutcome{})
		return
	}
	if _, found, err := r.messageView(send.MessageID); err != nil || found {
		answer(outsideOutcome{admitted: err == nil})
		return
	}
	if r.service.inputPaused(r.conv.SessionID) {
		answer(outsideRefused("sandbox_closing", "The sandbox is closing. Try again if it stays open."))
		return
	}
	if !send.DeadlineAt.After(r.service.now()) {
		answer(outsideRefused("expired", "The request's deadline passed before the message was admitted; nothing was sent."))
		return
	}
	origin := send.From
	text := outsideLabel(origin) + "\n" + send.Text
	if code, reason := r.outsideRefusal(send, text); code != "" {
		answer(outsideRefused(code, reason))
		return
	}
	payload := MessagePayload{ConversationID: r.conv.ID, MessageID: send.MessageID, Ref: outsidePayloadRef, To: Primary, Delivery: DeliverySteer,
		Text: text, Outside: &origin, CreatedAt: r.now()}
	if code, reason := r.storePeerPayload(payload); code != "" {
		answer(outsideRefused(code, reason))
		return
	}
	r.conv.MessageSeq++
	r.conv.Inbox = append(r.conv.Inbox, InboxEntry{ID: send.MessageID, To: Primary, Outside: &origin, Seq: r.conv.MessageSeq, State: MessageAccepted, Revision: 1,
		PayloadRef: payload.Ref, Delivery: payload.Delivery, Bytes: payload.size(), AcceptedAt: r.now()})
	r.touch()
	r.record(EventSandboxMessage, Primary, map[string]any{"message_id": send.MessageID, "direction": "received",
		"from": origin.data(), "to": send.To.data(), "text": send.Text})
	// Answered and then woken by the save that stores the entry: this
	// one, or after a failure the later one that does.
	r.afterSave(func() { answer(outsideOutcome{admitted: true}) })
	r.afterSave(func() { r.wake(Primary, true) })
	if r.save() != nil {
		// Kept in memory and stored by a later save, or lost with this
		// runner: neither is known here.
		answer(outsideOutcome{})
	}
}

// outsideRefusal applies the destination's checks to a message from
// another sandbox, in their documented order, and returns why it is
// refused (no code: admitted). They are the partner's checks (peerRefusal)
// with the rate counted per outside source.
func (r *runner) outsideRefusal(send OutsideSend, text string) (code, reason string) {
	recipient := r.conv.Participant(Primary)
	switch {
	case r.conv.Status != StatusActive || r.closing() || (!r.messengerCapable() && !r.messengerCapabilityUnconfirmed()):
		return "sandbox_not_writable", fmt.Sprintf("The conversation of sandbox %s is not active; a message does not revive it.", send.To.Sandbox)
	case recipient.State == AgentUnavailable || recipient.State == AgentStopped:
		// Never started by the messenger: that would bypass its restart
		// budget or a recovery verdict.
		return "recipient_unavailable", fmt.Sprintf("The agent of sandbox %s is unavailable right now; continue on your own.", send.To.Sandbox)
	case utf8.RuneCountInString(send.Text) > maxMessageChars:
		return "message_too_long", fmt.Sprintf("The message has %d characters; the limit is %d. Shorten it.", utf8.RuneCountInString(send.Text), maxMessageChars)
	case r.encodedSize(Primary, "", text) > liveInputLimit:
		return "message_too_large", "The message does not fit one input of the agent; shorten it."
	}
	if held := r.heldOutsideMessages(send.From.SessionID); held >= messageQueueLimit {
		return "rate_queue_full", fmt.Sprintf("%d of your messages to sandbox %s already wait for the limit of %d messages per minute; they will be delivered in order. Send more once they are delivered.", held, send.To.Sandbox, messagesPerMinute)
	}
	count, bytes := r.unconfirmedSize(Primary)
	waits := !recipient.accepting() || recipient.ProcessEnded
	if (waits && count >= messageQueueLimit) || count >= inboxMessages || bytes+len(text) > inboxBytes || r.finishedCount() >= finishedAdmission {
		return "queue_full", fmt.Sprintf("%d messages already wait for the agent of sandbox %s; try again later.", count, send.To.Sandbox)
	}
	return "", ""
}

// heldOutsideMessages counts the accepted messages of one outside source
// that wait for messages_per_minute, as heldPartnerMessages does for the
// partner.
func (r *runner) heldOutsideMessages(source string) int {
	accepted := 0
	for _, entry := range r.conv.Inbox {
		if entry.Outside != nil && entry.Outside.SessionID == source && entry.State == MessageAccepted && !entry.RateCounted {
			accepted++
		}
	}
	return max(0, accepted-max(0, messagesPerMinute-len(r.recentOutsideSends(source, r.service.now()))))
}
