package sessionrecap

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const fixtureThread = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

type recapRepo struct {
	sandbox    session.Record
	terminal   terminal.Record
	executions []execution.Record
	saves      int
}

func (r *recapRepo) ListSessions(context.Context, string) ([]session.Record, error) {
	return []session.Record{r.sandbox}, nil
}
func (r *recapRepo) SessionByID(context.Context, string) (session.Record, error) {
	return r.sandbox, nil
}
func (r *recapRepo) ListSessionExecutions(_ context.Context, _, _ string, before time.Time, beforeID string, limit int) ([]execution.Record, error) {
	records := r.executions
	if beforeID != "" {
		for i, record := range records {
			if record.ID == beforeID && record.CreatedAt.Equal(before) {
				records = records[i+1:]
				break
			}
		}
	}
	if len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}
func (r *recapRepo) ListTerminals(context.Context, string) ([]terminal.Record, error) {
	return []terminal.Record{r.terminal}, nil
}
func (r *recapRepo) SaveSessionRecap(_ context.Context, s session.Record, target *terminal.Record, value *recap.Record) (bool, error) {
	if target != nil && target.Agent.Binding != r.terminal.Agent.Binding {
		return false, nil
	}
	if target == nil {
		r.sandbox.Recap = value
	} else {
		r.terminal.Recap = value
	}
	r.saves++
	return true, nil
}

func (r *recapRepo) AdvanceRecapCadence(_ context.Context, _ session.Record, target *terminal.Record, _ *recap.ConversationSource, previous *recap.Record, count recap.Cadence) (bool, error) {
	record := &r.sandbox.Recap
	if target != nil {
		record = &r.terminal.Recap
	}
	if *record == nil || (*record).Cadence == nil || *(*record).Cadence != *previous.Cadence {
		return false, nil
	}
	updated := **record
	updated.Cadence = &count
	*record = &updated
	return true, nil
}

type streamFunc func(context.Context, string, string, uint64, func(execution.StreamFrame) error) error

func (f streamFunc) Stream(c context.Context, o, id string, n uint64, emit func(execution.StreamFrame) error) error {
	return f(c, o, id, n, emit)
}
func TestWorkerRestartsAndRejectsStaleResults(t *testing.T) {
	now := time.Now()
	repo := &recapRepo{sandbox: session.Record{ID: "sandbox", OwnerID: "owner"}, terminal: terminal.Record{ID: "tab", State: terminal.StateRunning, LaunchKind: "codex", Agent: &terminal.AgentMetadata{Binding: fixtureThread}}}
	source := recap.Source{ThreadID: fixtureThread, Completed: 1, History: "User: task", LastEvent: now, Revision: "r1"}
	generations, changes := 0, 0
	makeWorker := func() *Worker {
		return &Worker{Repository: repo, Now: func() time.Time { return now }, Changed: func(string) { changes++ }, readHistory: func(_ context.Context, _ session.Record, threads []string) ([]recap.Source, error) {
			if len(threads) != 1 || threads[0] != fixtureThread {
				t.Fatal(threads)
			}
			return []recap.Source{source}, nil
		}, generateSummary: func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
			generations++
			return strings.Repeat("я", 300), nil
		}}
	}
	w := makeWorker()
	if err := w.scanSession(context.Background(), repo.sandbox); err != nil {
		t.Fatal(err)
	}
	if repo.saves != 1 || changes != 1 || len([]rune(repo.terminal.Recap.Summary)) != 200 {
		t.Fatal(repo.saves, changes)
	}
	w = makeWorker()
	if err := w.scanSession(context.Background(), repo.sandbox); err != nil {
		t.Fatal(err)
	}
	if generations != 1 {
		t.Fatal("restart regenerated unchanged recap")
	}
	now = now.Add(30 * time.Minute)
	if err := w.scanSession(context.Background(), repo.sandbox); err != nil {
		t.Fatal(err)
	}
	w = makeWorker()
	now = now.Add(30 * time.Minute)
	_ = w.scanSession(context.Background(), repo.sandbox)
	if generations != 2 {
		t.Fatal("idle refresh did not persist across restart", generations)
	}
	source.Completed = 4
	source.Revision = "r4"
	source.LastEvent = now
	w = makeWorker()
	w.generateSummary = func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
		source.Revision = "new user input"
		return "stale result", nil
	}
	_ = w.scanSession(context.Background(), repo.sandbox)
	if repo.saves != 2 {
		t.Fatal("stale completion was published")
	}
	w = makeWorker()
	w.generateSummary = func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
		return "", errors.New("quota")
	}
	_ = w.scanSession(context.Background(), repo.sandbox)
	if repo.saves != 2 || repo.terminal.Recap.Summary == "" {
		t.Fatal("failure erased previous recap")
	}
}
func TestHeadlessBindingUsesOwnedStreamAndHandlesChunks(t *testing.T) {
	repo := &recapRepo{executions: []execution.Record{{ID: "shell", Argv: []string{"sh", "-c", "codex exec"}}, {ID: "main", Agent: &execution.AgentAnnotation{Kind: "codex"}, Argv: []string{"codex", "exec", "--json", "task"}}}}
	w := &Worker{Repository: repo, Executions: streamFunc(func(_ context.Context, _ string, id string, _ uint64, emit func(execution.StreamFrame) error) error {
		if id != "main" {
			t.Fatal(id)
		}
		for _, part := range []string{"{\"type\":\"thread.", "started\",\"thread_id\":\"" + fixtureThread + "\"}\n"} {
			if err := emit(execution.StreamFrame{Output: &execution.Event{Stream: "stdout", Encoding: "base64", Data: base64.StdEncoding.EncodeToString([]byte(part))}}); err != nil {
				return err
			}
		}
		return nil
	})}
	id, thread, err := w.headlessThread(context.Background(), session.Record{})
	if err != nil || id != "main" || thread != fixtureThread {
		t.Fatal(id, thread, err)
	}
	w.Executions = streamFunc(func(_ context.Context, _ string, _ string, _ uint64, emit func(execution.StreamFrame) error) error {
		return emit(execution.StreamFrame{Gap: &execution.StreamGap{}})
	})
	_, thread, err = w.headlessThread(context.Background(), session.Record{})
	if err != nil || thread != "" {
		t.Fatal("gap guessed a thread", thread, err)
	}
}
