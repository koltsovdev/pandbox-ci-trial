package placementtest

import (
	"encoding/json"
	"os"
	"testing"
)

type Boundaries[E any] struct {
	Events      []E
	ToolAnchors []struct {
		Seq       uint64
		AnchorSeq uint64 `json:"anchor_seq"`
	} `json:"tool_anchors"`
}

func LoadBoundaries[E any](t *testing.T, path string) Boundaries[E] {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture Boundaries[E]
	if err := json.Unmarshal(raw, &fixture); err != nil || len(fixture.ToolAnchors) == 0 {
		t.Fatalf("anchor boundary fixture: %v", err)
	}
	return fixture
}
