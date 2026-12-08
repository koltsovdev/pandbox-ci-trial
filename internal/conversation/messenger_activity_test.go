package conversation

import (
	"fmt"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestMessengerListShowsSavedPrimaryTurnActivity(t *testing.T) {
	rs := newRooms(t)
	now := time.Date(2099, time.November, 19, 8, 0, 0, 0, time.UTC)
	rs.clock.Add(now.Sub(rs.clock.Now()))
	caller := rs.open(scopedRoomRequest("sender", "42", session.MessengerProject))
	caller.start()

	started := now.Add(-2*time.Minute - 30*time.Second).In(time.FixedZone("east", 2*60*60))
	ended := now.Add(-4 * time.Minute)
	future := now.Add(time.Minute)
	want := make(map[string]string)
	for _, state := range []struct {
		name        string
		status      AgentState
		start       *time.Time
		last        *LastTurn
		background  []string
		activity    string
		pendingTurn string
	}{
		{name: "running", status: AgentWorking, start: &started, activity: "Turn running since 2099-11-19T07:57:30Z (2m30s ago)."},
		{name: "running-without-time", status: AgentWorking, activity: "Turn running."},
		{name: "replacement-without-time", status: AgentWorking, start: &started, pendingTurn: "replacement", activity: "Turn running."},
		{name: "ready-after-turn", status: AgentReady, last: &LastTurn{CompletedAt: &ended}, activity: "No active turn recorded. Last turn ended 2099-11-19T07:56:00Z (4m0s ago)."},
		{name: "ready-without-time", status: AgentReady, last: &LastTurn{}, activity: "No active turn recorded. Last turn ended."},
		{name: "ready-without-turn", status: AgentReady, activity: "No turn recorded yet."},
		{name: "idle", status: AgentIdle, activity: "No turn recorded yet."},
		{name: "background", status: AgentReady, last: &LastTurn{}, background: []string{"task"}, activity: "No active turn recorded. Last turn ended. Background work recorded."},
		{name: "starting", status: AgentStarting, activity: "Starting."},
		{name: "future-time", status: AgentWorking, start: &future, activity: "Turn running since 2099-11-19T08:01:00Z."},
	} {
		request := scopedRoomRequest(state.name, "42", session.MessengerAll)
		if state.pendingTurn != "" {
			request.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
		}
		room := rs.open(request)
		var err error
		room.onRunner(func(r *runner) {
			primary := r.conv.Participant(Primary)
			primary.State, primary.TurnStartedAt, primary.LastTurn, primary.Background = state.status, state.start, state.last, state.background
			primary.PendingTurn = state.pendingTurn
			if primary.PendingTurn != "" {
				primary.TurnID = "observed"
			}
			err = r.save()
		})
		if err != nil {
			t.Fatal(err)
		}
		want[room.name()] = state.activity
	}
	rs.open(scopedRoomRequest("other-project", "github:42", session.MessengerAll))

	list := caller.listed("activity")
	if !list.OK || len(list.Sandboxes) != len(want) {
		t.Fatalf("list = %+v, want %d rooms in the project", list, len(want))
	}
	for _, entry := range list.Sandboxes {
		if expected, ok := want[entry.Sandbox]; !ok || entry.Activity != expected {
			t.Errorf("activity for %s = %q, want %q", entry.Sandbox, entry.Activity, expected)
		}
		delete(want, entry.Sandbox)
	}
	if len(want) != 0 {
		t.Fatalf("missing activities: %v", want)
	}
}

func TestMessengerListShowsCodexTurnAndBackgroundCommandEvidence(t *testing.T) {
	rs := newRooms(t)
	now := time.Date(2099, time.November, 19, 8, 0, 0, 0, time.UTC)
	rs.clock.Add(now.Sub(rs.clock.Now()))
	caller := rs.open(scopedRoomRequest("sender", "42", session.MessengerProject))
	caller.start()
	req := scopedRoomRequest("codex", "42", session.MessengerAll)
	req.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
	codex := rs.open(req)
	codex.start()
	id := codex.executionOf(Primary)
	assertActivity := func(key, want string) {
		t.Helper()
		list := caller.listed(key)
		if !list.OK || len(list.Sandboxes) != 1 || list.Sandboxes[0].Activity != want {
			t.Fatalf("%s activity = %+v, want %q", key, list, want)
		}
	}

	codex.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/start": true} })
	if _, err := codex.send("new-turn", Primary, "start a turn"); err != nil {
		t.Fatal(err)
	}
	request := codex.requestOf(id, "turn/start")
	codex.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"ack","status":"inProgress","items":[]}}}`+"\n", request))
	codex.eventually("turn acknowledged before its start", func() bool { return codex.storedParticipant(Primary).answeredTurn() })
	assertActivity("turn-acknowledged", "Turn running.")

	codex.executions.push(id, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"ack","status":"completed"}}}`+"\n")
	codex.codexCommandOutlivesTurn(id, false)
	assertActivity("command-pending", "No active turn recorded. Last turn ended. Command started. Completion not recorded.")
	codex.executions.push(id, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-B","item":{"id":"c9","type":"commandExecution","status":"completed","exitCode":0}}}`+"\n")
	codex.eventually("command completion recorded", func() bool { return len(codex.storedParticipant(Primary).ActiveTools) == 0 })
	assertActivity("command-completed", "No active turn recorded. Last turn ended.")

	codex.executions.push(id, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"recorded"}}}`+"\n")
	codex.executions.push(id, "stdout", fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"recorded","status":"completed","completedAt":%d}}}`+"\n", now.Add(-4*time.Minute).Unix()))
	codex.eventually("known turn end", func() bool {
		primary := codex.storedParticipant(Primary)
		return primary.State == AgentReady && primary.LastTurn != nil && primary.LastTurn.CompletedAt != nil
	})
	codex.executions.lose(id, 1)
	codex.executions.push(id, "stdout", `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1"}}`+"\n")
	codex.eventually("turn state after output gap", func() bool { return codex.storedParticipant(Primary).turnUnknown() })
	assertActivity("turn-uncertain", "Turn state uncertain. Last turn ended 2099-11-19T07:56:00Z (4m0s ago).")

	codex.executions.push(id, "stdout", fmt.Sprintf(`{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"fresh","startedAt":%d}}}`+"\n", now.Add(-time.Minute).Unix()))
	codex.eventually("fresh observed start after the gap", func() bool {
		primary := codex.storedParticipant(Primary)
		return primary.State == AgentWorking && primary.TurnID == "fresh" && primary.TurnHidden && !primary.TurnGap
	})
	assertActivity("turn-observed", "Turn running since 2099-11-19T07:59:00Z (1m0s ago).")

	codex.executions.lose(id, 1)
	codex.executions.push(id, "stdout", `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1"}}`+"\n")
	codex.eventually("gap in the new turn", func() bool { return codex.storedParticipant(Primary).TurnGap })
	assertActivity("turn-start-may-be-stale", "Turn running.")
}

