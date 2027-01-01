package workspace

import (
	"testing"
	"testing/synctest"
	"time"
)

// A change that may come with every request is one event of a heartbeat.
func TestMobileSettingsEventsOfAHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace(), func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		phone := s.mustSubscribe("device")
		want := func(step string, count int) {
			t.Helper()
			if got := settingsFrames(t, phone); len(got) != count {
				t.Fatalf("%s: %q, want %d", step, got, count)
			}
		}
		later := func() { s.manager.NotifySettingsLater("owner", SettingsAPIConnections) }
		want("nothing changed", 0)
		for range 100 {
			later()
		}
		s.manager.NotifySettingsLater("another owner", SettingsAPIConnections)
		want("before the heartbeat", 0)
		s.advance(5 * time.Second)
		want("the heartbeat", 1)
		s.advance(30 * time.Second)
		want("the next heartbeats", 0)

		// What an event sent at once tells is not told again.
		later()
		s.manager.NotifySettings("owner", SettingsAPIConnections)
		want("at once", 1)
		s.advance(5 * time.Second)
		want("the heartbeat after it", 0)

		// Another section's event leaves it due.
		later()
		s.manager.NotifySettings("owner", SettingsAccount)
		want("another section", 1)
		s.advance(5 * time.Second)
		want("the heartbeat after another section", 1)
	})
}

// Without a device there is nobody to tell, now or later: a page read after
// the next connection has the change.
func TestMobileSettingsEventsOfAHeartbeatNeedADevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStand(t, standWorkspace(), func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		s.mustSubscribe("")
		s.manager.NotifySettingsLater("owner", SettingsAPIConnections)
		phone := s.mustSubscribe("device")
		s.advance(5 * time.Second)
		if got := settingsFrames(t, phone); len(got) != 0 {
			t.Fatalf("a device heard %q", got)
		}
	})
}
