package conversation

// The downgrade check: one release leaves its
// state, the deployed release before it starts on that state, and the
// newer release starts on what the older one saved. run.sh copies this
// file into both trees; Go builds nothing under testdata.

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// handoff is the state these scenarios need a Manager to find at its
// start: the stored conversation (the BSON document ReplaceOne writes), its
// events, message payloads and outcomes, the runtime's executions with
// their journals and input ledgers, and the clock. Finished operations are
// carried with their commands; open operations, held Claude
// turns and journal gaps are not (saveHandoff refuses them).
type handoff struct {
	Now            time.Time        `bson:"now"`
	Conversation   bson.Raw         `bson:"conversation"`
	Sandbox        *session.Record  `bson:"sandbox,omitempty"`
	Events         []bson.Raw       `bson:"events"`
	Payloads       []bson.Raw       `bson:"payloads"`
	Outcomes       []bson.Raw       `bson:"outcomes"`
	Commands       []bson.Raw       `bson:"commands,omitempty"`
	Operations     []bson.Raw       `bson:"operations,omitempty"`
	Processes      []handoffProcess `bson:"processes"`
	ClaudeSessions []string         `bson:"claude_sessions"`
}

type handoffProcess struct {
	Record execution.Record `bson:"record"`
	// Doc is the execution document as the store holds it: execution
	// updates are a $set, so fields the release that last wrote it does not
	// know stay (start_rejection_code). Record is its view.
	Doc     bson.Raw                 `bson:"doc,omitempty"`
	Events  []execution.Event        `bson:"events"`
	Ended   bool                     `bson:"ended"`
	Exit    int                      `bson:"exit"`
	Inputs  [][]byte                 `bson:"inputs"`
	Replies []execution.PeerDecision `bson:"replies"`
	Turn    string                   `bson:"turn"`
	Turns   int                      `bson:"turns"`
	Seq     uint64                   `bson:"seq"`
	// The runtime agent's input ledger, which outlives a Manager.
	InputSeq    int64  `bson:"input_seq"`
	InputData   string `bson:"input_data"`
	InputResult string `bson:"input_result"`
}

func handoffDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("DOWNGRADE_DIR")
	if dir == "" {
		t.Skip("DOWNGRADE_DIR is not set: run testdata/downgrade/run.sh")
	}
	return dir
}

