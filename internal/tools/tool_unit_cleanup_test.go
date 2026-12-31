package tools

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

type toolUnitSweepRepository struct {
	WorkerRepository
	page    []ToolUnitJob
	claim   bool
	cursors []string
	retired int
}

func (r *toolUnitSweepRepository) ToolUnitRetentionCandidates(_ context.Context, after string, _ time.Time) ([]ToolUnitJob, error) {
	r.cursors = append(r.cursors, after)
	return r.page, nil
}

func (r *toolUnitSweepRepository) BeginToolUnitRetirement(context.Context, ToolUnitJob, time.Time) (bool, error) {
	return r.claim, nil
}

func (r *toolUnitSweepRepository) CompleteToolUnitRetirement(context.Context, ToolUnitJob) error {
	r.retired++
	return nil
}

func TestToolUnitRetentionWaitsOnlyAfterCursorWrap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		claim bool
	}{
		{"wrap", 1, false},
		{"full page", ToolUnitRetentionPageSize, false},
		{"retirement", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(500, 0)
			repo := &toolUnitSweepRepository{claim: tc.claim}
			for i := range tc.count {
				repo.page = append(repo.page, ToolUnitJob{Key: fmt.Sprintf("%02d", i)})
			}
			w := Worker{repository: repo, builder: BuildxBuilder{}, now: func() time.Time { return now }}
			poll := func() {
				t.Helper()
				if err := w.retainToolUnit(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			poll()
			if tc.claim && repo.retired != 1 {
				t.Fatalf("first poll completed %d retirements, want 1", repo.retired)
			}
			last := repo.page[len(repo.page)-1].Key
			repo.page = nil
			if tc.count == ToolUnitRetentionPageSize || tc.claim {
				now = now.Add(time.Second)
				poll()
				if want := []string{"", last}; !slices.Equal(repo.cursors, want) {
					t.Fatalf("next poll should continue the sweep, reads %q, want %q", repo.cursors, want)
				}
				return
			}

			now = now.Add(5*time.Minute - time.Second)
			poll()
			if len(repo.cursors) != 1 {
				t.Fatalf("read candidates before the next sweep: %v", repo.cursors)
			}
			now = now.Add(time.Second)
			poll()
			if want := []string{"", ""}; !slices.Equal(repo.cursors, want) {
				t.Fatalf("interval expiry should start a new sweep, reads %q, want %q", repo.cursors, want)
			}
		})
	}
}
