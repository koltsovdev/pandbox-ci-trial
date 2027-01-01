package conversation

import (
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// A turn of any participant hides background work, known work hides a list
// that may be incomplete, and Working stays what the messenger shows.
func TestWorkSummaryTellsATurnFromBackgroundWork(t *testing.T) {
	claude := func(change func(*Participant)) Participant {
		p := Participant{Role: Primary, Spec: AgentSpec{Kind: agents.Claude}, State: AgentReady}
		change(&p)
		return p
	}
	codex := func(change func(*Participant)) Participant {
		p := Participant{Role: Peer, Spec: AgentSpec{Kind: agents.Codex}, State: AgentReady, ActiveTools: []ActiveTool{{ID: "c", TurnID: "ended", Name: "shell"}}}
		change(&p)
		return p
	}
	task := claude(func(p *Participant) { p.Background = []string{"task"} })
	command := codex(func(*Participant) {})
	incomplete := claude(func(p *Participant) { p.Gapped = true })
	type want struct{ working, turn, background, uncertain bool }
	for name, test := range map[string]struct {
		participants []Participant
		want         want
	}{
		"idle":                               {[]Participant{claude(func(*Participant) {})}, want{}},
		"a turn":                             {[]Participant{claude(func(p *Participant) { p.State = AgentWorking })}, want{working: true, turn: true}},
		"a Claude task":                      {[]Participant{task}, want{working: true, background: true}},
		"a Codex command":                    {[]Participant{command}, want{background: true}},
		"both":                               {[]Participant{task, command}, want{working: true, background: true}},
		"a task beside the peer's turn":      {[]Participant{task, codex(func(p *Participant) { p.State = AgentWorking })}, want{working: true, turn: true}},
		"a command beside a turn":            {[]Participant{claude(func(p *Participant) { p.State = AgentWorking }), command}, want{working: true, turn: true}},
		"a command in its turn":              {[]Participant{codex(func(p *Participant) { p.State = AgentWorking })}, want{working: true, turn: true}},
		"a turn only answered":               {[]Participant{codex(func(p *Participant) { p.TurnID = "turn" })}, want{turn: true}},
		"a task beside a turn only answered": {[]Participant{task, codex(func(p *Participant) { p.TurnID = "turn" })}, want{working: true, turn: true}},
		"a command after a gap":              {[]Participant{codex(func(p *Participant) { p.Gapped = true })}, want{}},
		"a task after a gap":                 {[]Participant{claude(func(p *Participant) { p.Gapped, p.Background = true, []string{"task"} })}, want{working: true, uncertain: true}},
		"a command of an ended process":      {[]Participant{codex(func(p *Participant) { p.ProcessEnded = true })}, want{}},
		"another Codex tool":                 {[]Participant{codex(func(p *Participant) { p.ActiveTools[0].Name = "web_search" })}, want{}},
		"a Claude tool":                      {[]Participant{claude(func(p *Participant) { p.ActiveTools = []ActiveTool{{Name: "shell"}} })}, want{}},
		"only an incomplete list":            {[]Participant{incomplete}, want{working: true, uncertain: true}},
		"an incomplete list, a task":         {[]Participant{claude(func(p *Participant) { p.BackgroundOverflow, p.Background = true, []string{"task"} })}, want{working: true, background: true}},
		"an incomplete list, a command":      {[]Participant{incomplete, command}, want{working: true, background: true}},
		"an incomplete list, a turn":         {[]Participant{incomplete, codex(func(p *Participant) { p.State = AgentWorking })}, want{working: true, turn: true}},
	} {
		got := Conversation{Participants: test.participants}.WorkSummary()
		if (want{got.Working, got.TurnRunning, got.BackgroundOnly, got.Uncertain}) != test.want {
			t.Errorf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}

// The end of a turn that leaves a command running, and the end of that
// command, each report the summary. Working is false after both.
func TestBackgroundCommandReportsItsStartAndEnd(t *testing.T) {
	h := newBareHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdNewTurns = true })
	var summaries atomic.Int64
	h.service.SetConversationActivityNotifier(func(_, _ string) { summaries.Add(1) })
	request := h.createRequest("codex", "claude")
	request.Peer = nil
	h.pair = h.create(request)
	if _, err := h.send(freshKey(), Primary, "Start the server"); err != nil {
		t.Fatal(err)
	}
	h.eventually("a turn", func() bool { return h.snapshot().WorkSummary().Working })
	id := h.executionOf(Primary)
	command := func(method, status string) {
		h.executions.push(id, "stdout", `{"method":"item/`+method+`","params":{"threadId":"thread-1","turnId":"turn-B","item":{"id":"c9","type":"commandExecution","command":"npm run dev","status":"`+status+`"}}}`+"\n")
	}
	command("started", "inProgress")
	h.eventually("the command", func() bool { return len(h.snapshot().View(Primary).ActiveTools) == 1 })
	if h.snapshot().WorkSummary().BackgroundOnly {
		t.Fatal("a command in its turn is not background work")
	}
	before := summaries.Load()
	h.completeTurn(id)
	h.eventually("background work", func() bool {
		work := h.snapshot().WorkSummary()
		return work.BackgroundOnly && !work.Working && summaries.Load() > before
	})
	before = summaries.Load()
	command("completed", "completed")
	h.eventually("idle", func() bool {
		work := h.snapshot().WorkSummary()
		return !work.BackgroundOnly && !work.Working && summaries.Load() > before
	})
}
