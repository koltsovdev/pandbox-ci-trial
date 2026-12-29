package workspace

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
)

// tenSessions is an owner with ten sessions, half headless, on the
// default timings.
func tenSessions() *standSource {
	source := newStandSource()
	for i := range 10 {
		mode := session.LaunchHeadless
		if i%2 == 1 {
			mode = session.LaunchInteractive
		}
		id := fmt.Sprintf("session-%d", i)
		source.sessions = append(source.sessions, session.Record{ID: id, Status: session.StateReady, LaunchMode: mode, RuntimeReachable: true, CreatedAt: standTime(i)})
		source.pid[id] = observability.PIDSample{SandboxID: id, PIDsCurrent: 3}
	}
	return source
}

// What a phone alone costs the sources in a minute, read by kind.
func TestSourceReadsOfAPhoneAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := tenSessions()
		s := newStand(t, source, func(cfg *Config) { *cfg = DefaultConfig() })
		s.mustSubscribe("device")
		before := s.manager.Stats().SourceReadsTotal
		reads := map[string]int{}
		for _, kind := range standKinds {
			reads[kind] = source.readCount(kind)
		}
		s.advance(time.Minute)
		total := s.manager.Stats().SourceReadsTotal - before
		perKind := map[string]int{}
		for _, kind := range standKinds {
			perKind[kind] = source.readCount(kind) - reads[kind]
		}
		t.Logf("a phone alone, ten sessions, one minute: %d source reads %v", total, perKind)
	})
}

// The first browser beside a phone starts the PID reads at once, without
// waiting for an activity tick.
func TestFirstBrowserBesideAPhoneStartsMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := tenSessions()
		s := newStand(t, source, func(cfg *Config) { *cfg = DefaultConfig() })
		s.mustSubscribe("device")
		s.advance(time.Minute)
		if reads := source.readCount("pid"); reads != 0 {
			t.Fatalf("a phone alone read %d PID samples", reads)
		}
		browser := s.mustSubscribe("")
		s.settle()
		if reads := source.readCount("pid"); reads != 10 {
			t.Fatalf("first browser: %d PID reads, want 10 at once", reads)
		}
		samples := 0
		for _, frame := range available(t, browser) {
			if frame.Kind == "pid_sample" {
				samples++
			}
		}
		if samples != 10 {
			t.Fatalf("browser received %d PID samples", samples)
		}
	})
}
