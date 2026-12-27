package conversation

import (
	"testing"
)

func TestSandboxOOMKillReadingsOnlyCountARise(t *testing.T) {
	count := func(value uint64) *uint64 { return &value }
	var previous *uint64
	var killed []bool
	for _, reading := range []*uint64{nil, count(4), nil, count(4), count(5), count(5), count(1), count(2)} {
		var rose bool
		rose, previous = oomKilled(previous, reading)
		killed = append(killed, rose)
	}
	// Missing, first, missing again, repeated, a rise, repeated, a reset
	// (a new runtime) and a rise after it.
	want := []bool{false, false, false, false, true, false, false, true}
	for index := range want {
		if killed[index] != want[index] {
			t.Fatalf("readings: killed = %v, want %v", killed, want)
		}
	}
}

func TestMemoryNoticeReachesOnlyAWorkingAgentOncePerPause(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.onRunner(func(r *runner) { r.memoryKilled(Primary) })
	if events := h.eventsOf(EventAgentNotice); len(events) != 0 {
		t.Fatalf("an agent that is not working was told: %+v", events)
	}
	h.holdTurns(Primary)
	h.runningTurn("k0", "build everything")
	h.onRunner(func(r *runner) { r.memoryKilled(Primary); r.memoryKilled(Primary) })
	events := h.eventsOf(EventAgentNotice)
	if len(events) != 1 || events[0].Role != Primary || events[0].Data["reason"] != noticeOutOfMemory ||
		events[0].Data["text"] != systemNoticeLabel+"\n"+memoryNoticeText {
		t.Fatalf("notices = %+v", events)
	}
	h.onRunner(func(r *runner) {
		r.liveOf(Primary).memoryNoticeAt = r.now().Add(-memoryNoticePause)
		r.memoryKilled(Primary)
	})
	if events := h.eventsOf(EventAgentNotice); len(events) != 2 {
		t.Fatalf("after the pause: %+v", events)
	}
}