func mustBSON(t *testing.T, v any) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// saveHandoff writes the harness's stored state to dir/name.bson. The
// Manager is closed first: what it leaves is what the next one reads.
func (h *harness) saveHandoff(dir, name string) {
	h.t.Helper()
	h.service.Close()
	conv := h.stored()
	state := handoff{Now: h.clock.Now(), Conversation: mustBSON(h.t, conv)}
	if name == "sandbox-message-accepted" {
		// Recovery reconciles the conversation with its sandbox's messenger setting.
		sandbox, err := h.sandboxes.Get(context.Background(), conv.OwnerID, conv.SessionID)
		if err != nil {
			h.t.Fatal(err)
		}
		state.Sandbox = &sandbox
	}
	h.repo.mu.Lock()
	if len(conv.Operations) > 0 {
		h.t.Fatalf("open operations are not carried by a handoff")
	}
	for _, c := range h.repo.commands {
		state.Commands = append(state.Commands, mustBSON(h.t, c))
	}
	for _, o := range h.repo.operationOutcomes {
		state.Operations = append(state.Operations, mustBSON(h.t, o))
	}
	for _, e := range h.repo.events[conv.ID] {
		state.Events = append(state.Events, mustBSON(h.t, e))
	}
	for _, p := range h.repo.payloads {
		state.Payloads = append(state.Payloads, mustBSON(h.t, p))
	}
	for _, m := range h.repo.outcomes {
		state.Outcomes = append(state.Outcomes, mustBSON(h.t, m))
	}
	h.repo.mu.Unlock()
	executionDocsMu.Lock()
	docs := executionDocs[h.executions]
	executionDocsMu.Unlock()
	h.executions.mu.Lock()
	for _, id := range h.executions.order {
		p := h.executions.processes[id]
		if p.hold || len(p.gaps) > 0 {
			h.t.Fatalf("%s: held turns and journal gaps are not carried by a handoff", id)
		}
		state.Processes = append(state.Processes, handoffProcess{Record: p.record, Doc: setDocument(h.t, docs[id], p.record), Events: p.events, Ended: p.ended, Exit: p.exit,
			Inputs: p.inputs, Replies: p.replies, Turn: p.turn, Turns: p.turns, Seq: p.seq,
			InputSeq: p.inputSeq, InputData: p.inputData, InputResult: p.inputResult})
	}
	for session := range h.executions.claudeSessions {
		state.ClaudeSessions = append(state.ClaudeSessions, session)
	}
	h.executions.mu.Unlock()
	if err := os.WriteFile(dir+"/"+name+".bson", mustBSON(h.t, state), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// loadHandoff makes a harness whose stores hold dir/name.bson, its
// Manager not started yet: faults are set first, then startHandoff.
func loadHandoff(t *testing.T, dir, name string) *harness {
	t.Helper()
	raw, err := os.ReadFile(dir + "/" + name + ".bson")
	if err != nil {
		t.Fatal(err)
	}
	var state handoff
	if err := bson.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	h := newBareHarness(t)
	h.clock.mu.Lock()
	h.clock.now = state.Now
	h.clock.mu.Unlock()
	var conv Conversation
	if err := bson.Unmarshal(state.Conversation, &conv); err != nil {
		t.Fatal(err)
	}
	h.pair = conv
	if state.Sandbox != nil {
		h.sandboxes.existing = map[string]session.Record{state.Sandbox.ID: *state.Sandbox}
	}
	h.repo.mu.Lock()
	h.repo.pairs[conv.ID] = conv
	for _, e := range state.Events {
		var event Event
		if err := bson.Unmarshal(e, &event); err != nil {
			t.Fatal(err)
		}
		h.repo.events[conv.ID] = append(h.repo.events[conv.ID], event)
	}
	for _, p := range state.Payloads {
		var payload MessagePayload
		if err := bson.Unmarshal(p, &payload); err != nil {
			t.Fatal(err)
		}
		h.repo.payloads[payloadKey(payload.ConversationID, payload.MessageID, payload.Ref)] = payload
	}
	for _, m := range state.Outcomes {
		var message Message
		if err := bson.Unmarshal(m, &message); err != nil {
			t.Fatal(err)
		}
		h.repo.outcomes[message.ConversationID+"/"+message.ID] = message
	}
	for _, c := range state.Commands {
		var command OperationCommand
		if err := bson.Unmarshal(c, &command); err != nil {
			t.Fatal(err)
		}
		h.repo.commands[command.ConversationID+"/op/"+command.OperationID] = command
	}
	for _, o := range state.Operations {
		var operation Operation
		if err := bson.Unmarshal(o, &operation); err != nil {
			t.Fatal(err)
		}
		h.repo.operationOutcomes[operation.ConversationID+"/op/"+operation.ID] = operation
	}
	h.repo.mu.Unlock()
	h.executions.mu.Lock()
	docs := map[string]bson.Raw{}
	executionDocsMu.Lock()
	executionDocs[h.executions] = docs
	executionDocsMu.Unlock()
	for _, p := range state.Processes {
		if len(p.Doc) > 0 {
			// What this release knows of the stored document.
			p.Record = execution.Record{}
			if err := bson.Unmarshal(p.Doc, &p.Record); err != nil {
				t.Fatal(err)
			}
			docs[p.Record.ID] = p.Doc
		}
		h.executions.processes[p.Record.ID] = &fakeProcess{record: p.Record, events: p.Events, ended: p.Ended, exit: p.Exit,
			inputs: p.Inputs, replies: p.Replies, turn: p.Turn, turns: p.Turns, seq: p.Seq,
			inputSeq: p.InputSeq, inputData: p.InputData, inputResult: p.InputResult}
		h.executions.order = append(h.executions.order, p.Record.ID)
	}
	for _, session := range state.ClaudeSessions {
		h.executions.claudeSessions[session] = true
	}
	h.executions.mu.Unlock()
	return h
}

// executionDocs are the execution documents a harness loaded, by ID: its
// saveHandoff writes what it changed over them, as the store's $set does.
var (
	executionDocs   = map[*fakeExecutions]map[string]bson.Raw{}
	executionDocsMu sync.Mutex
)

// setDocument is stored with record's fields set over it.
func setDocument(t *testing.T, stored bson.Raw, record execution.Record) bson.Raw {
	t.Helper()
	var merged, set bson.D
	if len(stored) > 0 {
		if err := bson.Unmarshal(stored, &merged); err != nil {
			t.Fatal(err)
		}
	}
	if err := bson.Unmarshal(mustBSON(t, record), &set); err != nil {
		t.Fatal(err)
	}
	for _, field := range set {
		if i := slices.IndexFunc(merged, func(e bson.E) bool { return e.Key == field.Key }); i >= 0 {
			merged[i] = field
		} else {
			merged = append(merged, field)
		}
	}
	return mustBSON(t, merged)
}

func (h *harness) startHandoff() {
	h.t.Helper()
	if err := h.service.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

// peerProcesses are the Codex executions, in order; running those not ended.
func (h *harness) peerProcesses() (all, running []string) {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	for _, id := range h.executions.order {
		if p := h.executions.processes[id]; p.record.Agent != nil && p.record.Agent.Kind == "codex" {
			all = append(all, id)
			if !p.ended {
				running = append(running, id)
			}
		}
	}
	return all, running
}

// peerMessageStates are the states of the inbox entries to the peer.
func (h *harness) peerMessageStates() []string {
	var states []string
	for _, e := range h.stored().Inbox {
		if e.To == Peer {
			states = append(states, e.State)
		}
	}
	return states
}

// deliveredTo counts message.delivered events of one message.
func (h *harness) deliveredTo(id string) int {
	n := 0
	for _, e := range h.eventsOf(EventMessageDelivered) {
		if e.Data["message_id"] == id {
			n++
		}
	}
	return n
}

// droppedMessage reports the message.dropped event of one message.
func (h *harness) droppedMessage(id string) bool {
	return slices.ContainsFunc(h.eventsOf(EventMessageDropped), func(e Event) bool { return e.Data["message_id"] == id })
}

func isPeerProcess(p *fakeProcess) bool {
	return p.record.Agent != nil && p.record.Agent.Kind == "codex"
}

// peerWatch records every peer process created while another peer process
// ran or still held resources (an execution the runtime rejected before
// acceptance never held any: no resource state). The primary's Claude
// legitimately runs beside them.
type peerWatch struct {
	mu      sync.Mutex
	beside  []string
	created int
}

func (h *harness) watchPeer() *peerWatch {
	w := &peerWatch{}
	f := h.executions
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onCreate = func(id string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !isPeerProcess(f.processes[id]) {
			return
		}
		w.mu.Lock()
		w.created++
		w.mu.Unlock()
		for _, earlier := range f.order {
			if p := f.processes[earlier]; earlier != id && isPeerProcess(p) && (!p.ended || !resourcesGone(p.record.ResourceState)) {
				w.mu.Lock()
				w.beside = append(w.beside, id+" beside "+earlier)
				w.mu.Unlock()
			}
		}
	}
	return w
}

// check fails when a peer process started beside another, or when the
// watch did not see exactly created peer processes start.
func (w *peerWatch) check(t *testing.T, created int) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.beside) > 0 || w.created != created {
		t.Fatalf("watched %d peer starts (want %d); beside another: %v", w.created, created, w.beside)
	}
}

// providerWrites counts the turn/start and turn/steer inputs that carried a
// message to any peer process.
func (h *harness) providerWrites(id string) int {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	n := 0
	for _, pid := range h.executions.order {
		p := h.executions.processes[pid]
		if !isPeerProcess(p) {
			continue
		}
		for _, raw := range p.inputs {
			var message struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &message) == nil && (message.Method == "turn/start" || message.Method == "turn/steer") && message.Params["clientUserMessageId"] == id {
				n++
			}
		}
	}
	return n
}
