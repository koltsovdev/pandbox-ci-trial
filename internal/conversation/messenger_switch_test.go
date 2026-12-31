package conversation

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// Switching the messenger on and off while the sandbox runs. The tools and
// instructions are frozen per process, so a switch ends a ready process
// like a model change and the next start of the same agent conversation
// carries the new position.

// switchMessenger changes the room's position once V1 has ruled out
// background work of a ready process (checking_background_work) and the
// output stream of its last turn has caught up (participant_stream_pending).
func (h *harness) switchMessenger(wanted, expected session.MessengerMode) MessengerChangeResult {
	h.t.Helper()
	var result MessengerChangeResult
	h.eventually("messenger "+string(wanted), func() bool {
		var err error
		result, err = h.changeMessenger(wanted, expected)
		var refusal *SelectionChangeRefusal
		if errors.As(err, &refusal) && (refusal.Code == "checking_background_work" || refusal.Code == "participant_stream_pending") {
			return false
		}
		if err != nil || result != (MessengerChangeResult{Mode: wanted, Changed: true}) {
			h.t.Fatalf("switch to %s = %+v, %v", wanted, result, err)
		}
		return true
	})
	return result
}

// endedForMessenger waits until the switch ended the room's ready process.
func (h *harness) endedForMessenger(before Participant) {
	h.t.Helper()
	h.eventually("process ended by the switch", func() bool {
		a := h.stored().View(Primary)
		return a.State == AgentIdle && a.StateReason == messengerChanged && a.Generation == before.Generation && a.Ending == nil
	})
}

// wake sends the room's primary a message and returns its new process
// once the turn it started is over: a switch during the turn is refused,
// and the idle timeout skips it.
func (h *harness) wake(key string, delivered int) Participant {
	h.t.Helper()
	if _, err := h.send(key, Primary, "next turn"); err != nil {
		h.t.Fatal(err)
	}
	h.deliveredCount(delivered)
	h.eventually("turn finished", func() bool {
		finished := 0
		for _, event := range h.eventsOf(EventAgentTurn) {
			if event.Data["phase"] == "completed" {
				finished++
			}
		}
		return finished >= delivered && h.stored().View(Primary).State == AgentReady
	})
	return h.stored().View(Primary)
}

// idleOut lets the idle timeout end the primary's quiet process.
func (h *harness) idleOut() {
	h.t.Helper()
	h.clock.Add(2 * time.Hour)
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("idle", func() bool { return h.stored().View(Primary).State == AgentIdle })
}

func (h *harness) sandboxMode() session.MessengerMode {
	h.t.Helper()
	record, err := h.sandboxes.Get(context.Background(), h.pair.OwnerID, h.pair.SessionID)
	if err != nil {
		h.t.Fatal(err)
	}
	return record.MessengerMode()
}

func codexRoomRequest(key, repository string, mode session.MessengerMode) CreateRequest {
	request := scopedRoomRequest(key, repository, mode)
	request.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
	return request
}

