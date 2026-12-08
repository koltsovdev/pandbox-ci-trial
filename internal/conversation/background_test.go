package conversation

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
)

// Recorded live output (testdata/protocol): a task moved to the background
// keeps the participant busy after its turn, and its completion starts a turn
// the CLI runs on its own.
func TestClaudeBackgroundTaskKeepsTheParticipantBusyAndStartsItsOwnTurn(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	var rows []protocolRow
	for _, row := range loadProtocol(t, "claude-background-task") {
		if row.out() {
			rows = append(rows, row)
		}
	}
	split := slices.IndexFunc(rows, func(row protocolRow) bool { return row.fields["subtype"] == "task_started" })
	end := slices.IndexFunc(rows, func(row protocolRow) bool { return row.fields["subtype"] == "task_notification" })
	if split < 0 || end < split {
		t.Fatal("fixture lacks the background task")
	}
	for _, row := range rows[:split+1] {
		h.executions.push(execution, "stdout", string(row.raw)+"\n")
	}
	h.eventually("background task", func() bool { return len(h.eventsOf(EventAgentBackground)) == 1 })
	task := h.eventsOf(EventAgentBackground)[0]
	if task.Data["phase"] != "started" || task.Data["task_id"] == "" {
		t.Fatalf("background = %+v", task)
	}
	snapshot := h.snapshot().Snapshot().Participants[0]
	if !slices.Contains(snapshot.Busy, BusyBackground) || len(snapshot.BackgroundTasks) != 1 {
		t.Fatalf("busy = %+v", snapshot)
	}
	for _, row := range rows[split+1:] {
		h.executions.push(execution, "stdout", string(row.raw)+"\n")
	}
	h.eventually("autonomous turn completed", func() bool {
		turns := h.eventsOf(EventAgentTurn)
		return len(h.eventsOf(EventAgentBackground)) == 2 && len(turns) > 0 && turns[len(turns)-1].Data["phase"] == "completed" && turns[len(turns)-1].Data["kind"] == turnBackground
	})
	if after := h.snapshot().Snapshot().Participants[0]; len(after.Busy) != 0 || len(after.BackgroundTasks) != 0 || after.State != AgentReady {
		t.Fatalf("after the background turn = %+v", after)
	}
}

// More background tasks than V1 remembers: the participant stays busy and
// the list says it is incomplete until the process ends.
func TestBackgroundOverflowKeepsTheParticipantBusy(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	task := func(id, subtype string) {
		fields := map[string]any{"type": "system", "subtype": subtype, "task_id": id, "session_id": session}
		if subtype == "task_started" {
			fields["is_backgrounded"] = true
		} else {
			fields["status"] = "completed"
		}
		encoded, _ := json.Marshal(fields)
		h.executions.push(execution, "stdout", string(encoded)+"\n")
	}
	for i := 0; i <= backgroundMemory; i++ {
		task(fmt.Sprintf("task-%d", i), "task_started")
	}
	for i := 1; i <= backgroundMemory; i++ {
		task(fmt.Sprintf("task-%d", i), "task_notification")
	}
	h.eventually("tasks ended", func() bool { return len(h.eventsOf(EventAgentBackground)) == 2*backgroundMemory+1 })
	snapshot := h.snapshot().Snapshot().Participants[0]
	if len(snapshot.BackgroundTasks) != 0 || !snapshot.BackgroundTasksIncomplete || !slices.Contains(snapshot.Busy, BusyBackground) {
		t.Fatalf("task-0 may still run: %+v", snapshot)
	}
}