func TestMessengerListKeepsRecordedCodexTimesAcrossStartReplies(t *testing.T) {
	rs := newRooms(t)
	now := time.Date(2099, time.November, 19, 8, 0, 0, 0, time.UTC)
	rs.clock.Add(now.Sub(rs.clock.Now()))
	caller := rs.open(scopedRoomRequest("sender", "42", session.MessengerProject))
	caller.start()
	request := scopedRoomRequest("codex", "42", session.MessengerAll)
	request.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
	codex := rs.open(request)
	codex.start()
	codex.holdCodexStarts()
	id := codex.executionOf(Primary)
	assertActivity := func(key, want string) {
		t.Helper()
		list := caller.listed(key)
		if !list.OK || len(list.Sandboxes) != 1 || list.Sandboxes[0].Activity != want {
			t.Fatalf("%s activity = %+v, want %q", key, list, want)
		}
	}
	send := func(key string) (Message, int64) {
		t.Helper()
		message, err := codex.send(key, Primary, key)
		if err != nil {
			t.Fatal(err)
		}
		codex.eventually(key+" written", func() bool { return codex.inputsWith(id, fmt.Sprintf("%q", key)) == 1 })
		return message, codex.requestOf(id, "turn/start")
	}
	start := func(turn string, at time.Time) {
		codex.executions.push(id, "stdout", fmt.Sprintf(`{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":%q,"startedAt":%d}}}`+"\n", turn, at.Unix()))
	}
	end := func(turn string, at time.Time) {
		codex.executions.push(id, "stdout", fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":%q,"status":"completed","completedAt":%d}}}`+"\n", turn, at.Unix()))
		codex.eventually(turn+" ended", func() bool {
			primary := codex.storedParticipant(Primary)
			return primary.State == AgentReady && primary.TurnID == "" && primary.LastTurn != nil &&
				primary.LastTurn.CompletedAt != nil && primary.LastTurn.CompletedAt.Equal(at)
		})
	}
	acknowledge := func(rpc int64, turn string) {
		codex.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":%q,"status":"inProgress","items":[]}}}`+"\n", rpc, turn))
	}

	start("previous", now.Add(-5*time.Minute))
	end("previous", now.Add(-4*time.Minute))
	_, rpc := send("acknowledged-next")
	acknowledge(rpc, "next")
	codex.eventually("next confirmed without a native start", func() bool {
		primary := codex.storedParticipant(Primary)
		return primary.answeredTurn() && primary.TurnID == "next"
	})
	assertActivity("acknowledged-with-history", "Turn running. Last turn ended 2099-11-19T07:56:00Z (4m0s ago).")
	start("next", now.Add(-4*time.Minute))
	end("next", now.Add(-3*time.Minute))

	unreadable, rpc := send("unreadable-reply")
	start("unreadable", now.Add(-2*time.Minute))
	codex.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{}}}`+"\n", rpc))
	codex.eventually("unreadable start reply applied", func() bool {
		message := codex.message(unreadable.ID)
		return message.State == MessageUnknown && message.StateReason != nil && *message.StateReason == "unreadable_answer"
	})
	end("unreadable", now.Add(-90*time.Second))
	later, rpc := send("separate-later-turn")
	start("later", now.Add(-time.Minute))
	acknowledge(rpc, "later")
	codex.eventually("later start observed and acknowledged after the unreadable reply", func() bool {
		primary := codex.storedParticipant(Primary)
		return codex.message(later.ID).State == MessageDelivered && primary.State == AgentWorking &&
			primary.TurnID == "later" && !primary.TurnGap && primary.PendingTurn == "" && primary.StartUnknown
	})
	assertActivity("observed-start-after-unreadable-reply", "Turn running. Last observed start 2099-11-19T07:59:00Z (1m0s ago).")
}
