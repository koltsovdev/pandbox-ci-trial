package sessionrecap

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestHeadlessBindingBeyondFirstPage(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprint("cached=", cached), func(t *testing.T) {
			repo := &recapRepo{}
			for i := range 105 {
				repo.executions = append(repo.executions, execution.Record{ID: fmt.Sprint(i), CreatedAt: time.Unix(int64(200-i), 0), Argv: []string{"sh", "-c", "true"}})
			}
			repo.executions = append(repo.executions, execution.Record{ID: "dialogue", Agent: &execution.AgentAnnotation{Kind: "codex"}, CreatedAt: time.Unix(1, 0), Argv: []string{"node", "-e", "/* wrapper */", "--", "codex", "exec", "--json"}})
			s := session.Record{ID: "sandbox", OwnerID: "owner"}
			if cached {
				s.Recap = &recap.Record{SourceExecutionID: "dialogue", ThreadID: fixtureThread}
			}
			reads := 0
			w := &Worker{Repository: repo, Executions: streamFunc(func(_ context.Context, owner, id string, _ uint64, emit func(execution.StreamFrame) error) error {
				reads++
				if cached || owner != s.OwnerID || id != "dialogue" {
					t.Fatal("unexpected stream", owner, id)
				}
				return emit(execution.StreamFrame{Output: &execution.Event{Stream: "stdout", Data: `{"type":"thread.started","thread_id":"` + fixtureThread + `"}` + "\n"}})
			})}
			id, thread, err := w.headlessThread(t.Context(), s)
			if err != nil || id != "dialogue" || thread != fixtureThread || (!cached && reads != 1) {
				t.Fatal(id, thread, reads, err)
			}
		})
	}
}
