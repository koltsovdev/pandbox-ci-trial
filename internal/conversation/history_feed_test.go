package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestConversationHistoryPagingUsesPublishedEvents(t *testing.T) {
	ctx := t.Context()
	repo := newMemoryRepository()
	service := &Service{repository: repo}
	repo.pairs["history"] = Conversation{ID: "history", OwnerID: "owner", SessionID: "sandbox-1", EventSeq: 104}
	for seq := uint64(1); seq <= 100; seq++ {
		repo.events["history"] = append(repo.events["history"], Event{
			ConversationID: "history", Type: EventAgentText, Seq: seq, Data: map[string]any{"text": "stored"},
		})
	}
	latest, err := service.History(ctx, "owner", "history", HistoryQuery{})
	if err != nil || latest.PublishedThrough != 100 || latest.NextBefore != 61 || !latest.HasMore || len(latest.Events) != HistoryPageLimit {
		t.Fatalf("latest page: events=%d, before=%d, through=%d, more=%v, err=%v", len(latest.Events), latest.NextBefore, latest.PublishedThrough, latest.HasMore, err)
	}
	if o := latest.Observation; o.SessionID != "sandbox-1" || o.FirstSeq != 61 || o.LastSeq != 100 {
		t.Fatalf("initial page observation: %+v", o)
	}
	if encoded, err := json.Marshal(latest); err != nil || strings.Contains(string(encoded), "sandbox-1") {
		t.Fatalf("private diagnostic metadata in public page, err=%v", err)
	}
	older, err := service.History(ctx, "owner", "history", HistoryQuery{Before: &latest.NextBefore})
	if err != nil || older.NextBefore != 21 || !older.HasMore || !strings.Contains(string(older.Events[39]), `"seq":60`) {
		t.Fatalf("older page: %+v %v", older, err)
	}
	if o := older.Observation; o.FirstSeq != 21 || o.LastSeq != 60 {
		t.Fatalf("backward page observation: %+v", o)
	}
	repo.floors = map[string]uint64{"history": 99}
	newer, err := service.History(ctx, "owner", "history", HistoryQuery{After: &older.NextBefore})
	if err != nil || newer.NextAfter != 100 || newer.Floor != 99 || len(newer.Events) != 1 {
		t.Fatalf("forward through retention: %+v %v", newer, err)
	}
	repo.floors["history"] = 100
	gap, err := service.History(ctx, "owner", "history", HistoryQuery{After: &older.NextBefore})
	if err != nil || gap.NextAfter != 100 || gap.Floor != 100 || len(gap.Events) != 0 || gap.HasMore {
		t.Fatalf("retention without a retained event: %+v %v", gap, err)
	}
	if _, err := service.History(ctx, "other", "history", HistoryQuery{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner's history: %v", err)
	}
	if _, err := service.History(ctx, "owner", "history", HistoryQuery{Before: &latest.NextBefore, After: &newer.NextAfter}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("two directions: %v", err)
	}
}

func TestSessionConversationsPrefersOpenAndChecksOwner(t *testing.T) {
	ctx := t.Context()
	repo := newMemoryRepository()
	base := time.Unix(10, 0)
	repo.pairs["old"] = Conversation{ID: "old", OwnerID: "owner", SessionID: "s", CreatedAt: base, Status: StatusStopped}
	repo.pairs["open"] = Conversation{ID: "open", OwnerID: "owner", SessionID: "s", CreatedAt: base.Add(time.Hour), Status: StatusActive}
	repo.pairs["failed"] = Conversation{ID: "failed", OwnerID: "owner", SessionID: "s", CreatedAt: base.Add(2 * time.Hour), Status: StatusFailed}
	repo.pairs["outside"] = Conversation{ID: "outside", OwnerID: "other", SessionID: "s", Status: StatusActive}
	service := &Service{repository: repo, sandboxes: &fakeSandboxes{existing: map[string]session.Record{"s": {
		ID: "s", OwnerID: "owner", Status: session.StateDeleted,
	}}}}
	items, err := service.SessionConversations(ctx, "owner", "s")
	var ids []string
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	if err != nil || !slices.Equal(ids, []string{"open", "failed", "old"}) {
		t.Fatalf("list = %v, %v", ids, err)
	}
	if _, err := service.SessionConversations(ctx, "other", "s"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner's sandbox: %v", err)
	}
}

func TestHistoryKeepsFullVisibleOutputAndBoundsJSON(t *testing.T) {
	text := strings.Repeat("🧭<", historyPageBytes/4)
	event := Event{ConversationID: "history", Seq: 1, Type: EventAgentTool, Role: Peer, Full: true,
		Data: map[string]any{"input": text, "result_json": "private-raw", "cwd": "private-path",
			"author_selection": bson.D{{Key: "model", Value: "model-name"}, {Key: "private", Value: "private-selection"}}},
		FileExport: &FileExportRef{RelativePath: "private-file"}}
	other := Event{ConversationID: "history", Seq: 2, Type: EventAgentText, Role: Primary, Data: map[string]any{"text": "remaining"}}
	zero := uint64(0)
	page, err := historyPage(HistoryWindow{Events: []Event{event, other}, PublishedThrough: 2}, HistoryQuery{After: &zero})
	if err != nil || len(page.Events) != 1 || !page.HasMore || page.NextAfter != 1 || len(page.Events[0]) < historyPageBytes {
		t.Fatalf("large-event page: events=%d, more=%v, next=%d, err=%v", len(page.Events), page.HasMore, page.NextAfter, err)
	}
	var decoded WireEvent
	if err := json.Unmarshal(page.Events[0], &decoded); err != nil || decoded.Data["input"] != text || decoded.Role != Peer {
		t.Fatalf("the full multi-byte event was not returned intact: %v", err)
	}
	if strings.Contains(string(page.Events[0]), "private-") || strings.Contains(string(page.Events[0]), "result_json") {
		t.Fatal("private event fields escaped the projection")
	}
}

func TestHistoryProjectionRejectsNestedPrivateFieldsInOldEvents(t *testing.T) {
	for _, event := range []Event{
		{Type: EventAgentProcess, Data: map[string]any{"settings": bson.D{{Key: "argv", Value: bson.A{"private"}}, {Key: "env_names", Value: bson.A{"private"}}}, "reason": "start"}},
		{Type: EventAgentSubagent, Data: map[string]any{"thread_id": "private", "description": "private", "phase": "started"}},
		{Type: EventUserInput, Data: map[string]any{"text": "answer", "attachments": bson.A{bson.D{{Key: "file", Value: "1234567812344abc8def123456789abc-a.png"}, {Key: "name", Value: "private"}, {Key: "path", Value: "private"}}}}},
		{Type: EventSandboxMessage, Data: map[string]any{"from": bson.D{{Key: "sandbox", Value: "sender"}, {Key: "session_id", Value: "private"}}}},
	} {
		raw, err := json.Marshal(event.historyWire())
		if err != nil || strings.Contains(string(raw), "private") {
			t.Fatalf("%s projection = %s, %v", event.Type, raw, err)
		}
		if event.Type == EventUserInput && (!strings.Contains(string(raw), `"name":"a.png"`) || !strings.Contains(string(raw), `"file":"1234567812344abc8def123456789abc-a.png"`)) {
			t.Fatalf("attachment name missing: %s", raw)
		}
	}
}

func TestHistoryShowsTheInstructionsAProcessTook(t *testing.T) {
	const text = "You are the primary agent.\n- Rule <one>\n"
	for _, test := range []struct {
		name, agent, instructions string
		resume                    bool
		want                      any
	}{
		{"Claude start", agents.Claude, text, false, text},
		{"Claude resume", agents.Claude, text, true, text},
		{"Codex start", agents.Codex, text, false, text},
		{"a resumed Codex thread ignores them", agents.Codex, text, true, nil},
		{"service-controlled start", agents.Claude, instructionsMark, false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := Event{Type: EventAgentProcess, Agent: test.agent, Full: true, Data: map[string]any{"reason": "started_for_input", "instructions": test.instructions,
				"settings": bson.D{{Key: "resume", Value: test.resume}, {Key: "argv", Value: bson.A{"private"}}}}}
			want := map[string]any{"reason": "started_for_input"}
			if test.want != nil {
				want["instructions"] = test.want
			}
			if data := event.historyWire().Data; !maps.Equal(data, want) {
				t.Fatalf("history = %v, want %v", data, want)
			}
			if stream := event.ShortView().Data; !maps.Equal(stream, map[string]any{"reason": "started_for_input"}) {
				t.Fatalf("stream = %v", stream)
			}
		})
	}
}