func TestMessengerSwitchesOnAndOffForTheNextClaudeStart(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(scopedRoomRequest("room", "42", session.MessengerOff))
	other := rs.open(scopedRoomRequest("other", "99", session.MessengerAll))
	room.start()
	other.start()
	first := room.wake("first", 1) // a session with input is resumed
	if p := room.executions.process(first.ExecutionID).record; p.PeerKey != "" || argValue(p.Argv, "--mcp-config") != "" {
		t.Fatalf("a sandbox without the messenger started with it: %+v", p)
	}
	other.assertMessengerList("off")

	room.switchMessenger(session.MessengerAll, session.MessengerOff)
	room.endedForMessenger(first)
	if room.sandboxMode() != session.MessengerAll || room.stored().messengerProjection() != projectMessenger(session.MessengerAll, true) {
		t.Fatalf("on: sandbox %s, projection %+v", room.sandboxMode(), room.stored().messengerProjection())
	}
	other.assertMessengerList("on", room.name())
	on := room.wake("on", 2)
	process := room.executions.process(on.ExecutionID).record
	if on.Generation != first.Generation+1 || on.ConversationID != first.ConversationID || argValue(process.Argv, "--resume") != first.ConversationID ||
		process.PeerKey == "" || !strings.Contains(argValue(process.Argv, "--mcp-config"), "sandboxes") ||
		!strings.Contains(argValue(process.Argv, "--append-system-prompt"), "list_sandboxes") {
		t.Fatalf("the next start did not resume with the messenger: generation %d, argv %v", on.Generation, process.Argv)
	}
	room.assertMessengerList("on", other.name())

	room.switchMessenger(session.MessengerOff, session.MessengerAll)
	room.endedForMessenger(on)
	if room.sandboxMode() != session.MessengerOff || room.stored().messengerProjection() != (messengerProjection{}) {
		t.Fatalf("off: sandbox %s, projection %+v", room.sandboxMode(), room.stored().messengerProjection())
	}
	other.assertMessengerList("off again")
	if sent := other.sendTo("to-off", room.name(), "unreachable"); sent.OK || sent.Code != "unknown_sandbox" {
		t.Fatalf("a sandbox switched off took a message: %+v", sent)
	}
	off := room.wake("off", 3)
	process = room.executions.process(off.ExecutionID).record
	if off.ConversationID != first.ConversationID || argValue(process.Argv, "--resume") != first.ConversationID ||
		process.PeerKey != "" || argValue(process.Argv, "--mcp-config") != "" {
		t.Fatalf("the next start kept the messenger: %v", process.Argv)
	}
	if list := room.listed("after-off"); list.OK || list.Code != "messenger_unavailable" {
		t.Fatalf("a sandbox switched off listed others: %+v", list)
	}
	if changes := messengerChanges(room); !slices.Equal(changes, []session.MessengerMode{session.MessengerAll, session.MessengerOff}) {
		t.Fatalf("change events = %v", changes)
	}

	// This project needs the sandbox's repository; an idle primary
	// switches at once.
	room.idleOut()
	idle := room.stored().View(Primary)
	room.switchMessenger(session.MessengerProject, session.MessengerOff)
	if after := room.stored().View(Primary); after.Generation != idle.Generation || after.StateReason != idle.StateReason {
		t.Fatalf("an idle primary was changed: %+v", after)
	}
	if room.sandboxMode() != session.MessengerProject {
		t.Fatalf("project: sandbox %s", room.sandboxMode())
	}
}

func TestMessengerSwitchRefusalsWriteNothing(t *testing.T) {
	rs := newRooms(t)
	busy := rs.open(scopedRoomRequest("busy", "42", session.MessengerOff))
	noRepo := rs.room("no-repo", false)
	unsupported := rs.room("unsupported", false)
	stale := rs.open(scopedRoomRequest("stale", "42", session.MessengerOff))
	busy.start()
	execution := busy.executionOf(Primary)
	busy.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.processes[execution].hold = true
		f.without = map[string]bool{unsupported.pair.SessionID: true}
	})
	if _, err := busy.send("turn", Primary, "keep working"); err != nil {
		t.Fatal(err)
	}
	// The held turn has stored all its output (its last row is the tool
	// result), so nothing else writes the busy room while its refusal is
	// checked.
	busy.eventually("running turn", func() bool {
		output := false
		for _, event := range busy.eventsOf(EventAgentTool) {
			output = output || event.Data["phase"] == "completed"
		}
		return output && busy.stored().View(Primary).State == AgentWorking
	})
	for _, tc := range []struct {
		room           *harness
		want, expected session.MessengerMode
		code           string
	}{
		{busy, session.MessengerAll, session.MessengerOff, "participant_turn_running"},
		{noRepo, session.MessengerProject, session.MessengerOff, "messenger_repository_required"},
		{unsupported, session.MessengerAll, session.MessengerOff, "messenger_unsupported"},
		{stale, session.MessengerAll, session.MessengerProject, "messenger_stale"},
	} {
		before := tc.room.stored()
		_, err := tc.room.changeMessenger(tc.want, tc.expected)
		requireMessengerRefusal(t, err, tc.code)
		after := tc.room.stored()
		if after.Revision != before.Revision || tc.room.sandboxMode() != session.MessengerOff || len(messengerChanges(tc.room)) != 0 ||
			after.View(Primary).Generation != before.View(Primary).Generation {
			t.Fatalf("%s wrote: revision %d -> %d, sandbox %s", tc.code, before.Revision, after.Revision, tc.room.sandboxMode())
		}
	}
	if result, err := noRepo.changeMessenger(session.MessengerOff, session.MessengerAll); err != nil || result != (MessengerChangeResult{Mode: session.MessengerOff}) {
		t.Fatalf("off again = %+v, %v", result, err)
	}
}

