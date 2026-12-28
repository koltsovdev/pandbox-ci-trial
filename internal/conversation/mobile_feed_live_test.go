package conversation_test

import (
	"context"
	"encoding/json"
	"testing"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	f "github.com/koltsovdev/pandbox/internal/mobilefeed"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// Retain the latest tool event only. The reader has to match the actual
// runner's sequence, execution, generation, turn and tool id.
type toolJournal struct {
	f.Store
	event c.Event
}

func (j toolJournal) HistorySession(_ context.Context, owner, id string) (string, error) {
	if owner != "owner" || id != j.event.ConversationID {
		return "", c.ErrNotFound
	}
	return "session", nil
}
func (toolJournal) FeedReady() bool { return true }
func (j toolJournal) FeedBounds(context.Context, string) (uint64, uint64, error) {
	return j.event.Seq - 1, j.event.Seq, nil
}
func (j toolJournal) FeedFloor(context.Context, string) (uint64, error) { return j.event.Seq - 1, nil }
func (j toolJournal) FeedWindow(context.Context, *f.Budget, string, uint64, uint64, int, bool) ([]f.Event, error) {
	return []f.Event{{Event: j.event}}, nil
}
func (toolJournal) FeedToolNeighbour(context.Context, *f.Budget, string, f.ToolSeries, uint64, uint64, uint64, bool) (*f.Event, error) {
	return nil, nil
}
func (toolJournal) FeedClosingEvent(context.Context, *f.Budget, string, f.Closing, c.Role, uint64, uint64) (*f.Event, error) {
	return nil, nil
}

func TestMobileFeedLiveRunner(t *testing.T) {
	service, event := c.MobileFeedToolForTest(t)
	reader := f.Reader{Store: toolJournal{event: event}, Live: service.MobileFeedState}
	got, err := reader.Read(t.Context(), "owner", event.ConversationID, f.Query{})
	if err != nil {
		t.Fatal(err)
	}
	var page v.FeedPage
	if err := json.Unmarshal(got, &page); err != nil {
		t.Fatal(err)
	}
	items := page.Items
	if len(items) != 1 || items[0].State != v.FeedToolOpen || items[0].Liveness == nil || items[0].Liveness.State != v.FeedLiveRunning || items[0].Liveness.CheckedThrough != event.Seq {
		t.Fatalf("live tool: %+v", items)
	}
}