func TestHistoryKeepsOrderedPlanSnapshotsAndClears(t *testing.T) {
	for _, test := range []struct {
		name string
		data map[string]any
		want string
	}{
		{"snapshot", map[string]any{"items": bson.A{
			bson.D{{Key: "text", Value: "Inspect"}, {Key: "status", Value: PlanCompleted}, {Key: "private", Value: "hidden"}},
			bson.D{{Key: "text", Value: "Apply"}, {Key: "status", Value: PlanInProgress}},
			bson.D{{Key: "text", Value: "Verify"}, {Key: "status", Value: PlanPending}},
		}, "explanation": "hidden"}, `{"items":[{"text":"Inspect","status":"completed"},{"text":"Apply","status":"in_progress"},{"text":"Verify","status":"pending"}]}`},
		{"clear", map[string]any{"items": bson.A{}}, `{"items":[]}`},
		{"absent", map[string]any{}, `{}`},
		{"invalid", map[string]any{"items": bson.A{bson.D{{Key: "text", Value: "Inspect"}, {Key: "status", Value: "unknown"}}}}, `{}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := Event{Type: EventAgentTodo, Data: test.data}
			raw, err := json.Marshal(event.historyWire().Data)
			if err != nil || string(raw) != test.want {
				t.Fatalf("plan history = %s, %v; want %s", raw, err, test.want)
			}
		})
	}
}

func TestHistoryFileVerifiesRetainedExportAndCurrentBytes(t *testing.T) {
	ctx := t.Context()
	repo := newMemoryRepository()
	repo.pairs["history"] = Conversation{ID: "history", OwnerID: "owner", SessionID: "sandbox"}
	content := "test"
	digest := sha256.Sum256([]byte(content))
	ref := &FileExportRef{Provider: "mattermost", Instance: "instance", ChannelID: "channel", LinkGeneration: "link", SessionID: "sandbox", RelativePath: "private/report.txt", RuntimeIncarnation: "live", SHA256: hex.EncodeToString(digest[:])}
	repo.events["history"] = []Event{{ConversationID: "history", Seq: 3, Type: EventAgentFileExport,
		Data: map[string]any{"name": "report.txt", "size": int32(4)}, FileExport: ref}}
	service := &Service{repository: repo, chatFileSlots: make(chan struct{}, 1)}
	reads := 0
	service.chatFiles = chatFileReaderFunc(func(_ context.Context, owner, sandbox, incarnation, path string, limit int64) ([]byte, error) {
		reads++
		if owner != "owner" || sandbox != "sandbox" || incarnation != "live" || path != "private/report.txt" || limit != 4 {
			t.Fatal("export did not use the stored identity and bounds")
		}
		return []byte(content), nil
	})
	if _, _, err := service.HistoryFile(ctx, "other", "history", 3); !errors.Is(err, ErrNotFound) || reads != 0 {
		t.Fatalf("foreign download: %v, reads=%d", err, reads)
	}
	name, data, err := service.HistoryFile(ctx, "owner", "history", 3)
	if err != nil || name != "report.txt" || string(data) != content || reads != 1 {
		t.Fatalf("export: %q %q %v after %d reads", name, data, err, reads)
	}
	content = "gone"
	if _, _, err := service.HistoryFile(ctx, "owner", "history", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("changed bytes: %v", err)
	}
	repo.floors = map[string]uint64{"history": 3}
	if _, _, err := service.HistoryFile(ctx, "owner", "history", 3); !errors.Is(err, ErrNotFound) || reads != 2 {
		t.Fatalf("expired export: %v, reads=%d", err, reads)
	}
}

// Pages arrive newest first when reading backwards, so the range and the
// newest continuation must not depend on the order of events.
func TestHistoryObservationRecordsRangeAndNewestContinuation(t *testing.T) {
	var o HistoryObservation
	o.add(12, anchorplacement.HistoryPlacement{Part: anchorplacement.Continuation, ChildPart: anchorplacement.TextPart})
	o.add(10, anchorplacement.HistoryPlacement{Part: anchorplacement.Continuation, ChildPart: anchorplacement.ToolResult})
	o.add(14, anchorplacement.HistoryPlacement{Part: anchorplacement.Root})
	o.add(11, anchorplacement.HistoryPlacement{Part: anchorplacement.TextPart})
	if o.FirstSeq != 10 || o.LastSeq != 14 || o.ContinuationSeq != 12 || o.ContinuationKind != string(anchorplacement.TextPart) {
		t.Fatalf("observation: %+v", o)
	}
	var plain HistoryObservation
	plain.add(5, anchorplacement.HistoryPlacement{Part: anchorplacement.Root})
	if plain.ContinuationSeq != 0 || plain.ContinuationKind != "" || plain.FirstSeq != 5 || plain.LastSeq != 5 {
		t.Fatalf("page without continuation: %+v", plain)
	}
}