func TestMessengerOffWaitsForBoundSends(t *testing.T) {
	rs := newRooms(t)
	sender := rs.open(scopedRoomRequest("sender", "42", session.MessengerAll))
	recipient := rs.open(scopedRoomRequest("recipient", "99", session.MessengerAll))
	sender.start()
	execution := sender.executionOf(Primary)
	recipientRunner := recipient.runner()
	entered, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = recipientRunner.call(context.Background(), func() error { close(entered); <-release; return nil })
	}()
	<-entered
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	sender.executions.sendToSandbox(execution, "bound", recipient.name(), "still on its way")
	sender.eventually("bound to the recipient", func() bool { return len(sender.stored().OutsideSends) == 1 })
	_, err := sender.changeMessenger(session.MessengerOff, session.MessengerAll)
	requireMessengerRefusal(t, err, "messenger_sends_pending")
	if sender.sandboxMode() != session.MessengerAll || len(messengerChanges(sender)) != 0 {
		t.Fatalf("a refused off wrote: %s", sender.sandboxMode())
	}
	close(release)
	released = true
	if sent := sender.reply(execution, "bound"); !sent.OK {
		t.Fatalf("bound send = %+v", sent)
	}
	sender.eventually("send settled", func() bool { return len(sender.stored().OutsideSends) == 0 })
	sender.switchMessenger(session.MessengerOff, session.MessengerAll)
}

func TestMessengerSwitchRecoversAnUnconfirmedSandboxWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to session.MessengerMode
		commit   bool
	}{
		{"on refused", session.MessengerOff, session.MessengerAll, false},
		{"on stored, acknowledgement lost", session.MessengerOff, session.MessengerProject, true},
		{"off refused", session.MessengerAll, session.MessengerOff, false},
		{"off stored, acknowledgement lost", session.MessengerProject, session.MessengerOff, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := newRooms(t)
			room := rs.open(scopedRoomRequest("switch", "42", tc.from))
			room.start()
			before := room.wake("first", 1)
			rs.sandboxes.mu.Lock()
			rs.sandboxes.messengerWrite = func(_ session.Record, wanted session.MessengerMode) (bool, error) {
				if wanted != tc.to {
					return true, nil // a recovery fence
				}
				return tc.commit, errors.New("sandbox write unconfirmed")
			}
			rs.sandboxes.mu.Unlock()
			room.eventually("unconfirmed switch", func() bool {
				_, err := room.changeMessenger(tc.to, tc.from)
				return errors.Is(err, ErrUnconfirmed)
			})
			// The ready process ended before the write: no process
			// outlives the position it started with.
			room.endedForMessenger(before)
			rs.sandboxes.mu.Lock()
			rs.sandboxes.messengerWrite = nil
			rs.sandboxes.mu.Unlock()
			mode := tc.from
			if tc.commit {
				mode = tc.to
			}
			if got := room.get().messengerProjection().mode(); got != mode || room.sandboxMode() != mode {
				t.Fatalf("repaired projection = %s, sandbox %s, want %s", got, room.sandboxMode(), mode)
			}
			next := room.wake("after", 2)
			process := room.executions.process(next.ExecutionID).record
			if (process.PeerKey != "") != mode.Enabled() || next.ConversationID != before.ConversationID {
				t.Fatalf("next start for %s: peer key %q, thread %q", mode, process.PeerKey, next.ConversationID)
			}
		})
	}
}

