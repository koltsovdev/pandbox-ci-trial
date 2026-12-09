package workspace

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func TestRecapSurvivesWorkspaceProjectionWithoutInternalState(t *testing.T) {
	value := &recap.Record{Summary: "Current task", ThreadID: "private-thread", IdleEvent: "private-idle"}
	for _, v := range []any{projectSession(session.Record{Recap: value}), projectTerminal(terminal.Record{Recap: value, RecapRevision: 3})} {
		encoded, err := json.Marshal(v)
		if err != nil || !strings.Contains(string(encoded), "Current task") || strings.Contains(string(encoded), "private-") {
			t.Fatal(string(encoded), err)
		}
	}
	task := projectSession(session.Record{Recap: value, TaskDescription: "Repository maintenance"})
	if task.Recap != nil || task.TaskDescription == "" {
		t.Fatalf("wrong task projection: %+v", task)
	}
}

func TestWorkspaceProjectsRecapClearRevision(t *testing.T) {
	value := projectTerminal(terminal.Record{RecapRevision: 4})
	encoded, err := json.Marshal(value)
	if err != nil || !strings.Contains(string(encoded), `"recap_revision":4`) || strings.Contains(string(encoded), `"recap":`) {
		t.Fatal(string(encoded), err)
	}
}

func TestWorkspaceProjectsRecapDisabledOnTheCorrectTargets(t *testing.T) {
	off := false
	value := &recap.Record{Summary: "Saved history"}
	for _, item := range []any{
		projectSession(session.Record{LaunchMode: session.LaunchHeadless, Recap: value, RecapEnabled: &off, RecapSettingRevision: 2}),
		projectTerminal(terminal.Record{LaunchKind: "codex", Recap: value, RecapEnabled: &off, RecapSettingRevision: 2, RecapRevision: 4}),
	} {
		wire, err := json.Marshal(item)
		if err != nil || !strings.Contains(string(wire), `"recap_enabled":false`) ||
			!strings.Contains(string(wire), `"recap_setting_revision":2`) || strings.Contains(string(wire), value.Summary) {
			t.Fatalf("wrong off projection: %s %v", wire, err)
		}
	}
}
