package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type cursorJournal struct {
	now      time.Time
	latest   uint64
	requests []uint64
}

type cursorBridge struct {
	collectorDynamicBridge
	journal *cursorJournal
}

func (b *cursorBridge) Receive(_ context.Context, value any) error {
	j := b.journal
	after := uint64(b.request["after_sequence"].(float64))
	j.requests = append(j.requests, after)
	var reply diagnosticsResponse
	reply.RequestID = b.request["request_id"].(string)
	reply.Type = "runtime.diagnostics.result"
	if after > j.latest {
		reply.Type, reply.Code = "error", "invalid_cursor"
	} else {
		end := min(after+2, j.latest)
		reply.Audit.LatestSequence, reply.Audit.NextSequence = j.latest, end
		reply.Audit.HasMore = end < j.latest
		for n := after + 1; n <= end; n++ {
			reply.Audit.Events = append(reply.Audit.Events, Event{Action: "manager_authority_renewed", Sequence: n, OccurredAt: j.now.Add(-time.Duration(n) * time.Minute)})
		}
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, value)
}

func (j *cursorJournal) collector(t *testing.T, path, installation, incarnation string, handler slog.Handler) *Collector {
	t.Helper()
	logger := slog.New(handler)
	sandbox := appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace, Running: true,
		RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: incarnation}
	runtime := collectorDynamicRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, open: func(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
		return &cursorBridge{collectorDynamicBridge{identity: collectorIdentity(sandbox)}, j}, nil
	}}
	c, err := NewCollector(runtime, NewRecorder(logger, installation), logger)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return j.now }
	c.SetCursorFile(path)
	return c
}

func TestCollectorResumesOnlyMatchingJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursors")
	j := &cursorJournal{now: time.Unix(10000, 0), latest: 2}
	check := func(installation, incarnation string, want ...uint64) {
		t.Helper()
		j.requests = nil
		c := j.collector(t, path, installation, incarnation, slog.DiscardHandler)
		if err := c.Collect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(j.requests, want) || c.recorder.LastSequence(incarnation) != j.latest {
			t.Fatalf("requests %v, want %v, cursor %d", j.requests, want, c.recorder.LastSequence(incarnation))
		}
	}
	check("one", "first", 0)
	j.latest = 3
	check("one", "first", 2)
	check("one", "second", 0, 2)
	j.latest = 1
	check("one", "second", 3, 0)
	check("two", "second", 0)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	check("two", "second", 0)
	c := j.collector(t, path, "two", "second", slog.DiscardHandler)
	c.runtime = collectorRuntime{}
	if err := c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("two", "second", 0)
}

type interruptAudit struct {
	slog.Handler
	writes int
}

func (h *interruptAudit) Handle(context.Context, slog.Record) error {
	h.writes++
	if h.writes == 4 {
		return context.DeadlineExceeded
	}
	return nil
}

func TestCollectorRetriesPartialPageAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursors")
	j := &cursorJournal{now: time.Unix(10000, 0), latest: 4}
	first := j.collector(t, path, "one", "first", &interruptAudit{Handler: slog.DiscardHandler})
	if err := first.Collect(t.Context()); err == nil || first.recorder.LastSequence("first") != 3 {
		t.Fatalf("expected interruption after event three: %v", err)
	}
	j.requests = nil
	j.now = j.now.Add(DiagnosticCollectionInterval)
	second := j.collector(t, path, "one", "first", slog.DiscardHandler)
	if err := second.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(j.requests, []uint64{2}) || second.recorder.Snapshot().AuditEventsTotal != 2 {
		t.Fatalf("partial page not replayed: requests %v", j.requests)
	}
}

func TestCollectorCountsOnlyAcceptedOldEvents(t *testing.T) {
	j := &cursorJournal{now: time.Unix(10000, 0), latest: 7}
	c := j.collector(t, filepath.Join(t.TempDir(), "cursors"), "one", "first", slog.DiscardHandler)
	sandbox := c.runtime.(collectorDynamicRuntime).sandboxes[0]
	got, err := c.collectRuntime(t.Context(), sandbox)
	if err != nil || got.oldEvents != 2 {
		t.Fatalf("old events %d, err %v", got.oldEvents, err)
	}
}

func TestCollectorCheckpointsOnlyChangedPasses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursors")
	logger := slog.New(slog.DiscardHandler)
	runtime := collectorRuntime{response: map[string]any{"audit": map[string]any{"latest_sequence": 1, "events": []Event{{Action: "manager_claimed", Sequence: 1}}}}}
	for i := range 57 {
		id := fmt.Sprintf("%064d", i)
		runtime.sandboxes = append(runtime.sandboxes, appRuntime.Sandbox{ContainerID: id, SessionID: id, Role: appRuntime.RoleWorkspace, Running: true,
			RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "runtime-" + id})
	}
	c, err := NewCollector(runtime, NewRecorder(logger, "one"), logger)
	if err != nil {
		t.Fatal(err)
	}
	c.SetCursorFile(path)
	started := time.Now()
	if err := c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("57 simulated runtimes including checkpoint: %d bytes in %s", before.Size(), time.Since(started))
	if err := c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("unchanged pass replaced checkpoint", err)
	}
	c.SetCursorFile(path)
	if len(c.cursors.byContainer) != 57 {
		t.Fatal("incomplete checkpoint")
	}
}
