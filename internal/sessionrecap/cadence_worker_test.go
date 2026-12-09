package sessionrecap

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestVerboseNativeTurnsPublishAtCadenceWithAndWithoutSavedMarker(t *testing.T) {
	for _, toolKiB := range []int{100, 900} {
		t.Run(fmt.Sprintf("%d_KiB_tool_row", toolKiB), func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".codex", "sessions")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			file, err := os.Create(filepath.Join(dir, "rollout-"+fixtureThread+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { file.Close() })
			writer := json.NewEncoder(file)
			if err := writer.Encode(map[string]any{"type": "session_meta", "payload": map[string]string{"id": fixtureThread, "source": "exec"}}); err != nil {
				t.Fatal(err)
			}
			repo := &conversationRecapRepo{recapRepo: recapRepo{sandbox: session.Record{ID: "sandbox", OwnerID: "owner", LaunchMode: session.LaunchHeadless}},
				source: recap.ConversationSource{ID: "room", Primary: recap.AgentSource{Kind: "codex", Thread: fixtureThread, Generation: 1}}}
			now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
			var published []int
			for turn := 1; turn <= 10; turn++ {
				now = now.Add(2 * time.Minute)
				writeVerboseTurn(t, writer, now, turn, toolKiB)
				w := Worker{Repository: repo, Runtime: recapHomeRuntime{home: home, t: t}, Now: func() time.Time { return now },
					generateSummary: func(_ context.Context, _ session.Record, _ recap.Source, _ *recap.Record) (string, error) {
						published = append(published, turn)
						return "Verified task progress.", nil
					}}
				if err := w.scanSession(t.Context(), repo.sandbox); err != nil {
					t.Fatal(err)
				}
				current := repo.sandbox.Recap
				if current == nil || current.Cadence == nil || current.Cadence.Count != turn {
					t.Fatalf("turn %d: checkpoint did not advance: %+v", turn, current)
				}
				if turnsSincePublish := (turn - 1) % 3; !current.UpdatedAt.Equal(now.Add(-time.Duration(turnsSincePublish) * 2 * time.Minute)) {
					t.Fatalf("turn %d: a cadence-only write changed the publication time", turn)
				}
			}
			if !slices.Equal(published, []int{1, 4, 7, 10}) || repo.saves != 4 {
				t.Fatalf("published turns = %v, saves = %d", published, repo.saves)
			}
		})
	}
}

func writeVerboseTurn(t *testing.T, writer *json.Encoder, at time.Time, turn, toolKiB int) {
	t.Helper()
	id := fmt.Sprintf("turn-%d", turn)
	write := func(kind string, details map[string]string) {
		details["type"], details["turn_id"] = kind, id
		if err := writer.Encode(map[string]any{"type": "event_msg", "timestamp": at, "payload": details}); err != nil {
			t.Fatal(err)
		}
	}
	write("task_started", map[string]string{})
	write("user_message", map[string]string{"message": fmt.Sprintf("Request %d", turn)})
	write("exec_command_end", map[string]string{"output": strings.Repeat("x", toolKiB<<10)})
	for line := range 7 {
		write("agent_message", map[string]string{"message": fmt.Sprintf("Update %d/%d", turn, line)})
	}
	write("task_complete", map[string]string{})
}
