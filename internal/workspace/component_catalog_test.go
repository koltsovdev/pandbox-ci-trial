package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

// catalogStand is the stand's source with component catalogs. Its reads
// answer at once.
type catalogStand struct {
	*standSource
	states map[CatalogName]tools.ComponentCatalogState
	err    error
}

func (s *catalogStand) ComponentCatalogStates(_ context.Context, names []CatalogName) (map[CatalogName]tools.ComponentCatalogState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads["catalogs"]++
	found := map[CatalogName]tools.ComponentCatalogState{}
	for _, name := range names {
		if state, ok := s.states[name]; ok {
			found[name] = state
		}
	}
	return found, s.err
}

func (s *catalogStand) set(name CatalogName, revision int64, phase string) {
	s.fail(name, revision, phase, 0)
}

func (s *catalogStand) fail(name CatalogName, revision int64, phase string, attempts int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[name] = tools.ComponentCatalogState{Revision: revision, Phase: phase, Attempts: attempts}
}

func newCatalogStand(t *testing.T) (*stand, *catalogStand) {
	source := &catalogStand{standSource: standWorkspace(), states: map[CatalogName]tools.ComponentCatalogState{}}
	s := newStand(t, source.standSource)
	s.manager.source = source
	return s, source
}

func catalogFrames(t *testing.T, device *Subscription) []string {
	t.Helper()
	var found []string
	for _, frame := range decodeMobile(t, available(t, device)) {
		if frame.Kind == mobileKindCatalog {
			found = append(found, frame.Type+" "+frame.ID+" "+string(frame.Data))
		}
	}
	return found
}

func catalogFrame(revision int64, phase string) string {
	return fmt.Sprintf(`resource.upsert tools:go {"kind":"tools","id":"go","revision":%d,"phase":"%s"}`, revision, phase)
}

// A device hears each step of an accepted refresh once. When it ends, the
// catalog is forgotten and nothing is read.
func TestComponentCatalogRefreshReachesADevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, source := newCatalogStand(t)
		device := s.mustSubscribe("device")
		available(t, device)
		s.advance(20 * time.Second)
		if reads := source.readCount("catalogs"); reads != 0 {
			t.Fatalf("%d reads without a refresh", reads)
		}
		name := CatalogName{"tools", "go"}
		want := func(step string, frames ...string) {
			t.Helper()
			if got := catalogFrames(t, device); !slices.Equal(got, frames) {
				t.Fatalf("%s: %q, want %q", step, got, frames)
			}
		}
		source.set(name, 4, tools.CatalogQueued)
		s.manager.WatchComponentCatalog("owner", name, tools.ComponentCatalogState{Revision: 4, Phase: tools.CatalogQueued}, time.Now().Add(time.Minute))
		want("accepted", catalogFrame(4, "queued"))
		s.advance(15 * time.Second)
		want("nothing moved")
		s.manager.WatchComponentCatalog("owner", name, tools.ComponentCatalogState{Revision: 4, Phase: tools.CatalogQueued}, time.Now().Add(time.Minute))
		want("asked again")
		source.set(name, 5, tools.CatalogRunning)
		s.advance(5 * time.Second)
		want("published", catalogFrame(5, "running"))
		// Between two ticks the worker may fail again: the same phase, a new
		// time to retry.
		source.fail(name, 5, tools.CatalogRetryWait, 1)
		s.advance(5 * time.Second)
		want("failed", catalogFrame(5, "retry_wait"))
		s.advance(5 * time.Second)
		want("still waiting")
		source.fail(name, 5, tools.CatalogRetryWait, 2)
		s.advance(5 * time.Second)
		want("failed again", catalogFrame(5, "retry_wait"))
		source.change(func(*standSource) { source.err = errors.New("temporary") })
		source.set(name, 6, tools.CatalogIdle)
		s.advance(5 * time.Second)
		want("unreadable")
		source.change(func(*standSource) { source.err = nil })
		s.advance(5 * time.Second)
		want("finished", catalogFrame(6, "idle"))

		before := source.readCount("catalogs")
		source.set(name, 7, tools.CatalogRunning)
		s.advance(time.Minute)
		want("forgotten")
		if reads := source.readCount("catalogs") - before; reads != 0 || len(s.manager.catalogs) != 0 {
			t.Fatalf("%d reads after the end, %d remembered", reads, len(s.manager.catalogs))
		}
	})
}

// Only a device stream makes the server read, a silent worker does not make
// it read for ever, and what it remembers is bounded.
func TestComponentCatalogWatchIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, source := newCatalogStand(t)
		s.mustSubscribe("")
		queued := tools.ComponentCatalogState{Revision: 1, Phase: tools.CatalogQueued}
		for i := range catalogWatchLimit + 5 {
			name := CatalogName{"tools", fmt.Sprintf("tool-%d", i)}
			source.set(name, 1, tools.CatalogQueued)
			s.manager.WatchComponentCatalog("owner", name, queued, time.Now().Add(time.Minute))
		}
		s.manager.WatchComponentCatalog("owner", CatalogName{"tools", "done"}, tools.ComponentCatalogState{Phase: tools.CatalogIdle}, time.Now())
		if len(s.manager.catalogs) != catalogWatchLimit {
			t.Fatalf("%d catalogs remembered, want %d", len(s.manager.catalogs), catalogWatchLimit)
		}
		s.advance(20 * time.Second)
		if reads := source.readCount("catalogs"); reads != 0 {
			t.Fatalf("%d reads for a browser alone", reads)
		}
		device := s.mustSubscribe("device")
		available(t, device)
		s.advance(10 * time.Second)
		if reads := source.readCount("catalogs"); reads != 2 {
			t.Fatalf("%d reads in two ticks, want one for all catalogs in each", reads)
		}
		s.advance(time.Minute + catalogWatchGrace)
		before := source.readCount("catalogs")
		s.advance(time.Minute)
		if reads := source.readCount("catalogs") - before; reads != 0 || len(s.manager.catalogs) != 0 {
			t.Fatalf("a silent worker: %d reads, %d remembered", reads, len(s.manager.catalogs))
		}
	})
}
