package workspace

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

// The shared reading of the queue, a minute apart, tells a device of every
// change it can see, and of a job that came and went between two readings if
// a device read it meanwhile.
func TestMobilePreparationEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		s := newStand(t, source)
		phone := s.mustSubscribe("device")
		read := func(edit func(*tools.PreparationStatus)) {
			source.change(func(source *standSource) { edit(&source.preparation) })
			s.advance(time.Minute)
		}
		want := func(step string, count int) {
			t.Helper()
			got := settingsFrames(t, phone)
			for _, frame := range got {
				if frame[:len("preparation")] != "preparation" {
					t.Fatalf("%s: %q", step, got)
				}
			}
			if len(got) != count {
				t.Fatalf("%s: %q, want %d", step, got, count)
			}
		}
		want("the first reading", 0)
		read(func(status *tools.PreparationStatus) { status.Revision++ })
		want("the same queue", 0)
		building := &tools.PreparationQueue{Items: []tools.PreparationQueueItem{{Kind: "tool", State: "active", Stage: "building"}}}
		read(func(status *tools.PreparationStatus) { status.Queue = building })
		want("a build", 1)
		read(func(status *tools.PreparationStatus) {
			status.Queue = &tools.PreparationQueue{Items: []tools.PreparationQueueItem{{Kind: "tool", State: "active", Stage: "verifying"}}}
		})
		want("its next stage", 1)
		read(func(status *tools.PreparationStatus) { status.WorkerState = "unavailable" })
		want("a lost worker", 1)
		read(func(status *tools.PreparationStatus) { status.Queue = nil })
		want("the end", 1)

		published := source.preparation
		s.manager.PreparationRead("owner", published)
		s.manager.PreparationRead("another owner", tools.PreparationStatus{Queue: building})
		read(func(*tools.PreparationStatus) {})
		want("a device read the published queue", 0)
		s.manager.PreparationRead("owner", tools.PreparationStatus{WorkerState: published.WorkerState, Queue: building})
		read(func(*tools.PreparationStatus) {})
		want("a device read a job that is gone", 1)
		read(func(*tools.PreparationStatus) {})
		want("once", 0)
	})
}