func TestCodexMessengerSwitchTellsTheResumedThread(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(codexRoomRequest("codex", "42", session.MessengerOff))
	room.start()
	first := room.stored().View(Primary)
	notices := func(p Participant) []string {
		t.Helper()
		var texts []string
		for _, inject := range inputsWithMethod(t, room.executions.process(p.ExecutionID), codexInjectMethod) {
			params := inject["params"].(map[string]any)
			item := params["items"].([]any)[0].(map[string]any)
			if params["threadId"] != first.ConversationID || item["role"] != "developer" {
				t.Fatalf("notice = %v", params)
			}
			texts = append(texts, item["content"].([]any)[0].(map[string]any)["text"].(string))
		}
		return texts
	}
	// The chat shows the last of count notices exactly as Codex got it. The
	// event stream says only that there was one.
	shown := func(count int, p Participant, state, text string) {
		t.Helper()
		events := room.eventsOf(EventAgentMessenger)
		if len(events) != count {
			t.Fatalf("%d notices in the chat, want %d", len(events), count)
		}
		if count == 0 {
			return
		}
		last := events[count-1]
		if last.Role != Primary || last.Generation != p.Generation || !maps.Equal(last.historyWire().Data, map[string]any{"state": state, "text": text}) {
			t.Fatalf("notice in the chat = %+v", last)
		}
		if stream := last.ShortView().Data; !maps.Equal(stream, map[string]any{"state": state}) {
			t.Fatalf("notice in the stream = %v", stream)
		}
	}
	resumedWithMessenger := func(p Participant) bool {
		t.Helper()
		resumes := inputsWithMethod(t, room.executions.process(p.ExecutionID), "thread/resume")
		if len(resumes) != 1 || p.ConversationID != first.ConversationID {
			t.Fatalf("generation %d resumes = %v", p.Generation, resumes)
		}
		events := room.processEvents(Primary, p.Generation)
		if len(events) != 1 {
			t.Fatalf("generation %d has %d start records", p.Generation, len(events))
		}
		if _, shown := events[0].historyWire().Data["instructions"]; shown {
			t.Fatalf("generation %d shows instructions on resume", p.Generation)
		}
		params := resumes[0]["params"].(map[string]any)
		_, servers := params["config"].(map[string]any)["mcp_servers"]
		return servers
	}

	room.switchMessenger(session.MessengerAll, session.MessengerOff)
	room.endedForMessenger(first)
	on := room.wake("on", 1)
	if texts := notices(on); !resumedWithMessenger(on) || len(texts) != 1 || !strings.Contains(texts[0], "list_sandboxes") {
		t.Fatalf("on: notices %q", texts)
	} else {
		shown(1, on, "on", texts[0])
	}

	// A restart without a change tells the thread nothing.
	room.idleOut()
	again := room.wake("again", 2)
	if texts := notices(again); !resumedWithMessenger(again) || len(texts) != 0 {
		t.Fatalf("unchanged: notices %q", texts)
	}
	shown(1, on, "on", messengerNotice(true))

	// The owed notice survives a Manager restart: the next start reads it
	// from the stored start_tools of the process before it.
	room.switchMessenger(session.MessengerOff, session.MessengerAll)
	room.endedForMessenger(again)
	rs.restart(nil)
	off := room.wake("off", 3)
	if texts := notices(off); resumedWithMessenger(off) || !slices.Equal(texts, []string{messengerOffNotice}) {
		t.Fatalf("off: notices %q", texts)
	}
	shown(2, off, "off", messengerOffNotice)

	// A new thread with the messenger gets its rules at thread/start.
	fresh := rs.open(codexRoomRequest("fresh", "42", session.MessengerAll))
	fresh.start()
	p := fresh.stored().View(Primary)
	starts := inputsWithMethod(t, fresh.executions.process(p.ExecutionID), "thread/start")
	events := fresh.processEvents(Primary, p.Generation)
	if len(starts) != 1 || len(events) != 1 {
		t.Fatalf("got %d thread starts and %d start records", len(starts), len(events))
	}
	want := startInstructions(&p, nil, processTools{Messenger: true})
	sent := starts[0]["params"].(map[string]any)["developerInstructions"]
	if got := events[0].historyWire().Data["instructions"]; got != want || sent != want {
		t.Fatalf("fresh thread instructions: history = %q, sent = %q, want %q", got, sent, want)
	}
}

func TestCodexMessengerNoticeRefusedStillStarts(t *testing.T) {
	rs := newRooms(t)
	room := rs.open(codexRoomRequest("codex", "42", session.MessengerOff))
	room.start()
	first := room.stored().View(Primary)
	room.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.refuse = map[string]map[string]any{codexInjectMethod: {"code": -32601, "message": "unknown method"}}
	})
	room.switchMessenger(session.MessengerAll, session.MessengerOff)
	room.endedForMessenger(first)
	on := room.wake("on", 1)
	if on.State != AgentReady && on.State != AgentWorking || len(inputsWithMethod(t, room.executions.process(on.ExecutionID), codexInjectMethod)) != 1 {
		t.Fatalf("refused notice: %+v", on)
	}
	if shown := room.eventsOf(EventAgentMessenger); len(shown) != 0 {
		t.Fatalf("the chat shows a refused notice: %+v", shown)
	}
	room.fault(func(_ *memoryRepository, f *fakeExecutions) { f.refuse = nil })
	room.idleOut()
	again := room.wake("again", 2)
	if injects := inputsWithMethod(t, room.executions.process(again.ExecutionID), codexInjectMethod); len(injects) != 1 {
		t.Fatalf("the refused notice is owed again: %v", injects)
	}
}
